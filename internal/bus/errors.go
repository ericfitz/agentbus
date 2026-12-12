package bus

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Error is the application error carried to the agent as a failed tool result.
type Error struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
}

func (e *Error) Error() string {
	j, err := json.Marshal(e)
	if err != nil {
		return fmt.Sprintf(`{"code":"internal","message":%q,"retryable":true}`, err.Error())
	}
	return string(j)
}

// ErrRestartRequired matches, through errors.Is, any restart_required *Error
// and the refusal Open returns for a database whose floor is above this
// build.
var ErrRestartRequired = &Error{Code: "restart_required"}

// Is makes errors.Is(err, ErrRestartRequired) true for every *Error with the
// same code (and so for any other *Error used as a target).
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	return ok && t.Code == e.Code
}

// restartOpenError is Open's refusal of a database whose floor is above this
// build. Its text is the plain message callers have always seen; it matches
// ErrRestartRequired.
type restartOpenError struct{ msg string }

func (e *restartOpenError) Error() string { return e.msg }

func (e *restartOpenError) Is(target error) bool { return target == ErrRestartRequired }

// ErrUpgradeDraining matches, through errors.Is, the refusal Open returns
// (a *DrainOpenError) when it would raise the database's compatibility floor
// while an upgrade drain is draining (ADR 0037, floor guard). It does not
// match ErrRestartRequired or ErrUpgradeInProgress.
var ErrUpgradeDraining = errors.New("agentbus upgrade is draining")

// DrainOpenError is Open's refusal under the floor guard. Floor is the
// stored min_compatible_schema, NewFloor the one this build would write.
type DrainOpenError struct {
	DrainID, DeadlineAt int64 // DeadlineAt is Unix milliseconds
	Floor, NewFloor     int
}

func (e *DrainOpenError) Error() string {
	return fmt.Sprintf("an agentbus upgrade is still draining (deadline %s) and this build would raise the database's compatibility floor from %d to %d, which would stop agents before they pause; it opens the database when the drain reaches its final phase. To end the wait now, force the drain from the agentbus upgrade or TUI that is already running.",
		time.UnixMilli(e.DeadlineAt).Format("15:04:05"), e.Floor, e.NewFloor)
}

// Is matches ErrUpgradeDraining only.
func (e *DrainOpenError) Is(target error) bool { return target == ErrUpgradeDraining }

// MaxErrorMessageBytes bounds a rendered error message so an oversized
// caller-controlled string (a cursor, channel name, key, ...) interpolated
// into the message cannot bypass result budgets. Exported so the MCP layer
// can apply the same bound to SDK-produced validation text.
const MaxErrorMessageBytes = 1024

// TruncateErrorMessage bounds s to MaxErrorMessageBytes, appending a
// trailing "…" marker when truncated. Truncation is byte-based (not
// rune-aware) since the bound exists purely to cap size, not to render
// cleanly.
func TruncateErrorMessage(s string) string {
	if len(s) <= MaxErrorMessageBytes {
		return s
	}
	return s[:MaxErrorMessageBytes-len("…")] + "…"
}

func errf(code string, retryable bool, format string, args ...any) *Error {
	return &Error{Code: code, Message: TruncateErrorMessage(fmt.Sprintf(format, args...)), Retryable: retryable}
}

// internal wraps an unexpected error so the agent sees code "internal".
func internal(err error) error {
	if err == nil {
		return nil
	}
	if e, ok := err.(*Error); ok {
		return e
	}
	return &Error{Code: "internal", Message: err.Error(), Retryable: true}
}

// ErrDrainMoved is DrainControl.Force's answer when the drain it named is no
// longer draining: it ended, was canceled or replaced, or has moved on to its
// final phase. There is no cancel on the control path.
var ErrDrainMoved = errors.New("the upgrade drain is no longer draining")
