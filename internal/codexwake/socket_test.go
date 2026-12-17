package codexwake

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// shortHome returns a CODEX_HOME short enough for a Unix socket path: the
// fixed suffix is 43 bytes of the 104-byte limit.
func shortHome(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Unix sockets: skipped on Windows")
	}
	dir, err := os.MkdirTemp("/tmp", "abw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Setenv("CODEX_HOME", dir)
	return dir
}

func resetSocketCache(t *testing.T) {
	t.Helper()
	reset := func() {
		fallbackMu.Lock()
		fallbackDone, fallbackPath, fallbackErr, fallbackAt = false, "", nil, time.Time{}
		fallbackMu.Unlock()
	}
	reset()
	oldFind, oldRun, oldNow := socketFindCodex, socketRunVersion, socketNow
	t.Cleanup(func() { socketFindCodex, socketRunVersion, socketNow = oldFind, oldRun, oldNow; reset() })
}

func listenAt(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
}

func TestSocketPath(t *testing.T) {
	resetSocketCache(t)
	home := shortHome(t)
	runs := 0
	socketFindCodex = func(context.Context) (string, error) { return "/nonexistent/codex", nil }
	socketRunVersion = func(context.Context, string) ([]byte, error) { runs++; return nil, errors.New("no daemon") }

	// A regular file at the fixed path is not a socket, and the fallback finds none.
	want := filepath.Join(home, "app-server-control", "app-server-control.sock")
	if err := os.MkdirAll(filepath.Dir(want), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(want, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if p, err := SocketPath(context.Background()); err == nil || !errors.Is(err, ErrNoSocket) {
		t.Fatalf("regular file: got %q, %v; want ErrNoSocket", p, err)
	}
	// The fallback command runs at most once per process.
	if _, err := SocketPath(context.Background()); err == nil {
		t.Fatal("second call: want the first call's error")
	}
	if runs != 1 {
		t.Fatalf("fallback ran %d times, want 1", runs)
	}

	// A listening socket at the fixed path wins, with no command.
	if err := os.Remove(want); err != nil {
		t.Fatal(err)
	}
	listenAt(t, want)
	p, err := SocketPath(context.Background())
	if err != nil || p != want {
		t.Fatalf("socket: got %q, %v; want %q", p, err, want)
	}
	if runs != 1 {
		t.Fatalf("fallback ran for a present socket: %d", runs)
	}
}

func TestSocketPathFallback(t *testing.T) {
	resetSocketCache(t)
	shortHome(t)
	other, err := os.MkdirTemp("/tmp", "abx")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(other) })
	sock := filepath.Join(other, "d.sock")
	listenAt(t, sock)
	socketFindCodex = func(context.Context) (string, error) { return "/x/codex", nil }
	var gotBin string
	socketRunVersion = func(_ context.Context, bin string) ([]byte, error) {
		gotBin = bin
		return []byte(`{"status":"running","socketPath":"` + sock + `"}`), nil
	}
	p, err := SocketPath(context.Background())
	if err != nil || p != sock || gotBin != "/x/codex" {
		t.Fatalf("got %q, %v, bin %q", p, err, gotBin)
	}
}

func TestSocketPathFallbackRejects(t *testing.T) {
	for name, out := range map[string]string{
		"not json":      `nope`,
		"no socketPath": `{"status":"stopped"}`,
		"relative":      `{"socketPath":"rel.sock"}`,
		"missing file":  `{"socketPath":"/nonexistent/x.sock"}`,
	} {
		t.Run(name, func(t *testing.T) {
			resetSocketCache(t)
			shortHome(t)
			socketFindCodex = func(context.Context) (string, error) { return "/x/codex", nil }
			socketRunVersion = func(context.Context, string) ([]byte, error) { return []byte(out), nil }
			if p, err := SocketPath(context.Background()); !errors.Is(err, ErrNoSocket) {
				t.Fatalf("got %q, %v; want ErrNoSocket", p, err)
			}
		})
	}
}

func TestSocketPathCanceledCallIsNotCached(t *testing.T) {
	resetSocketCache(t)
	shortHome(t)
	runs := 0
	socketFindCodex = func(context.Context) (string, error) { return "/x/codex", nil }
	socketRunVersion = func(context.Context, string) ([]byte, error) { runs++; return nil, errors.New("x") }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := SocketPath(ctx); err == nil {
		t.Fatal("want an error")
	}
	if _, err := SocketPath(context.Background()); err == nil {
		t.Fatal("want an error")
	}
	if runs != 2 {
		t.Fatalf("runs = %d, want 2 (the canceled call is not cached)", runs)
	}
}

// #102: a Codex home too deep for a Unix socket address, whose standard
// socket is a symlink to a real one, resolves to a path the dialer accepts.
func TestSocketPathSymlinkOverLimitIsDialed(t *testing.T) {
	resetSocketCache(t)
	if runtime.GOOS == "windows" {
		t.Skip("Unix sockets: skipped on Windows")
	}
	realDir, err := os.MkdirTemp("/tmp", "abw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(realDir) })
	realSock := filepath.Join(realDir, "d.sock")
	listenAt(t, realSock)

	home := filepath.Join(t.TempDir(), strings.Repeat("h", 120))
	t.Setenv("CODEX_HOME", home)
	std := filepath.Join(home, socketRel)
	if err := os.MkdirAll(filepath.Dir(std), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realSock, std); err != nil {
		t.Fatal(err)
	}
	if len(std) < len(syscall.RawSockaddrUnix{}.Path) {
		t.Fatalf("setup: standard path is %d bytes, want at least %d", len(std), len(syscall.RawSockaddrUnix{}.Path))
	}
	socketFindCodex = func(context.Context) (string, error) { t.Fatal("fallback ran"); return "", nil }

	got, err := SocketPath(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	c, err := net.Dial("unix", got)
	if err != nil {
		t.Fatalf("dial %q: %v", got, err)
	}
	_ = c.Close()
	if got == std {
		t.Fatalf("returned the over-limit path %q", got)
	}
}

func TestDialableBoundary(t *testing.T) {
	n := len(syscall.RawSockaddrUnix{}.Path)
	if !dialable(strings.Repeat("a", n-1)) {
		t.Fatalf("%d bytes must be dialable", n-1)
	}
	if dialable(strings.Repeat("a", n)) {
		t.Fatalf("%d bytes must not be dialable", n)
	}
}

func TestSocketPathFallbackErrorExpires(t *testing.T) {
	resetSocketCache(t)
	shortHome(t)
	now := time.Now()
	socketNow = func() time.Time { return now }
	runs := 0
	socketFindCodex = func(context.Context) (string, error) { return "/x/codex", nil }
	socketRunVersion = func(context.Context, string) ([]byte, error) { runs++; return nil, errors.New("x") }
	call := func(want int) {
		t.Helper()
		if _, err := SocketPath(context.Background()); err == nil {
			t.Fatal("want an error")
		}
		if runs != want {
			t.Fatalf("runs = %d, want %d", runs, want)
		}
	}
	call(1)
	now = now.Add(49 * time.Second)
	call(1)
	now = now.Add(time.Second)
	call(2)
}

func TestSocketPathFallbackSuccessIsKept(t *testing.T) {
	resetSocketCache(t)
	shortHome(t)
	other, err := os.MkdirTemp("/tmp", "abx")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(other) })
	sock := filepath.Join(other, "d.sock")
	listenAt(t, sock)
	now := time.Now()
	socketNow = func() time.Time { return now }
	runs := 0
	socketFindCodex = func(context.Context) (string, error) { return "/x/codex", nil }
	socketRunVersion = func(context.Context, string) ([]byte, error) {
		runs++
		return []byte(`{"socketPath":"` + sock + `"}`), nil
	}
	for i := 0; i < 2; i++ {
		if p, err := SocketPath(context.Background()); err != nil || p != sock {
			t.Fatalf("got %q, %v", p, err)
		}
		now = now.Add(time.Hour)
	}
	if runs != 1 {
		t.Fatalf("runs = %d, want 1", runs)
	}
}
