package bus

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/ericfitz/agentbus/internal/procs"
)

// keyed registers name under key with Resume, applying mut to the options.
func keyed(t *testing.T, b *Bus, name, key string, mut ...func(*RegisterOptions)) Registration {
	t.Helper()
	o := RegisterOptions{Name: name, Context: "c", Resume: true, SessionKey: key}
	for _, m := range mut {
		m(&o)
	}
	r, err := b.RegisterSession(o)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// binding returns the session_bindings row for key.
func binding(t *testing.T, b *Bus, key string) (sender, owner string, epoch int64) {
	t.Helper()
	if err := b.db.QueryRow("SELECT sender, owner, binding_epoch FROM session_bindings WHERE session_key=?", key).Scan(&sender, &owner, &epoch); err != nil {
		t.Fatal(err)
	}
	return
}

func handoffCount(t *testing.T, b *Bus, key string) int {
	t.Helper()
	return countRows(t, b, "SELECT count(*) FROM hook_handoffs WHERE session_key=?", key)
}

func putHandoff(t *testing.T, b *Bus, key string) HookHandoff {
	t.Helper()
	if err := b.PutHookHandoff(HookHandoff{SessionKey: key, AuthorizedRoot: testRoot(), SuggestedName: "repo", Harness: procs.Ref{Pid: 1, Start: 1}}); err != nil {
		t.Fatal(err)
	}
	h, ok, err := b.HookHandoffFor(key)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	return h
}

func TestKeyedRegistration(t *testing.T) {
	t.Run("restart", func(t *testing.T) {
		a := newTestBus(t)
		a2 := openOther(t, a)
		keyed(t, a, "repo", "K1")
		if r := keyed(t, a2, "repo", "K1"); r.Sender != "repo" || !r.Resumed {
			t.Fatal(r)
		}
		if _, owner, epoch := binding(t, a2, "K1"); owner != a2.owner || epoch != 2 {
			t.Fatal(owner, epoch)
		}
		_ = a2.EndSessions() // the new owner exits: the name is free and the binding names a2 at epoch 2
		_ = a.Heartbeat()    // the old owner wakes holding epoch 1
		if _, _, _, found := sessionRowFor(t, a, "repo"); found {
			t.Fatal("stale owner resurrected its row")
		}
		if _, ok := a.rememberedRow("repo"); ok {
			t.Fatal("not forgotten")
		}
		if errCode(a.Authorize("repo")) != "not_registered" {
			t.Fatal("old owner still authorized")
		}
	})
	t.Run("second register of one key bumps the epoch on one row", func(t *testing.T) {
		a := newTestBus(t)
		keyed(t, a, "repo", "K1")
		if r := keyed(t, a, "repo", "K1"); r.Sender != "repo" || !r.Resumed {
			t.Fatal(r)
		}
		if _, _, e := binding(t, a, "K1"); e != 2 {
			t.Fatal(e)
		}
		if n := countRows(t, a, "SELECT count(*) FROM session_bindings"); n != 1 {
			t.Fatal(n)
		}
		if n := countRows(t, a, "SELECT count(*) FROM sessions WHERE session_key='K1'"); n != 1 {
			t.Fatal(n)
		}
	})
	t.Run("resume", func(t *testing.T) {
		a := newTestBus(t)
		keyed(t, a, "repo", "K1")
		p2 := openOther(t, a)
		if r := keyed(t, p2, "repo", "K2"); r.Sender != "repo2" {
			t.Fatal(r)
		}
		_ = p2.EndSessions()
		p3 := openOther(t, a)
		if n, err := p3.SuggestedNameForSessionKey("K2"); err != nil || n != "repo2" {
			t.Fatal(n, err)
		}
		if r := keyed(t, p3, "repo2", "K2"); r.Sender != "repo2" {
			t.Fatal(r)
		}
		if _, owner, e := binding(t, p3, "K2"); owner != p3.owner || e != 2 {
			t.Fatal(owner, e)
		}
	})
	t.Run("clear", func(t *testing.T) {
		a := newTestBus(t)
		keyed(t, a, "repo", "K1")
		p2 := openOther(t, a)
		keyed(t, p2, "repo", "K2")
		_ = p2.EndSessions()
		p3 := openOther(t, a)
		keyed(t, p3, "repo2", "K2")
		if r := keyed(t, p3, "repo", "K3", func(o *RegisterOptions) { o.Clear = true }); r.Sender != "repo2" {
			t.Fatal(r)
		}
		if _, owner, e := binding(t, p3, "K2"); owner != "" || e != 3 {
			t.Fatal(owner, e)
		}
		if s, owner, _ := binding(t, p3, "K3"); s != "repo2" || owner != p3.owner {
			t.Fatal(s, owner)
		}
		if n := countRows(t, p3, "SELECT count(*) FROM sessions WHERE owner=? AND instr(sender,'/')=0", p3.owner); n != 1 {
			t.Fatal(n)
		}
		if n := countRows(t, p3, "SELECT count(*) FROM subscriptions WHERE sender='repo2'"); n == 0 {
			t.Fatal("repo2's subscriptions lost")
		}
		if err := a.Authorize("repo"); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("clear by new key", func(t *testing.T) {
		b := newTestBus(t)
		keyed(t, b, "repo", "K1")
		if r := keyed(t, b, "repo", "K2", func(o *RegisterOptions) { o.ClearOnNewKey = true }); r.Sender != "repo" {
			t.Fatal(r)
		}
		if _, owner, e := binding(t, b, "K1"); owner != "" || e != 2 {
			t.Fatal(owner, e)
		}
		if n := countRows(t, b, "SELECT count(*) FROM sessions WHERE session_key='K2'"); n != 1 {
			t.Fatal(n)
		}
		// No keyed row: case 5, and the keyless row is left alone.
		c := newTestBus(t)
		if _, err := c.RegisterWithClient("x", "", "c", true, false, "", ""); err != nil {
			t.Fatal(err)
		}
		if r := keyed(t, c, "repo", "K", func(o *RegisterOptions) { o.ClearOnNewKey = true }); r.Sender != "repo" {
			t.Fatal(r)
		}
		if _, _, _, ok := sessionRowFor(t, c, "x"); !ok {
			t.Fatal("keyless row dropped")
		}
	})
	t.Run("tabs", func(t *testing.T) {
		b := newTestBus(t)
		got := []string{keyed(t, b, "repo-a", "T1").Sender, keyed(t, b, "repo-b", "T2").Sender, keyed(t, b, "repo-a", "T3").Sender}
		if strings.Join(got, ",") != "repo-a,repo-b,repo-a2" {
			t.Fatal(got)
		}
		for _, n := range got {
			if err := b.Authorize(n); err != nil {
				t.Fatal(n, err)
			}
		}
	})
	t.Run("rename", func(t *testing.T) {
		b := newTestBus(t)
		keyed(t, b, "repo", "K1")
		h := putHandoff(t, b, "K1")
		_, err := b.RegisterSession(RegisterOptions{Name: "other", Context: "c", Resume: true, SessionKey: "K1", ConsumeHandoff: h.CreatedAt})
		if errCode(err) != "validation" || !strings.Contains(err.Error(), `registered as \"repo\"`) {
			t.Fatal(err)
		}
		if handoffCount(t, b, "K1") != 1 {
			t.Fatal("refused register consumed the handoff")
		}
		if r := keyed(t, b, "other", "K1", func(o *RegisterOptions) { o.Rename = true }); r.Sender != "other" {
			t.Fatal(r)
		}
		if _, _, _, ok := sessionRowFor(t, b, "repo"); ok {
			t.Fatal("old name still there")
		}
		if s, _, e := binding(t, b, "K1"); s != "other" || e != 2 {
			t.Fatal(s, e)
		}
		if err := b.Authorize("repo"); errCode(err) != "not_registered" {
			t.Fatal(err)
		}
	})
	t.Run("consumes handoff", func(t *testing.T) {
		b := newTestBus(t)
		h := putHandoff(t, b, "K1")
		keyed(t, b, "repo", "K1", func(o *RegisterOptions) { o.ConsumeHandoff = h.CreatedAt })
		if handoffCount(t, b, "K1") != 0 {
			t.Fatal("handoff kept")
		}
		old := putHandoff(t, b, "K2")
		_ = putHandoff(t, b, "K2") // a newer SessionStart overwrote it
		keyed(t, b, "repo2", "K2", func(o *RegisterOptions) { o.ConsumeHandoff = old.CreatedAt })
		if handoffCount(t, b, "K2") != 1 {
			t.Fatal("newer handoff deleted")
		}
	})
	t.Run("sweep and restore keeps the key", func(t *testing.T) {
		b := newTestBus(t)
		keyed(t, b, "repo", "K1")
		sleepSweep(t, b)
		if err := b.Heartbeat(); err != nil {
			t.Fatal(err)
		}
		var k string
		var e int64
		if err := b.db.QueryRow("SELECT session_key, binding_epoch FROM sessions WHERE sender='repo'").Scan(&k, &e); err != nil || k != "K1" || e != 1 {
			t.Fatal(k, e, err)
		}
	})
	t.Run("subagent ignores the key", func(t *testing.T) {
		b := newTestBus(t)
		keyed(t, b, "repo", "K1")
		r, err := b.RegisterSession(RegisterOptions{Name: "sub", Parent: "repo", Context: "c", Resume: true, SessionKey: "K1"})
		if err != nil || r.Sender != "repo/sub" {
			t.Fatal(r, err)
		}
		var k string
		if err := b.db.QueryRow("SELECT session_key FROM sessions WHERE sender='repo/sub'").Scan(&k); err != nil || k != "" {
			t.Fatal(k, err)
		}
		if s, _, e := binding(t, b, "K1"); s != "repo" || e != 1 {
			t.Fatal(s, e)
		}
	})
	t.Run("tui row is untouched", func(t *testing.T) {
		b := newTestBus(t)
		tui := openOther(t, b)
		if _, err := tui.Register("eric", "", TUIContext, true); err != nil {
			t.Fatal(err)
		}
		// A binding to the TUI's name must not let a keyed register reclaim it.
		if _, err := b.db.Exec("INSERT INTO session_bindings(session_key,sender,owner,binding_epoch,updated_at) VALUES('K1','eric',?,1,0)", tui.owner); err != nil {
			t.Fatal(err)
		}
		if r := keyed(t, b, "eric", "K1"); r.Sender != "eric2" {
			t.Fatal(r)
		}
		if owner, _, _, _ := sessionRowFor(t, b, "eric"); owner != tui.owner {
			t.Fatal(owner)
		}
	})
	t.Run("keyless register by a keyed process is refused", func(t *testing.T) {
		b := newTestBus(t)
		keyed(t, b, "repo", "K1")
		_, err := b.RegisterWithClient("other", "", "c", true, false, "", "")
		if errCode(err) != "validation" {
			t.Fatal(err)
		}
	})
	t.Run("restart_required", func(t *testing.T) {
		b := newTestBus(t)
		b.incompatible.Store(schemaVersion + 1)
		_, err := b.RegisterSession(RegisterOptions{Name: "repo", Context: "c", SessionKey: "K1"})
		if errCode(err) != "restart_required" {
			t.Fatal(err)
		}
	})
	t.Run("invalid key", func(t *testing.T) {
		b := newTestBus(t)
		_, err := b.RegisterSession(RegisterOptions{Name: "repo", Context: "c", SessionKey: "bad key"})
		if errCode(err) != "validation" {
			t.Fatal(err)
		}
	})
}

// A stale owner waking after the key moved to another process, while the new
// owner is still alive, loses its name (auth reports not_registered).
func TestKeyedStaleOwnerAfterTransfer(t *testing.T) {
	a := newTestBus(t)
	a2 := openOther(t, a)
	keyed(t, a, "repo", "K1")
	keyed(t, a2, "repo", "K1")
	if errCode(a.Authorize("repo")) != "not_registered" {
		t.Fatal("stale owner authorized")
	}
	if err := a2.Authorize("repo"); err != nil {
		t.Fatal(err)
	}
}

func TestKeyedConcurrentSameKey(t *testing.T) {
	a := newTestBus(t)
	a2 := openOther(t, a)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, b := range []*Bus{a, a2} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = b.RegisterSession(RegisterOptions{Name: "repo", Context: "c", Resume: true, SessionKey: "K9"})
		}()
	}
	wg.Wait()
	for _, e := range errs {
		if e != nil {
			t.Fatal(e)
		}
	}
	if n := countRows(t, a, "SELECT count(*) FROM sessions WHERE session_key='K9'"); n != 1 {
		t.Fatal(n)
	}
	if n := countRows(t, a, "SELECT count(*) FROM session_bindings WHERE session_key='K9'"); n != 1 {
		t.Fatal(n)
	}
	// Two registers of one key: the surviving row is on its second epoch.
	if n := countRows(t, a, "SELECT count(*) FROM sessions WHERE session_key='K9' AND binding_epoch=2"); n != 1 {
		t.Fatalf("surviving row not at binding_epoch 2: %d", n)
	}
}

// Review Focus 2: a keyed register adopts this process's own keyless row.
func TestKeyedAdoptsOwnKeylessRow(t *testing.T) {
	b := newTestBus(t)
	if _, err := b.RegisterWithClient("repo", "", "c", true, false, "", ""); err != nil {
		t.Fatal(err)
	}
	if r := keyed(t, b, "repo", "K1"); r.Sender != "repo" {
		t.Fatal(r)
	}
	if n := countRows(t, b, "SELECT count(*) FROM sessions WHERE instr(sender,'/')=0"); n != 1 {
		t.Fatal(n)
	}
	var k string
	if err := b.db.QueryRow("SELECT session_key FROM sessions WHERE sender='repo'").Scan(&k); err != nil || k != "K1" {
		t.Fatal(k, err)
	}
}

// ADR 0035 decision 10: a keyless register that reuses this process's own
// keyed row makes it an ordinary keyless row and retires the key's binding,
// so the harness-PID fallback finds it and a restore brings it back keyless.
func TestKeylessRegisterOverKeyedRowClearsKey(t *testing.T) {
	b := newTestBus(t)
	h := procs.Ref{Pid: 100, Start: 5}
	b.SetHarness(h)
	keyed(t, b, "repo", "K1")
	if _, err := b.RegisterWithClient("repo", "", "c", true, false, "", ""); err != nil {
		t.Fatal(err)
	}
	var k string
	var ep int64
	if err := b.db.QueryRow("SELECT session_key, binding_epoch FROM sessions WHERE sender='repo'").Scan(&k, &ep); err != nil || k != "" || ep != 0 {
		t.Fatalf("session_key=%q epoch=%d err=%v", k, ep, err)
	}
	if n := countRows(t, b, "SELECT count(*) FROM session_bindings WHERE session_key='K1'"); n != 0 {
		t.Fatalf("binding for the old key survives: %d", n)
	}
	if name, keyed, err := b.HarnessSession(h); err != nil || name != "repo" || keyed {
		t.Fatalf("HarnessSession = %q, %v, %v", name, keyed, err)
	}
	if name, _ := b.IdentityForSessionKey("K1"); name != "" {
		t.Fatalf("old key still resolves to %q", name)
	}
	sleepSweep(t, b)
	if err := b.Heartbeat(); err != nil {
		t.Fatal(err)
	}
	if err := b.db.QueryRow("SELECT session_key FROM sessions WHERE sender='repo'").Scan(&k); err != nil || k != "" {
		t.Fatalf("restored row: session_key=%q err=%v", k, err)
	}
	if n := countRows(t, b, "SELECT count(*) FROM session_bindings WHERE session_key='K1'"); n != 0 {
		t.Fatalf("restore re-created the binding: %d", n)
	}
}

// A binding held by a live, heartbeating owner is refreshed, so the tick that
// sweeps its row after a long sleep does not also prune it and restore still
// works (ADR 0022 held for this case in 1.23).
func TestHeartbeatKeepsBindingOfLiveOwner(t *testing.T) {
	b := newTestBus(t)
	keyed(t, b, "repo", "K1")
	old := b.nowMs() - int64(b.cfg.CursorIdleHours+1)*3_600_000
	if _, err := b.db.Exec("UPDATE session_bindings SET updated_at=? WHERE session_key='K1'", old); err != nil {
		t.Fatal(err)
	}
	if err := b.Heartbeat(); err != nil {
		t.Fatal(err)
	}
	sleepSweep(t, b)
	b.Tick(context.Background())
	if n := countRows(t, b, "SELECT count(*) FROM session_bindings WHERE session_key='K1'"); n != 1 {
		t.Fatalf("binding of a live owner was pruned: %d", n)
	}
	if err := b.Heartbeat(); err != nil {
		t.Fatal(err)
	}
	if name, _ := b.IdentityForSessionKey("K1"); name != "repo" {
		t.Fatalf("restore failed, key resolves to %q", name)
	}
	if err := b.Authorize("repo"); err != nil {
		t.Fatal(err)
	}
}

// Issue #68: a process that holds two keyed conversations cannot tell which
// one a keyless register means; it is refused and nothing is written.
func TestKeylessRegisterWithTwoConversations(t *testing.T) {
	b := newTestBus(t)
	keyed(t, b, "repo", "A")
	keyed(t, b, "repo2", "B")
	const want = "this process holds 2 conversations (repo, repo2), each registered with a session_key, so a register without session_key cannot tell which one you are. Register with the session_key from your session-start instructions."
	for _, c := range []struct {
		name   string
		rename bool
	}{{"repo", false}, {"other", false}, {"other", true}} {
		for range 2 { // the same arguments give the same refusal
			_, err := b.RegisterWithClient(c.name, "", "c", true, c.rename, "", "")
			if errCode(err) != "validation" || err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("%+v: %v", c, err)
			}
		}
		if n := countRows(t, b, "SELECT count(*) FROM sessions WHERE instr(sender,'/')=0 AND session_key IN ('A','B')"); n != 2 {
			t.Fatalf("%+v: rows = %d", c, n)
		}
		if s, _, _ := binding(t, b, "A"); s != "repo" {
			t.Fatal(s)
		}
		if s, _, _ := binding(t, b, "B"); s != "repo2" {
			t.Fatal(s)
		}
	}
	// A subagent of a conversation is not a keyless top-level register.
	if _, err := b.RegisterWithClient("sub", "repo", "c", true, false, "", ""); err != nil {
		t.Fatal(err)
	}
}

func TestKeylessRenameRetiresDroppedBinding(t *testing.T) {
	b := newTestBus(t)
	keyed(t, b, "repo", "A")
	if _, err := b.RegisterWithClient("other", "", "c", true, true, "", ""); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, b, "SELECT count(*) FROM sessions WHERE sender='repo'"); n != 0 {
		t.Fatal("repo survives")
	}
	if n := countRows(t, b, "SELECT count(*) FROM session_bindings WHERE session_key='A'"); n != 0 {
		t.Fatalf("binding survives: %d", n)
	}
	if err := b.Heartbeat(); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, b, "SELECT count(*) FROM session_bindings WHERE session_key='A'"); n != 0 {
		t.Fatalf("binding back after heartbeat: %d", n)
	}
}

func TestKeylessOverAnotherOwnersKeyedRow(t *testing.T) {
	a := newTestBus(t)
	keyed(t, a, "repo", "A")
	p2 := openOther(t, a)
	r, err := p2.RegisterWithClient("repo", "", "c", true, false, "", "")
	if err != nil || r.Sender != "repo2" {
		t.Fatal(r, err)
	}
	var k string
	if err := a.db.QueryRow("SELECT session_key FROM sessions WHERE sender='repo'").Scan(&k); err != nil || k != "A" {
		t.Fatal(k, err)
	}
	if s, o, _ := binding(t, a, "A"); s != "repo" || o != a.owner {
		t.Fatal(s, o)
	}
}

func TestClearOnNewKeyWithTwoConversations(t *testing.T) {
	cl := func(o *RegisterOptions) { o.ClearOnNewKey = true }
	b := newTestBus(t)
	keyed(t, b, "repo", "A")
	keyed(t, b, "repo2", "B")
	if r := keyed(t, b, "repo", "C", cl); r.Sender != "repo3" {
		t.Fatal(r)
	}
	if n := countRows(t, b, "SELECT count(*) FROM sessions WHERE session_key IN ('A','B','C')"); n != 3 {
		t.Fatal(n)
	}
	if s, o, _ := binding(t, b, "A"); s != "repo" || o != b.owner {
		t.Fatal("A retired", s, o)
	}
	// One conversation held: the agy CLI case still takes over the row.
	c := newTestBus(t)
	keyed(t, c, "repo", "A")
	if r := keyed(t, c, "repo", "B", cl); r.Sender != "repo" {
		t.Fatal(r)
	}
	if n := countRows(t, c, "SELECT count(*) FROM sessions WHERE instr(sender,'/')=0"); n != 1 {
		t.Fatal(n)
	}
}

func TestHeartbeatSkipsOrphanBindings(t *testing.T) {
	b := newTestBus(t)
	old := b.nowMs() - int64(b.cfg.CursorIdleHours+1)*3_600_000
	mustExec(t, b.sqldb, "INSERT INTO session_bindings(session_key,sender,owner,binding_epoch,updated_at) VALUES('orphan','Gone',?,1,?)", b.owner, old)
	if err := b.Heartbeat(); err != nil {
		t.Fatal(err)
	}
	var at int64
	if err := b.db.QueryRow("SELECT updated_at FROM session_bindings WHERE session_key='orphan'").Scan(&at); err != nil || at != old {
		t.Fatal(at, old, err)
	}
	b.Tick(context.Background())
	if n := countRows(t, b, "SELECT count(*) FROM session_bindings WHERE session_key='orphan'"); n != 0 {
		t.Fatal("orphan binding not pruned")
	}
}

// Issue #68 review: one keyed row beside a keyless one is two conversations.
func TestKeylessRegisterWithKeyedAndKeylessRow(t *testing.T) {
	b := newTestBus(t)
	keyed(t, b, "repo", "A")
	now := b.nowMs()
	mustExec(t, b.sqldb, "INSERT INTO sessions(sender,context,owner,heartbeat,registered_at) VALUES('plain','c',?,?,?)", b.owner, now, now)
	for _, rename := range []bool{false, true} {
		_, err := b.RegisterWithClient("other", "", "c", true, rename, "", "")
		if errCode(err) != "validation" || err == nil || !strings.Contains(err.Error(), "this process holds 2 conversations (plain, repo)") {
			t.Fatalf("rename=%v: %v", rename, err)
		}
	}
	if n := countRows(t, b, "SELECT count(*) FROM sessions WHERE sender IN ('repo','plain')"); n != 2 {
		t.Fatal(n)
	}
	if s, _, _ := binding(t, b, "A"); s != "repo" {
		t.Fatal(s)
	}
}

// Another process's rows do not count (pins owner=?).
func TestKeylessRegisterIgnoresOtherOwnersConversations(t *testing.T) {
	a := newTestBus(t)
	keyed(t, a, "repo", "A")
	keyed(t, a, "repo2", "B")
	p2 := openOther(t, a)
	r, err := p2.RegisterWithClient("fresh", "", "c", true, false, "", "")
	if err != nil || r.Sender != "fresh" {
		t.Fatal(r, err)
	}
	if n := countRows(t, a, "SELECT count(*) FROM sessions WHERE session_key IN ('A','B')"); n != 2 {
		t.Fatal(n)
	}
}

// The binding refresh runs after the restore loop, so a swept row's binding
// is refreshed once the row is restored.
func TestHeartbeatRefreshesBindingOfRestoredRow(t *testing.T) {
	b := newTestBus(t)
	keyed(t, b, "repo", "K1")
	old := b.nowMs() - 2*3_600_000
	mustExec(t, b.sqldb, "UPDATE session_bindings SET updated_at=? WHERE session_key='K1'", old)
	sleepSweep(t, b)
	if err := b.Heartbeat(); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, b, "SELECT count(*) FROM sessions WHERE sender='repo'"); n != 1 {
		t.Fatal("not restored")
	}
	if n := countRows(t, b, "SELECT count(*) FROM session_bindings WHERE session_key='K1' AND updated_at > ?", old+3_600_000); n != 1 {
		t.Fatal("binding not refreshed")
	}
}
