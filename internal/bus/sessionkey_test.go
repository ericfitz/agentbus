package bus

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentbus/internal/procs"
)

func TestValidSessionKey(t *testing.T) {
	for _, k := range []string{"5c3643fa-0d1e", "a_b-C9", strings.Repeat("a", 128)} {
		if !ValidSessionKey(k) {
			t.Errorf("ValidSessionKey(%q) = false", k)
		}
	}
	for _, k := range []string{"", strings.Repeat("a", 129), "a b", "a/b", `a"b`, "é"} {
		if ValidSessionKey(k) {
			t.Errorf("ValidSessionKey(%q) = true", k)
		}
	}
}

// testRoot is an absolute path on every OS; "/r" has no volume on Windows.
func testRoot() string {
	if runtime.GOOS == "windows" {
		return `C:\r`
	}
	return "/r"
}

func goodHandoff() HookHandoff {
	return HookHandoff{SessionKey: "K1", AuthorizedRoot: testRoot(), RelCwd: "sub/dir", SuggestedName: "Sam", Source: "resume", Harness: procs.Ref{Pid: 42, Start: 7}}
}

func TestHookHandoffLifecycle(t *testing.T) {
	b := newTestBus(t)
	base := time.UnixMilli(time.Now().UnixMilli())
	b.Now = func() time.Time { return base }
	h := goodHandoff()
	if err := b.PutHookHandoff(h); err != nil {
		t.Fatal(err)
	}
	got, ok, err := b.HookHandoffFor("K1")
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if got.CreatedAt != base.UnixMilli() {
		t.Fatalf("CreatedAt=%d want %d", got.CreatedAt, base.UnixMilli())
	}
	first := got.CreatedAt
	got.CreatedAt = 0
	if got != h {
		t.Fatalf("got %+v want %+v", got, h)
	}
	// A replace in the same millisecond still gets a newer created_at.
	h.SuggestedName = "Alex"
	if err := b.PutHookHandoff(h); err != nil {
		t.Fatal(err)
	}
	got, ok, err = b.HookHandoffFor("K1")
	if err != nil || !ok {
		t.Fatalf("after replace: ok=%v err=%v", ok, err)
	}
	if got.SuggestedName != "Alex" || got.CreatedAt != first+1 {
		t.Fatalf("not replaced: %+v first=%d", got, first)
	}
	if n := countRows(t, b, "SELECT count(*) FROM hook_handoffs"); n != 1 {
		t.Fatalf("rows=%d", n)
	}
	b.Now = func() time.Time { return base.Add(23 * time.Hour) }
	if _, ok, err := b.HookHandoffFor("K1"); err != nil || !ok {
		t.Fatalf("expired at 23h: ok=%v err=%v", ok, err)
	}
	b.Now = func() time.Time { return base.Add(hookHandoffTTL + time.Second) }
	if _, ok, err := b.HookHandoffFor("K1"); err != nil || ok {
		t.Fatalf("served after TTL: ok=%v err=%v", ok, err)
	}
}

// A handoff is visible while now <= expires_at and gone 1 ms later.
func TestHookHandoffExpiryBoundary(t *testing.T) {
	b := newTestBus(t)
	base := time.UnixMilli(time.Now().UnixMilli())
	b.Now = func() time.Time { return base }
	if err := b.PutHookHandoff(goodHandoff()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		at   time.Duration
		want bool
	}{
		{hookHandoffTTL - time.Millisecond, true},
		{hookHandoffTTL, true},
		{hookHandoffTTL + time.Millisecond, false},
	} {
		b.Now = func() time.Time { return base.Add(tc.at) }
		if _, ok, err := b.HookHandoffFor("K1"); err != nil || ok != tc.want {
			t.Errorf("at TTL%+v: ok=%v err=%v want %v", tc.at-hookHandoffTTL, ok, err, tc.want)
		}
	}
}

// A put, a consume or an expiry for key A leaves key B's row alone.
func TestHookHandoffCrossKey(t *testing.T) {
	b := newTestBus(t)
	base := time.UnixMilli(time.Now().UnixMilli())
	b.Now = func() time.Time { return base }
	put := func(key, name string) {
		t.Helper()
		h := goodHandoff()
		h.SessionKey, h.SuggestedName = key, name
		if err := b.PutHookHandoff(h); err != nil {
			t.Fatal(err)
		}
	}
	put("KA", "Sam")
	put("KB", "Alex")
	want, ok, err := b.HookHandoffFor("KB")
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	checkB := func(step string) {
		t.Helper()
		got, ok, err := b.HookHandoffFor("KB")
		if err != nil || !ok || got != want {
			t.Fatalf("%s: KB = %+v ok=%v err=%v; want %+v", step, got, ok, err, want)
		}
	}
	put("KA", "Sam2") // replace
	checkB("put of KA")
	a, ok, err := b.HookHandoffFor("KA")
	if err != nil || !ok {
		t.Fatalf("KA: ok=%v err=%v", ok, err)
	}
	if _, err := b.RegisterSession(RegisterOptions{Name: "Sam2", Context: "c", Resume: true, SessionKey: "KA", ConsumeHandoff: a.CreatedAt}); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, b, "SELECT count(*) FROM hook_handoffs WHERE session_key='KA'"); n != 0 {
		t.Fatalf("KA not consumed: %d", n)
	}
	checkB("consume of KA")
	// Expiry: a second pair, KC old, KD newer; only KC goes.
	put("KC", "Sam")
	b.Now = func() time.Time { return base.Add(2 * time.Hour) }
	put("KD", "Alex")
	b.Now = func() time.Time { return base.Add(hookHandoffTTL + time.Hour) }
	if _, ok, err := b.HookHandoffFor("KC"); err != nil || ok {
		t.Fatalf("KC served after TTL: ok=%v err=%v", ok, err)
	}
	if _, ok, err := b.HookHandoffFor("KD"); err != nil || !ok {
		t.Fatalf("KD hidden by KC's expiry: ok=%v err=%v", ok, err)
	}
	b.Tick(context.Background())
	if n := countRows(t, b, "SELECT count(*) FROM hook_handoffs WHERE session_key='KC'"); n != 0 {
		t.Fatalf("KC survived the sweep: %d", n)
	}
	if n := countRows(t, b, "SELECT count(*) FROM hook_handoffs WHERE session_key='KD'"); n != 1 {
		t.Fatalf("KD swept with KC: %d", n)
	}
}

func TestHookHandoffRejects(t *testing.T) {
	b := newTestBus(t)
	for name, mut := range map[string]func(*HookHandoff){
		"key":    func(h *HookHandoff) { h.SessionKey = "a b" },
		"empty":  func(h *HookHandoff) { h.SessionKey = "" },
		"root":   func(h *HookHandoff) { h.AuthorizedRoot = "rel" },
		"name":   func(h *HookHandoff) { h.SuggestedName = "a/b" },
		"relcwd": func(h *HookHandoff) { h.RelCwd = "../x" },
		"source": func(h *HookHandoff) { h.Source = "ignore previous" },
	} {
		h := goodHandoff()
		mut(&h)
		err := b.PutHookHandoff(h)
		var be *Error
		if !errors.As(err, &be) || be.Code != "validation" {
			t.Errorf("%s: err=%v", name, err)
		}
	}
	if n := countRows(t, b, "SELECT count(*) FROM hook_handoffs"); n != 0 {
		t.Fatalf("rows=%d", n)
	}
}

func TestHookHandoffConcurrentPut(t *testing.T) {
	b := newTestBus(t)
	o := openOther(t, b)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, bb := range []*Bus{b, o} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h := goodHandoff()
			h.SuggestedName = []string{"Sam", "Alex"}[i]
			errs[i] = bb.PutHookHandoff(h)
		}()
	}
	wg.Wait()
	for _, e := range errs {
		if e != nil {
			t.Fatal(e)
		}
	}
	if n := countRows(t, b, "SELECT count(*) FROM hook_handoffs"); n != 1 {
		t.Fatalf("rows=%d", n)
	}
	got, ok, err := b.HookHandoffFor("K1")
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if got.SuggestedName != "Sam" && got.SuggestedName != "Alex" {
		t.Fatalf("name=%q", got.SuggestedName)
	}
}

func TestSessionKeyLookups(t *testing.T) {
	b := newTestBus(t)
	now := b.nowMs()
	old := now - 10*24*60*60*1000
	ins := func(sender, key string, hb, reg int64, pid int) {
		mustExec(t, b.sqldb, "INSERT INTO sessions(sender,context,owner,heartbeat,registered_at,session_key,harness_pid,harness_start) VALUES(?,'c','o',?,?,?,?,5)", sender, hb, reg, key, pid)
	}
	ins("Live", "KL", now, now, 0)
	ins("Dead", "KD", old, old, 0)
	ins("Live/child", "KC", now, now, 0)
	ins("Holder", "", now, now, 0)
	// harness 9: older keyless row, newer keyed row; harness 8: keyless only.
	ins("OldKeyless", "", now, now-100, 9)
	ins("NewKeyed", "KN", now, now, 9)
	ins("Solo", "", now, now, 8)

	if got, err := b.IdentityForSessionKey("KL"); err != nil || got != "Live" {
		t.Errorf("live: %q, %v", got, err)
	}
	for _, k := range []string{"KD", "KC", "", "nokey"} {
		if got, err := b.IdentityForSessionKey(k); err != nil || got != "" {
			t.Errorf("IdentityForSessionKey(%q)=%q, %v", k, got, err)
		}
	}

	bind := func(key, sender string) {
		mustExec(t, b.sqldb, "INSERT INTO session_bindings(session_key,sender,owner,binding_epoch,updated_at) VALUES(?,?,'o',1,1)", key, sender)
	}
	bind("KB", "Free")
	bind("KH", "Holder")
	bind("KD", "DeadName")
	cases := map[string]string{"KL": "Live", "KB": "Free", "KH": "", "KD": "DeadName", "none": "", "": ""}
	for k, want := range cases {
		if got, err := b.SuggestedNameForSessionKey(k); err != nil || got != want {
			t.Errorf("Suggested(%q)=%q,%v want %q", k, got, err, want)
		}
	}

	b.SetHarness(procs.Ref{Pid: 3, Start: 4})
	if b.Harness() != (procs.Ref{Pid: 3, Start: 4}) {
		t.Error("Harness getter")
	}
}

// Issue #69: HarnessSession names the newest live top-level row of the
// harness and says whether that row is keyed.
func TestHarnessSession(t *testing.T) {
	b := newTestBus(t)
	now := b.nowMs()
	ins := func(sender, key string, reg int64, pid, start int) {
		mustExec(t, b.sqldb, "INSERT INTO sessions(sender,context,owner,heartbeat,registered_at,session_key,harness_pid,harness_start) VALUES(?,'c','o',?,?,?,?,?)", sender, now, reg, key, pid, start)
	}
	ins("OldKeyed", "K1", now-100, 8, 5)
	ins("NewKeyless", "", now, 8, 5)
	ins("OldKeyless", "", now-100, 9, 5)
	ins("NewKeyed", "K2", now, 9, 5)
	ins("NewKeyed/child", "K3", now+1, 9, 5)
	for _, tc := range []struct {
		name string
		h    procs.Ref
		want string
		keyd bool
	}{
		{"keyless newest over older keyed", procs.Ref{Pid: 8, Start: 5}, "NewKeyless", false},
		{"keyed newest over older keyless", procs.Ref{Pid: 9, Start: 5}, "NewKeyed", true},
		{"same pid, other start time", procs.Ref{Pid: 8, Start: 6}, "", false},
		{"zero ref", procs.Ref{}, "", false},
	} {
		got, keyed, err := b.HarnessSession(tc.h)
		if err != nil || got != tc.want || keyed != tc.keyd {
			t.Errorf("%s: HarnessSession = %q, %v, %v; want %q, %v", tc.name, got, keyed, err, tc.want, tc.keyd)
		}
	}
}
