package bus

import "testing"

func TestLookalikeKey(t *testing.T) {
	same := [][2]string{
		{"tmi", "tm\u0456"}, {"Sam", "sam"}, {"agent1", "agentl"}, {"b0t", "bot"},
		{"a\u200bb", "ab"}, {"a\u00adb", "ab"}, {"x\u2010y", "x-y"},
	}
	for _, p := range same {
		if a, b := lookalikeKey(p[0]), lookalikeKey(p[1]); a != b {
			t.Errorf("lookalikeKey(%q)=%q != lookalikeKey(%q)=%q", p[0], a, p[1], b)
		}
	}
	diff := [][2]string{
		{"foo-bar", "foo.bar"}, {"foo-bar", "foobar"}, {"Борис", "Бодис"},
	}
	for _, p := range diff {
		if a, b := lookalikeKey(p[0]), lookalikeKey(p[1]); a == b {
			t.Errorf("lookalikeKey(%q) == lookalikeKey(%q) == %q", p[0], p[1], a)
		}
	}
}
