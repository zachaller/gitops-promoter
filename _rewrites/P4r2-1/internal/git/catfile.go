package git

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// blobObject is one `git cat-file --batch` result.
type blobObject struct {
	Data    []byte
	Missing bool
}

// parseCatFileBatch parses `git cat-file --batch` output for the given requests, in order. Results are
// keyed by the request string, not by the object ID in the header.
func parseCatFileBatch(r io.Reader, requests []string) (map[string]blobObject, error) {
	br := bufio.NewReader(r)
	result := make(map[string]blobObject, len(requests))
	for i, req := range requests {
		header, err := br.ReadString('\n')
		if err != nil {
			if errors.Is(err, io.EOF) && header != "" {
				err = io.ErrUnexpectedEOF
			}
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
				err = fmt.Errorf("negative size %d", size)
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

// loadBlobs reads every request (`<rev>:<path>`) that is not empty, not cached and not a duplicate with one
// `git cat-file --batch` and stores the results in the blob cache (B15, B22).
func (g *EnvironmentOperations) loadBlobs(ctx context.Context, requests ...string) error {
	repoPath := g.ClonePath()
	if repoPath == "" {
		return g.noRepoPathError()
	}
	seen := make(map[string]struct{}, len(requests))
	pending := make([]string, 0, len(requests))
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
		pending = append(pending, req)
	}
	if len(pending) == 0 {
		return nil
	}

	stdin := strings.Join(pending, "\n") + "\n"
	stdout, _, err := runGit(ctx, g.gap, repoPath, strings.NewReader(stdin), nil, "cat-file", "--batch")
	if err != nil {
		return err
	}
	parsed, err := parseCatFileBatch(bytes.NewReader([]byte(stdout)), pending)
	if err != nil {
		return err
	}
	for req, obj := range parsed {
		g.blobs[req] = obj
	}
	return nil
}

// getBlob returns the blob for request `<rev>:<path>`, reading it through the blob cache.
func (g *EnvironmentOperations) getBlob(ctx context.Context, request string) (blobObject, error) {
	if obj, ok := g.blobs[request]; ok {
		return obj, nil
	}
	if err := g.loadBlobs(ctx, request); err != nil {
		return blobObject{}, fmt.Errorf("git cat-file --batch failed: %w", err)
	}
	obj, ok := g.blobs[request]
	if !ok {
		return blobObject{}, fmt.Errorf("git cat-file --batch failed: no result for %q", request)
	}
	return obj, nil
}
