package bus

import (
	"context"
	"strings"
	"testing"
	"time"
)

func countRows(t *testing.T, b *Bus, q string, args ...any) int {
	t.Helper()
	var n int
	if err := b.db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestDeleteChannelRefusals(t *testing.T) {
	b := newTestBus(t)
	sam := reg(t, b, "Sam")
	_, _ = b.CreateChannel(sam, "dev", "ordinary")
	if err := b.Subscribe(sam, "dev", "now"); err != nil {
		t.Fatal(err)
	}
	cases := []struct{ name, channel, except, want string }{
		{"default general", "general", "", "default channel"},
		{"default memory", "memory", "", "default channel"},
		{"missing", "nope", "", "not_found"},
		{"live subscriber", "dev", "", "active subscriber"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := b.DeleteChannel(c.channel, c.except)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want message containing %q", err, c.want)
			}
		})
	}
	if _, err := b.DeleteChannel("dev", ""); !strings.Contains(err.Error(), sam) {
		t.Fatalf("error should name the blocking sender: %v", err)
	}
}

func TestDeleteChannelDropsEverything(t *testing.T) {
	b := newTestBus(t)
	sam := reg(t, b, "Sam")
	_, _ = b.CreateChannel(sam, "mem", "memory")
	leftoverMemorySub(t, b, sam, "mem") // Subscribe refuses memories (ADR 0025)
	fill(t, b, sam, "mem", 3, 10)
	// The excepted sender's own subscription does not block.
	got, err := b.DeleteChannel("mem", sam)
	if err != nil {
		t.Fatal(err)
	}
	if got.Messages != 3 || got.Kind != "memory" {
		t.Fatalf("got %+v", got)
	}
	for _, q := range []string{
		"SELECT count(*) FROM channels WHERE name='mem'",
		"SELECT count(*) FROM messages WHERE channel='mem'",
		"SELECT count(*) FROM subscriptions WHERE channel='mem'",
		"SELECT count(*) FROM messages_fts WHERE messages_fts MATCH 'xxxxxxxxxx'",
	} {
		if n := countRows(t, b, q); n != 0 {
			t.Fatalf("%s = %d", q, n)
		}
	}
}

func TestDeleteChannelIgnoresStaleSubscribers(t *testing.T) {
	b := newTestBus(t)
	sam := reg(t, b, "Sam")
	_, _ = b.CreateChannel(sam, "dev", "ordinary")
	if err := b.Subscribe(sam, "dev", "now"); err != nil {
		t.Fatal(err)
	}
	b.Now = func() time.Time { return time.Now().Add(time.Minute) }
	if _, err := b.DeleteChannel("dev", ""); err != nil {
		t.Fatalf("stale subscriber should not block: %v", err)
	}
}

func TestTickReapsEmptyUnsubscribedChannels(t *testing.T) {
	b := newTestBus(t)
	sam := reg(t, b, "Sam")
	_, _ = b.CreateChannel(sam, "empty", "ordinary")
	_, _ = b.CreateChannel(sam, "subscribed", "ordinary")
	_, _ = b.CreateChannel(sam, "full", "memory")
	if err := b.Subscribe(sam, "subscribed", "now"); err != nil {
		t.Fatal(err)
	}
	fill(t, b, sam, "full", 1, 10)
	// Inside the grace nothing is reaped, the empty channel included (#97).
	b.Tick(context.Background())
	if n := countRows(t, b, "SELECT count(*) FROM channels WHERE name='empty'"); n != 1 {
		t.Fatal("empty channel reaped inside the grace")
	}
	// Past the grace, with Sam still alive, the empty one goes.
	pastGrace := time.Now().Add(2 * emptyChannelGrace)
	b.Now = func() time.Time { return pastGrace }
	if err := b.Heartbeat(); err != nil {
		t.Fatal(err)
	}
	b.Tick(context.Background())
	for name, want := range map[string]int{"empty": 0, "subscribed": 1, "full": 1, "general": 1, "memory": 1} {
		if n := countRows(t, b, "SELECT count(*) FROM channels WHERE name=?", name); n != want {
			t.Fatalf("channel %s: exists=%d want %d", name, n, want)
		}
	}
	// A channel whose only subscriber went stale is reaped once the
	// session expires, even though its subscription row lingers.
	b.Now = func() time.Time { return pastGrace.Add(time.Minute) }
	b.Tick(context.Background())
	if n := countRows(t, b, "SELECT count(*) FROM channels WHERE name='subscribed'"); n != 0 {
		t.Fatal("stale-subscribed empty channel not reaped")
	}
	// Its subscription rows go with it: a lingering row would make the
	// subscriber's next receive fail on the channel lookup.
	if n := countRows(t, b, "SELECT count(*) FROM subscriptions WHERE channel='subscribed'"); n != 0 {
		t.Fatalf("reaped channel left %d subscription rows", n)
	}
}

// A subscription orphaned by a channel row vanishing underneath it (the
// pre-1.0.1 reaper did this) must not fail receive; receive drops it.
func TestReceiveDropsOrphanedSubscription(t *testing.T) {
	b := newTestBus(t)
	sam := reg(t, b, "Sam")
	_, _ = b.CreateChannel(sam, "gone", "ordinary")
	if err := b.Subscribe(sam, "gone", "now"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.Exec("DELETE FROM channels WHERE name='gone'"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Receive(sam, ReceiveInput{}); err != nil {
		t.Fatalf("receive with orphaned subscription: %v", err)
	}
	if n := countRows(t, b, "SELECT count(*) FROM subscriptions WHERE sender=? AND channel='gone'", sam); n != 0 {
		t.Fatalf("orphaned subscription still present (%d rows)", n)
	}
}

// TestDeleteChannelDropsMemoryAccess (#58 item 3): deleting a memory channel
// removes its memories' memory_access rows, pruned or not, and only those.
func TestDeleteChannelDropsMemoryAccess(t *testing.T) {
	b, sam, _ := memBus(t)
	if _, err := b.CreateChannel(sam, "keep", "memory"); err != nil {
		t.Fatal(err)
	}
	remember(t, b, sam, "live on mem")
	pruned := remember(t, b, sam, "pruned on mem")
	pruneRaw(t, b, pruned, "noise")
	if _, err := b.Send(sam, SendInput{Channel: "keep", Content: "kept memory"}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.DeleteChannel("mem", ""); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, b, "SELECT count(*) FROM memory_access"); n != 1 {
		t.Fatalf("memory_access rows = %d, want 1 (the keep row)", n)
	}
}
