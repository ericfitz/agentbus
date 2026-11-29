package tui

import (
	"strconv"
	"strings"
	"time"

	"github.com/ericfitz/agentbus/internal/buildver"
	"github.com/ericfitz/agentbus/internal/mcpserver"
)

// backlogStuckAfter is how long the embedding backlog may sit without
// decreasing before it counts as a problem.
const backlogStuckAfter = 5 * time.Minute

// problem is one active health problem. name is one of the fixed short names
// (the multi-problem summary uses them bare); detail is the wording for the
// single-problem summary.
type problem struct{ name, detail string }

// wallNow is time.Now without the monotonic reading. The monotonic clock
// stops during system sleep on macOS and Linux (see internal/bus/wake_other.go),
// so differences of readings that carry it cannot reveal a wake gap.
func wallNow() time.Time { return time.Now().Round(0) }

// clock is the model's notion of now; tests inject m.now.
func (m Model) clock() time.Time {
	if m.now != nil {
		return m.now()
	}
	return wallNow()
}

// versionLabel is the status bar and health page build label: "agentbus
// v1.23.0" for a stamped build, "agentbus dev" for an unstamped one.
func versionLabel() string {
	v := mcpserver.Version
	if buildver.Stamped(v) && !strings.HasPrefix(v, "v") {
		v = "v" + v
	}
	return "agentbus " + v
}

// maintInterval is the cleanup interval the lease logic runs on, from the
// status when it has arrived, else the config.
func (m Model) maintInterval() time.Duration {
	s := m.status.Maintenance.IntervalSeconds
	if s <= 0 {
		s = m.c.cfg.CleanupIntervalSeconds
	}
	return time.Duration(s) * time.Second
}

// trackStatus records what the problem checks need from a fresh status:
// when the backlog last decreased (or was empty) and whether the machine
// just woke (the refresh gap exceeds two cleanup intervals).
func (m *Model) trackStatus(now time.Time, backlog int64, intervalSeconds int) {
	interval := time.Duration(intervalSeconds) * time.Second
	if interval <= 0 {
		interval = m.maintInterval()
	}
	if !m.lastRefreshAt.IsZero() && interval > 0 && now.Sub(m.lastRefreshAt) > 2*interval {
		m.wakeAt = now
		m.backlogSince = now // the time asleep is not time stuck
	}
	m.lastRefreshAt = now
	if backlog == 0 || !m.backlogSeen || backlog < m.backlogLast {
		m.backlogSince = now
	}
	m.backlogSeen, m.backlogLast = true, backlog
}

// problems lists the active health problems in the fixed order: embedding,
// backlog, maintenance, notice, status, receive.
func (m Model) problems(now time.Time) []problem {
	var ps []problem
	st := m.status
	if m.c.cfg.EmbeddingEndpoint != "" {
		switch {
		case st.EmbeddingError != "":
			ps = append(ps, problem{"embedding", "embedding failing"})
		case m.search.semanticDown:
			ps = append(ps, problem{"embedding", "embedding unreachable"})
		}
	}
	if st.EmbeddingBacklog > 0 && m.backlogSeen && now.Sub(m.backlogSince) >= backlogStuckAfter {
		ps = append(ps, problem{"backlog", "backlog not draining"})
	}
	// A failed refresh leaves m.status stale, so judging its lease would
	// report a problem from old data; the status problem covers it. (A
	// failed refresh still counts toward wake detection: lastRefreshAt only
	// moves on success, so the gap after failures reads as a wake.)
	if m.statusErr == nil {
		if p, ok := m.maintenanceProblem(now); ok {
			ps = append(ps, p)
		}
	}
	if st.Notice != "" {
		ps = append(ps, problem{"notice", "notice set"})
	}
	if m.statusErr != nil {
		ps = append(ps, problem{"status", "status unavailable"})
	}
	if m.receiveErr != nil {
		ps = append(ps, problem{"receive", "receive disconnected"})
	}
	return ps
}

// maintenanceProblem reports an expired lease or a stalled holder, unless
// the TUI just started or woke (a stale lease is expected then for one
// cleanup interval) or no status has arrived yet.
func (m Model) maintenanceProblem(now time.Time) (problem, bool) {
	mt := m.status.Maintenance
	if mt.IntervalSeconds <= 0 {
		return problem{}, false
	}
	interval := time.Duration(mt.IntervalSeconds) * time.Second
	graceFrom := m.startedAt
	if m.wakeAt.After(graceFrom) {
		graceFrom = m.wakeAt
	}
	if now.Sub(graceFrom) < interval {
		return problem{}, false
	}
	switch {
	case now.UnixMilli() >= mt.ExpiresAt:
		return problem{"maintenance", "no maintenance holder"}, true
	case now.Sub(time.UnixMilli(mt.LastTickAt)) > 3*interval:
		return problem{"maintenance", "maintenance stalled"}, true
	}
	return problem{}, false
}

func hasProblem(ps []problem, name string) bool {
	for _, p := range ps {
		if p.name == name {
			return true
		}
	}
	return false
}

// summary is the status bar's health text, unstyled: "● ok", or one
// problem's detail, or the count with bare names.
func summaryText(ps []problem) string {
	switch len(ps) {
	case 0:
		return "● ok"
	case 1:
		return "▲ " + ps[0].detail + " · h for health"
	}
	names := make([]string, len(ps))
	for i, p := range ps {
		names[i] = p.name
	}
	return "▲ " + strconv.Itoa(len(ps)) + " problems: " + strings.Join(names, ", ") + " · h for health"
}
