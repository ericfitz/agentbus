package cli

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// testHookBusWait is the hook deadline every test in this package runs under
// unless it sets its own: far above any slow runner's open of a fresh data
// directory, so a test of a hook's happy path never meets the production
// deadline. A test of a give-up sets a short deadline itself and restores the
// previous value in t.Cleanup (heldLock and spentHookDeadline in
// hookwait_test.go).
const testHookBusWait = 30 * time.Second

func TestMain(m *testing.M) {
	hookBusWait = testHookBusWait
	// Backstop: no test may read or write the real user config.
	dir, err := os.MkdirTemp("", "agentbus-cli-test")
	if err != nil {
		panic(err)
	}
	if err := os.Setenv("AGENTBUS_CONFIG", filepath.Join(dir, "config.json")); err != nil {
		panic(err)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}
