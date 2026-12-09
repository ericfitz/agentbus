package cli

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
)

func TestWaitWakesOnDirectMessageDespiteFilter(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	if _, err := b.Register("Pat", "", "", false); err != nil {
		t.Fatal(err)
	}
	sam := peerBus(t, cfg, "Sam")
	if _, err := sam.Send("Sam", bus.SendInput{Channel: bus.DMChannel("Pat"), Content: "rename landed"}); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := Wait(context.Background(), WaitOptions{Config: cfg, As: "Pat", IdentitySource: SourceAs, Filter: "@Pat", Timeout: 2 * time.Second}, &out); err != nil {
		t.Fatalf("a direct message must wake the waiter despite a non-matching filter: %v", err)
	}
	if strings.Contains(out.String(), "rename landed") {
		t.Fatalf("a direct message's content must not be printed: %q", out.String())
	}
	if !strings.Contains(out.String(), `"channel":"dm/Pat"`) {
		t.Fatalf("channel must still be printed: %q", out.String())
	}
}

// TestWaitWithholdsDirectMessageContentFromJSON reproduces F2: wait's JSON
// output is easy to leave in a shell's scrollback or a background-job log,
// unlike an MCP tool call, so a direct message's content must not be
// printed. Other fields (seq, channel, sender, created_at) are unaffected.
func TestWaitWithholdsDirectMessageContentFromJSON(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	if _, err := b.Register("Pat", "", "", false); err != nil {
		t.Fatal(err)
	}
	sam := peerBus(t, cfg, "Sam")
	if _, err := sam.Send("Sam", bus.SendInput{Channel: bus.DMChannel("Pat"), Subject: "re: rename", Content: "secret payload"}); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := Wait(context.Background(), WaitOptions{Config: cfg, As: "Pat", IdentitySource: SourceAs, Timeout: 2 * time.Second}, &out); err != nil {
		t.Fatal(err)
	}
	var got bus.Message
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("output must still be valid JSON: %v (%q)", err, out.String())
	}
	if got.Content != "" {
		t.Fatalf("content must be withheld, got %q", got.Content)
	}
	if got.Subject != "" {
		t.Fatalf("subject must be withheld, got %q", got.Subject)
	}
	if got.Channel != "dm/Pat" || got.Sender != "Sam" || got.Seq == 0 {
		t.Fatalf("other fields must be unaffected: %+v", got)
	}
}

// TestWaitFilterMatchesSubject reproduces the review finding that -filter
// only matched content: a message whose filter word appears only in its
// subject must still wake the waiter.
func TestWaitFilterMatchesSubject(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	if _, err := b.Register("Pat", "", "", false); err != nil {
		t.Fatal(err)
	}
	sam := peerBus(t, cfg, "Sam")
	if _, err := sam.CreateChannel("Sam", "dev", "ordinary"); err != nil {
		t.Fatal(err)
	}
	if err := b.Subscribe("Pat", "dev", "now"); err != nil {
		t.Fatal(err)
	}
	if _, err := sam.Send("Sam", bus.SendInput{Channel: "dev", Subject: "rename landed", Content: "see the diff"}); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := Wait(context.Background(), WaitOptions{Config: cfg, As: "Pat", IdentitySource: SourceAs, Filter: "rename", Timeout: 2 * time.Second}, &out); err != nil {
		t.Fatalf("a filter word present only in the subject must wake the waiter: %v", err)
	}
}

func TestWaitFilterStillAppliesToOrdinaryChannels(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	if _, err := b.Register("Pat", "", "", false); err != nil {
		t.Fatal(err)
	}
	sam := peerBus(t, cfg, "Sam")
	if _, err := sam.CreateChannel("Sam", "dev", "ordinary"); err != nil {
		t.Fatal(err)
	}
	if err := b.Subscribe("Pat", "dev", "now"); err != nil {
		t.Fatal(err)
	}
	if _, err := sam.Send("Sam", bus.SendInput{Channel: "dev", Content: "rename landed"}); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	err = Wait(context.Background(), WaitOptions{Config: cfg, As: "Pat", IdentitySource: SourceAs, Filter: "@Pat", Timeout: 300 * time.Millisecond}, &out)
	if err != ErrWaitTimeout {
		t.Fatalf("non-matching content on an ordinary channel must still time out: %v", err)
	}
}

func TestWaitWakesOnTagMatchDespiteFilter(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	if _, err := b.Register("Pat", "", "", false); err != nil {
		t.Fatal(err)
	}
	sam := peerBus(t, cfg, "Sam")
	if err := b.SubscribeTags("Pat", []string{"release"}); err != nil {
		t.Fatal(err)
	}
	if _, err := sam.Send("Sam", bus.SendInput{Channel: "general", Content: "cut v2", Tags: []string{"release"}}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := Wait(context.Background(), WaitOptions{Config: cfg, As: "Pat", IdentitySource: SourceAs, Filter: "@Pat", Timeout: 2 * time.Second}, &out); err != nil {
		t.Fatalf("a tag match must wake the waiter: %v", err)
	}
	if !strings.Contains(out.String(), `"matched_tags":["release"]`) {
		t.Fatalf("%q", out.String())
	}
}

// raiseFloor raises min_compatible_schema above any build, as a newer
// binary's migration would.
func raiseFloor(t *testing.T, cfg config.Config) {
	t.Helper()
	dsn, err := bus.SQLiteDSN(cfg.DataDirectory)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	if _, err := raw.Exec("UPDATE meta SET value='9999' WHERE key='min_compatible_schema'"); err != nil {
		t.Fatal(err)
	}
}

func TestWaitReturnsRestart(t *testing.T) {
	fastWatch(t)
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	if _, err := b.Register("Pat", "", "", false); err != nil {
		t.Fatal(err)
	}
	t.Run("Wait", func(t *testing.T) {
		done := startWaitWith(t, WaitOptions{Config: cfg, As: "Pat", IdentitySource: SourceAs, NoHarnessWatch: true}, io.Discard)
		stillRunning(t, done, 50*time.Millisecond)
		raiseFloor(t, cfg)
		if err := result(t, done); !errors.Is(err, ErrWaitRestart) {
			t.Fatalf("Wait = %v, want ErrWaitRestart", err)
		}
	})
	t.Run("Watch", func(t *testing.T) {
		raiseFloor(t, cfg)
		raw := make(chan error, 1)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			raw <- Watch(ctx, WatchOptions{Config: cfg, As: "Pat", IdentitySource: SourceAs, NoHarnessWatch: true}, io.Discard)
		}()
		select {
		case err := <-raw:
			if !errors.Is(err, ErrWaitRestart) {
				t.Fatalf("Watch = %v, want ErrWaitRestart", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Watch did not end")
		}
	})
}

// An outdated binary's watch is refused by Open (user_version above this
// build, floor above it too) and reports the restart, as wait does.
func TestWatchOpenRefusalReturnsRestart(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	raiseFloor(t, cfg)
	dsn, err := bus.SQLiteDSN(cfg.DataDirectory)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("PRAGMA user_version = 9999"); err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()
	for name, run := range map[string]func() error{
		"Watch": func() error {
			return Watch(context.Background(), WatchOptions{Config: cfg, As: "Pat", IdentitySource: SourceAs, NoHarnessWatch: true}, io.Discard)
		},
		"Wait": func() error {
			return Wait(context.Background(), WaitOptions{Config: cfg, As: "Pat", IdentitySource: SourceAs, NoHarnessWatch: true, Timeout: time.Second}, io.Discard)
		},
	} {
		if err := run(); !errors.Is(err, ErrWaitRestart) {
			t.Errorf("%s = %v, want ErrWaitRestart", name, err)
		}
	}
}

// finalWorld leaves a bus in phase final with participant Pat registered, its
// drain and final DMs handed out, so a wait has nothing to deliver.
func finalWorld(t *testing.T) (config.Config, *bus.Bus) {
	t.Helper()
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	b := peerBus(t, cfg, "Pat")
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	if st, err := b.ForceDrain(); err != nil || st.Phase != bus.DrainFinal {
		t.Fatalf("%+v %v", st, err)
	}
	if res, err := b.Receive("Pat", bus.ReceiveInput{}); err != nil || len(res.Messages) == 0 {
		t.Fatalf("%+v %v", res, err)
	}
	return cfg, b
}

func TestWaitAndWatchReturnRestartInFinal(t *testing.T) {
	cfg, _ := finalWorld(t)
	for _, noHarness := range []bool{true, false} {
		t.Run(fmt.Sprintf("Wait/noHarnessWatch=%v", noHarness), func(t *testing.T) {
			var out bytes.Buffer
			err := Wait(context.Background(), WaitOptions{Config: cfg, As: "Pat", IdentitySource: SourceAs, NoHarnessWatch: noHarness, Timeout: 30 * time.Second}, &out)
			if !errors.Is(err, ErrWaitRestart) || out.Len() != 0 {
				t.Fatalf("Wait = %v, out %q", err, out.String())
			}
		})
		t.Run(fmt.Sprintf("Watch/noHarnessWatch=%v", noHarness), func(t *testing.T) {
			var out bytes.Buffer
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			err := Watch(ctx, WatchOptions{Config: cfg, As: "Pat", IdentitySource: SourceAs, NoHarnessWatch: noHarness}, &out)
			if !errors.Is(err, ErrWaitRestart) || out.Len() != 0 {
				t.Fatalf("Watch = %v, out %q", err, out.String())
			}
		})
	}
}
