// Package buildver ranks agentbus build version strings.
package buildver

import (
	"regexp"
	"strconv"
)

// versionRE accepts X.Y.Z or git-describe X.Y.Z-N-gSHA, with an optional
// leading v and trailing -dirty. Anything else is unstamped.
var versionRE = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)(?:-(\d+)-g[0-9a-f]+)?(?:-dirty)?$`)

// parse returns major, minor, patch and commits-since-tag; ok is false for
// unstamped or unparseable strings (including numbers that overflow).
func parse(v string) (rank [4]int, ok bool) {
	m := versionRE.FindStringSubmatch(v)
	if m == nil {
		return rank, false
	}
	for i := range rank {
		if m[i+1] == "" {
			continue
		}
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return [4]int{}, false
		}
		rank[i] = n
	}
	return rank, true
}

// Stamped reports whether v is a parseable release or git-describe version.
func Stamped(v string) bool {
	_, ok := parse(v)
	return ok
}

// Compare ranks a against b: -1, 0 or +1. Unstamped and unparseable versions
// are equal to each other and below every stamped version; -dirty is ignored.
func Compare(a, b string) int {
	ra, oka := parse(a)
	rb, okb := parse(b)
	switch {
	case !oka && !okb:
		return 0
	case !oka:
		return -1
	case !okb:
		return 1
	}
	for i := range ra {
		if ra[i] != rb[i] {
			if ra[i] < rb[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}
