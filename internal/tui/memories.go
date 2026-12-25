package tui

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/ericfitz/agentbus/internal/bus"
)

// memView is the version shown for the cursor's memory row: revs are its
// revisions oldest first (bus.MemoryRevisions), idx the one shown. seq is
// the live row's seq, so a live edit (which gives the memory a new live
// seq) or a different cursor row no longer matches and the row shows its
// latest version again. revs is nil while the fetch is in flight.
type memView struct {
	seq  int64
	revs []bus.Message
	idx  int
}

// version returns the revision to show in place of row x, if one applies.
func (v memView) version(x bus.Message) (bus.Message, bool) {
	if v.revs == nil || v.seq != x.Seq {
		return bus.Message{}, false
	}
	return v.revs[v.idx], true
}

func isVersionKey(k string) bool {
	return k == "." || k == ","
}

// stepVersion moves the cursor memory row one version older (older=true,
// .) or newer (,), stopping at either end. The first older step
// fetches the revisions; revisionsMsg then applies it.
func (m *Model) stepVersion(older bool) tea.Cmd {
	r, ok := m.cursorRow()
	if !ok || bus.IsTaskChannel(m.selName()) || r.msg.MemoryID == nil {
		return nil
	}
	if m.mem.seq != r.msg.Seq {
		if !older {
			return nil // already on the latest version
		}
		m.mem = memView{seq: r.msg.Seq}
		c, id, seq := m.c, *r.msg.MemoryID, r.msg.Seq
		return func() tea.Msg {
			revs, err := c.b.MemoryRevisions(c.as, id)
			return revisionsMsg{seq: seq, revs: revs, err: err}
		}
	}
	if m.mem.revs == nil {
		return nil // fetch in flight
	}
	if older {
		m.mem.idx = max(m.mem.idx-1, 0)
	} else {
		m.mem.idx = min(m.mem.idx+1, len(m.mem.revs)-1)
	}
	m.refreshStream()
	return nil
}

// applyRevisions shows the version one older than the latest once the
// fetch that the first older step started arrives.
func (m *Model) applyRevisions(msg revisionsMsg) tea.Cmd {
	if msg.seq != m.mem.seq {
		return nil // stale: the cursor moved on
	}
	if msg.err != nil || len(msg.revs) == 0 {
		m.mem = memView{}
		if msg.err != nil {
			return m.showToast("memory: " + errText(msg.err))
		}
		return nil
	}
	m.mem.revs = msg.revs
	m.mem.idx = max(len(msg.revs)-2, 0)
	m.refreshStream()
	return nil
}

// memoryChannel reports whether ch is a memory-kind channel the rail lists
// that is not a task list (task rows carry no counters or flags).
func (m *Model) memoryChannel(ch string) bool {
	if bus.IsTaskChannel(ch) {
		return false
	}
	return slices.ContainsFunc(m.channels, func(c bus.Channel) bool { return c.Name == ch && c.Kind == "memory" })
}

// loadMemStats fetches ch's memory counters and flag state; nil unless ch is
// a memory channel.
func (m *Model) loadMemStats(ch string) tea.Cmd {
	if !m.memoryChannel(ch) {
		return nil
	}
	c := m.c
	return func() tea.Msg {
		st, err := c.b.ChannelMemoryStats(c.as, ch)
		return memStatsMsg{channel: ch, stats: st, err: err}
	}
}

// applyMemStats replaces the channel's stats; a failed load keeps the old
// ones.
func (m *Model) applyMemStats(msg memStatsMsg) tea.Cmd {
	if msg.err != nil {
		return m.showToast("memory stats: " + errText(msg.err))
	}
	m.memStats[msg.channel] = msg.stats
	m.refreshStream()
	return nil
}

// memLabel is a memory row's header label: the revision label rev, then the
// pruned state, the incorrect flag and the served and used counts (state
// first, so header truncation drops the counts first). Pruned and incorrect
// carry their icons. Without stats (ok false) it is rev unchanged.
func memLabel(rev string, st bus.MemoryStats, ok bool) string {
	if !ok {
		return rev
	}
	var parts []string
	if rev != "" {
		parts = append(parts, rev)
	}
	// State markers come before the counts so header truncation drops
	// the counts first.
	if st.PrunedAt != nil {
		reason := ""
		if st.PrunedReason != nil {
			reason = *st.PrunedReason
		}
		parts = append(parts, iconPruned+"pruned ("+reason+")")
	}
	if st.IncorrectAt != nil {
		by := ""
		if st.IncorrectBy != nil {
			by = *st.IncorrectBy
		}
		parts = append(parts, iconIncorrect+"incorrect by "+by+" "+strings.Join(strings.Fields(stamp(*st.IncorrectAt)), " "))
	}
	parts = append(parts, "served "+strconv.FormatInt(st.ServedCount, 10), "used "+strconv.FormatInt(st.UsedCount, 10))
	return strings.Join(parts, " · ")
}

// cursorMemory is the stream's cursor row when it is a memory of a memory
// channel (not a task list or a tag pane). The isTagPane check is defense in
// depth: a memory channel may be named "tags:...", but the rows of such a
// selection already fail the cursorRow lookup, so removing the check changes
// no behavior today (TestCursorMemoryRefusesTagPaneNamedChannel pins the
// outcome, not the guard).
func (m *Model) cursorMemory() (bus.Message, bool) {
	if m.pane() != paneStream || m.boardActive() || m.sessSel >= 0 || isTagPane(m.selName()) || !m.memoryChannel(m.selName()) {
		return bus.Message{}, false
	}
	r, ok := m.cursorRow()
	if !ok || r.msg.MemoryID == nil {
		return bus.Message{}, false
	}
	return r.msg, true
}

// memTitle is the subject or first line of x, cut to 40 columns.
func memTitle(x bus.Message) string {
	t := safeLine(x.Subject)
	if t == "" {
		t = strings.SplitN(safeText(x.Content), "\n", 2)[0]
	}
	return cut(t, 40, "…")
}

// memAction is what the memory confirm prompt will do after y.
type memAction int

const (
	// memActionNone is the zero value: no action chosen, never a delete.
	memActionNone memAction = iota
	memDelete
	memRestore
	memClearFlag
)

// askMemory opens the confirm prompt for action on the cursor memory. When
// the loaded stats show a restore or clear-flag cannot act, it toasts the
// error at once instead, without a prompt or a bus call. With no stats
// loaded for the row it prompts and lets the bus decide after y.
func (m *Model) askMemory(action memAction) tea.Cmd {
	r, ok := m.cursorMemory()
	if !ok {
		return nil
	}
	if m.memBusy {
		// One memory action at a time: a second key while the first call
		// (and its hook) is in flight is dropped, not queued.
		return m.showToast("a memory action is still running")
	}
	id := *r.MemoryID
	if st, loaded := m.memStats[r.Channel][id]; loaded {
		switch {
		case action == memRestore && st.PrunedAt == nil:
			return m.showToast(fmt.Sprintf("restore: memory #%d is not pruned", id))
		case action == memClearFlag && st.IncorrectAt == nil:
			return m.showToast(fmt.Sprintf("clear flag: memory #%d is not flagged incorrect", id))
		}
	}
	m.confirmMem.id, m.confirmMem.ch = id, r.Channel
	m.confirmMem.title = memTitle(r)
	m.confirmMem.action = action
	m.mode = modeConfirmMemory
	return nil
}

// updateConfirmMemory answers the memory prompt: y runs the action chosen
// by askMemory, any other key cancels.
func (m *Model) updateConfirmMemory(msg tea.Msg) tea.Cmd {
	k := keyString(msg)
	if k == "" {
		return nil
	}
	m.mode = modeNormal
	if k != "y" {
		return nil
	}
	id, ch, action := m.confirmMem.id, m.confirmMem.ch, m.confirmMem.action
	var run func(b *bus.Bus, as string) error
	switch action {
	case memRestore:
		run = func(b *bus.Bus, as string) error { return b.RestoreMemory(as, id) }
	case memClearFlag:
		run = func(b *bus.Bus, as string) error { return b.ClearMemoryIncorrect(as, id) }
	case memDelete:
		run = func(b *bus.Bus, as string) error { return b.DeleteMemoryAny(as, id) }
	default:
		return m.showToast(fmt.Sprintf("unknown memory action %d", action))
	}
	// The inspection hook runs inside the bus call and may be slow, so the
	// call runs off the update loop; memActionMsg applies the result.
	m.memBusy = true
	c := m.c
	return func() tea.Msg {
		b, cancel := c.acting()
		defer cancel()
		return memActionMsg{id: id, ch: ch, action: action, err: run(b, c.as)}
	}
}

// quit ends the TUI. A memory action still running off the update loop would
// be abandoned silently (close() ends the bus under it), so the first quit
// while memBusy or taskBusy only toasts; asking again quits anyway.
func (m *Model) quit() tea.Cmd {
	if (m.memBusy || m.taskBusy) && !m.quitWarned {
		m.quitWarned = true
		what := "a memory action"
		if !m.memBusy {
			what = "a task write"
		}
		return m.showToast(what + " is still running; quit again to abandon it")
	}
	return tea.Quit
}

// applyMemAction applies a finished restore, clear-flag or delete: the toast
// (error or hint), then the local state and stats reload that the old
// synchronous path did.
func (m *Model) applyMemAction(msg memActionMsg) tea.Cmd {
	m.memBusy = false
	id, ch := msg.id, msg.ch
	idStr := strconv.FormatInt(id, 10)
	switch msg.action {
	case memRestore:
		if msg.err != nil {
			return m.showToast("restore: " + errText(msg.err))
		}
		return tea.Batch(m.showHint("restored memory #"+idStr), m.loadMemStats(ch))
	case memClearFlag:
		if msg.err != nil {
			return m.showToast("clear flag: " + errText(msg.err))
		}
		return tea.Batch(m.showHint("cleared the incorrect flag on memory #"+idStr), m.loadMemStats(ch))
	case memDelete:
		if msg.err != nil {
			return m.showToast("delete: " + errText(msg.err))
		}
		m.msgs[ch] = slices.DeleteFunc(m.msgs[ch], func(x bus.Message) bool { return x.MemoryID != nil && *x.MemoryID == id })
		delete(m.memStats[ch], id)
		// The user may have moved to another pane since y: only the pane
		// that lost the row has a cursor to clamp (see the tasksMsg handler).
		if ch == m.selName() {
			if n := m.paneLen(ch); m.cursor >= n {
				m.cursor = n - 1
			}
		}
		m.refreshStream()
		return tea.Batch(m.showHint("deleted memory #"+idStr), m.loadMemStats(ch))
	}
	return m.showToast(fmt.Sprintf("unknown memory action %d", msg.action))
}

// confirmMemoryLine is the compose-row text while modeConfirmMemory is up.
func (m Model) confirmMemoryLine() string {
	c := m.confirmMem
	switch c.action {
	case memRestore:
		return m.theme.Style(m.theme.Warn).Render(fmt.Sprintf("restore memory #%d \"%s\"? agents will see it again · y yes  any other key no", c.id, c.title))
	case memClearFlag:
		return m.theme.Style(m.theme.Warn).Render(fmt.Sprintf("clear the incorrect flag on memory #%d \"%s\"? · y yes  any other key no", c.id, c.title))
	case memDelete:
		return m.theme.Style(m.theme.Error).Render(fmt.Sprintf("delete memory #%d \"%s\" PERMANENTLY? no undo · y yes  any other key no", c.id, c.title))
	}
	// An unknown action gets a neutral line; y then toasts "unknown memory
	// action" and runs nothing (see updateConfirmMemory).
	return m.theme.Style(m.theme.Warn).Render(fmt.Sprintf("unknown memory action %d on memory #%d · any key cancels", c.action, c.id))
}

// dimKeepingIcon renders s in one dim style, dropping its own colors, but
// leaves the pruned icon as iconPruned so its cursor escapes (see
// wastebasketIcon) survive the strip.
func dimKeepingIcon(dim lipgloss.Style, s string) string {
	// Match the icon without its trailing space: a cut that drops only the
	// space still gets the cursor escapes back.
	icon := strings.TrimSuffix(iconPruned, " ")
	return strings.Replace(dim.Render(ansi.Strip(s)), ansi.Strip(icon), icon, 1)
}
