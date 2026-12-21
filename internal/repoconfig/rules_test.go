package repoconfig

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// rulesRoot builds a repository root (with .git) whose agentbus.json names
// rulesFile. An "outside.md" file beside the root holds a secret.
func rulesRoot(t *testing.T, rulesFile any) (root string, f *File) {
	t.Helper()
	parent := t.TempDir()
	root = filepath.Join(parent, "repo")
	for _, d := range []string{".git", ".local", "docs"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(parent, "outside.md"), []byte("SECRET-OUTSIDE"), 0o600); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{"identity": "Sam", "rules_file": rulesFile})
	if err := os.WriteFile(filepath.Join(root, ".local", "agentbus.json"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	return root, f
}

func put(t *testing.T, path string, data []byte, perm os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, data, perm); err != nil {
		t.Fatal(err)
	}
}

func TestRulesReadsFileInsideRoot(t *testing.T) {
	root, f := rulesRoot(t, "docs/rules.md")
	want := strings.Repeat("a", MaxRulesBytes)
	if err := os.WriteFile(filepath.Join(root, "docs", "rules.md"), []byte(want), 0o600); err != nil {
		t.Fatal(err)
	}
	if text, problem := f.Rules(); text != want || problem != "" {
		t.Fatalf("Rules() = %d bytes, %q", len(text), problem)
	}
}

func writeRules(body string) func(t *testing.T, root string) {
	return func(t *testing.T, root string) { put(t, filepath.Join(root, "docs", "r.md"), []byte(body), 0o600) }
}

func writeAt(rel string) func(t *testing.T, root string) {
	return func(t *testing.T, root string) { put(t, filepath.Join(root, rel), []byte("x"), 0o600) }
}

func TestRulesStripsLeadingBOM(t *testing.T) {
	root, f := rulesRoot(t, "docs/rules.md")
	put(t, filepath.Join(root, "docs", "rules.md"), []byte("\uFEFFPost less.\n"), 0o600)
	if text, problem := f.Rules(); text != "Post less.\n" || problem != "" {
		t.Fatalf("Rules() = %q, %q", text, problem)
	}
}

func TestRulesFailsClosed(t *testing.T) { // security: containment, caps, hidden text
	for name, tc := range map[string]struct {
		value    func(root string) string
		setup    func(t *testing.T, root string)
		fragment string
	}{
		"absolute": {value: func(root string) string { return filepath.Join(filepath.Dir(root), "outside.md") }, fragment: "inside"},
		"dotdot":   {value: func(string) string { return "../outside.md" }, fragment: "inside"},
		"symlink": {
			value: func(string) string { return "docs/escape.md" },
			setup: func(t *testing.T, root string) {
				if err := os.Symlink("../../outside.md", filepath.Join(root, "docs", "escape.md")); err != nil {
					t.Skip("no symlinks:", err)
				}
			},
		},
		"too big": {
			value: func(string) string { return "docs/r.md" },
			setup: func(t *testing.T, root string) {
				put(t, filepath.Join(root, "docs", "r.md"), []byte(strings.Repeat("a", MaxRulesBytes+1)), 0o600)
			},
			fragment: "8192",
		},
		"escape char": {
			value: func(string) string { return "docs/r.md" },
			setup: func(t *testing.T, root string) {
				put(t, filepath.Join(root, "docs", "r.md"), []byte("rules\x1b[8mhidden"), 0o600)
			},
			fragment: "invisible",
		},
		"format char":   {value: func(string) string { return "docs/r.md" }, setup: writeRules("a\u200Bb"), fragment: "invisible"},
		"variation sel": {value: func(string) string { return "docs/r.md" }, setup: writeRules("a\uFE0Fb"), fragment: "invisible"},
		"vs supplement": {value: func(string) string { return "docs/r.md" }, setup: writeRules("a\U000E0100b"), fragment: "invisible"},
		"inner bom":     {value: func(string) string { return "docs/r.md" }, setup: writeRules("a\uFEFFb"), fragment: "invisible"},
		"tag block":     {value: func(string) string { return "docs/r.md" }, setup: writeRules("a\U000E0002b"), fragment: "invisible"},
		"git dir":       {value: func(string) string { return ".git/config" }, setup: writeAt(".git/config"), fragment: "must not be inside"},
		"git dotdot":    {value: func(string) string { return "a/../.git/config" }, setup: writeAt(".git/config"), fragment: "must not be inside"},
		"git dot":       {value: func(string) string { return "./.git/config" }, setup: writeAt(".git/config"), fragment: "must not be inside"},
		"git case":      {value: func(string) string { return ".GIT/config" }, setup: writeAt(".git/config"), fragment: "must not be inside"},
		"local dir":     {value: func(string) string { return ".local/agentbus.json" }, fragment: "must not be inside"},
	} {
		t.Run(name, func(t *testing.T) {
			root, _ := rulesRoot(t, "x")
			if tc.setup != nil {
				tc.setup(t, root)
			}
			body, _ := json.Marshal(map[string]any{"identity": "Sam", "rules_file": tc.value(root)})
			put(t, filepath.Join(root, ".local", "agentbus.json"), body, 0o600)
			f, err := Load(root)
			if err != nil {
				t.Fatal(err)
			}
			text, problem := f.Rules()
			if text != "" || problem == "" || !strings.Contains(problem, tc.fragment) || strings.Contains(problem, "SECRET-OUTSIDE") {
				t.Fatalf("Rules() = %q, %q", text, problem)
			}
		})
	}
}
