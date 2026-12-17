// Package labels contains helpers for the SCM labels the promoter applies to pull requests:
// name validation, set comparison and diffing, and evaluation of label expressions.
package labels

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	// maxLabels is the maximum number of labels allowed on a PullRequest.
	maxLabels = 10
	// maxLabelLength is the maximum length of a label name, in runes.
	maxLabelLength = 50
)

// ValidateLabelNames checks names against PullRequest CRD admission rules.
func ValidateLabelNames(names []string) error {
	if len(names) > maxLabels {
		return fmt.Errorf("at most %d labels allowed, got %d", maxLabels, len(names))
	}
	seen := make(map[string]struct{}, len(names))
	for i, name := range names {
		if name == "" {
			return fmt.Errorf("label at index %d must not be empty", i)
		}
		if utf8.RuneCountInString(name) > maxLabelLength {
			return fmt.Errorf("label %q exceeds maximum length of %d characters", name, maxLabelLength)
		}
		if strings.ContainsAny(name, "\n\r\x00") {
			return fmt.Errorf("label %q contains invalid characters (newlines and NUL are not allowed)", name)
		}
		if _, dup := seen[name]; dup {
			return fmt.Errorf("duplicate label %q", name)
		}
		seen[name] = struct{}{}
	}
	return nil
}

// SetsEqual reports whether a and b contain the same elements, ignoring order.
// Neither argument is modified.
func SetsEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	sa := slices.Clone(a)
	sb := slices.Clone(b)
	slices.Sort(sa)
	slices.Sort(sb)
	return slices.Equal(sa, sb)
}

// Diff returns the labels to add and to remove when moving from applied to desired.
// toAdd holds elements of desired not in applied; toRemove holds elements of applied not in
// desired. Both are sorted ascending and nil when empty. Labels that were never applied by the
// promoter are never removed.
func Diff(desired, applied []string) (toAdd, toRemove []string) {
	desiredSet := toSet(desired)
	appliedSet := toSet(applied)
	for l := range desiredSet {
		if _, ok := appliedSet[l]; !ok {
			toAdd = append(toAdd, l)
		}
	}
	for l := range appliedSet {
		if _, ok := desiredSet[l]; !ok {
			toRemove = append(toRemove, l)
		}
	}
	slices.Sort(toAdd)
	slices.Sort(toRemove)
	return toAdd, toRemove
}

// ObservedManaged returns, sorted ascending, the SCM labels that are inside the managed set
// (desired ∪ applied). It returns nil when the managed set is empty.
func ObservedManaged(desired, applied, scm []string) []string {
	managed := toSet(desired)
	for _, l := range applied {
		managed[l] = struct{}{}
	}
	if len(managed) == 0 {
		return nil
	}
	var out []string
	for _, l := range scm {
		if _, ok := managed[l]; ok {
			out = append(out, l)
		}
	}
	slices.Sort(out)
	return out
}

func toSet(items []string) map[string]struct{} {
	set := make(map[string]struct{}, len(items))
	for _, l := range items {
		set[l] = struct{}{}
	}
	return set
}
