package tui

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/cli"
)

func (f *fixture) drain(t *testing.T) bus.DrainStatus {
	t.Helper()
	st, err := f.ab.DrainStatus()
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestUpgradeKeyOpensOverlay(t *testing.T) {
	f := newFixture(t)
	f.key("U") // insert mode: types
	if f.m.mode != modeInsert || f.m.compose.Value() != "U" {
		t.Fatalf("insert mode: mode=%v compose=%q", f.m.mode, f.m.compose.Value())
	}
	f.key("esc")
	f.key("U")
	if f.m.mode != modeUpgrade {
		t.Fatalf("mode = %v, want modeUpgrade", f.m.mode)
	}
	if v := ansi.Strip(f.m.View()); !strings.Contains(v, "No drain in progress") {
		t.Fatalf("view lacks the idle text:\n%s", v)
	}
	f.key("esc")
	if f.m.mode != modeNormal {
		t.Fatalf("esc left mode %v", f.m.mode)
	}
}

func TestUpgradeStartFromTUI(t *testing.T) {
	f := newFixture(t)
	f.key("esc")
	f.key("U")
	f.key("y")
	st := f.drain(t)
	if st.Phase != bus.DrainDraining {
		t.Fatalf("phase = %q", st.Phase)
	}
	var names []string
	for _, p := range st.Participants {
		names = append(names, p.Sender)
	}
	if !slices.Equal(names, []string{"Sam"}) {
		t.Fatalf("participants = %v, want [Sam]", names)
	}
	v := ansi.Strip(f.m.View())
	for _, want := range []string{"drain #", "draining", "pending  Sam", "Install the new version now"} {
		if want == "Install the new version now" && runtime.GOOS == "windows" {
			continue // the install hint is for macOS and Linux
		}
		if !strings.Contains(v, want) {
			t.Fatalf("view lacks %q:\n%s", want, v)
		}
	}
}

func TestUpgradeShowsReply(t *testing.T) {
	f := newFixture(t)
	agent(t, f.c.cfg, "Pat") // a second participant that stays silent keeps the drain in draining
	f.key("esc")
	f.key("U")
	f.key("y")
	f.agentSend(t, "dm/agentbus-upgrade", "checkpointed")
	f.send(statusTickMsg{})
	v := ansi.Strip(f.m.View())
	if !strings.Contains(v, "ready  Sam  checkpointed") || !strings.Contains(v, "pending  Pat") {
		t.Fatalf("view lacks the reply:\n%s", v)
	}
}

func TestUpgradeForceAndCancelNeedConfirm(t *testing.T) {
	f := newFixture(t)
	f.key("esc")
	f.key("U")
	f.key("y")
	f.key("F")
	if got := f.drain(t).Phase; got != bus.DrainDraining {
		t.Fatalf("F alone: phase %q", got)
	}
	f.key("x")
	f.key("y") // no pending confirmation: does nothing during a drain
	if got := f.drain(t).Phase; got != bus.DrainDraining || f.m.upgrade.confirm != "" {
		t.Fatalf("F, x, y: phase %q confirm %q", got, f.m.upgrade.confirm)
	}
	f.key("F")
	f.key("y")
	if got := f.drain(t).Phase; got != bus.DrainFinal {
		t.Fatalf("F, y: phase %q", got)
	}
	f.key("F") // not offered in final
	f.key("y")
	if got := f.drain(t).Phase; got != bus.DrainFinal {
		t.Fatalf("F in final: phase %q", got)
	}
	f.key("C")
	f.key("y")
	if got := f.drain(t).Phase; got != bus.DrainNone {
		t.Fatalf("C, y: phase %q", got)
	}
}

func TestUpgradeBadgeAndHelp(t *testing.T) {
	f := newFixture(t)
	f.key("esc")
	f.send(statusTickMsg{})
	if bar := ansi.Strip(f.m.renderStatusBar()); strings.Contains(bar, "UPGRADE") {
		t.Fatalf("badge without a drain: %q", bar)
	}
	if _, _, err := f.ab.StartDrain("test"); err != nil {
		t.Fatal(err)
	}
	f.send(statusTickMsg{})
	if bar := ansi.Strip(f.m.renderStatusBar()); !strings.Contains(bar, "UPGRADE draining 0/1") {
		t.Fatalf("no badge during a drain: %q", bar)
	}
	help := strings.Join(f.m.helpLines(), "\n")
	if !strings.Contains(help, "upgrade") || !slices.ContainsFunc(f.m.helpLines(), func(l string) bool { return strings.HasPrefix(strings.TrimSpace(ansi.Strip(l)), "U ") }) {
		t.Fatalf("help lacks U:\n%s", help)
	}
}

// --- the final phase ---

func isQuit(cmd tea.Cmd) bool {
	if cmd == nil {
		return false
	}
	_, ok := cmd().(tea.QuitMsg)
	return ok
}

func (f *fixture) update(msg tea.Msg) tea.Cmd {
	next, cmd := f.m.Update(msg)
	f.m = next.(Model)
	return cmd
}

// enterFinal forces the drain to final, delivers one status message and
// returns how many timers that message scheduled.
func (f *fixture) enterFinal(t *testing.T, goos string) (timers int) {
	t.Helper()
	f.m.goos = goos
	if _, _, err := f.ab.StartDrain("test"); err != nil {
		t.Fatal(err)
	}
	if st, err := f.ab.ForceDrain(); err != nil || st.Phase != bus.DrainFinal {
		t.Fatalf("force: %+v %v", st, err)
	}
	old := tick
	tick = func(time.Duration, func(time.Time) tea.Msg) tea.Cmd { timers++; return nil }
	defer func() { tick = old }()
	f.update(f.m.statusCmd()())
	return timers
}

func (f *fixture) useBinary(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "agentbus")
	writeExe(t, p, body)
	b, err := invokedBinary(p)
	if err != nil {
		t.Fatal(err)
	}
	f.m.bin = b
	return p
}

func stubRunVersion(t *testing.T, err error) {
	t.Helper()
	old := runVersion
	runVersion = func(string) error { return err }
	t.Cleanup(func() { runVersion = old })
}

func replaceBinary(t *testing.T, p, body string, at time.Time) {
	t.Helper()
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, at, at); err != nil {
		t.Fatal(err)
	}
}

func TestFinalScreenUnix(t *testing.T) {
	f := newFixture(t)
	f.m.compose.SetValue("half-typed")
	p := f.useBinary(t, "old")
	if n := f.enterFinal(t, "linux"); n != 1 {
		t.Fatalf("entering final scheduled %d timers, want the one binary tick", n)
	}
	if f.m.mode != modeUpgradeFinal || f.m.compose.Value() != "half-typed" {
		t.Fatalf("mode %v compose %q (entered from insert mode, text kept)", f.m.mode, f.m.compose.Value())
	}
	f.m.width = 200
	if v := ansi.Strip(f.m.View()); !strings.Contains(v, "waiting for the new binary") {
		t.Fatalf("view:\n%s", v)
	}
	body := f.m.finalText()
	for _, want := range []string{"waiting for the new binary at " + p + ".", f.m.install.Hint(),
		"This TUI restarts by itself when the new build appears. r restarts now (use it if you installed before starting this TUI). q quits; esc keeps this build running (not upgraded)."} {
		if !strings.Contains(body, want) {
			t.Fatalf("body lacks %q:\n%s", want, body)
		}
	}

	// Nothing changed: a tick keeps waiting.
	stubRunVersion(t, nil)
	if cmd := f.update(binaryTickMsg{}); isQuit(cmd) || f.m.reexec != "" {
		t.Fatal("quit with an unchanged binary")
	}
	// A changed file must be seen on two ticks in a row; a half-written
	// file that cannot run never restarts.
	replaceBinary(t, p, "the new build", time.Now().Add(time.Hour))
	stubRunVersion(t, errors.New("exec format error"))
	for range 3 {
		if cmd := f.update(binaryTickMsg{}); isQuit(cmd) || f.m.reexec != "" {
			t.Fatal("restarted although version failed")
		}
	}
	stubRunVersion(t, nil)
	f.m.binCand = nil
	if cmd := f.update(binaryTickMsg{}); isQuit(cmd) || f.m.reexec != "" {
		t.Fatal("restarted on the first changed tick")
	}
	cmd := f.update(binaryTickMsg{})
	if !isQuit(cmd) || f.m.reexec != p {
		t.Fatalf("second changed tick: quit=%v reexec=%q, want quit and %q", isQuit(cmd), f.m.reexec, p)
	}
}

func TestFinalScreenUnixChangingFileNeverSettles(t *testing.T) {
	f := newFixture(t)
	p := f.useBinary(t, "old")
	f.enterFinal(t, "linux")
	stubRunVersion(t, nil)
	base := time.Now().Add(time.Hour)
	for i := range 3 { // still being written: identity differs on every tick
		replaceBinary(t, p, strings.Repeat("x", 10+i), base.Add(time.Duration(i)*time.Minute))
		if isQuit(f.update(binaryTickMsg{})) {
			t.Fatalf("restarted on a file that changed again (tick %d)", i)
		}
	}
}

func TestFinalScreenUnixRestartNow(t *testing.T) {
	f := newFixture(t)
	p := f.useBinary(t, "same")
	f.enterFinal(t, "linux")
	stubRunVersion(t, errors.New("boom"))
	if cmd := f.update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")}); isQuit(cmd) || f.m.reexec != "" {
		t.Fatal("r restarted although version failed")
	}
	if !strings.Contains(f.m.finalText(), "boom") {
		t.Fatalf("r's error not shown:\n%s", f.m.finalText())
	}
	stubRunVersion(t, nil)
	cmd := f.update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	if !isQuit(cmd) || f.m.reexec != p {
		t.Fatalf("r with an unchanged file: quit=%v reexec=%q", isQuit(cmd), f.m.reexec)
	}
}

func TestFinalScreenUnixQuitEscAndCancel(t *testing.T) {
	f := newFixture(t)
	f.useBinary(t, "same")
	f.enterFinal(t, "linux")
	if cmd := f.update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("q")}); !isQuit(cmd) || f.m.reexec != "" {
		t.Fatalf("q: quit=%v reexec=%q", isQuit(cmd), f.m.reexec)
	}
	f.update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")}) // other keys do nothing
	if f.m.mode != modeUpgradeFinal {
		t.Fatalf("x left the screen: %v", f.m.mode)
	}
	f.key("esc")
	if f.m.mode != modeNormal {
		t.Fatalf("esc: mode %v", f.m.mode)
	}
	f.send(statusTickMsg{})
	if f.m.mode != modeNormal {
		t.Fatalf("the screen returned for the same drain: %v", f.m.mode)
	}
	// A cancel while shown leaves the screen.
	g := newFixture(t)
	g.useBinary(t, "same")
	g.enterFinal(t, "linux")
	if _, _, err := g.ab.CancelDrain(); err != nil {
		t.Fatal(err)
	}
	g.send(statusTickMsg{})
	if g.m.mode == modeUpgradeFinal {
		t.Fatal("still on the final screen after a cancel")
	}
	// A tick after leaving ends the chain.
	if cmd := g.update(binaryTickMsg{}); cmd != nil {
		t.Fatal("binary tick re-armed outside the final screen")
	}
}

func TestFinalScreenNewProcessNeverEnters(t *testing.T) {
	f := newFixture(t)
	if _, _, err := f.ab.StartDrain("test"); err != nil {
		t.Fatal(err)
	}
	st, err := f.ab.ForceDrain()
	if err != nil || st.FinalAt == 0 {
		t.Fatalf("force: %+v %v", st, err)
	}
	time.Sleep(2 * time.Millisecond) // a bus opened now is a new process
	c2, err := newClient(f.c.cfg, "eric2", discardLog())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c2.close() })
	m2 := New(c2, f.m.theme)
	m2.width, m2.height = 100, 32
	next, _ := m2.Update(m2.statusCmd()())
	m2 = next.(Model)
	if m2.status.Upgrade.FinalAt == 0 {
		t.Fatal("the new process does not see the drain")
	}
	if m2.mode == modeUpgradeFinal {
		t.Fatal("a process opened after final entered the final screen")
	}
}

func TestFinalScreenWindows(t *testing.T) {
	f := newFixture(t)
	f.m.install = cli.InstallMechanism{Name: "scoop", Command: "scoop update agentbus"}
	if n := f.enterFinal(t, "windows"); n != 0 {
		t.Fatalf("Windows scheduled %d timers, want none", n)
	}
	if f.m.mode != modeUpgradeFinal {
		t.Fatalf("mode %v", f.m.mode)
	}
	body := f.m.finalText()
	const sentence = "Agentbus upgrade in progress, TUI must be upgraded now. Press any key to exit, and then upgrade agentbus before restarting."
	if !strings.Contains(body, sentence) || !strings.Contains(body, "Run `scoop update agentbus` to upgrade and then run `agentbus tui` to resume") {
		t.Fatalf("body:\n%s", body)
	}
	if strings.Contains(body, "waiting for the new binary") {
		t.Fatalf("Unix text on Windows:\n%s", body)
	}
	if cmd := f.update(binaryTickMsg{}); cmd != nil {
		t.Fatal("a binary tick did something on Windows")
	}
	if cmd := f.update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("z")}); !isQuit(cmd) || f.m.reexec != "" {
		t.Fatalf("any key: quit=%v reexec=%q", isQuit(cmd), f.m.reexec)
	}

	g := newFixture(t)
	g.m.install = cli.InstallMechanism{Name: "unknown"}
	g.enterFinal(t, "windows")
	body = g.m.finalText()
	if !strings.Contains(body, sentence) || strings.Contains(body, "Run `") {
		t.Fatalf("unknown mechanism body:\n%s", body)
	}
}
