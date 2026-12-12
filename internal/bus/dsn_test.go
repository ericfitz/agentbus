package bus

import (
	"database/sql"
	"os"
	"strings"
	"testing"
)

// A Windows absolute path has no leading slash, so as a URI path it must
// gain one: file:///C:/... rather than file://C:%5C..., which SQLite
// parses as an authority and rejects ("invalid uri authority").
func TestSQLiteURIPath(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"/Users/pat/agentbus.db", "/Users/pat/agentbus.db"},
		{"C:/Users/pat/agentbus.db", "/C:/Users/pat/agentbus.db"},
	} {
		if got := sqliteURIPath(tc.in); got != tc.want {
			t.Errorf("sqliteURIPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestSQLiteDSNHasEmptyAuthority(t *testing.T) {
	dsn, err := SQLiteDSN(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(dsn, "file:///") || strings.Contains(dsn, `%5C`) {
		t.Fatalf("dsn = %q, want file:/// and no escaped backslashes", dsn)
	}
}

// The shipped DSN is pinned: dsnTestPragmas is test-only and must not leak
// into it (#70).
func TestProductionDSN(t *testing.T) {
	saved := dsnTestPragmas
	dsnTestPragmas = ""
	t.Cleanup(func() { dsnTestPragmas = saved })
	dsn, err := SQLiteDSN(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_, query, _ := strings.Cut(dsn, "?")
	const want = "_txlock=immediate&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
	if query != want {
		t.Fatalf("query = %q, want %q", query, want)
	}
}

// The package's tests run with synchronous OFF so they do not pay a flush
// per commit (#70). AGENTBUS_TEST_SYNC selects another mode (see bus_test.go).
func TestTestBinaryRunsWithSynchronousOff(t *testing.T) {
	if os.Getenv("AGENTBUS_TEST_SYNC") != "" {
		t.Skip("AGENTBUS_TEST_SYNC is set")
	}
	b := newTestBus(t)
	var s int
	if err := b.db.QueryRow("PRAGMA synchronous").Scan(&s); err != nil {
		t.Fatal(err)
	}
	if s != 0 {
		t.Fatalf("PRAGMA synchronous = %d, want 0 (OFF)", s)
	}
}

// busyTimeoutMs is a seam of the DSN (#65 tests shorten it); the default is
// the shipped 5000, pinned by TestProductionDSN.
func TestSQLiteDSNUsesBusyTimeoutSeam(t *testing.T) {
	saved := busyTimeoutMs
	busyTimeoutMs = 50
	t.Cleanup(func() { busyTimeoutMs = saved })
	dsn, err := SQLiteDSN(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(dsn, "_pragma=busy_timeout(50)") {
		t.Fatalf("dsn = %q, want busy_timeout(50)", dsn)
	}
}

// With the fullfsync pragma text (the AGENTBUS_TEST_SYNC=fullfsync mode), a
// database opened from SQLiteDSN reports PRAGMA fullfsync = 1.
func TestFullfsyncPragmaApplies(t *testing.T) {
	saved := dsnTestPragmas
	dsnTestPragmas = "&_pragma=fullfsync(1)"
	t.Cleanup(func() { dsnTestPragmas = saved })
	dsn, err := SQLiteDSN(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var v int
	if err := db.QueryRow("PRAGMA fullfsync").Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v != 1 {
		t.Fatalf("PRAGMA fullfsync = %d, want 1", v)
	}
}
