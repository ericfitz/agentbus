package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
)

// fakeHarness records CLI invocations and simulates each `mcp add` writing
// its config file the way the real CLI does.
type fakeHarness struct {
	home  string
	calls []string
}

func (f *fakeHarness) lookPath(name string) (string, error) { return "/fake/" + name, nil }

func (f *fakeHarness) run(name string, args ...string) error {
	f.calls = append(f.calls, name+" "+strings.Join(args, " "))
	if len(args) < 2 || args[1] != "add" {
		return nil
	}
	appendTo := func(p, s string) error {
		_ = os.MkdirAll(filepath.Dir(p), 0o755) // the real CLI creates its directory
		old, _ := os.ReadFile(p)
		return os.WriteFile(p, append(old, s...), 0o644)
	}
	switch name {
	case "codex":
		return appendTo(filepath.Join(f.home, ".codex", "config.toml"), "\n[mcp_servers.agentbus]\ncommand = \"agentbus\"\nargs = [\"mcp\"]\n")
	case "grok":
		return appendTo(filepath.Join(f.home, ".grok", "config.toml"), "\n[mcp_servers.agentbus]\ncommand = \"agentbus\"\nargs = [\"mcp\"]\nenabled = true\n")
	case "agy":
		p := filepath.Join(f.home, ".gemini", "config", "mcp_config.json")
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		return os.WriteFile(p, []byte(`{"mcpServers":{"agentbus":{"args":["mcp"],"command":"agentbus","disabled":false}}}`+"\n"), 0o644)
	case "claude":
		p := filepath.Join(f.home, ".claude.json")
		root := map[string]any{}
		if body, err := os.ReadFile(p); err == nil {
			_ = json.Unmarshal(body, &root)
		}
		servers, _ := root["mcpServers"].(map[string]any)
		if servers == nil {
			servers = map[string]any{}
		}
		servers["agentbus"] = map[string]any{"type": "stdio", "command": "agentbus", "args": []any{"mcp"}, "env": map[string]any{}}
		root["mcpServers"] = servers
		data, err := json.MarshalIndent(root, "", "  ")
		if err != nil {
			return err
		}
		return os.WriteFile(p, data, 0o644)
	}
	return nil
}

func initOpts(t *testing.T, home string, f *fakeHarness) InitOptions {
	t.Helper()
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	// OS is fixed so the fake LookPath (/fake/agentbus) never meets the
	// Windows PATH check; TestWindowsRequiresThisBinaryOnPath covers it.
	return InitOptions{Home: home, Cwd: t.TempDir(), LookPath: f.lookPath, Run: f.run, Config: cfg, OS: "linux", ConfigPath: filepath.Join(home, ".config", "agentbus", "config.json")}
}

func readJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return m
}

func sessionStartCommands(m map[string]any) []string { return hookCommands(m, "SessionStart") }

func hookCommands(m map[string]any, event string) []string {
	var out []string
	hooks, _ := m["hooks"].(map[string]any)
	starts, _ := hooks[event].([]any)
	for _, s := range starts {
		inner, _ := s.(map[string]any)["hooks"].([]any)
		for _, h := range inner {
			out = append(out, h.(map[string]any)["command"].(string))
		}
	}
	return out
}

func TestInstallConfiguresDetectedHarnessesAndIsIdempotent(t *testing.T) {
	home := t.TempDir()
	f := &fakeHarness{home: home}
	_ = os.MkdirAll(filepath.Join(home, ".claude"), 0o755)
	_ = os.MkdirAll(filepath.Join(home, ".codex"), 0o755)
	_ = os.MkdirAll(filepath.Join(home, ".grok"), 0o755)
	// Pre-existing settings with an unrelated hook must survive the merge.
	settings := filepath.Join(home, ".claude", "settings.json")
	_ = os.WriteFile(settings, []byte(`{"model":"opus","hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"echo hi"}]}],"Stop":[]}}`), 0o644)
	_ = os.WriteFile(filepath.Join(home, ".codex", "config.toml"), []byte("model = \"gpt-5\"\n"), 0o644)

	var out bytes.Buffer
	if err := Install(initOpts(t, home, f), &out); err != nil {
		t.Fatal(err, out.String())
	}
	want := []string{
		"claude mcp remove -s user agentbus",
		"claude mcp add -s user agentbus -- agentbus mcp",
		"codex mcp remove agentbus",
		"codex mcp add agentbus -- agentbus mcp",
		"grok mcp remove --scope user agentbus",
		"grok mcp add --scope user agentbus -- agentbus mcp",
	}
	if strings.Join(f.calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("calls:\n%s", strings.Join(f.calls, "\n"))
	}
	m := readJSON(t, settings)
	if m["model"] != "opus" || m["hooks"].(map[string]any)["Stop"] == nil {
		t.Fatalf("unrelated settings lost: %v", m)
	}
	if got := sessionStartCommands(m); len(got) != 2 || got[0] != "echo hi" || got[1] != "agentbus identity" {
		t.Fatalf("SessionStart commands = %v", got)
	}
	if _, err := os.Stat(settings + ".bak"); err != nil {
		t.Fatal("no backup of settings.json:", err)
	}
	if got := sessionStartCommands(readJSON(t, filepath.Join(home, ".codex", "hooks.json"))); len(got) != 1 || got[0] != "agentbus identity" {
		t.Fatalf("codex hooks = %v", got)
	}
	// Every harness gets the Stop hook; Grok gets no SessionStart hook
	// because it ignores that event's stdout.
	grokHooks := readJSON(t, filepath.Join(home, ".grok", "hooks", "agentbus.json"))
	if got := sessionStartCommands(grokHooks); len(got) != 0 {
		t.Fatalf("grok SessionStart hooks = %v", got)
	}
	wantStop := map[string]string{"claude": "agentbus stop-hook -format claude", "codex": "agentbus stop-hook -format codex", "grok": "agentbus stop-hook"}
	for name, cfg := range map[string]map[string]any{"claude": m, "codex": readJSON(t, filepath.Join(home, ".codex", "hooks.json")), "grok": grokHooks} {
		if got := hookCommands(cfg, "Stop"); len(got) != 1 || got[0] != wantStop[name] {
			t.Fatalf("%s Stop hooks = %v", name, got)
		}
	}
	// Every harness gets the unpark hook (ADR 0025 decision 3).
	for name, cfg := range map[string]map[string]any{"claude": m, "codex": readJSON(t, filepath.Join(home, ".codex", "hooks.json")), "grok": grokHooks} {
		want := "agentbus unpark"
		if name == "codex" {
			want = "agentbus unpark -format codex"
		}
		if got := hookCommands(cfg, "UserPromptSubmit"); len(got) != 1 || got[0] != want {
			t.Fatalf("%s UserPromptSubmit hooks = %v", name, got)
		}
	}
	// Claude Code and Codex get the SubagentStart hook, only Claude Code the
	// SubagentStop one (ADR 0016).
	codexHooks := readJSON(t, filepath.Join(home, ".codex", "hooks.json"))
	for name, cfg := range map[string]map[string]any{"claude": m, "codex": codexHooks} {
		if got := hookCommands(cfg, "SubagentStart"); len(got) != 1 || got[0] != "agentbus subagent-hook" {
			t.Fatalf("%s SubagentStart hooks = %v", name, got)
		}
	}
	if got := hookCommands(grokHooks, "SubagentStart"); len(got) != 0 {
		t.Fatalf("grok SubagentStart hooks = %v", got)
	}
	if got := hookCommands(codexHooks, "SubagentStop"); len(got) != 0 {
		t.Fatalf("codex SubagentStop hooks = %v", got)
	}
	toml, _ := os.ReadFile(filepath.Join(home, ".codex", "config.toml"))
	if !strings.Contains(string(toml), "[mcp_servers.agentbus]\ntool_timeout_sec = 300\n") || !strings.HasPrefix(string(toml), "model = \"gpt-5\"") {
		t.Fatalf("config.toml:\n%s", toml)
	}
	prompt, err := os.ReadFile(filepath.Join(home, ".codex", "prompts", "agentbus.md"))
	if err != nil || !strings.Contains(string(prompt), "$ARGUMENTS") || !strings.Contains(string(prompt), "agentbus config") {
		t.Fatalf("codex prompt: %v\n%s", err, prompt)
	}
	// The using-agentbus skill lands in each harness's personal skills dir,
	// reference files included.
	for _, p := range []string{".claude/skills/using-agentbus/SKILL.md", ".agents/skills/using-agentbus/SKILL.md", ".grok/skills/using-agentbus/SKILL.md"} {
		skill, err := os.ReadFile(filepath.Join(home, p))
		if err != nil || !strings.HasPrefix(string(skill), "---\nname: using-agentbus\n") || !strings.Contains(string(skill), "memory/<repo>") || !strings.Contains(string(skill), "`subject`") {
			t.Fatalf("skill %s: %v\n%s", p, err, skill)
		}
		for _, ref := range []string{"codex.md", "upgrades.md", "tag-vocabulary.md", "task-example.md"} {
			if r := filepath.Join(home, filepath.Dir(p), "references", ref); !exists(r) {
				t.Errorf("%s missing", r)
			}
		}
	}
	command, err := os.ReadFile(filepath.Join(home, ".grok", "commands", "agentbus.md"))
	if err != nil || !strings.Contains(string(command), "$ARGUMENTS") || !strings.Contains(string(command), "agentbus config") {
		t.Fatalf("grok command: %v\n%s", err, command)
	}
	rule, err := os.ReadFile(filepath.Join(home, ".grok", "rules", "agentbus.md"))
	if err != nil || !strings.Contains(string(rule), "agentbus identity") || !strings.Contains(string(rule), "using-agentbus") {
		t.Fatalf("grok rule: %v\n%s", err, rule)
	}

	// Second run: hooks and timeout are not duplicated.
	out.Reset()
	if err := Install(initOpts(t, home, f), &out); err != nil {
		t.Fatal(err)
	}
	if got := sessionStartCommands(readJSON(t, settings)); len(got) != 2 {
		t.Fatalf("hook duplicated on rerun: %v", got)
	}
	if got := hookCommands(readJSON(t, settings), "Stop"); len(got) != 1 {
		t.Fatalf("Stop hook duplicated on rerun: %v", got)
	}
	if got := hookCommands(readJSON(t, settings), "SubagentStart"); len(got) != 1 {
		t.Fatalf("SubagentStart hook duplicated on rerun: %v", got)
	}
	for name, p := range map[string]string{"claude": settings, "codex": filepath.Join(home, ".codex", "hooks.json"), "grok": filepath.Join(home, ".grok", "hooks", "agentbus.json")} {
		if got := hookCommands(readJSON(t, p), "UserPromptSubmit"); len(got) != 1 {
			t.Fatalf("%s UserPromptSubmit hook duplicated on rerun: %v", name, got)
		}
	}
	toml, _ = os.ReadFile(filepath.Join(home, ".codex", "config.toml"))
	if strings.Count(string(toml), "tool_timeout_sec") != 1 {
		t.Fatalf("timeout duplicated on rerun:\n%s", toml)
	}
	if !strings.Contains(out.String(), "already present") {
		t.Fatalf("rerun should report the existing hook:\n%s", out.String())
	}
}

func TestInstallSkipsAbsentHarnessUnlessForced(t *testing.T) {
	home := t.TempDir()
	f := &fakeHarness{home: home}
	_ = os.MkdirAll(filepath.Join(home, ".claude"), 0o755)
	var out bytes.Buffer
	if err := Install(initOpts(t, home, f), &out); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, ".codex")); err == nil {
		t.Fatal("codex configured without ~/.codex and without --harness codex")
	}
	for _, c := range f.calls {
		if strings.HasPrefix(c, "codex") || strings.HasPrefix(c, "grok") {
			t.Fatal("unconfigured harness CLI invoked:", c)
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".grok")); err == nil {
		t.Fatal("grok configured without ~/.grok and without --harness grok")
	}

	// --harness codex forces it even without the directory, and skips claude.
	f.calls = nil
	o := initOpts(t, home, f)
	o.Harness = "codex"
	if err := Install(o, &out); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, ".codex", "prompts", "agentbus.md")); err != nil {
		t.Fatal("--harness codex did not write the prompt file:", err)
	}
	for _, c := range f.calls {
		if strings.HasPrefix(c, "claude") {
			t.Fatal("claude CLI invoked under --harness codex:", c)
		}
	}

	// --harness grok forces it even without the directory, and skips the others.
	f.calls = nil
	out.Reset()
	o.Harness = "grok"
	if err := Install(o, &out); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, ".grok", "rules", "agentbus.md")); err != nil {
		t.Fatal("--harness grok did not write the user rule:", err)
	}
	for _, c := range f.calls {
		if strings.HasPrefix(c, "claude") || strings.HasPrefix(c, "codex") {
			t.Fatal("other harness CLI invoked under --harness grok:", c)
		}
	}
	o.Harness = "vim"
	if err := Install(o, &out); err == nil {
		t.Fatal("bad --harness accepted")
	}
}

func TestInstallWithoutCLIPrintsSnippet(t *testing.T) {
	home := t.TempDir()
	_ = os.MkdirAll(filepath.Join(home, ".claude"), 0o755)
	_ = os.MkdirAll(filepath.Join(home, ".grok"), 0o755)
	f := &fakeHarness{home: home}
	o := initOpts(t, home, f)
	o.LookPath = func(string) (string, error) { return "", os.ErrNotExist }
	var out bytes.Buffer
	if err := Install(o, &out); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 0 || !strings.Contains(out.String(), `"mcpServers"`) || !strings.Contains(out.String(), "~/.grok/config.toml") {
		t.Fatalf("calls=%v out:\n%s", f.calls, out.String())
	}
}

func TestInstallDryRunWritesNothing(t *testing.T) {
	home := t.TempDir()
	_ = os.MkdirAll(filepath.Join(home, ".claude"), 0o755)
	_ = os.MkdirAll(filepath.Join(home, ".codex"), 0o755)
	_ = os.MkdirAll(filepath.Join(home, ".grok"), 0o755)
	f := &fakeHarness{home: home}
	o := initOpts(t, home, f)
	o.DryRun = true
	var out bytes.Buffer
	if err := Install(o, &out); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 0 {
		t.Fatal("dry run invoked CLIs:", f.calls)
	}
	for _, p := range []string{".claude/settings.json", ".codex/hooks.json", ".codex/prompts/agentbus.md", ".grok/hooks/agentbus.json", ".claude/skills/using-agentbus/SKILL.md", ".agents/skills/using-agentbus/SKILL.md", ".grok/skills/using-agentbus/SKILL.md", ".grok/commands/agentbus.md", ".grok/rules/agentbus.md"} {
		if _, err := os.Stat(filepath.Join(home, p)); err == nil {
			t.Fatal("dry run wrote", p)
		}
	}
	if !strings.Contains(out.String(), "would ") || strings.Contains(out.String(), "registered") {
		t.Fatalf("dry run output:\n%s", out.String())
	}
}

func TestConfigInRepoWritesIdentityAndGitignore(t *testing.T) {
	home := t.TempDir()
	_ = os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"mcpServers":{"agentbus":{}}}`), 0o644)
	root := filepath.Join(t.TempDir(), "widgets")
	sub := filepath.Join(root, "pkg", "deep")
	_ = os.MkdirAll(filepath.Join(root, ".git"), 0o755)
	_ = os.MkdirAll(sub, 0o755)
	_ = os.WriteFile(filepath.Join(root, ".gitignore"), []byte("bin/"), 0o644) // no trailing newline

	f := &fakeHarness{home: home}
	o := initOpts(t, home, f)
	o.Cwd = sub
	var out bytes.Buffer
	if err := Config(o, &out); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 0 {
		t.Fatal("repo config touched harness CLIs:", f.calls)
	}
	id := readJSON(t, filepath.Join(root, ".local", "agentbus.json"))
	if id["identity"] != "widgets" || !strings.Contains(string(mustJSON(t, id["channels"])), `["general","memory","general/widgets","memory/widgets"]`) {
		t.Fatalf("identity file: %v", id)
	}
	if got := channelKinds(t, o.Config); got["general/widgets"] != "ordinary" || got["memory/widgets"] != "memory" {
		t.Fatalf("project channels not created on the bus: %v", got)
	}
	if _, ok := channelKinds(t, o.Config)["tasks/widgets"]; ok {
		t.Fatal("config must not create a per-repo task list (ADR 0013)")
	}
	gi, _ := os.ReadFile(filepath.Join(root, ".gitignore"))
	if string(gi) != "bin/\n.local/\n" {
		t.Fatalf(".gitignore = %q", gi)
	}
	if !strings.Contains(out.String(), "call the register tool now with the name parameter set to \"widgets\"") {
		t.Fatalf("no registration line:\n%s", out.String())
	}
	if strings.Contains(out.String(), "warning:") {
		t.Fatalf("warned although MCP is configured:\n%s", out.String())
	}

	// Rerun keeps the existing identity and does not duplicate the ignore.
	_ = os.WriteFile(filepath.Join(root, ".local", "agentbus.json"), []byte(`{"identity":"Sam"}`+"\n"), 0o644)
	out.Reset()
	if err := Config(o, &out); err != nil {
		t.Fatal(err)
	}
	gi, _ = os.ReadFile(filepath.Join(root, ".gitignore"))
	if strings.Count(string(gi), ".local/") != 1 || !strings.Contains(out.String(), "set to \"Sam\"") {
		t.Fatalf("rerun: gitignore=%q out=%s", gi, out.String())
	}
	if got := channelKinds(t, o.Config); got["general/Sam"] != "ordinary" || got["memory/Sam"] != "memory" {
		t.Fatalf("rerun did not create channels for the existing identity: %v", got)
	}

	// A Grok user config counts as the MCP server being configured.
	_ = os.Remove(filepath.Join(home, ".claude.json"))
	_ = os.MkdirAll(filepath.Join(home, ".grok"), 0o755)
	_ = os.WriteFile(filepath.Join(home, ".grok", "config.toml"), []byte("[mcp_servers.agentbus]\ncommand = \"agentbus\"\n"), 0o644)
	out.Reset()
	if err := Config(o, &out); err != nil || strings.Contains(out.String(), "warning:") {
		t.Fatalf("warned although Grok MCP is configured: %v\n%s", err, out.String())
	}

	// No MCP entry anywhere: warn, but still do the repo work.
	_ = os.RemoveAll(filepath.Join(home, ".grok"))
	out.Reset()
	if err := Config(o, &out); err != nil || !strings.Contains(out.String(), "agentbus install") {
		t.Fatalf("expected the not-configured warning: %v\n%s", err, out.String())
	}
}

// TestConfigRemovesTaskEntriesFromExistingFile (ADR 0013): config no longer
// creates a per-repo task list, and cleans a bare "tasks" or "tasks/..." entry a
// pre-ADR-0013 file already lists, reporting what it removed. Other entries
// are left alone.
func TestConfigRemovesTaskEntriesFromExistingFile(t *testing.T) {
	home := t.TempDir()
	_ = os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"mcpServers":{"agentbus":{}}}`), 0o644)
	root := filepath.Join(t.TempDir(), "widgets")
	_ = os.MkdirAll(filepath.Join(root, ".git"), 0o755)
	idPath := filepath.Join(root, ".local", "agentbus.json")
	_ = os.MkdirAll(filepath.Dir(idPath), 0o755)
	_ = os.WriteFile(idPath, []byte(`{"identity":"widgets","channels":["general","memory","tasks","tasks/widgets","reviews"]}`+"\n"), 0o644)

	f := &fakeHarness{home: home}
	o := initOpts(t, home, f)
	o.Cwd = root
	var out bytes.Buffer
	if err := Config(o, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "removed task-list entries") || !strings.Contains(out.String(), "tasks, tasks/widgets") {
		t.Fatalf("no removal line:\n%s", out.String())
	}
	id := readJSON(t, idPath)
	got := string(mustJSON(t, id["channels"]))
	if strings.Contains(got, `"tasks"`) || strings.Contains(got, `"tasks/widgets"`) {
		t.Fatalf("task entries survived: %s", got)
	}
	if !strings.Contains(got, `"reviews"`) || !strings.Contains(got, `"general/widgets"`) {
		t.Fatalf("unrelated entries lost: %s", got)
	}
	if _, ok := channelKinds(t, o.Config)["tasks/widgets"]; ok {
		t.Fatal("config must not create a per-repo task list (ADR 0013)")
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// channelKinds opens the bus at cfg and returns name -> kind for every channel.
func channelKinds(t *testing.T, cfg config.Config) map[string]string {
	t.Helper()
	b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	st, err := b.StatusReport()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, c := range st.Channels {
		out[c.Name] = c.Kind
	}
	return out
}

// The skill is embedded at build time, and release-build.yml builds the
// Windows binaries on Windows runners: a CRLF checkout there would ship
// CRLF in the installed SKILL.md. .gitattributes pins eol=lf.
func TestEmbeddedSkillHasLFLineEndings(t *testing.T) {
	if bytes.Contains(skillMD, []byte("\r")) {
		t.Fatal("embedded SKILL.md contains CR; check .gitattributes eol=lf")
	}
}

// On Windows, install and config refuse to run unless the agentbus on PATH is this
// binary: the harness configs start "agentbus" by name, so an unzipped
// agentbus.exe that is not on PATH (or an older copy that is) would leave
// every harness without a working MCP server.
func TestWindowsRequiresThisBinaryOnPath(t *testing.T) {
	dir := t.TempDir()
	self := filepath.Join(dir, "self", "agentbus.exe")
	other := filepath.Join(dir, "other", "agentbus.exe")
	for _, p := range []string{self, other} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmds := []struct {
		name  string
		run   func(InitOptions, io.Writer) error
		again string
	}{
		{"install", Install, "run agentbus install again"},
		{"config", Config, "run agentbus config again"},
	}
	for _, cmd := range cmds {
		for _, tc := range []struct {
			name, onPath, want string
		}{
			{"missing", "", "agentbus.exe is not on your PATH"},
			{"other copy", other, "is not this agentbus.exe"},
			{"this binary", self, ""},
		} {
			t.Run(cmd.name+"/"+tc.name, func(t *testing.T) {
				home := t.TempDir()
				f := &fakeHarness{home: home}
				o := initOpts(t, home, f)
				o.Cwd = t.TempDir() // not a git repository
				o.DryRun = true
				o.OS = "windows"
				o.Executable = func() (string, error) { return self, nil }
				o.LookPath = func(name string) (string, error) {
					if name == "agentbus" {
						if tc.onPath == "" {
							return "", exec.ErrNotFound
						}
						return tc.onPath, nil
					}
					return f.lookPath(name)
				}
				var out bytes.Buffer
				err := cmd.run(o, &out)
				if tc.want == "" {
					// Config outside a repository still gets past the PATH check.
					if err != nil && !errors.Is(err, ErrNotInRepo) {
						t.Fatalf("%s: %v", cmd.name, err)
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "install.ps1") || !strings.Contains(err.Error(), cmd.again) {
					t.Fatalf("%s error = %v, want %q, install.ps1 and %q", cmd.name, err, tc.want, cmd.again)
				}
				if out.Len() != 0 {
					t.Fatalf("%s wrote before refusing:\n%s", cmd.name, out.String())
				}
			})
		}
	}
}

// Other systems keep running install from anywhere (a Homebrew or install.sh
// binary is on PATH; a developer may run a fresh build).
func TestOffWindowsSkipsThePathCheck(t *testing.T) {
	home := t.TempDir()
	f := &fakeHarness{home: home}
	o := initOpts(t, home, f)
	o.Cwd = t.TempDir()
	o.DryRun = true
	o.OS = "darwin"
	o.LookPath = func(name string) (string, error) {
		if name == "agentbus" {
			return "", exec.ErrNotFound
		}
		return f.lookPath(name)
	}
	if err := Install(o, io.Discard); err != nil {
		t.Fatalf("Install: %v", err)
	}
}

func TestConfigOutsideRepo(t *testing.T) {
	home := t.TempDir()
	f := &fakeHarness{home: home}
	o := initOpts(t, home, f) // Cwd is a temp dir with no .git
	var out bytes.Buffer
	err := Config(o, &out)
	if !errors.Is(err, ErrNotInRepo) {
		t.Fatalf("Config error = %v, want ErrNotInRepo", err)
	}
	if out.Len() != 0 || len(f.calls) != 0 {
		t.Fatalf("Config wrote before refusing: %q calls=%v", out.String(), f.calls)
	}
}

func TestInstallInsideRepo(t *testing.T) {
	home := t.TempDir()
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, ".git"), 0o755)
	_ = os.MkdirAll(filepath.Join(home, ".claude"), 0o755)
	f := &fakeHarness{home: home}
	o := initOpts(t, home, f)
	o.Cwd = root
	var out bytes.Buffer
	if err := Install(o, &out); err != nil {
		t.Fatal(err, out.String())
	}
	if _, err := os.Stat(filepath.Join(home, ".claude", "settings.json")); err != nil {
		t.Fatal("global step did not run:", err)
	}
	if _, err := os.Stat(filepath.Join(root, ".local", "agentbus.json")); err == nil {
		t.Fatal("install created the repository identity file")
	}
}

func TestConfigFromSubdirectory(t *testing.T) {
	home := t.TempDir()
	root := t.TempDir()
	sub := filepath.Join(root, "a", "b")
	_ = os.MkdirAll(filepath.Join(root, ".git"), 0o755)
	_ = os.MkdirAll(sub, 0o755)
	f := &fakeHarness{home: home}
	o := initOpts(t, home, f)
	o.Cwd = sub
	if err := Config(o, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, ".local", "agentbus.json")); err != nil {
		t.Fatal("identity file not at the repository root:", err)
	}
}

// repoWithIdentity makes a git repository named name whose identity file was
// written by Config, plus an unrelated .local/other.json.
func repoWithIdentity(t *testing.T, name string) (root string, o InitOptions) {
	t.Helper()
	home := t.TempDir()
	root = filepath.Join(t.TempDir(), name)
	_ = os.MkdirAll(filepath.Join(root, ".git"), 0o755)
	f := &fakeHarness{home: home}
	o = initOpts(t, home, f)
	o.Cwd = root
	if err := Config(o, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".local", "other.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	return root, o
}

func TestConfigRemoveRoundTrip(t *testing.T) {
	root, o := repoWithIdentity(t, "widgets")
	idPath := filepath.Join(root, ".local", "agentbus.json")
	o.Remove = true
	var out bytes.Buffer
	if err := Config(o, &out); err != nil {
		t.Fatal(err, out.String())
	}
	if _, err := os.Stat(idPath); !os.IsNotExist(err) {
		t.Fatalf("identity file still present: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, ".local", "other.json")); err != nil {
		t.Fatal("other.json was touched:", err)
	}
	gi, _ := os.ReadFile(filepath.Join(root, ".gitignore"))
	if !strings.Contains(string(gi), ".local/") {
		t.Fatalf(".gitignore lost .local/: %q", gi)
	}
	for _, want := range []string{idPath, "general/widgets", "memory/widgets", "delete-channel"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output missing %q:\n%s", want, out.String())
		}
	}
}

func TestConfigRemoveTwice(t *testing.T) {
	_, o := repoWithIdentity(t, "widgets")
	o.Remove = true
	if err := Config(o, io.Discard); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := Config(o, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "nothing to remove") {
		t.Fatalf("second run output:\n%s", out.String())
	}
}

// The identity file can vanish between the read and the remove (overlapping
// runs): that is "already removed", not an error.
func TestConfigRemoveVanishedBetweenReadAndRemove(t *testing.T) {
	root, o := repoWithIdentity(t, "widgets")
	var out bytes.Buffer
	in := &initer{InitOptions: o, out: &out}
	in.rm = func(p string) error {
		_ = os.Remove(p) // the other run wins the race
		return os.Remove(p)
	}
	if err := in.removeRepo(root); err != nil {
		t.Fatal(err, out.String())
	}
	if !strings.Contains(out.String(), "nothing to remove") {
		t.Fatalf("output:\n%s", out.String())
	}
}

// config --remove deletes a file; it needs no agentbus on PATH. Plain config
// still does.
func TestConfigRemoveSkipsWindowsPathCheck(t *testing.T) {
	_, o := repoWithIdentity(t, "widgets")
	o.OS = "windows"
	o.LookPath = func(string) (string, error) { return "", exec.ErrNotFound }
	o.Remove = true
	if err := Config(o, io.Discard); err != nil {
		t.Fatalf("--remove: %v", err)
	}
	o.Remove = false
	if err := Config(o, io.Discard); err == nil || !strings.Contains(err.Error(), "not on your PATH") {
		t.Fatalf("plain config: err = %v, want the PATH refusal", err)
	}
}

func TestConfigRemoveMalformed(t *testing.T) {
	root, o := repoWithIdentity(t, "widgets")
	idPath := filepath.Join(root, ".local", "agentbus.json")
	if err := os.WriteFile(idPath, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	o.Remove = true
	var out bytes.Buffer
	if err := Config(o, &out); err != nil {
		t.Fatal(err, out.String())
	}
	if _, err := os.Stat(idPath); !os.IsNotExist(err) {
		t.Fatal("malformed identity file not deleted")
	}
	if !strings.Contains(out.String(), "general/widgets") {
		t.Fatalf("hint should use the directory name:\n%s", out.String())
	}
}

func TestConfigRemoveDryRun(t *testing.T) {
	root, o := repoWithIdentity(t, "widgets")
	o.Remove, o.DryRun = true, true
	var out bytes.Buffer
	if err := Config(o, &out); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, ".local", "agentbus.json")); err != nil {
		t.Fatal("dry run deleted the file:", err)
	}
	if !strings.Contains(out.String(), "would remove") {
		t.Fatalf("dry run output:\n%s", out.String())
	}
}

func TestConfigRemoveOutsideRepo(t *testing.T) {
	home := t.TempDir()
	o := initOpts(t, home, &fakeHarness{home: home})
	o.Remove = true
	if err := Config(o, io.Discard); !errors.Is(err, ErrNotInRepo) {
		t.Fatalf("error = %v, want ErrNotInRepo", err)
	}
}

func TestConfigRemoveDoesNotOpenBus(t *testing.T) {
	_, o := repoWithIdentity(t, "widgets")
	data := filepath.Join(t.TempDir(), "never-created")
	o.Config.DataDirectory = data
	o.Remove = true
	if err := Config(o, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(data); !os.IsNotExist(err) {
		t.Fatalf("config --remove created the data directory: %v", err)
	}
}

// nestedHarnesses are the harnesses whose hooks file is {"hooks":{event:[...]}}.
func nestedHarnesses(t *testing.T) []harness {
	t.Helper()
	var out []harness
	for _, h := range harnesses {
		if h.hookFormat == hookFormatNested {
			out = append(out, h)
		}
	}
	if len(out) != 3 {
		t.Fatalf("nested harnesses = %d, want 3 (claude, codex, grok)", len(out))
	}
	return out
}

// writeHookBody seeds h's hooks file and detection directories under home.
func writeHookBody(t *testing.T, home string, h harness, body string) string {
	t.Helper()
	for _, d := range h.dirs {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	p := filepath.Join(home, h.hookFile)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestInstallHooksFileNull(t *testing.T) {
	for _, h := range nestedHarnesses(t) {
		for _, body := range []string{`null`, `{"hooks":null}`, `{"hooks":{"Stop":null}}`} {
			t.Run(h.name+"/"+body, func(t *testing.T) {
				home := t.TempDir()
				f := &fakeHarness{home: home}
				p := writeHookBody(t, home, h, body)
				o := initOpts(t, home, f)
				o.Harness = h.name
				var out bytes.Buffer
				if err := Install(o, &out); err != nil {
					t.Fatal(err, out.String())
				}
				m := readJSON(t, p)
				for _, hk := range h.hooks {
					found := false
					for _, c := range hookCommands(m, hk.event) {
						found = found || strings.Contains(c, hk.command)
					}
					if !found {
						t.Errorf("%s hook missing from %s", hk.event, p)
					}
				}
			})
		}
	}
}

func TestInstallHooksFileWrongTypes(t *testing.T) {
	for _, h := range nestedHarnesses(t) {
		bodies := []string{`[]`, `"x"`, `{"hooks":[]}`, `{"hooks":{"` + h.hooks[0].event + `":{}}}`}
		for _, body := range bodies {
			t.Run(h.name+"/"+body, func(t *testing.T) {
				home := t.TempDir()
				f := &fakeHarness{home: home}
				p := writeHookBody(t, home, h, body)
				o := initOpts(t, home, f)
				o.Harness = h.name
				err := Install(o, &bytes.Buffer{})
				if err == nil || !strings.Contains(err.Error(), p) {
					t.Fatalf("Install err = %v, want one naming %s", err, p)
				}
				if got, _ := os.ReadFile(p); string(got) != body {
					t.Errorf("file changed: %q", got)
				}
			})
		}
	}
}

const claudeStopCmd = "agentbus stop-hook -format claude"

// installClaudeSettings seeds the Claude settings.json with body, installs the
// Claude harness, and returns the settings path.
func installClaudeSettings(t *testing.T, body string) (home, settings string) {
	t.Helper()
	home = t.TempDir()
	f := &fakeHarness{home: home}
	settings = filepath.Join(home, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(settings), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settings, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	o := initOpts(t, home, f)
	o.Harness = "claude"
	var out bytes.Buffer
	if err := Install(o, &out); err != nil {
		t.Fatal(err, out.String())
	}
	return home, settings
}

func stopEntries(t *testing.T, settings string) []any {
	t.Helper()
	e, _ := readJSON(t, settings)["hooks"].(map[string]any)["Stop"].([]any)
	return e
}

func TestInstallMigratesClaudeStopHook(t *testing.T) {
	home, settings := installClaudeSettings(t, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"agentbus stop-hook"},{"type":"command","command":"my-hook"}]}]}}`)
	if n := len(stopEntries(t, settings)); n != 1 {
		t.Fatalf("Stop entries = %d, want 1", n)
	}
	if got := hookCommands(readJSON(t, settings), "Stop"); len(got) != 2 || got[0] != claudeStopCmd || got[1] != "my-hook" {
		t.Fatalf("Stop commands = %v", got)
	}
	before, _ := os.ReadFile(settings)
	o := initOpts(t, home, &fakeHarness{home: home})
	o.Harness = "claude"
	var out bytes.Buffer
	if err := Install(o, &out); err != nil {
		t.Fatal(err, out.String())
	}
	after, _ := os.ReadFile(settings)
	if string(before) != string(after) {
		t.Fatalf("second install changed the file:\n%s\n%s", before, after)
	}
}

// A whitespace-padded old Stop command is still the old command: install
// migrates it, and a second install changes nothing.
func TestInstallMigratesPaddedClaudeStopHook(t *testing.T) {
	home, settings := installClaudeSettings(t, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"  agentbus stop-hook \t"}]}]}}`)
	if got := hookCommands(readJSON(t, settings), "Stop"); len(got) != 1 || got[0] != claudeStopCmd {
		t.Fatalf("Stop commands = %q, want only %q", got, claudeStopCmd)
	}
	before, _ := os.ReadFile(settings)
	o := initOpts(t, home, &fakeHarness{home: home})
	o.Harness = "claude"
	var out bytes.Buffer
	if err := Install(o, &out); err != nil {
		t.Fatal(err, out.String())
	}
	after, _ := os.ReadFile(settings)
	if string(before) != string(after) {
		t.Fatalf("second install changed the file:\n%s\n%s", before, after)
	}
}

func TestInstallClaudeStopHookBothFormsKeepsNewOnly(t *testing.T) {
	_, settings := installClaudeSettings(t, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"agentbus stop-hook"}]},{"hooks":[{"type":"command","command":"agentbus stop-hook -format claude"}]}]}}`)
	got := hookCommands(readJSON(t, settings), "Stop")
	if len(got) != 1 || got[0] != claudeStopCmd {
		t.Fatalf("Stop commands = %v, want only the new one", got)
	}
}

// A hand-edited Stop command that contains the old one (a flag added, or a
// wrapper) counts as present: install neither rewrites it nor appends a
// second agentbus Stop hook, and prints a hint to add -format claude (#88).
func TestInstallHandEditedStopHookIsPresent(t *testing.T) {
	for _, cmd := range []string{"agentbus stop-hook -config /x", "/usr/local/bin/wrap.sh agentbus stop-hook"} {
		home := t.TempDir()
		settings := filepath.Join(home, ".claude", "settings.json")
		if err := os.MkdirAll(filepath.Dir(settings), 0o755); err != nil {
			t.Fatal(err)
		}
		body := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"` + cmd + `"}]}]}}`
		if err := os.WriteFile(settings, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		o := initOpts(t, home, &fakeHarness{home: home})
		o.Harness = "claude"
		var out bytes.Buffer
		if err := Install(o, &out); err != nil {
			t.Fatal(err, out.String())
		}
		got := hookCommands(readJSON(t, settings), "Stop")
		if len(got) != 1 || got[0] != cmd {
			t.Fatalf("%q: Stop commands = %v, want only the hand-edited one", cmd, got)
		}
		if !strings.Contains(out.String(), "-format claude") {
			t.Fatalf("%q: no hint to add -format claude in output:\n%s", cmd, out.String())
		}
	}
}

func harnessByName(t *testing.T, name string) harness {
	t.Helper()
	for _, h := range harnesses {
		if h.name == name {
			return h
		}
	}
	t.Fatalf("no harness %q", name)
	return harness{}
}

// An existing hook that has our command under a different matcher gets the
// current matcher in place, once; a second install changes nothing.
func TestInstallUpdatesChangedHookMatcher(t *testing.T) {
	home := t.TempDir()
	h := harnessByName(t, "claude")
	path := writeHookBody(t, home, h, `{"hooks":{"Notification":[{"matcher":"old","hooks":[{"type":"command","command":"`+notifyHookCommand+`"}]}]}}`)
	o := initOpts(t, home, &fakeHarness{home: home})
	o.Harness = "claude"
	if err := Install(o, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	notes, _ := readJSON(t, path)["hooks"].(map[string]any)["Notification"].([]any)
	if len(notes) != 1 || notes[0].(map[string]any)["matcher"] != "permission_prompt|elicitation_dialog" {
		t.Fatalf("Notification entries = %v, want one with the current matcher", notes)
	}
}

// A Codex install from before the fork source gets the matcher that covers a
// forked thread, which otherwise never hears its own session key.
func TestInstallCodexMatchesForkedThreads(t *testing.T) {
	home := t.TempDir()
	h := harnessByName(t, "codex")
	path := writeHookBody(t, home, h, `{"hooks":{"SessionStart":[{"matcher":"startup|resume|clear","hooks":[{"type":"command","command":"`+hookCommand+`"}]}]}}`)
	o := initOpts(t, home, &fakeHarness{home: home})
	o.Harness = "codex"
	if err := Install(o, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	starts, _ := readJSON(t, path)["hooks"].(map[string]any)["SessionStart"].([]any)
	if len(starts) != 1 || starts[0].(map[string]any)["matcher"] != "startup|resume|clear|fork" {
		t.Fatalf("SessionStart entries = %v, want one that matches fork", starts)
	}
}
