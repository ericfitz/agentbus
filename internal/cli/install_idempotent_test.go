package cli

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// snapshotHome records every file under home with its content and mtime.
func snapshotHome(t *testing.T, home string) map[string]string {
	t.Helper()
	snap := map[string]string{}
	err := filepath.WalkDir(home, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		body, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		snap[p] = info.ModTime().UTC().Format(time.RFC3339Nano) + "\n" + string(body)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

// ageHome moves every file's mtime an hour back, so any rewrite shows up as
// a changed mtime even on filesystems with coarse timestamps.
func ageHome(t *testing.T, home string) {
	t.Helper()
	past := time.Now().Add(-time.Hour)
	err := filepath.WalkDir(home, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		return os.Chtimes(p, past, past)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A second install over a correct configuration must touch nothing: no
// harness CLI call (codex mcp remove/add rewrites config.toml) and no file
// write. Codex asks to re-trust hooks when its config files change.
func TestInstallRerunTouchesNothing(t *testing.T) {
	for _, harness := range []string{"", "claude", "codex", "grok", "antigravity"} {
		t.Run("harness="+harness, func(t *testing.T) {
			home := t.TempDir()
			f := &fakeHarness{home: home}
			for _, d := range []string{".claude", ".codex", ".grok", ".gemini/antigravity-cli"} {
				if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			o := initOpts(t, home, f)
			o.Harness = harness
			var out bytes.Buffer
			if err := Install(o, &out); err != nil {
				t.Fatal(err, out.String())
			}
			ageHome(t, home)
			before := snapshotHome(t, home)
			f.calls = nil
			out.Reset()
			if err := Install(o, &out); err != nil {
				t.Fatal(err, out.String())
			}
			if len(f.calls) != 0 {
				t.Errorf("rerun ran harness CLIs:\n%s", strings.Join(f.calls, "\n"))
			}
			after := snapshotHome(t, home)
			for p, v := range after {
				if before[p] != v {
					t.Errorf("rerun changed %s", p)
				}
			}
			for p := range before {
				if _, ok := after[p]; !ok {
					t.Errorf("rerun removed %s", p)
				}
			}
			if strings.Contains(out.String(), "updated ") || strings.Contains(out.String(), "wrote ") {
				t.Errorf("rerun reports writes:\n%s", out.String())
			}
			if !strings.Contains(out.String(), "already registered") {
				t.Errorf("rerun should report the existing MCP entry:\n%s", out.String())
			}

			// A dry run over a correct configuration reports nothing to do.
			f.calls = nil
			out.Reset()
			o.DryRun = true
			if err := Install(o, &out); err != nil {
				t.Fatal(err, out.String())
			}
			if strings.Contains(out.String(), "would") {
				t.Errorf("dry rerun reports work:\n%s", out.String())
			}
		})
	}
}

// The configurations the real CLIs write must count as present.
func TestInstallRecognizesRealCLIEntries(t *testing.T) {
	home := t.TempDir()
	f := &fakeHarness{home: home}
	files := map[string]string{
		".claude.json":       `{"numStartups":3,"mcpServers":{"agentbus":{"type":"stdio","command":"agentbus","args":["mcp"],"env":{}}}}`,
		".codex/config.toml": "model = \"gpt-5\"\n\n[mcp_servers.agentbus]\ntool_timeout_sec = 300\ncommand = \"agentbus\"\nargs = [\"mcp\"]\n\n[hooks.state]\n",
		".grok/config.toml":  "[mcp_servers.agentbus]\ncommand = \"agentbus\"\nargs = [ \"mcp\" ]\nenabled = true\n",
	}
	for rel, body := range files {
		p := filepath.Join(home, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	if err := Install(initOpts(t, home, f), &out); err != nil {
		t.Fatal(err, out.String())
	}
	if len(f.calls) != 0 {
		t.Fatalf("ran harness CLIs over present entries:\n%s", strings.Join(f.calls, "\n"))
	}
	for rel, body := range files {
		got, _ := os.ReadFile(filepath.Join(home, rel))
		if string(got) != body {
			t.Errorf("%s changed:\n%s", rel, got)
		}
	}
}

// Entries that are missing, wrong or disabled are re-registered; a present
// Codex entry without the timeout gets only the timeout line.
func TestInstallRepairsWrongEntries(t *testing.T) {
	cases := []struct {
		name, harness, rel, body string
		wantCalls                bool
	}{
		{"codex wrong args", "codex", ".codex/config.toml", "[mcp_servers.agentbus]\ncommand = \"agentbus\"\nargs = [\"serve\"]\ntool_timeout_sec = 300\n", true},
		{"codex wrong command", "codex", ".codex/config.toml", "[mcp_servers.agentbus]\ncommand = \"/old/agentbus\"\nargs = [\"mcp\"]\ntool_timeout_sec = 300\n", true},
		{"codex disabled", "codex", ".codex/config.toml", "[mcp_servers.agentbus]\ncommand = \"agentbus\"\nargs = [\"mcp\"]\nenabled = false\ntool_timeout_sec = 300\n", true},
		{"codex other server only", "codex", ".codex/config.toml", "[mcp_servers.agentbus2]\ncommand = \"agentbus\"\nargs = [\"mcp\"]\n", true},
		{"codex missing timeout", "codex", ".codex/config.toml", "[mcp_servers.agentbus]\ncommand = \"agentbus\"\nargs = [\"mcp\"]\n", false},
		{"grok disabled", "grok", ".grok/config.toml", "[mcp_servers.agentbus]\ncommand = \"agentbus\"\nargs = [\"mcp\"]\nenabled = false\n", true},
		{"claude wrong args", "claude", ".claude.json", `{"mcpServers":{"agentbus":{"command":"agentbus","args":["serve"]}}}`, true},
		{"claude malformed", "claude", ".claude.json", `{"mcpServers":`, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			f := &fakeHarness{home: home}
			p := filepath.Join(home, c.rel)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(c.body), 0o644); err != nil {
				t.Fatal(err)
			}
			o := initOpts(t, home, f)
			o.Harness = c.harness
			var out bytes.Buffer
			if err := Install(o, &out); err != nil {
				t.Fatal(err, out.String())
			}
			if got := len(f.calls) > 0; got != c.wantCalls {
				t.Fatalf("ran CLIs = %v, want %v:\n%s", got, c.wantCalls, strings.Join(f.calls, "\n"))
			}
			if c.name == "codex missing timeout" {
				got, _ := os.ReadFile(p)
				if !strings.Contains(string(got), "[mcp_servers.agentbus]\ntool_timeout_sec = 300\n") {
					t.Fatalf("timeout not added:\n%s", got)
				}
			}
		})
	}
}

// A first install writes each hooks file once, not once per hook.
func TestInstallWritesHooksFileOnce(t *testing.T) {
	home := t.TempDir()
	f := &fakeHarness{home: home}
	o := initOpts(t, home, f)
	o.Harness = "codex"
	hooks := filepath.Join(home, ".codex", "hooks.json")
	if err := os.MkdirAll(filepath.Dir(hooks), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hooks, []byte(`{"hooks":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := Install(o, &out); err != nil {
		t.Fatal(err, out.String())
	}
	n := 0
	for _, l := range strings.Split(out.String(), "\n") {
		if strings.Contains(l, hooks) {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("hooks.json reported %d times:\n%s", n, out.String())
	}
	bak, _ := os.ReadFile(hooks + ".bak")
	if string(bak) != `{"hooks":{}}` {
		t.Fatalf("backup is not the original file: %s", bak)
	}
	m := readJSON(t, hooks)
	for _, ev := range []string{"SessionStart", "Stop", "UserPromptSubmit"} {
		if got := hookCommands(m, ev); len(got) != 1 {
			t.Fatalf("%s hooks = %v", ev, got)
		}
	}
}

// Updating an existing file keeps its permissions: ~/.codex/config.toml is
// 0600 and must not become world-readable when install adds the timeout.
func TestInstallKeepsFileMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits")
	}
	home := t.TempDir()
	f := &fakeHarness{home: home}
	p := filepath.Join(home, ".codex", "config.toml")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("[mcp_servers.agentbus]\ncommand = \"agentbus\"\nargs = [\"mcp\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	o := initOpts(t, home, f)
	o.Harness = "codex"
	var out bytes.Buffer
	if err := Install(o, &out); err != nil {
		t.Fatal(err, out.String())
	}
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("config.toml mode = %v, want 0600", info.Mode().Perm())
	}
	if body, _ := os.ReadFile(p); !strings.Contains(string(body), "tool_timeout_sec = 300") {
		t.Fatalf("timeout not added:\n%s", body)
	}
}
