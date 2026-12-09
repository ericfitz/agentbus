package cli

import (
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
)

// Status opens the bus, prints a human-readable status report to out, and
// closes it. It never requires or performs a registration.
func Status(cfg config.Config, out io.Writer) error {
	b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		return err
	}
	defer func() { _ = b.Close() }()
	st, err := b.StatusReport()
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(out, "config: %s\ndata: %s\nusage: %.1f MiB of %d MiB budget\n", st.ConfigPath, st.DataDirectory, float64(st.UsageBytes)/(1<<20), st.BudgetBytes>>20); err != nil {
		return err
	}
	if st.Notice != "" {
		if _, err := fmt.Fprintf(out, "notice: %s\n", st.Notice); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(out, "embedding backlog: %d (rejected %d)\n", st.EmbeddingBacklog, st.EmbeddingRejected); err != nil {
		return err
	}
	if st.EmbeddingRejectedLast != "" {
		if _, err := fmt.Fprintf(out, "embedding latest rejection: %s\n", st.EmbeddingRejectedLast); err != nil {
			return err
		}
	}
	if st.EmbeddingError != "" {
		if _, err := fmt.Fprintf(out, "embedding error at %s: %s\n", time.UnixMilli(st.EmbeddingErrorAt).Format(time.RFC3339), st.EmbeddingError); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintln(out, maintenanceLine(st.Maintenance, time.Now())); err != nil {
		return err
	}
	if err := writeDrainStatusLine(b, out); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(out, "sessions (%d):\n", len(st.Sessions)); err != nil {
		return err
	}
	for _, s := range st.Sessions {
		if _, err := fmt.Fprintf(out, "  %s (%s) since %s\n", s.Sender, s.Context, time.UnixMilli(s.RegisteredAt).Format(time.RFC3339)); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(out, "channels (%d):\n", len(st.Channels)); err != nil {
		return err
	}
	for _, c := range st.Channels {
		if _, err := fmt.Fprintf(out, "  %s [%s] %d messages, latest seq %d\n", c.Name, c.Kind, c.Messages, c.LatestSeq); err != nil {
			return err
		}
	}
	return nil
}

// maintenanceLine summarizes the maintenance lease for the status output.
func maintenanceLine(m bus.Maintenance, now time.Time) string {
	if !m.Live(now.UnixMilli()) {
		if m.ExpiresAt == 0 { // released, or never held
			return "maintenance: none"
		}
		return "maintenance: none (lease expired)"
	}
	const clock = "15:04:05"
	holder := m.HolderKind
	if m.HolderKind != "unknown" {
		holder = fmt.Sprintf("%s %s pid %d", m.HolderKind, m.HolderVersion, m.HolderPID)
	}
	tick := "never"
	if m.LastTickAt > 0 {
		tick = time.UnixMilli(m.LastTickAt).Format(clock)
	}
	return fmt.Sprintf("maintenance: %s, last tick %s, lease until %s", holder, tick, time.UnixMilli(m.ExpiresAt).Format(clock))
}

// writeDrainStatusLine prints the upgrade line while a drain is not none.
func writeDrainStatusLine(b *bus.Bus, out io.Writer) error {
	d, err := b.DrainStatus()
	if err != nil || d.Phase == bus.DrainNone {
		return err
	}
	_, err = fmt.Fprintf(out, "upgrade: %s, %s\n", d.Phase, DrainSummary(d, b.Now()))
	return err
}
