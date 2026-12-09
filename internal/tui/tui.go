package tui

import (
	"fmt"
	"io"
	"os"
	"runtime"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/ericfitz/agentbus/internal/config"
	"github.com/ericfitz/agentbus/internal/mcpserver"
)

// Run starts the dashboard as identity `as` (empty means cfg.TUIName) and
// returns when the user quits. Theme warnings go to stderr before the
// alternate screen opens; bus logs go to the shared log file.
func Run(cfg config.Config, as string, stderr io.Writer) error {
	if as == "" {
		as = cfg.TUIName
	}
	// Failing to find our own binary only costs the automatic restart.
	bin, binErr := invokedBinary(os.Args[0])
	if binErr != nil {
		bin = binaryID{}
	}
	if binErr != nil && runtime.GOOS != "windows" { // Windows never restarts itself
		_, _ = fmt.Fprintln(stderr, "agentbus: automatic restart after an upgrade is unavailable:", binErr)
	}
	log, err := mcpserver.OpenLog(cfg)
	if err != nil {
		return err
	}
	theme := LoadTheme(cfg, stderr)
	theme.IconSet = LoadIcons(cfg, stderr)
	c, err := newClient(cfg, as, log)
	if err != nil {
		return err
	}
	m := New(c, theme)
	m.bin = bin
	p := tea.NewProgram(m, tea.WithAltScreen())
	go c.receiveLoop(p.Send)
	stopHangup := watchHangup(p.Quit)
	final, runErr := p.Run()
	closeErr := c.close()
	stopHangup()
	if runErr != nil {
		return runErr
	}
	if closeErr != nil {
		return closeErr
	}
	// The program has quit and the bus is closed: replace this process with
	// the new build (it registers as the TUI again). Returns only on failure.
	if fm, ok := final.(Model); ok && fm.reexec != "" {
		if err := reexec(fm.reexec, os.Args, os.Environ()); err != nil {
			return fmt.Errorf("restart on the new build: %w (run agentbus tui again)", err)
		}
	}
	return nil
}
