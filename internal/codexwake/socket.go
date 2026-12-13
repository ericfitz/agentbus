package codexwake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

// socketRel is the daemon's control socket under the Codex home.
var socketRel = filepath.Join("app-server-control", "app-server-control.sock")

// ErrNoSocket means no control socket was found.
var ErrNoSocket = errors.New("no codex app-server control socket")

// Seams for tests.
var (
	socketFindCodex = func(ctx context.Context) (string, error) {
		c, err := FindCodex(ctx)
		if err != nil {
			return "", err
		}
		return c.Path(), nil
	}
	socketRunVersion = runDaemonVersion
	socketTimeout    = 5 * time.Second

	// The fallback runs at most once per process; a result is kept unless the
	// caller's context ended it.
	fallbackMu   sync.Mutex
	fallbackDone bool
	fallbackPath string
	fallbackErr  error
)

// SocketPath is the daemon's control socket: $CODEX_HOME (else ~/.codex)
// /app-server-control/app-server-control.sock when that is a socket;
// otherwise socketPath from `<codex> app-server daemon version`, run at most
// once per process with a 5 s timeout. An error means no socket.
func SocketPath(ctx context.Context) (string, error) {
	if home := codexHome(); home != "" {
		p := filepath.Join(home, socketRel)
		if fi, err := os.Stat(p); err == nil && fi.Mode()&os.ModeSocket != 0 {
			return p, nil
		}
	}
	fallbackMu.Lock()
	defer fallbackMu.Unlock()
	if fallbackDone {
		return fallbackPath, fallbackErr
	}
	p, err := fallbackSocket(ctx)
	if ctx.Err() == nil {
		fallbackDone, fallbackPath, fallbackErr = true, p, err
	}
	return p, err
}

func fallbackSocket(ctx context.Context) (string, error) {
	bin, err := socketFindCodex(ctx)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrNoSocket, err)
	}
	ctx, cancel := context.WithTimeout(ctx, socketTimeout)
	defer cancel()
	out, err := socketRunVersion(ctx, bin)
	if err != nil {
		return "", fmt.Errorf("%w: daemon version: %w", ErrNoSocket, err)
	}
	var v struct {
		SocketPath string `json:"socketPath"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return "", fmt.Errorf("%w: parse daemon version: %w", ErrNoSocket, err)
	}
	if v.SocketPath == "" || !filepath.IsAbs(v.SocketPath) {
		return "", fmt.Errorf("%w: daemon version has no absolute socketPath", ErrNoSocket)
	}
	fi, err := os.Stat(v.SocketPath)
	if err != nil || fi.Mode()&os.ModeSocket == 0 {
		return "", fmt.Errorf("%w: %s is not a socket", ErrNoSocket, filepath.Base(v.SocketPath))
	}
	return v.SocketPath, nil
}

// runDaemonVersion runs `<bin> app-server daemon version` with no shell, no
// stdin and captured output.
func runDaemonVersion(ctx context.Context, bin string) ([]byte, error) {
	out := &cappedBuffer{limit: probeCap}
	cmd := exec.CommandContext(ctx, bin, "app-server", "daemon", "version")
	cmd.Stdout = out
	cmd.Stderr = &cappedBuffer{limit: resultCap}
	cmd.WaitDelay = waitDelay
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	return []byte(out.String()), nil
}
