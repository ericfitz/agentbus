package mcpserver

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRegisterReturnsRules(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeRepoFile(t, dir, `{"identity":"Sam","rules_file":"docs/rules.md"}`)
	if err := os.MkdirAll(filepath.Join(dir, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "docs", "rules.md"), []byte("Post less.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cs := testSessionIn(t, dir)
	reg, _ := call(t, cs, "register", map[string]any{"name": "Sam"})
	if reg["rules"] != "Post less.\n" {
		t.Fatalf("rules = %v", reg["rules"])
	}
	if _, ok := reg["ignored_rules"]; ok {
		t.Fatalf("ignored_rules = %v", reg["ignored_rules"])
	}
}
