package tui

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// binaryID is the file this TUI was started from, named by the path it was
// invoked by (never symlink-resolved, so a Homebrew bin link is followed anew
// on every check) and the identity that file had at start.
type binaryID struct {
	path string
	info os.FileInfo
}

// invokedBinary finds the file args0 names: a name with a path separator is
// made absolute, a bare name goes through PATH, and os.Executable is the
// fallback.
func invokedBinary(args0 string) (binaryID, error) {
	var p string
	switch {
	case args0 == "":
	case strings.ContainsRune(args0, filepath.Separator) || strings.ContainsRune(args0, '/'):
		if abs, err := filepath.Abs(args0); err == nil {
			p = abs
		}
	default:
		if found, err := exec.LookPath(args0); err == nil {
			if abs, err := filepath.Abs(found); err == nil {
				p = abs
			}
		}
	}
	if p != "" {
		if info, err := os.Stat(p); err == nil {
			return binaryID{path: p, info: info}, nil
		}
	}
	// os.Executable on Linux returns the symlink-resolved /proc/self/exe
	// target, so a restart through this path would follow the old Cellar or
	// versioned directory, not the link the user invoked; this is why the
	// invoked path is preferred above.
	exe, err := os.Executable()
	if err != nil {
		return binaryID{}, fmt.Errorf("find the running binary: %w", err)
	}
	info, err := os.Stat(exe)
	if err != nil {
		return binaryID{}, fmt.Errorf("stat %s: %w", exe, err)
	}
	return binaryID{path: exe, info: info}, nil
}

// sameFile reports whether a and b are the same file with the same size and
// modification time.
func sameFile(a, b os.FileInfo) bool {
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// runVersion runs `<path> version`; a new build must start before the TUI
// replaces itself with it. A variable so tests do not run real binaries.
var runVersion = func(path string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, path, "version").Run()
}
