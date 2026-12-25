package tui

import (
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/ericfitz/agentbus/internal/bus"
)

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// senderName renders an envelope's sender for display: "bus" for the empty
// sender a tick reclaim writes (design: "the TUI shows it as bus"), else the
// sender as-is.
func senderName(s string) string {
	if s == "" {
		return "bus"
	}
	return s
}

func fmtBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%d MiB", n>>20)
	default:
		return fmt.Sprintf("%d KiB", n>>10)
	}
}

// clock renders a message time as HH:MM for today, else "Sep 7".
func clock(ms int64) string {
	t := time.UnixMilli(ms).Local()
	if y, m, d := t.Date(); y == time.Now().Year() && m == time.Now().Month() && d == time.Now().Day() {
		return t.Format("15:04")
	}
	return t.Format("Jan 2")
}

// stamp renders a message time as "YYYY-MM-DD HH:MM:SS"; today's date is
// replaced by "(today)" padded to the same ten columns so times line up.
func stamp(ms int64) string {
	t := time.UnixMilli(ms).Local()
	date := t.Format("2006-01-02")
	if now := time.Now(); t.Year() == now.Year() && t.YearDay() == now.YearDay() {
		date = "(today)   "
	}
	return date + " " + t.Format("15:04:05")
}

// agentLabel is an identity with its rail icon and color: the TUI's own
// name in the user color, everyone else (and the empty tick sender, shown
// as bus) in the agent color.
func (m Model) agentLabel(name string) string {
	if name == m.c.as {
		return m.senderIcon(name) + m.theme.Style(m.theme.User).Render(name)
	}
	return m.senderIcon(name) + m.theme.Style(m.theme.Agent).Render(senderName(name))
}

// senderIcon is name's icon drawn in its color: the person icon for a
// human (isHuman), the gear for an agent; the user color for the TUI's own
// identity, the agent color for everyone else. The gear's CSI erase/cursor
// escapes sit inside the styled run, which lipgloss and ansi measure as
// zero width, so styling never shifts a column.
func (m Model) senderIcon(name string) string {
	if name == m.c.as {
		return m.theme.Style(m.theme.User).Render(iconUser)
	}
	if m.isHuman(name) {
		return m.theme.Style(m.theme.Agent).Render(iconUser)
	}
	return m.theme.Style(m.theme.Agent).Render(iconAgent)
}

// isHuman reports whether name is a person rather than an agent: the TUI's
// own identity, or a live session registered from a TUI (context tui, which
// MCP register refuses to agents).
func (m Model) isHuman(name string) bool {
	if name == m.c.as {
		return true
	}
	for _, s := range m.status.Sessions {
		if s.Sender == name && s.Context == bus.TUIContext {
			return true
		}
	}
	return false
}

// channelLabel is a message's recipient: the agent for a dm/ inbox, else
// the full channel name with its kind icon in chanStyle's color. A channel
// not (yet) in the rail is drawn as chat.
func (m Model) channelLabel(name string) string {
	if owner, ok := strings.CutPrefix(name, bus.DMPrefix); ok {
		return m.agentLabel(owner)
	}
	ch := bus.Channel{Name: name, Kind: "ordinary"}
	for _, c := range m.channels {
		if c.Name == name {
			ch = c
		}
	}
	icon := iconChat
	switch {
	case bus.IsTaskChannel(name):
		icon = iconTasks
	case ch.Kind == "memory":
		icon = iconMem
	}
	return m.chanStyle(ch).Render(icon + name)
}

// tagChips renders tags as " tag " chips on the tag color, one space apart.
// When the background alone emits no escape (tag is "default", or lipgloss
// is on its no-color profile) a chip would be invisible, so they fall back
// to dim "#tag" words.
func (m Model) tagChips(tags []string) string {
	if len(tags) == 0 {
		return ""
	}
	chip := lipgloss.NewStyle().Background(m.theme.Tag).Foreground(chipText(m.theme.Tag))
	parts := make([]string, len(tags))
	if lipgloss.NewStyle().Background(m.theme.Tag).Render("x") == "x" {
		for i, t := range tags {
			parts[i] = "#" + t
		}
		return m.theme.Style(m.theme.Dim).Render(strings.Join(parts, " "))
	}
	for i, t := range tags {
		parts[i] = chip.Render(" " + t + " ")
	}
	return strings.Join(parts, " ")
}

// chipText is the chip foreground on tag background bg: black on the light
// ANSI colors, bright white on the rest.
func chipText(bg lipgloss.TerminalColor) lipgloss.Color {
	switch bg {
	case lipgloss.Color("3"), lipgloss.Color("6"), lipgloss.Color("7"), lipgloss.Color("10"), lipgloss.Color("11"), lipgloss.Color("14"), lipgloss.Color("15"):
		return lipgloss.Color("0")
	}
	return lipgloss.Color("15")
}

// header is a message's first line: timestamp, sender → recipient, memory
// revision indicator (rev, when set), tag chips. In the pane of the
// message's own channel the recipient is dropped (it is the pane); a dm/ recipient names an agent, so it stays, as it does
// in mixed panes (tags). It never wraps: past avail columns the chips are cut
// first (dropped under four columns), then the whole line, indicator
// included, is cut with an ellipsis, with no cursor escape past it.
func (m Model) header(x bus.Message, viewed, rev string, stampStyle lipgloss.Style, avail int) string {
	head := stampStyle.Render(stamp(x.CreatedAt)) + "  " + m.agentLabel(x.Sender)
	if x.Channel != viewed || strings.HasPrefix(x.Channel, bus.DMPrefix) {
		head += iconArrow + m.channelLabel(x.Channel)
	}
	if rev != "" {
		head += "  " + m.theme.Style(m.theme.Mem).Render(rev)
	}
	if chips := m.tagChips(x.Tags); chips != "" {
		if room := avail - lipgloss.Width(head) - 2; room >= lipgloss.Width(chips) {
			head += "  " + chips
		} else if room >= 4 {
			head += "  " + ansi.Truncate(chips, room, "…")
		}
	}
	if lipgloss.Width(head) > avail {
		head = cut(head, avail, "…")
	}
	return head
}

// cut is ansi.Truncate(s, w, tail) for one line, except that past the cut
// only SGR escapes are kept. ansi.Truncate keeps the escapes of every glyph
// it drops, and with the gear's or stopwatch's glyph gone its CSI 1C would
// move the cursor a column past w, which lipgloss counts as zero width. SGR
// stays so styles still close.
func cut(s string, w int, tail string) string {
	if ansi.StringWidth(s) <= w {
		return s
	}
	room := w - ansi.StringWidth(tail)
	var b strings.Builder
	done := false
	state := byte(ansi.NormalState)
	for rest := s; rest != ""; {
		seq, width, n, next := ansi.DecodeSequence(rest, state, nil)
		state, rest = next, rest[n:]
		switch {
		case strings.HasPrefix(seq, "\x1b"):
			if !done || strings.HasPrefix(seq, "\x1b[") && strings.HasSuffix(seq, "m") {
				b.WriteString(seq)
			}
		case done:
		case width <= room:
			b.WriteString(seq)
			room -= width
		default:
			done = true
			if room >= 0 {
				b.WriteString(tail)
			}
		}
	}
	return b.String()
}

// safeText makes agent-written multi-line text safe to draw: every rune
// bus.UnsafeLineRune refuses is dropped but newline and tab (the zero-width
// joiner of emoji sequences is not one of them), and invalid UTF-8 becomes
// U+FFFD. Apply it before any styling; stored text is not changed.
func safeText(s string) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && bus.UnsafeLineRune(r) {
			return -1
		}
		return r
	}, s)
}

// safeLine is safeText on one trimmed line, for a subject; "" when nothing
// visible is left, so the caller can fall back to the content.
func safeLine(s string) string {
	return strings.TrimSpace(strings.NewReplacer("\n", " ", "\t", " ").Replace(safeText(s)))
}

// rowLine is a collapsed row's one text line: the subject, else the
// content's first line, cut to avail columns with an ellipsis. hasBody
// reports whether the content holds anything that line doesn't show: any
// content under a subject, a second line, or a first line that was cut.
func rowLine(x bus.Message, avail int) (line string, hasBody bool) {
	if subj := safeLine(x.Subject); subj != "" {
		return ansi.Truncate(subj, avail, "…"), x.Content != ""
	}
	first, rest, _ := strings.Cut(safeText(x.Content), "\n")
	line = ansi.Truncate(first, avail, "…")
	return line, rest != "" || line != first
}

func (m Model) showLeft() bool { return m.width >= 60 }

const (
	railMin  = 16   // channel names stay readable at the 60-column minimum
	railStep = 2    // columns a < or > press moves the divider
	railMax  = 1000 // the largest saved width config accepts
	// streamMin is the narrowest messages pane the rail may leave.
	streamMin = 40
)

// railWidth is the left column. Until the user resizes it (< and >, saved as
// tui_rail_width) it is a fifth of the screen; either way it is clamped to
// [railMin, width-streamMin-1], the floor winning on a narrow terminal.
func (m Model) railWidth() int {
	w := m.width / 5
	if m.c != nil && m.c.cfg.TUIRailWidth > 0 {
		w = m.c.cfg.TUIRailWidth
	}
	return min(max(w, railMin), max(m.width-streamMin-1, railMin))
}

// Rail icons. Each carries U+FE0F so the terminal draws the color emoji
// even when its monospace font has its own glyph at that codepoint. These
// are vars, not consts: LoadIcons overwrites them per cfg.Icons.
var (
	iconChat  = "\U0001F4AC\uFE0F " // speech balloon
	iconMem   = "\U0001F4BE\uFE0F " // floppy disk
	iconAgent = gearIcon            // gear; per OS, see icons_unix.go and icons_windows.go
	iconUser  = "\U0001F9D1\uFE0F " // adult
	iconIdle  = "\U0001F4A4\uFE0F " // sleeping sign
	iconTasks = "\U0001F4CB\uFE0F " // clipboard; Wide like chat and memory, so no CSI trick
	iconArrow = " \u2192 "          // rightwards arrow; ambiguous width, 1 column in Western setups
	iconError = "\u2717 "           // ballot X, the toast and overlay-footer error prefix

	iconPruned    = wastebasketIcon // wastebasket; per OS, see icons_unix.go and icons_windows.go
	iconIncorrect = "\u274C "       // cross mark (red X), a memory flagged incorrect
)

// statusIcons are the agent status icons, in statusIconTags order; iconVars
// points at them so LoadIcons and icon_map reach them as status_<tag>.
var statusIcons = [8]string{
	"\U0001F4A4\uFE0F ", // idle: sleeping sign
	"\U0001F4DD\uFE0F ", // planning: memo
	"\U0001F528\uFE0F ", // implementing: hammer
	"\U0001F50D\uFE0F ", // reviewing: magnifying glass
	"\u23F3\uFE0F ",     // waiting: hourglass with flowing sand
	"\u26D4\uFE0F ",     // blocked: no entry
	"\U0001F64B\uFE0F ", // needs-human: person raising hand
	"\u23FB  ",          // offline: power symbol; narrow, so two spaces keep the 3-column layout
}

// statusIconTags names the statusIcons slots: the settable tags, then offline.
var statusIconTags = append(append([]string{}, bus.SettableStatusTags...), bus.StatusOffline)

// statusIcon is the icon for a status tag; "" (a live agent that never set
// a status) and any unknown tag show the plain agent icon.
func statusIcon(tag string) string {
	if i := slices.Index(statusIconTags, tag); i >= 0 {
		return statusIcons[i]
	}
	return iconAgent
}

// Task status marks. The stopwatch U+23F1 is text-presentation by default
// (like the gear) and carries U+FE0F for the color glyph; per OS like the
// gear, see icons_unix.go and icons_windows.go.
var (
	taskPending    = "\u2B1C "     // white large square (not started)
	taskInProgress = stopwatchIcon // stopwatch
	taskCompleted  = "\u2705 "     // white heavy check mark
)

// View is the frame with safeFrame applied: names, status text and context
// are drawn at many sites, and one stored before the bus refused bidi
// characters may still hold them.
func (m Model) View() string { return safeFrame(m.view()) }

// safeFrame drops from a finished frame every rune bus.UnsafeLineRune refuses
// but newline, tab and the escape that starts the frame's own styling. Agent
// text that could hold an escape goes through safeText first.
func safeFrame(s string) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && r != '\x1b' && bus.UnsafeLineRune(r) {
			return -1
		}
		return r
	}, s)
}

func (m Model) view() string {
	if m.width == 0 {
		return ""
	}
	switch m.mode {
	case modeSearch:
		return m.viewSearch()
	case modeHealth:
		return m.viewHealth()
	case modeMetrics:
		return m.viewMetrics()
	case modeWaiting:
		return m.viewWaiting()
	case modeHelp:
		return m.viewHelp()
	case modeAssign:
		return m.viewAssign()
	case modeUpgrade:
		return m.viewUpgrade()
	case modeUpgradeFinal:
		return m.viewUpgradeFinal()
	}
	dim := m.theme.Style(m.theme.Dim)
	header := m.renderHeader()
	center := lipgloss.JoinVertical(lipgloss.Left, header, m.stream.View())
	body := center
	if m.showLeft() {
		border := strings.TrimRight(strings.Repeat(dim.Render("│")+"\n", m.stream.Height+1), "\n")
		body = lipgloss.JoinHorizontal(lipgloss.Top, m.renderRails(), border, center)
	}
	parts := []string{body, dim.Render(strings.Repeat("─", m.width))}
	if m.replyTo != nil {
		parts = append(parts, m.renderReplyBanner())
	}
	parts = append(parts, m.renderCompose())
	if m.toast != "" {
		parts = append(parts, m.toastLine())
	}
	parts = append(parts, m.renderStatusBar())
	out := lipgloss.JoinVertical(lipgloss.Left, parts...)
	return lipgloss.NewStyle().Background(m.theme.BG).Foreground(m.theme.Text).Width(m.width).MaxHeight(m.height).Render(out)
}

// toastLine renders the toast: an error in red with the ✗ prefix, or a
// hint (draft guidance) in the text color with no prefix.
func (m Model) toastLine() string {
	if m.toastHint {
		return m.theme.Style(m.theme.Text).Render(m.toast)
	}
	return m.theme.Style(m.theme.Error).Render(iconError + m.toast)
}

// chanStyle is the color a channel's name is drawn in everywhere: task
// lists in the tasks color, other memory channels in the memory color, a DM inbox in the user color for the TUI's
// own inbox and the agent color for anyone else's, chat channels in the
// agent color.
func (m Model) chanStyle(c bus.Channel) lipgloss.Style {
	switch {
	case bus.IsTaskChannel(c.Name):
		return m.theme.Style(m.theme.Tasks)
	case c.Kind == "memory":
		return m.theme.Style(m.theme.Mem)
	case c.Name == bus.DMChannel(m.c.as):
		return m.theme.Style(m.theme.User)
	default:
		return m.theme.Style(m.theme.Agent)
	}
}

func (m Model) renderHeader() string {
	if m.boardActive() {
		// "sessions" in the agent color, as other headers color their channel.
		return cut(m.theme.Style(m.theme.Agent).Render("sessions")+fmt.Sprintf(" · %d agents · sort %s", len(m.board), m.boardSortMode()), m.stream.Width, "…")
	}
	ch := m.selected()
	if ch == nil {
		// An offline identity may have no DM inbox yet: its row is still
		// selectable, so title it from the name rather than as an empty bus.
		if names := m.sessionNames(); m.sessSel >= 0 && m.sessSel < len(names) {
			n := names[m.sessSel]
			return cut("@"+n+" · direct"+m.statusSuffix(n), m.stream.Width, "…")
		}
		return m.theme.Style(m.theme.Dim).Render("no channels yet · c to create one")
	}
	var s string
	tail := ""
	switch {
	case isTagPane(ch.Name):
		s = m.tagChips(tagPaneSet(ch.Name)) + fmt.Sprintf(" · %d messages", len(m.rows(ch.Name)))
	case strings.HasPrefix(ch.Name, bus.DMPrefix):
		owner, _ := strings.CutPrefix(ch.Name, bus.DMPrefix)
		st := ""
		if m.sessSel >= 0 {
			// The status leads the counts so a narrow header cuts the counts first.
			st, tail = m.statusSuffix(owner), "…"
		}
		s = fmt.Sprintf("%s%s · direct · %d unread · %d messages", m.senderIcon(owner)+m.chanStyle(*ch).Render("@"+owner), st, m.unread(ch.Name), ch.Messages)
	default:
		s = fmt.Sprintf("%s · %d unread · %d messages", m.channelLabel(ch.Name), m.unread(ch.Name), ch.Messages)
	}
	if m.status.Notice != "" {
		s += "   " + m.theme.Style(m.theme.Warn).Render("! capacity: "+m.status.Notice)
	}
	// Cut a long notice instead of Width's word-wrap, which would add a row
	// and push the status bar off the bottom of the screen; cut, not
	// MaxWidth, so a DM title's gear never leaves its cursor escape behind.
	return cut(s, m.stream.Width, tail)
}

// statusOf is the board entry for name; ok is false when the board does not
// list it. A live agent that never set a status has an empty Tag.
func (m *Model) statusOf(name string) (bus.BoardEntry, bool) {
	for _, e := range m.board {
		if e.Identity == name {
			return e, true
		}
	}
	return bus.BoardEntry{}, false
}

// statusSuffix is " · icon tag · text · problem" for name, or "" when it has
// no status. Callers cut the result by display width.
func (m *Model) statusSuffix(name string) string {
	e, ok := m.statusOf(name)
	if !ok || e.Tag == "" {
		return ""
	}
	s := " · " + strings.TrimRight(statusIcon(e.Tag), " ") + " " + e.Tag
	if e.Text != "" {
		s += " · " + e.Text
	}
	if e.Problem != "" {
		s += " · " + e.Problem
	}
	return s
}

// Rail sections, top to bottom. railTop holds each one's scroll offset.
// m.channels holds sections secChannels..secTags contiguously, in this
// order (setChannels sorts them so); sessions are not in m.channels.
const (
	secChannels = iota
	secMemories
	secTasks
	secTags
	secSessions
	railSections
)

// railFixed is the number of rail rows outside the sections' items: one
// heading per section, plus, when the blank separators are drawn, the blank
// row before each heading after the first.
func railFixed(blanks bool) int {
	if blanks {
		return 2*railSections - 1
	}
	return railSections
}

// railHeadings are the section headings, indexed by section.
var railHeadings = [railSections]string{"channels", "memories", "tasks", "tags", "sessions"}

// channelSection is the rail section a channel row belongs to. Task lists
// are memory-kind on the bus, so they are classified before memories.
func channelSection(c bus.Channel) int {
	switch {
	case isTagPane(c.Name):
		return secTags
	case bus.IsTaskChannel(c.Name):
		return secTasks
	case c.Kind == "memory":
		return secMemories
	}
	return secChannels
}

// shortName is name as a rail row shows it: without the section's kind
// prefix (general/, memory/, tasks/). The bare names and every other
// section's names are shown in full.
func shortName(name string, sec int) string {
	prefix := ""
	switch sec {
	case secChannels:
		prefix = "general/"
	case secMemories:
		prefix = "memory/"
	case secTasks:
		prefix = bus.TaskPrefix
	}
	if s, ok := strings.CutPrefix(name, prefix); ok && prefix != "" && s != "" {
		return s
	}
	return name
}

// railLabels maps each channel name to the label its rail row shows: the
// short name, unless another row in the same section would show the same
// one (ordinary "agentbus" next to "general/agentbus"), in which case both
// show their full names.
func (m Model) railLabels() map[string]string {
	type key struct {
		sec   int
		short string
	}
	count := map[key]int{}
	for _, c := range m.channels {
		sec := channelSection(c)
		count[key{sec, shortName(c.Name, sec)}]++
	}
	labels := make(map[string]string, len(m.channels))
	for _, c := range m.channels {
		sec := channelSection(c)
		if s := shortName(c.Name, sec); count[key{sec, s}] == 1 {
			labels[c.Name] = s
		} else {
			labels[c.Name] = c.Name
		}
	}
	return labels
}

// sectionRange is the slice [lo, hi) of m.channels that section sec
// (secChannels..secTags) occupies.
func (m Model) sectionRange(sec int) (lo, hi int) {
	lo = slices.IndexFunc(m.channels, func(c bus.Channel) bool { return channelSection(c) >= sec })
	if lo < 0 {
		return len(m.channels), len(m.channels)
	}
	hi = lo
	for hi < len(m.channels) && channelSection(m.channels[hi]) == sec {
		hi++
	}
	return lo, hi
}

// railLayout splits rows (the whole rail's height) among the sections of n
// items each. A section gets every row it needs when they all fit; otherwise
// each gets room for at least two items -- four rows, so both scroll arrows
// fit too -- and what is left goes round-robin to the sections still short.
// When those floors do not fit, it degrades in order: first the blank rows
// between sections go (blanks false; the headings still separate them), then
// the floor shrinks to one item plus one combined scroll row (compact true,
// two rows). A collapsed section or an empty one has budget 0 and keeps
// only its heading. On a screen too short even for that, the rail's own
// MaxHeight clips the bottom.
func railLayout(rows int, n [railSections]int, collapsed [railSections]bool) (b [railSections]int, blanks, compact bool) {
	floors := func(per int) (f [railSections]int, sum int) {
		for i := range n {
			if !collapsed[i] {
				f[i] = min(n[i], per)
				sum += f[i]
			}
		}
		return f, sum
	}
	for _, try := range []struct {
		blanks, compact bool
		per             int
	}{{true, false, 4}, {false, false, 4}, {false, true, 2}} {
		fixed := railFixed(try.blanks)
		f, sum := floors(try.per)
		b, blanks, compact = f, try.blanks, try.compact
		if rows-fixed >= sum {
			left := rows - fixed - sum
			for left > 0 {
				grew := false
				for i := range n {
					if left > 0 && !collapsed[i] && b[i] < n[i] {
						b[i]++
						left--
						grew = true
					}
				}
				if !grew {
					break
				}
			}
			return b, blanks, compact
		}
	}
	return b, blanks, compact
}

// railWindow is the slice [top, end) of n items drawn in budget rows. When
// they do not all fit, an arrow row above (items hidden before top) and one
// below (items hidden from end) each take a row of the budget; in compact
// mode one row carries both arrows, so any hidden items cost a single row.
// top starts from the section's previous offset and moves as little as it
// takes to show sel (-1 when the selection is in another section), so
// stepping past the last shown item scrolls the list by one; it never
// leaves empty rows under the last item.
func railWindow(n, budget, top, sel int, compact bool) (int, int) {
	if n <= budget {
		return 0, n
	}
	end := func(t int) int {
		if compact {
			return min(t+max(budget-1, 1), n)
		}
		k := budget
		if t > 0 {
			k-- // the up arrow
		}
		if t+k < n {
			k-- // the down arrow
		}
		return min(t+max(k, 1), n)
	}
	top = min(max(top, 0), n-1)
	if sel >= 0 && sel < n {
		top = min(top, sel)
		for sel >= end(top) {
			top++
		}
	}
	for top > 0 && end(top-1) == n {
		top--
	}
	return top, end(top)
}

// railSpan is one section's place in the rail: its item count, the selected
// item's index in it (-1 if the selection is elsewhere), and the window
// railWindow picked.
type railSpan struct {
	n, sel, top, end int
	collapsed        bool // only the heading is drawn; top and end are unused
}

// railSpans lays the five sections out for the current height and
// selection, scrolling each from its saved offset (railTop). blanks and
// compact are railLayout's: whether separator rows are drawn and whether
// scroll arrows share one row.
func (m Model) railSpans() (s [railSections]railSpan, blanks, compact bool) {
	var n [railSections]int
	for sec := secChannels; sec <= secTags; sec++ {
		lo, hi := m.sectionRange(sec)
		s[sec] = railSpan{n: hi - lo, sel: -1}
		if m.headSel < 0 && m.sessSel < 0 && m.sel >= lo && m.sel < hi {
			s[sec].sel = m.sel - lo
		}
	}
	s[secSessions] = railSpan{n: len(m.sessionNames()), sel: -1}
	if m.headSel < 0 {
		s[secSessions].sel = m.sessSel
	}
	for i := range s {
		n[i] = s[i].n
		s[i].collapsed = m.collapsed[i]
	}
	b, blanks, compact := railLayout(m.stream.Height+1, n, m.collapsed)
	for i := range s {
		if !s[i].collapsed {
			s[i].top, s[i].end = railWindow(s[i].n, b[i], m.railTop[i], s[i].sel, compact)
		}
	}
	return s, blanks, compact
}

// scrollRail saves each section's scroll offset after an update, so the next
// selection move scrolls from where the list is drawn now.
func (m *Model) scrollRail() {
	spans, _, _ := m.railSpans()
	for i, s := range spans {
		m.railTop[i] = s.top
	}
}

// renderRails draws the left column: the channels, memories and tasks, the
// followed tag sets, and the session list, each under its heading and always
// shown; an empty or collapsed section is only its heading. A section longer than its
// share of the stream's height scrolls (see railLayout and railWindow),
// with a dim arrow row above or below for the items out of view. Every row
// is one line, cut with a trailing ellipsis to the rail's width -- the
// selected one too, since the header over the stream names it in full.
// Never Style.Width alone: it word-wraps overlong content instead of
// clipping it, which would grow the rail past the stream's height and push
// the rows below it (the compose line, the status bar) off the bottom of
// the screen.
func (m Model) renderRails() string {
	th := m.theme
	dim := th.Style(th.Dim)
	rail := m.railWidth()
	// Focus as pane() reports it: a rail row selected while the stream or
	// compose has focus takes the inactive selection color, so the one blue
	// row on screen is the one the arrow keys move.
	focus := m.pane()
	spans, blanks, compact := m.railSpans()
	labels := m.railLabels()
	var b strings.Builder
	// heading draws section sec's heading row: the glyph for its state, the
	// name, and when collapsed its item count and unread total. Selected, it
	// takes the one highlight on screen.
	heading := func(sec int, s railSpan) string {
		text := markOpen + " " + railHeadings[sec]
		if s.collapsed {
			info := strconv.Itoa(s.n)
			if u := m.sectionUnread(sec); u > 0 {
				info += ", " + strconv.Itoa(u) + " unread"
			}
			text = markSel + " " + railHeadings[sec] + " (" + info + ")"
		}
		if m.headSel == sec {
			return th.RailSel(focus == paneChannels, cut(text, rail, "…"), rail)
		}
		return cut(dim.Render(text), rail, "…")
	}
	// list writes one section's heading and window of rows; row(i) draws
	// item i unselected.
	list := func(sec int, focused bool, row func(i int) string) {
		s := spans[sec]
		if sec > secChannels && blanks {
			b.WriteString("\n")
		}
		b.WriteString(heading(sec, s) + "\n")
		if s.collapsed {
			return // railWindow would still show an item for budget 0
		}
		if !compact && s.top > 0 {
			b.WriteString(cut(dim.Render(fmt.Sprintf(" ▲ %d more", s.top)), rail, "…") + "\n")
		}
		for i := s.top; i < s.end; i++ {
			line := row(i)
			if i == s.sel {
				line = th.RailSel(focused, cut(markSel+line, rail, "…"), rail)
			} else {
				line = cut(" "+line, rail, "…")
			}
			b.WriteString(line + "\n")
		}
		switch {
		case compact && (s.top > 0 || s.end < s.n):
			// One row under the items carries both arrows.
			var parts []string
			if s.top > 0 {
				parts = append(parts, fmt.Sprintf("▲%d", s.top))
			}
			if s.end < s.n {
				parts = append(parts, fmt.Sprintf("▼%d", s.n-s.end))
			}
			b.WriteString(cut(dim.Render(" "+strings.Join(parts, " ")+" more"), rail, "…") + "\n")
		case s.end < s.n:
			b.WriteString(cut(dim.Render(fmt.Sprintf(" ▼ %d more", s.n-s.end)), rail, "…") + "\n")
		}
	}

	// chanRow draws the channel at index i of m.channels: its glyph, short
	// name, unread count and markers.
	chanRow := func(i int) string {
		c := m.channels[i]
		mark := iconChat
		switch channelSection(c) {
		case secTasks:
			mark = iconTasks
		case secMemories:
			mark = iconMem
		}
		line := m.chanStyle(c).Render(mark + labels[c.Name])
		if n := m.unread(c.Name); n > 0 {
			line += " " + th.Style(th.Agent).Render(strconv.Itoa(n))
		}
		if m.taskChannelIdle(c) {
			line += " " + iconIdle
		}
		if !m.c.isSubscribed(c.Name) {
			line += dim.Render(" (off)")
		}
		return line
	}
	for _, sec := range []int{secChannels, secMemories, secTasks} {
		lo, _ := m.sectionRange(sec)
		list(sec, focus == paneChannels, func(i int) string { return chanRow(lo + i) })
	}
	tagLo, _ := m.sectionRange(secTags)
	list(secTags, focus == paneChannels, func(i int) string {
		return m.tagChips(tagPaneSet(m.channels[tagLo+i].Name))
	})

	live := map[string]bus.Session{}
	for _, s := range m.status.Sessions {
		live[s.Sender] = s
	}
	names := m.sessionNames()
	list(secSessions, focus == paneSessions, func(i int) string {
		n := names[i]
		var row string
		if s, ok := live[n]; ok {
			ctx, name := s.Context, th.Style(th.Agent).Render(n)
			if n == m.c.as {
				ctx, name = "you", th.Style(th.User).Render(n)
			}
			icon := m.senderIcon(n)
			if e, ok := m.statusOf(n); ok && e.Tag != "" {
				icon = m.theme.Style(m.theme.Agent).Render(statusIcon(e.Tag))
			}
			row = icon + name
			// The repo is noise when the agent is named after it (#32).
			if ctx != "" && ctx != n {
				row += " " + dim.Render("("+ctx+")")
			}
		} else {
			// A board-only offline identity was never seen live this run:
			// age it from its last status instead of the zero time.
			age := ""
			if at, seen := m.sessionsSeen[n]; seen {
				age = bus.ShortAge(time.Since(at))
			} else if e, ok := m.statusOf(n); ok {
				age = bus.ShortAge(time.Since(time.UnixMilli(e.SetAt)))
			}
			icon := iconIdle
			if _, ok := m.statusOf(n); ok {
				icon = statusIcon(bus.StatusOffline)
			}
			row = icon + dim.Render(strings.TrimSpace(n+" "+age))
		}
		if c := m.unread(bus.DMChannel(n)); c > 0 {
			row += " " + th.Style(th.Agent).Render(strconv.Itoa(c))
		}
		return row
	})
	col := strings.TrimSuffix(b.String(), "\n")
	return lipgloss.NewStyle().Width(rail).MaxHeight(m.stream.Height + 1).Render(col)
}

// taskChannelIdle reports whether c is a task channel whose last activity
// (ADR 0013) is older than TaskIdleHours; 0 disables the marker, and a
// standing list is never idle.
func (m Model) taskChannelIdle(c bus.Channel) bool {
	if !bus.IsTaskChannel(c.Name) || c.Standing || c.LastActivity == 0 {
		return false
	}
	idle := m.c.cfg.TaskIdleHours
	return idle > 0 && time.Now().UnixMilli()-c.LastActivity > int64(idle)*3_600_000
}

func shortDur(d time.Duration) string {
	if d < time.Hour {
		return strconv.Itoa(int(d.Minutes())) + "m"
	}
	return strconv.Itoa(int(d.Hours())) + "h"
}

// renderStream draws the selected channel's messages, oldest first, with the
// "new" divider after the last seen message, "n evicted" dividers where the
// bus reported gaps, and the normal-mode cursor row highlighted. Each message
// is a header line (timestamp, sender, → recipient unless it is this channel, tag chips) followed by
// its row line (subject or first line) or, when opened, its body, at the
// row's depth.
func (m *Model) renderStream() string {
	th := m.theme
	dim := th.Style(th.Dim)
	ch := m.selName()
	m.cursorLine = -1
	if m.boardActive() {
		if m.boardState.history != "" {
			return m.renderHistory(m.stream.Width, m.stream.Height)
		}
		return m.renderBoard(m.stream.Width, m.stream.Height)
	}
	if ch == "" {
		return ""
	}
	if bus.IsTaskChannel(ch) {
		return m.renderTasks(ch)
	}
	// A dm/X pane also shows X's outgoing messages (#4), so emptiness is
	// judged on the merged rows, not the inbox alone.
	if len(m.paneMsgs(ch)) == 0 {
		return dim.Render("no messages yet in " + ch + " · type below to send the first")
	}
	w := max(m.stream.Width, 20)
	divider := func(label string) string {
		side := strings.Repeat("─", max((w-len(label)-2)/2, 1))
		return dim.Render(side + " " + label + " " + side)
	}
	gaps := append([]bus.Gap{}, m.gaps[ch]...)
	sort.Slice(gaps, func(i, j int) bool { return gaps[i].From < gaps[j].From })
	var b strings.Builder
	lineNum := 0
	// Threads reorder messages, so a seq range no longer maps to one place
	// in the stream: evicted gaps are listed at the top.
	for _, g := range gaps {
		b.WriteString(divider(itoa(g.To-g.From+1)+" evicted") + "\n")
		lineNum++
	}
	newShown := m.divider < 0
	cursorDepth := -1 // the cursor row's depth while its shown replies follow
	for i, r := range m.rows(ch) {
		if cursorDepth >= 0 && r.depth <= cursorDepth {
			cursorDepth = -1
		}
		x := r.msg
		if !newShown && r.depth == 0 && r.newest > m.divider {
			b.WriteString(divider("new") + "\n")
			lineNum++
			newShown = true
		}
		selected := i == m.cursor && m.mode == modeNormal
		// On the selected row every dim segment (timestamp, marker, summary)
		// takes the text color so it stays readable on the selection
		// background; chips keep their own background.
		rowDim, stampStyle := dim, th.Style(th.Stamp)
		if selected {
			rowDim, stampStyle = th.Style(th.Text), th.Style(th.Text)
		}
		avail := m.rowAvail(r.depth)
		label := ""
		if x.MemoryID != nil && x.Revision != nil && *x.Revision > 1 {
			label = "r" + itoa(*x.Revision)
		}
		if v, ok := m.mem.version(x); ok {
			x.Sender, x.CreatedAt, x.Subject, x.Content = v.Sender, v.CreatedAt, v.Subject, v.Content
			// The shown version's own revision number, not its position:
			// replaced revisions are purged after tombstone_min_hours, so the
			// kept list can start above r1 (ADR 0011 decision 5).
			rev := strconv.Itoa(m.mem.idx + 1)
			if v.Revision != nil {
				rev = itoa(*v.Revision)
			}
			label = "r" + rev + " · " + strconv.Itoa(len(m.mem.revs)) + " kept"
		}
		st, hasStats := bus.MemoryStats{}, false
		if x.MemoryID != nil {
			st, hasStats = m.memStats[ch][*x.MemoryID]
		}
		label = memLabel(label, st, hasStats)
		pruned := hasStats && st.PrunedAt != nil
		// The row line is the subject or the first line, cut to fit; the
		// body (what that line leaves out) shows only once opened with →,
		// as the subject line (when set) and the full content.
		text, hasBody := rowLine(x, avail)
		bodyOpen := hasBody && m.bodyOpen[x.Seq]
		if bodyOpen {
			text = safeText(x.Content)
			if subj := safeLine(x.Subject); subj != "" {
				text = subj + "\n" + text
			}
		}
		// The tree prefix (indent plus expand/collapse marker) is applied
		// after wrapping so every wrapped line sits at the row's depth.
		// ▶ means something is hidden (body or replies); ▼ means the body
		// is open, or the replies are shown with nothing left hidden.
		prefix := strings.Repeat("  ", r.depth)
		switch {
		case r.hidden > 0 || (hasBody && !bodyOpen):
			prefix += rowDim.Render(markSel + " ")
		case r.open || bodyOpen:
			prefix += rowDim.Render(markOpen + " ")
		default:
			prefix += "  "
		}
		pw := lipgloss.Width(prefix)
		head := m.header(x, ch, label, stampStyle, avail)
		if pruned {
			// Dim the whole row: the header's own colors would survive a
			// wrapping style, so flatten them first.
			head, text = dimKeepingIcon(rowDim, head), rowDim.Render(text)
		}
		line := head + "\n" + text
		if r.hidden > 0 {
			summary := strconv.Itoa(r.hidden) + " replies"
			if r.hidden == 1 {
				summary = "1 reply"
			}
			if r.depth == 0 {
				summary += " \u00b7 " + clock(r.latest)
			}
			line += "\n" + rowDim.Render(summary)
		}
		line = lipgloss.NewStyle().Width(w - pw).Render(line)
		line = prefix + strings.ReplaceAll(line, "\n", "\n"+strings.Repeat(" ", pw))
		if selected {
			line = th.Highlight(th.Sel, line, w)
		}
		if i == m.cursor {
			m.cursorLine = lineNum
			cursorDepth = r.depth
		}
		b.WriteString(line + "\n")
		lineNum += strings.Count(line, "\n") + 1
		if cursorDepth >= 0 {
			m.cursorEnd = lineNum
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// markSel marks the selected list item and a message row with something
// hidden (its body, its replies, or both); markOpen marks a row whose body
// is open, or whose replies are shown with nothing left hidden.
var (
	markSel  = "\u25b6" // ▶
	markOpen = "\u25bc" // ▼
)

func (m Model) renderReplyBanner() string {
	th := m.theme
	r := m.replyTo
	quote := strings.SplitN(safeText(r.Content), "\n", 2)[0]
	if rs := []rune(quote); len(rs) > 40 {
		quote = string(rs[:40]) + "…"
	}
	return th.Style(th.Dim).Render("replying to ") + th.Style(th.Agent).Render(r.Sender) + th.Style(th.Dim).Render(" #"+itoa(r.Seq)+" “"+quote+"”  esc cancel")
}

func (m Model) renderCompose() string {
	th := m.theme
	if m.mode == modeConfirmChannel {
		return m.confirmChannelLine()
	}
	if m.mode == modeConfirmMemory {
		return m.confirmMemoryLine()
	}
	if m.prompt.active {
		return th.Style(th.Agent).Render(m.prompt.label+" › ") + m.prompt.input.View()
	}
	ch := m.selected()
	label := ""
	hint := ""
	switch {
	case ch == nil:
	case isTagPane(ch.Name):
		label = m.tagChips(tagPaneSet(ch.Name))
	default:
		mark, text := iconChat, ch.Name
		switch {
		case bus.IsTaskChannel(ch.Name):
			mark = iconTasks
		case ch.Kind == "memory":
			mark = iconMem
			hint = th.Style(th.Dim).Render("  ⏎ new memory")
		}
		if owner, ok := strings.CutPrefix(ch.Name, bus.DMPrefix); ok {
			label = m.senderIcon(owner) + m.chanStyle(*ch).Render("@"+owner)
		} else {
			label = m.chanStyle(*ch).Render(mark + text)
		}
	}
	prompt := label + th.Style(th.Dim).Render(" › ")
	if m.mode != modeInsert {
		prompt = label + th.Style(th.Dim).Render(" "+markSel+" ")
	}
	return lipgloss.JoinHorizontal(lipgloss.Top, prompt, m.compose.View(), hint)
}

func (m Model) renderStatusBar() string {
	th := m.theme
	ver := th.Style(th.Dim).Render(versionLabel())
	who := "as " + th.Style(th.User).Render(m.c.as)
	ps := m.problems(m.clock())
	summary := summaryText(ps)
	sumStyle := th.Style(th.Warn)
	if len(ps) == 0 {
		sumStyle = th.Style(th.Health)
	}
	if badge := m.upgradeBadge(); badge != "" {
		summary = badge + "  " + summary
		sumStyle = th.Style(th.Warn)
	}
	help := m.hints("h", "health", "?", "help", "/", "search", "q", "quit")
	if m.mode == modeInsert {
		help = m.hints("esc", "commands", "tab", "next pane", "alt+enter", "newline")
	}
	// The status bar must stay exactly one row. Width is spent on the hints
	// first (they are truncated last); the health summary shrinks before the
	// version and identity do. MaxWidth truncates instead of word-wrapping,
	// which would add a row that MaxHeight would then clip from elsewhere.
	helpW := lipgloss.Width(help)
	avail := m.width - helpW - 1
	if avail <= 0 {
		return lipgloss.NewStyle().MaxWidth(m.width).Render(help)
	}
	// Identity yields to the summary: drop the version, then the name, before
	// the summary is truncated.
	sumW := lipgloss.Width(summary)
	left := ""
	for _, c := range []string{ver + "  " + who, who, ""} {
		if c == "" || lipgloss.Width(c)+2+sumW <= avail {
			left = c
			break
		}
	}
	if left == "" {
		left = sumStyle.MaxWidth(avail).Render(summary)
	} else {
		left += "  " + sumStyle.Render(summary)
	}
	gap := max(m.width-lipgloss.Width(left)-helpW, 1)
	return left + strings.Repeat(" ", gap) + help
}

// hints renders key/description pairs as a help line: keys in the agent
// color, descriptions dim, so a key stands apart from the words around it.
func (m Model) hints(pairs ...string) string {
	key, dim := m.theme.Style(m.theme.Agent), m.theme.Style(m.theme.Dim)
	var b strings.Builder
	for i := 0; i+1 < len(pairs); i += 2 {
		if i > 0 {
			b.WriteString("  ")
		}
		b.WriteString(key.Render(pairs[i]) + " " + dim.Render(pairs[i+1]))
	}
	return b.String()
}

// overlaySize returns the box width and height overlay renders at, so a
// view (e.g. viewSearch) can size and window its own content to match.
func (m Model) overlaySize() (w, h int) {
	return min(max(m.width-8, 40), 100), max(m.height-4, 10)
}

// overlay renders a titled, bordered box centered on the screen; the border
// color names the overlay (cyan search, green health).
func (m Model) overlay(title string, border lipgloss.TerminalColor, body, footer string) string {
	w, h := m.overlaySize()
	if m.toast != "" {
		footer = m.toastLine() + "\n" + footer
		h--
	}
	inner := lipgloss.JoinVertical(lipgloss.Left,
		m.theme.Style(border).Bold(true).Render(title),
		lipgloss.NewStyle().Width(w-4).Height(h-4).MaxHeight(h-4).Render(body),
		m.theme.Style(m.theme.Dim).Render(footer),
	)
	box := lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(border).Padding(0, 1).Width(w - 2).Render(inner)
	return lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, box)
}

// window returns the [start, end) slice bounds that keep cursor visible
// among n items when only visible of them fit, centering cursor when the
// list is longer than that.
func window(cursor, n, visible int) (start, end int) {
	start = 0
	if n > visible {
		start = max(0, min(cursor-visible/2, n-visible))
	}
	return start, min(start+visible, n)
}
