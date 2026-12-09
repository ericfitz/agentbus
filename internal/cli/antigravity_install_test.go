package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const (
	agyWrapper = "/opt/wrap agentbus identity -format antigravity"
	agySession = "agentbus identity -format antigravity"
)

// agyHome is a temp home with .gemini/antigravity-cli, so Antigravity is detected.
func agyHome(t *testing.T) (home, hooksPath string, f *fakeHarness) {
	t.Helper()
	home = t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".gemini", "antigravity-cli"), 0o755); err != nil {
		t.Fatal(err)
	}
	return home, filepath.Join(home, ".gemini", "config", "hooks.json"), &fakeHarness{home: home}
}

// assertGeminiConfigKept checks that uninstall left the config directory
// holding hooks.json, or (had it emptied the file) the directory itself, and
// that ~/.gemini was not removed.
func assertGeminiConfigKept(t *testing.T, home, hooksPath string) {
	t.Helper()
	if fi, err := os.Stat(filepath.Join(home, ".gemini")); err != nil || !fi.IsDir() {
		t.Errorf("~/.gemini gone: %v", err)
	}
	if fi, err := os.Stat(filepath.Dir(hooksPath)); err != nil || !fi.IsDir() {
		t.Errorf("config directory gone: %v", err)
	}
	if _, err := os.Stat(hooksPath); err != nil {
		if !os.IsNotExist(err) {
			t.Errorf("hooks.json: %v", err)
		}
	}
}

func writeAgyHooks(t *testing.T, p, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func agyHandlers(t *testing.T, p, event string) []any {
	t.Helper()
	g, _ := readJSON(t, p)["agentbus"].(map[string]any)
	h, _ := g[event].([]any)
	return h
}

func TestAntigravityInstallKeepsUserEntries(t *testing.T) {
	home, hp, f := agyHome(t)
	writeAgyHooks(t, hp, `{
  "mine": {"Stop": [{"type": "command", "command": "/opt/mine"}]},
  "agentbus": {"enabled": false, "custom": 1,
    "SessionStart": [{"type": "command", "command": "`+agyWrapper+`"}]}
}`)
	o := initOpts(t, home, f)
	o.Harness = "antigravity"
	if err := Install(o, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	root := readJSON(t, hp)
	g := root["agentbus"].(map[string]any)
	if g["enabled"] != false || g["custom"] != float64(1) {
		t.Errorf("group keys changed: %v", g)
	}
	if !reflect.DeepEqual(root["mine"], map[string]any{"Stop": []any{map[string]any{"type": "command", "command": "/opt/mine"}}}) {
		t.Errorf("mine changed: %v", root["mine"])
	}
	ss := agyHandlers(t, hp, "SessionStart")
	if len(ss) != 2 || ss[0].(map[string]any)["command"] != agyWrapper || ss[1].(map[string]any)["command"] != agySession {
		t.Errorf("SessionStart = %v", ss)
	}
	if len(agyHandlers(t, hp, "PreInvocation")) != 1 || len(agyHandlers(t, hp, "Stop")) != 1 {
		t.Errorf("PreInvocation/Stop = %v", g)
	}
	ageHome(t, home)
	before := snapshotHome(t, home)
	if err := Install(o, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, snapshotHome(t, home)) {
		t.Error("second install changed the home")
	}

	if err := Uninstall(UninstallOptions{Harness: "antigravity", Home: home, LookPath: f.lookPath, Run: f.run}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	g = readJSON(t, hp)["agentbus"].(map[string]any)
	ss, _ = g["SessionStart"].([]any)
	if g["enabled"] != false || g["custom"] != float64(1) || len(ss) != 1 || ss[0].(map[string]any)["command"] != agyWrapper {
		t.Errorf("after uninstall group = %v", g)
	}
	if _, ok := g["Stop"]; ok {
		t.Error("emptied Stop key kept")
	}
	assertGeminiConfigKept(t, home, hp)
}

func TestAntigravityMalformedHooksAbort(t *testing.T) {
	for _, body := range []string{`[]`, `{"agentbus":"x"}`, `{"agentbus":{"Stop":{}}}`, `{"agentbus":{"Stop":["x"]}}`, `{`,
		`{"agentbus":{"PreInvocation":{}}}`, `{"agentbus":{"PreInvocation":["x"]}}`,
		`{"agentbus":{"SessionStart":{}}}`, `{"agentbus":{"SessionStart":["x"]}}`} {
		t.Run(body, func(t *testing.T) {
			home, hp, f := agyHome(t)
			writeAgyHooks(t, hp, body)
			o := initOpts(t, home, f)
			o.Harness = "antigravity"
			err := Install(o, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), hp) {
				t.Errorf("Install err = %v", err)
			}
			err = Uninstall(UninstallOptions{Harness: "antigravity", Home: home, LookPath: f.lookPath, Run: f.run}, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), hp) {
				t.Errorf("Uninstall err = %v", err)
			}
			if len(f.calls) != 0 {
				t.Errorf("CLI ran before validation: %v", f.calls)
			}
			if got, _ := os.ReadFile(hp); string(got) != body {
				t.Errorf("file changed: %q", got)
			}
		})
	}
}

func TestAntigravityNullOrEmptyHooksFile(t *testing.T) {
	for _, body := range []string{"null", "null\n"} {
		home, hp, f := agyHome(t)
		writeAgyHooks(t, hp, body)
		o := initOpts(t, home, f)
		o.Harness = "antigravity"
		if err := Install(o, &bytes.Buffer{}); err != nil {
			t.Fatalf("%q: %v", body, err)
		}
		for _, ev := range []string{"SessionStart", "PreInvocation", "Stop"} {
			if len(agyHandlers(t, hp, ev)) != 1 {
				t.Errorf("%q: %s missing", body, ev)
			}
		}
	}
	for _, body := range []string{"", " \n\t"} {
		home, hp, f := agyHome(t)
		writeAgyHooks(t, hp, body)
		o := initOpts(t, home, f)
		o.Harness = "antigravity"
		if err := Install(o, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), hp) {
			t.Errorf("%q: err = %v", body, err)
		}
		if got, _ := os.ReadFile(hp); string(got) != body {
			t.Errorf("%q: file changed", body)
		}
	}
	home, hp, f := agyHome(t)
	writeAgyHooks(t, hp, "null")
	if err := Uninstall(UninstallOptions{Harness: "antigravity", Home: home, LookPath: f.lookPath, Run: f.run}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(hp); string(got) != "null" {
		t.Errorf("uninstall rewrote null body: %q", got)
	}
}

func TestAntigravityBareGeminiNotDetected(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".gemini"), 0o755); err != nil {
		t.Fatal(err)
	}
	f := &fakeHarness{home: home}
	var out bytes.Buffer
	if err := Install(initOpts(t, home, f), &out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "Antigravity:") || len(f.calls) != 0 {
		t.Errorf("detected: %s %v", out.String(), f.calls)
	}
}

func TestAntigravityHandlerIs(t *testing.T) {
	cmd := agySession
	cases := []struct {
		h    any
		want bool
	}{
		{map[string]any{"type": "command", "command": cmd}, true},
		{map[string]any{"command": cmd}, true},
		{map[string]any{"type": "prompt", "command": cmd}, false},
		{map[string]any{"type": "command", "command": cmd + " "}, false},
		{map[string]any{"type": "command", "command": "/opt/wrap " + cmd}, false},
		{"x", false},
	}
	for i, c := range cases {
		if got := antigravityHandlerIs(c.h, cmd); got != c.want {
			t.Errorf("case %d: %v", i, got)
		}
	}
}

func TestAntigravityUninstallWithoutOurHandlersWritesNothing(t *testing.T) {
	home, hp, f := agyHome(t)
	body := `{"mine":{"Stop":[{"type":"prompt","command":"` + agySession + `"}]},"agentbus":{"SessionStart":[{"type":"prompt","command":"` + agySession + `"}]}}`
	writeAgyHooks(t, hp, body)
	ageHome(t, home)
	before := snapshotHome(t, home)
	if err := Uninstall(UninstallOptions{Harness: "antigravity", Home: home, LookPath: f.lookPath, Run: f.run}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	after := snapshotHome(t, home)
	for p, v := range before {
		if strings.HasSuffix(p, "hooks.json") && after[p] != v {
			t.Error("hooks.json rewritten")
		}
	}
	if _, err := os.Stat(hp + ".bak"); err == nil {
		t.Error("backup written")
	}
}

func TestAntigravityUninstallDeletesEmptiedKeysAndGroup(t *testing.T) {
	home, hp, f := agyHome(t)
	o := initOpts(t, home, f)
	o.Harness = "antigravity"
	writeAgyHooks(t, hp, `{"other":{"Stop":[]}}`)
	if err := Install(o, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if err := Uninstall(UninstallOptions{Harness: "antigravity", Home: home, LookPath: f.lookPath, Run: f.run}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	root := readJSON(t, hp)
	if _, ok := root["agentbus"]; ok {
		t.Errorf("agentbus group kept: %v", root)
	}
	if _, ok := root["other"]; !ok {
		t.Error("other group lost")
	}
	assertGeminiConfigKept(t, home, hp)
	if _, err := os.Stat(filepath.Join(home, ".gemini", "antigravity-cli")); err != nil {
		t.Errorf("harness dir gone: %v", err)
	}
}

func TestAntigravityDryRunWritesNothing(t *testing.T) {
	home, hp, f := agyHome(t)
	o := initOpts(t, home, f)
	o.Harness, o.DryRun = "antigravity", true
	if err := Install(o, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(hp); err == nil {
		t.Error("dry run wrote hooks.json")
	}
	o.DryRun = false
	if err := Install(o, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	before := snapshotHome(t, home)
	if err := Uninstall(UninstallOptions{Harness: "antigravity", Home: home, DryRun: true, LookPath: f.lookPath, Run: f.run}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, snapshotHome(t, home)) {
		t.Error("uninstall dry run changed the home")
	}
}

func TestAntigravityLeavesCLISettingsAlone(t *testing.T) {
	home, _, f := agyHome(t)
	sp := filepath.Join(home, ".gemini", "antigravity-cli", "settings.json")
	const body = `{"sandbox":{"enabled":true}}`
	if err := os.WriteFile(sp, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(sp, past, past); err != nil {
		t.Fatal(err)
	}
	o := initOpts(t, home, f)
	o.Harness = "antigravity"
	check := func(step string) {
		t.Helper()
		got, _ := os.ReadFile(sp)
		fi, err := os.Stat(sp)
		if err != nil || string(got) != body || !fi.ModTime().Equal(past) {
			t.Errorf("%s changed settings.json", step)
		}
	}
	if err := Install(o, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	check("install")
	if err := Uninstall(UninstallOptions{Harness: "antigravity", Home: home, LookPath: f.lookPath, Run: f.run}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	check("uninstall")
}

func TestAntigravityAgyMissingPrintsSnippetAndSandboxNote(t *testing.T) {
	home, _, f := agyHome(t)
	o := initOpts(t, home, f)
	o.Harness = "antigravity"
	o.LookPath = func(string) (string, error) { return "", os.ErrNotExist }
	var out bytes.Buffer
	if err := Install(o, &out); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	for _, want := range []string{"agy CLI not on PATH", `"mcpServers"`, "mcp_config.json", "BypassSandbox"} {
		if !strings.Contains(s, want) {
			t.Errorf("output lacks %q:\n%s", want, s)
		}
	}
	if len(f.calls) != 0 {
		t.Errorf("ran %v", f.calls)
	}
}

func TestAntigravityInstallWritesValidFile(t *testing.T) {
	home, hp, f := agyHome(t)
	o := initOpts(t, home, f)
	o.Harness = "antigravity"
	if err := Install(o, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	body, _ := os.ReadFile(hp)
	if !json.Valid(body) {
		t.Fatalf("invalid: %s", body)
	}
	if got := strings.Join(f.calls, "|"); got != "agy mcp remove agentbus|agy mcp add agentbus -- agentbus mcp" {
		t.Errorf("calls = %s", got)
	}
}

func TestAntigravityNullGroupAndEvent(t *testing.T) {
	for _, body := range []string{`{"agentbus":null}`, `{"agentbus":{"Stop":null}}`, `{"agentbus":{"PreInvocation":null,"SessionStart":null}}`} {
		t.Run(body, func(t *testing.T) {
			home, hp, f := agyHome(t)
			writeAgyHooks(t, hp, body)
			o := initOpts(t, home, f)
			o.Harness = "antigravity"
			if err := Install(o, &bytes.Buffer{}); err != nil {
				t.Fatal(err)
			}
			if len(agyHandlers(t, hp, "SessionStart")) != 1 || len(agyHandlers(t, hp, "PreInvocation")) != 1 || len(agyHandlers(t, hp, "Stop")) != 1 {
				t.Errorf("handlers missing: %v", readJSON(t, hp))
			}
		})
	}
}
