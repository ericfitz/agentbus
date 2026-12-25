package tui

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
	"github.com/ericfitz/agentbus/internal/mcpserver"
)

type healthState struct {
	lastQueryAt time.Time
	lastQueryOK bool
	scroll      int
}

func (m *Model) recordQuery(ok bool) {
	m.health.lastQueryAt = time.Now()
	m.health.lastQueryOK = ok
}

func (m *Model) openHealth() tea.Cmd {
	m.mode = modeHealth
	m.health.scroll = 0
	return m.statusCmd()
}

func (m *Model) updateHealth(msg tea.Msg) tea.Cmd {
	switch keyString(msg) {
	case "esc", "h":
		m.mode = modeNormal
	case "?":
		return m.openHelp()
	case "up":
		m.health.scroll = max(m.health.scroll-1, 0)
	case "down":
		maxScroll := max(len(m.healthLines())-1, 0)
		m.health.scroll = min(m.health.scroll+1, maxScroll)
	case "o":
		// A GUI $VISUAL runs off the terminal: the command waits for it in
		// the background, the TUI stays live, and the config check toasts
		// when the editor exits (with code --wait, when the tab closes).
		if cmd, ok := backgroundEditor(m.c.cfg.Path); ok {
			return func() tea.Msg { return configEditedMsg{err: cmd.Run()} }
		}
		return tea.ExecProcess(editorCommand(m.c.cfg.Path), func(err error) tea.Msg { return configEditedMsg{err: err} })
	}
	return nil
}

// onConfigEdited re-reads the config file after the editor closes. The
// running bus keeps its old settings; the toast says so.
func (m *Model) onConfigEdited(msg configEditedMsg) tea.Cmd {
	if msg.err != nil {
		return m.showToast(editorErrText(msg.err))
	}
	if _, _, err := config.Load(m.c.cfg.Path); err != nil {
		return m.showToast("config: " + err.Error())
	}
	return m.showToast("config saved; restart agentbus tui to apply")
}

// healthLines renders the health overlay's body as lines, shared by
// viewHealth and updateHealth (so scrolling down cannot go past the last
// line).
func (m Model) healthLines() []string {
	th := m.theme
	dim, ok, warn := th.Style(th.Dim), th.Style(th.Health), th.Style(th.Warn)
	st := m.status
	ps := m.problems(m.clock())
	// mark prefixes a line with ▲ when that problem is active.
	mark := func(name string) string {
		if hasProblem(ps, name) {
			return warn.Render("▲") + " "
		}
		return ""
	}
	var b strings.Builder
	p := func(format string, a ...any) { _, _ = fmt.Fprintf(&b, format, a...) }
	m.maintenanceLines(p, mark, ps)
	p("%s %s\n", dim.Render("version"), versionLabel())
	pct := 0
	if st.BudgetBytes > 0 {
		pct = int(st.UsageBytes * 100 / st.BudgetBytes)
	}
	filled := min(pct/5, 20)
	bar := strings.Repeat("█", filled) + dim.Render(strings.Repeat("█", 20-filled))
	p("%s %s of %s %s %d%%\n", dim.Render("storage"), fmtBytes(st.UsageBytes), fmtBytes(st.BudgetBytes), bar, pct)
	notice := "none"
	if st.Notice != "" {
		notice = warn.Render(st.Notice)
	}
	p("%s%s %s\n", mark("notice"), dim.Render("notice"), notice)
	if m.statusErr != nil {
		p("%s%s %s\n", mark("status"), dim.Render("status"), th.Style(th.Error).Render("unavailable: "+errText(m.statusErr)))
	}
	memCh := 0
	for _, c := range st.Channels {
		if c.Kind == "memory" {
			memCh++
		}
	}
	p("%s %d live · %s %d (%d memory)\n", dim.Render("sessions"), len(st.Sessions), dim.Render("channels"), len(st.Channels), memCh)
	// One line per agent session with its harness (ADR 0015); the TUI's own
	// session is not an agent and is skipped.
	for _, s := range st.Sessions {
		if s.Sender == m.c.as {
			continue
		}
		h := "unknown"
		if s.Harness != "" {
			h = strings.TrimSpace(s.Harness + " " + s.HarnessVersion)
		}
		if s.LastCall > 0 {
			h += " · last call " + bus.ShortAge(m.clock().Sub(time.UnixMilli(s.LastCall)))
		}
		p("  %s %s\n", s.Sender, dim.Render(h))
	}
	cfg := m.c.cfg
	if cfg.EmbeddingEndpoint == "" {
		p("%s unset\n", dim.Render("embeddings"))
	} else {
		state := ok.Render("ok")
		switch {
		case st.EmbeddingError != "":
			state = warn.Render("failing")
		case m.search.semanticDown:
			state = warn.Render("unreachable")
		}
		p("%s%s %s · %s · %s\n", mark("embedding"), dim.Render("embeddings"), state, cfg.EmbeddingModel, cfg.EmbeddingEndpoint)
		// The last embedding pass's error, from whichever process ran it
		// (ADR 0018), wrapped so a long endpoint message stays readable.
		// ansi.Wrap, not Wordwrap: an error body without spaces (JSON, a
		// URL) is one long word and must still be broken.
		wrap := func(head, text string) {
			p("  %s\n", warn.Render(head))
			for _, l := range strings.Split(ansi.Wrap(safeText(text), max(m.width-12, 30), " "), "\n") {
				p("    %s\n", warn.Render(l))
			}
		}
		if st.EmbeddingError != "" {
			wrap("last failure "+time.UnixMilli(st.EmbeddingErrorAt).Format("15:04:05"), st.EmbeddingError)
		}
		if st.EmbeddingRejectedLast != "" {
			wrap(fmt.Sprintf("%d rejected; latest reason", st.EmbeddingRejected), st.EmbeddingRejectedLast)
		}
	}
	lastQ := "none yet"
	if !m.health.lastQueryAt.IsZero() {
		lastQ = m.health.lastQueryAt.Format("15:04:05") + " "
		if m.health.lastQueryOK {
			lastQ += ok.Render("ok")
		} else {
			lastQ += warn.Render("text only")
		}
	}
	p("%s%s %d · %s %d · %s %v s · %s %s\n", mark("backlog"), dim.Render("backlog"), st.EmbeddingBacklog, dim.Render("rejected"), st.EmbeddingRejected, dim.Render("query timeout"), cfg.EmbeddingQueryTimeoutSeconds, dim.Render("last query"), lastQ)
	p("%s %d h\n", dim.Render("task idle"), cfg.TaskIdleHours)
	p("%s %d h\n", dim.Render("task expiry"), cfg.TaskExpiryHours)
	p("%s %d h\n", dim.Render("memory expiry"), cfg.MemoryExpiryHours)
	p("%s %d h · %d serves\n", dim.Render("noise prune"), cfg.MemoryNoiseGraceHours, cfg.MemoryNoiseServes)
	p("%s %d h · %d serves\n", dim.Render("incorrect prune"), cfg.MemoryIncorrectPruneHours, cfg.MemoryIncorrectPruneServes)
	recv := ok.Render("long-poll connected")
	if m.receiveErr != nil {
		recv = th.Style(th.Error).Render(errText(m.receiveErr))
	}
	lastB := "none yet"
	if !m.lastBatchAt.IsZero() {
		lastB = m.lastBatchAt.Format("15:04:05")
	}
	p("%s%s %s · %s %s · %d gaps\n", mark("receive"), dim.Render("receive"), recv, dim.Render("last batch"), lastB, m.gapCount)
	p("%s %s\n\n", dim.Render("log ·"), mcpserver.LogPath(cfg))
	p("%s %s\n", dim.Render("theme ·"), th.Name)
	for _, kv := range config.DefaultTheme().Colors() {
		p("  %s %s\n", kv[0], th.Sources[kv[0]])
	}
	p("%s %s\n", dim.Render("icons ·"), th.IconSet)
	p("\n%s %s\n", dim.Render("config ·"), cfg.Path)
	js, err := json.MarshalIndent(cfg, "  ", "  ")
	if err != nil {
		b.WriteString(err.Error())
	} else {
		b.WriteString("  " + string(js) + "\n")
	}
	return strings.Split(strings.TrimSuffix(b.String(), "\n"), "\n")
}

// maintenanceLines writes the maintenance section: who holds the lease, how
// it is doing, and whether this TUI ticks at all.
func (m Model) maintenanceLines(p func(string, ...any), mark func(string) string, ps []problem) {
	th := m.theme
	dim, warn := th.Style(th.Dim), th.Style(th.Warn)
	mt := m.status.Maintenance
	holder := "none"
	if mt.ExpiresAt > 0 && !mt.Live(m.clock().UnixMilli()) {
		holder = "none (lease expired)" // the recorded holder is gone
	} else if mt.HolderKind != "" {
		holder = mt.HolderKind
		if mt.HolderKind != "unknown" {
			v := mt.HolderVersion
			if v == "" {
				v = "unstamped"
			}
			holder += " v" + v + " pid " + strconv.FormatInt(mt.HolderPID, 10)
		}
		if mt.Self {
			holder += " (this TUI)"
		}
	}
	p("%s%s %s\n", mark("maintenance"), dim.Render("maintenance"), holder)
	for _, pr := range ps {
		if pr.name == "maintenance" {
			p("  %s\n", warn.Render(pr.detail))
		}
	}
	if mt.IntervalSeconds > 0 {
		last := "never"
		if mt.LastTickAt > 0 {
			last = time.UnixMilli(mt.LastTickAt).Format("15:04:05")
		}
		expires := "none"
		if mt.ExpiresAt > 0 {
			expires = time.UnixMilli(mt.ExpiresAt).Format("15:04:05")
		}
		p("  %s %d s · %s %s · %s %s\n", dim.Render("interval"), mt.IntervalSeconds, dim.Render("last tick"), last, dim.Render("lease expires"), expires)
	}
	if !m.c.ticking {
		p("  %s\n", warn.Render("not ticking: embedding key missing"))
	}
}

func (m Model) viewHealth() string {
	lines := m.healthLines()
	if m.health.scroll < len(lines) {
		lines = lines[m.health.scroll:]
	}
	return m.overlay("health", m.theme.Health, strings.Join(lines, "\n"), m.hints("o", "open config in $EDITOR", "↑↓", "scroll", "?", "help", "esc", "close"))
}

// editorCommand runs $VISUAL, else $EDITOR, else defaultEditor (vi; notepad
// on Windows), on path. A value that
// is itself an existing file is run as-is, so a bare path with spaces
// ("/Applications/Visual Studio Code.app/Contents/MacOS/Code") works;
// splitting it on whitespace used to break it at "/Applications/Visual".
// Anything else goes through the shell the way git runs GIT_EDITOR (cmd.exe
// on Windows, see editor_windows.go), so arguments and quoting work
// ("code --wait"). A blank or whitespace-only
// value falls back the same as unset.
func editorCommand(path string) *exec.Cmd {
	ed, _ := editorSetting()
	if st, err := os.Stat(ed); err == nil && !st.IsDir() {
		return exec.Command(ed, path)
	}
	return shellEditorCommand(ed, path)
}

// terminalEditors need the terminal, so a $VISUAL naming one still blocks.
// Lookups fold case and drop a trailing ".exe" (Windows file names).
// ponytail: fixed list; a terminal editor missing from it would run in the
// background without a terminal, so add names as they come up.
var terminalEditors = map[string]bool{
	"vi": true, "vim": true, "view": true, "nvim": true, "nano": true, "pico": true,
	"emacs": true, "micro": true, "hx": true, "helix": true, "kak": true,
	"joe": true, "ne": true, "mg": true, "ed": true,
}

// backgroundEditor is $VISUAL on path, to run without the terminal while
// the TUI stays live; ok is false when $VISUAL is unset or names a
// terminal editor, and the caller then blocks as before.
func backgroundEditor(path string) (cmd *exec.Cmd, ok bool) {
	ed := strings.TrimSpace(os.Getenv("VISUAL"))
	if ed == "" || terminalEditors[strings.TrimSuffix(strings.ToLower(filepath.Base(editorProgram(ed))), ".exe")] {
		return nil, false
	}
	return editorCommand(path), true
}

// editorProgram is the program an editor setting runs: the whole value when
// it is an existing file (a path with spaces), else its first shell word
// with surrounding quotes removed.
func editorProgram(ed string) string {
	if st, err := os.Stat(ed); err == nil && !st.IsDir() {
		return ed
	}
	if q := ed[0]; q == '\'' || q == '"' {
		if end := strings.IndexByte(ed[1:], q); end >= 0 {
			return ed[1 : end+1]
		}
	}
	prog, _, _ := strings.Cut(ed, " ")
	return prog
}

// editorSetting is the editor editorCommand runs and where it came from
// ("$VISUAL", "$EDITOR", or "default").
func editorSetting() (ed, source string) {
	if ed = strings.TrimSpace(os.Getenv("VISUAL")); ed != "" {
		return ed, "$VISUAL"
	}
	if ed = strings.TrimSpace(os.Getenv("EDITOR")); ed != "" {
		return ed, "$EDITOR"
	}
	return defaultEditor, "default"
}

// editorErrText explains an editor failure for a toast. The shell's "not
// found" and "not executable" exits, or on Windows a program missing from
// PATH (editor_unix.go, editor_windows.go), usually mean a stale $VISUAL or
// $EDITOR, so name the setting.
func editorErrText(err error) string {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		ed, source := editorSetting()
		switch code := ee.ExitCode(); {
		case code == exitCommandNotFound || editorMissing(ed):
			return fmt.Sprintf("editor: command not found: %s (from %s)", ed, source)
		case code == exitNotExecutable:
			return fmt.Sprintf("editor: not executable: %s (from %s)", ed, source)
		}
	}
	return "editor: " + err.Error()
}
