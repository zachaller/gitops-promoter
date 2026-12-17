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

// commitLogFormat is the pretty format of the commit batch (B14). Fields are NUL separated because git
// cannot store NUL bytes in a commit message.
const commitLogFormat = "--pretty=format:%H%x00%an%x00%cI%x00%s%x00%b%x00%B%x00%(trailers:only)"

// commitLogFieldCount is the number of NUL separated fields per commit in commitLogFormat.
const commitLogFieldCount = 7

// notesLogFormat is the pretty format of the history-note batch (B32).
const notesLogFormat = "--pretty=format:%H%x00%N"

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
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		result[key] = append(result[key], value)
	}
	return result
}

// parseCommitLogOutput parses the output of the commit batch (B14).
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

// parseCatFileBatch parses `git cat-file --batch` output for the given requests, in order (B15).
func parseCatFileBatch(r io.Reader, requests []string) (map[string]blobObject, error) {
	reader := bufio.NewReader(r)
	result := make(map[string]blobObject, len(requests))
	for i, req := range requests {
		header, err := reader.ReadString('\n')
		if err != nil {
			if err == io.EOF && header != "" {
				err = io.ErrUnexpectedEOF
			}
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
		if _, err := io.ReadFull(reader, data); err != nil {
			return nil, fmt.Errorf("truncated cat-file object %q: expected %d bytes: %w", req, size, err)
		}
		if _, err := reader.ReadByte(); err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return nil, fmt.Errorf("missing terminator after cat-file object %q: %w", req, err)
		}
		result[req] = blobObject{Data: data}
	}
	return result, nil
}

// shaBatchInput builds the stdin of a `git log --stdin` batch: one SHA per line with a trailing newline.
func shaBatchInput(shas []string) string {
	var b strings.Builder
	for _, sha := range shas {
		b.WriteString(sha)
		b.WriteByte('\n')
	}
	return b.String()
}

// runCommitBatch runs the commit batch (B14) for the given SHAs and parses its output.
func (g *EnvironmentOperations) runCommitBatch(ctx context.Context, shas []string) (map[string]commitObject, error) {
	stdout, _, err := g.runGit(ctx, strings.NewReader(shaBatchInput(shas)), nil,
		"log", "--no-walk=unsorted", "--stdin", "-z", commitLogFormat)
	if err != nil {
		return nil, err
	}
	return parseCommitLogOutput(stdout)
}

// prefetchCommits is the best-effort commit prefetch of B16. The caller has checked that a clone exists.
func (g *EnvironmentOperations) prefetchCommits(ctx context.Context, shas []string) {
	seen := map[string]struct{}{}
	var batch []string
	for _, sha := range shas {
		key := strings.ToLower(sha)
		if key == "" {
			continue
		}
		if _, ok := g.commits[key]; ok {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		if !fullObjectID.MatchString(key) {
			continue
		}
		batch = append(batch, key)
	}
	if len(batch) == 0 {
		return
	}
	records, err := g.runCommitBatch(ctx, batch)
	if err != nil {
		log.FromContext(ctx).V(4).Info("best-effort commit prefetch failed", "count", len(batch), "error", err.Error())
		return
	}
	for sha, rec := range records {
		g.commits[strings.ToLower(sha)] = rec
	}
}

// getCommit returns one commit, from the commit cache or with a one-commit batch (B17).
func (g *EnvironmentOperations) getCommit(ctx context.Context, sha string) (commitObject, error) {
	key := strings.ToLower(sha)
	if rec, ok := g.commits[key]; ok {
		return rec, nil
	}
	if !fullObjectID.MatchString(key) {
		return commitObject{}, fmt.Errorf("refusing to look up commit %q: not a full git object ID", sha)
	}
	records, err := g.runCommitBatch(ctx, []string{key})
	if err != nil {
		return commitObject{}, fmt.Errorf("git log failed: %w", err)
	}
	for recSha, rec := range records {
		g.commits[strings.ToLower(recSha)] = rec
	}
	rec, ok := g.commits[key]
	if !ok {
		return commitObject{}, fmt.Errorf("git log did not return a record for commit %q", sha)
	}
	return rec, nil
}

// loadBlobs runs one `git cat-file --batch` for every request not cached yet (B15, B22).
func (g *EnvironmentOperations) loadBlobs(ctx context.Context, requests []string) error {
	seen := map[string]struct{}{}
	var batch []string
	for _, req := range requests {
		if req == "" {
			continue
		}
		if _, ok := g.blobs[req]; ok {
			continue
		}
		if _, ok := seen[req]; ok {
			continue
		}
		seen[req] = struct{}{}
		batch = append(batch, req)
	}
	if len(batch) == 0 {
		return nil
	}
	stdout, _, err := g.runGit(ctx, strings.NewReader(shaBatchInput(batch)), nil, "cat-file", "--batch")
	if err != nil {
		return fmt.Errorf("git cat-file --batch failed: %w", err)
	}
	objects, err := parseCatFileBatch(strings.NewReader(stdout), batch)
	if err != nil {
		return fmt.Errorf("git cat-file --batch failed: %w", err)
	}
	for req, obj := range objects {
		g.blobs[req] = obj
	}
	return nil
}

// readBlob returns one blob through the blob cache.
func (g *EnvironmentOperations) readBlob(ctx context.Context, request string) (blobObject, error) {
	if obj, ok := g.blobs[request]; ok {
		return obj, nil
	}
	if err := g.loadBlobs(ctx, []string{request}); err != nil {
		return blobObject{}, err
	}
	obj, ok := g.blobs[request]
	if !ok {
		return blobObject{}, fmt.Errorf("git cat-file --batch failed: no result for %q", request)
	}
	return obj, nil
}

// runNotesBatch runs the history-note batch (B32) for the given SHAs.
func (g *EnvironmentOperations) runNotesBatch(ctx context.Context, shas []string) (map[string]string, error) {
	stdout, _, err := g.runGit(ctx, strings.NewReader(shaBatchInput(shas)), nil,
		"log", "--no-walk=unsorted", "--stdin", "-z", "--no-notes", "--notes="+PromoterHistoryNotesRef, notesLogFormat)
	if err != nil {
		return nil, err
	}
	return parseNotesLogOutput(stdout)
}
