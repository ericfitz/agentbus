package bus

import (
	"testing"
	"time"
)

func codexLeaseRow(t *testing.T, b *Bus) (owner, ver, kind, ho string, pid, expires int64) {
	t.Helper()
	if err := b.db.QueryRow("SELECT owner, holder_version, holder_kind, holder_pid, holder_owner, expires_at FROM leases WHERE name='codex-wake'").
		Scan(&owner, &ver, &kind, &pid, &ho, &expires); err != nil {
		t.Fatal(err)
	}
	return
}

func maintLeaseOwner(t *testing.T, b *Bus) string {
	t.Helper()
	o, _, _, _, _, _ := leaseRow(t, b)
	return o
}

func TestCodexLeaseExpiredRowTaken(t *testing.T) {
	a, b := leasePair(t)
	t0 := fixedNow(a)
	b.Now = func() time.Time { return t0 }
	a.SetLeaseIdentity(LeaseKindMCP, "1.23.0")
	b.SetLeaseIdentity(LeaseKindMCP, "1.23.0")
	if !a.TakeCodexWakeLease() || !a.HoldsCodexWakeLease() {
		t.Fatal("A must take and hold")
	}
	if b.TakeCodexWakeLease() || b.HoldsCodexWakeLease() {
		t.Fatal("equal rank must not take a live lease")
	}
	b.Now = func() time.Time { return t0.Add(codexWakeLeaseTTL + time.Second) }
	if !a.HoldsCodexWakeLease() {
		t.Fatal("A's own clock has not reached the expiry")
	}
	if !b.TakeCodexWakeLease() {
		t.Fatal("an expired row must be taken")
	}
	o, _, _, ho, pid, _ := codexLeaseRow(t, a)
	if o != b.owner || ho != b.owner || pid == 0 {
		t.Fatalf("row = %q %q %d", o, ho, pid)
	}
}

func TestCodexLeaseRank(t *testing.T) {
	a, b := leasePair(t)
	t0 := fixedNow(a)
	b.Now = func() time.Time { return t0 }
	a.SetLeaseIdentity(LeaseKindMCP, "1.22.0")
	b.SetLeaseIdentity(LeaseKindMCP, "1.23.0")
	a.TakeCodexWakeLease()
	if !b.TakeCodexWakeLease() {
		t.Fatal("newer version must preempt")
	}
	if a.TakeCodexWakeLease() {
		t.Fatal("older version must not retake")
	}
	// TUI preempts an equal MCP, never the reverse.
	b.SetLeaseIdentity(LeaseKindMCP, "1.23.0")
	a.SetLeaseIdentity(LeaseKindTUI, "1.23.0")
	if !a.TakeCodexWakeLease() {
		t.Fatal("tui must preempt equal-version mcp")
	}
	if b.TakeCodexWakeLease() {
		t.Fatal("mcp must not retake from tui")
	}
	// Equal rank never flaps.
	b.SetLeaseIdentity(LeaseKindTUI, "1.23.0")
	for i := 0; i < 10; i++ {
		x := a
		if i%2 == 1 {
			x = b
		}
		if got := x.TakeCodexWakeLease(); got != (x == a) {
			t.Fatalf("take %d: got %v", i, got)
		}
	}
}

func TestCodexLeaseRenewal(t *testing.T) {
	a := newTestBus(t)
	t0 := fixedNow(a)
	if !a.TakeCodexWakeLease() {
		t.Fatal("take")
	}
	_, _, _, _, _, exp0 := codexLeaseRow(t, a)
	if want := t0.Add(codexWakeLeaseTTL).UnixMilli(); exp0 != want {
		t.Fatalf("expires_at = %d, want %d", exp0, want)
	}
	// Inside the first half: true and no write.
	a.Now = func() time.Time { return t0.Add(codexWakeLeaseTTL/2 - time.Second) }
	if !a.TakeCodexWakeLease() {
		t.Fatal("renew inside the first half")
	}
	if _, _, _, _, _, exp := codexLeaseRow(t, a); exp != exp0 {
		t.Fatalf("a take with more than half left wrote: %d -> %d", exp0, exp)
	}
	// Past half: extended.
	later := t0.Add(codexWakeLeaseTTL/2 + time.Second)
	a.Now = func() time.Time { return later }
	if !a.TakeCodexWakeLease() {
		t.Fatal("renew after half")
	}
	if _, _, _, _, _, exp := codexLeaseRow(t, a); exp != later.Add(codexWakeLeaseTTL).UnixMilli() {
		t.Fatalf("expires_at = %d after renewal", exp)
	}
}

func TestCodexLeaseStaleReadCannotSteal(t *testing.T) {
	a, b := leasePair(t)
	t0 := fixedNow(a)
	b.Now = func() time.Time { return t0 }
	a.SetLeaseIdentity(LeaseKindMCP, "1.23.0")
	b.SetLeaseIdentity(LeaseKindMCP, "1.23.0")
	a.TakeCodexWakeLease()
	_, _, _, _, _, staleExp := codexLeaseRow(t, a)
	// B read the row after it expired; A then renewed.
	after := t0.Add(codexWakeLeaseTTL + time.Second)
	a.Now = func() time.Time { return after }
	if !a.TakeCodexWakeLease() {
		t.Fatal("A renews")
	}
	if b.claimNamedLease(leaseCodexWake, codexWakeLeaseTTL.Milliseconds(), after.UnixMilli(), a.owner, staleExp, "1.23.0", "mcp", a.owner) {
		t.Fatal("a stale read of an expired row stole a renewed lease")
	}
	if o, _, _, _, _, _ := codexLeaseRow(t, a); o != a.owner {
		t.Fatalf("owner = %q", o)
	}
}

func TestCodexLeaseReleaseOnlyOwned(t *testing.T) {
	for _, via := range []string{"Close", "Release"} {
		t.Run(via, func(t *testing.T) {
			a, b := leasePair(t)
			t0 := fixedNow(a)
			b.Now = func() time.Time { return t0 }
			a.SetLeaseIdentity(LeaseKindMCP, "1.22.0")
			b.SetLeaseIdentity(LeaseKindMCP, "1.23.0")
			a.TakeCodexWakeLease()
			b.TakeCodexWakeLease() // preempts
			release := func(x *Bus) {
				if via == "Close" {
					if err := x.Close(); err != nil {
						t.Fatal(err)
					}
					return
				}
				x.ReleaseCodexWakeLease()
			}
			release(a) // not the owner: nothing changes
			if o, _, _, ho, _, _ := codexLeaseRow(t, b); o != b.owner || ho != b.owner {
				t.Fatalf("release by a non-owner cleared the holder: %q %q", o, ho)
			}
			release(b)
			c, err := openSynced(b.cfg, b.log)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.Close() }()
			if o, ver, kind, ho, pid, exp := codexLeaseRow(t, c); o != "" || ver != "" || kind != "" || ho != "" || pid != 0 || exp != 0 {
				t.Fatalf("row after release = %q %q %q %q %d %d", o, ver, kind, ho, pid, exp)
			}
		})
	}
}

func TestCodexLeaseIndependentOfMaintenance(t *testing.T) {
	a, b := leasePair(t)
	a.SetLeaseIdentity(LeaseKindMCP, "1.23.0")
	b.SetLeaseIdentity(LeaseKindTUI, "1.23.0")
	if !a.takeLease() {
		t.Fatal("maintenance take")
	}
	if !b.TakeCodexWakeLease() {
		t.Fatal("codex take")
	}
	if maintLeaseOwner(t, a) != a.owner {
		t.Fatal("taking codex-wake touched the maintenance row")
	}
	if o, _, _, _, _, _ := codexLeaseRow(t, a); o != b.owner {
		t.Fatal("taking maintenance touched the codex-wake row")
	}
	// Closing a process that held only the codex lease leaves maintenance
	// alone, and the reverse.
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if maintLeaseOwner(t, a) != a.owner {
		t.Fatal("Close of the codex holder cleared maintenance")
	}
	if o, _, _, _, _, _ := codexLeaseRow(t, a); o != "" {
		t.Fatal("Close did not release the codex lease")
	}
	if !a.TakeCodexWakeLease() {
		t.Fatal("codex take after release")
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestCodexLeaseResetClearsHolder(t *testing.T) {
	b := newTestBus(t)
	b.SetLeaseIdentity(LeaseKindTUI, "1.23.0")
	b.TakeCodexWakeLease()
	if err := b.Reset(); err != nil {
		t.Fatal(err)
	}
	if o, _, _, ho, _, exp := codexLeaseRow(t, b); o != "" || ho != "" || exp != 0 {
		t.Fatalf("row after Reset = %q %q %d", o, ho, exp)
	}
	if b.HoldsCodexWakeLease() {
		t.Fatal("holds after Reset")
	}
}

func TestCodexLeaseRefusedWhenIncompatible(t *testing.T) {
	b := newTestBus(t)
	mustExec(t, b.sqldb, "UPDATE meta SET value=? WHERE key='min_compatible_schema'", schemaVersion+1)
	if err := b.Heartbeat(); err != nil {
		t.Fatal(err)
	}
	if b.TakeCodexWakeLease() {
		t.Fatal("an incompatible process must not take the lease")
	}
	if o, _, _, _, _, _ := codexLeaseRow(t, b); o != "" {
		t.Fatalf("owner = %q", o)
	}
}

// TakeCodexWakeLeaseWhy names why a process does not hold the lease: another
// holder, a restart-required refusal, or an unreadable row.
func TestTakeCodexWakeLeaseWhy(t *testing.T) {
	a, b := leasePair(t)
	t0 := fixedNow(a)
	b.Now = func() time.Time { return t0 }
	a.SetLeaseIdentity(LeaseKindMCP, "1.23.0")
	b.SetLeaseIdentity(LeaseKindMCP, "1.23.0")
	if held, why := a.TakeCodexWakeLeaseWhy(); !held || why != "" {
		t.Fatalf("A = %v %q, want held", held, why)
	}
	if held, why := b.TakeCodexWakeLeaseWhy(); held || why != LeaseNotHeldOther {
		t.Fatalf("B = %v %q, want %q", held, why, LeaseNotHeldOther)
	}
	b.incompatible.Store(1)
	if held, why := b.TakeCodexWakeLeaseWhy(); held || why != LeaseNotHeldRestart {
		t.Fatalf("restart-required B = %v %q, want %q", held, why, LeaseNotHeldRestart)
	}
	b.incompatible.Store(0)
	if _, err := b.db.Exec("DELETE FROM leases WHERE name='codex-wake'"); err != nil {
		t.Fatal(err)
	}
	if held, why := b.TakeCodexWakeLeaseWhy(); held || why != LeaseNotHeldUnreadable {
		t.Fatalf("B without a row = %v %q, want %q", held, why, LeaseNotHeldUnreadable)
	}
}
