package tui

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"time"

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

// binaryEvery is the poll interval for a new binary in the final phase.
const binaryEvery = time.Second

func binaryTick() tea.Cmd {
	return tick(binaryEvery, func(time.Time) tea.Msg { return binaryTickMsg{} })
}

// checkFinal enters the final screen from any mode (compose text is kept)
// when the drain has reached final for this process and its ID has not been
// dismissed, and leaves it when the drain is canceled.
func (m *Model) checkFinal() tea.Cmd {
	st := m.status.Upgrade
	if m.mode == modeUpgradeFinal {
		if st.FinalAt == 0 {
			m.mode = modeNormal
			m.finalErr, m.binCand = "", nil
		}
		return nil
	}
	if st.FinalAt == 0 || st.ID == m.finalSeen || !m.c.b.Drained() {
		return nil
	}
	m.mode = modeUpgradeFinal
	m.finalErr, m.binCand = "", nil
	if m.goos == "windows" {
		return nil // nothing to wait for: the user exits and upgrades
	}
	return binaryTick()
}

// onBinaryTick restarts on the new build once the file at the invoked path
// has changed, is the same file on two ticks in a row, and runs `version`.
func (m *Model) onBinaryTick() tea.Cmd {
	if m.mode != modeUpgradeFinal || m.goos == "windows" {
		return nil // the chain ends when the screen is left
	}
	cur, err := os.Stat(m.bin.path)
	switch {
	case err != nil || !m.bin.changed():
		m.binCand = nil
	case m.binCand != nil && sameFile(m.binCand, cur):
		if runVersion(m.bin.path) == nil {
			m.reexec = m.bin.path
			return tea.Quit
		}
		// Half-written or not runnable yet: look again next tick.
	default:
		m.binCand = cur
	}
	return binaryTick()
}

func (m *Model) updateUpgradeFinal(msg tea.Msg) tea.Cmd {
	k := keyString(msg)
	if k == "" {
		return nil
	}
	if m.goos == "windows" {
		return tea.Quit
	}
	switch k {
	case "r":
		if err := runVersion(m.bin.path); err != nil {
			m.finalErr = "the binary at " + m.bin.path + " did not run: " + errText(err)
			return nil
		}
		m.reexec = m.bin.path
		return tea.Quit
	case "q":
		return m.quit()
	case "esc":
		m.finalSeen = m.status.Upgrade.ID
		m.mode = modeNormal
		m.finalErr, m.binCand = "", nil
	}
	return nil
}

// finalText is the body of the final screen.
func (m Model) finalText() string {
	if m.goos == "windows" {
		s := "Agentbus upgrade in progress, TUI must be upgraded now. Press any key to exit, and then upgrade agentbus before restarting."
		if m.install.Command != "" {
			s += "\n\nRun `" + m.install.Command + "` to upgrade and then run `agentbus tui` to resume"
		}
		return s
	}
	s := "Agentbus upgrade in progress, waiting for the new binary at " + m.bin.path + ".\n\n" + m.install.Hint() +
		"\n\nThis TUI restarts by itself when the new build appears. r restarts now (use it if you installed before starting this TUI). q quits; esc keeps this build running (not upgraded)."
	if m.finalErr != "" {
		s += "\n\n" + m.theme.Style(m.theme.Warn).Render(m.finalErr)
	}
	return s
}

func (m Model) viewUpgradeFinal() string {
	footer := m.hints("r", "restart now", "q", "quit", "esc", "keep this build")
	if m.goos == "windows" {
		footer = m.hints("any key", "exit")
	}
	return m.overlay("upgrade", m.theme.Warn, m.finalText(), footer)
}
