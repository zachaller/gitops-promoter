// Package gitpaths is a process-wide, concurrency-safe registry of on-disk git clone directories.
package gitpaths

import "sync"

// Key uniquely identifies an on-disk clone. It is a comparable struct (not a concatenated string) so
// that distinct field combinations never collide.
type Key struct {
	// RepoURL is the HTTPS URL of the repository.
	RepoURL string
	// Identity is an opaque, caller-supplied identifier scoping the clone to one logical owner.
	Identity string
}

var paths sync.Map // map[Key]string

// Get returns the path stored for key, or "" when none is stored.
func Get(key Key) string {
	v, ok := paths.Load(key)
	if !ok {
		return ""
	}
	s, _ := v.(string)
	return s
}

// GetValues returns every stored path, in unspecified order.
func GetValues() []string {
	var values []string
	paths.Range(func(_, v any) bool {
		if s, ok := v.(string); ok {
			values = append(values, s)
		}
		return true
	})
	return values
}

// Set stores or replaces the path for key.
func Set(key Key, path string) {
	paths.Store(key, path)
}

// Delete removes key's entry. It does not touch the directory on disk.
func Delete(key Key) {
	paths.Delete(key)
}
