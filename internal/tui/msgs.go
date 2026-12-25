package tui

import (
	"os"

	"github.com/ericfitz/agentbus/internal/bus"
)

// Messages delivered to Model.Update. Every bus call the model makes runs in
// a tea.Cmd and comes back as one of these; the receive goroutine sends
// batchMsg and receiveErrMsg directly.
type (
	batchMsg      struct{ res bus.ReceiveResult }
	receiveErrMsg struct{ err error }
	statusTickMsg struct{}
	// metricsMsg is the traffic and lease queue read for the m overlay.
	metricsMsg struct {
		traffic bus.Traffic
		leases  []bus.ResourceLease
		err     error
	}
	// waitingMsg is the open-task read for the w overlay.
	waitingMsg struct {
		tasks []bus.OpenTask
		err   error
	}
	// binaryTickMsg is the 1 s poll for a new binary in the final phase.
	binaryTickMsg struct{}
	// versionMsg is the result of running `<path> version` off the update loop.
	versionMsg struct {
		path string
		auto bool
		info os.FileInfo // the file an auto check ran on
		id   int64       // the drain it belongs to
		err  error
	}
	statusMsg struct {
		st   bus.Status
		tags [][]string
		err  error
		// board is the status board; boardErr (a failed Board call) leaves
		// the previous board in place and does not discard the rest.
		board    []bus.BoardEntry
		boardErr error
		// upgradeGen is Model.upgradeGen when the status was requested; an
		// older one does not override the drain a later action reported.
		upgradeGen int
		// req numbers the request (Model.statusReq); within one generation an
		// older request's result is dropped when a newer one was applied.
		req int
	}
	historyMsg struct {
		channel string
		msgs    []bus.Message
		prepend bool
		err     error
	}
	// statusHistoryMsg answers a board history open for name.
	statusHistoryMsg struct {
		name string
		hist []bus.AgentStatus
		live bool
		err  error
	}
	sentMsg struct {
		channel string
		err     error
	}
	// createChannelFailedMsg answers a CreateChannel that failed, so its
	// toast says "create <name>", not "send".
	createChannelFailedMsg struct {
		name string
		err  error
	}
	searchMsg struct {
		query string // the query that produced res, so a stale response (search reopened, or a newer search in flight) is ignored
		// noTerms marks a tags-only search: the embedding endpoint was never
		// contacted, so it says nothing about whether it is reachable.
		noTerms bool
		res     bus.SearchResult
		err     error
	}
	revisionsMsg struct {
		seq  int64 // the live row the fetch was for
		revs []bus.Message
		err  error
	}
	// memStatsMsg carries one memory channel's counters and flag state.
	memStatsMsg struct {
		channel string
		stats   map[int64]bus.MemoryStats
		err     error
	}
	// memActionMsg is the result of a restore, clear-flag or delete run off
	// the update loop (the inspection hook may be slow).
	memActionMsg struct {
		id     int64
		ch     string
		action memAction
		err    error
	}
	// taskWriteMsg is the result of a task claim or update run off the
	// update loop (the inspection hook may be slow); draftID is the saved
	// draft, 0 for the immediate t, u and a writes.
	taskWriteMsg struct {
		ch      string
		draftID int64
		err     error
	}
	configEditedMsg struct{ err error }
	// upgradeMsg is the result of a drain start, force or cancel.
	upgradeMsg struct {
		st  bus.DrainStatus
		err error
	}
	toastClearMsg struct{ seq int }
	subscribedMsg struct {
		channel string
		err     error
	}
	tasksMsg struct {
		ch    string
		tasks []bus.TaskSummary
		err   error
	}
	taskMsg struct {
		task bus.Task
		err  error
	}
)
