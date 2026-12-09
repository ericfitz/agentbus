package bus

import (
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
	h := goodHandoff()
	if err := b.PutHookHandoff(h); err != nil {
		t.Fatal(err)
	}
	got, ok, err := b.HookHandoffFor("K1")
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if got.CreatedAt <= 0 {
		t.Fatalf("CreatedAt=%d", got.CreatedAt)
	}
	first := got.CreatedAt
	got.CreatedAt = 0
	if got != h {
		t.Fatalf("got %+v want %+v", got, h)
	}
	h.SuggestedName = "Alex"
	if err := b.PutHookHandoff(h); err != nil {
		t.Fatal(err)
	}
	got, _, _ = b.HookHandoffFor("K1")
	if got.SuggestedName != "Alex" || got.CreatedAt <= first {
		t.Fatalf("not replaced: %+v first=%d", got, first)
	}
	if n := countRows(t, b, "SELECT count(*) FROM hook_handoffs"); n != 1 {
		t.Fatalf("rows=%d", n)
	}
	base := time.Now()
	b.Now = func() time.Time { return base.Add(23 * time.Hour) }
	if _, ok, _ := b.HookHandoffFor("K1"); !ok {
		t.Fatal("expired at 23h")
	}
	b.Now = func() time.Time { return base.Add(hookHandoffTTL + time.Second) }
	if _, ok, _ := b.HookHandoffFor("K1"); ok {
		t.Fatal("served after TTL")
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
	got, _, _ := b.HookHandoffFor("K1")
	if got.SuggestedName != "Sam" && got.SuggestedName != "Alex" {
		t.Fatalf("name=%q", got.SuggestedName)
	}
}

func TestSessionKeyLookups(t *testing.T) {
	b := newTestBus(t)
	now := b.nowMs()
	old := now - 10*24*60*60*1000
	ins := func(sender, key string, hb, reg int64, pid int) {
		mustExec(t, b.db, "INSERT INTO sessions(sender,context,owner,heartbeat,registered_at,session_key,harness_pid,harness_start) VALUES(?,'c','o',?,?,?,?,5)", sender, hb, reg, key, pid)
	}
	ins("Live", "KL", now, now, 0)
	ins("Dead", "KD", old, old, 0)
	ins("Live/child", "KC", now, now, 0)
	ins("Holder", "", now, now, 0)
	// harness 9: older keyless row, newer keyed row; harness 8: keyless only.
	ins("OldKeyless", "", now, now-100, 9)
	ins("NewKeyed", "KN", now, now, 9)
	ins("Solo", "", now, now, 8)

	if got, _ := b.IdentityForSessionKey("KL"); got != "Live" {
		t.Errorf("live: %q", got)
	}
	for _, k := range []string{"KD", "KC", "", "nokey"} {
		if got, _ := b.IdentityForSessionKey(k); got != "" {
			t.Errorf("IdentityForSessionKey(%q)=%q", k, got)
		}
	}

	bind := func(key, sender string) {
		mustExec(t, b.db, "INSERT INTO session_bindings(session_key,sender,owner,binding_epoch,updated_at) VALUES(?,?,'o',1,1)", key, sender)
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

	if got, _ := b.IdentityForHarnessKeyless(procs.Ref{Pid: 8, Start: 5}); got != "Solo" {
		t.Errorf("keyless solo: %q", got)
	}
	if got, _ := b.IdentityForHarnessKeyless(procs.Ref{Pid: 9, Start: 5}); got != "" {
		t.Errorf("newest keyed: %q", got)
	}
	if got, _ := b.IdentityForHarnessKeyless(procs.Ref{Pid: 0}); got != "" {
		t.Errorf("zero: %q", got)
	}
	b.SetHarness(procs.Ref{Pid: 3, Start: 4})
	if b.Harness() != (procs.Ref{Pid: 3, Start: 4}) {
		t.Error("Harness getter")
	}
}
