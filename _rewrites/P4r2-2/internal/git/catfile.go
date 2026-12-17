package git

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// blobObject is the result of one `git cat-file --batch` request.
type blobObject struct {
	Data    []byte
	Missing bool
}

// parseCatFileBatch parses `git cat-file --batch` output. It reads exactly one result per request, in the order
// the requests were written to git, and keys the results by the request string.
func parseCatFileBatch(r io.Reader, requests []string) (map[string]blobObject, error) {
	br := bufio.NewReader(r)
	result := make(map[string]blobObject, len(requests))
	for i, req := range requests {
		header, err := br.ReadString('\n')
		if err != nil {
			// A header without its newline is as unusable as no header at all.
			return nil, fmt.Errorf("unexpected end of cat-file output after %d of %d objects: %w", i, len(requests), err)
		}
		header = strings.TrimSuffix(header, "\n")
		if strings.HasSuffix(header, " missing") {
			result[req] = blobObject{Missing: true}
			continue
		}
		fields := strings.Split(header, " ")
		if len(fields) != 3 {
			return nil, fmt.Errorf("invalid cat-file header %q", header)
		}
		size, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil || size < 0 {
			if err == nil {
				err = errors.New("negative size")
			}
			return nil, fmt.Errorf("invalid cat-file size in header %q: %w", header, err)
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

// blobRequest returns the cat-file request string for path at rev.
func blobRequest(rev, filePath string) string {
	return rev + ":" + filePath
}

// loadBlobs reads every request that is not cached yet with one `git cat-file --batch` and stores the results in
// the blob cache. Empty, cached and duplicate requests are skipped; with nothing left no process runs.
func (g *EnvironmentOperations) loadBlobs(ctx context.Context, requests ...string) error {
	repoPath := g.ClonePath()
	if repoPath == "" {
		return g.noRepoPathError()
	}
	seen := make(map[string]struct{}, len(requests))
	todo := make([]string, 0, len(requests))
	for _, req := range requests {
		if req == "" {
			continue
		}
		if _, ok := g.blobCache[req]; ok {
			continue
		}
		if _, ok := seen[req]; ok {
			continue
		}
		seen[req] = struct{}{}
		todo = append(todo, req)
	}
	if len(todo) == 0 {
		return nil
	}

	var stdin strings.Builder
	for _, req := range todo {
		stdin.WriteString(req)
		stdin.WriteByte('\n')
	}
	stdout, _, err := runCmd(ctx, g.gap, repoPath, strings.NewReader(stdin.String()), nil, "cat-file", "--batch")
	if err != nil {
		return fmt.Errorf("git cat-file --batch failed: %w", err)
	}
	blobs, err := parseCatFileBatch(strings.NewReader(stdout), todo)
	if err != nil {
		return fmt.Errorf("git cat-file --batch failed: %w", err)
	}
	for req, blob := range blobs {
		g.blobCache[req] = blob
	}
	return nil
}

// getBlob returns the blob for rev:path, reading it through the blob cache.
func (g *EnvironmentOperations) getBlob(ctx context.Context, rev, filePath string) (blobObject, error) {
	req := blobRequest(rev, filePath)
	if blob, ok := g.blobCache[req]; ok {
		return blob, nil
	}
	if err := g.loadBlobs(ctx, req); err != nil {
		return blobObject{}, err
	}
	blob, ok := g.blobCache[req]
	if !ok {
		return blobObject{}, fmt.Errorf("git cat-file --batch failed: no result for %q", req)
	}
	return blob, nil
}
