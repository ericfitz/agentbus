package tui

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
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

// pump runs cmd the way the program would (batches flattened, timers are
// stubbed out), feeds version results back, and reports whether the TUI quit.
func (f *fixture) pump(cmd tea.Cmd) (quit bool) {
	if cmd == nil {
		return false
	}
	switch msg := cmd().(type) {
	case tea.QuitMsg:
		return true
	case tea.BatchMsg:
		for _, c := range msg {
			quit = f.pump(c) || quit
		}
	case versionMsg:
		quit = f.pump(f.update(msg))
	}
	return quit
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
	for _, want := range []string{"waiting for the new binary at " + p + ".", f.m.install.HintSentence(),
		"This TUI restarts by itself when the new build appears. r restarts now (use it if you installed before starting this TUI). q quits; esc keeps this build running (not upgraded)."} {
		if !strings.Contains(body, want) {
			t.Fatalf("body lacks %q:\n%s", want, body)
		}
	}

	// Nothing changed: a tick keeps waiting.
	stubRunVersion(t, nil)
	if f.pump(f.update(binaryTickMsg{})) || f.m.reexec != "" {
		t.Fatal("quit with an unchanged binary")
	}
	// A changed file must be seen on two ticks in a row; a half-written
	// file that cannot run never restarts.
	replaceBinary(t, p, "the new build", time.Now().Add(time.Hour))
	stubRunVersion(t, errors.New("exec format error"))
	for range 3 {
		if f.pump(f.update(binaryTickMsg{})) || f.m.reexec != "" {
			t.Fatal("restarted although version failed")
		}
	}
	if !strings.Contains(f.m.finalErr, "does not run yet") || !strings.Contains(f.m.finalText(), "exec format error") {
		t.Fatalf("no hint that the new file does not run: %q", f.m.finalErr)
	}
	stubRunVersion(t, nil)
	f.m.binCand = nil
	if f.pump(f.update(binaryTickMsg{})) || f.m.reexec != "" {
		t.Fatal("restarted on the first changed tick")
	}
	if q := f.pump(f.update(binaryTickMsg{})); !q || f.m.reexec != p {
		t.Fatalf("second changed tick: quit=%v reexec=%q, want quit and %q", q, f.m.reexec, p)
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
		if f.pump(f.update(binaryTickMsg{})) {
			t.Fatalf("restarted on a file that changed again (tick %d)", i)
		}
	}
}

func TestFinalScreenUnixRestartNow(t *testing.T) {
	f := newFixture(t)
	p := f.useBinary(t, "same")
	f.enterFinal(t, "linux")
	stubRunVersion(t, errors.New("boom"))
	if f.pump(f.update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})) || f.m.reexec != "" {
		t.Fatal("r restarted although version failed")
	}
	if !strings.Contains(f.m.finalText(), "boom") {
		t.Fatalf("r's error not shown:\n%s", f.m.finalText())
	}
	stubRunVersion(t, nil)
	if q := f.pump(f.update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})); !q || f.m.reexec != p {
		t.Fatalf("r with an unchanged file: quit=%v reexec=%q", q, f.m.reexec)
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

func TestFinalScreenUnixChangedUnchangedChangedDoesNotQuit(t *testing.T) {
	f := newFixture(t)
	p := f.useBinary(t, "old")
	orig, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	f.enterFinal(t, "linux")
	stubRunVersion(t, nil)
	newer := time.Now().Add(time.Hour)
	replaceBinary(t, p, "the new build", newer)
	if f.pump(f.update(binaryTickMsg{})) { // changed: candidate recorded
		t.Fatal("quit on the first changed tick")
	}
	replaceBinary(t, p, "old", orig.ModTime()) // back to the original size and time
	if f.pump(f.update(binaryTickMsg{})) {     // unchanged: candidate dropped
		t.Fatal("quit on an unchanged tick")
	}
	replaceBinary(t, p, "the new build", newer)
	if f.pump(f.update(binaryTickMsg{})) { // changed again, but only once in a row
		t.Fatal("quit although the file was not changed on two ticks in a row")
	}
}

func TestFinalScreenUpdateDoesNotRunVersionInline(t *testing.T) {
	f := newFixture(t)
	p := f.useBinary(t, "old")
	f.enterFinal(t, "linux")
	calls := 0
	old := runVersion
	runVersion = func(string) error { calls++; return nil }
	t.Cleanup(func() { runVersion = old })
	cmd := f.update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	if cmd == nil || calls != 0 {
		t.Fatalf("r: cmd nil=%v, runVersion calls=%d before the command ran", cmd == nil, calls)
	}
	if !f.pump(cmd) || calls != 1 { // the command runs it and the result quits
		t.Fatalf("r command: runVersion calls=%d", calls)
	}
	f.m.reexec, f.m.versionBusy = "", false
	replaceBinary(t, p, "new", time.Now().Add(time.Hour))
	f.update(binaryTickMsg{})
	if cmd := f.update(binaryTickMsg{}); cmd == nil || calls != 1 {
		t.Fatalf("tick: cmd nil=%v, runVersion calls=%d before the command ran", cmd == nil, calls)
	}
}

func TestFinalScreenWithoutBinaryPath(t *testing.T) {
	f := newFixture(t)
	f.m.bin = binaryID{} // invokedBinary failed at startup
	if n := f.enterFinal(t, "linux"); n != 0 {
		t.Fatalf("scheduled %d timers with nothing to watch", n)
	}
	if f.m.mode != modeUpgradeFinal || !strings.Contains(f.m.finalText(), "could not find its own binary") {
		t.Fatalf("mode %v body:\n%s", f.m.mode, f.m.finalText())
	}
	stubRunVersion(t, nil)
	if f.pump(f.update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})) || f.m.reexec != "" || f.m.finalErr == "" {
		t.Fatalf("r with no path: reexec=%q err=%q", f.m.reexec, f.m.finalErr)
	}
	if cmd := f.update(binaryTickMsg{}); cmd != nil {
		t.Fatal("tick did something with no path")
	}
}

func TestFinalScreenFileChangesDuringVersionCheck(t *testing.T) {
	f := newFixture(t)
	p := f.useBinary(t, "old")
	f.enterFinal(t, "linux")
	stubRunVersion(t, nil)
	replaceBinary(t, p, "build one", time.Now().Add(time.Hour))
	f.update(binaryTickMsg{})
	cmd := f.update(binaryTickMsg{}) // candidate confirmed: the check starts
	msg := cmd()
	if _, ok := msg.(versionMsg); !ok {
		if b, isBatch := msg.(tea.BatchMsg); isBatch {
			for _, c := range b {
				if c == nil {
					continue
				}
				if vm, ok := c().(versionMsg); ok {
					msg = vm
				}
			}
		}
	}
	vm, ok := msg.(versionMsg)
	if !ok {
		t.Fatalf("no version check started: %T", msg)
	}
	replaceBinary(t, p, "build two, longer", time.Now().Add(2*time.Hour)) // replaced while `version` ran
	if f.pump(f.update(vm)) || f.m.reexec != "" {
		t.Fatal("restarted on the result for a file that has since changed")
	}
	if f.m.binCand != nil {
		t.Fatal("the stale candidate was kept")
	}
}

func TestFinalScreenOldDrainResultIgnored(t *testing.T) {
	f := newFixture(t)
	p := f.useBinary(t, "old")
	f.enterFinal(t, "linux")
	stubRunVersion(t, nil)
	cur, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	old := versionMsg{path: p, auto: true, info: cur, id: f.m.status.Upgrade.ID}
	f.key("esc")
	if _, _, err := f.ab.CancelDrain(); err != nil {
		t.Fatal(err)
	}
	f.send(statusTickMsg{})
	f.enterFinal(t, "linux") // a new drain reaches final
	if f.m.status.Upgrade.ID == old.id || f.m.mode != modeUpgradeFinal {
		t.Fatalf("setup: ids %d/%d mode %v", f.m.status.Upgrade.ID, old.id, f.m.mode)
	}
	if f.pump(f.update(old)) || f.m.reexec != "" {
		t.Fatal("the old drain's result restarted the TUI")
	}
}

// setDrain puts a drain with n participants straight into the model, the way
// a status tick would, and opens the overlay on it.
func (f *fixture) setDrain(n int, phase bus.DrainPhase) {
	st := bus.DrainStatus{ID: 7, Phase: phase}
	for i := range n {
		st.Participants = append(st.Participants, bus.DrainParticipant{Sender: fmt.Sprintf("agent%02d", i), Live: true})
	}
	f.m.status.Upgrade = st
	f.m.mode = modeUpgrade
	f.m.upgrade.scroll = 0
}

func TestUpgradeErrorsReachToast(t *testing.T) {
	for _, name := range []string{"start", "force", "cancel"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.setDrain(1, bus.DrainDraining)
			before := f.m.status.Upgrade
			f.send(upgradeMsg{err: errors.New(name + " failed")})
			if want := "upgrade: " + name + " failed"; !strings.Contains(f.m.toast, want) {
				t.Fatalf("toast = %q, want %q", f.m.toast, want)
			}
			if f.m.status.Upgrade.ID != before.ID || f.m.status.Upgrade.Phase != before.Phase {
				t.Fatalf("an error changed the drain: %+v", f.m.status.Upgrade)
			}
		})
	}
}

func TestUpgradeConfirmClearedByAnyOtherKey(t *testing.T) {
	check := func(ask string, others []string, confirm string) {
		for _, k := range others {
			f := newFixture(t)
			f.setDrain(2, bus.DrainDraining)
			f.key(ask)
			if f.m.upgrade.confirm != confirm {
				t.Fatalf("%s did not ask: confirm %q", ask, f.m.upgrade.confirm)
			}
			if cmd := f.m.updateUpgrade(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)}); cmd != nil {
				t.Fatalf("%s then %s returned a command", ask, k)
			}
			// The other asking key replaces the question; no key keeps the old one.
			if f.m.upgrade.confirm == confirm {
				t.Fatalf("%s then %s left confirm %q", ask, k, f.m.upgrade.confirm)
			}
			if k != "C" && k != "F" && f.m.upgrade.confirm != "" {
				t.Fatalf("%s then %s left confirm %q", ask, k, f.m.upgrade.confirm)
			}
		}
	}
	check("F", []string{"x", "C", "j"}, confirmForce)
	check("C", []string{"x", "F"}, confirmCancel)
	for _, ask := range []string{"F", "C"} {
		f := newFixture(t)
		f.setDrain(2, bus.DrainDraining)
		f.key(ask)
		f.key("esc")
		if f.m.upgrade.confirm != "" || f.m.mode != modeNormal {
			t.Fatalf("%s then esc: confirm %q mode %v", ask, f.m.upgrade.confirm, f.m.mode)
		}
	}
}

func TestUpgradeOverlayScrolls(t *testing.T) {
	f := newFixture(t)
	f.m.height = 20
	f.setDrain(40, bus.DrainDraining)
	visible, n := f.m.upgradeRows()
	if n != 40 || visible >= n || visible < 3 {
		t.Fatalf("visible %d of %d", visible, n)
	}
	v := ansi.Strip(f.m.View())
	if !strings.Contains(v, "drain #7") || !strings.Contains(v, "agent00") || strings.Contains(v, "agent39") ||
		!strings.Contains(v, fmt.Sprintf("1-%d of 40", visible)) || !strings.Contains(v, "j/k scroll") || !strings.Contains(v, "esc close") {
		t.Fatalf("top view:\n%s", v)
	}
	f.key("j")
	if f.m.upgrade.scroll != 1 || !strings.Contains(ansi.Strip(f.m.View()), fmt.Sprintf("2-%d of 40", visible+1)) {
		t.Fatalf("j: scroll %d", f.m.upgrade.scroll)
	}
	f.key("k")
	f.key("k")
	if f.m.upgrade.scroll != 0 {
		t.Fatalf("k past the top: scroll %d", f.m.upgrade.scroll)
	}
	for range 10 {
		f.send(tea.KeyMsg{Type: tea.KeyPgDown})
	}
	if f.m.upgrade.scroll != n-visible {
		t.Fatalf("pgdown scroll %d, want %d", f.m.upgrade.scroll, n-visible)
	}
	if v := ansi.Strip(f.m.View()); !strings.Contains(v, "agent39") || strings.Contains(v, "agent00") || !strings.Contains(v, "40 of 40") {
		t.Fatalf("bottom view:\n%s", v)
	}
	f.send(tea.KeyMsg{Type: tea.KeyDown})
	if f.m.upgrade.scroll != n-visible {
		t.Fatalf("down past the end: scroll %d", f.m.upgrade.scroll)
	}
	f.send(tea.KeyMsg{Type: tea.KeyPgUp})
	if f.m.upgrade.scroll != n-2*visible {
		t.Fatalf("pgup scroll %d, want %d", f.m.upgrade.scroll, n-2*visible)
	}
	// A status with fewer participants clamps the offset.
	f.m.upgrade.scroll = n - visible
	f.send(statusMsg{st: bus.Status{Upgrade: bus.DrainStatus{ID: 7, Phase: bus.DrainDraining, Participants: f.m.status.Upgrade.Participants[:visible+2]}}})
	if f.m.upgrade.scroll != 2 {
		t.Fatalf("status did not clamp: scroll %d", f.m.upgrade.scroll)
	}
	// Reopening starts at the top.
	f.m.mode = modeNormal
	f.m.openUpgrade()
	if f.m.upgrade.scroll != 0 {
		t.Fatalf("open left scroll %d", f.m.upgrade.scroll)
	}

	g := newFixture(t)
	g.m.height = 20
	g.setDrain(3, bus.DrainDraining)
	gv := ansi.Strip(g.m.View())
	if strings.Contains(gv, " of 3") || strings.Contains(gv, "j/k scroll") || !strings.Contains(gv, "agent02") {
		t.Fatalf("short table shows scroll chrome:\n%s", gv)
	}
	g.key("j")
	if g.m.upgrade.scroll != 0 {
		t.Fatalf("scrolled a table that fits: %d", g.m.upgrade.scroll)
	}
}

func TestStaleStatusDoesNotOverrideDrainResult(t *testing.T) {
	f := newFixture(t)
	f.m.mode = modeNormal
	cmd := f.m.statusCmd() // requested at gen 0, before the drain started
	stale := cmd().(statusMsg)
	stale.st.Upgrade = bus.DrainStatus{}
	f.send(upgradeMsg{st: bus.DrainStatus{ID: 1, Phase: bus.DrainDraining}})
	f.send(stale)
	if got := f.m.status.Upgrade; got.Phase != bus.DrainDraining || got.ID != 1 {
		t.Fatalf("stale status overrode the drain: %+v", got)
	}
	// A status requested after the action applies normally.
	fresh := f.m.statusCmd()().(statusMsg)
	fresh.st.Upgrade = bus.DrainStatus{}
	f.send(fresh)
	if f.m.status.Upgrade.Phase != bus.DrainNone && f.m.status.Upgrade.Phase != "" {
		t.Fatalf("fresh status ignored: %+v", f.m.status.Upgrade)
	}
}

// A stale errored status (an older request than the newest applied) must not
// overwrite statusErr, and a stale success must not clear the newest error;
// the newest status and its error always apply.
func TestStaleStatusErrorIgnored(t *testing.T) {
	f := newFixture(t)
	f.m.mode = modeNormal
	f.send(statusMsg{st: bus.Status{}, req: 5})
	f.send(statusMsg{err: errors.New("stale failure"), req: 4})
	if f.m.statusErr != nil {
		t.Fatalf("a stale errored status set statusErr = %v", f.m.statusErr)
	}
	f.send(statusMsg{err: errors.New("newest failure"), req: 6})
	if f.m.statusErr == nil || f.m.statusErr.Error() != "newest failure" {
		t.Fatalf("the newest error was not applied: %v", f.m.statusErr)
	}
	f.send(statusMsg{st: bus.Status{}, req: 5})
	if f.m.statusErr == nil || f.m.statusErr.Error() != "newest failure" {
		t.Fatalf("a stale success cleared the newest error: %v", f.m.statusErr)
	}
	f.send(statusMsg{st: bus.Status{}, req: 7})
	if f.m.statusErr != nil {
		t.Fatalf("a newer success did not clear the error: %v", f.m.statusErr)
	}
}

func TestCheckFinalUsesNoBusRead(t *testing.T) {
	f := newFixture(t)
	f.m.mode = modeNormal
	f.m.goos = "linux"
	f.m.drained = func(finalAt int64) bool { return finalAt >= 100 }
	f.send(statusMsg{st: bus.Status{Upgrade: bus.DrainStatus{ID: 1, Phase: bus.DrainFinal, FinalAt: 99}}, upgradeGen: f.m.upgradeGen})
	if f.m.mode == modeUpgradeFinal {
		t.Fatal("final screen for a final_at this process opened after")
	}
	f.send(statusMsg{st: bus.Status{Upgrade: bus.DrainStatus{ID: 1, Phase: bus.DrainFinal, FinalAt: 100}}, upgradeGen: f.m.upgradeGen})
	if f.m.mode != modeUpgradeFinal {
		t.Fatalf("mode %v, want the final screen at FinalAt 100", f.m.mode)
	}
}

func TestOlderStatusResultIgnoredWithinOneGeneration(t *testing.T) {
	f := newFixture(t)
	f.m.mode = modeNormal
	f.m.drained = func(int64) bool { return false }
	gen := f.m.upgradeGen
	first, second := f.m.statusCmd(), f.m.statusCmd() // requests 1 and 2 of this generation
	older, newer := first().(statusMsg), second().(statusMsg)
	older.st.Upgrade = bus.DrainStatus{ID: 9, Phase: bus.DrainDraining}
	newer.st.Upgrade = bus.DrainStatus{ID: 9, Phase: bus.DrainFinal, FinalAt: 5}
	if older.upgradeGen != gen || newer.upgradeGen != gen || newer.req <= older.req {
		t.Fatalf("req stamps: older %d newer %d", older.req, newer.req)
	}
	f.send(newer)
	f.send(older)
	if f.m.status.Upgrade.Phase != bus.DrainFinal {
		t.Fatalf("an older status overrode the newer one: %+v", f.m.status.Upgrade)
	}
}

func TestUpgradeOverlayNarrowKeepsRangeLine(t *testing.T) {
	f := newFixture(t)
	f.m.width, f.m.height = 40, 20
	f.setDrain(40, bus.DrainDraining)
	f.m.status.Upgrade.DeadlineAt = f.m.clock().Add(299500 * time.Millisecond).UnixMilli()
	if h := f.m.upgradeHead(); lipgloss.Width(h) <= 36 {
		t.Fatalf("head %q does not wrap at 40 columns; test needs a longer one", h)
	}
	visible, n := f.m.upgradeRows()
	if runtime.GOOS != "windows" {
		squash := func(s string) string { return strings.Join(strings.Fields(strings.ReplaceAll(s, "│", " ")), "") }
		if v := squash(ansi.Strip(f.m.View())); !strings.Contains(v, squash(f.m.upgradeInstall())) {
			t.Fatalf("the install line is clipped:\n%s", v)
		}
	}
	f.key("pgdown")
	v := ansi.Strip(f.m.View())
	last := f.m.upgrade.scroll + visible
	if !strings.Contains(v, fmt.Sprintf("%d-%d of %d", f.m.upgrade.scroll+1, last, n)) || !strings.Contains(v, fmt.Sprintf("agent%02d", last-1)) {
		t.Fatalf("range line or last row clipped:\n%s", v)
	}
}

func TestUpgradeLongReplyTruncated(t *testing.T) {
	f := newFixture(t)
	f.setDrain(2, bus.DrainDraining)
	reply := strings.Repeat("r", 200)
	f.m.status.Upgrade.Participants[0].Reply = reply
	f.m.status.Upgrade.Participants[0].Ready = true
	v := ansi.Strip(f.m.View())
	if strings.Contains(v, reply) || !strings.Contains(v, "…") || !strings.Contains(v, "ready  agent00") || !strings.Contains(v, "agent01") {
		t.Fatalf("long reply not truncated with sender and state kept:\n%s", v)
	}
}

// A dismissed final screen stays dismissed for its drain ID; a new drain that
// drained enters it again.
func TestFinalSeenSuppressesOnlyTheDismissedDrain(t *testing.T) {
	f := newFixture(t)
	f.m.mode = modeNormal
	f.m.goos = "linux"
	f.m.drained = func(int64) bool { return true }
	final := func(id int64) statusMsg {
		return statusMsg{st: bus.Status{Upgrade: bus.DrainStatus{ID: id, Phase: bus.DrainFinal, FinalAt: 100 + id}}, upgradeGen: f.m.upgradeGen}
	}
	f.send(final(1))
	if f.m.mode != modeUpgradeFinal {
		t.Fatalf("mode %v, want the final screen for drain 1", f.m.mode)
	}
	f.key("esc")
	if f.m.mode != modeNormal {
		t.Fatalf("esc: mode %v", f.m.mode)
	}
	f.send(final(1))
	if f.m.mode != modeNormal {
		t.Fatalf("mode %v: the final screen re-entered for the dismissed drain 1", f.m.mode)
	}
	f.send(final(2))
	if f.m.mode != modeUpgradeFinal {
		t.Fatalf("mode %v, want the final screen for the new drain 2", f.m.mode)
	}
}

// A status message that carries no request number is older than any applied
// one and is dropped (statusCmd always stamps from 1).
func TestUnstampedStatusIsDropped(t *testing.T) {
	f := newFixture(t)
	f.m.mode = modeNormal
	f.m.drained = func(int64) bool { return false }
	fresh := f.m.statusCmd()().(statusMsg)
	fresh.st.Upgrade = bus.DrainStatus{ID: 4, Phase: bus.DrainDraining}
	f.send(fresh)
	next, _ := f.m.Update(statusMsg{st: bus.Status{Upgrade: bus.DrainStatus{ID: 5, Phase: bus.DrainDraining}}, upgradeGen: f.m.upgradeGen})
	if got := next.(Model).status.Upgrade.ID; got != 4 {
		t.Fatalf("unstamped status applied: drain %d, want 4", got)
	}
}
