package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHarnessTableInvariants(t *testing.T) {
	names := map[string]bool{}
	paths := map[string]string{}
	claim := func(h harness, p string) {
		t.Helper()
		if p == "" {
			t.Errorf("%s: empty path", h.name)
			return
		}
		if other, ok := paths[p]; ok {
			t.Errorf("path %s used by both %s and %s", p, other, h.name)
		}
		paths[p] = h.name
	}
	for _, h := range harnesses {
		if h.name == "" || names[h.name] {
			t.Errorf("harness name %q is empty or duplicated", h.name)
		}
		names[h.name] = true
		if h.title == "" || len(h.dirs) == 0 {
			t.Errorf("%s: title and dir must be set", h.name)
		}
		wantFormat := hookFormatNested
		if h.name == "antigravity" {
			wantFormat = hookFormatAntigravity
		}
		if h.hookFormat != wantFormat {
			t.Errorf("%s: hookFormat = %d, want %d", h.name, h.hookFormat, wantFormat)
		}
		if h.mcp.cli == "" || len(h.mcp.add) == 0 || len(h.mcp.remove) == 0 || h.mcp.configFile == "" {
			t.Errorf("%s: incomplete mcp spec %+v", h.name, h.mcp)
		}
		if len(h.hooks) > 0 {
			claim(h, h.hookFile)
		}
		for _, f := range h.files {
			claim(h, f.path)
		}
	}
	if len(harnesses) == 0 {
		t.Fatal("no harnesses")
	}
}

func TestHarnessNameList(t *testing.T) {
	if got := harnessNameList(); got != "claude, codex, grok, or antigravity" {
		t.Errorf("harnessNameList() = %q", got)
	}
	if err := validHarness("cursor"); err == nil || err.Error() != `--harness must be claude, codex, grok, or antigravity, got "cursor"` {
		t.Errorf("validHarness(cursor) = %v", err)
	}
	if err := validHarness(""); err != nil {
		t.Errorf("validHarness(\"\") = %v", err)
	}
	if err := validHarness("grok"); err != nil {
		t.Errorf("validHarness(grok) = %v", err)
	}
}

func TestHarnessTablePathsAreRelativeSlashForm(t *testing.T) {
	check := func(h harness, what, p string) {
		t.Helper()
		if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, `\`) || filepath.IsAbs(p) || filepath.VolumeName(p) != "" {
			t.Errorf("%s: %s %q must be relative and slash-form", h.name, what, p)
		}
		for _, part := range strings.Split(p, "/") {
			if part == ".." {
				t.Errorf("%s: %s %q must not contain ..", h.name, what, p)
			}
		}
	}
	for _, h := range harnesses {
		for _, d := range h.dirs {
			check(h, "dir", d)
		}
		if h.configRoot != "" {
			check(h, "configRoot", h.configRoot)
		}
		check(h, "hookFile", h.hookFile)
		check(h, "mcp.configFile", h.mcp.configFile)
		for _, f := range h.files {
			check(h, "file path", f.path)
		}
	}
	if got := strings.Join(harnessNames(), ","); got != "claude,codex,grok,antigravity" {
		t.Errorf("harnessNames() = %s", got)
	}
}

func TestNoHarnessMessage(t *testing.T) {
	home := t.TempDir()
	in := &initer{InitOptions: InitOptions{Home: home}}
	want := "no harness found (no " + filepath.Join(home, ".claude") + ", " + filepath.Join(home, ".codex") +
		", " + filepath.Join(home, ".grok") + ", " + filepath.Join(home, ".gemini", "antigravity-cli") +
		", " + filepath.Join(home, ".gemini", "antigravity") + ", or " + filepath.Join(home, ".gemini", "antigravity-ide") +
		"); use --harness claude|codex|grok|antigravity to force one"
	if got := in.noHarnessMessage(); got != want {
		t.Errorf("noHarnessMessage() = %q, want %q", got, want)
	}
}

func TestRepoWarningListsMCPConfigFiles(t *testing.T) {
	home, cwd := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(cwd, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	f := &fakeHarness{home: home}
	o := initOpts(t, home, f)
	o.Cwd, o.DryRun = cwd, true
	var out bytes.Buffer
	_ = Config(o, &out) // only the warning line matters here
	want := "warning: no agentbus MCP entry found in ~/.claude.json, ~/.codex/config.toml, ~/.grok/config.toml, or ~/.gemini/config/mcp_config.json; run `agentbus install` first\n"
	if !strings.Contains(out.String(), want) {
		t.Errorf("output lacks %q:\n%s", want, out.String())
	}
}

func TestJSONMCPPresent(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"antigravity agy mcp add", `{"mcpServers":{"agentbus":{"command":"agentbus","args":["mcp"],"disabled":false}}}`, true},
		{"claude entry with type and env", `{"mcpServers":{"agentbus":{"type":"stdio","command":"agentbus","args":["mcp"],"env":{}}}}`, true},
		{"disabled", `{"mcpServers":{"agentbus":{"command":"agentbus","args":["mcp"],"disabled":true}}}`, false},
		{"other args", `{"mcpServers":{"agentbus":{"command":"agentbus","args":["serve"]}}}`, false},
		{"missing key", `{"mcpServers":{"other":{"command":"agentbus","args":["mcp"]}}}`, false},
		{"invalid json", `{"mcpServers":`, false},
		{"null body", `null`, false},
		{"null mcpServers", `{"mcpServers":null}`, false},
	}
	for _, c := range cases {
		if got := jsonMCPPresent([]byte(c.body)); got != c.want {
			t.Errorf("%s: jsonMCPPresent = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestRemoveEmptyParentsStopsAtConfigRoot(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".gemini", "config")
	leaf := filepath.Join(root, "skills", "using-agentbus")
	if err := os.MkdirAll(leaf, 0o755); err != nil {
		t.Fatal(err)
	}
	in := &initer{InitOptions: InitOptions{Home: home}}
	in.removeEmptyParents(filepath.Join(leaf, "SKILL.md"), root)
	if _, err := os.Stat(filepath.Join(root, "skills")); !os.IsNotExist(err) {
		t.Errorf("skills should be removed, stat err = %v", err)
	}
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		t.Errorf("config root must remain: %v", err)
	}

	// stop == "" keeps today's rule: stop at the directory directly under home.
	deep := filepath.Join(home, ".claude", "skills", "using-agentbus")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	in.removeEmptyParents(filepath.Join(deep, "SKILL.md"), "")
	if _, err := os.Stat(filepath.Join(home, ".claude", "skills")); !os.IsNotExist(err) {
		t.Errorf("skills should be removed, stat err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".claude")); err != nil {
		t.Errorf(".claude must remain: %v", err)
	}
}

func TestWantsAnyDetectDir(t *testing.T) {
	home := t.TempDir()
	h := harness{name: "multi", dirs: []string{".one", ".two"}}
	in := &initer{InitOptions: InitOptions{Home: home}}
	if in.wants(h) {
		t.Error("wanted with no directory present")
	}
	if err := os.MkdirAll(filepath.Join(home, ".two"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !in.wants(h) {
		t.Error("not wanted although the second directory exists")
	}
	in.Harness = "other"
	if in.wants(h) {
		t.Error("--harness other must exclude multi")
	}
	// A harness named by the flag is wanted with none of its directories.
	forced := &initer{InitOptions: InitOptions{Home: t.TempDir(), Harness: "multi"}}
	if !forced.wants(h) {
		t.Error("--harness multi must select multi with no directory present")
	}
}
