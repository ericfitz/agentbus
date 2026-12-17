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
	"syscall"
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
	socketNow        = time.Now

	// A fallback success is kept for the life of the process; a failure for
	// fallbackErrTTL. A call whose context ended is never kept.
	fallbackMu   sync.Mutex
	fallbackDone bool
	fallbackPath string
	fallbackErr  error
	fallbackAt   time.Time // when the call that produced the result started
)

// fallbackErrTTL is how long a failed fallback is reused. The waker re-probes
// 60 s after the start of the probe that failed; a lifetime counted from the
// start of the failing call and shorter than that leaves 10 s of slack, so
// every second re-probe runs the command again.
const fallbackErrTTL = 50 * time.Second

// dialable reports whether a Unix socket address of p fits the OS limit
// (103 bytes on macOS, 107 on Linux).
func dialable(p string) bool { return len(p) < len(syscall.RawSockaddrUnix{}.Path) }

func isSocket(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode()&os.ModeSocket != 0
}

// SocketPath is the daemon's control socket: $CODEX_HOME (else ~/.codex)
// /app-server-control/app-server-control.sock when that is a socket and short
// enough to dial, returned byte for byte (the string is stored and compared
// exactly). A socket too long to dial is returned as its symlink-resolved
// path when that is a dialable socket. Otherwise socketPath from `<codex>
// app-server daemon version`, run with a 5 s timeout; its success is kept for
// the process and its failure for fallbackErrTTL. An error means no socket.
func SocketPath(ctx context.Context) (string, error) {
	if home := codexHome(); home != "" {
		p := filepath.Join(home, socketRel)
		if isSocket(p) {
			if dialable(p) {
				return p, nil
			}
			if r, err := filepath.EvalSymlinks(p); err == nil && dialable(r) && isSocket(r) {
				return r, nil
			}
		}
	}
	fallbackMu.Lock()
	defer fallbackMu.Unlock()
	if fallbackDone && (fallbackErr == nil || socketNow().Sub(fallbackAt) < fallbackErrTTL) {
		return fallbackPath, fallbackErr
	}
	started := socketNow()
	p, err := fallbackSocket(ctx)
	if ctx.Err() == nil {
		fallbackDone, fallbackPath, fallbackErr, fallbackAt = true, p, err, started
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
