package tui

import (
	"slices"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/ericfitz/agentbus/internal/bus"
)

// waitingState is the w overlay: the open tasks the human owns in any list,
// under this TUI's name or the configured one agents assign to.
type waitingState struct {
	tasks   []bus.OpenTask
	loaded  bool
	err     error
	cursor  int
	open    bool         // the cursor task's description is shown
	top     int          // preferred first line; waitingTop keeps the cursor in view
	confirm bus.OpenTask // the task space asked about; ID 0 for none
}

func (m *Model) openWaiting() tea.Cmd {
	m.mode = modeWaiting
	m.waiting = waitingState{}
	return m.waitingCmd()
}

func (m *Model) waitingCmd() tea.Cmd {
	c := m.c
	return func() tea.Msg {
		ts, err := c.b.OpenTasks("", c.as, c.cfg.TUIName)
		return waitingMsg{tasks: ts, err: err}
	}
}

// onWaiting takes a new read, keeping the cursor on the same task.
func (m *Model) onWaiting(msg waitingMsg) {
	w := &m.waiting
	w.loaded, w.err = true, msg.err
	if msg.err != nil {
		return
	}
	var id int64
	if w.cursor < len(w.tasks) {
		id = w.tasks[w.cursor].ID
	}
	w.tasks = msg.tasks
	if i := slices.IndexFunc(w.tasks, func(t bus.OpenTask) bool { return t.ID == id }); i >= 0 {
		w.cursor = i
		return
	}
	w.cursor, w.open = max(min(w.cursor, len(w.tasks)-1), 0), false
}

func (m *Model) updateWaiting(msg tea.Msg) tea.Cmd {
	k := keyString(msg)
	if k == "" {
		return nil
	}
	w := &m.waiting
	if t := w.confirm; t.ID != 0 {
		w.confirm = bus.OpenTask{}
		if k != "y" {
			return nil
		}
		// Draft id 0: a draft in a task list is neither saved nor dropped.
		human := m.c.cfg.TUIName
		return m.runTaskWrite(t.Channel, 0, func(b *bus.Bus, as string) error {
			cur, err := b.TaskGet(as, t.ID)
			if err != nil {
				return err
			}
			status := "completed"
			// Force only past the human's own other name: under --as, tui_name
			// may hold the task in a second agentbus TUI.
			_, err = b.TaskUpdate(as, bus.TaskPatch{ID: t.ID, Status: &status, Force: cur.Owner != as && cur.Owner == human})
			return err
		})
	}
	switch k {
	case "esc", "w":
		m.mode = modeNormal
		return nil
	case "?":
		return m.openHelp()
	}
	if len(w.tasks) == 0 {
		return nil
	}
	t := w.tasks[w.cursor]
	lines, lo, end := m.waitingLines()
	w.top = m.waitingTop(len(lines), lo, end)
	switch k {
	// up and down scroll through a description taller than the overlay
	// before they leave its task.
	case "up":
		if w.top > lo {
			w.top--
		} else if w.cursor > 0 {
			w.cursor, w.open = w.cursor-1, false
		}
	case "down":
		if w.top < end-m.waitingHeight() {
			w.top++
		} else if w.cursor < len(w.tasks)-1 {
			w.cursor, w.open = w.cursor+1, false
		}
	case "right":
		w.open = true
	case "left":
		w.open = false
	case " ":
		w.confirm = t
	case "enter":
		m.mode = modeNormal
		return m.jumpTo(bus.Message{Channel: t.Channel, MemoryID: &t.ID})
	}
	return nil
}

// waitingHeight is the number of body lines overlay shows.
func (m Model) waitingHeight() int {
	_, h := m.overlaySize()
	if m.toast != "" {
		h--
	}
	return h - 4
}

// waitingLines renders the overlay body; [lo, end) is the cursor task's
// block, with its list heading when it is the first in that list.
func (m Model) waitingLines() (lines []string, lo, end int) {
	th := m.theme
	dim := th.Style(th.Dim)
	w, _ := m.overlaySize()
	add := func(s string) { lines = append(lines, cut(s, w-4, "…")) }
	s := m.waiting
	switch {
	case s.err != nil:
		add(th.Style(th.Warn).Render("unavailable: " + strings.ReplaceAll(safeText(s.err.Error()), "\n", "; ")))
	case !s.loaded:
		add(dim.Render("loading…"))
	case len(s.tasks) == 0:
		add(dim.Render("nothing is waiting on you"))
	}
	for i, t := range s.tasks {
		start := len(lines)
		if i == 0 || t.Channel != s.tasks[i-1].Channel {
			add(th.Style(th.Tasks).Render(t.Channel))
		}
		mark, sel := taskPending, "  "
		if t.Status == "in_progress" {
			mark = taskInProgress
		}
		if i == s.cursor {
			sel = th.Style(th.Agent).Render(markSel + " ")
		}
		add(sel + mark + "#" + itoa(t.ID) + " " + safeLine(t.Subject))
		if i != s.cursor {
			continue
		}
		if s.open {
			desc := safeText(t.Description)
			if desc == "" {
				desc = dim.Render("no description")
			}
			desc += "\n" + m.updatedByLine(t.UpdatedBy, t.UpdatedAt)
			for _, l := range strings.Split(lipgloss.NewStyle().Width(w-8).Render(desc), "\n") {
				add("    " + l)
			}
		}
		lo, end = start, len(lines)
		if i == 0 {
			lo = 0 // keep an error line above the first row reachable
		}
	}
	return lines, lo, end
}

// waitingTop is the first body line shown: the preferred one, moved as
// little as needed to hold the cursor block, or to stay inside a block
// taller than the overlay.
func (m Model) waitingTop(n, lo, end int) int {
	v := m.waitingHeight()
	top := min(max(m.waiting.top, min(lo, end-v)), max(lo, end-v))
	return max(min(top, n-v), 0)
}

func (m Model) viewWaiting() string {
	lines, lo, end := m.waitingLines()
	top := m.waitingTop(len(lines), lo, end)
	lines = lines[top:]
	footer := m.hints("↑↓", "move", "→←", "details", "space", "done", "enter", "go to", "?", "help", "esc", "close")
	if id := m.waiting.confirm.ID; id != 0 {
		footer = m.theme.Style(m.theme.Warn).Render("mark task " + itoa(id) + " completed? y/n")
	}
	return m.overlay("waiting on you", m.theme.Tasks, strings.Join(lines, "\n"), footer)
}
