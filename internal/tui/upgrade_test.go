package tui

import (
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/ericfitz/agentbus/internal/bus"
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
