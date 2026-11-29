package mcpserver

import "testing"

func TestNormalizeVersion(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"", "dev"},
		{"  ", "dev"},
		{"dev", "dev"},
		{"1.23.0", "1.23.0"},
		{"1.22.0-3-gabc1234", "1.22.0-3-gabc1234"},
	} {
		t.Run(c.in, func(t *testing.T) {
			if got := normalizeVersion(c.in); got != c.want {
				t.Fatalf("normalizeVersion(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}
