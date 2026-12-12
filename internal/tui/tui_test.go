package tui

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func TestRunRejectsBadNameBeforeStartingTheProgram(t *testing.T) {
	cfg := testConfig(t)
	var stderr bytes.Buffer
	err := Run(cfg, "bad/name", &stderr)
	if err == nil || !strings.Contains(err.Error(), "name") {
		t.Fatalf("want a name validation error, got %v", err)
	}
}

// afterRunFixture records reexecFn calls and the log output.
func afterRunFixture() (log *slog.Logger, logs *bytes.Buffer, calls *[]string, fn func(string, []string, []string) error) {
	logs = &bytes.Buffer{}
	log = slog.New(slog.NewTextHandler(logs, nil))
	calls = &[]string{}
	fn = func(path string, _, _ []string) error {
		*calls = append(*calls, path)
		return nil
	}
	return
}

func TestAfterRunRestartsDespiteCloseError(t *testing.T) {
	log, logs, calls, fn := afterRunFixture()
	final := Model{reexec: "/x"}
	if err := afterRun(final, nil, errors.New("close boom"), log, fn); err != nil {
		t.Fatalf("afterRun = %v, want nil after a successful restart call", err)
	}
	if len(*calls) != 1 || (*calls)[0] != "/x" {
		t.Fatalf("reexec calls = %v, want [/x]", *calls)
	}
	if out := logs.String(); !strings.Contains(out, "level=WARN") || !strings.Contains(out, "close boom") {
		t.Fatalf("close error not logged at Warn: %q", out)
	}
}

func TestAfterRunReturnsCloseErrorWithoutRestart(t *testing.T) {
	log, _, calls, fn := afterRunFixture()
	want := errors.New("close boom")
	if err := afterRun(Model{}, nil, want, log, fn); !errors.Is(err, want) {
		t.Fatalf("afterRun = %v, want the close error", err)
	}
	if len(*calls) != 0 {
		t.Fatalf("reexec called without a restart request: %v", *calls)
	}
}

func TestAfterRunRunErrorWins(t *testing.T) {
	log, _, calls, fn := afterRunFixture()
	want := errors.New("run boom")
	if err := afterRun(Model{reexec: "/x"}, want, errors.New("close boom"), log, fn); !errors.Is(err, want) {
		t.Fatalf("afterRun = %v, want the run error", err)
	}
	if len(*calls) != 0 {
		t.Fatalf("reexec called after a run error: %v", *calls)
	}
}

func TestAfterRunReexecFailureIsReported(t *testing.T) {
	log, _, _, _ := afterRunFixture()
	boom := errors.New("exec boom")
	err := afterRun(Model{reexec: "/x"}, nil, nil, log, func(string, []string, []string) error { return boom })
	if !errors.Is(err, boom) || !strings.Contains(err.Error(), "agentbus tui again") {
		t.Fatalf("afterRun = %v", err)
	}
}

// TestAfterRunLogsCloseErrorWhenRestartSucceeds: the close error is logged
// even when the restart call returns nil.
func TestAfterRunLogsCloseErrorWhenRestartSucceeds(t *testing.T) {
	log, logs, calls, fn := afterRunFixture()
	if err := afterRun(Model{reexec: "/x"}, nil, errors.New("close boom"), log, fn); err != nil {
		t.Fatalf("afterRun = %v, want nil", err)
	}
	if len(*calls) != 1 {
		t.Fatalf("reexec calls = %v, want one", *calls)
	}
	if out := logs.String(); !strings.Contains(out, "closing the bus failed") {
		t.Fatalf("log = %q, want \"closing the bus failed\"", out)
	}
}
