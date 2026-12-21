package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
)

func TestNotifyHookSetsPromptStatus(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cwd := t.TempDir() // no .git: identity is the directory's basename
	me := filepath.Base(cwd)
	b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	if _, err := b.Register(me, "", "", false); err != nil {
		t.Fatal(err)
	}
	if _, err := b.SetStatus(me, "implementing", "writing tests", ""); err != nil {
		t.Fatal(err)
	}
	run := func(cwd, typ string) {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"cwd": cwd, "notification_type": typ})
		var warn bytes.Buffer
		NotifyHook(cfg, bytes.NewReader(body), &warn)
		if warn.Len() != 0 {
			t.Fatalf("warn = %q, want empty", warn.String())
		}
	}
	latest := func() bus.AgentStatus {
		t.Helper()
		s, err := b.LatestStatus(me)
		if err != nil || s == nil {
			t.Fatalf("LatestStatus: %v, %v", s, err)
		}
		return *s
	}

	run(cwd, "permission_prompt")
	if s := latest(); s.Tag != "needs-human" || s.Text != "waiting on a permission prompt" {
		t.Fatalf("permission_prompt: %+v", s)
	}
	if _, err := b.ClearPromptStatus(me); err != nil {
		t.Fatal(err)
	}
	run(cwd, "elicitation_dialog")
	if s := latest(); s.Tag != "needs-human" || s.Text != "waiting on an input dialog" {
		t.Fatalf("elicitation_dialog: %+v", s)
	}
	if _, err := b.ClearPromptStatus(me); err != nil {
		t.Fatal(err)
	}
	run(cwd, "idle_prompt")
	if s := latest(); s.Tag != "implementing" {
		t.Fatalf("idle_prompt changed the status: %+v", s)
	}

	other := t.TempDir()
	run(other, "permission_prompt")
	if h, _, err := b.StatusHistory(filepath.Base(other)); err != nil || len(h) != 0 {
		t.Fatalf("unregistered cwd: history %v, err %v", h, err)
	}
}

// After Esc at a permission prompt no Stop hook runs; the user's next prompt
// (UserPromptSubmit, the unpark hook) ends the auto status. #109
func TestUnparkHookClearsPromptStatus(t *testing.T) {
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cwd := t.TempDir()
	me := filepath.Base(cwd)
	b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	if _, err := b.Register(me, "", "", false); err != nil {
		t.Fatal(err)
	}
	if _, err := b.SetStatus(me, "implementing", "writing tests", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := b.SetPromptStatus(me, "permission_prompt"); err != nil {
		t.Fatal(err)
	}
	UnparkHook(cfg, "", HookInput{Cwd: cwd, Prompt: "go on"}, cwd, io.Discard)
	if s, err := b.LatestStatus(me); err != nil || s == nil || s.Tag != "implementing" {
		t.Fatalf("latest = %+v, %v; want implementing restored", s, err)
	}
}
