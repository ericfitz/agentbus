package bus

import (
	"os"
	"path/filepath"
	"testing"
)

func TestHumanTurnTakeOnce(t *testing.T) {
	b := newTestBus(t)
	if b.TakeHumanTurn("Sam") {
		t.Fatal("no marker yet")
	}
	if err := b.NoteHumanTurn("Sam"); err != nil {
		t.Fatal(err)
	}
	if !b.TakeHumanTurn("Sam") {
		t.Fatal("first take must see the marker")
	}
	if b.TakeHumanTurn("Sam") {
		t.Fatal("second take must not")
	}
	for i := 0; i < 2; i++ {
		if err := b.NoteHumanTurn("Sam"); err != nil {
			t.Fatal(err)
		}
	}
	if !b.TakeHumanTurn("Sam") || b.TakeHumanTurn("Sam") {
		t.Fatal("two notes must give one take")
	}
	if err := b.NoteHumanTurn("Sam"); err != nil {
		t.Fatal(err)
	}
	if b.TakeHumanTurn("Pat") {
		t.Fatal("a note for Sam must not satisfy Pat")
	}
	if !b.TakeHumanTurn("Sam") {
		t.Fatal("Sam's marker must survive Pat's take")
	}
}

func TestHumanTurnRejectsBadName(t *testing.T) {
	b := newTestBus(t)
	for _, as := range []string{"Sam/sub", ""} {
		if err := b.NoteHumanTurn(as); err == nil {
			t.Errorf("NoteHumanTurn(%q) must fail", as)
		}
		if b.TakeHumanTurn(as) {
			t.Errorf("TakeHumanTurn(%q) must be false", as)
		}
	}
}

func TestHumanTurnDirMode(t *testing.T) {
	b := newTestBus(t)
	if err := b.NoteHumanTurn("Sam"); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(b.cfg.DataDirectory, "humanturn"))
	if err != nil || !fi.IsDir() {
		t.Fatalf("humanturn dir: %v", err)
	}
	if m := fi.Mode().Perm(); m&0o077 != 0 && filepath.Separator == '/' {
		t.Fatalf("dir mode %v", m)
	}
}

func TestResetClearsHumanTurns(t *testing.T) {
	b := newTestBus(t)
	if err := b.NoteHumanTurn("Sam"); err != nil {
		t.Fatal(err)
	}
	if err := b.Reset(); err != nil {
		t.Fatal(err)
	}
	if b.TakeHumanTurn("Sam") {
		t.Fatal("Reset must clear human-turn markers")
	}
}
