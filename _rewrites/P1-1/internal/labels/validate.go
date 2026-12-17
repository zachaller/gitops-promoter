package labels

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	// maxLabels is the maximum number of labels allowed on a pull request.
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
// Neither argument is mutated.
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

// Diff returns sorted labels to add and to remove when moving from applied to desired.
// Labels not in applied are never removed: only the promoter's own labels are its to remove.
func Diff(desired, applied []string) (toAdd, toRemove []string) {
	desiredSet := toSet(desired)
	appliedSet := toSet(applied)
	for _, l := range desired {
		if _, ok := appliedSet[l]; !ok {
			toAdd = append(toAdd, l)
		}
	}
	for _, l := range applied {
		if _, ok := desiredSet[l]; !ok {
			toRemove = append(toRemove, l)
		}
	}
	toAdd = sortedUnique(toAdd)
	toRemove = sortedUnique(toRemove)
	return toAdd, toRemove
}

// ObservedManaged returns the SCM labels that are inside the managed set (desired ∪ applied), sorted.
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
	for _, i := range items {
		set[i] = struct{}{}
	}
	return set
}

// sortedUnique sorts s and removes duplicates; returns nil for an empty input.
func sortedUnique(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	slices.Sort(s)
	return slices.Compact(s)
}
