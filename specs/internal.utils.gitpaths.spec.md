---
specmd: 1
id: internal.utils.gitpaths
title: Process-wide registry of on-disk git clones
package: github.com/argoproj-labs/gitops-promoter/internal/utils/gitpaths
dir: internal/utils/gitpaths
implements:
  - internal/utils/gitpaths/gitpaths.go
generated: []
tests: []
test_cmd: go build ./internal/utils/gitpaths/
depends_on: []
---

## Purpose

A concurrency-safe, process-wide map from a clone key (repository URL + caller identity) to the
directory of that clone. [[internal.git]] registers clones here; `cmd/main.go` iterates all values
at shutdown to delete the clone directories. No tests of its own; exercised by the
[[internal.git]] suite.

## API

```go
package gitpaths

// Key uniquely identifies an on-disk clone. It is a comparable struct (not a concatenated string) so
// that distinct field combinations never collide.
type Key struct {
	// RepoURL is the HTTPS URL of the repository.
	RepoURL string
	// Identity is an opaque, caller-supplied identifier scoping the clone to one logical owner.
	Identity string
}

func Get(key Key) string        // B1
func GetValues() []string       // B2
func Set(key Key, path string)  // B3
func Delete(key Key)            // B4
```

## Behavior

- **B1** `Get` returns the path stored for exactly that key (both fields equal), or `""` when none.
- **B2** `GetValues` returns every stored path (order unspecified); nil/empty when nothing is stored.
- **B3** `Set` stores or replaces the path for the key.
- **B4** `Delete` removes the key's entry. It MUST NOT touch the directory on disk. Deleting an absent
  key is a no-op.
- **B5** `Key{RepoURL: "ab", Identity: "c"}` and `Key{RepoURL: "a", Identity: "bc"}` MUST be distinct.

## State and Concurrency

- **S1** One package-level store shared by the whole process, safe for concurrent use by any number of
  goroutines without external locking (the original uses `sync.Map`).

## Freedom

- Storage type (`sync.Map` or mutex + map).
