//go:build !windows

package tui

import (
	"path/filepath"
	"testing"
)

func TestReexecMissingBinary(t *testing.T) {
	if err := reexec(filepath.Join(t.TempDir(), "absent"), []string{"agentbus"}, nil); err == nil {
		t.Fatal("reexec of an absent path returned nil")
	}
}
