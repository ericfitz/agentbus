package cli

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
)

// NotifyHook is the Claude Code Notification hook `agentbus install`
// installs (#109). Claude Code fires it once a permission prompt or input
// dialog has waited a few seconds, and the hook marks the session needs-human
// through bus.SetPromptStatus, which owns the notification-type table. It
// prints nothing on stdout; a session with no live row does nothing, and any
// other failure is one line on warn.
func NotifyHook(cfg config.Config, in io.Reader, warn io.Writer) {
	hi, ok := ReadHookInput(in, hookInputWait)
	if !ok {
		return
	}
	if hi.Cwd == "" {
		hi.Cwd, _ = os.Getwd()
	}
	h, herr := findHarness() // before the bus opens: outside the hook's deadline
	b, done, err := hookBus(cfg)
	if err != nil {
		_, _ = fmt.Fprintln(warn, "agentbus notify-hook:", err)
		return
	}
	defer done()
	name, _ := hookSessionIdentity(b, hi, h, herr, hi.Cwd, io.Discard)
	if name == "" {
		return
	}
	if _, err := b.SetPromptStatus(name, hi.NotificationType); err != nil {
		var e *bus.Error
		if errors.As(err, &e) && e.Code == "not_registered" {
			return
		}
		_, _ = fmt.Fprintln(warn, "agentbus notify-hook:", err)
	}
}
