package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ericfitz/agentbus/internal/mcpserver"
)

func TestHealthOverlayShowsStorageSessionsThemeAndConfig(t *testing.T) {
	f := newFixture(t)
	f.run(f.m.statusCmd())
	f.m.height = 87 // tall enough that the whole body (plus #15's version line, #17's icons line, the selection_text theme key, ADR 0013's three expiry config JSON lines, and its three task/memory expiry summary lines, ADR 0015's per-agent harness line, the maintenance section's lines, and #53's noise prune and incorrect prune lines with their four config keys) fits without scrolling
	f.key("esc")
	f.key("h")
	if f.m.mode != modeHealth {
		t.Fatal("h opens health")
	}
	v := f.m.View()
	for _, want := range []string{"storage", "2.0 GiB", "sessions 2 live", "channels 6 (2 memory)", "embeddings unset", "receive", "log ·", "agentbus.log", "theme · default", "agent cyan", "config ·", filepath.Base(f.c.cfg.Path), "\"tui_name\"", "task idle 168 h", "task expiry 336 h", "memory expiry 8760 h", "noise prune 720 h · 20 serves", "incorrect prune 336 h · 5 serves"} {
		if !strings.Contains(v, want) {
			t.Errorf("health lacks %q:\n%s", want, v)
		}
	}
	// The box wraps long lines and the config JSON runs past the fixture's
	// height; check the unwrapped body for the full log path and the JSON.
	body := strings.Join(f.m.healthLines(), "\n")
	for _, want := range []string{filepath.Join(f.c.cfg.DataDirectory, "agentbus.log"), "\"agent\": \"cyan\"", "\"sqlite_budget_mib\": 2048"} {
		if !strings.Contains(body, want) {
			t.Errorf("health body lacks %q:\n%s", want, body)
		}
	}
	f.key("esc")
	if f.m.mode != modeNormal {
		t.Fatal("esc closes")
	}
}

func TestHealthLinesShowVersion(t *testing.T) {
	f := newFixture(t)
	body := strings.Join(f.m.healthLines(), "\n")
	if !strings.Contains(body, "version") || !strings.Contains(body, mcpserver.Version) {
		t.Fatalf("health body lacks the version:\n%s", body)
	}
}

// TestHealthOverlayScrollReachesConfigJSON covers the fixture's default
// (shorter) terminal height, where the body is taller than the box and the
// config JSON near the bottom is only reachable by scrolling. It scrolls
// well past the end (200 downs against a body far shorter than that) to
// confirm the clamp stops at the last line rather than running off into a
// blank body.
func TestHealthOverlayScrollReachesConfigJSON(t *testing.T) {
	f := newFixture(t)
	f.run(f.m.statusCmd())
	f.key("esc")
	f.key("h")
	for i := 0; i < 200; i++ {
		f.key("down")
	}
	if want := len(f.m.healthLines()) - 1; f.m.health.scroll != want {
		t.Fatalf("scroll = %d, want clamped at %d", f.m.health.scroll, want)
	}
	v := f.m.View()
	if !strings.Contains(v, "}") {
		t.Fatalf("scrolling to the clamp must still show the config JSON's closing brace, got:\n%s", v)
	}
}

// TestHealthOverlaySurvivesUsageOverBudget covers the reachable state where
// usage has grown past the budget (the bus only starts evicting once it's
// over, and the capacity notice exists for exactly that moment): the
// storage bar's fill must clamp rather than passing strings.Repeat a
// negative count.
func TestHealthOverlaySurvivesUsageOverBudget(t *testing.T) {
	f := newFixture(t)
	f.key("esc")
	f.key("h") // openHealth also issues its own statusCmd; set the override after it lands
	f.m.status.UsageBytes = 3 << 30
	f.m.status.BudgetBytes = 2 << 30
	v := f.m.View()
	if !strings.Contains(v, "150%") {
		t.Fatalf("over-budget usage must still show its percentage, got:\n%s", v)
	}
}

func TestConfigEditedReloadsAndReportsErrors(t *testing.T) {
	f := newFixture(t)
	if err := os.WriteFile(f.c.cfg.Path, []byte(`{"tui_name": ""}`), 0o600); err != nil {
		t.Fatal(err)
	}
	f.send(configEditedMsg{})
	if !strings.Contains(f.m.toast, "tui_name") {
		t.Fatalf("invalid config must toast the validation error, got %q", f.m.toast)
	}
	if err := os.WriteFile(f.c.cfg.Path, []byte(`{"tui_name": "eric"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	f.send(configEditedMsg{})
	if !strings.Contains(f.m.toast, "restart") {
		t.Fatalf("valid config must say a restart applies it, got %q", f.m.toast)
	}
}

// A GUI $VISUAL runs in the background: o returns at once and the TUI stays
// live; the config check toasts when the editor exits. A terminal editor
// still gets the terminal (blocking).
func TestVisualEditorRunsInBackground(t *testing.T) {
	for _, tc := range []struct {
		visual string
		bg     bool
	}{
		{"code --wait", true},
		{"'/Applications/Visual Studio Code.app/Contents/Resources/app/bin/code' --wait", true},
		{"vim", false},
		{"/usr/bin/nano -w", false},
		{"'/opt/homebrew/bin/nvim'", false},
		{"vim.exe", false},
		{"VIM.EXE", false},
		{"", false},
	} {
		t.Setenv("VISUAL", tc.visual)
		if _, ok := backgroundEditor("x.json"); ok != tc.bg {
			t.Errorf("VISUAL=%q: background=%v, want %v", tc.visual, ok, tc.bg)
		}
	}
}

// TestHealthLinesShowHarness (ADR 0015): the health body names each agent
// session's harness and version from its MCP clientInfo, shows "unknown" for
// one that sent none, and leaves out the TUI's own session.
func TestHealthLinesShowHarness(t *testing.T) {
	f := newFixture(t)
	if _, err := f.ab.RegisterWithClient("Sam", "", "test", true, false, "claude-code", "2.1.0"); err != nil {
		t.Fatal(err)
	}
	f.run(f.m.statusCmd())
	body := strings.Join(f.m.healthLines(), "\n")
	if !strings.Contains(body, "Sam claude-code 2.1.0") {
		t.Fatalf("health body lacks Sam's harness:\n%s", body)
	}
	if strings.Contains(body, "eric ") {
		t.Fatalf("health body lists the TUI's own session:\n%s", body)
	}
	if _, err := f.ab.RegisterWithClient("Sam", "", "test", true, false, "", ""); err != nil {
		t.Fatal(err)
	}
	f.run(f.m.statusCmd())
	if body := strings.Join(f.m.healthLines(), "\n"); !strings.Contains(body, "Sam unknown") {
		t.Fatalf("a session with no clientInfo must read unknown:\n%s", body)
	}
}

func TestHealthLinesShowLastCall(t *testing.T) {
	f := newFixture(t)
	f.run(f.m.statusCmd())
	body := strings.Join(f.m.healthLines(), "\n")
	if !strings.Contains(body, "Sam") || strings.Contains(body, "last call") {
		t.Fatalf("Sam line before any call:\n%s", body)
	}
	if err := f.ab.NoteCall("Sam"); err != nil {
		t.Fatal(err)
	}
	f.run(f.m.statusCmd())
	if body := strings.Join(f.m.healthLines(), "\n"); !strings.Contains(body, "last call 0m") {
		t.Fatalf("Sam line lacks last call:\n%s", body)
	}
}
