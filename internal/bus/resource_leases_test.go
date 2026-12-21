package bus

import (
	"strings"
	"testing"
	"time"
)

// Trust boundary: only the bus writes the lease notice types.
func TestSendRefusesLeaseNoticeTypes(t *testing.T) {
	b, _ := twoAgents(t)
	for _, typ := range []string{LeaseGrantedType, LeaseLostType} {
		_, err := b.Send("Sam", SendInput{Channel: "dm/Pat", Subject: "s", Content: "x", Type: typ})
		wantCode(t, err, "validation")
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
