package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/ericfitz/agentbus/internal/cli"
	"github.com/ericfitz/agentbus/internal/config"
	"github.com/ericfitz/agentbus/internal/mcpserver"
	"github.com/ericfitz/agentbus/internal/termquery"
	"github.com/ericfitz/agentbus/internal/tui"
)

// splitTags splits a comma-separated tag list, trimming space around each
// tag so "-tags a, b" (the natural style) does not fail NormalizeTags (or,
// on the CLI path AddTagSet/RemoveTagSet -> NormalizeTagPatterns), which
// reject a tag carrying its own leading/trailing space (ADR 0009).
func splitTags(v string) []string {
	parts := strings.Split(v, ",")
	for i, p := range parts {
		parts[i] = strings.TrimSpace(p)
	}
	return parts
}

// wantFormats names the -format values cmd accepts, for the unknown-format
// line: stop-hook also takes claude and codex, unpark codex.
func wantFormats(cmd string) string {
	if cmd == "stop-hook" {
		return "antigravity, claude, codex"
	}
	return "antigravity, codex"
}

// unknownFormat is the stderr line of a hook command given a -format it does
// not know; the command then does nothing and exits 0.
func unknownFormat(cmd, format string) {
	fmt.Fprintf(os.Stderr, "agentbus %s: unknown -format %q (want %s); doing nothing\n", cmd, format, wantFormats(cmd))
}

// waitMismatchLine is what a wait or watch prints on stderr before exiting 3
// because the identity's session belongs to another harness process.
func waitMismatchLine(as string) string {
	return "agentbus: " + as + " is registered from a different harness process than this wait's (a wrapper such as bwrap or op run sits between them?); not waiting"
}

// noIdentityExit prints why a wait or watch without -as has no identity and
// returns its exit code 2: the bus could not be read (err is an
// ErrIdentityRead), or another session holds this repository's name.
func noIdentityExit(err error, stderr io.Writer) int {
	if errors.Is(err, cli.ErrIdentityRead) {
		_, _ = fmt.Fprintf(stderr, "agentbus: %v; retry, or pass -as\n", err)
	} else {
		_, _ = fmt.Fprintln(stderr, "agentbus: this session has not registered, and another session holds this repository's name; register first or pass -as")
	}
	return 2
}

// waitRestartLine is what a wait prints on stderr before exiting 5.
const waitRestartLine = "agentbus: upgrade in progress or this build is too old; restart or reconnect your agentbus session, register again, then start a new wait"

// usage is the top-level usage line, printed to stdout for help and when no
// command is given.
const usage = "usage: agentbus <install|config|uninstall|mcp|tui|status|upgrade|reset|delete-channel|identity|subscribe|unsubscribe|wait|watch (deprecated)|park|unpark|set-status|statuses|export-memories|stop-hook|subagent-hook|notify-hook|version> [flags]"

func main() {
	// Undo the CI marker the termquery package set at init so children do not
	// inherit it. The background is still reported dark (cached before this
	// runs); the TUI sets explicit styles so it does not depend on that (#74).
	termquery.Restore()
	// Bare agentbus is help: winget validation runs the executable with no
	// arguments and needs exit 0.
	cmd := "help"
	if len(os.Args) >= 2 {
		cmd = os.Args[1]
	}
	code := run(cmd, os.Args[min(2, len(os.Args)):])
	os.Exit(code)
}

func loadConfig(cmd string, args []string) (config.Config, error) {
	fs := flag.NewFlagSet("agentbus "+cmd, flag.ContinueOnError)
	path := fs.String("config", "", "configuration file")
	if err := parseFlags(fs, args); err != nil {
		return config.Config{}, err
	}
	cfg, _, err := config.Load(*path)
	return cfg, err
}

// errUnexpectedArg is parseFlags' error for a positional argument given to
// a command that takes flags only.
var errUnexpectedArg = errors.New("unexpected argument")

// parseFlags parses args for a command that takes flags only. A leftover
// positional argument is reported like a bad flag (the error, then the
// flags) and returns errUnexpectedArg, so it is never silently ignored.
func parseFlags(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(fs.Output(), "%s: unexpected argument %q; it takes flags only\n", fs.Name(), fs.Arg(0))
		fs.Usage()
		return errUnexpectedArg
	}
	return nil
}

// noArgs rejects arguments to a command that takes none (help, version).
func noArgs(cmd string, args []string) int {
	if len(args) == 0 {
		return 0
	}
	fmt.Fprintf(os.Stderr, "agentbus %s: unexpected argument %q; it takes none\n", cmd, args[0])
	return 2
}

// parseExit maps a flag parse error to an exit code: -h/--help is success.
func parseExit(err error) int {
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	return 2
}

// run dispatches a subcommand.
func run(cmd string, args []string) int {
	switch cmd {
	case "mcp":
		cfg, err := loadConfig(cmd, args)
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		if err != nil {
			// The only stderr line the mcp command ever writes: a fatal
			// config error before serving.
			fmt.Fprintln(os.Stderr, "agentbus:", err)
			return 1
		}
		if err := mcpserver.Run(context.Background(), cfg); err != nil {
			return 1
		}
		return 0
	case "init":
		fmt.Fprintln(os.Stderr, cli.InitSplitMessage)
		return 2
	case "install":
		fs := flag.NewFlagSet("agentbus install", flag.ContinueOnError)
		var o cli.InitOptions
		fs.StringVar(&o.Harness, "harness", "", "configure only this harness ("+cli.HarnessNameList()+"), even if it is not detected")
		fs.BoolVar(&o.DryRun, "dry-run", false, "print what would change without writing anything")
		if err := parseFlags(fs, args); err != nil {
			return parseExit(err)
		}
		if err := cli.Install(o, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "agentbus:", err)
			return 1
		}
		return 0
	case "config":
		fs := flag.NewFlagSet("agentbus config", flag.ContinueOnError)
		var o cli.InitOptions
		fs.BoolVar(&o.DryRun, "dry-run", false, "print what would change without writing anything")
		fs.BoolVar(&o.Remove, "remove", false, "remove this repository's .local/agentbus.json (channels stay on the bus)")
		path := fs.String("config", "", "configuration file")
		if err := parseFlags(fs, args); err != nil {
			return parseExit(err)
		}
		if o.Remove && *path != "" {
			fmt.Fprintln(os.Stderr, "agentbus config: --config is not used by --remove (it never opens the bus)")
			return 2
		}
		// Check the repository first so a broken bus configuration cannot
		// hide the not-in-repo error, and skip the bus configuration for
		// --remove, which never opens the bus.
		if !cli.InRepo() {
			fmt.Fprintln(os.Stderr, "agentbus config:", cli.ErrNotInRepo)
			return 2
		}
		if !o.Remove {
			cfg, _, err := config.Load(*path)
			if err != nil {
				fmt.Fprintln(os.Stderr, "agentbus:", err)
				return 1
			}
			o.Config = cfg
		}
		if err := cli.Config(o, os.Stdout); err != nil {
			if errors.Is(err, cli.ErrNotInRepo) {
				fmt.Fprintln(os.Stderr, "agentbus config:", err)
				return 2
			}
			fmt.Fprintln(os.Stderr, "agentbus:", err)
			return 1
		}
		return 0
	case "uninstall":
		fs := flag.NewFlagSet("agentbus uninstall", flag.ContinueOnError)
		var o cli.UninstallOptions
		fs.StringVar(&o.Harness, "harness", "", "remove only this harness ("+cli.HarnessNameList()+"), even if it is not detected")
		fs.BoolVar(&o.DryRun, "dry-run", false, "print what would be removed without changing anything")
		fs.BoolVar(&o.Purge, "purge", false, "also delete the config file and the bus data (asks for yes; refuses while sessions are live)")
		fs.StringVar(&o.ConfigPath, "config", "", "configuration file that --purge deletes (default: the usual location)")
		if err := parseFlags(fs, args); err != nil {
			return parseExit(err)
		}
		if o.ConfigPath != "" && !o.Purge {
			fmt.Fprintln(os.Stderr, "agentbus uninstall: --config applies only with --purge")
			return 2
		}
		if err := cli.Uninstall(o, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "agentbus:", err)
			return 1
		}
		return 0
	case "tui":
		fs := flag.NewFlagSet("agentbus tui", flag.ContinueOnError)
		path := fs.String("config", "", "configuration file")
		as := fs.String("as", "", "identity to register as (default: tui_name from the config)")
		if err := parseFlags(fs, args); err != nil {
			return parseExit(err)
		}
		cfg, _, err := config.Load(*path)
		if err != nil {
			fmt.Fprintln(os.Stderr, "agentbus:", err)
			return 1
		}
		if err := tui.Run(cfg, *as, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, "agentbus:", err)
			return 1
		}
		return 0
	case "wait":
		fs := flag.NewFlagSet("agentbus wait", flag.ContinueOnError)
		var o cli.WaitOptions
		path := fs.String("config", "", "configuration file")
		fs.StringVar(&o.As, "as", "", "identity to wait for (default: the session registered from the same harness, else what `agentbus identity` reports)")
		fs.Func("channel", "only this channel (repeatable; default: all subscribed)", func(s string) error { o.Channels = append(o.Channels, s); return nil })
		fs.BoolVar(&o.IncludeOwn, "include-own", false, "also wake for the identity's own messages")
		fs.StringVar(&o.Filter, "filter", "", "regexp on content; only matching messages wake (e.g. 'deploy'), except direct messages, tag-subscription matches and @mentions of the identity, which always wake (a direct message's content is withheld from the printed JSON; call receive to read it)")
		fs.BoolVar(&o.NoHarnessWatch, "no-harness-watch", false, "keep waiting after the harness that started this wait exits (default: exit 4, silently); also turns off the session check (no exit 3 for a taken identity, no wake line for a missing or renamed one)")
		fs.DurationVar(&o.Timeout, "timeout", 0, "give up after this long, exit 1 (default: wait forever); exit 3 means a newer wait for this identity replaced this one or another harness process holds the identity, exit 4 that the harness that started it is gone, exit 5 that agentbus is upgrading or this build is too old (restart your agentbus session and register before waiting again)")
		if err := parseFlags(fs, args); err != nil {
			return parseExit(err)
		}
		cfg, _, err := config.Load(*path)
		if err != nil {
			fmt.Fprintln(os.Stderr, "agentbus:", err)
			return 2
		}
		o.Config = cfg
		o.IdentitySource = cli.SourceAs
		// Installed before the floor guard and the identity lookup, and so
		// before Wait acquires the wait locks: the SIGTERM a replacing wait
		// sends is always handled, never fatal.
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
		defer stop()
		// Before the identity: WaitIdentitySource falls back to the cwd name
		// when Open fails, so a refused Open would pick the wrong name.
		guardStart := time.Now()
		if code, halt := guardExit(cli.AwaitDrainGuard(ctx, cfg, o.Timeout, os.Stderr), os.Stderr); halt {
			return code
		}
		if o.Timeout > 0 { // -timeout covers the time spent in the guard
			if o.Timeout -= time.Since(guardStart); o.Timeout <= 0 {
				return 1
			}
		}
		if o.As == "" {
			cwd, err := os.Getwd()
			if err != nil {
				fmt.Fprintln(os.Stderr, "agentbus:", err)
				return 2
			}
			var ierr error
			if o.As, o.IdentitySource, ierr = cli.WaitIdentitySource(cfg, cwd, os.Stderr); o.As == "" {
				return noIdentityExit(ierr, os.Stderr)
			}
		}
		switch err := cli.Wait(ctx, o, os.Stdout); {
		case errors.Is(err, cli.ErrWaitTimeout):
			return 1
		case errors.Is(err, cli.ErrWaitMismatch):
			fmt.Fprintln(os.Stderr, waitMismatchLine(o.As))
			return 3
		case errors.Is(err, cli.ErrWaitReplaced):
			return 3 // replaced by a newer wait for this identity: silent, no wake-up
		case errors.Is(err, cli.ErrHarnessGone):
			return 4 // the harness that started this wait exited: silent
		case errors.Is(err, cli.ErrWaitRestart):
			fmt.Fprintln(os.Stderr, waitRestartLine)
			return 5
		case err != nil:
			fmt.Fprintln(os.Stderr, "agentbus:", err)
			return 2
		}
		return 0
	case "watch":
		fs := flag.NewFlagSet("agentbus watch", flag.ContinueOnError)
		fs.Usage = func() {
			_, _ = fmt.Fprintln(fs.Output(), "Usage of agentbus watch (deprecated, ADR 0025: use wait):")
			_, _ = fmt.Fprintln(fs.Output(), "It exits 5 when agentbus is upgrading or this build is too old: restart your agentbus session and register before watching again.")
			fs.PrintDefaults()
		}
		var o cli.WatchOptions
		path := fs.String("config", "", "configuration file")
		fs.StringVar(&o.As, "as", "", "identity to watch for (default: the session registered from the same harness, else what `agentbus identity` reports)")
		fs.Func("channel", "only this channel (repeatable; default: all subscribed)", func(s string) error { o.Channels = append(o.Channels, s); return nil })
		fs.BoolVar(&o.IncludeOwn, "include-own", false, "also wake for the identity's own messages")
		fs.StringVar(&o.Filter, "filter", "", "regexp on content; only matching messages wake (e.g. 'deploy'), except direct messages, tag-subscription matches and @mentions of the identity")
		fs.BoolVar(&o.NoHarnessWatch, "no-harness-watch", false, "keep watching after the harness that started this watch exits (default: exit 4, silently); also turns off the session check (no exit 3 for a taken identity, no wake line for a missing or renamed one)")
		if err := parseFlags(fs, args); err != nil {
			return parseExit(err)
		}
		cfg, _, err := config.Load(*path)
		if err != nil {
			fmt.Fprintln(os.Stderr, "agentbus:", err)
			return 2
		}
		o.Config = cfg
		o.IdentitySource = cli.SourceAs
		// Installed before the floor guard and the identity lookup, and so
		// before Watch acquires the wait locks: the SIGTERM a replacing wait
		// sends is always handled, never fatal.
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
		defer stop()
		// Before the identity: WaitIdentitySource falls back to the cwd name
		// when Open fails, so a refused Open would pick the wrong name.
		if code, halt := guardExit(cli.AwaitDrainGuard(ctx, cfg, 0, os.Stderr), os.Stderr); halt {
			return code
		}
		if o.As == "" {
			cwd, err := os.Getwd()
			if err != nil {
				fmt.Fprintln(os.Stderr, "agentbus:", err)
				return 2
			}
			var ierr error
			if o.As, o.IdentitySource, ierr = cli.WaitIdentitySource(cfg, cwd, os.Stderr); o.As == "" {
				return noIdentityExit(ierr, os.Stderr)
			}
		}
		switch err := cli.Watch(ctx, o, os.Stdout); {
		case errors.Is(err, cli.ErrWaitMismatch):
			fmt.Fprintln(os.Stderr, waitMismatchLine(o.As))
			return 3
		case errors.Is(err, cli.ErrWaitReplaced):
			return 3 // replaced by a newer wait or watch for this identity: silent, no wake-up
		case errors.Is(err, cli.ErrHarnessGone):
			return 4 // the harness that started this watch exited: silent
		case errors.Is(err, cli.ErrWaitRestart):
			fmt.Fprintln(os.Stderr, waitRestartLine)
			return 5
		case err != nil:
			fmt.Fprintln(os.Stderr, "agentbus:", err)
			return 2
		}
		return 0 // Watch returns nil only after printing its no-live-session wake line
	case "park", "unpark":
		// park: only direct messages and @mentions on subscribed channels wake
		// this session until it is unparked (ADR 0025 decision 3, ADR 0040). unpark is the UserPromptSubmit hook: it prints
		// nothing (with -format codex, only the status reminder as added
		// context) and always exits 0, so a prompt is never blocked.
		fs := flag.NewFlagSet("agentbus "+cmd, flag.ContinueOnError)
		path := fs.String("config", "", "configuration file")
		as := fs.String("as", "", "identity to "+cmd+" (default: the session registered from the same harness, else what `agentbus identity` reports)")
		hook := cmd == "unpark"
		format := new(string)
		if hook {
			format = fs.String("format", "", "hook stdin/stdout format: antigravity, codex")
		}
		fail := 2
		if hook {
			fail = 0
		}
		var perr error
		if hook {
			// -h still prints usage; a stray argument or bad flag prints nothing.
			fs.SetOutput(io.Discard)
			if perr = fs.Parse(args); perr == nil && fs.NArg() > 0 {
				perr = errUnexpectedArg
			} else if errors.Is(perr, flag.ErrHelp) {
				fs.SetOutput(os.Stderr)
				fs.Usage()
			}
		} else {
			perr = parseFlags(fs, args)
		}
		if err := perr; err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			return fail
		}
		cfg, _, err := config.Load(*path)
		if err != nil {
			if !hook {
				fmt.Fprintln(os.Stderr, "agentbus:", err)
			}
			return fail
		}
		cwd, err := os.Getwd()
		if err != nil {
			if !hook {
				fmt.Fprintln(os.Stderr, "agentbus:", err)
			}
			return fail
		}
		if hook {
			// As the UserPromptSubmit hook, resolve from the hook's cwd like
			// the stop hook does (ADR 0025 "Unpark hook").
			hi, ok := cli.StdinHookInput(os.Stdin)
			if hi.Cwd != "" {
				cwd = hi.Cwd
			}
			switch *format {
			case "":
				cli.UnparkHook(cfg, *as, hi, cwd, io.Discard)
			case "codex":
				cli.UnparkHookCodex(cfg, *as, hi, cwd, os.Stdout, io.Discard)
			case "antigravity":
				cli.UnparkAntigravity(cfg, hi, ok)
			default:
				unknownFormat(cmd, *format)
			}
			return 0 // an unknown format changes nothing: the hook never blocks
		}
		if err := cli.Park(cfg, *as, cwd, os.Stdout, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, "agentbus:", err)
			return 2
		}
		return 0
	case "set-status":
		// agentbus set-status [-as NAME] [-problem TEXT] <tag> <text...>
		fs := flag.NewFlagSet("agentbus set-status", flag.ContinueOnError)
		path := fs.String("config", "", "configuration file")
		as := fs.String("as", "", "identity to set the status for (default: the session registered from the same harness)")
		problem := fs.String("problem", "", "what is wrong, when blocked or needs-human")
		if err := fs.Parse(args); err != nil {
			return parseExit(err)
		}
		if fs.NArg() < 2 {
			fmt.Fprintln(os.Stderr, "usage: agentbus set-status [-as NAME] [-problem TEXT] <tag> <text...>")
			return 2
		}
		cfg, _, err := config.Load(*path)
		if err != nil {
			fmt.Fprintln(os.Stderr, "agentbus:", err)
			return 2
		}
		cwd, err := os.Getwd()
		if err != nil {
			fmt.Fprintln(os.Stderr, "agentbus:", err)
			return 2
		}
		if err := cli.SetStatusCmd(cfg, *as, cwd, fs.Arg(0), strings.Join(fs.Args()[1:], " "), *problem, os.Stdout, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, "agentbus:", err)
			return 2
		}
		return 0
	case "statuses":
		// agentbus statuses [-sort time|name|tag] [-json] [NAME]
		fs := flag.NewFlagSet("agentbus statuses", flag.ContinueOnError)
		path := fs.String("config", "", "configuration file")
		sortBy := fs.String("sort", "time", "board order: "+strings.Join(cli.StatusSortModes, ", "))
		asJSON := fs.Bool("json", false, "print JSON")
		if err := fs.Parse(args); err != nil {
			return parseExit(err)
		}
		if fs.NArg() > 1 {
			fmt.Fprintf(os.Stderr, "agentbus statuses: unexpected argument %q; it takes at most one name\n", fs.Arg(1))
			return 2
		}
		cfg, _, err := config.Load(*path)
		if err != nil {
			fmt.Fprintln(os.Stderr, "agentbus:", err)
			return 2
		}
		if err := cli.Statuses(cfg, fs.Arg(0), *sortBy, *asJSON, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "agentbus:", err)
			return 2
		}
		return 0
	case "export-memories":
		// agentbus export-memories [-pruned]
		fs := flag.NewFlagSet("agentbus export-memories", flag.ContinueOnError)
		path := fs.String("config", "", "configuration file")
		pruned := fs.Bool("pruned", false, "only memories the pruner hid")
		if err := parseFlags(fs, args); err != nil {
			return parseExit(err)
		}
		cfg, _, err := config.Load(*path)
		if err != nil {
			fmt.Fprintln(os.Stderr, "agentbus:", err)
			return 2
		}
		if err := cli.ExportMemories(cfg, *pruned, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "agentbus:", err)
			return 2
		}
		return 0
	case "stop-hook":
		// Installed as a Stop hook by agentbus install. Always exits 0 so a
		// broken bus never keeps a harness from stopping.
		fs := flag.NewFlagSet("agentbus stop-hook", flag.ContinueOnError)
		path := fs.String("config", "", "configuration file")
		format := fs.String("format", "", "hook stdin/stdout format: antigravity, claude, codex")
		if err := parseFlags(fs, args); err != nil {
			return 0
		}
		cfg, _, err := config.Load(*path)
		if err != nil {
			fmt.Fprintln(os.Stderr, "agentbus:", err)
			return 0
		}
		switch *format {
		case "":
			cli.StopHook(cfg, os.Stdin, os.Stdout, os.Stderr)
		case "claude":
			cli.StopHookClaude(cfg, os.Stdin, os.Stdout, os.Stderr)
		case "codex":
			cli.StopHookCodex(cfg, os.Stdin, os.Stdout, os.Stderr)
		case "antigravity":
			hi, ok := cli.StdinHookInput(os.Stdin)
			cli.StopHookAntigravity(cfg, hi, ok, os.Stdout, os.Stderr)
		default:
			unknownFormat(cmd, *format)
		}
		return 0
	case "subagent-hook":
		// Installed as a Claude Code SubagentStart hook by agentbus install
		// (ADR 0016). Always exits 0 and prints nothing on any failure.
		cfg, err := loadConfig(cmd, args)
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "agentbus:", err)
			return 0
		}
		cli.SubagentHook(cfg, os.Stdin, os.Stdout, os.Stderr)
		return 0
	case "notify-hook":
		// Installed as a Claude Code Notification hook by agentbus install
		// (#109). Always exits 0 and prints nothing on stdout.
		cfg, err := loadConfig(cmd, args)
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "agentbus:", err)
			return 0
		}
		cli.NotifyHook(cfg, os.Stdin, os.Stderr)
		return 0
	case "help", "-h", "--help":
		if code := noArgs(cmd, args); code != 0 {
			return code
		}
		fmt.Println(usage)
		return 0
	case "version", "-v", "--version":
		if code := noArgs(cmd, args); code != 0 {
			return code
		}
		fmt.Println(mcpserver.Version)
		return 0
	case "identity":
		fs := flag.NewFlagSet("agentbus identity", flag.ContinueOnError)
		path := fs.String("config", "", "configuration file")
		format := fs.String("format", "", "hook stdin/stdout format: antigravity")
		if err := parseFlags(fs, args); err != nil {
			return parseExit(err)
		}
		if *format != "" && *format != "antigravity" {
			fmt.Fprintf(os.Stderr, "agentbus: unknown -format %q; the only accepted value is antigravity\n", *format)
			return 2
		}
		// The bus is optional here: a bad config still prints the cwd name.
		var busCfg *config.Config
		if cfg, _, err := config.Load(*path); err != nil {
			fmt.Fprintln(os.Stderr, "agentbus:", err)
		} else {
			busCfg = &cfg
		}
		hi, ok := cli.StdinHookInput(os.Stdin)
		// Before os.Getwd: the Antigravity path never needs the directory, and
		// a hook must exit 0 with empty stdout rather than fail on it.
		if *format == "antigravity" {
			cli.IdentityAntigravity(busCfg, hi, ok, os.Stdout, os.Stderr)
			return 0
		}
		cwd, err := os.Getwd()
		if err != nil {
			fmt.Fprintln(os.Stderr, "agentbus:", err)
			return 1
		}
		if err := cli.IdentityHook(busCfg, hi, cwd, os.Stdout, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, "agentbus:", err)
			return 1
		}
		return 0
	case "status":
		cfg, err := loadConfig(cmd, args)
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "agentbus:", err)
			return 1
		}
		if err := cli.Status(cfg, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "agentbus:", err)
			return 1
		}
		return 0
	case "upgrade":
		fs := flag.NewFlagSet("agentbus upgrade", flag.ContinueOnError)
		path := fs.String("config", "", "configuration file")
		status := fs.Bool("status", false, "print the upgrade drain once and exit")
		force := fs.Bool("force", false, "end the wait: move a running drain to final now (exit 2 when none is running)")
		cancelDrain := fs.Bool("cancel", false, "cancel the running drain (exit 0 when none is running)")
		fs.Usage = func() {
			_, _ = fmt.Fprintln(fs.Output(), "Usage of agentbus upgrade:")
			_, _ = fmt.Fprintln(fs.Output(), "Ctrl-C or SIGTERM detaches (the drain continues) and exits 130; a drain canceled from elsewhere exits 6; either way `agentbus upgrade && <install>` does not go on. --force with no drain exits 2.")
			fs.PrintDefaults()
		}
		if err := parseFlags(fs, args); err != nil {
			return parseExit(err)
		}
		o := cli.UpgradeOptions{Build: mcpserver.Version, OS: runtime.GOOS, Install: cli.CurrentInstall(), Poll: time.Second}
		modes := 0
		for _, m := range []struct {
			name string
			set  bool
		}{{"status", *status}, {"force", *force}, {"cancel", *cancelDrain}} {
			if m.set {
				o.Mode = m.name
				modes++
			}
		}
		if modes > 1 {
			fmt.Fprintln(os.Stderr, "agentbus upgrade: use at most one of -status, -force and -cancel")
			return 2
		}
		cfg, _, err := config.Load(*path)
		if err != nil {
			fmt.Fprintln(os.Stderr, "agentbus:", err)
			return 1
		}
		o.Config = cfg
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
		defer stop()
		if err := cli.Upgrade(ctx, o, os.Stdout); err != nil {
			if errors.Is(err, cli.ErrDetached) {
				return 130 // the detach line is already printed
			}
			if errors.Is(err, cli.ErrDrainCanceled) {
				return 6 // the "was canceled" line is already printed
			}
			fmt.Fprintln(os.Stderr, "agentbus:", err)
			if errors.Is(err, cli.ErrNoDrain) {
				return 2
			}
			return 1
		}
		return 0
	case "reset":
		cfg, err := loadConfig(cmd, args)
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "agentbus:", err)
			return 1
		}
		if err := cli.Reset(cfg, os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "agentbus:", err)
			return 1
		}
		return 0
	case "delete-channel":
		fs := flag.NewFlagSet("agentbus delete-channel", flag.ContinueOnError)
		path := fs.String("config", "", "configuration file")
		yes := fs.Bool("y", false, "skip the confirmation prompt")
		if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
			return 0
		} else if err != nil || fs.NArg() != 1 {
			fmt.Fprintln(os.Stderr, "usage: agentbus delete-channel [-y] <channel>")
			return 2
		}
		cfg, _, err := config.Load(*path)
		if err != nil {
			fmt.Fprintln(os.Stderr, "agentbus:", err)
			return 1
		}
		cwd, _ := os.Getwd()
		if err := cli.DeleteChannel(cfg, cwd, fs.Arg(0), *yes, os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "agentbus:", err)
			return 1
		}
		return 0
	case "subscribe", "unsubscribe":
		fs := flag.NewFlagSet("agentbus "+cmd, flag.ContinueOnError)
		tags := fs.String("tags", "", "comma-separated tag set to follow instead of a channel; a tag ending in * matches every tag with that prefix (env:*)")
		if err := fs.Parse(args); err != nil {
			return parseExit(err)
		}
		if (fs.NArg() != 1) == (*tags == "") {
			fmt.Fprintf(os.Stderr, "usage: agentbus %s <channel> | agentbus %s -tags <tag|prefix*>[,<tag|prefix*>...]\n", cmd, cmd)
			return 2
		}
		cwd, err := os.Getwd()
		if err != nil {
			fmt.Fprintln(os.Stderr, "agentbus:", err)
			return 1
		}
		switch {
		case *tags != "" && cmd == "subscribe":
			err = cli.SubscribeTags(cwd, splitTags(*tags), os.Stdout)
		case *tags != "":
			err = cli.UnsubscribeTags(cwd, splitTags(*tags), os.Stdout)
		case cmd == "subscribe":
			err = cli.Subscribe(cwd, fs.Arg(0), os.Stdout)
		default:
			err = cli.Unsubscribe(cwd, fs.Arg(0), os.Stdout)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "agentbus:", err)
			return 1
		}
		return 0
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n", cmd)
		return 2
	}
}

// guardExit maps AwaitDrainGuard's result to an exit: halt is false when the
// guard lifted (nil). A timeout exits 1 and a signal (ErrWaitReplaced) exits
// 3, both silent, as in a wait; any other error is reported and exits 1. That
// last branch is defensive: AwaitDrainGuard today returns only nil,
// ErrWaitTimeout and ErrWaitReplaced.
func guardExit(err error, stderr io.Writer) (code int, halt bool) {
	switch {
	case err == nil:
		return 0, false
	case errors.Is(err, cli.ErrWaitTimeout):
		return 1, true
	case errors.Is(err, cli.ErrWaitReplaced):
		return 3, true
	}
	_, _ = fmt.Fprintln(stderr, "agentbus:", err)
	return 1, true
}
