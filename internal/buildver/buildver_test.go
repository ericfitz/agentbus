package buildver

import (
	"fmt"
	"testing"
)

func TestCompare(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.22.0", "1.21.9", 1},
		{"1.22.0-3-gabc", "1.22.0", 1},
		{"1.22.0-3-gabc", "1.23.0", -1},
		{"1.22.0-10-gabc", "1.22.0-9-gdef", 1},
		{"1.22.0-3-gabc-dirty", "1.22.0-3-gabc", 0},
		{"dev", "1.0.0", -1},
		{"", "dev", 0},
		{"2.0.0-rc1", "1.0.0", -1},
		{"garbage", "0.0.1", -1},
		{"v1.22.0", "1.22.0", 0},
		{"1.0.0", "garbage", 1},
		// No commit count, or a two-part core: unstamped.
		{"1.22.0-gabc", "0.0.1", -1},
		{"1.22-3-gabc", "0.0.1", -1},
	}
	for _, c := range cases {
		t.Run(fmt.Sprintf("%q vs %q", c.a, c.b), func(t *testing.T) {
			if got := Compare(c.a, c.b); got != c.want {
				t.Errorf("Compare(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
			}
		})
	}
}

func TestStamped(t *testing.T) {
	cases := []struct {
		v    string
		want bool
	}{
		{"1.22.0", true}, {"1.22.0-3-gabc", true},
		{"dev", false}, {"", false}, {"2.0.0-rc1", false},
		{"1.22.0-3-gabc-dirty", true}, {"1.22.0-dirty", true}, {"v1.22.0", true},
		// Atoi overflow is unstamped, not a panic or a wrapped rank.
		{"99999999999999999999.0.0", false},
		// Malformed describe strings are unstamped.
		{"1.2.3-4", false}, {"1.2.3-4-gXYZ", false}, {"1.2.3-dirty-dirty", false},
		{"1.2.3\n", false}, {"1.2.3-4-gabc-dirty-x", false},
		{"1.22.0-gabc", false}, {"1.22-3-gabc", false},
	}
	for _, c := range cases {
		t.Run(fmt.Sprintf("%q", c.v), func(t *testing.T) {
			if got := Stamped(c.v); got != c.want {
				t.Errorf("Stamped(%q) = %v, want %v", c.v, got, c.want)
			}
		})
	}
}
