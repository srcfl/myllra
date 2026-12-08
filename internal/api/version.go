package api

import (
	"strconv"
	"strings"
)

// VersionTriple reads major.minor.patch of a version such as 0.4.0 or v0.4.0-rc1. A pre-release
// or build suffix is ignored. Anything else, 0.4 and 0.4.0.1 included, is false.
//
// Each part is read as Rust's u64::from_str reads it: digits with an optional leading '+'.
func VersionTriple(raw string) (major, minor, patch uint64, ok bool) {
	trimmed := strings.TrimSpace(raw)
	trimmed = strings.TrimPrefix(trimmed, "v")
	core := trimmed
	if i := strings.IndexAny(trimmed, "-+"); i >= 0 {
		core = trimmed[:i]
	}
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return 0, 0, 0, false
	}
	var nums [3]uint64
	for i, p := range parts {
		n, good := parseRustU64(p)
		if !good {
			return 0, 0, 0, false
		}
		nums[i] = n
	}
	return nums[0], nums[1], nums[2], true
}

// parseRustU64 accepts what Rust's u64 FromStr accepts: an optional '+' and then one or more
// ASCII digits.
func parseRustU64(s string) (uint64, bool) {
	s = strings.TrimPrefix(s, "+")
	if s == "" || strings.ContainsFunc(s, func(r rune) bool { return r < '0' || r > '9' }) {
		return 0, false
	}
	n, err := strconv.ParseUint(s, 10, 64)
	return n, err == nil
}

// IsBehind reports whether client is an older version than latest; ok is false when either
// does not parse.
func IsBehind(client, latest string) (behind, ok bool) {
	a1, b1, c1, ok1 := VersionTriple(client)
	a2, b2, c2, ok2 := VersionTriple(latest)
	if !ok1 || !ok2 {
		return false, false
	}
	if a1 != a2 {
		return a1 < a2, true
	}
	if b1 != b2 {
		return b1 < b2, true
	}
	return c1 < c2, true
}
