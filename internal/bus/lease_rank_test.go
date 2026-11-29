package bus

import (
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/ericfitz/agentbus/internal/config"
)

// leasePair opens two buses on one data directory.
func leasePair(t *testing.T) (*Bus, *Bus) {
	t.Helper()
	a := newTestBus(t)
	b, err := openSynced(a.cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return a, b
}

func leaseRow(t *testing.T, b *Bus) (owner, ver, kind, ho string, pid, tick int64) {
	t.Helper()
	if err := b.db.QueryRow("SELECT owner, holder_version, holder_kind, holder_pid, holder_owner, last_tick_at FROM leases WHERE name='maintenance'").
		Scan(&owner, &ver, &kind, &pid, &ho, &tick); err != nil {
		t.Fatal(err)
	}
	return
}

func TestLeaseNewerVersionPreempts(t *testing.T) {
	a, b := leasePair(t)
	a.SetLeaseIdentity(LeaseKindMCP, "1.22.0")
	b.SetLeaseIdentity(LeaseKindMCP, "1.23.0")
	if !a.takeLease() {
		t.Fatal("A must take")
	}
	if !b.takeLease() {
		t.Fatal("newer version must preempt")
	}
	if a.takeLease() {
		t.Fatal("older version must not retake")
	}
}

func TestLeaseTUIPreemptsEqualMCP(t *testing.T) {
	a, b := leasePair(t)
	a.SetLeaseIdentity(LeaseKindMCP, "1.23.0")
	b.SetLeaseIdentity(LeaseKindTUI, "1.23.0")
	a.takeLease()
	if !b.takeLease() {
		t.Fatal("tui must preempt equal-version mcp")
	}
	if a.takeLease() {
		t.Fatal("mcp must not retake from tui")
	}
}

func TestLeaseOlderNeverPreempts(t *testing.T) {
	a, b := leasePair(t)
	c, err := openSynced(a.cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	a.SetLeaseIdentity(LeaseKindTUI, "1.23.0")
	b.SetLeaseIdentity(LeaseKindMCP, "1.22.0")
	c.SetLeaseIdentity(LeaseKindTUI, "1.22.5")
	if !a.takeLease() {
		t.Fatal("A must take")
	}
	if b.takeLease() || c.takeLease() {
		t.Fatal("older process must not preempt")
	}
	if !a.takeLease() {
		t.Fatal("A must keep renewing")
	}
}

func TestLeaseEqualRankNeverFlaps(t *testing.T) {
	a, b := leasePair(t)
	a.SetLeaseIdentity(LeaseKindMCP, "1.23.0")
	b.SetLeaseIdentity(LeaseKindMCP, "1.23.0")
	if !a.takeLease() {
		t.Fatal("A must take")
	}
	for i := 0; i < 20; i++ {
		x := a
		if i%2 == 1 {
			x = b
		}
		got := x.takeLease()
		if (x == a) != got {
			t.Fatalf("take %d: A=%v got %v", i, x == a, got)
		}
		if o, _, _, _, _, _ := leaseRow(t, a); o != a.owner {
			t.Fatalf("take %d: owner flapped to %q", i, o)
		}
	}
}

func TestLeaseOldBinaryRetakeIsOutranked(t *testing.T) {
	a, b := leasePair(t)
	a.SetLeaseIdentity(LeaseKindMCP, "1.23.0")
	b.SetLeaseIdentity(LeaseKindMCP, "1.23.0")
	if !a.takeLease() {
		t.Fatal("A must take")
	}
	// A schema-15 binary retakes only owner and expires_at.
	if _, err := a.db.Exec("UPDATE leases SET owner='old', expires_at=? WHERE name='maintenance'", time.Now().Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if !b.takeLease() {
		t.Fatal("a stamped process must outrank the old binary's retake")
	}
	if o, _, _, ho, _, _ := leaseRow(t, a); o != b.owner || ho != b.owner {
		t.Fatalf("owner=%q holder_owner=%q, want B", o, ho)
	}
}

func TestLeaseUnstampedNeverOutranksStamped(t *testing.T) {
	a, b := leasePair(t)
	a.SetLeaseIdentity(LeaseKindMCP, "1.22.0")
	b.SetLeaseIdentity(LeaseKindTUI, "dev")
	a.takeLease()
	if b.takeLease() {
		t.Fatal("unstamped tui must not outrank a stamped holder")
	}
}

func TestLeaseRowRecordsHolder(t *testing.T) {
	b := newTestBus(t)
	b.SetLeaseIdentity(LeaseKindTUI, "1.23.0")
	if !b.takeLease() {
		t.Fatal("take")
	}
	o, ver, kind, ho, pid, tick := leaseRow(t, b)
	if o != b.owner || ho != b.owner || ver != "1.23.0" || kind != "tui" || pid != int64(os.Getpid()) || tick != 0 {
		t.Fatalf("row = %q %q %q %q %d %d", o, ver, kind, ho, pid, tick)
	}
	b.Tick(t.Context())
	if _, _, _, _, _, tick := leaseRow(t, b); tick <= 0 {
		t.Fatalf("last_tick_at = %d after Tick", tick)
	}
}

func TestLeaseDefaultIdentityAndUnknownKindPanics(t *testing.T) {
	b := newTestBus(t)
	if b.leaseKind != LeaseKindMCP || b.leaseVersion != "" {
		t.Fatalf("default identity = %q %q", b.leaseKind, b.leaseVersion)
	}
	defer func() {
		if recover() == nil {
			t.Fatal("unknown kind must panic")
		}
	}()
	b.SetLeaseIdentity("bogus", "1.0.0")
}

func TestCloseReleasesLease(t *testing.T) {
	a, b := leasePair(t)
	a.SetLeaseIdentity(LeaseKindMCP, "1.23.0")
	a.takeLease()
	a.Tick(t.Context())
	_, _, _, _, _, tick := leaseRow(t, b)
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	o, ver, kind, ho, pid, tick2 := leaseRow(t, b)
	if o != "" || ver != "" || kind != "" || ho != "" || pid != 0 || tick2 != tick {
		t.Fatalf("after Close: %q %q %q %q %d tick %d (was %d)", o, ver, kind, ho, pid, tick2, tick)
	}
	if !b.takeLease() {
		t.Fatal("released lease must be takeable at once")
	}
}

func TestCloseByNonHolderKeepsLease(t *testing.T) {
	a, b := leasePair(t)
	a.SetLeaseIdentity(LeaseKindMCP, "1.22.0")
	b.SetLeaseIdentity(LeaseKindMCP, "1.23.0")
	a.takeLease()
	b.takeLease()
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if o, _, _, ho, _, _ := leaseRow(t, b); o != b.owner || ho != b.owner {
		t.Fatalf("Close by loser cleared the holder: %q %q", o, ho)
	}
}

func TestResetAllClearsLeaseHolder(t *testing.T) {
	b := newTestBus(t)
	b.SetLeaseIdentity(LeaseKindTUI, "1.23.0")
	b.takeLease()
	b.Tick(t.Context())
	if err := b.Reset(); err != nil {
		t.Fatal(err)
	}
	o, ver, kind, ho, pid, tick := leaseRow(t, b)
	if o != "" || ver != "" || kind != "" || ho != "" || pid != 0 || tick != 0 {
		t.Fatalf("after ResetAll: %q %q %q %q %d %d", o, ver, kind, ho, pid, tick)
	}
}

func TestEmbeddingKeyMissing(t *testing.T) {
	if newTestBus(t).EmbeddingKeyMissing() {
		t.Fatal("no endpoint configured must report false")
	}
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cfg.Path = cfg.DataDirectory + "/config.json"
	cfg.EmbeddingEndpoint = "http://127.0.0.1:1/v1/embeddings"
	cfg.EmbeddingModel = "m"
	cfg.EmbeddingAPIKeyEnv = "AGENTBUS_TEST_NO_SUCH_KEY"
	b, err := openSynced(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	if !b.EmbeddingKeyMissing() {
		t.Fatal("endpoint without key must report true")
	}
	b.embedder.key = "k"
	if b.EmbeddingKeyMissing() {
		t.Fatal("endpoint with key must report false")
	}
}

// A read of an expired row must not steal the lease after its holder renewed.
func TestLeaseStaleReadCannotStealRenewedLease(t *testing.T) {
	a, b := leasePair(t)
	a.SetLeaseIdentity(LeaseKindMCP, "1.23.0")
	b.SetLeaseIdentity(LeaseKindMCP, "1.23.0")
	if !a.takeLease() {
		t.Fatal("A must take")
	}
	var owner, hVer, hKind, hOwner string
	var expires int64
	if err := b.db.QueryRow("SELECT owner, expires_at, holder_version, holder_kind, holder_owner FROM leases WHERE name='maintenance'").
		Scan(&owner, &expires, &hVer, &hKind, &hOwner); err != nil {
		t.Fatal(err)
	}
	// B decides at a time when the row it read had expired; A then renews.
	later := expires + 1
	b.Now = func() time.Time { return time.UnixMilli(later) }
	a.Now = func() time.Time { return time.UnixMilli(later) }
	if !a.takeLease() {
		t.Fatal("A must renew")
	}
	if b.claimLease(later, owner, expires, hVer, hKind, hOwner) {
		t.Fatal("stale read stole a renewed lease")
	}
	if o, _, _, _, _, _ := leaseRow(t, a); o != a.owner {
		t.Fatalf("owner = %q, want A", o)
	}
}

func TestCloseWithoutTakingLeaseDoesNotWrite(t *testing.T) {
	a, b := leasePair(t)
	a.SetLeaseIdentity(LeaseKindMCP, "1.23.0")
	a.takeLease()
	// Expire the holder's lease; b never took it, so Close must not touch it.
	if _, err := a.db.Exec("UPDATE leases SET expires_at=1 WHERE name='maintenance'"); err != nil {
		t.Fatal(err)
	}
	// Even if b's owner matched, a bus that never took the lease must not write.
	if _, err := a.db.Exec("UPDATE leases SET owner=? WHERE name='maintenance'", b.owner); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if o, ver, _, _, _, _ := leaseRow(t, a); o != b.owner || ver != "1.23.0" {
		t.Fatalf("Close of a never-holder wrote the lease: owner=%q version=%q", o, ver)
	}
}

func TestLeaseDevHolderKeepsAgainstEqualDev(t *testing.T) {
	a, b := leasePair(t)
	a.SetLeaseIdentity(LeaseKindMCP, "dev")
	b.SetLeaseIdentity(LeaseKindMCP, "dev")
	if !a.takeLease() {
		t.Fatal("A must take")
	}
	if b.takeLease() {
		t.Fatal("equal dev challenger must not preempt")
	}
	if !a.takeLease() {
		t.Fatal("dev holder must renew")
	}
}

func TestLeaseStampedChallengerBeatsDevHolder(t *testing.T) {
	a, b := leasePair(t)
	a.SetLeaseIdentity(LeaseKindTUI, "dev")
	b.SetLeaseIdentity(LeaseKindMCP, "1.0.0")
	a.takeLease()
	if !b.takeLease() {
		t.Fatal("stamped challenger must outrank a dev holder")
	}
}
