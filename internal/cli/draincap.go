package cli

import (
	"context"
	"errors"
	"time"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
)

// drainRefusalGrace is how long a drain may last after the floor guard has
// refused a Stop hook or a wait of the new build (#78).
const drainRefusalGrace = 5 * time.Minute

// capDrainOnRefusal brings the drain a floor-guard refusal names to now plus
// drainRefusalGrace, and updates de.DeadlineAt so the caller's refusal line
// prints the capped time. Any other err, a deadline already that near, or a
// failed write does nothing: it fails open, so the hook's output and exit code
// and wait's retrying are what they were. It opens nothing when no write is
// due.
func capDrainOnRefusal(cfg config.Config, err error, now time.Time) {
	var de *bus.DrainOpenError
	if !errors.As(err, &de) || de == nil {
		return
	}
	at := now.Add(drainRefusalGrace)
	if de.DeadlineAt <= at.UnixMilli() {
		return
	}
	c, cerr := bus.OpenDrainControl(cfg)
	if cerr != nil {
		return
	}
	defer func() { _ = c.Close() }()
	// hookBus has spent its own context by now: this write has its own.
	ctx, cancel := context.WithTimeout(context.Background(), hookBusWait)
	defer cancel()
	if c.CapDeadline(ctx, de.DrainID, at) == nil {
		de.DeadlineAt = at.UnixMilli()
	}
}
