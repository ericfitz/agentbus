package bus

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ericfitz/agentbus/internal/procs"
)

// wakeSock and newSock are absolute on every OS: "/tmp/..." has no volume, so
// it is not absolute on Windows and ArmCodexWakeTarget refuses it there (#96).
var (
	wakeSock = filepath.Join(os.TempDir(), "agentbus-test", "codex.sock")
	newSock  = filepath.Join(os.TempDir(), "agentbus-test", "new.sock")
)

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
	if err := b.ArmCodexWakeTarget("Sam", "K1", newSock); err != nil {
		t.Fatal(err)
	}
	tg, _ := target(t, b, "Sam")
	want := CodexWakeTarget{Sender: "Sam", ThreadID: "K1", SocketPath: newSock, Daemon: b.Harness(),
		HumanSeenAt: seen.UnixMilli(), LastWakeAt: 777, HeadlessWakes: 2, WakesUnanswered: 1}
	if tg != want {
		t.Fatalf("row = %+v, want %+v", tg, want)
	}
}

func wantNotRegistered(t *testing.T, err error, what string) {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || e.Code != "not_registered" {
		t.Fatalf("%s: err = %v, want not_registered", what, err)
	}
}

func TestArmRefusedForNonOwner(t *testing.T) {
	b := newTestBus(t)
	regKeyed(t, b, "Sam", "K1")
	other := otherBus(t, b.cfg)
	wantNotRegistered(t, other.ArmCodexWakeTarget("Sam", "K1", wakeSock), "another handle must not arm")
	wantNotRegistered(t, b.ArmCodexWakeTarget("Sam", "K2", wakeSock), "a session under another key must not arm")
	wantNotRegistered(t, b.ArmCodexWakeTarget("Pat", "K1", wakeSock), "an unregistered name must not arm")
	if err := b.EndSessions(); err != nil {
		t.Fatal(err)
	}
	wantNotRegistered(t, b.ArmCodexWakeTarget("Sam", "K1", wakeSock), "an ended session must not arm")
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
		"rooted, no volume on Windows, relative elsewhere": {"Sam", "K1", `\tmp\codex.sock`},
		"empty socket": {"Sam", "K1", ""},
		"invalid key":  {"Sam", "bad key\n", wakeSock},
		"empty key":    {"Sam", "", wakeSock},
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

// With nothing to zero, a receive writes nothing (builder's call 14). An
// UPDATE that sets a column to its current value does not move data_version,
// so writes are observed with a temp trigger on the target table.
func TestNoteCodexWakeReceiveAddsNoWrite(t *testing.T) {
	b := newTestBus(t)
	armed(t, b, "Sam", "K1")
	for _, q := range []string{
		"CREATE TABLE write_log(n INTEGER)",
		"CREATE TRIGGER count_writes AFTER UPDATE ON codex_wake_targets BEGIN INSERT INTO write_log VALUES (1); END",
	} {
		if _, err := b.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.NoteCodexWakeReceive("Sam"); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, b, "SELECT count(*) FROM write_log"); n != 0 {
		t.Fatalf("a receive with nothing to zero wrote %d time(s)", n)
	}
	setCounts(t, b, "Sam", 0, 2, 0)
	base := countRows(t, b, "SELECT count(*) FROM write_log")
	if err := b.NoteCodexWakeReceive("Sam"); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, b, "SELECT count(*) FROM write_log"); n != base+1 {
		t.Fatalf("a receive with a count to zero wrote %d time(s), want 1", n-base)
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

// armedEnded arms name under key and then ends the session, the state an
// outliving waker looks for.
func armedEnded(t *testing.T, b *Bus, name, key string) {
	t.Helper()
	armed(t, b, name, key)
	if err := b.EndSessions(); err != nil {
		t.Fatal(err)
	}
}

func fixedNow(b *Bus) time.Time {
	now := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	b.Now = func() time.Time { return now }
	return now
}

func candidateNames(t *testing.T, b *Bus) []string {
	t.Helper()
	cs, err := b.CodexWakeCandidates()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, c := range cs {
		names = append(names, c.Sender)
	}
	return names
}

func TestCandidates(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, b *Bus)
		want  []string
	}{
		{"session ended", func(t *testing.T, b *Bus) {}, []string{"Sam"}},
		{"off", func(t *testing.T, b *Bus) { mustExec(t, b.sqldb, "UPDATE codex_wake_targets SET off=1") }, nil},
		{"binding deleted", func(t *testing.T, b *Bus) { mustExec(t, b.sqldb, "DELETE FROM session_bindings") }, nil},
		{"binding maps to another sender", func(t *testing.T, b *Bus) {
			mustExec(t, b.sqldb, "UPDATE session_bindings SET sender='Other'")
		}, nil},
		{"live row holds the name", func(t *testing.T, b *Bus) {
			mustExec(t, b.sqldb, "INSERT INTO sessions(sender,context,owner,heartbeat,registered_at,session_key) VALUES('Sam','x','o',?,1,'K9')", b.nowMs())
		}, nil},
		{"live row holds the key under another name", func(t *testing.T, b *Bus) {
			mustExec(t, b.sqldb, "INSERT INTO sessions(sender,context,owner,heartbeat,registered_at,session_key) VALUES('Zed','x','o',?,1,'K1')", b.nowMs())
		}, nil},
		{"stale row for the key does not exclude", func(t *testing.T, b *Bus) {
			mustExec(t, b.sqldb, "INSERT INTO sessions(sender,context,owner,heartbeat,registered_at,session_key) VALUES('Zed','x','o',1,1,'K1')")
		}, []string{"Sam"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newTestBus(t)
			fixedNow(b)
			armedEnded(t, b, "Sam", "K1")
			tc.setup(t, b)
			got := candidateNames(t, b)
			if len(got) != len(tc.want) || (len(got) == 1 && got[0] != tc.want[0]) {
				t.Fatalf("candidates = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCandidatesOrderedBySender(t *testing.T) {
	b := newTestBus(t)
	fixedNow(b)
	armed(t, b, "Zoe", "K3")
	armed(t, b, "Amy", "K1")
	armed(t, b, "Max", "K2")
	if err := b.EndSessions(); err != nil {
		t.Fatal(err)
	}
	got := candidateNames(t, b)
	if len(got) != 3 || got[0] != "Amy" || got[1] != "Max" || got[2] != "Zoe" {
		t.Fatalf("candidates = %v", got)
	}
}

func TestClaimCountsAndStamps(t *testing.T) {
	b := newTestBus(t)
	now := fixedNow(b)
	armedEnded(t, b, "Sam", "K1")
	tg, _ := target(t, b, "Sam")
	ok, err := b.ClaimCodexWake(tg, 3, 3)
	if err != nil || !ok {
		t.Fatalf("claim = %v, %v", ok, err)
	}
	got, _ := target(t, b, "Sam")
	if got.HeadlessWakes != 1 || got.WakesUnanswered != 1 || got.LastWakeAt != now.UnixMilli() {
		t.Fatalf("row = %+v", got)
	}
}

func TestClaimTwoHandlesOneWinner(t *testing.T) {
	a, b := leasePair(t)
	fixedNow(a)
	fixedNow(b)
	armedEnded(t, a, "Sam", "K1")
	for round := 1; round <= 50; round++ {
		mustExec(t, a.sqldb, "UPDATE codex_wake_targets SET last_wake_at=?", round)
		ta, _ := target(t, a, "Sam")
		tb, _ := target(t, b, "Sam")
		var wins atomic.Int32
		var wg sync.WaitGroup
		for _, h := range []struct {
			bus *Bus
			tg  CodexWakeTarget
		}{{a, ta}, {b, tb}} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ok, err := h.bus.ClaimCodexWake(h.tg, 1000, 1000)
				if err != nil {
					t.Error(err)
				}
				if ok {
					wins.Add(1)
				}
			}()
		}
		wg.Wait()
		if wins.Load() != 1 {
			t.Fatalf("round %d: %d winners", round, wins.Load())
		}
	}
}

func TestClaimSameMillisecond(t *testing.T) {
	b := newTestBus(t)
	fixedNow(b)
	armedEnded(t, b, "Sam", "K1")
	tg, _ := target(t, b, "Sam")
	if ok, err := b.ClaimCodexWake(tg, 1000, 1000); err != nil || !ok {
		t.Fatalf("first claim = %v, %v", ok, err)
	}
	if ok, err := b.ClaimCodexWake(tg, 1000, 1000); err != nil || ok {
		t.Fatalf("second claim from the pre-claim read = %v, %v; want false", ok, err)
	}
	// A fresh read still claims: last_wake_at moved past the millisecond.
	fresh, _ := target(t, b, "Sam")
	if ok, err := b.ClaimCodexWake(fresh, 1000, 1000); err != nil || !ok {
		t.Fatalf("claim from a fresh read = %v, %v", ok, err)
	}
	if got, _ := target(t, b, "Sam"); got.LastWakeAt <= fresh.LastWakeAt {
		t.Fatalf("last_wake_at %d did not advance past %d", got.LastWakeAt, fresh.LastWakeAt)
	}
}

func TestClaimRefused(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, b *Bus, tg *CodexWakeTarget)
	}{
		{"headless cap", func(t *testing.T, b *Bus, _ *CodexWakeTarget) { setCounts(t, b, "Sam", 3, 0, 0) }},
		{"unanswered cap", func(t *testing.T, b *Bus, _ *CodexWakeTarget) { setCounts(t, b, "Sam", 0, 3, 0) }},
		{"off", func(t *testing.T, b *Bus, _ *CodexWakeTarget) {
			mustExec(t, b.sqldb, "UPDATE codex_wake_targets SET off=1")
		}},
		{"live session holds the name", func(t *testing.T, b *Bus, _ *CodexWakeTarget) {
			mustExec(t, b.sqldb, "INSERT INTO sessions(sender,context,owner,heartbeat,registered_at,session_key) VALUES('Sam','x','o',?,1,'K9')", b.nowMs())
		}},
		{"live session holds the key", func(t *testing.T, b *Bus, _ *CodexWakeTarget) {
			mustExec(t, b.sqldb, "INSERT INTO sessions(sender,context,owner,heartbeat,registered_at,session_key) VALUES('Zed','x','o',?,1,'K1')", b.nowMs())
		}},
		{"thread id changed", func(t *testing.T, b *Bus, tg *CodexWakeTarget) { tg.ThreadID = "K2" }},
		{"row changed since the read", func(t *testing.T, b *Bus, tg *CodexWakeTarget) { tg.LastWakeAt-- }},
		{"no row", func(t *testing.T, b *Bus, tg *CodexWakeTarget) { tg.Sender = "Nobody" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newTestBus(t)
			fixedNow(b)
			armedEnded(t, b, "Sam", "K1")
			setCounts(t, b, "Sam", 0, 0, 0)
			tg, _ := target(t, b, "Sam")
			tc.mutate(t, b, &tg)
			before := rowDump(t, b)
			ok, err := b.ClaimCodexWake(tg, 3, 3)
			if err != nil || ok {
				t.Fatalf("claim = %v, %v; want false, nil", ok, err)
			}
			if after := rowDump(t, b); after != before {
				t.Fatalf("a refused claim wrote: %q -> %q", before, after)
			}
		})
	}
}

func rowDump(t *testing.T, b *Bus) string {
	t.Helper()
	var s string
	if err := b.db.QueryRow("SELECT coalesce(group_concat(sender||':'||headless_wakes||':'||wakes_unanswered||':'||last_wake_at||':'||failed_wakes||':'||off),'') FROM codex_wake_targets").Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestWakeResult(t *testing.T) {
	b := newTestBus(t)
	fixedNow(b)
	armedEnded(t, b, "Sam", "K1")
	step := func(failed, wantOff bool, wantFails int) {
		t.Helper()
		off, err := b.NoteCodexWakeResult("Sam", "K1", failed)
		if err != nil || off != wantOff {
			t.Fatalf("NoteCodexWakeResult(%v) = %v, %v; want %v", failed, off, err, wantOff)
		}
		if tg, _ := target(t, b, "Sam"); tg.FailedWakes != wantFails || tg.Off != wantOff {
			t.Fatalf("row = %+v, want failed %d off %v", tg, wantFails, wantOff)
		}
	}
	step(true, false, 1)
	step(true, false, 2)
	step(false, false, 0) // a success resets the streak
	step(true, false, 1)
	step(true, false, 2)
	step(true, true, 3)
	if err := b.ArmCodexWakeTarget("Sam", "K1", wakeSock); err == nil {
		t.Fatal("arm needs a live session")
	}
	regKeyed(t, b, "Sam", "K1")
	if err := b.ArmCodexWakeTarget("Sam", "K1", wakeSock); err != nil {
		t.Fatal(err)
	}
	if tg, _ := target(t, b, "Sam"); tg.Off || tg.FailedWakes != 0 {
		t.Fatalf("arm did not clear off: %+v", tg)
	}
}

// A result from a fire at an old thread must not land on a row re-armed under
// another thread.
func TestWakeResultIgnoresAnotherThread(t *testing.T) {
	b := newTestBus(t)
	armed(t, b, "Sam", "K2")
	for _, failed := range []bool{true, false} {
		off, err := b.NoteCodexWakeResult("Sam", "K1", failed)
		if err != nil || off {
			t.Fatalf("failed=%v: %v, %v", failed, off, err)
		}
	}
	if tg, _ := target(t, b, "Sam"); tg.FailedWakes != 0 || tg.Off {
		t.Fatalf("a stale result landed: %+v", tg)
	}
	setCounts(t, b, "Sam", 0, 0, 2)
	if _, err := b.NoteCodexWakeResult("Sam", "K1", false); err != nil {
		t.Fatal(err)
	}
	if tg, _ := target(t, b, "Sam"); tg.FailedWakes != 2 {
		t.Fatalf("a stale success reset the streak: %+v", tg)
	}
}

func TestWakeResultNoRow(t *testing.T) {
	b := newTestBus(t)
	off, err := b.NoteCodexWakeResult("Nobody", "K1", true)
	if err != nil || off {
		t.Fatalf("no row = %v, %v; want false, nil", off, err)
	}
}

// hostTable is a procs.Table over pid -> start time; a missing pid is gone.
type hostTable map[int]int64

func (hostTable) Parent(int) (int, error)  { return 0, procs.ErrGone }
func (hostTable) Comm(int) (string, error) { return "", procs.ErrGone }
func (h hostTable) StartTime(pid int) (int64, error) {
	s, ok := h[pid]
	if !ok {
		return 0, procs.ErrGone
	}
	return s, nil
}

func TestHosted(t *testing.T) {
	daemon := procs.Ref{Pid: 500, Start: 50}
	cases := []struct {
		name    string
		handoff *procs.Ref // nil: no handoff
		advance time.Duration
		rowPid  procs.Ref
		table   hostTable
		want    bool
	}{
		{"no handoff", nil, 0, daemon, hostTable{500: 50}, false},
		{"handoff from the row's daemon", &daemon, 0, daemon, hostTable{500: 50}, false},
		{"same pid, start unknown on the handoff", &procs.Ref{Pid: 500}, 0, daemon, hostTable{500: 50}, false},
		{"another live process", &procs.Ref{Pid: 700, Start: 70}, 0, daemon, hostTable{500: 50, 700: 70}, true},
		{"a dead process", &procs.Ref{Pid: 700, Start: 70}, 0, daemon, hostTable{500: 50}, false},
		{"pid reused by another incarnation", &procs.Ref{Pid: 700, Start: 70}, 0, daemon, hostTable{700: 71}, false},
		{"same pid, other non-zero start (daemon pid reuse), alive", &procs.Ref{Pid: 500, Start: 99}, 0, daemon, hostTable{500: 99}, true},
		{"same pid, other non-zero start, not alive", &procs.Ref{Pid: 500, Start: 99}, 0, daemon, hostTable{500: 50}, false},
		{"row start unknown, same pid", &procs.Ref{Pid: 500, Start: 50}, 0, procs.Ref{Pid: 500}, hostTable{500: 50}, false},
		{"pid 0 fails closed", &procs.Ref{}, 0, daemon, hostTable{500: 50}, true},
		{"expired handoff", &procs.Ref{Pid: 700, Start: 70}, 24*time.Hour + time.Second, daemon, hostTable{700: 70}, false},
		{"stale daemon pid, handoff from the new live daemon", &procs.Ref{Pid: 800, Start: 80}, 0, daemon, hostTable{800: 80}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newTestBus(t)
			now := fixedNow(b)
			armedEnded(t, b, "Sam", "K1")
			if tc.handoff != nil {
				if err := b.PutHookHandoff(HookHandoff{SessionKey: "K1", AuthorizedRoot: testRoot(), SuggestedName: "Sam", Harness: *tc.handoff}); err != nil {
					t.Fatal(err)
				}
			}
			mustExec(t, b.sqldb, "UPDATE codex_wake_targets SET harness_pid=?, harness_start=?", tc.rowPid.Pid, tc.rowPid.Start)
			tg, _ := target(t, b, "Sam")
			b.Now = func() time.Time { return now.Add(tc.advance) }
			got, err := b.CodexWakeHosted(tg, tc.table)
			if err != nil || got != tc.want {
				t.Fatalf("hosted = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}
