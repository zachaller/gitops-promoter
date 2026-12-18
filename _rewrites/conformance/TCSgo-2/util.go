package main

import (
	"fmt"
	"hash/fnv"
	"regexp"
	"strings"
	"time"
)

var nonAlnum = regexp.MustCompile(`[^a-zA-Z0-9]+`)

// SafeName implements rule C-50.
func SafeName(s string) string {
	stem := strings.ToLower(nonAlnum.ReplaceAllString(s, "-"))
	h := fnv.New32a()
	_, _ = h.Write([]byte(stem))
	hash := fmt.Sprintf("%x", h.Sum32())
	budget := 253 - len(hash) - 1
	stem = strings.Trim(stem, "-")
	if stem == "" {
		stem = "x"
	}
	if len(stem) > budget {
		stem = stem[:budget]
	}
	stem = strings.TrimRight(stem, "-")
	if stem == "" {
		stem = "x"
	}
	return stem + "-" + hash
}

// SafeLabel implements rule C-51.
func SafeLabel(s string) string {
	v := nonAlnum.ReplaceAllString(s, "-")
	if len(v) > 63 {
		v = v[len(v)-63:]
	}
	return strings.Trim(v, "-")
}

// ParseDuration accepts the format of rule C-60.
func ParseDuration(s string) (time.Duration, error) {
	return time.ParseDuration(strings.TrimSpace(s))
}

// FormatDuration writes the canonical form of rule C-61. Go's Duration.String
// produces exactly that form (including the U+00B5 micro sign).
func FormatDuration(d time.Duration) string {
	return d.String()
}
