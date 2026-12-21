package bus

import (
	"context"
	"strings"
	"testing"
	"time"
)

// Trust boundary: only the bus writes the lease notice types.
func TestSendRefusesLeaseNoticeTypes(t *testing.T) {
	b, _ := twoAgents(t)
	for _, typ := range []string{LeaseGrantedType, LeaseLostType, "lease\u200b_l\u043est",
		"lease_granted\u2502", "lease_lost\u2223", "lease\u2502lost", "lease_lost\u05C0"} { // separator look-alikes (#115)
		_, err := b.Send("Sam", SendInput{Channel: "dm/Pat", Subject: "s", Content: "x", Type: typ})
		wantCode(t, err, "validation")
	}
	if _, err := b.Send("Sam", SendInput{Channel: "dm/Pat", Subject: "s", Content: "x", Type: "сообщение"}); err != nil {
		t.Fatalf("an all-non-ASCII type has no anchor: %v", err)
	}
	if n := countRows(t, b, "SELECT count(*) FROM messages WHERE type IN ('"+LeaseGrantedType+"','"+LeaseLostType+"')"); n != 0 {
		t.Fatalf("%d lease notices written", n)
	}
}

const testLease = "agentmesh/test-db"

func leaseSetup(t *testing.T) (b, other *Bus, hc *hostClock, t0 int64) {
	t.Helper()
	b, other = twoAgents(t)
	reg(t, b, "Kim")
	hc = newHostClock(b, other)
	return b, other, hc, b.nowMs()
}

func leaseNotices(t *testing.T, b *Bus, as string) []Message {
	t.Helper()
	r, err := b.Receive(as, ReceiveInput{})
	if err != nil {
		t.Fatal(err)
	}
	var out []Message
	for _, m := range r.Messages {
		if m.Sender == LeaseSenderName {
			out = append(out, m)
		}
	}
	return out
}

func TestLeaseAcquireQueueReleaseHandsOver(t *testing.T) {
	b, other, hc, t0 := leaseSetup(t)
	L := testLease
	r, err := b.LeaseAcquire("Sam", L, 0)
	if err != nil {
		t.Fatal(err)
	}
	if want := (LeaseAcquireResult{Lease: L, State: "held", Holder: "Sam", GrantedAt: t0, ExpiresAt: t0 + 900_000}); r != want {
		t.Fatalf("got %+v want %+v", r, want)
	}
	r, err = other.LeaseAcquire("Pat", L, 60)
	if err != nil {
		t.Fatal(err)
	}
	if want := (LeaseAcquireResult{Lease: L, State: "queued", Holder: "Sam", GrantedAt: t0, ExpiresAt: t0 + 900_000, Position: 1, Waiters: 1}); r != want {
		t.Fatalf("got %+v want %+v", r, want)
	}
	r, err = b.LeaseAcquire("Kim", L, 0)
	if err != nil || r.State != "queued" || r.Position != 2 || r.Waiters != 2 {
		t.Fatalf("kim: %+v %v", r, err)
	}
	r, err = other.LeaseAcquire("Pat", L, 60)
	if err != nil || r.Position != 1 || countRows(t, b, "SELECT count(*) FROM resource_lease_waiters") != 2 {
		t.Fatalf("pat poll: %+v %v", r, err)
	}
	r, err = b.LeaseAcquire("Sam", L, 120)
	if err != nil {
		t.Fatal(err)
	}
	if want := (LeaseAcquireResult{Lease: L, State: "held", Holder: "Sam", GrantedAt: t0, ExpiresAt: t0 + 120_000, Renewed: true, Waiters: 2}); r != want {
		t.Fatalf("renew: got %+v want %+v", r, want)
	}
	if n := countRows(t, b, "SELECT count(*) FROM messages WHERE sender=?", LeaseSenderName); n != 0 {
		t.Fatalf("%d notices before handover", n)
	}
	hc.awake(4 * time.Second)
	rel, err := b.LeaseRelease("Sam", L)
	if err != nil || rel.Was != "held" {
		t.Fatalf("release: %+v %v", rel, err)
	}
	ls, err := b.LeaseList("Sam")
	if err != nil {
		t.Fatal(err)
	}
	if len(ls) != 1 || ls[0].Name != L || ls[0].Holder != "Pat" || ls[0].GrantedAt != t0+4000 || ls[0].ExpiresAt != t0+4000+60_000 ||
		len(ls[0].Waiters) != 1 || ls[0].Waiters[0] != (ResourceLeaseWaiter{Name: "Kim", QueuedAt: t0}) {
		t.Fatalf("list: %+v", ls)
	}
	ns := leaseNotices(t, other, "Pat")
	if len(ns) != 1 {
		t.Fatalf("pat notices: %+v", ns)
	}
	m := ns[0]
	if m.Channel != "dm/Pat" || m.Type != LeaseGrantedType || m.Subject != "Lease granted: "+L ||
		len(m.Metadata) != 2 || m.Metadata["lease"] != L || m.Metadata["wait_ms"] != "4000" ||
		!strings.Contains(m.Content, "You waited 4 seconds") || !strings.Contains(m.Content, "lasts 60 seconds") {
		t.Fatalf("notice: %+v", m)
	}
	if ns := leaseNotices(t, b, "Kim"); len(ns) != 0 {
		t.Fatalf("kim got %+v", ns)
	}
	if rel, err = other.LeaseRelease("Pat", L); err != nil || rel.Was != "held" {
		t.Fatalf("pat release: %+v %v", rel, err)
	}
	if rel, err = b.LeaseRelease("Kim", L); err != nil || rel.Was != "held" {
		t.Fatalf("kim release: %+v %v", rel, err)
	}
	if ls, err = b.LeaseList("Sam"); err != nil || len(ls) != 0 {
		t.Fatalf("list: %+v %v", ls, err)
	}
	if countRows(t, b, "SELECT count(*) FROM resource_leases")+countRows(t, b, "SELECT count(*) FROM resource_lease_waiters") != 0 {
		t.Fatal("rows left")
	}
}

func TestLeaseInputLimits(t *testing.T) {
	b, other, _, t0 := leaseSetup(t)
	r, err := b.LeaseAcquire("Sam", testLease, 7200)
	if err != nil || r.ExpiresAt != t0+7_200_000 {
		t.Fatalf("%+v %v", r, err)
	}
	_, err = b.LeaseAcquire("Sam", testLease, 7201)
	wantCode(t, err, "validation")
	if !strings.Contains(err.Error(), "7200") {
		t.Fatalf("message: %v", err)
	}
	if n := countRows(t, b, "SELECT count(*) FROM resource_leases WHERE expires_at=?", t0+7_200_000); n != 1 {
		t.Fatal("expiry changed")
	}
	_, err = other.LeaseAcquire("Pat", "Agentmesh/test-db", 0)
	wantCode(t, err, "validation")
	if countRows(t, b, "SELECT count(*) FROM resource_leases") != 1 {
		t.Fatal("second spelling became a lease")
	}
}

func leaseMsgs(t *testing.T, b *Bus, typ, channel string) int {
	t.Helper()
	return countRows(t, b, "SELECT count(*) FROM messages WHERE sender=? AND type=? AND channel=?", LeaseSenderName, typ, channel)
}

func TestLapsedLeasePassesToNextLiveWaiter(t *testing.T) {
	b, other, hc, t0 := leaseSetup(t)
	L := testLease
	must := func(r LeaseAcquireResult, err error) LeaseAcquireResult {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	must(b.LeaseAcquire("Sam", L, 5))
	must(other.LeaseAcquire("Pat", L, 0))
	must(b.LeaseAcquire("Kim", L, 0))
	if _, err := b.db.Exec("DELETE FROM sessions WHERE sender='Pat'"); err != nil { // Pat's session ended while queued
		t.Fatal(err)
	}
	hc.awake(6 * time.Second)
	b.Tick(context.Background())
	ls, err := b.LeaseList("Sam")
	if err != nil || len(ls) != 1 || ls[0].Holder != "Kim" || ls[0].GrantedAt != t0+6000 || len(ls[0].Waiters) != 0 {
		t.Fatalf("list: %+v %v", ls, err)
	}
	if countRows(t, b, "SELECT count(*) FROM resource_lease_waiters") != 0 {
		t.Fatal("waiter rows left")
	}
	if leaseMsgs(t, b, LeaseGrantedType, "dm/Kim") != 1 || leaseMsgs(t, b, LeaseLostType, "dm/Sam") != 1 || leaseMsgs(t, b, LeaseGrantedType, "dm/Pat") != 0 {
		t.Fatal("wrong notices after tick")
	}
	if n := countRows(t, b, "SELECT count(*) FROM messages WHERE type=? AND json_extract(metadata,'$.wait_ms')='6000'", LeaseGrantedType); n != 1 {
		t.Fatal("wait_ms not 6000")
	}
	b.Tick(context.Background()) // a second settle changes nothing
	if _, err := b.LeaseList("Sam"); err != nil {
		t.Fatal(err)
	}
	if leaseMsgs(t, b, LeaseGrantedType, "dm/Kim") != 1 || leaseMsgs(t, b, LeaseLostType, "dm/Sam") != 1 {
		t.Fatal("duplicate notices")
	}
	ns := leaseNotices(t, b, "Sam")
	if len(ns) != 1 {
		t.Fatalf("sam notices: %+v", ns)
	}
	if m := ns[0]; m.Subject != "Lease lost: "+L || len(m.Metadata) != 1 || m.Metadata["lease"] != L || !strings.Contains(m.Content, `now belongs to "Kim"`) {
		t.Fatalf("lost notice: %+v", m)
	}
	// The old holder asks again: it queues, it is not given the lease back.
	r := must(b.LeaseAcquire("Sam", L, 0))
	if r.State != "queued" || r.Holder != "Kim" || r.Position != 1 || r.Renewed {
		t.Fatalf("sam: %+v", r)
	}
	if rel, err := b.LeaseRelease("Sam", L); err != nil || rel.Was != "queued" {
		t.Fatalf("release: %+v %v", rel, err)
	}
	if rel, err := b.LeaseRelease("Sam", L); err != nil || rel.Was != "none" {
		t.Fatalf("release again: %+v %v", rel, err)
	}
	r = must(b.LeaseAcquire("Kim", L, 0))
	if r.State != "held" || !r.Renewed || r.GrantedAt != t0+6000 || r.Waiters != 0 {
		t.Fatalf("kim: %+v", r)
	}
}

func TestLapseWithEmptyQueueTellsTheOldHolder(t *testing.T) {
	b, other, hc, t0 := leaseSetup(t)
	L := testLease
	r, err := b.LeaseAcquire("Sam", L, 5)
	if err != nil || r.State != "held" || r.Renewed || r.GrantedAt != t0 {
		t.Fatalf("%+v %v", r, err)
	}
	hc.awake(6 * time.Second)
	if r, err = other.LeaseAcquire("Pat", L, 0); err != nil || r.State != "held" || r.Renewed {
		t.Fatalf("pat: %+v %v", r, err)
	}
	if rel, err := other.LeaseRelease("Pat", L); err != nil || rel.Was != "held" {
		t.Fatalf("release: %+v %v", rel, err)
	}
	hc.awake(2 * time.Second)
	if r, err = b.LeaseAcquire("Sam", L, 0); err != nil || r.State != "held" || r.Renewed || r.GrantedAt != t0+8000 {
		t.Fatalf("sam: %+v %v", r, err)
	}
	if n, err := b.UnreceivedPeerDMs("Sam"); err != nil || n != 0 {
		t.Fatalf("a lease_lost DM counted as a peer DM: %d %v", n, err)
	}
	ns := leaseNotices(t, b, "Sam")
	if len(ns) != 1 || ns[0].Type != LeaseLostType || !strings.Contains(ns[0].Content, "is now free") {
		t.Fatalf("notices: %+v", ns)
	}
	if n := countRows(t, b, "SELECT count(*) FROM messages WHERE sender=?", LeaseSenderName); n != 1 {
		t.Fatalf("%d lease messages", n)
	}
}

func TestLeaseKeptThroughWakeGrace(t *testing.T) {
	b, other, hc, _ := leaseSetup(t)
	ctx := context.Background()
	beat := func() {
		t.Helper()
		if err := b.Heartbeat(); err != nil {
			t.Fatal(err)
		}
		if err := other.Heartbeat(); err != nil {
			t.Fatal(err)
		}
	}
	beat()
	if _, err := b.LeaseAcquire("Sam", testLease, 60); err != nil {
		t.Fatal(err)
	}
	if _, err := other.LeaseAcquire("Pat", testLease, 0); err != nil {
		t.Fatal(err)
	}
	hc.sleep(5 * time.Minute)
	beat()
	b.Tick(ctx)
	ls, err := b.LeaseList("Sam")
	if err != nil || len(ls) != 1 || ls[0].Holder != "Sam" {
		t.Fatalf("in grace: %+v %v", ls, err)
	}
	if n := countRows(t, b, "SELECT count(*) FROM messages WHERE sender=?", LeaseSenderName); n != 0 {
		t.Fatalf("%d notices in grace", n)
	}
	hc.awake(31 * time.Second)
	beat()
	b.Tick(ctx)
	if ls, err = b.LeaseList("Sam"); err != nil || len(ls) != 1 || ls[0].Holder != "Pat" {
		t.Fatalf("after grace: %+v %v", ls, err)
	}
}

func TestOwnLapsedLeaseSettlesOnOwnAcquire(t *testing.T) {
	b, _, hc, t0 := leaseSetup(t)
	L := testLease
	if r, err := b.LeaseAcquire("Sam", L, 5); err != nil || r.State != "held" || r.GrantedAt != t0 {
		t.Fatalf("%+v %v", r, err)
	}
	hc.awake(6 * time.Second)
	r, err := b.LeaseAcquire("Sam", L, 0)
	if err != nil || r.State != "held" || r.Renewed || r.GrantedAt != t0+6000 {
		t.Fatalf("own settle: %+v %v", r, err)
	}
	ns := leaseNotices(t, b, "Sam")
	if len(ns) != 1 || ns[0].Type != LeaseLostType {
		t.Fatalf("notices: %+v", ns)
	}
	if r, err = b.LeaseAcquire("Sam", L, 0); err != nil || !r.Renewed || r.GrantedAt != t0+6000 {
		t.Fatalf("renew: %+v %v", r, err)
	}
	if n := countRows(t, b, "SELECT count(*) FROM messages WHERE sender=?", LeaseSenderName); n != 1 {
		t.Fatalf("%d lease messages", n)
	}
}

func TestQueuedPollUsesItsNewTTLWhenItSettlesTheGrant(t *testing.T) {
	b, other, hc, t0 := leaseSetup(t)
	L := testLease
	if _, err := b.LeaseAcquire("Sam", L, 5); err != nil {
		t.Fatal(err)
	}
	if r, err := other.LeaseAcquire("Pat", L, 600); err != nil || r.State != "queued" {
		t.Fatalf("%+v %v", r, err)
	}
	hc.awake(6 * time.Second)
	r, err := other.LeaseAcquire("Pat", L, 30)
	if err != nil || r.State != "held" || r.ExpiresAt != t0+6000+30000 {
		t.Fatalf("poll: %+v %v", r, err)
	}
	if got := countRows(t, b, "SELECT expires_at-granted_at FROM resource_leases WHERE name=?", L); got != 30000 {
		t.Fatalf("row ttl %d ms", got)
	}
	ns := leaseNotices(t, other, "Pat")
	if len(ns) != 1 || !strings.Contains(ns[0].Content, "lasts 30 seconds") {
		t.Fatalf("notices: %+v", ns)
	}
}

func TestLeaseListCommitsItsSettle(t *testing.T) {
	b, _, hc, _ := leaseSetup(t)
	if _, err := b.LeaseAcquire("Sam", testLease, 5); err != nil {
		t.Fatal(err)
	}
	if _, err := b.LeaseAcquire("Kim", testLease, 0); err != nil {
		t.Fatal(err)
	}
	hc.awake(6 * time.Second)
	ls, err := b.LeaseList("Sam") // no Tick: lease_list itself must settle and keep it
	if err != nil || len(ls) != 1 || ls[0].Holder != "Kim" || len(ls[0].Waiters) != 0 {
		t.Fatalf("list: %+v %v", ls, err)
	}
	if n := len(leaseNotices(t, b, "Kim")); n != 1 {
		t.Fatalf("kim grant notices = %d, want 1", n)
	}
}

// A row registered before the reservation existed stops working.
func TestAuthRefusesReservedRow(t *testing.T) {
	b := newTestBus(t)
	for _, name := range []string{LeaseSenderName, CoordinatorName + "/x", "Agentbus\u200b-Lease"} {
		if _, err := b.db.Exec("INSERT INTO sessions(sender,context,owner,heartbeat,registered_at) VALUES(?,?,?,?,?)", name, "c", b.owner, b.nowMs(), b.nowMs()); err != nil {
			t.Fatal(err)
		}
		wantCode(t, b.auth(b.db, name), "not_registered")
	}
}

func TestEditMemoryRefusesLeaseNoticeTypes(t *testing.T) {
	b := newTestBus(t)
	sam := reg(t, b, "Sam")
	_, _ = b.CreateChannel(sam, "mem", "memory")
	c, err := b.Send(sam, SendInput{Channel: "mem", Content: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = b.EditMemory(sam, EditInput{ID: *c.MemoryID, Content: "v2", Type: LeaseLostType})
	wantCode(t, err, "validation")
}

func TestRenameMovesLeasesAndQueuePlaces(t *testing.T) {
	b, other := twoAgents(t)
	held, queued := testLease, "agentmesh/q"
	for _, c := range []struct {
		b     *Bus
		as, l string
		want  string
	}{
		{b, "Sam", held, "held"}, {other, "Pat", held, "queued"},
		{other, "Pat", queued, "held"}, {b, "Sam", queued, "queued"},
	} {
		if r, err := c.b.LeaseAcquire(c.as, c.l, 0); err != nil || r.State != c.want {
			t.Fatalf("%s %s: %+v %v", c.as, c.l, r, err)
		}
	}
	// Read the grant's times back rather than the clock: a slow runner
	// grants a millisecond or more after any clock reading taken here.
	var granted, expires int64
	if err := b.db.QueryRow("SELECT granted_at, expires_at FROM resource_leases WHERE name=? AND holder='Sam'", held).Scan(&granted, &expires); err != nil {
		t.Fatal(err)
	}
	if _, err := b.RegisterWithClient("Sam2", "", "repo", true, true, "", ""); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, b, "SELECT count(*) FROM resource_leases WHERE name=? AND holder='Sam2' AND granted_at=? AND expires_at=?", held, granted, expires); n != 1 {
		t.Fatal("held lease did not move with its times")
	}
	if n := countRows(t, b, "SELECT count(*) FROM resource_lease_waiters WHERE waiter='Sam2' AND name=?", queued); n != 1 {
		t.Fatal("queue place did not move")
	}
	if countRows(t, b, "SELECT count(*) FROM resource_lease_waiters WHERE waiter='Sam'") != 0 {
		t.Fatal("old name still queued")
	}
	if leaseMsgs(t, b, LeaseLostType, "dm/Sam") != 0 || leaseMsgs(t, b, LeaseLostType, "dm/Sam2") != 0 {
		t.Fatal("rename sent a lease notice")
	}
}

// A name already queued on the same lease keeps its earlier place; a lease
// the new name now holds leaves it no place of its own.
func TestMoveLeasesWhenNewNameIsAlreadyQueued(t *testing.T) {
	b := newTestBus(t)
	seed := func(q string, args ...any) {
		t.Helper()
		if _, err := b.db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	seed("INSERT INTO resource_leases VALUES('x','Pat',1,2),('y','Old',1,2),('z','Pat',1,2)")
	seed("INSERT INTO resource_lease_waiters(id,name,waiter,queued_at,ttl_ms) VALUES (1,'x','Old',1,1),(2,'x','New',1,1),(3,'z','New',1,1),(4,'z','Old',1,1),(5,'y','New',1,1)")
	tx, err := b.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := moveLeases(tx, "Old", "New"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		q    string
		want int
	}{
		{"SELECT count(*) FROM resource_lease_waiters WHERE name='x' AND waiter='New' AND id=1", 1},
		{"SELECT count(*) FROM resource_lease_waiters WHERE name='z' AND waiter='New' AND id=3", 1},
		{"SELECT count(*) FROM resource_lease_waiters WHERE waiter='Old' OR name='y'", 0},
		{"SELECT count(*) FROM resource_leases WHERE name='y' AND holder='New'", 1},
	} {
		if n := countRows(t, b, c.q); n != c.want {
			t.Fatalf("%s: %d, want %d", c.q, n, c.want)
		}
	}
}
