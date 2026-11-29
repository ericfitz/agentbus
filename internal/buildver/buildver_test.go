package buildver

import "testing"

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
	}
	for _, c := range cases {
		if got := Compare(c.a, c.b); got != c.want {
			t.Errorf("Compare(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestStamped(t *testing.T) {
	for v, want := range map[string]bool{
		"1.22.0": true, "1.22.0-3-gabc": true,
		"dev": false, "": false, "2.0.0-rc1": false,
		"1.22.0-3-gabc-dirty": true, "1.22.0-dirty": true, "v1.22.0": true,
		// Atoi overflow is unstamped, not a panic or a wrapped rank.
		"99999999999999999999.0.0": false,
		// Malformed describe strings are unstamped.
		"1.2.3-4": false, "1.2.3-4-gXYZ": false, "1.2.3-dirty-dirty": false,
		"1.2.3\n": false, "1.2.3-4-gabc-dirty-x": false,
	} {
		if got := Stamped(v); got != want {
			t.Errorf("Stamped(%q) = %v, want %v", v, got, want)
		}
	}
}
