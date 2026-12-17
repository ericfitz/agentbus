package bus

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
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

// Reset removes humanturn/ between NoteHumanTurn's MkdirAll and its create:
// the note makes the directory again once and still succeeds.
func TestNoteHumanTurnSurvivesResetOfItsDirectory(t *testing.T) {
	b := newTestBus(t)
	calls := 0
	b.afterMarkerDir = func() {
		calls++
		if calls == 1 {
			if err := os.RemoveAll(b.humanTurnDir()); err != nil {
				t.Error(err)
			}
		}
	}
	if err := b.NoteHumanTurn("Sam"); err != nil {
		t.Fatalf("NoteHumanTurn after a racing Reset = %v, want nil", err)
	}
	if calls != 2 {
		t.Errorf("marker directory made %d times, want 2 (one retry)", calls)
	}
	if !b.TakeHumanTurn("Sam") {
		t.Error("the marker is missing")
	}
	// A directory removed on both attempts is still the internal error.
	b.afterMarkerDir = func() { _ = os.RemoveAll(b.humanTurnDir()) }
	if err := b.NoteHumanTurn("Sam"); err == nil {
		t.Error("NoteHumanTurn succeeded with the directory removed twice")
	}
}

func TestNoteHumanTurnRefreshesMtime(t *testing.T) {
	b := newTestBus(t)
	t1 := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Hour)
	b.Now = func() time.Time { return t1 }
	if err := b.NoteHumanTurn("Sam"); err != nil {
		t.Fatal(err)
	}
	b.Now = func() time.Time { return t2 }
	if err := b.NoteHumanTurn("Sam"); err != nil {
		t.Fatal(err)
	}
	at, ok := b.TakeHumanTurnAt("Sam")
	if !ok || at.Unix() != t2.Unix() {
		t.Fatalf("TakeHumanTurnAt = %v, %v; want %v, true", at, ok, t2)
	}
	if _, ok := b.TakeHumanTurnAt("Sam"); ok {
		t.Fatal("second take must not succeed")
	}
}

func TestTakeHumanTurnAtSingleWinner(t *testing.T) {
	b := newTestBus(t)
	if err := b.NoteHumanTurn("Sam"); err != nil {
		t.Fatal(err)
	}
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, ok := b.TakeHumanTurnAt("Sam"); ok {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("%d winners, want 1", wins.Load())
	}
}

// A take leaves nothing behind in the marker directory.
func TestTakeHumanTurnAtLeavesNoClaimFile(t *testing.T) {
	b := newTestBus(t)
	if err := b.NoteHumanTurn("Sam"); err != nil {
		t.Fatal(err)
	}
	if _, ok := b.TakeHumanTurnAt("Sam"); !ok {
		t.Fatal("take failed")
	}
	left, err := os.ReadDir(b.humanTurnDir())
	if err != nil || len(left) != 0 {
		t.Fatalf("leftovers %v, err %v", left, err)
	}
}

// Tick removes claim files older than an hour and nothing else.
func TestTickSweepsStaleClaimFiles(t *testing.T) {
	b := newTestBus(t)
	now := time.Now()
	b.Now = func() time.Time { return now }
	dir := b.humanTurnDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]time.Duration{
		"mfrggzdf.take-1-1": 61 * time.Minute,
		"mfrggzdf.take-2-2": 59 * time.Minute,
		"mfrggzdg":          2 * time.Hour,
	}
	for name, age := range files {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	b.Tick(context.Background())
	for name, wantGone := range map[string]bool{"mfrggzdf.take-1-1": true, "mfrggzdf.take-2-2": false, "mfrggzdg": false} {
		_, err := os.Stat(filepath.Join(dir, name))
		if gone := os.IsNotExist(err); gone != wantGone {
			t.Errorf("%s: gone=%v, want %v", name, gone, wantGone)
		}
	}
}

// The sweep ages a claim entry by its own mtime: a fresh symlink to an old
// target is not swept.
func TestTickSweepAgesASymlinkNotItsTarget(t *testing.T) {
	b := newTestBus(t)
	now := time.Now()
	b.Now = func() time.Time { return now }
	dir := b.humanTurnDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "old")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	old := now.Add(-2 * time.Hour)
	if err := os.Chtimes(target, old, old); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "mfrggzdf.take-1-1")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	b.Tick(context.Background())
	if _, err := os.Lstat(link); err != nil {
		t.Fatalf("a fresh symlink was swept for its old target: %v", err)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("the target is gone: %v", err)
	}
}
