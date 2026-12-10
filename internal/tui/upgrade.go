package tui

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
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
	scroll  int    // first participant row shown; clamped by clampUpgradeScroll
}

// openUpgrade shows the overlay and refreshes the drain right away.
func (m *Model) openUpgrade() tea.Cmd {
	m.mode = modeUpgrade
	m.upgrade.confirm = ""
	m.upgrade.scroll = 0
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
	defer m.clampUpgradeScroll()
	pending := m.upgrade.confirm
	m.upgrade.confirm = "" // any key but the one that asks again clears it
	phase := m.status.Upgrade.Phase
	switch {
	case k == "esc":
		m.mode = modeNormal
	case k == "j" || k == "down":
		m.upgrade.scroll++
	case k == "k" || k == "up":
		m.upgrade.scroll--
	case k == "pgdown" || k == "pgup":
		page, _ := m.upgradeRows()
		page = max(page, 1)
		if k == "pgup" {
			page = -page
		}
		m.upgrade.scroll += page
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
	m.upgradeGen++ // a status requested before this result must not undo it
	m.clampUpgradeScroll()
	return nil
}

// upgradeInstall is the install line under the table ("" on Windows).
func (m Model) upgradeInstall() string {
	if runtime.GOOS == "windows" {
		return ""
	}
	return "Install the new version now: " + m.install.Hint()
}

// upgradeHead is the first body line of a running drain.
func (m Model) upgradeHead() string {
	st := m.status.Upgrade
	head := fmt.Sprintf("drain #%d: %s", st.ID, st.Phase)
	if d := cli.DrainDeadline(st, m.clock()); d != "" {
		head += ", " + d
	}
	return head
}

// upgradeRows is how many participant rows fit in the overlay body, and how
// many there are. When rows are hidden the last body line is the range line.
func (m Model) upgradeRows() (visible, n int) {
	n = len(m.status.Upgrade.Participants)
	w, h := m.overlaySize()
	if m.toast != "" {
		h-- // overlay gives a line to the toast
	}
	// The box's own lines, then the head (it wraps at narrow widths) and its blank line.
	avail := h - 4 - lipgloss.Height(lipgloss.NewStyle().Width(w-4).Render(m.upgradeHead())) - 1
	if t := m.upgradeInstall(); t != "" {
		avail -= 1 + lipgloss.Height(lipgloss.NewStyle().Width(w-4).Render(t))
	}
	if n <= avail {
		return n, n
	}
	return max(avail-1, 1), n
}

// clampUpgradeScroll keeps the first shown row in [0, n-visible].
func (m *Model) clampUpgradeScroll() {
	visible, n := m.upgradeRows()
	m.upgrade.scroll = max(0, min(m.upgrade.scroll, n-visible))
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
	b.WriteString(m.upgradeHead() + "\n\n")
	if len(st.Participants) == 0 {
		b.WriteString(m.theme.Style(m.theme.Dim).Render("no participants") + "\n")
	}
	visible, n := m.upgradeRows()
	first := max(0, min(m.upgrade.scroll, n-visible))
	w, _ := m.overlaySize()
	for _, p := range st.Participants[first : first+visible] {
		// One line per row, so the row count above is the height used.
		b.WriteString(ansi.Truncate(cli.DrainLine(p, st.Phase), w-4, "…") + "\n")
	}
	hidden := visible < n
	if hidden {
		b.WriteString(m.theme.Style(m.theme.Dim).Render(fmt.Sprintf("%d-%d of %d", first+1, first+visible, n)) + "\n")
	}
	if t := m.upgradeInstall(); t != "" {
		b.WriteString("\n" + t + "\n")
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
	if hidden && m.upgrade.confirm == "" {
		footer = m.hints("j/k", "scroll") + "  " + footer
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
	if st.FinalAt == 0 {
		m.drainedFor, m.drainedIs = 0, false // canceled, or the next drain not yet final
	}
	if m.mode == modeUpgradeFinal {
		if st.FinalAt == 0 {
			m.mode = modeNormal
			m.finalErr, m.binCand = "", nil
		}
		return nil
	}
	if st.FinalAt == 0 || st.ID == m.finalSeen || !m.drainedNow(st.ID) {
		return nil
	}
	m.mode = modeUpgradeFinal
	m.finalErr, m.binCand = "", nil
	if m.goos == "windows" || m.bin.path == "" {
		return nil // nothing to wait for (Windows), or no file to watch
	}
	return binaryTick()
}

// drainedNow is Bus.Drained for drain id, asked once per drain: after final
// the answer cannot change (openedAt and final_at are fixed), and each ask
// is a DB read on the UI goroutine. A new drain has a new ID and asks again;
// FinalAt == 0 (cancel, or the next start) clears it in checkFinal. An error
// answer (a busy read just as every participant restarts) is not cached: it
// reads as false now and the next status asks again.
func (m *Model) drainedNow(id int64) bool {
	if m.drainedFor == id {
		return m.drainedIs
	}
	d, err := m.drained()
	if err != nil {
		return false
	}
	m.drainedFor, m.drainedIs = id, d
	return d
}

// versionCmd runs `<path> version` off the update loop; auto marks a check
// started by the tick rather than by r.
func (m *Model) versionCmd(auto bool) tea.Cmd {
	path, id := m.bin.path, m.status.Upgrade.ID
	var info os.FileInfo
	if auto {
		info = m.binCand // the file this check is about
	}
	m.versionBusy = true
	return func() tea.Msg { return versionMsg{path: path, auto: auto, info: info, id: id, err: runVersion(path)} }
}

// onBinaryTick starts the restart check once the file at the invoked path
// has changed and is the same file on two ticks in a row; onVersion finishes
// it when `version` runs.
func (m *Model) onBinaryTick() tea.Cmd {
	if m.mode != modeUpgradeFinal || m.goos == "windows" || m.bin.path == "" {
		return nil // the chain ends when the screen is left
	}
	cur, err := os.Stat(m.bin.path)
	var check tea.Cmd
	switch {
	case err != nil || m.bin.info == nil || sameFile(m.bin.info, cur):
		m.binCand = nil
	case m.binCand != nil && sameFile(m.binCand, cur):
		if !m.versionBusy {
			check = m.versionCmd(true)
		}
	default:
		m.binCand = cur
	}
	return tea.Batch(check, binaryTick())
}

// onVersion handles a finished `version` run: restart on success, else say
// why not and keep waiting.
func (m *Model) onVersion(msg versionMsg) tea.Cmd {
	m.versionBusy = false
	if m.mode != modeUpgradeFinal || msg.path != m.bin.path || msg.id != m.status.Upgrade.ID {
		return nil // the screen was left, or this is another drain's result
	}
	if msg.auto {
		// The file may have changed while `version` ran: the result is about
		// the old file, so start the two-tick rule over.
		if cur, err := os.Stat(msg.path); err != nil || msg.info == nil || !sameFile(msg.info, cur) {
			m.binCand = nil
			return nil
		}
	}
	if msg.err == nil {
		m.reexec = msg.path
		return tea.Quit
	}
	if msg.auto {
		m.finalErr = "a new file exists at " + msg.path + " but does not run yet: " + errText(msg.err) + ". r tries again."
	} else {
		m.finalErr = "the binary at " + msg.path + " did not run: " + errText(msg.err)
	}
	return nil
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
		if m.bin.path == "" {
			m.finalErr = "this TUI could not find its own binary, so it cannot restart itself: quit and run agentbus tui"
			return nil
		}
		if !m.versionBusy {
			return m.versionCmd(false)
		}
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
	where := "waiting for the new binary at " + m.bin.path + "."
	if m.bin.path == "" {
		where = "this TUI could not find its own binary, so it cannot restart itself."
	}
	s := "Agentbus upgrade in progress, " + where + "\n\n" + m.install.HintSentence() +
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
