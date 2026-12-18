package main

import (
	"hash/fnv"
	"regexp"
	"strconv"
	"strings"
)

var nonAlnumRun = regexp.MustCompile(`[^a-zA-Z0-9]+`)

// SafeName implements rule C-50.
func SafeName(s string) string {
	stem := strings.ToLower(nonAlnumRun.ReplaceAllString(s, "-"))
	h := fnv.New32a()
	_, _ = h.Write([]byte(stem))
	hash := strconv.FormatUint(uint64(h.Sum32()), 16)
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
	v := nonAlnumRun.ReplaceAllString(s, "-")
	if len(v) > 63 {
		v = v[len(v)-63:]
	}
	return strings.Trim(v, "-")
}
