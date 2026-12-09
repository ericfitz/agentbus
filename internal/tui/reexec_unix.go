//go:build !windows

package tui

import "syscall"

// reexec replaces this process with path. It returns only on failure.
func reexec(path string, args, env []string) error {
	return syscall.Exec(path, args, env)
}
