package tui

import (
	"fmt"
	"runtime"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/cli"
	"github.com/ericfitz/agentbus/internal/mcpserver"
)

// Pending confirmations in the upgrade overlay. Starting a drain needs no
// separate step: the overlay's text is the question and y is the answer.
const (
	confirmForce  = "force"
	confirmCancel = "cancel"
)

// upgradeState is the overlay's own state. The drain itself lives in the bus
// and arrives with every status tick (Model.status.Upgrade).
type upgradeState struct {
	confirm string // "", confirmForce or confirmCancel
}

// openUpgrade shows the overlay and refreshes the drain right away.
func (m *Model) openUpgrade() tea.Cmd {
	m.mode = modeUpgrade
	m.upgrade.confirm = ""
	return m.statusCmd()
}

// drainCmd runs one drain call off the update loop.
func (m *Model) drainCmd(call func(b *bus.Bus) (bus.DrainStatus, error)) tea.Cmd {
	b := m.c.b
	return func() tea.Msg {
		st, err := call(b)
		return upgradeMsg{st: st, err: err}
	}
}

func (m *Model) updateUpgrade(msg tea.Msg) tea.Cmd {
	k := keyString(msg)
	if k == "" {
		return nil
	}
	pending := m.upgrade.confirm
	m.upgrade.confirm = "" // any key but the one that asks again clears it
	phase := m.status.Upgrade.Phase
	switch {
	case k == "esc":
		m.mode = modeNormal
	case k == "y" && pending == confirmForce && phase == bus.DrainDraining:
		return m.drainCmd(func(b *bus.Bus) (bus.DrainStatus, error) { return b.ForceDrain() })
	case k == "y" && pending == confirmCancel && phase != bus.DrainNone:
		return m.drainCmd(func(b *bus.Bus) (bus.DrainStatus, error) {
			st, _, err := b.CancelDrain()
			return st, err
		})
	case k == "y" && pending == "" && phase == bus.DrainNone:
		return m.drainCmd(func(b *bus.Bus) (bus.DrainStatus, error) {
			st, _, err := b.StartDrain(mcpserver.Version)
			return st, err
		})
	case k == "F" && phase == bus.DrainDraining:
		m.upgrade.confirm = confirmForce
	case k == "C" && phase != bus.DrainNone:
		m.upgrade.confirm = confirmCancel
	}
	return nil
}

// onUpgrade applies the result of a start, force or cancel.
func (m *Model) onUpgrade(msg upgradeMsg) tea.Cmd {
	if msg.err != nil {
		return m.showToast("upgrade: " + errText(msg.err))
	}
	m.status.Upgrade = msg.st
	return nil
}

// upgradeBadge is `UPGRADE <phase> <done>/<n>` while a drain runs, else "".
func (m Model) upgradeBadge() string {
	st := m.status.Upgrade
	if st.Phase == bus.DrainNone || st.Phase == "" {
		return ""
	}
	done, n := cli.DrainProgress(st)
	return fmt.Sprintf("UPGRADE %s %d/%d", st.Phase, done, n)
}

func (m Model) viewUpgrade() string {
	st := m.status.Upgrade
	var b strings.Builder
	if st.Phase == bus.DrainNone || st.Phase == "" {
		b.WriteString("No drain in progress. y starts one: every agent is told to pause and reply, then to restart. esc closes.")
		return m.overlay("upgrade", m.theme.Warn, b.String(), m.hints("y", "start", "esc", "close"))
	}
	fmt.Fprintf(&b, "drain #%d: %s, deadline in %s\n\n", st.ID, st.Phase, cli.DrainRemaining(st, m.clock()))
	if len(st.Participants) == 0 {
		b.WriteString(m.theme.Style(m.theme.Dim).Render("no participants") + "\n")
	}
	_ = cli.WriteDrainTable(&b, st) // a strings.Builder never fails
	if runtime.GOOS != "windows" {
		b.WriteString("\nInstall the new version now: " + m.install.Hint() + "\n")
	}
	var footer string
	switch {
	case m.upgrade.confirm == confirmForce:
		footer = m.hints("y", "force: send the restart order now", "any key", "no")
	case m.upgrade.confirm == confirmCancel:
		footer = m.hints("y", "cancel the drain", "any key", "no")
	case st.Phase == bus.DrainDraining:
		footer = m.hints("F", "force", "C", "cancel", "esc", "close")
	default:
		footer = m.hints("C", "cancel", "esc", "close")
	}
	return m.overlay("upgrade", m.theme.Warn, strings.TrimRight(b.String(), "\n"), footer)
}
