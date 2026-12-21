package tui

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/ericfitz/agentbus/internal/bus"
)

type metricsState struct {
	traffic bus.Traffic
	leases  []bus.ResourceLease
	err     error
	scroll  int
}

func (m *Model) openMetrics() tea.Cmd {
	m.mode = modeMetrics
	m.metrics.scroll = 0
	return m.metricsCmd()
}

// metricsCmd reads the traffic and the live lease queue on the base bus. It
// runs on open and on the status tick while the overlay is open: LeaseList
// is a write transaction when any lease row exists.
func (m *Model) metricsCmd() tea.Cmd {
	c := m.c
	return func() tea.Msg {
		t, terr := c.b.Traffic()
		l, lerr := c.b.LeaseList(c.as)
		return metricsMsg{traffic: t, leases: l, err: errors.Join(terr, lerr)}
	}
}

func (m *Model) onMetrics(msg metricsMsg) {
	m.metrics.err = msg.err
	if msg.err == nil {
		m.metrics.traffic, m.metrics.leases = msg.traffic, msg.leases
	}
}

func (m *Model) updateMetrics(msg tea.Msg) tea.Cmd {
	switch keyString(msg) {
	case "esc", "m":
		m.mode = modeNormal
	case "?":
		return m.openHelp()
	case "up":
		m.metrics.scroll = max(m.metrics.scroll-1, 0)
	case "down":
		m.metrics.scroll = min(m.metrics.scroll+1, max(len(m.metricsLines())-1, 0))
	}
	return nil
}

// metricsLines renders the overlay body, shared by viewMetrics and
// updateMetrics (so scrolling cannot go past the last line).
func (m Model) metricsLines() []string {
	th := m.theme
	dim, warn := th.Style(th.Dim), th.Style(th.Warn)
	now := m.clock()
	hours := m.c.cfg.MessageRetentionHours
	days := float64(max(hours, 24)) / 24
	w, _ := m.overlaySize()
	var out []string
	add := func(s string) { out = append(out, cut(s, w-4, "…")) }
	if err := m.metrics.err; err != nil {
		add(warn.Render("unavailable: " + strings.ReplaceAll(err.Error(), "\n", "; ")))
	}
	add(dim.Render("traffic · last " + bus.ShortAge(time.Duration(hours)*time.Hour)))
	table := func(rows []bus.TrafficRow, head string) {
		nw := len(head)
		for _, r := range rows {
			nw = max(nw, len(r.Name))
		}
		add(dim.Render(fmt.Sprintf("%-*s %6s %6s %8s  %s", nw, head, "today", "yest", "avg/day", "top tags")))
		for _, r := range rows {
			var tags []string
			for _, tc := range r.Tags {
				tags = append(tags, fmt.Sprintf("%s %d%%", tc.Tag, int(math.Round(100*float64(tc.Count)/float64(r.Window)))))
			}
			add(fmt.Sprintf("%-*s %6d %6d %8d  %s", nw, r.Name, r.Today, r.Yesterday, int(math.Round(float64(r.Window)/days)), strings.Join(tags, ", ")))
		}
	}
	table(m.metrics.traffic.Channels, "channel")
	add("")
	table(m.metrics.traffic.Identities, "identity")
	add("")
	add(dim.Render("lease waits"))
	if len(m.metrics.traffic.LeaseWaits) == 0 {
		add("none")
	} else {
		add(dim.Render(fmt.Sprintf("%-14s %6s %8s", "identity", "grants", "longest")))
		for _, lw := range m.metrics.traffic.LeaseWaits {
			add(fmt.Sprintf("%-14s %6d %8s", lw.Identity, lw.Grants, bus.ShortAge(time.Duration(lw.LongestMs)*time.Millisecond)))
		}
	}
	add("")
	add(dim.Render("lease queue"))
	if len(m.metrics.leases) == 0 {
		add("none")
	}
	age := func(ms int64) string { return bus.ShortAge(now.Sub(time.UnixMilli(ms))) }
	for _, l := range m.metrics.leases {
		s := fmt.Sprintf("%s  held by %s %s", l.Name, l.Holder, age(l.GrantedAt))
		var ws []string
		for _, wt := range l.Waiters {
			ws = append(ws, fmt.Sprintf("waiting %s %s", wt.Name, age(wt.QueuedAt)))
		}
		if len(ws) > 0 {
			s += ", " + strings.Join(ws, ", ")
		}
		add(s)
	}
	return out
}

func (m Model) viewMetrics() string {
	lines := m.metricsLines()
	if m.metrics.scroll < len(lines) {
		lines = lines[m.metrics.scroll:]
	}
	return m.overlay("traffic", m.theme.Tag, strings.Join(lines, "\n"), m.hints("↑↓", "scroll", "?", "help", "esc", "close"))
}
