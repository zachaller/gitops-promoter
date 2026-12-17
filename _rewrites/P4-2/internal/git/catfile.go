package git

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// commitLogFormat is the pretty format of the commit batch (B14). Seven NUL-separated fields per commit.
const commitLogFormat = "format:%H%x00%an%x00%cI%x00%s%x00%b%x00%B%x00%(trailers:only)"

// commitLogFieldCount is the number of NUL-separated fields per commit in the commit batch output.
const commitLogFieldCount = 7

// commitObject is one parsed commit.
type commitObject struct {
	trailers map[string][]string // never nil once parsed
	Message  string
	State    v1alpha1.CommitShaState
}

// blobObject is one cat-file result.
type blobObject struct {
	Data    []byte
	Missing bool
}

// parseTrailerLines parses "Key: value" lines (B14a). The result is never nil.
func parseTrailerLines(text string) map[string][]string {
	result := map[string][]string{}
	text = strings.TrimSpace(text)
	if text == "" {
		return result
	}
	for line := range strings.SplitSeq(text, "\n") {
		key, value, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		result[key] = append(result[key], value)
	}
	return result
}

// parseCommitLogOutput parses the commit batch output (B14).
func parseCommitLogOutput(stdout string) (map[string]commitObject, error) {
	result := map[string]commitObject{}
	if stdout == "" {
		return result, nil
	}
	fields := strings.Split(stdout, "\x00")
	if len(fields)%commitLogFieldCount != 0 {
		return nil, fmt.Errorf("expected a multiple of %d fields in git log output, got %d", commitLogFieldCount, len(fields))
	}
	for i := 0; i < len(fields); i += commitLogFieldCount {
		sha := fields[i]
		author := fields[i+1]
		committed := fields[i+2]
		subject := fields[i+3]
		body := fields[i+4]
		message := fields[i+5]
		trailers := fields[i+6]

		commitTime, err := time.Parse(time.RFC3339, committed)
		if err != nil {
			return nil, fmt.Errorf("parse committer time %q for commit %q: %w", committed, sha, err)
		}
		result[sha] = commitObject{
			State: v1alpha1.CommitShaState{
				Sha:        sha,
				CommitTime: metav1.Time{Time: commitTime},
				Author:     author,
				Subject:    subject,
				Body:       strings.TrimSpace(body),
			},
			Message:  message,
			trailers: parseTrailerLines(trailers),
		}
	}
	return result, nil
}

// parseCatFileBatch parses `git cat-file --batch` output for the given requests, in order (B15).
func parseCatFileBatch(r io.Reader, requests []string) (map[string]blobObject, error) {
	result := make(map[string]blobObject, len(requests))
	br := bufio.NewReader(r)
	for i, req := range requests {
		header, err := br.ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("unexpected end of cat-file output after %d of %d objects: %w", i, len(requests), err)
		}
		header = strings.TrimSuffix(header, "\n")
		if strings.HasSuffix(header, " missing") {
			result[req] = blobObject{Missing: true}
			continue
		}
		parts := strings.Split(header, " ")
		if len(parts) != 3 {
			return nil, fmt.Errorf("invalid cat-file header %q", header)
		}
		size, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil || size < 0 {
			if err == nil {
				err = errors.New("negative size")
			}
			return nil, fmt.Errorf("invalid cat-file size %q in header %q: %w", parts[2], header, err)
		}
		data := make([]byte, size)
		if _, err := io.ReadFull(br, data); err != nil {
			return nil, fmt.Errorf("truncated cat-file object %q: expected %d bytes: %w", req, size, err)
		}
		if _, err := br.ReadByte(); err != nil {
			return nil, fmt.Errorf("missing terminator after cat-file object %q: %w", req, err)
		}
		result[req] = blobObject{Data: data}
	}
	return result, nil
}

// parseNotesLogOutput parses `%H%x00%N` batch output into sha -> raw note text (B32).
func parseNotesLogOutput(stdout string) (map[string]string, error) {
	result := map[string]string{}
	if stdout == "" {
		return result, nil
	}
	fields := strings.Split(stdout, "\x00")
	if len(fields)%2 != 0 {
		return nil, fmt.Errorf("expected a multiple of 2 fields in git log notes output, got %d", len(fields))
	}
	for i := 0; i < len(fields); i += 2 {
		result[fields[i]] = fields[i+1]
	}
	return result, nil
}

// stdinLines joins requests one per line with a trailing newline.
func stdinLines(requests []string) string {
	var b strings.Builder
	for _, r := range requests {
		b.WriteString(r)
		b.WriteByte('\n')
	}
	return b.String()
}

// runCommitBatch runs the commit batch (B14) for the given full SHAs and returns the parsed records.
func (g *EnvironmentOperations) runCommitBatch(ctx context.Context, repoPath string, shas []string) (map[string]commitObject, error) {
	stdout, _, err := runCmd(ctx, g.gap, repoPath, strings.NewReader(stdinLines(shas)), nil,
		"log", "--no-walk=unsorted", "--stdin", "-z", "--pretty="+commitLogFormat)
	if err != nil {
		return nil, err
	}
	return parseCommitLogOutput(stdout)
}

// prefetchCommits is the best-effort commit prefetch of B16. Failures are logged and ignored.
func (g *EnvironmentOperations) prefetchCommits(ctx context.Context, repoPath string, shas []string) {
	seen := map[string]bool{}
	var toLoad []string
	for _, sha := range shas {
		key := strings.ToLower(sha)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		if _, ok := g.commits[key]; ok {
			continue
		}
		if !fullObjectID.MatchString(key) {
			continue
		}
		toLoad = append(toLoad, key)
	}
	if len(toLoad) == 0 {
		return
	}
	records, err := g.runCommitBatch(ctx, repoPath, toLoad)
	if err != nil {
		log.FromContext(ctx).V(4).Info("best-effort commit prefetch failed", "shas", toLoad, "error", err.Error())
		return
	}
	for sha, rec := range records {
		g.commits[strings.ToLower(sha)] = rec
	}
}

// getCommit returns one commit from the cache or loads it (B17).
func (g *EnvironmentOperations) getCommit(ctx context.Context, repoPath, sha string) (commitObject, error) {
	key := strings.ToLower(sha)
	if c, ok := g.commits[key]; ok {
		return c, nil
	}
	if !fullObjectID.MatchString(key) {
		return commitObject{}, fmt.Errorf("refusing to look up commit %q: not a full git object ID", sha)
	}
	records, err := g.runCommitBatch(ctx, repoPath, []string{key})
	if err != nil {
		return commitObject{}, fmt.Errorf("git log failed: %w", err)
	}
	var found bool
	var result commitObject
	for recSha, rec := range records {
		lower := strings.ToLower(recSha)
		g.commits[lower] = rec
		if lower == key {
			result = rec
			found = true
		}
	}
	if !found {
		return commitObject{}, fmt.Errorf("git log did not return a record for commit %q", sha)
	}
	return result, nil
}

// loadBlobs runs one cat-file batch for every uncached, non-empty, deduplicated request (B15, B22).
func (g *EnvironmentOperations) loadBlobs(ctx context.Context, repoPath string, requests []string) error {
	seen := map[string]bool{}
	var toLoad []string
	for _, req := range requests {
		if req == "" || seen[req] {
			continue
		}
		seen[req] = true
		if _, ok := g.blobs[req]; ok {
			continue
		}
		toLoad = append(toLoad, req)
	}
	if len(toLoad) == 0 {
		return nil
	}
	stdout, _, err := runCmd(ctx, g.gap, repoPath, strings.NewReader(stdinLines(toLoad)), nil, "cat-file", "--batch")
	if err != nil {
		return err
	}
	parsed, err := parseCatFileBatch(strings.NewReader(stdout), toLoad)
	if err != nil {
		return err
	}
	for req, blob := range parsed {
		g.blobs[req] = blob
	}
	return nil
}

// getBlob returns one blob from the cache or loads it.
func (g *EnvironmentOperations) getBlob(ctx context.Context, repoPath, request string) (blobObject, error) {
	if b, ok := g.blobs[request]; ok {
		return b, nil
	}
	if err := g.loadBlobs(ctx, repoPath, []string{request}); err != nil {
		return blobObject{}, fmt.Errorf("git cat-file --batch failed: %w", err)
	}
	b, ok := g.blobs[request]
	if !ok {
		return blobObject{}, fmt.Errorf("git cat-file --batch did not return a record for %q", request)
	}
	return b, nil
}

// runNotesBatch runs the history-notes batch (B32).
func (g *EnvironmentOperations) runNotesBatch(ctx context.Context, repoPath string, shas []string) (map[string]string, error) {
	stdout, _, err := runCmd(ctx, g.gap, repoPath, strings.NewReader(stdinLines(shas)), nil,
		"log", "--no-walk=unsorted", "--stdin", "-z", "--no-notes", "--notes="+PromoterHistoryNotesRef, "--pretty=format:%H%x00%N")
	if err != nil {
		return nil, err
	}
	return parseNotesLogOutput(stdout)
}
