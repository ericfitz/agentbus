package tui

import (
	"context"
	"strings"
	"testing"
	"time"
)

const gaveUpText = "gave up waiting for the agentbus database"

func TestCreateChannelFailureToast(t *testing.T) {
	f := newFixture(t)
	f.key("esc")
	f.key("c")
	for _, r := range "ops bogus" {
		f.key(string(r))
	}
	f.key("enter")
	if !strings.HasPrefix(f.m.toast, "create ops: ") {
		t.Fatalf("toast = %q", f.m.toast)
	}
}

// The subscribe deadline starts after c.mu is held, so time spent waiting for
// the lock does not eat the bus call's budget; an already-subscribed channel
// makes no bus call and so creates no deadline.
func TestSubscribeStartsDeadlineUnderLock(t *testing.T) {
	f := newFixture(t)
	var held []bool
	old := newActionContext
	newActionContext = func(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
		if f.c.mu.TryLock() {
			f.c.mu.Unlock()
			held = append(held, false)
		} else {
			held = append(held, true)
		}
		return old(parent, d)
	}
	t.Cleanup(func() { newActionContext = old })
	f.c.forget("dev")
	if err := f.c.subscribe(*f.m.selected(), "now"); err != nil {
		t.Fatal(err)
	}
	if len(held) != 1 || !held[0] {
		t.Fatalf("deadline created with c.mu held = %v, want [true]", held)
	}
	held = nil
	if err := f.c.subscribe(*f.m.selected(), "now"); err != nil {
		t.Fatal(err)
	}
	if len(held) != 0 {
		t.Fatalf("an already-subscribed channel created %d deadlines", len(held))
	}
}

// spendActionDeadline makes every action deadline already spent when its view
// is made, so each key-driven bus call gives up at once without a held lock
// (a held lock cannot fail a read).
func spendActionDeadline(t *testing.T) {
	t.Helper()
	old := actionWait
	actionWait = -time.Millisecond
	t.Cleanup(func() { actionWait = old })
}

func subscriptionRows(t *testing.T, f *fixture, ch string) int {
	t.Helper()
	var n int
	if err := rawDB(t, f.c.cfg).QueryRow("SELECT COUNT(*) FROM subscriptions WHERE sender=? AND channel=?", f.c.as, ch).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Every key-driven bus call runs under the action deadline: with it spent, the
// toast says the bus gave up and the second bus f.ab sees nothing changed.
func TestActionSitesUseTheActionDeadline(t *testing.T) {
	var taskID, memID int64 // set by a row's setup, read by its check
	for _, tc := range []struct {
		name  string
		fresh func(*testing.T) *fixture // nil: newFixture
		setup func(*testing.T, *fixture)
		act   func(*fixture)
		check func(*testing.T, *fixture)
	}{
		{"subscribe", nil, func(t *testing.T, f *fixture) {
			f.key("esc")
			f.moveTo(t, "dev")
			f.key("s") // unsubscribe on a live deadline
			if subscriptionRows(t, f, "dev") != 0 {
				t.Fatal("setup: still subscribed")
			}
		}, func(f *fixture) { f.key("s") }, func(t *testing.T, f *fixture) {
			if subscriptionRows(t, f, "dev") != 0 || f.c.isSubscribed("dev") {
				t.Fatal("dev subscribed despite the give-up")
			}
		}},
		{"unsubscribe", nil, func(t *testing.T, f *fixture) {
			f.key("esc")
			f.moveTo(t, "dev")
		}, func(f *fixture) { f.key("s") }, func(t *testing.T, f *fixture) {
			if subscriptionRows(t, f, "dev") != 1 || !f.c.isSubscribed("dev") {
				t.Fatal("dev unsubscribed despite the give-up")
			}
		}},
		{"create channel", nil, func(t *testing.T, f *fixture) { f.key("esc") }, func(f *fixture) {
			f.key("c")
			for _, r := range "ops" {
				f.key(string(r))
			}
			f.key("enter")
		}, func(t *testing.T, f *fixture) {
			chans, err := f.ab.ListChannels(f.sam)
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range chans {
				if c.Name == "ops" {
					t.Fatal("ops created despite the give-up")
				}
			}
		}},
		{"subscribe tags", nil, func(t *testing.T, f *fixture) { f.key("esc") }, func(f *fixture) {
			f.key("t")
			for _, r := range "docs" {
				f.key(string(r))
			}
			f.key("enter")
		}, func(t *testing.T, f *fixture) {
			if sets, err := f.c.b.TagSubscriptions(f.c.as); err != nil || len(sets) != 0 {
				t.Fatalf("tag sets = %v, %v", sets, err)
			}
		}},
		{"unsubscribe tags", nil, func(t *testing.T, f *fixture) {
			f.followTags(t, []string{"docs"})
			f.selectTagPane(t, tagPanePrefix+"docs")
		}, func(f *fixture) { f.key("s") }, func(t *testing.T, f *fixture) {
			if sets, err := f.c.b.TagSubscriptions(f.c.as); err != nil || len(sets) != 1 {
				t.Fatalf("tag sets = %v, %v", sets, err)
			}
		}},
		{"task get", nil, func(t *testing.T, f *fixture) { f.openTasks(t, "a") }, func(f *fixture) { f.key(" ") }, func(t *testing.T, f *fixture) {
			if f.m.draft.id != 0 {
				t.Fatalf("draft started despite the give-up: %+v", f.m.draft)
			}
		}},
		{"task write", nil, func(t *testing.T, f *fixture) { taskID = f.openTasks(t, "a")[0].ID }, func(f *fixture) { f.key("t") }, func(t *testing.T, f *fixture) {
			tk, err := f.ab.TaskGet(f.sam, taskID)
			if err != nil || tk.Owner != "" {
				t.Fatalf("task = %+v, %v", tk, err)
			}
		}},
		{"memory action", func(t *testing.T) *fixture {
			f, id := onMemory(t)
			memID = id
			return f
		}, func(t *testing.T, f *fixture) { f.key("x") }, func(f *fixture) { f.key("y") }, func(t *testing.T, f *fixture) {
			if _, err := f.ab.GetMemory(f.sam, memID); err != nil {
				t.Fatalf("memory deleted despite the give-up: %v", err)
			}
		}},
		{"drain", nil, func(t *testing.T, f *fixture) { f.key("esc"); f.key("U") }, func(f *fixture) { f.key("y") }, func(t *testing.T, f *fixture) {
			if st, err := f.ab.DrainStatus(); err != nil || st.Phase != "none" {
				t.Fatalf("drain = %+v, %v", st, err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fresh := tc.fresh
			if fresh == nil {
				fresh = newFixture
			}
			f := fresh(t)
			tc.setup(t, f)
			spendActionDeadline(t)
			tc.act(f)
			if !strings.Contains(f.m.toast, gaveUpText) {
				t.Fatalf("toast = %q, want it to contain %q", f.m.toast, gaveUpText)
			}
			tc.check(t, f)
		})
	}
}

// The subscribe after a successful CreateChannel takes its own action
// deadline: with only that one spent, the channel exists, the toast says the
// bus gave up, and nothing is subscribed.
func TestCreateChannelSubscribeGivesUpOnItsOwnDeadline(t *testing.T) {
	f := newFixture(t)
	f.key("esc")
	f.key("c")
	for _, r := range "ops" {
		f.key(string(r))
	}
	old := newActionContext
	calls := 0
	newActionContext = func(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
		calls++
		if calls > 1 { // the subscribe's view; the first is CreateChannel's
			d = -time.Millisecond
		}
		return old(parent, d)
	}
	t.Cleanup(func() { newActionContext = old })
	f.key("enter")
	if calls != 2 {
		t.Fatalf("action deadlines made = %d, want 2 (create, then subscribe)", calls)
	}
	if !strings.Contains(f.m.toast, gaveUpText) {
		t.Fatalf("toast = %q, want it to contain %q", f.m.toast, gaveUpText)
	}
	chans, err := f.ab.ListChannels(f.sam)
	if err != nil {
		t.Fatal(err)
	}
	var made bool
	for _, c := range chans {
		made = made || c.Name == "ops"
	}
	if !made {
		t.Fatal("ops was not created")
	}
	if n := subscriptionRows(t, f, "ops"); n != 0 {
		t.Fatalf("ops has %d subscription rows despite the give-up", n)
	}
}
