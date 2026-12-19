package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func uninstallOpts(home string, f *fakeHarness) UninstallOptions {
	return UninstallOptions{Home: home, LookPath: f.lookPath, Run: f.run}
}

// installAll runs install for every harness on a fresh home.
func installAll(t *testing.T) (string, *fakeHarness) {
	t.Helper()
	home := t.TempDir()
	f := &fakeHarness{home: home}
	for _, h := range harnesses {
		for _, d := range h.dirs {
			if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	o := initOpts(t, home, f)
	var out bytes.Buffer
	if err := Install(o, &out); err != nil {
		t.Fatal(err, out.String())
	}
	return home, f
}

// snapshot maps every file under home to its content hash.
func snapshot(t *testing.T, home string) map[string]string {
	t.Helper()
	m := map[string]string{}
	err := filepath.WalkDir(home, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() { // a directory a run removed or created must show
			m[p+"/"] = "dir"
			return nil
		}
		body, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(body)
		m[p] = hex.EncodeToString(sum[:])
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// hookCommandsFor lists the commands under event in the shape h's hook file uses.
func hookCommandsFor(h harness, m map[string]any, event string) []string {
	if h.hookFormat != hookFormatAntigravity {
		return hookCommands(m, event)
	}
	g, _ := m[antigravityGroup].(map[string]any)
	hs, _ := g[event].([]any)
	var out []string
	for _, e := range hs {
		em, _ := e.(map[string]any)
		c, _ := em["command"].(string)
		out = append(out, c)
	}
	return out
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func TestUninstallReversesInstallForEveryHarness(t *testing.T) {
	for _, h := range harnesses {
		t.Run(h.name, func(t *testing.T) {
			home := t.TempDir()
			f := &fakeHarness{home: home}
			io2 := initOpts(t, home, f)
			io2.Harness = h.name
			var out bytes.Buffer
			if err := Install(io2, &out); err != nil {
				t.Fatal(err, out.String())
			}
			uo := uninstallOpts(home, f)
			uo.Harness = h.name
			out.Reset()
			if err := Uninstall(uo, &out); err != nil {
				t.Fatal(err, out.String())
			}
			for _, fl := range h.files {
				if p := filepath.Join(home, filepath.FromSlash(fl.path)); exists(p) {
					t.Errorf("%s still exists", p)
				}
			}
			hookPath := filepath.Join(home, filepath.FromSlash(h.hookFile))
			if h.ownHookFile {
				if exists(hookPath) {
					t.Errorf("%s still exists", hookPath)
				}
			} else {
				m := readJSON(t, hookPath)
				for _, hk := range h.hooks {
					for _, c := range hookCommandsFor(h, m, hk.event) {
						if strings.Contains(c, hk.command) {
							t.Errorf("%s still has %q under %s", hookPath, hk.command, hk.event)
						}
					}
				}
			}
			if want := h.mcp.cli + " " + strings.Join(h.mcp.remove, " "); f.calls[len(f.calls)-1] != want {
				t.Errorf("last call = %q, want %q", f.calls[len(f.calls)-1], want)
			}
			// Reinstalling restores everything.
			out.Reset()
			if err := Install(io2, &out); err != nil {
				t.Fatal(err, out.String())
			}
			for _, fl := range h.files {
				if p := filepath.Join(home, filepath.FromSlash(fl.path)); !exists(p) {
					t.Errorf("%s not restored", p)
				}
			}
			m := readJSON(t, hookPath)
			for _, hk := range h.hooks {
				found := false
				for _, c := range hookCommandsFor(h, m, hk.event) {
					found = found || strings.Contains(c, hk.command)
				}
				if !found {
					t.Errorf("%s lacks %q under %s after reinstall", hookPath, hk.command, hk.event)
				}
			}
		})
	}
}

func TestUninstallKeepsUserHooks(t *testing.T) {
	home, f := installAll(t)
	p := filepath.Join(home, ".claude", "settings.json")
	const before = `{"model":"opus","hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"echo hi"},{"type":"command","command":"agentbus identity"}]}],"PreToolUse":[{"hooks":[{"type":"command","command":"lint"}]}],"Stop":[{"hooks":[{"type":"command","command":"agentbus stop-hook"}]}],"UserPromptSubmit":[{"hooks":[{"type":"command","command":"agentbus unpark"}]}],"SubagentStart":[{"hooks":[{"type":"command","command":"agentbus subagent-hook"}]}]}}`
	if err := os.WriteFile(p, []byte(before), 0o644); err != nil {
		t.Fatal(err)
	}
	uo := uninstallOpts(home, f)
	uo.Harness = "claude"
	var out bytes.Buffer
	if err := Uninstall(uo, &out); err != nil {
		t.Fatal(err, out.String())
	}
	got := readJSON(t, p)
	want := map[string]any{"model": "opus", "hooks": map[string]any{
		"SessionStart": []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "echo hi"}}}},
		"PreToolUse":   []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "lint"}}}},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("settings.json = %v, want %v", got, want)
	}
	if !exists(p + ".bak") {
		t.Error("settings.json.bak missing")
	}
}

func TestUninstallTwiceIsANoOp(t *testing.T) {
	home, f := installAll(t)
	var out bytes.Buffer
	if err := Uninstall(uninstallOpts(home, f), &out); err != nil {
		t.Fatal(err, out.String())
	}
	before := snapshot(t, home)
	out.Reset()
	if err := Uninstall(uninstallOpts(home, f), &out); err != nil {
		t.Fatal(err, out.String())
	}
	if after := snapshot(t, home); !reflect.DeepEqual(before, after) {
		t.Errorf("second uninstall changed files:\nbefore %v\nafter  %v", before, after)
	}
	s := out.String()
	for _, h := range harnesses {
		for _, fl := range h.files {
			if want := filepath.Join(home, filepath.FromSlash(fl.path)) + " not present"; !strings.Contains(s, want) {
				t.Errorf("output lacks %q:\n%s", want, s)
			}
		}
	}
	for _, name := range []string{".claude/settings.json", ".codex/hooks.json"} {
		want := "agentbus hooks not present in " + filepath.Join(home, filepath.FromSlash(name))
		if !strings.Contains(s, want) {
			t.Errorf("output lacks %q:\n%s", want, s)
		}
	}
}

func TestUninstallDryRunChangesNothing(t *testing.T) {
	home, f := installAll(t)
	before, calls := snapshot(t, home), len(f.calls)
	uo := uninstallOpts(home, f)
	uo.DryRun = true
	var out bytes.Buffer
	if err := Uninstall(uo, &out); err != nil {
		t.Fatal(err, out.String())
	}
	if after := snapshot(t, home); !reflect.DeepEqual(before, after) {
		t.Error("dry run changed files")
	}
	if len(f.calls) != calls {
		t.Errorf("dry run ran %v", f.calls[calls:])
	}
	for _, want := range []string{"would remove ", "would have run claude mcp remove -s user agentbus"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}

func TestUninstallInvalidHookFileStopsBeforeChanges(t *testing.T) {
	home, f := installAll(t)
	p := filepath.Join(home, ".claude", "settings.json")
	if err := os.WriteFile(p, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	calls := len(f.calls)
	uo := uninstallOpts(home, f)
	uo.Harness = "claude"
	var out bytes.Buffer
	err := Uninstall(uo, &out)
	if err == nil || !strings.Contains(err.Error(), p) {
		t.Fatalf("err = %v, want one naming %s", err, p)
	}
	if !exists(filepath.Join(home, ".claude", skillPath)) {
		t.Error("skill file removed despite the invalid hook file")
	}
	if len(f.calls) != calls {
		t.Errorf("ran %v before failing", f.calls[calls:])
	}
}

func TestUninstallRemovesEmptyDirsButNotHarnessDirs(t *testing.T) {
	home, f := installAll(t)
	// A backup left by an earlier install that changed the hook file.
	if err := os.WriteFile(filepath.Join(home, ".grok", "hooks", "agentbus.json.bak"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := Uninstall(uninstallOpts(home, f), &out); err != nil {
		t.Fatal(err, out.String())
	}
	for _, d := range []string{".claude/skills", ".agents/skills", ".grok/rules"} {
		if p := filepath.Join(home, filepath.FromSlash(d)); exists(p) {
			t.Errorf("%s should be gone", p)
		}
	}
	// Uninstall never touches .bak files, so the Grok hooks directory stays.
	if exists(filepath.Join(home, ".grok", "hooks", "agentbus.json")) {
		t.Error("grok hook file should be gone")
	}
	if !exists(filepath.Join(home, ".grok", "hooks", "agentbus.json.bak")) {
		t.Error("agentbus.json.bak should remain")
	}
	for _, d := range []string{".claude", ".codex", ".grok", ".agents"} {
		if p := filepath.Join(home, d); !exists(p) {
			t.Errorf("%s should remain", p)
		}
	}
}

func TestUninstallWithoutCLIPrintsSnippet(t *testing.T) {
	home, f := installAll(t)
	calls := len(f.calls)
	uo := uninstallOpts(home, f)
	uo.Harness = "claude"
	uo.LookPath = func(string) (string, error) { return "", os.ErrNotExist }
	var out bytes.Buffer
	if err := Uninstall(uo, &out); err != nil {
		t.Fatal(err, out.String())
	}
	if want := "claude CLI not on PATH; remove this yourself:\n  " + harnesses[0].mcp.snippet; !strings.Contains(out.String(), want) {
		t.Errorf("output lacks %q:\n%s", want, out.String())
	}
	if exists(filepath.Join(home, ".claude", skillPath)) {
		t.Error("skill file still exists")
	}
	if len(f.calls) != calls {
		t.Error("ran a CLI that is not on PATH")
	}
}

func TestUninstallRejectsUnknownHarness(t *testing.T) {
	err := Uninstall(UninstallOptions{Harness: "cursor", Home: t.TempDir()}, &bytes.Buffer{})
	if err == nil || err.Error() != `--harness must be claude, codex, grok, or antigravity, got "cursor"` {
		t.Errorf("err = %v", err)
	}
}

func TestUninstallNoHarnessFound(t *testing.T) {
	home := t.TempDir()
	var out bytes.Buffer
	if err := Uninstall(uninstallOpts(home, &fakeHarness{home: home}), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "no harness found") {
		t.Errorf("output = %q", out.String())
	}
}

func TestUninstallKeepsNonObjectHookEntries(t *testing.T) {
	home, f := installAll(t)
	p := filepath.Join(home, ".claude", "settings.json")
	const before = `{"hooks":{"Stop":[null,{"hooks":[{"type":"command","command":"agentbus stop-hook"}]}]}}`
	if err := os.WriteFile(p, []byte(before), 0o644); err != nil {
		t.Fatal(err)
	}
	uo := uninstallOpts(home, f)
	uo.Harness = "claude"
	var out bytes.Buffer
	if err := Uninstall(uo, &out); err != nil {
		t.Fatal(err, out.String())
	}
	got := readJSON(t, p)
	want := map[string]any{"hooks": map[string]any{"Stop": []any{nil}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("settings.json = %v, want %v", got, want)
	}
}

func TestUninstallCleansDirLeftEmptyByInterruptedRun(t *testing.T) {
	home, f := installAll(t)
	skill := filepath.Join(home, ".claude", filepath.FromSlash(skillPath))
	if err := os.Remove(skill); err != nil {
		t.Fatal(err)
	}
	uo := uninstallOpts(home, f)
	uo.Harness = "claude"
	var out bytes.Buffer
	if err := Uninstall(uo, &out); err != nil {
		t.Fatal(err, out.String())
	}
	if d := filepath.Join(home, ".claude", "skills"); exists(d) {
		t.Errorf("%s should be gone", d)
	}
}

func TestUninstallContinuesWhenMCPRemoveFails(t *testing.T) {
	home, f := installAll(t)
	uo := uninstallOpts(home, f)
	uo.Harness = "claude"
	uo.Run = func(string, ...string) error { return os.ErrPermission }
	var out bytes.Buffer
	if err := Uninstall(uo, &out); err != nil {
		t.Fatal(err, out.String())
	}
	if !strings.Contains(out.String(), "failed (agentbus may not have been registered)") {
		t.Errorf("output lacks failure line:\n%s", out.String())
	}
	if exists(filepath.Join(home, ".claude", filepath.FromSlash(skillPath))) {
		t.Error("skill file still exists")
	}
}

func TestUninstallKeepsGrokHookFileWithUserKey(t *testing.T) {
	home, f := installAll(t)
	p := filepath.Join(home, ".grok", "hooks", "agentbus.json")
	const before = `{"note":"mine","hooks":{"Stop":[{"hooks":[{"type":"command","command":"agentbus stop-hook"}]}]}}`
	if err := os.WriteFile(p, []byte(before), 0o644); err != nil {
		t.Fatal(err)
	}
	uo := uninstallOpts(home, f)
	uo.Harness = "grok"
	var out bytes.Buffer
	if err := Uninstall(uo, &out); err != nil {
		t.Fatal(err, out.String())
	}
	if got, want := readJSON(t, p), map[string]any{"note": "mine"}; !reflect.DeepEqual(got, want) {
		t.Errorf("hook file = %v, want %v", got, want)
	}
}

func TestUninstallKeepsSymlinkedParentDir(t *testing.T) {
	home := t.TempDir()
	f := &fakeHarness{home: home}
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "skills")
	if err := os.MkdirAll(filepath.Join(target, "other"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "other", "SKILL.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, ".claude", "skills")
	if err := os.Symlink(target, link); err != nil {
		t.Skip("cannot create symlink:", err)
	}
	o := initOpts(t, home, f)
	o.Harness = "claude"
	var out bytes.Buffer
	if err := Install(o, &out); err != nil {
		t.Fatal(err, out.String())
	}
	if !exists(filepath.Join(target, "using-agentbus", "SKILL.md")) {
		t.Fatal("install did not write through the symlink")
	}
	uo := uninstallOpts(home, f)
	uo.Harness = "claude"
	out.Reset()
	if err := Uninstall(uo, &out); err != nil {
		t.Fatal(err, out.String())
	}
	fi, err := os.Lstat(link)
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("symlink should remain: %v %v", fi, err)
	}
	if !exists(filepath.Join(target, "other", "SKILL.md")) {
		t.Error("other/SKILL.md should remain")
	}
	if exists(filepath.Join(target, "using-agentbus", "SKILL.md")) {
		t.Error("using-agentbus/SKILL.md should be gone")
	}
}

func TestUninstallKeepsPreExistingEmptyEvent(t *testing.T) {
	home, f := installAll(t)
	p := filepath.Join(home, ".claude", "settings.json")
	const before = `{"hooks":{"PreToolUse":[],"Stop":[],"SessionStart":[{"hooks":[{"type":"command","command":"agentbus identity"}]}]}}`
	if err := os.WriteFile(p, []byte(before), 0o644); err != nil {
		t.Fatal(err)
	}
	uo := uninstallOpts(home, f)
	uo.Harness = "claude"
	var out bytes.Buffer
	if err := Uninstall(uo, &out); err != nil {
		t.Fatal(err, out.String())
	}
	want := map[string]any{"hooks": map[string]any{"PreToolUse": []any{}, "Stop": []any{}}}
	if got := readJSON(t, p); !reflect.DeepEqual(got, want) {
		t.Errorf("settings.json = %v, want %v", got, want)
	}
}

func fakeExe(p string) func() (string, error) { return func() (string, error) { return p, nil } }

const pointerAdvice = "the agentbus binary is still installed; if you installed it with Homebrew (brew uninstall agentbus) or winget (winget uninstall ericfitz.agentbus), use that, otherwise delete the file"

func TestBinaryPointerUnix(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "agentbus")
	if err := os.WriteFile(exe, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(exe, link); err != nil {
		t.Skip("no symlinks:", err)
	}
	real, _ := filepath.EvalSymlinks(exe)
	got := binaryPointer("linux", fakeExe(link))
	if want := real + "\n" + pointerAdvice; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if strings.Contains(got, "PATH") {
		t.Errorf("unix pointer mentions PATH: %q", got)
	}
}

func TestBinaryPointerWindows(t *testing.T) {
	got := binaryPointer("windows", fakeExe(`C:\Program Files\agentbus\agentbus.exe`))
	for _, w := range []string{pointerAdvice, "remove ", "from your user PATH", "install.ps1"} {
		if !strings.Contains(got, w) {
			t.Errorf("missing %q in %q", w, got)
		}
	}
	if want := `remove C:\Program Files\agentbus from your user PATH`; !strings.Contains(got, want) {
		t.Errorf("missing %q in %q", want, got)
	}
}

func TestBinaryPointerExecutableError(t *testing.T) {
	got := binaryPointer("linux", func() (string, error) { return "", os.ErrNotExist })
	if got != pointerAdvice {
		t.Errorf("got %q", got)
	}
}

func TestUninstallNoHarnessStillPrintsPointer(t *testing.T) {
	home := t.TempDir()
	o := uninstallOpts(home, &fakeHarness{home: home})
	o.Executable = fakeExe(filepath.Join(home, "agentbus"))
	var out bytes.Buffer
	if err := Uninstall(o, &out); err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"no harness found", "brew uninstall agentbus"} {
		if !strings.Contains(out.String(), w) {
			t.Errorf("missing %q in %q", w, out.String())
		}
	}
}

func TestUninstallPointerComesLast(t *testing.T) {
	for _, osName := range []string{"", "linux", "windows"} { // "" is the host OS
		t.Run("os="+osName, func(t *testing.T) {
			home, f := installAll(t)
			o := uninstallOpts(home, f)
			o.OS = osName
			o.Executable = fakeExe(filepath.Join(home, "agentbus"))
			var out bytes.Buffer
			if err := Uninstall(o, &out); err != nil {
				t.Fatal(err)
			}
			effective := osName
			if effective == "" {
				effective = runtime.GOOS
			}
			want := binaryPointer(effective, o.Executable)
			if got := strings.TrimSpace(out.String()); !strings.HasSuffix(got, want) {
				t.Errorf("output does not end with the full pointer %q: %q", want, got)
			}
		})
	}
}

func TestUninstallHooksFileNull(t *testing.T) {
	for _, h := range harnesses {
		if h.hookFormat != hookFormatNested {
			continue
		}
		t.Run(h.name, func(t *testing.T) {
			home := t.TempDir()
			f := &fakeHarness{home: home}
			for _, d := range h.dirs {
				if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			p := filepath.Join(home, h.hookFile)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte("null"), 0o644); err != nil {
				t.Fatal(err)
			}
			uo := uninstallOpts(home, f)
			uo.Harness = h.name
			var out bytes.Buffer
			if err := Uninstall(uo, &out); err != nil {
				t.Fatal(err, out.String())
			}
			if !strings.Contains(out.String(), "agentbus hooks not present in "+p) {
				t.Errorf("output lacks the not-present line:\n%s", out.String())
			}
			if got, _ := os.ReadFile(p); string(got) != "null" {
				t.Errorf("file changed: %q", got)
			}
		})
	}
}

func TestUninstallHooksFileWrongTypes(t *testing.T) {
	for _, h := range nestedHarnesses(t) {
		for _, body := range []string{`[]`, `{"hooks":[]}`, `{"hooks":{"` + h.hooks[0].event + `":{}}}`} {
			t.Run(h.name+"/"+body, func(t *testing.T) {
				home := t.TempDir()
				f := &fakeHarness{home: home}
				p := writeHookBody(t, home, h, body)
				uo := uninstallOpts(home, f)
				uo.Harness = h.name
				err := Uninstall(uo, &bytes.Buffer{})
				if err == nil || !strings.Contains(err.Error(), p) {
					t.Fatalf("Uninstall err = %v, want one naming %s", err, p)
				}
				if got, _ := os.ReadFile(p); string(got) != body {
					t.Errorf("file changed: %q", got)
				}
			})
		}
	}
}

func TestUninstallRemovesOldClaudeStopHook(t *testing.T) {
	home := t.TempDir()
	h := harnessByName(t, "claude")
	p := writeHookBody(t, home, h, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"agentbus stop-hook"}]}]}}`)
	uo := uninstallOpts(home, &fakeHarness{home: home})
	uo.Harness = "claude"
	var out bytes.Buffer
	if err := Uninstall(uo, &out); err != nil {
		t.Fatal(err, out.String())
	}
	if got := hookCommands(readJSON(t, p), "Stop"); len(got) != 0 {
		t.Fatalf("old Stop hook survived uninstall: %v", got)
	}
}

func TestUninstallRemovesClaudeStopWrappers(t *testing.T) {
	for _, cmd := range []string{"agentbus stop-hook -config /x", "sh -c 'agentbus stop-hook'"} {
		t.Run(cmd, func(t *testing.T) {
			home := t.TempDir()
			body := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"` + cmd + `"},{"type":"command","command":"my-hook"}]}]}}`
			p := writeHookBody(t, home, harnessByName(t, "claude"), body)
			uo := uninstallOpts(home, &fakeHarness{home: home})
			uo.Harness = "claude"
			var out bytes.Buffer
			if err := Uninstall(uo, &out); err != nil {
				t.Fatal(err, out.String())
			}
			if got := hookCommands(readJSON(t, p), "Stop"); len(got) != 1 || got[0] != "my-hook" {
				t.Fatalf("Stop commands = %v, want only my-hook", got)
			}
		})
	}
}

// TestInstallOwnedFilesGetNoBackup: install regenerates the files agentbus
// owns (the skill, prompt and rule files), so rewriting one leaves no .bak,
// and a .bak an older install left beside one is removed (#105).
func TestInstallOwnedFilesGetNoBackup(t *testing.T) {
	home, f := installAll(t)
	skill := filepath.Join(home, ".claude", filepath.FromSlash(skillPath))
	if err := os.WriteFile(skill, []byte("old skill\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skill+".bak", []byte("older skill\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	o := initOpts(t, home, f)
	o.Harness = "claude"
	var out bytes.Buffer
	if err := Install(o, &out); err != nil {
		t.Fatal(err, out.String())
	}
	if got, _ := os.ReadFile(skill); !bytes.Equal(got, skillMD) {
		t.Error("skill not rewritten")
	}
	if exists(skill + ".bak") {
		t.Errorf("%s.bak should be gone:\n%s", skill, out.String())
	}
	if !strings.Contains(out.String(), "updated "+skill+"\n") {
		t.Errorf("output lacks a backup-free update line:\n%s", out.String())
	}
}

// TestUninstallRemovesStaleOwnedBackup: a .bak an older install left beside
// the skill no longer keeps the skill directory alive after uninstall (#105).
func TestUninstallRemovesStaleOwnedBackup(t *testing.T) {
	home, f := installAll(t)
	skill := filepath.Join(home, ".claude", filepath.FromSlash(skillPath))
	if err := os.WriteFile(skill+".bak", []byte("older skill\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	uo := uninstallOpts(home, f)
	uo.Harness = "claude"
	var out bytes.Buffer
	if err := Uninstall(uo, &out); err != nil {
		t.Fatal(err, out.String())
	}
	if p := filepath.Join(home, ".claude", "skills"); exists(p) {
		t.Errorf("%s should be gone:\n%s", p, out.String())
	}
}
