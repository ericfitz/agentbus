package bus

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentbus/internal/config"
)

type dbSnapshot struct {
	userVersion, floor, messages, finalSeqSum int
	schema                                    string
}

// snapshot captures everything drain control must leave alone.
func snapshot(t *testing.T, db *sql.DB) dbSnapshot {
	t.Helper()
	var s dbSnapshot
	s.userVersion, s.floor = userVersionAndFloor(t, db)
	if err := db.QueryRow("SELECT group_concat(sql, ';') FROM sqlite_master").Scan(&s.schema); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT count(*) FROM messages").Scan(&s.messages); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT coalesce(sum(final_dm_seq),0) FROM upgrade_participants").Scan(&s.finalSeqSum); err != nil {
		t.Fatal(err)
	}
	return s
}

func openControl(t *testing.T, cfg config.Config) *DrainControl {
	t.Helper()
	c, err := OpenDrainControl(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

type drainRowValues struct {
	phase                                 string
	id, started, deadline, finalAt, ended int64
}

func drainRowOf(t *testing.T, db *sql.DB) drainRowValues {
	t.Helper()
	var r drainRowValues
	if err := db.QueryRow("SELECT phase, drain_id, started_at, deadline_at, final_at, ended_at FROM upgrade_drain WHERE id=1").
		Scan(&r.phase, &r.id, &r.started, &r.deadline, &r.finalAt, &r.ended); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestOpenDrainControlNoDatabase(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	if c, err := OpenDrainControl(cfg); err == nil {
		_ = c.Close()
		t.Fatal("want an error for a missing database")
	}
	if m, _ := filepath.Glob(filepath.Join(cfg.DataDirectory, "agentbus.db*")); len(m) != 0 {
		t.Fatalf("OpenDrainControl created %v", m)
	}

	cfg = drainingAtFloor17(t)
	mustExec(t, rawDB(t, cfg), "DROP TABLE upgrade_participants")
	mustExec(t, rawDB(t, cfg), "DROP TABLE upgrade_drain")
	c, err := OpenDrainControl(cfg)
	if err == nil {
		_ = c.Close()
		t.Fatal("want an error without upgrade_drain")
	}
	if !strings.Contains(err.Error(), "upgrade_drain") {
		t.Fatalf("error %q does not name upgrade_drain", err)
	}
}

func TestDrainControlStatusReadsWithoutMigrating(t *testing.T) {
	cfg := drainingAtFloor17(t)
	db := rawDB(t, cfg)
	before := snapshot(t, db)
	row := drainRowOf(t, db)
	c := openControl(t, cfg)
	st, err := c.Status()
	if err != nil {
		t.Fatal(err)
	}
	if st.ID != 1 || st.Phase != DrainDraining || st.DeadlineAt != row.deadline {
		t.Fatalf("status = %+v, row %+v", st, row)
	}
	want := []DrainParticipant{{Sender: "Sam", Live: true}}
	if !reflect.DeepEqual(st.Participants, want) {
		t.Fatalf("participants = %+v, want %+v", st.Participants, want)
	}
	if st.LiveSessions != 1 {
		t.Fatalf("LiveSessions = %d", st.LiveSessions)
	}
	if after := snapshot(t, db); after != before {
		t.Fatalf("snapshot changed: %+v -> %+v", before, after)
	}
	if before.userVersion != 17 || before.floor != 17 {
		t.Fatalf("fixture user_version=%d floor=%d", before.userVersion, before.floor)
	}
}

func TestDrainControlStatusDoesNotAdvance(t *testing.T) {
	cfg := drainingAtFloor17(t)
	db := rawDB(t, cfg)
	mustExec(t, db, "UPDATE upgrade_drain SET deadline_at=1 WHERE id=1")
	before := drainRowOf(t, db)
	c := openControl(t, cfg)
	st, err := c.Status()
	if err != nil {
		t.Fatal(err)
	}
	if st.Phase != DrainDraining {
		t.Fatalf("phase = %s, want draining", st.Phase)
	}
	if after := drainRowOf(t, db); after != before {
		t.Fatalf("row changed: %+v -> %+v", before, after)
	}
}

func TestDrainControlCapDeadline(t *testing.T) {
	cfg := drainingAtFloor17(t)
	db := rawDB(t, cfg)
	before := snapshot(t, db)
	c := openControl(t, cfg)
	now := time.Now().UnixMilli()
	if err := c.CapDeadline(context.Background(), 1, time.Now()); err != nil {
		t.Fatal(err)
	}
	r := drainRowOf(t, db)
	if r.deadline > time.Now().UnixMilli() || r.deadline > now+5000 || r.phase != "draining" || r.finalAt != 0 {
		t.Fatalf("row after CapDeadline = %+v", r)
	}
	if after := snapshot(t, db); after != before {
		t.Fatalf("snapshot changed: %+v -> %+v", before, after)
	}
	if before.messages == 0 || before.finalSeqSum != 0 {
		t.Fatalf("fixture snapshot %+v", before)
	}
	time.Sleep(5 * time.Millisecond)
	if err := c.CapDeadline(context.Background(), 1, time.Now()); err != nil {
		t.Fatalf("second CapDeadline: %v", err)
	}
	if again := drainRowOf(t, db); again.deadline != r.deadline {
		t.Fatalf("deadline moved %d -> %d", r.deadline, again.deadline)
	}
	if err := c.CapDeadline(context.Background(), 1, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("later CapDeadline: %v", err)
	}
	if later := drainRowOf(t, db); later.deadline != r.deadline {
		t.Fatalf("a later at moved the deadline %d -> %d", r.deadline, later.deadline)
	}
	b, err := Open(cfg, quietLog())
	if err != nil {
		t.Fatalf("Open after CapDeadline: %v", err)
	}
	defer func() { _ = b.Close() }()
	st, err := b.DrainStatus()
	if err != nil {
		t.Fatal(err)
	}
	if st.Phase != DrainFinal {
		t.Fatalf("phase = %s, want final", st.Phase)
	}
	if got := snapshot(t, db); got.finalSeqSum == 0 {
		t.Fatalf("final DMs not sent: %+v", got)
	}
}

func TestDrainControlCapDeadlineMoved(t *testing.T) {
	cfg := drainingAtFloor17(t)
	db := rawDB(t, cfg)
	c := openControl(t, cfg)
	if err := c.CapDeadline(context.Background(), 2, time.Now()); !errors.Is(err, ErrDrainMoved) {
		t.Fatalf("CapDeadline(2) = %v, want ErrDrainMoved", err)
	}
	mustExec(t, db, "UPDATE upgrade_drain SET phase='final', final_at=5 WHERE id=1")
	before := drainRowOf(t, db)
	if err := c.CapDeadline(context.Background(), 1, time.Now()); !errors.Is(err, ErrDrainMoved) {
		t.Fatalf("CapDeadline(1) after final = %v, want ErrDrainMoved", err)
	}
	if after := drainRowOf(t, db); after != before {
		t.Fatalf("row changed: %+v -> %+v", before, after)
	}
	mustExec(t, db, "UPDATE upgrade_drain SET phase='none' WHERE id=1")
	if err := c.CapDeadline(context.Background(), 1, time.Now()); !errors.Is(err, ErrDrainMoved) {
		t.Fatalf("CapDeadline(1) after none = %v, want ErrDrainMoved", err)
	}
}

// An unknown phase in the row is the internal error readDrainRow gives, on
// the drain-control path (Status) as on a Bus; CapDeadline refuses it too.
func TestDrainControlRejectsUnknownPhase(t *testing.T) {
	cfg := drainingAtFloor17(t)
	db := rawDB(t, cfg)
	// The PRAGMA is per connection: pin one so the UPDATE runs under it.
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	for _, q := range []string{
		"PRAGMA ignore_check_constraints=1",
		"UPDATE upgrade_drain SET phase='bogus' WHERE id=1",
		"PRAGMA ignore_check_constraints=0",
	} {
		if _, err := conn.ExecContext(context.Background(), q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	c := openControl(t, cfg)
	if _, err := c.Status(); err == nil || !strings.Contains(err.Error(), "unknown upgrade drain phase") {
		t.Errorf("Status error = %v, want the unknown-phase error", err)
	}
	// CapDeadline has no read of its own to reject the phase: it must still refuse
	// (a conditional update on phase='draining') and leave the row alone.
	if err := c.CapDeadline(context.Background(), 1, time.Now()); !errors.Is(err, ErrDrainMoved) {
		t.Errorf("CapDeadline(1) on an unknown phase = %v, want ErrDrainMoved", err)
	}
	if got := drainRowOf(t, db).phase; got != "bogus" {
		t.Errorf("CapDeadline changed the phase to %q", got)
	}
}

func TestDrainControlOverlap(t *testing.T) {
	for round := range 20 {
		cfg := drainingAtFloor17(t)
		db := rawDB(t, cfg)
		before := snapshot(t, db)
		cs := []*DrainControl{openControl(t, cfg), openControl(t, cfg)}
		errs := make([]error, 2)
		afters := make([]int64, 2)
		var wg sync.WaitGroup
		for i := range cs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = cs[i].CapDeadline(context.Background(), 1, time.Now())
				afters[i] = time.Now().UnixMilli()
			}()
		}
		wg.Wait()
		for _, c := range cs {
			if err := c.Close(); err != nil { // not 40 handles held until the test ends
				t.Fatalf("round %d Close: %v", round, err)
			}
		}
		for i, err := range errs {
			if err != nil {
				t.Fatalf("round %d CapDeadline %d: %v", round, i, err)
			}
		}
		r := drainRowOf(t, db)
		if r.phase != "draining" || r.deadline > min(afters[0], afters[1]) {
			t.Fatalf("round %d: row %+v, callers finished at %v", round, r, afters)
		}
		if after := snapshot(t, db); after != before {
			t.Fatalf("round %d: snapshot changed", round)
		}
	}
}

// schema17DDL is the schema-17 shape of the tables drain control touches,
// copied here on purpose: a later migration that reshapes them must keep
// drain control working, and this test pins that.
const schema17DDL = `
CREATE TABLE meta (key TEXT PRIMARY KEY, value INTEGER NOT NULL);
INSERT INTO meta(key,value) VALUES('min_compatible_schema',17);
CREATE TABLE sessions (
  sender TEXT PRIMARY KEY,
  context TEXT NOT NULL,
  owner TEXT NOT NULL,
  heartbeat INTEGER NOT NULL,
  registered_at INTEGER NOT NULL,
  harness TEXT NOT NULL DEFAULT '',
  harness_version TEXT NOT NULL DEFAULT '',
  harness_pid INTEGER NOT NULL DEFAULT 0,
  harness_start INTEGER NOT NULL DEFAULT 0,
  session_key TEXT NOT NULL DEFAULT '',
  binding_epoch INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE upgrade_drain (
  id INTEGER PRIMARY KEY CHECK (id = 1),
  drain_id INTEGER NOT NULL DEFAULT 0,
  phase TEXT NOT NULL DEFAULT 'none' CHECK (phase IN ('none','draining','final')),
  started_at INTEGER NOT NULL DEFAULT 0,
  deadline_at INTEGER NOT NULL DEFAULT 0,
  final_at INTEGER NOT NULL DEFAULT 0,
  ended_at INTEGER NOT NULL DEFAULT 0,
  started_build TEXT NOT NULL DEFAULT ''
);
CREATE TABLE upgrade_participants (
  sender TEXT PRIMARY KEY,
  drain_dm_seq INTEGER NOT NULL,
  final_dm_seq INTEGER NOT NULL DEFAULT 0,
  ready_at INTEGER NOT NULL DEFAULT 0,
  ready_seq INTEGER NOT NULL DEFAULT 0,
  ready_text TEXT NOT NULL DEFAULT ''
);
`

func TestDrainControlSchema17Shape(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	dsn, err := SQLiteDSN(cfg.DataDirectory)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	mustExec(t, db, schema17DDL)
	mustExec(t, db, "PRAGMA user_version = 17")
	now := time.Now().UnixMilli()
	mustExec(t, db, "INSERT INTO sessions(sender, context, owner, heartbeat, registered_at) VALUES('Sam','repo','o',?,?)", now, now)
	mustExec(t, db, "INSERT INTO upgrade_drain(id, drain_id, phase, started_at, deadline_at, started_build) VALUES(1,3,'draining',?,?,'v1')", now, now+600000)
	mustExec(t, db, "INSERT INTO upgrade_participants(sender, drain_dm_seq) VALUES('Sam', 1)")

	c := openControl(t, cfg)
	st, err := c.Status()
	if err != nil {
		t.Fatal(err)
	}
	want := []DrainParticipant{{Sender: "Sam", Live: true}}
	if st.ID != 3 || st.Phase != DrainDraining || st.LiveSessions != 1 || !reflect.DeepEqual(st.Participants, want) {
		t.Fatalf("status = %+v", st)
	}
	if err := c.CapDeadline(context.Background(), 3, time.Now()); err != nil {
		t.Fatal(err)
	}
	if r := drainRowOf(t, db); r.deadline > time.Now().UnixMilli() {
		t.Fatalf("deadline not brought forward: %+v", r)
	}
}

func TestFloorCurrent(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	b, err := Open(cfg, quietLog())
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if !FloorCurrent(cfg) {
		t.Fatal("a database Open created is at the current floor")
	}
	mustExec(t, rawDB(t, cfg), "DELETE FROM meta WHERE key='min_compatible_schema'")
	if FloorCurrent(cfg) {
		t.Fatal("a missing floor row is not current")
	}
	if FloorCurrent(drainingAtFloor17(t)) {
		t.Fatal("floor 17 is below this build's floor")
	}
	empty := config.Default()
	empty.DataDirectory = t.TempDir()
	if FloorCurrent(empty) {
		t.Fatal("a missing database is not current")
	}
	path := filepath.Join(empty.DataDirectory, "agentbus.db")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("FloorCurrent created the database file: %v", err)
	}
}

func TestDsnFilePath(t *testing.T) {
	win := runtime.GOOS == "windows"
	tests := []struct {
		name, dsn, unix, windows string
	}{
		{"unix absolute", "file:///home/e/agentbus.db?_txlock=immediate", "/home/e/agentbus.db", "/home/e/agentbus.db"},
		{"unix path with colon", "file:///a:foo/agentbus.db", "/a:foo/agentbus.db", "a:foo/agentbus.db"},
		{"windows drive", "file:///C:/Users/e/agentbus.db", "/C:/Users/e/agentbus.db", "C:/Users/e/agentbus.db"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			want := tc.unix
			if win {
				want = tc.windows
			}
			got, err := dsnFilePath(tc.dsn)
			if err != nil || filepath.ToSlash(got) != filepath.ToSlash(want) {
				t.Fatalf("dsnFilePath(%q) = %q, %v; want %q", tc.dsn, got, err, want)
			}
		})
	}
}

// The file vanishes after the existence check: SQLite must refuse to create
// it (mode=rw), not open a new empty database.
func TestDrainControlOpenNeverCreatesTheFile(t *testing.T) {
	old := statFile
	statFile = func(string) (os.FileInfo, error) { return nil, nil }
	t.Cleanup(func() { statFile = old })
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	if c, err := OpenDrainControl(cfg); err == nil {
		_ = c.Close()
		t.Fatal("OpenDrainControl on a missing file: want an error")
	}
	if FloorCurrent(cfg) {
		t.Fatal("FloorCurrent on a missing file: want false")
	}
	if m, _ := filepath.Glob(filepath.Join(cfg.DataDirectory, "agentbus.db*")); len(m) != 0 {
		t.Fatalf("created %v", m)
	}
}

func TestDrainControlStatusReadyGoneAndStrangers(t *testing.T) {
	cfg := drainingAtFloor17(t)
	db := rawDB(t, cfg)
	mustExec(t, db, "UPDATE upgrade_participants SET ready_at=1234, ready_text='paused at step 3' WHERE sender='Sam'")
	mustExec(t, db, "INSERT INTO upgrade_participants(sender, drain_dm_seq) VALUES('Gone', 2)")
	now := time.Now().UnixMilli()
	mustExec(t, db, "INSERT INTO sessions(sender, context, owner, heartbeat, registered_at) VALUES('Gone','repo','o',1,1)")
	mustExec(t, db, "INSERT INTO sessions(sender, context, owner, heartbeat, registered_at) VALUES('Stranger','repo','o',?,?)", now, now)
	c := openControl(t, cfg)
	before := snapshot(t, db)
	st, err := c.Status()
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]DrainParticipant{}
	for _, p := range st.Participants {
		byName[p.Sender] = p
	}
	t.Logf("status %+v", st)
	if p := byName["Sam"]; !p.Ready || p.ReadyAt != 1234 || p.Reply != "paused at step 3" || !p.Live {
		t.Errorf("Sam = %+v, want ready with reply", p)
	}
	if p, ok := byName["Gone"]; !ok || p.Live {
		t.Errorf("Gone = %+v (found %v), want a participant that is not live", p, ok)
	}
	if st.LiveSessions != 2 {
		t.Errorf("LiveSessions = %d, want 2 (Sam and the non-participant; Gone has lapsed)", st.LiveSessions)
	}
	if after := snapshot(t, db); after != before {
		t.Errorf("snapshot changed")
	}
}

// A held write lock must not hold CapDeadline past its context (Review Focus 4).
func TestCapDeadlineHonorsContext(t *testing.T) {
	cfg := drainingAtFloor17(t)
	c := openControl(t, cfg)
	db := rawDB(t, cfg)
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = conn.ExecContext(context.Background(), "ROLLBACK") }()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = c.CapDeadline(ctx, 1, time.Now())
	if err == nil {
		t.Fatal("CapDeadline succeeded under a held write lock")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("CapDeadline took %v with a 200 ms context (err %v)", d, err)
	}
	wantGaveUp(t, err)
}
