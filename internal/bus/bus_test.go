package bus

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentbus/internal/config"
)

// init picks the SQLite durability pragmas for this package's tests (#70):
// every commit flushing makes the package slow on Windows. AGENTBUS_TEST_SYNC:
// unset or "off" (default) = synchronous OFF; "production" = the shipped DSN;
// "fullfsync" = fullfsync(1), a macOS proxy for the Windows flush cost.
func init() {
	pragmas, err := testSyncPragmas(os.Getenv("AGENTBUS_TEST_SYNC"))
	if err != nil {
		panic(err.Error())
	}
	dsnTestPragmas = pragmas
}

// testSyncPragmas maps an AGENTBUS_TEST_SYNC value to the DSN pragma text.
func testSyncPragmas(v string) (string, error) {
	switch v {
	case "", "off":
		return "&_pragma=synchronous(OFF)", nil
	case "production":
		return "", nil
	case "fullfsync":
		return "&_pragma=fullfsync(1)", nil
	default:
		return "", fmt.Errorf("AGENTBUS_TEST_SYNC=%q: want off, production or fullfsync", v)
	}
}

func TestTestSyncPragmas(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"", "&_pragma=synchronous(OFF)"},
		{"off", "&_pragma=synchronous(OFF)"},
		{"production", ""},
		{"fullfsync", "&_pragma=fullfsync(1)"},
	} {
		got, err := testSyncPragmas(c.in)
		if err != nil || got != c.want {
			t.Errorf("testSyncPragmas(%q) = %q, %v; want %q", c.in, got, err, c.want)
		}
	}
	_, err := testSyncPragmas("bogus")
	if err == nil {
		t.Fatal("testSyncPragmas(bogus) accepted")
	}
	for _, w := range []string{"off", "production", "fullfsync", `"bogus"`} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("error %q lacks %q", err, w)
		}
	}
}

// syncMono makes b's monotonic clock follow its Now, so a test that jumps
// Now simulates time passing, not a sleep (ADR 0023), and drops b's last
// clock sample. Wake tests opt out with hostClock.attach.
func syncMono(b *Bus) {
	b.Mono = func() time.Duration { return b.Now().Sub(time.Unix(0, 0)) }
	b.clockMu.Lock()
	b.clock = clockSample{}
	b.clockMu.Unlock()
}

// openSynced is Open with syncMono applied: the default for tests.
func openSynced(cfg config.Config, log *slog.Logger) (*Bus, error) {
	b, err := Open(cfg, log)
	if err == nil {
		syncMono(b)
	}
	return b, err
}

// newTestBus opens a bus on a fresh temp directory with default config.
func newTestBus(t *testing.T) *Bus {
	t.Helper()
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.Path = filepath.Join(cfg.DataDirectory, "config.json")
	b, err := openSynced(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := b.Close(); err != nil {
			t.Error(err)
		}
	})
	return b
}

func TestOpenCreatesSchemaWithFTSAndWAL(t *testing.T) {
	b := newTestBus(t)
	var jm string
	if err := b.db.QueryRow("PRAGMA journal_mode").Scan(&jm); err != nil || jm != "wal" {
		t.Fatalf("journal_mode=%q err=%v", jm, err)
	}
	var av int
	if err := b.db.QueryRow("PRAGMA auto_vacuum").Scan(&av); err != nil || av != 2 {
		t.Fatalf("auto_vacuum=%d err=%v", av, err)
	}
	for _, tbl := range []string{"channels", "sessions", "subscriptions", "messages", "messages_fts", "embeddings", "receipts", "leases", "notices"} {
		var n int
		if err := b.db.QueryRow("SELECT count(*) FROM sqlite_master WHERE name=?", tbl).Scan(&n); err != nil || n != 1 {
			t.Fatalf("table %s missing", tbl)
		}
	}
	if _, err := b.db.Exec("INSERT INTO messages(channel,sender,context,created_at,type,content) VALUES('c','s','x',1,'','roses are red')"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := b.db.QueryRow("SELECT count(*) FROM messages_fts WHERE messages_fts MATCH 'roses'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("fts trigger failed: n=%d err=%v", n, err)
	}
	u, err := b.Usage()
	if err != nil || u <= 0 {
		t.Fatalf("usage=%d err=%v", u, err)
	}
}

func TestReopenKeepsData(t *testing.T) {
	b := newTestBus(t)
	if _, err := b.db.Exec("INSERT INTO channels(name,kind,created_seq,evicted_before_seq) VALUES('c','ordinary',0,0)"); err != nil {
		t.Fatal(err)
	}
	cfg := b.cfg
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	b2, err := openSynced(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b2.Close() }()
	var n int
	if err := b2.db.QueryRow("SELECT count(*) FROM channels").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1+len(DefaultChannels) {
		t.Fatal("data lost on reopen")
	}
}

// TestDataDirWithURIMetacharactersOpensAndStaysIsolated reproduces F2: a
// data directory name containing '?', '#', or '%' must not change the
// SQLite DSN's meaning (a naive "file:"+path concatenation lets '?' start
// query parameters and '#' start a fragment), and two such directories
// must remain distinct databases.
func TestDataDirWithURIMetacharactersOpensAndStaysIsolated(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("'?' is not a legal file name character on Windows; the DSN escaping is covered on Unix")
	}
	base := t.TempDir()
	dirA := filepath.Join(base, "proj?a#b%c")
	dirB := filepath.Join(base, "proj?x#y%z")
	openAt := func(dir string) *Bus {
		t.Helper()
		cfg := config.Default()
		cfg.DataDirectory = dir
		cfg.Path = filepath.Join(dir, "config.json")
		b, err := openSynced(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("open %q: %v", dir, err)
		}
		t.Cleanup(func() { _ = b.Close() })
		return b
	}
	a := openAt(dirA)
	bb := openAt(dirB)

	aSam := reg(t, a, "Sam")
	_, _ = a.CreateChannel(aSam, "dev", "ordinary")
	if _, err := a.Send(aSam, SendInput{Channel: "dev", Content: "only in a"}); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := bb.db.QueryRow("SELECT count(*) FROM messages").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("dirB sees dirA's data: n=%d (directories are not isolated)", n)
	}
	if err := a.db.QueryRow("SELECT count(*) FROM messages").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("dirA lost its own write: n=%d", n)
	}
}

// TestOpenRejectsNewerSchemaVersion is the A6 forward-compat guard: an
// older binary opening a database a newer binary already stamped with a
// higher user_version must fail loudly instead of silently running
// against a schema it doesn't understand.
func TestOpenRejectsNewerSchemaVersion(t *testing.T) {
	b := newTestBus(t)
	if _, err := b.db.Exec("PRAGMA user_version = 99"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.Exec("UPDATE meta SET value=99 WHERE key='min_compatible_schema'"); err != nil {
		t.Fatal(err)
	}
	// Drop a v1 table so the file no longer matches this binary's schema;
	// a refused Open must leave it exactly as found (no DDL re-creating it).
	if _, err := b.db.Exec("DROP TABLE leases"); err != nil {
		t.Fatal(err)
	}
	cfg := b.cfg
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	master := func() string {
		db, err := sql.Open("sqlite", filepath.Join(cfg.DataDirectory, "agentbus.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		var s string
		if err := db.QueryRow("SELECT group_concat(name, ',') FROM (SELECT name FROM sqlite_master ORDER BY name)").Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	before := master()
	if _, err := openSynced(cfg, slog.New(slog.NewTextHandler(io.Discard, nil))); err == nil {
		t.Fatal("Open must reject a database with a newer schema version")
	} else if !strings.Contains(err.Error(), "99") {
		t.Fatalf("error must name the found schema version, got %v", err)
	}
	if after := master(); after != before {
		t.Fatalf("refused Open modified the database:\nbefore %s\nafter  %s", before, after)
	}
}

func TestErrorIsJSON(t *testing.T) {
	e := errf("not_found", false, "memory %d", 7)
	if e.Error() != `{"code":"not_found","message":"memory 7","retryable":false}` {
		t.Fatal(e.Error())
	}
}

// errCode returns the *Error code of err, or "" when err is not one.
func errCode(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

// TestOpenNewerSchemaByMinCompatible: a database stamped newer than this
// binary opens when its min_compatible_schema floor allows it, without any
// DDL; a higher or missing floor refuses it.
func TestOpenNewerSchemaByMinCompatible(t *testing.T) {
	cases := []struct {
		name  string
		setup string
		ok    bool
	}{
		{"floor 17", "UPDATE meta SET value=17 WHERE key='min_compatible_schema'", true},
		{"floor 16", "UPDATE meta SET value=16 WHERE key='min_compatible_schema'", true},
		{"floor above this build", fmt.Sprintf("UPDATE meta SET value=%d WHERE key='min_compatible_schema'", schemaVersion+1), false},
		{"row missing", "DELETE FROM meta WHERE key='min_compatible_schema'", false},
		{"table missing", "DROP TABLE meta", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b := newTestBus(t)
			// One statement so the next open has something to compare.
			if _, err := b.db.Exec(c.setup); err != nil {
				t.Fatal(err)
			}
			for _, q := range []string{fmt.Sprintf("PRAGMA user_version = %d", schemaVersion+1), "DROP INDEX sessions_heartbeat"} {
				if _, err := b.db.Exec(q); err != nil {
					t.Fatal(err)
				}
			}
			cfg := b.cfg
			if err := b.Close(); err != nil {
				t.Fatal(err)
			}
			master := func() string {
				db, err := sql.Open("sqlite", filepath.Join(cfg.DataDirectory, "agentbus.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = db.Close() }()
				var s string
				if err := db.QueryRow("SELECT group_concat(name, ',') FROM (SELECT name FROM sqlite_master ORDER BY name)").Scan(&s); err != nil {
					t.Fatal(err)
				}
				return s
			}
			before := master()
			b2, err := openSynced(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
			if c.ok {
				if err != nil {
					t.Fatalf("Open must accept: %v", err)
				}
				// The path a schema 17 build takes on a schema 18 file.
				if err := b2.Heartbeat(); err != nil {
					t.Errorf("Heartbeat on a newer schema: %v", err)
				}
				_ = b2.Close()
			} else if err == nil {
				_ = b2.Close()
				t.Fatal("Open must refuse")
			}
			if after := master(); after != before {
				t.Fatalf("Open ran DDL:\nbefore %s\nafter  %s", before, after)
			}
		})
	}
}

// newLoggedBus is newTestBus with a log the test can read; the logger is set
// at Open, so no goroutine sees it change.
func newLoggedBus(t *testing.T) (*Bus, *bytes.Buffer) {
	t.Helper()
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.Path = filepath.Join(cfg.DataDirectory, "config.json")
	logs := &bytes.Buffer{}
	b, err := openSynced(cfg, slog.New(slog.NewTextHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return b, logs
}

// An unparsable floor in a running process is warned about (rate limited)
// and does not flag the process.
func TestUnparsableFloorWarnsOnceAndStaysCompatible(t *testing.T) {
	b, logs := newLoggedBus(t)
	sam := reg(t, b, "Sam")
	if _, err := b.db.Exec("UPDATE meta SET value='x' WHERE key='min_compatible_schema'"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := b.Heartbeat(); err != nil {
			t.Fatal(err)
		}
	}
	if n := strings.Count(logs.String(), "read min_compatible_schema"); n != 1 {
		t.Fatalf("warnings = %d, want 1:\n%s", n, logs.String())
	}
	if b.incompatible.Load() != 0 {
		t.Fatal("process flagged incompatible by an unreadable floor")
	}
	if _, err := b.CreateChannel(sam, "dev", "ordinary"); err != nil {
		t.Fatalf("writes must keep working: %v", err)
	}
}

// TestRunningProcessStopsWhenFloorRises: once the floor passes this binary's
// schema, the next heartbeat flags the process; it refuses to authorize or
// register and never takes the maintenance lease. The log holds one line.
func TestRunningProcessStopsWhenFloorRises(t *testing.T) {
	b, logs := newLoggedBus(t)
	if _, err := b.Register("repo", "", "", false); err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.Exec("UPDATE meta SET value=? WHERE key='min_compatible_schema'", schemaVersion+1); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := b.Heartbeat(); err != nil {
			t.Fatalf("Heartbeat %d = %v, want nil", i, err)
		}
	}
	if n := strings.Count(logs.String(), "restart required"); n != 1 {
		t.Fatalf("log holds %d restart required lines, want 1:\n%s", n, logs.String())
	}
	if got := errCode(b.Authorize("repo")); got != "restart_required" {
		t.Fatalf("Authorize code = %q", got)
	}
	if _, err := b.Register("repo", "", "", false); errCode(err) != "restart_required" {
		t.Fatalf("Register code = %q", errCode(err))
	}
	b.Tick(context.Background())
	var n int
	if err := b.db.QueryRow("SELECT count(*) FROM leases WHERE owner=?", b.owner).Scan(&n); err != nil || n != 0 {
		t.Fatalf("leases for owner = %d, %v", n, err)
	}
}

// A floor equal to this build's schema is still compatible.
func TestFloorEqualToSchemaStaysCompatible(t *testing.T) {
	b, sam, _ := setupTwo(t)
	if _, err := b.db.Exec("UPDATE meta SET value=? WHERE key='min_compatible_schema'", schemaVersion); err != nil {
		t.Fatal(err)
	}
	if err := b.Heartbeat(); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Send(sam, SendInput{Channel: "dev", Content: "still works"}); err != nil {
		t.Fatalf("Send with floor == schemaVersion: %v", err)
	}
}

// TestOpenReportsFloorReadError: an unreadable floor is reported as such, not
// as a newer schema.
func TestOpenReportsFloorReadError(t *testing.T) {
	b := newTestBus(t)
	for _, q := range []string{
		fmt.Sprintf("PRAGMA user_version = %d", schemaVersion+1),
		"UPDATE meta SET value='x' WHERE key='min_compatible_schema'",
	} {
		if _, err := b.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	cfg := b.cfg
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	_, err := openSynced(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil {
		t.Fatal("Open must fail")
	}
	if !strings.Contains(err.Error(), "min_compatible_schema") || strings.Contains(err.Error(), "newer than this binary supports") {
		t.Fatalf("error = %v", err)
	}
}

// Open's refusal of a floor above this build matches ErrRestartRequired and
// keeps its text.
func TestOpenRefusalWrapsRestartRequired(t *testing.T) {
	b := newTestBus(t)
	for _, q := range []string{
		fmt.Sprintf("PRAGMA user_version = %d", schemaVersion+1),
		fmt.Sprintf("UPDATE meta SET value=%d WHERE key='min_compatible_schema'", schemaVersion+1),
	} {
		if _, err := b.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	cfg := b.cfg
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	_, err := openSynced(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if !errors.Is(err, ErrRestartRequired) {
		t.Fatalf("Open error %v does not match ErrRestartRequired", err)
	}
	want := fmt.Sprintf("database schema version %d is newer than this binary supports (schema version %d)", schemaVersion+1, schemaVersion)
	if err.Error() != want {
		t.Fatalf("text = %q, want %q", err.Error(), want)
	}
}

func TestWritersRefuseWhenIncompatible(t *testing.T) {
	b := newTestBus(t)
	sam := reg(t, b, "Sam")
	if _, err := b.CreateChannel(sam, "dev", "ordinary"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.Exec("UPDATE meta SET value=? WHERE key='min_compatible_schema'", schemaVersion+1); err != nil {
		t.Fatal(err)
	}
	if err := b.Heartbeat(); err != nil {
		t.Fatal(err)
	}
	count := func() string {
		var s string
		q := "SELECT (SELECT count(*) FROM channels)||','||(SELECT count(*) FROM sessions)||','||(SELECT count(*) FROM statuses)||','||(SELECT coalesce(sum(served_count),0) FROM memory_access)||','||(SELECT group_concat(name) FROM channels)"
		if err := b.db.QueryRow(q).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	before := count()
	calls := map[string]func() error{
		"EnsureChannel":        func() error { return b.EnsureChannel("fresh", "ordinary") },
		"DeleteChannel":        func() error { _, err := b.DeleteChannel("dev", ""); return err },
		"RenameChannel":        func() error { return b.RenameChannel("dev", "dev2") },
		"SetStatusFor":         func() error { _, err := b.SetStatusFor("Sam", "t", "text", ""); return err },
		"TouchMemoryAccess":    func() error { return b.TouchMemoryAccess([]int64{1, 2}) },
		"EndSessions":          func() error { return b.EndSessions() },
		"ArmCodexWakeTarget":   func() error { return b.ArmCodexWakeTarget("Sam", "K1", "/s") },
		"CountCodexBridgeWake": func() error { return b.CountCodexBridgeWake("Sam") },
		"NoteCodexWakeReceive": func() error { return b.NoteCodexWakeReceive("Sam") },
		"DropCodexWakeTarget":  func() error { return b.DropCodexWakeTarget("Sam") },
		"ClaimCodexWake": func() error {
			_, err := b.ClaimCodexWake(CodexWakeTarget{Sender: "Sam", ThreadID: "K1"}, 3, 3)
			return err
		},
		"NoteCodexWakeResult": func() error { _, err := b.NoteCodexWakeResult("Sam", "K1", true); return err },
	}
	for name, call := range calls {
		if err := call(); !errors.Is(err, ErrRestartRequired) {
			t.Errorf("%s = %v, want restart_required", name, err)
		}
		if after := count(); after != before {
			t.Errorf("%s changed rows: %q -> %q", name, before, after)
		}
	}
}

// TestFloorNeverLowered: the floor DDL takes the larger value, so a database
// a newer binary raised keeps it when this binary opens it.
func TestFloorNeverLowered(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.Path = filepath.Join(cfg.DataDirectory, "config.json")
	b := reopenQuiet(t, cfg)
	mustExec(t, b.sqldb, "UPDATE meta SET value=? WHERE key='min_compatible_schema'", minCompatibleSchema)
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	b = reopenQuiet(t, cfg)
	defer func() { _ = b.Close() }()
	var floor int
	if err := rawDB(t, cfg).QueryRow("SELECT value FROM meta WHERE key='min_compatible_schema'").Scan(&floor); err != nil || floor != minCompatibleSchema {
		t.Fatalf("floor = %d, %v, want %d", floor, err, minCompatibleSchema)
	}
}
