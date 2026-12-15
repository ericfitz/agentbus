package bus

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const wakeSock = "/tmp/agentbus-test/codex.sock"

// regKeyed registers name on b under key (a Codex thread id).
func regKeyed(t *testing.T, b *Bus, name, key string) {
	t.Helper()
	if _, err := b.RegisterSession(RegisterOptions{Name: name, Context: "repo", Resume: true, SessionKey: key}); err != nil {
		t.Fatal(err)
	}
}

// armed registers name under key and arms its target row.
func armed(t *testing.T, b *Bus, name, key string) {
	t.Helper()
	regKeyed(t, b, name, key)
	if err := b.ArmCodexWakeTarget(name, key, wakeSock); err != nil {
		t.Fatal(err)
	}
}

func target(t *testing.T, b *Bus, name string) (CodexWakeTarget, bool) {
	t.Helper()
	tg, ok, err := b.CodexWakeTargetFor(name)
	if err != nil {
		t.Fatal(err)
	}
	return tg, ok
}

func setCounts(t *testing.T, b *Bus, name string, headless, unanswered, failed int) {
	t.Helper()
	if _, err := b.db.Exec("UPDATE codex_wake_targets SET headless_wakes=?, wakes_unanswered=?, failed_wakes=?, last_wake_at=777 WHERE sender=?", headless, unanswered, failed, name); err != nil {
		t.Fatal(err)
	}
}

func TestArmCreatesRow(t *testing.T) {
	b := newTestBus(t)
	now := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	b.Now = func() time.Time { return now }
	armed(t, b, "Sam", "K1")
	tg, ok := target(t, b, "Sam")
	if !ok {
		t.Fatal("no row")
	}
	want := CodexWakeTarget{Sender: "Sam", ThreadID: "K1", SocketPath: wakeSock, Daemon: b.Harness(), HumanSeenAt: now.UnixMilli()}
	if tg != want {
		t.Fatalf("row = %+v, want %+v", tg, want)
	}
}

func TestArmTwiceKeepsCounts(t *testing.T) {
	b := newTestBus(t)
	armed(t, b, "Sam", "K1")
	seen := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	b.Now = func() time.Time { return seen.Add(time.Hour) }
	if _, err := b.db.Exec("UPDATE codex_wake_targets SET human_seen_at=?, headless_wakes=2, wakes_unanswered=1, failed_wakes=3, last_wake_at=777, off=1, socket_path='/old', harness_pid=99, harness_start=98 WHERE sender='Sam'", seen.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := b.ArmCodexWakeTarget("Sam", "K1", "/new/sock"); err != nil {
		t.Fatal(err)
	}
	tg, _ := target(t, b, "Sam")
	want := CodexWakeTarget{Sender: "Sam", ThreadID: "K1", SocketPath: "/new/sock", Daemon: b.Harness(),
		HumanSeenAt: seen.UnixMilli(), LastWakeAt: 777, HeadlessWakes: 2, WakesUnanswered: 1}
	if tg != want {
		t.Fatalf("row = %+v, want %+v", tg, want)
	}
}

func TestArmRefusedForNonOwner(t *testing.T) {
	b := newTestBus(t)
	regKeyed(t, b, "Sam", "K1")
	other := otherBus(t, b.cfg)
	if err := other.ArmCodexWakeTarget("Sam", "K1", wakeSock); err == nil {
		t.Fatal("another handle must not arm")
	}
	if err := b.ArmCodexWakeTarget("Sam", "K2", wakeSock); err == nil {
		t.Fatal("a session under another key must not arm")
	}
	if err := b.ArmCodexWakeTarget("Pat", "K1", wakeSock); err == nil {
		t.Fatal("an unregistered name must not arm")
	}
	if err := b.EndSessions(); err != nil {
		t.Fatal(err)
	}
	if err := b.ArmCodexWakeTarget("Sam", "K1", wakeSock); err == nil {
		t.Fatal("an ended session must not arm")
	}
	if n := countRows(t, b, "SELECT count(*) FROM codex_wake_targets"); n != 0 {
		t.Fatalf("%d rows written by refused arms", n)
	}
}

func TestArmNewThreadResetsRow(t *testing.T) {
	b := newTestBus(t)
	armed(t, b, "Sam", "K1")
	setCounts(t, b, "Sam", 2, 2, 1)
	// A register under another key drops the row; arming again starts fresh,
	// and so does a direct re-arm for a different thread.
	if _, err := b.db.Exec("UPDATE sessions SET session_key='K2' WHERE sender='Sam'"); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Hour)
	b.Now = func() time.Time { return later }
	if err := b.ArmCodexWakeTarget("Sam", "K2", wakeSock); err != nil {
		t.Fatal(err)
	}
	tg, _ := target(t, b, "Sam")
	if tg.ThreadID != "K2" || tg.HeadlessWakes != 0 || tg.WakesUnanswered != 0 || tg.FailedWakes != 0 || tg.LastWakeAt != 0 || tg.HumanSeenAt != b.nowMs() {
		t.Fatalf("row not fresh: %+v", tg)
	}
}

func TestArmRemovesOtherSendersRowForThread(t *testing.T) {
	b := newTestBus(t)
	armed(t, b, "Sam", "K1")
	if _, err := b.db.Exec("UPDATE sessions SET session_key='K9' WHERE sender='Sam'"); err != nil {
		t.Fatal(err)
	}
	// Pat now owns thread K1 (Sam's row for it is stale).
	if _, err := b.db.Exec("INSERT INTO codex_wake_targets(sender,thread_id,socket_path) VALUES('Pat','K7','/x')"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.Exec("UPDATE codex_wake_targets SET thread_id='K7' WHERE sender='Sam'"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.Exec("UPDATE sessions SET session_key='K7' WHERE sender='Sam'"); err != nil {
		t.Fatal(err)
	}
	if err := b.ArmCodexWakeTarget("Sam", "K7", wakeSock); err != nil {
		t.Fatal(err)
	}
	if _, ok := target(t, b, "Pat"); ok {
		t.Fatal("Pat's row for Sam's thread survived")
	}
	if _, ok := target(t, b, "Sam"); !ok {
		t.Fatal("Sam's row is gone")
	}
}

func TestArmRejectsBadInput(t *testing.T) {
	b := newTestBus(t)
	regKeyed(t, b, "Sam", "K1")
	for name, args := range map[string][3]string{
		"bad name":        {"Sam/sub", "K1", wakeSock},
		"empty name":      {"", "K1", wakeSock},
		"relative socket": {"Sam", "K1", "codex.sock"},
		"empty socket":    {"Sam", "K1", ""},
		"invalid key":     {"Sam", "bad key\n", wakeSock},
		"empty key":       {"Sam", "", wakeSock},
	} {
		if err := b.ArmCodexWakeTarget(args[0], args[1], args[2]); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if n := countRows(t, b, "SELECT count(*) FROM codex_wake_targets"); n != 0 {
		t.Fatalf("%d rows written by rejected arms", n)
	}
}

func TestRegisterRenameDeletesTarget(t *testing.T) {
	b := newTestBus(t)
	armed(t, b, "Sam", "K1")
	if _, err := b.RegisterSession(RegisterOptions{Name: "Sam2", Context: "repo", Resume: true, SessionKey: "K1", Rename: true}); err != nil {
		t.Fatal(err)
	}
	if _, ok := target(t, b, "Sam"); ok {
		t.Fatal("the old name's row survived a rename")
	}
	if n := countRows(t, b, "SELECT count(*) FROM codex_wake_targets"); n != 0 {
		t.Fatalf("%d rows after rename", n)
	}
}

func TestRegisterOtherKeyDeletesTarget(t *testing.T) {
	b := newTestBus(t)
	armed(t, b, "Sam", "K1")
	if _, err := b.RegisterSession(RegisterOptions{Name: "Sam", Context: "repo", Resume: true, SessionKey: "K9", Clear: true}); err != nil {
		t.Fatal(err)
	}
	if _, ok := target(t, b, "Sam"); ok {
		t.Fatal("row survived a register under another key")
	}
}

func TestRegisterKeylessDeletesTarget(t *testing.T) {
	b := newTestBus(t)
	armed(t, b, "Sam", "K1")
	if _, err := b.RegisterSession(RegisterOptions{Name: "Sam", Context: "repo", Resume: true}); err != nil {
		t.Fatal(err)
	}
	if _, ok := target(t, b, "Sam"); ok {
		t.Fatal("row survived a keyless register")
	}
}

func TestRegisterSameKeyKeepsTarget(t *testing.T) {
	b := newTestBus(t)
	armed(t, b, "Sam", "K1")
	setCounts(t, b, "Sam", 2, 1, 0)
	regKeyed(t, b, "Sam", "K1")
	tg, ok := target(t, b, "Sam")
	if !ok || tg.HeadlessWakes != 2 || tg.WakesUnanswered != 1 {
		t.Fatalf("row = %+v, %v", tg, ok)
	}
}

func TestSubagentRegisterKeepsTarget(t *testing.T) {
	b := newTestBus(t)
	armed(t, b, "Sam", "K1")
	if _, err := b.RegisterSession(RegisterOptions{Name: "worker", Parent: "Sam", Context: "repo", Resume: true}); err != nil {
		t.Fatal(err)
	}
	if _, ok := target(t, b, "Sam"); !ok {
		t.Fatal("a subagent register deleted the parent's row")
	}
}

func TestTickDeletesTargetWithoutBinding(t *testing.T) {
	b := newTestBus(t)
	armed(t, b, "Sam", "K1")
	b.Tick(context.Background())
	if _, ok := target(t, b, "Sam"); !ok {
		t.Fatal("row removed while its binding and session exist")
	}
	// Past cursor_idle_hours with no live session, the binding goes, and the
	// row with it.
	if err := b.EndSessions(); err != nil {
		t.Fatal(err)
	}
	b.Now = func() time.Time { return time.Now().Add(time.Duration(b.cfg.CursorIdleHours+1) * time.Hour) }
	b.Tick(context.Background())
	if n := countRows(t, b, "SELECT count(*) FROM session_bindings"); n != 0 {
		t.Fatalf("%d bindings left", n)
	}
	if _, ok := target(t, b, "Sam"); ok {
		t.Fatal("row survived the loss of its binding")
	}
}

func TestTickDeletesTargetBoundToAnotherSender(t *testing.T) {
	b := newTestBus(t)
	armed(t, b, "Sam", "K1")
	// A schema-17 build renamed the identity: the binding now maps the
	// thread to another sender, and Sam's row is stale.
	if _, err := b.db.Exec("UPDATE session_bindings SET sender='Sam2' WHERE session_key='K1'"); err != nil {
		t.Fatal(err)
	}
	b.Tick(context.Background())
	if _, ok := target(t, b, "Sam"); ok {
		t.Fatal("a row whose thread is bound to another sender survived")
	}
}

func TestTakeCodexHumanTurn(t *testing.T) {
	b := newTestBus(t)
	armed(t, b, "Sam", "K1")
	setCounts(t, b, "Sam", 2, 1, 1)
	before, _ := target(t, b, "Sam")
	if b.TakeCodexHumanTurn("Sam") {
		t.Fatal("no marker: must be false")
	}
	if after, _ := target(t, b, "Sam"); after != before {
		t.Fatalf("row changed without a marker: %+v -> %+v", before, after)
	}
	at := time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC)
	b.Now = func() time.Time { return at }
	if err := b.NoteHumanTurn("Sam"); err != nil {
		t.Fatal(err)
	}
	if !b.TakeCodexHumanTurn("Sam") {
		t.Fatal("marker present: must be true")
	}
	tg, _ := target(t, b, "Sam")
	want := before
	want.HumanSeenAt, want.HeadlessWakes = at.UnixMilli(), 0
	if tg != want {
		t.Fatalf("row = %+v, want %+v", tg, want)
	}
	if b.TakeCodexHumanTurn("Sam") {
		t.Fatal("second take must be false")
	}
}

// A take for an identity with no row still consumes the marker and is true.
func TestTakeCodexHumanTurnWithoutRow(t *testing.T) {
	b := newTestBus(t)
	if err := b.NoteHumanTurn("Sam"); err != nil {
		t.Fatal(err)
	}
	if !b.TakeCodexHumanTurn("Sam") {
		t.Fatal("marker must be taken")
	}
	if b.TakeHumanTurn("Sam") {
		t.Fatal("marker must be gone")
	}
}

func TestNoteCodexWakeReceive(t *testing.T) {
	b := newTestBus(t)
	armed(t, b, "Sam", "K1")
	setCounts(t, b, "Sam", 2, 2, 1)
	before, _ := target(t, b, "Sam")
	if err := b.NoteCodexWakeReceive("Sam"); err != nil {
		t.Fatal(err)
	}
	want := before
	want.WakesUnanswered = 0
	if after, _ := target(t, b, "Sam"); after != want {
		t.Fatalf("row = %+v, want %+v", after, want)
	}
	if err := b.NoteCodexWakeReceive("Nobody"); err != nil {
		t.Fatalf("unknown sender: %v", err)
	}
	if n := countRows(t, b, "SELECT count(*) FROM codex_wake_targets"); n != 1 {
		t.Fatalf("%d rows", n)
	}
}

// With nothing to zero, a receive writes nothing (builder's call 14).
func TestNoteCodexWakeReceiveAddsNoWrite(t *testing.T) {
	b := newTestBus(t)
	armed(t, b, "Sam", "K1")
	var before, after int64
	if err := b.db.QueryRow("PRAGMA data_version").Scan(&before); err != nil {
		t.Fatal(err)
	}
	other := otherBus(t, b.cfg)
	if err := other.NoteCodexWakeReceive("Sam"); err != nil {
		t.Fatal(err)
	}
	if err := b.db.QueryRow("PRAGMA data_version").Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatal("a receive with nothing to zero wrote to the database")
	}
}

func TestCountCodexBridgeWake(t *testing.T) {
	b := newTestBus(t)
	armed(t, b, "Sam", "K1")
	for i := 0; i < 2; i++ {
		if err := b.CountCodexBridgeWake("Sam"); err != nil {
			t.Fatal(err)
		}
	}
	tg, _ := target(t, b, "Sam")
	if tg.HeadlessWakes != 2 || tg.WakesUnanswered != 0 || tg.LastWakeAt != 0 {
		t.Fatalf("row = %+v", tg)
	}
	if err := b.CountCodexBridgeWake("Nobody"); err != nil {
		t.Fatalf("no row must not be an error: %v", err)
	}
}

func TestDropCodexWakeTarget(t *testing.T) {
	b := newTestBus(t)
	armed(t, b, "Sam", "K1")
	if err := b.DropCodexWakeTarget("Sam"); err != nil {
		t.Fatal(err)
	}
	if _, ok := target(t, b, "Sam"); ok {
		t.Fatal("row survived")
	}
	if err := b.DropCodexWakeTarget("Sam"); err != nil {
		t.Fatalf("second drop: %v", err)
	}
}

// A process that must refuse writes leaves the marker for one that can.
func TestTakeCodexHumanTurnRefusedWhenIncompatible(t *testing.T) {
	b := newTestBus(t)
	armed(t, b, "Sam", "K1")
	if err := b.NoteHumanTurn("Sam"); err != nil {
		t.Fatal(err)
	}
	b.incompatible.Store(1)
	if b.TakeCodexHumanTurn("Sam") {
		t.Fatal("an incompatible process must not take")
	}
	if _, err := os.Stat(filepath.Join(b.humanTurnDir(), parkFileName("Sam"))); err != nil {
		t.Fatalf("marker lost: %v", err)
	}
	if err := b.ArmCodexWakeTarget("Sam", "K1", wakeSock); !errors.Is(err, ErrRestartRequired) {
		t.Fatalf("arm = %v", err)
	}
}
