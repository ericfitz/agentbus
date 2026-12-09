package bus

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/ericfitz/agentbus/internal/procs"
)

// guardFixture is a bus whose Pat session was registered from harness h1, and
// a second bus that sends to Pat.
func guardFixture(t *testing.T) (b, sam *Bus, h1, h2 procs.Ref) {
	t.Helper()
	b = newTestBus(t)
	h1, h2 = procs.Ref{Pid: 100, Start: 1}, procs.Ref{Pid: 200, Start: 2}
	b.SetHarness(h1)
	if _, err := b.Register("Pat", "", "", false); err != nil {
		t.Fatal(err)
	}
	var err error
	sam, err = openSynced(b.cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sam.Close() })
	if _, err := sam.Register("Sam", "", "", false); err != nil {
		t.Fatal(err)
	}
	return b, sam, h1, h2
}

func dropRow(t *testing.T, b *Bus, name string) {
	t.Helper()
	if _, err := b.db.Exec("DELETE FROM sessions WHERE sender=?", name); err != nil {
		t.Fatal(err)
	}
}

func dm(t *testing.T, sam *Bus, to string) {
	t.Helper()
	if _, err := sam.Send("Sam", SendInput{Channel: DMChannel(to), Content: "hi"}); err != nil {
		t.Fatal(err)
	}
}

func TestGuardWaits(t *testing.T) {
	old := WaitPollInterval
	WaitPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { WaitPollInterval = old })

	t.Run("unguarded is silent", func(t *testing.T) {
		b, _, _, _ := guardFixture(t)
		dropRow(t, b, "Pat")
		if m, err := b.guardPoll("Pat"); m || err != nil {
			t.Fatalf("guardPoll = %v, %v", m, err)
		}
		if err := b.guardMiss(true); err != nil {
			t.Fatal(err)
		}
		if err := b.guardMiss(true); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("two consecutive misses", func(t *testing.T) {
		b, _, h1, _ := guardFixture(t)
		b.GuardWaits(h1)
		dropRow(t, b, "Pat")
		missing, err := b.guardPoll("Pat")
		if !missing || err != nil {
			t.Fatalf("guardPoll = %v, %v", missing, err)
		}
		if err := b.guardMiss(missing); err != nil {
			t.Fatalf("first miss = %v", err)
		}
		if err := b.guardMiss(true); !errors.Is(err, ErrSessionMissing) {
			t.Fatalf("second miss = %v", err)
		}
	})
	t.Run("miss hit miss keeps waiting", func(t *testing.T) {
		b, _, h1, _ := guardFixture(t)
		b.GuardWaits(h1)
		for i, miss := range []bool{true, false, true} {
			if err := b.guardMiss(miss); err != nil {
				t.Fatalf("step %d = %v", i, err)
			}
		}
	})
	t.Run("a failed lookup resets the count", func(t *testing.T) {
		// Force SessionHarness to fail by closing a scratch bus's handle.
		bad := newTestBus(t)
		bad.GuardWaits(procs.Ref{Pid: 100, Start: 1})
		if err := bad.guardMiss(true); err != nil {
			t.Fatal(err)
		}
		_ = bad.db.Close()
		if m, err := bad.guardPoll("Pat"); m || err != nil {
			t.Fatalf("failed lookup: guardPoll = %v, %v", m, err)
		}
		if err := bad.guardMiss(true); err != nil {
			t.Fatalf("the failed lookup must have reset the count, got %v", err)
		}
	})
	t.Run("a stale heartbeat is a miss", func(t *testing.T) {
		b, _, h1, _ := guardFixture(t)
		b.GuardWaits(h1)
		if _, err := b.db.Exec("UPDATE sessions SET heartbeat=heartbeat-60000 WHERE sender='Pat'"); err != nil {
			t.Fatal(err)
		}
		if m, err := b.guardPoll("Pat"); !m || err != nil {
			t.Fatalf("guardPoll = %v, %v", m, err)
		}
	})
	t.Run("harness comparison", func(t *testing.T) {
		b, _, h1, h2 := guardFixture(t)
		b.GuardWaits(h1)
		if m, err := b.guardPoll("Pat"); m || err != nil {
			t.Fatalf("equal harnesses: %v, %v", m, err)
		}
		b.GuardWaits(procs.Ref{}) // zero guard harness
		if m, err := b.guardPoll("Pat"); m || err != nil {
			t.Fatalf("zero guard harness: %v, %v", m, err)
		}
		b.GuardWaits(h2)
		if _, err := b.guardPoll("Pat"); !errors.Is(err, ErrHarnessMismatch) {
			t.Fatalf("different known harnesses = %v", err)
		}
		if _, err := b.db.Exec("UPDATE sessions SET harness_pid=0, harness_start=0 WHERE sender='Pat'"); err != nil {
			t.Fatal(err)
		}
		if m, err := b.guardPoll("Pat"); m || err != nil {
			t.Fatalf("zero row harness: %v, %v", m, err)
		}
	})

	wait := func(b *Bus, as string, abovePath bool, match func(Message) bool) ([]Message, error) {
		if abovePath {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			msgs, _, err := b.WaitAbove(ctx, as, nil, false, match, 0)
			return msgs, err
		}
		return b.Wait(context.Background(), as, nil, false, match, 2*time.Second)
	}
	for _, above := range []bool{false, true} {
		name := map[bool]string{false: "Wait", true: "WaitAbove"}[above]
		t.Run(name+" no row guarded", func(t *testing.T) {
			b, _, h1, _ := guardFixture(t)
			b.GuardWaits(h1)
			dropRow(t, b, "Pat")
			if _, err := wait(b, "Pat", above, nil); !errors.Is(err, ErrSessionMissing) {
				t.Fatalf("err = %v", err)
			}
		})
		t.Run(name+" no row guarded with a message pending", func(t *testing.T) {
			b, sam, h1, _ := guardFixture(t)
			b.GuardWaits(h1)
			dm(t, sam, "Pat")
			dropRow(t, b, "Pat")
			msgs, err := wait(b, "Pat", above, nil)
			if err != nil || len(msgs) != 1 {
				t.Fatalf("msgs = %v, err = %v", msgs, err)
			}
		})
		t.Run(name+" row taken by another harness", func(t *testing.T) {
			b, sam, _, h2 := guardFixture(t)
			b.GuardWaits(h2)
			dm(t, sam, "Pat")
			msgs, err := wait(b, "Pat", above, nil)
			if !errors.Is(err, ErrHarnessMismatch) || len(msgs) != 0 {
				t.Fatalf("msgs = %v, err = %v", msgs, err)
			}
		})
	}
	t.Run("Wait unguarded no row times out quietly", func(t *testing.T) {
		b, _, _, _ := guardFixture(t)
		dropRow(t, b, "Pat")
		msgs, err := b.Wait(context.Background(), "Pat", nil, false, nil, 50*time.Millisecond)
		if msgs != nil || err != nil {
			t.Fatalf("msgs = %v, err = %v", msgs, err)
		}
	})
	t.Run("WaitAbove all-rejected does not count two misses without a poll", func(t *testing.T) {
		WaitPollInterval = 150 * time.Millisecond
		t.Cleanup(func() { WaitPollInterval = 5 * time.Millisecond })
		b, sam, h1, _ := guardFixture(t)
		b.GuardWaits(h1)
		dm(t, sam, "Pat")
		dropRow(t, b, "Pat")
		start := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _, err := b.WaitAbove(ctx, "Pat", nil, false, func(Message) bool { return false }, 0)
		if !errors.Is(err, ErrSessionMissing) {
			t.Fatalf("err = %v", err)
		}
		if d := time.Since(start); d < 150*time.Millisecond {
			t.Fatalf("ended after %v, before one WaitPollInterval", d)
		}
	})
}

// A guarded wait whose row belongs to another known harness gets
// ErrHarnessMismatch, which is not ErrSessionTaken (the caller prints a line
// for one and stays silent for the other); a re-register from the wait's own
// harness never ends the wait.
func TestWaitHarnessMismatch(t *testing.T) {
	for _, above := range []bool{false, true} {
		b, _, h1, h2 := guardFixture(t)
		b.GuardWaits(h2)
		var err error
		if above {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_, _, err = b.WaitAbove(ctx, "Pat", nil, false, nil, 0)
			cancel()
		} else {
			_, err = b.Wait(context.Background(), "Pat", nil, false, nil, 2*time.Second)
		}
		if !errors.Is(err, ErrHarnessMismatch) || errors.Is(err, ErrSessionTaken) {
			t.Errorf("above=%v: err = %v, want ErrHarnessMismatch only", above, err)
		}
		b.GuardWaits(h1)
		if _, err := b.guardPoll("Pat"); err != nil {
			t.Errorf("above=%v: same harness: err = %v", above, err)
		}
	}
}
