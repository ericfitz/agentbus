//go:build !windows

package repoconfig

import (
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRulesFIFODoesNotBlock(t *testing.T) {
	root, f := rulesRoot(t, "docs/pipe")
	if err := syscall.Mkfifo(filepath.Join(root, "docs", "pipe"), 0o600); err != nil {
		t.Skip("no fifo:", err)
	}
	done := make(chan string, 1)
	go func() { _, problem := f.Rules(); done <- problem }()
	select {
	case problem := <-done:
		if !strings.Contains(problem, "regular file") {
			t.Fatalf("problem = %q", problem)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("blocked")
	}
}
