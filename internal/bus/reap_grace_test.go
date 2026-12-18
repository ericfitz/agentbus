package bus

import (
	"context"
	"strings"
	"testing"
	"time"
)

// setClockMs pins the bus clock to a fixed millisecond instant.
func setClockMs(b *Bus, ms int64) { b.Now = func() time.Time { return time.UnixMilli(ms) } }

func channelExists(t *testing.T, b *Bus, name string) bool {
	t.Helper()
	return countRows(t, b, "SELECT count(*) FROM channels WHERE name=?", name) == 1
}

// A channel created a moment ago survives the tick, so the creator's next
// call (a send here) finds it (#97).
func TestTickKeepsJustCreatedChannel(t *testing.T) {
	b := newTestBus(t)
	sam := reg(t, b, "Sam")
	if _, err := b.CreateChannel(sam, "dev", "ordinary"); err != nil {
		t.Fatal(err)
	}
	b.Tick(context.Background())
	if !channelExists(t, b, "dev") {
		t.Fatal("tick reaped a channel created moments ago")
	}
	if _, err := b.Send(sam, SendInput{Channel: "dev", Content: "hello"}); err != nil {
		t.Fatalf("send to the just-created channel: %v", err)
	}
}

// The grace is half-open: at creation + grace - 1 ms the channel is kept, at
// creation + grace + 1 ms it is reaped. A task list gets the same grace.
func TestReapEmptyChannelsGraceBoundary(t *testing.T) {
	for _, name := range []string{"dev", "tasks/x"} {
		for _, tc := range []struct {
			name   string
			offset time.Duration
			want   bool
		}{
			{"just inside the grace", emptyChannelGrace - time.Millisecond, true},
			{"exactly at the grace", emptyChannelGrace, true},
			{"just past the grace", emptyChannelGrace + time.Millisecond, false},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				b := newTestBus(t)
				sam := reg(t, b, "Sam")
				kind := "ordinary"
				if strings.HasPrefix(name, "tasks/") {
					kind = "memory"
				}
				if _, err := b.CreateChannel(sam, name, kind); err != nil {
					t.Fatal(err)
				}
				var created int64
				if err := b.db.QueryRow("SELECT created_at FROM channels WHERE name=?", name).Scan(&created); err != nil {
					t.Fatal(err)
				}
				setClockMs(b, created+tc.offset.Milliseconds())
				if err := b.reapEmptyChannels(); err != nil {
					t.Fatal(err)
				}
				if got := channelExists(t, b, name); got != tc.want {
					t.Fatalf("exists=%v after %v, want %v", got, tc.offset, tc.want)
				}
			})
		}
	}
}

// Past the grace, a channel with a message, a default channel and a dm/
// inbox are still never reaped.
func TestReapEmptyChannelsOldNonEmptyKept(t *testing.T) {
	b := newTestBus(t)
	sam := reg(t, b, "Sam")
	if _, err := b.CreateChannel(sam, "full", "ordinary"); err != nil {
		t.Fatal(err)
	}
	fill(t, b, sam, "full", 1, 10)
	setClockMs(b, time.Now().Add(10*emptyChannelGrace).UnixMilli())
	if err := b.reapEmptyChannels(); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"full", "general", "memory", DMChannel(sam)} {
		if !channelExists(t, b, n) {
			t.Fatalf("channel %s reaped", n)
		}
	}
}

// The log line names exactly the channels the reap deleted, and a reap that
// deletes nothing logs nothing.
func TestReapEmptyChannelsLogsReapedNames(t *testing.T) {
	b, logs := newLoggedBus(t)
	sam := reg(t, b, "Sam")
	for _, n := range []string{"old a", "old,b", "kept"} {
		if _, err := b.CreateChannel(sam, n, "ordinary"); err != nil {
			t.Fatal(err)
		}
	}
	fill(t, b, sam, "kept", 1, 10)
	if err := b.reapEmptyChannels(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logs.String(), "empty channels reaped") {
		t.Fatalf("logged although nothing was reaped: %s", logs)
	}
	setClockMs(b, time.Now().Add(2*emptyChannelGrace).UnixMilli())
	if err := b.reapEmptyChannels(); err != nil {
		t.Fatal(err)
	}
	out := logs.String()
	if strings.Count(out, "empty channels reaped") != 1 || !strings.Contains(out, "count=2") ||
		!strings.Contains(out, `\"old a\" \"old,b\"`) || strings.Contains(out, "kept") {
		t.Fatalf("log line does not name exactly the reaped channels: %s", out)
	}
}

// A channel whose messages retention removed is kept, and so is its offline
// subscriber's subscription: only a never-used channel is reaped (#103).
func TestTickKeepsChannelEmptiedByRetention(t *testing.T) {
	b := newTestBus(t)
	sam := reg(t, b, "Sam")
	if _, err := b.CreateChannel(sam, "quiet", "ordinary"); err != nil {
		t.Fatal(err)
	}
	if err := b.Subscribe(sam, "quiet", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Send(sam, SendInput{Channel: "quiet", Content: "once"}); err != nil {
		t.Fatal(err)
	}
	retention := time.Duration(b.cfg.MessageRetentionHours) * time.Hour
	setClockMs(b, time.Now().Add(retention+emptyChannelGrace+time.Hour).UnixMilli())
	b.Tick(context.Background())
	if n := countRows(t, b, "SELECT count(*) FROM messages WHERE channel='quiet'"); n != 0 {
		t.Fatalf("retention left %d messages; the test does not exercise an emptied channel", n)
	}
	if !channelExists(t, b, "quiet") {
		t.Fatal("tick reaped a channel that retention had emptied")
	}
	if n := countRows(t, b, "SELECT count(*) FROM subscriptions WHERE sender=? AND channel='quiet'", sam); n != 1 {
		t.Fatalf("subscription rows to quiet=%d, want 1", n)
	}
}
