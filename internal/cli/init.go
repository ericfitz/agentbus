package cli

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
	"github.com/ericfitz/agentbus/internal/repoconfig"
)

// ConfigPrompt is what the `config` MCP prompt (Claude Code) and the Codex
// custom prompt tell the agent to do. Both harnesses run the same CLI.
const ConfigPrompt = `Set up Agentbus for this repository:
1. Run ` + "`agentbus config`" + ` in a shell. Inside a git repository it writes the
   repository's identity file and prints a block beginning
   "Agentbus: call the register tool now with the name parameter set to ...".
2. Call the Agentbus register tool with that name, then pass the returned
   "as" value on every later Agentbus call. Register subscribes you to the
   repository's persistent chat channels (default: general); memory
   channels are returned in memory_channels for you to search, not pushed.
   Task lists are separate: register names your standing lists in
   task_lists and your open work in my_tasks. For one effort, find a list
   with list_channels and subscribe to it, or create tasks/<effort>.
` + protocol + `If the command reports that the MCP server is not configured yet, tell the
user to run ` + "`agentbus install`" + ` from a shell and restart the harness.`

// codexPrompt is the in-session agentbus command. Codex does not surface
// MCP prompts (openai/codex issue 5059), so install writes it to
// ~/.codex/prompts/agentbus.md (/prompts:agentbus). Grok Build gets the same
// text at ~/.grok/commands/agentbus.md, the /agentbus slash command; its
// command files follow Claude's $ARGUMENTS placeholder.
const codexPrompt = "# Agentbus\n\nThe user asked for: agentbus $ARGUMENTS\n\n" +
	"For `config`:\n" + ConfigPrompt + "\n\n" +
	"For anything else, run `agentbus $ARGUMENTS` in a shell and report the output.\n"

// grokRule is written to ~/.grok/rules/agentbus.md. Grok loads every file
// there into the session. Grok ignores SessionStart hook stdout, so this rule,
// not a hook, is what tells the agent to run `agentbus identity`.
const grokRule = "# Agentbus\n\n" +
	"At the start of a session, run `agentbus identity` and follow its output.\n" +
	"Register with the name it prints, and pass the returned \"as\" on every\n" +
	"later Agentbus call. Its output is the protocol; the using-agentbus skill\n" +
	"has the detail behind it. If\n" +
	"the command reports that the MCP server is not configured, tell the user\n" +
	"to run `agentbus install` and restart Grok.\n"

const (
	hookCommand     = "agentbus identity"
	stopHookCommand = "agentbus stop-hook"
	// stopHookClaudeCommand is Claude Code's Stop hook: same logic, but it
	// wakes through additionalContext instead of decision:block.
	stopHookClaudeCommand = stopHookCommand + " -format claude"
	// stopHookCodexCommand is Codex's Stop hook: the same logic, but a status
	// nudge alone does not block (#100).
	stopHookCodexCommand = stopHookCommand + " -format codex"
	// unparkHookCommand runs on UserPromptSubmit in every harness (ADR 0025
	// decision 3): a prompt from the user ends a park.
	unparkHookCommand = "agentbus unpark"
	// unparkHookCodexCommand is Codex's UserPromptSubmit hook: it also hands the
	// model the status nudge as added context (#100).
	unparkHookCodexCommand = unparkHookCommand + " -format codex"
	// subagentHookCommand is Claude Code's SubagentStart and SubagentStop hook
	// and Codex's SubagentStart hook (ADR 0016).
	subagentHookCommand = "agentbus subagent-hook"
	// notifyHookCommand is Claude Code only: it marks the agent stalled on a
	// permission prompt or input dialog (#109).
	notifyHookCommand = "agentbus notify-hook"
)

// skillFS is the using-agentbus skill (SKILL.md and its reference files),
// installed by `agentbus install` into each harness's personal skills
// directory so it ships with the binary it describes: ~/.claude/skills for
// Claude Code, ~/.agents/skills for Codex (also read by Copilot CLI, Gemini
// CLI, and Grok), ~/.grok/skills for Grok Build, and ~/.gemini/config/skills
// for Antigravity.
//
//go:embed skills/using-agentbus
var skillFS embed.FS

// skillPath is the skill's entry file, slash-separated like the table paths.
const skillPath = "skills/using-agentbus/SKILL.md"

// skillMD is the skill's entry file.
var skillMD = mustReadSkill(skillPath)

func mustReadSkill(name string) []byte {
	b, err := skillFS.ReadFile(name)
	if err != nil {
		panic(err)
	}
	return b
}

// skillFiles returns every file of the skill, installed under root (such as
// ".claude/"), in lexical order.
func skillFiles(root string) []fileSpec {
	var out []fileSpec
	err := fs.WalkDir(skillFS, "skills", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		out = append(out, fileSpec{root + p, mustReadSkill(p)})
		return nil
	})
	if err != nil {
		panic(err)
	}
	return out
}

// InitOptions configures Install and Config. Zero values mean "detect".
type InitOptions struct {
	Harness string        // "", "claude", "codex", "grok", or "antigravity": force one harness
	DryRun  bool          // print actions, write nothing
	Remove  bool          // Config: delete the repository's identity file instead of creating it
	Home    string        // home directory; defaults to os.UserHomeDir
	Cwd     string        // working directory; defaults to os.Getwd
	Config  config.Config // bus config, for creating the repository's channels
	// ConfigPath is the user config file Install seeds with tags and
	// tag_enforcement; "" means the default location.
	ConfigPath string
	// LookPath and Run are the harness CLI seams (exec.LookPath / exec.Command).
	LookPath func(string) (string, error)
	Run      func(name string, args ...string) error
	// OS and Executable are the PATH check's seams (runtime.GOOS /
	// os.Executable).
	OS         string
	Executable func() (string, error)

	rm func(string) error // os.Remove; a test seam
}

// installPS1 is the Windows installer one-liner; it puts agentbus.exe on the
// user PATH.
const installPS1 = "irm https://github.com/ericfitz/agentbus/releases/latest/download/install.ps1 | iex"

// ErrNotInRepo is returned by Config outside a git repository.
var ErrNotInRepo = errors.New("not inside a git repository; to configure the harnesses on this machine, run agentbus install")

// InitSplitMessage is what the retired `agentbus init` prints to stderr.
const InitSplitMessage = `agentbus init was split into two commands:
  agentbus install   configure the harnesses on this machine (was: init --global)
  agentbus config    set up the current repository (was: init inside a repository)`

// prepare fills the option defaults and runs the checks Install and Config
// share, returning the initer to run.
func prepare(o InitOptions, out io.Writer, again string) (*initer, error) {
	if o.Home == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		o.Home = h
	}
	if o.Cwd == "" {
		c, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		o.Cwd = c
	}
	if o.LookPath == nil {
		o.LookPath = exec.LookPath
	}
	if o.Run == nil {
		o.Run = execRun
	}
	if o.OS == "" {
		o.OS = runtime.GOOS
	}
	if o.Executable == nil {
		o.Executable = os.Executable
	}
	if err := validHarness(o.Harness); err != nil {
		return nil, err
	}
	// config --remove deletes a file and needs no binary on PATH.
	if o.OS == "windows" && !o.Remove {
		if err := requireOnPath(o.LookPath, o.Executable, again); err != nil {
			return nil, err
		}
	}
	return &initer{InitOptions: o, out: out}, nil
}

// Install bootstraps Agentbus for the harnesses on this machine. It does not
// depend on the working directory.
func Install(o InitOptions, out io.Writer) error {
	in, err := prepare(o, out, "agentbus install")
	if err != nil {
		return err
	}
	return in.global()
}

// Config sets up the git repository containing the working directory. It
// returns ErrNotInRepo outside one.
func Config(o InitOptions, out io.Writer) error {
	in, err := prepare(o, out, "agentbus config")
	if err != nil {
		return err
	}
	root := gitRoot(in.Cwd)
	if root == "" {
		return ErrNotInRepo
	}
	if in.Remove {
		return in.removeRepo(root)
	}
	return in.repo(root)
}

// InRepo reports whether the working directory is inside a git repository.
func InRepo() bool {
	cwd, err := os.Getwd()
	return err == nil && gitRoot(cwd) != ""
}

// execRun runs a harness CLI, discarding its stdout.
func execRun(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdout, cmd.Stderr = io.Discard, os.Stderr
	return cmd.Run()
}

// requireOnPath refuses unless the agentbus that PATH resolves is this
// binary. The harness configs and hooks start "agentbus" by name, and an
// unzipped agentbus.exe is on no PATH, so on Windows install and config would otherwise
// configure harnesses that cannot start it (or that start an older copy).
func requireOnPath(lookPath func(string) (string, error), executable func() (string, error), again string) error {
	found, err := lookPath("agentbus")
	if err != nil {
		return fmt.Errorf("agentbus.exe is not on your PATH, so the harnesses could not start it. Install it with:\n  %s\nthen open a new terminal and run %s again", installPS1, again)
	}
	self, err := executable()
	if err != nil {
		return fmt.Errorf("finding this agentbus.exe: %w", err)
	}
	if !sameFile(found, self) {
		return fmt.Errorf("the agentbus.exe on your PATH (%s) is not this agentbus.exe (%s), so the harnesses would start that one. Install with:\n  %s\nor put this one's directory first on PATH, then open a new terminal and run %s again", found, self, installPS1, again)
	}
	return nil
}

// sameFile reports whether a and b name the same file.
func sameFile(a, b string) bool {
	fa, errA := os.Stat(a)
	fb, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(fa, fb)
}

type initer struct {
	InitOptions
	out io.Writer
}

func (in *initer) say(format string, a ...any) { _, _ = fmt.Fprintf(in.out, format+"\n", a...) }

// write writes path (creating parents), backing up an existing file first.
// A file that already holds data is left untouched: harnesses such as Codex
// ask the user to re-trust hooks whenever their config files are rewritten.
func (in *initer) write(path string, data []byte) error {
	return in.writeFile(path, data, true)
}

// writeOwned writes a file agentbus owns outright (the skill, prompt and rule
// files): install regenerates it, so it gets no backup, and a backup an
// older install left beside it is removed.
func (in *initer) writeOwned(path string, data []byte) error {
	if err := in.writeFile(path, data, false); err != nil {
		return err
	}
	return in.removeStaleBackup(path)
}

// removeStaleBackup deletes path's .bak, if any.
func (in *initer) removeStaleBackup(path string) error {
	if _, err := os.Lstat(path + ".bak"); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	return in.remove(path + ".bak")
}

func (in *initer) writeFile(path string, data []byte, backup bool) error {
	_, statErr := os.Stat(path)
	exists := statErr == nil
	if exists {
		if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, data) {
			in.say("  %s already up to date", path)
			return nil
		}
	}
	if in.DryRun {
		if exists && !backup {
			in.say("would update %s", path)
		} else if exists {
			in.say("would update %s (backup at %s.bak)", path, path)
		} else {
			in.say("would write %s", path)
		}
		return nil
	}
	if exists && backup {
		old, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := os.WriteFile(path+".bak", old, 0o600); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return err
	}
	if exists && !backup {
		in.say("updated %s", path)
	} else if exists {
		in.say("updated %s (backup at %s.bak)", path, path)
	} else {
		in.say("wrote %s", path)
	}
	return nil
}

// remove deletes path, or only reports it under DryRun.
func (in *initer) remove(path string) error {
	if in.DryRun {
		in.say("  would remove %s", path)
		return nil
	}
	rm := in.rm
	if rm == nil {
		rm = os.Remove
	}
	if err := rm(path); err != nil {
		return err
	}
	in.say("  removed %s", path)
	return nil
}

// run invokes a harness CLI, or only reports it under DryRun.
func (in *initer) run(name string, args ...string) error {
	if in.DryRun {
		in.say("would have run %s %s", name, strings.Join(args, " "))
		return nil
	}
	return in.Run(name, args...)
}

// wants reports whether harness h should be configured: forced by
// --harness, else detected by any of its directories existing under home.
func (in *initer) wants(h harness) bool {
	if in.Harness != "" {
		return in.Harness == h.name
	}
	for _, d := range h.dirs {
		if _, err := os.Stat(in.home(d)); err == nil {
			return true
		}
	}
	return false
}

func (in *initer) global() error {
	path, err := config.ResolvePath(in.ConfigPath)
	if err != nil {
		return err
	}
	added, err := config.SeedTags(path, !in.DryRun)
	if err != nil {
		return err
	}
	switch {
	case len(added) == 0:
		in.say("%s already has tags and tag_enforcement", path)
	case in.DryRun:
		in.say("would add %s to %s", strings.Join(added, ", "), path)
	default:
		in.say("added %s to %s", strings.Join(added, ", "), path)
	}
	did := false
	for _, h := range harnesses {
		if !in.wants(h) {
			continue
		}
		did = true
		if err := in.install(h); err != nil {
			return err
		}
	}
	if !did {
		in.say("%s", in.noHarnessMessage())
		return nil
	}
	in.say("done: restart the harness, then run agentbus config inside each repository")
	return nil
}

// mcpEntry registers the MCP server through the harness's own CLI so the
// entry lands in the right file and format; without the CLI it prints the
// snippet to add by hand. An entry already in the right shape is left alone:
// the CLI's remove and add would rewrite the config file for nothing.
func (in *initer) mcpEntry(m mcpSpec) error {
	path := in.home(m.configFile)
	if body, err := os.ReadFile(path); err == nil && m.present(body) {
		in.say("  agentbus MCP server already registered in %s", path)
		return nil
	}
	if _, err := in.LookPath(m.cli); err != nil {
		in.say("  %s CLI not on PATH; add this yourself:\n  %s", m.cli, m.snippet)
		return nil
	}
	_ = in.run(m.cli, m.remove...) // absent entry is fine
	if err := in.run(m.cli, m.add...); err != nil {
		return fmt.Errorf("%s %s: %w", m.cli, strings.Join(m.add, " "), err)
	}
	if !in.DryRun {
		in.say("  registered the agentbus MCP server via %s %s", m.cli, strings.Join(m.add, " "))
	}
	return nil
}

// jsonMCPPresent reports whether a JSON MCP config body (~/.claude.json,
// mcp_config.json) registers agentbus as `agentbus mcp` and not disabled.
// Other keys, such as type and env, are the user's or the harness's and are
// ignored.
func jsonMCPPresent(body []byte) bool {
	var root struct {
		MCPServers map[string]struct {
			Command  string   `json:"command"`
			Args     []string `json:"args"`
			Disabled bool     `json:"disabled"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(body, &root); err != nil {
		return false
	}
	e, ok := root.MCPServers["agentbus"]
	return ok && e.Command == "agentbus" && len(e.Args) == 1 && e.Args[0] == "mcp" && !e.Disabled
}

// tomlMCPPresent reports whether a Codex or Grok config.toml body has an
// enabled [mcp_servers.agentbus] table running `agentbus mcp` (a text scan;
// no TOML parser). Anything it does not recognize counts as absent, which
// only costs a re-registration.
func tomlMCPPresent(body []byte) bool {
	lines := strings.Split(string(body), "\n")
	start := -1
	for i, l := range lines {
		if strings.TrimSpace(l) == "[mcp_servers.agentbus]" {
			start = i
			break
		}
	}
	if start < 0 {
		return false
	}
	keys := map[string]string{}
	for _, l := range lines[start+1:] {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "[") {
			break
		}
		k, v, ok := strings.Cut(t, "=")
		if !ok {
			continue
		}
		keys[strings.TrimSpace(k)] = strings.Join(strings.Fields(v), "")
	}
	if en, ok := keys["enabled"]; ok && en != "true" {
		return false
	}
	return keys["command"] == `"agentbus"` && keys["args"] == `["mcp"]`
}

// codexTimeout ensures tool_timeout_sec = 300 under [mcp_servers.agentbus]
// (a text edit; no TOML parser). A long receive wait must not be cut off by
// Codex's default tool timeout.
func (in *initer) codexTimeout(path string) error {
	body, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // codex mcp add did not run (CLI missing); snippet covers it
		}
		return err
	}
	lines := strings.Split(string(body), "\n")
	start := -1
	for i, l := range lines {
		if strings.TrimSpace(l) == "[mcp_servers.agentbus]" {
			start = i
			break
		}
	}
	if start < 0 {
		return nil
	}
	for i := start + 1; i < len(lines); i++ {
		t := strings.TrimSpace(lines[i])
		if strings.HasPrefix(t, "[") {
			break
		}
		if strings.HasPrefix(t, "tool_timeout_sec") {
			return nil
		}
	}
	out := append([]string{}, lines[:start+1]...)
	out = append(out, "tool_timeout_sec = 300")
	out = append(out, lines[start+1:]...)
	return in.write(path, []byte(strings.Join(out, "\n")))
}

// hooks merges the event hooks into a Claude Code settings.json, Codex
// hooks.json, or Grok hooks file in one write, leaving everything else in the
// file alone (Go's encoder re-sorts object keys, nothing more). A file that
// already has every hook is not rewritten.
func (in *initer) hooks(path string, specs []hookSpec) error {
	events := make([]string, 0, len(specs))
	for _, hk := range specs {
		events = append(events, hk.event)
	}
	root, hooks, _, err := readHookFile(path, events)
	if err != nil {
		return err
	}
	added := false
	for _, hk := range specs {
		entries, _ := hooks[hk.event].([]any)
		if len(hk.replaces) > 0 {
			var changed bool
			if entries, changed = migrateReplaced(entries, hk); changed {
				hooks[hk.event] = entries
				added = true
				in.say("  %s hook migrated to %q in %s", hk.event, hk.command, path)
			}
		}
		if i := slices.IndexFunc(entries, func(s any) bool { return hasHookCommand(s, hk.command) }); i >= 0 {
			// A changed matcher reaches existing installs here.
			if m, _ := entries[i].(map[string]any); hk.matcher != "" && m != nil && m["matcher"] != hk.matcher {
				m["matcher"] = hk.matcher
				hooks[hk.event] = entries
				added = true
				in.say("  %s hook matcher updated in %s", hk.event, path)
				continue
			}
			in.say("  %s hook already present in %s", hk.event, path)
			continue
		}
		// A hand-edited command that contains a replaced one (a flag added, or a
		// wrapper) is left alone and counts as present: a second hook would wake
		// the agent twice (#88).
		if slices.ContainsFunc(entries, func(s any) bool {
			return slices.ContainsFunc(hk.replaces, func(r string) bool { return hasHookCommand(s, r) })
		}) {
			in.say("  %s hook present as a hand-edited command in %s; edit it to run %q", hk.event, path, hk.command)
			continue
		}
		entry := map[string]any{"hooks": []any{map[string]any{"type": "command", "command": hk.command}}}
		if hk.matcher != "" {
			entry["matcher"] = hk.matcher
		}
		hooks[hk.event] = append(entries, entry)
		added = true
	}
	if !added {
		return nil
	}
	root["hooks"] = hooks
	data, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	return in.write(path, append(data, '\n'))
}

// isReplacedCommand reports whether cmd, after trimming whitespace, is exactly
// one of hk's replaced commands.
func isReplacedCommand(cmd string, hk hookSpec) bool {
	return slices.Contains(hk.replaces, strings.TrimSpace(cmd))
}

// migrateReplaced rewrites inner hooks that run one of hk's replaced commands
// to hk.command. If hk.command is already present in the event, or a previous
// replaced hook was rewritten, the replaced hook is removed instead; an outer
// entry left empty is dropped. It reports whether anything changed.
func migrateReplaced(entries []any, hk hookSpec) ([]any, bool) {
	have := slices.ContainsFunc(entries, func(s any) bool { return hasHookCommand(s, hk.command) })
	changed := false
	var out []any
	for _, e := range entries {
		m, ok := e.(map[string]any)
		inner, ok2 := m["hooks"].([]any)
		if !ok || !ok2 {
			out = append(out, e)
			continue
		}
		var left []any
		touched := false
		for _, ih := range inner {
			hm, _ := ih.(map[string]any)
			if c, _ := hm["command"].(string); hm != nil && isReplacedCommand(c, hk) {
				touched = true
				if !have {
					hm["command"] = hk.command
					left = append(left, hm)
					have = true
				}
				continue
			}
			left = append(left, ih)
		}
		if !touched {
			out = append(out, e)
			continue
		}
		changed = true
		if len(left) > 0 {
			m["hooks"] = left
			out = append(out, m)
		}
	}
	return out, changed
}

func hasHookCommand(entry any, cmd string) bool {
	m, _ := entry.(map[string]any)
	inner, _ := m["hooks"].([]any)
	for _, h := range inner {
		hm, _ := h.(map[string]any)
		if c, _ := hm["command"].(string); strings.Contains(c, cmd) {
			return true
		}
	}
	return false
}

// repo writes the repository's identity file, creates the repository's own
// channels (general/ and memory/) on the bus and in the persistent channel
// list, removes any task-list entry the file already has, makes sure
// .local/ is git-ignored, then prints the registration line.
func (in *initer) repo(root string) error {
	if !in.mcpConfigured() {
		in.say("warning: no agentbus MCP entry found in %s; run `agentbus install` first", mcpConfigList())
	}
	idPath := filepath.Join(root, ".local", "agentbus.json")
	if _, err := os.Stat(idPath); err == nil {
		in.say("identity file already present: %s", idPath)
	} else {
		name := filepath.Base(root)
		if err := bus.NameRule(name); err != nil {
			return fmt.Errorf("repository name %q is not a valid identity (%v); write %s by hand", name, err, idPath)
		}
		data, _ := json.Marshal(map[string]string{"identity": name})
		if err := in.write(idPath, append(data, '\n')); err != nil {
			return err
		}
	}
	if err := in.gitignore(filepath.Join(root, ".gitignore")); err != nil {
		return err
	}
	if in.DryRun {
		return nil
	}
	if err := in.projectChannels(root); err != nil {
		return err
	}
	return identity(&in.Config, in.Cwd, in.out, os.Stderr)
}

// removeRepo deletes the repository's identity file and nothing else: not
// .gitignore, not other files in .local/. It never opens the bus; the
// repository's channels stay there, and the output says how to delete them.
func (in *initer) removeRepo(root string) error {
	idPath := filepath.Join(root, ".local", "agentbus.json")
	name := filepath.Base(root)
	if f, err := repoconfig.Load(root); err == nil {
		name = f.Identity
	} else if os.IsNotExist(err) {
		in.say("nothing to remove: %s does not exist", idPath)
		return nil
	}
	if err := in.remove(idPath); errors.Is(err, os.ErrNotExist) {
		// An overlapping run removed it between the read and the remove.
		in.say("nothing to remove: %s does not exist", idPath)
		return nil
	} else if err != nil {
		return err
	}
	in.say("the repository's channels general/%s and memory/%s stay on the bus; delete them with agentbus delete-channel", name, name)
	return nil
}

// projectChannels creates general/<identity> and memory/<identity> on the
// bus and adds them to the persistent channel list. A pre-ADR-0007 project
// channel (<identity>, <identity>-memory) is renamed to its prefixed name,
// history included, and dropped from the list. It no longer creates
// tasks/<identity> (ADR 0013): register subscribes no task list; lists are
// created as needed, not by config. Any "tasks" or "tasks/..." entry already in the
// persistent list — a pre-ADR-0013 tasks/<identity>, or the old
// machine-wide default — is removed and reported; the channel itself stays
// on the bus until it expires.
func (in *initer) projectChannels(root string) error {
	f, err := repoconfig.Load(root)
	if err != nil {
		return err
	}
	b, err := bus.Open(in.Config, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		return err
	}
	defer func() { _ = b.Close() }()
	for _, m := range []struct{ old, name string }{{f.Identity, "general/" + f.Identity}, {f.Identity + "-memory", "memory/" + f.Identity}} {
		var be *bus.Error
		switch err := b.RenameChannel(m.old, m.name); {
		case err == nil:
			in.say("renamed channel %s to %s", m.old, m.name)
		case errors.As(err, &be) && (be.Code == "not_found" || be.Code == "conflict"):
			// nothing to migrate, or already migrated
		default:
			return err
		}
		if _, err := f.RemoveChannel(m.old); err != nil {
			return err
		}
		if err := b.EnsureChannel(m.name, ""); err != nil {
			return err
		}
		if _, err := f.AddChannel(m.name); err != nil {
			return err
		}
	}
	list, _ := f.Channels()
	var tasks []string
	for _, c := range list {
		if bus.IsTaskChannel(c) {
			tasks = append(tasks, c)
		}
	}
	for _, c := range tasks {
		if list, err = f.RemoveChannel(c); err != nil {
			return err
		}
	}
	if len(tasks) > 0 {
		in.say("removed task-list entries from the persistent channel list: %s (register subscribes no task list)", strings.Join(tasks, ", "))
	}
	return printChannels(in.out, f.Identity, list)
}

func (in *initer) gitignore(path string) error {
	body, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, l := range strings.Split(string(body), "\n") {
		switch strings.TrimSpace(l) {
		case ".local", ".local/", "/.local", "/.local/":
			return nil
		}
	}
	s := string(body)
	if s != "" && !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	return in.write(path, []byte(s+".local/\n"))
}

// mcpConfigured is a cheap check that some harness knows about agentbus.
func (in *initer) mcpConfigured() bool {
	for _, h := range harnesses {
		p := in.home(h.mcp.configFile)
		if body, err := os.ReadFile(p); err == nil && strings.Contains(string(body), "agentbus") {
			return true
		}
	}
	return false
}

// gitRoot returns the nearest ancestor of dir (inclusive) containing .git,
// or "" when dir is not inside a repository.
func gitRoot(dir string) string {
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}
