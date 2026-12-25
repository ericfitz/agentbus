package cli

import (
	"fmt"
	"path/filepath"
	"strings"
)

// mcpSpec describes how a harness's CLI registers the agentbus MCP server.
type mcpSpec struct {
	cli         string   // harness CLI name, e.g. "claude"
	add, remove []string // args after the CLI name
	snippet     string   // printed when the CLI is not on PATH
	configFile  string   // relative to home; mcpConfigured reads it
	// present reports whether configFile's body already holds the entry add
	// would write, so install leaves the file (and the CLI) alone.
	present func(body []byte) bool
}

// hookFormat is the shape of a harness's hooks file.
type hookFormat int

const (
	hookFormatNested      hookFormat = iota // Claude Code, Codex, Grok: {"hooks":{event:[{matcher?,hooks:[...]}]}}
	hookFormatAntigravity                   // {"agentbus":{event:[handler,...]}}
)

// hookSpec is one event hook that runs command. replaces lists older commands
// that install rewrites to command and uninstall also removes; install rewrites
// only an exact match (see isReplacedCommand). A command that merely contains
// one (hand-edited) is left alone and counts as present (#88).
type hookSpec struct {
	event, command, matcher string
	replaces                []string
}

// fileSpec is a file install writes under the home directory.
type fileSpec struct {
	path    string // relative to home, slash-separated
	content []byte
}

// harness is everything install knows about one agent harness. install, and the
// uninstall that mirrors it, are driven entirely by this table.
type harness struct {
	name, title string   // "claude"/"Claude Code"
	dirs        []string // [".claude"], relative to home; any one existing detects the harness
	configRoot  string   // relative to home; removeEmptyParents never removes it or anything above it; "" means the harness's own directory rule
	hookFormat  hookFormat
	mcp         mcpSpec
	hookFile    string // relative to home
	ownHookFile bool   // true when the file is agentbus's alone (Grok), so uninstall may delete it
	hooks       []hookSpec
	files       []fileSpec
	extra       func(in *initer, h harness) error // runs after the MCP step
	notes       []string                          // printed last, each indented
}

var harnesses = []harness{
	{
		name: "claude", title: "Claude Code", dirs: []string{".claude"},
		mcp: mcpSpec{
			cli:        "claude",
			remove:     []string{"mcp", "remove", "-s", "user", "agentbus"},
			add:        []string{"mcp", "add", "-s", "user", "agentbus", "--", "agentbus", "mcp"},
			snippet:    `{ "mcpServers": { "agentbus": { "command": "agentbus", "args": ["mcp"] } } }` + " in ~/.claude.json",
			configFile: ".claude.json",
			present:    jsonMCPPresent,
		},
		hookFile: ".claude/settings.json",
		hooks: []hookSpec{
			{"SessionStart", hookCommand, "", nil},
			{"Stop", stopHookClaudeCommand, "", []string{stopHookCommand}},
			{"UserPromptSubmit", unparkHookCommand, "", nil},
			{"SubagentStart", subagentHookCommand, "", nil},
			{"SubagentStop", subagentHookCommand, "", nil},
			// shortcut: Claude Code only, upgrade when another harness exposes a permission-prompt hook
			{"Notification", notifyHookCommand, "permission_prompt|elicitation_dialog", nil},
		},
		files: skillFiles(".claude/"),
	},
	{
		name: "codex", title: "Codex", dirs: []string{".codex"},
		mcp: mcpSpec{
			cli:        "codex",
			remove:     []string{"mcp", "remove", "agentbus"},
			add:        []string{"mcp", "add", "agentbus", "--", "agentbus", "mcp"},
			snippet:    "[mcp_servers.agentbus]\n  command = \"agentbus\"\n  args = [\"mcp\"]\n  tool_timeout_sec = 300\n  in ~/.codex/config.toml",
			configFile: ".codex/config.toml",
			present:    tomlMCPPresent,
		},
		// A long receive wait must not be cut off by Codex's default tool timeout.
		extra: func(in *initer, h harness) error {
			return in.codexTimeout(filepath.Join(in.Home, ".codex", "config.toml"))
		},
		hookFile: ".codex/hooks.json",
		hooks: []hookSpec{
			{"SessionStart", hookCommand, "startup|resume|clear|fork", nil},
			{"Stop", stopHookCodexCommand, "", []string{stopHookCommand}},
			{"UserPromptSubmit", unparkHookCodexCommand, "", []string{unparkHookCommand}},
			// No SubagentStop: a Codex subagent's own MCP process ends its row.
			{"SubagentStart", subagentHookCommand, "", nil},
		},
		files: append([]fileSpec{
			// Codex does not surface MCP prompts (openai/codex issue 5059), so the
			// in-session command is a custom prompt file (/prompts:agentbus).
			{".codex/prompts/agentbus.md", []byte(codexPrompt)},
		}, skillFiles(".agents/")...),
		notes: []string{"Codex asks you to trust the SessionStart, Stop, UserPromptSubmit and SubagentStart hooks the first time they run; accept them. Codex asks again when a hook's command or matcher changes and skips an untrusted hook until you do"},
	},
	{
		name: "grok", title: "Grok Build", dirs: []string{".grok"},
		mcp: mcpSpec{
			cli: "grok",
			// Default tool_timeout_sec is 6000, already above receive_max_wait_seconds.
			remove:     []string{"mcp", "remove", "--scope", "user", "agentbus"},
			add:        []string{"mcp", "add", "--scope", "user", "agentbus", "--", "agentbus", "mcp"},
			snippet:    "[mcp_servers.agentbus]\n  command = \"agentbus\"\n  args = [\"mcp\"]\n  in ~/.grok/config.toml",
			configFile: ".grok/config.toml",
			present:    tomlMCPPresent,
		},
		// No SessionStart hook: Grok ignores its stdout, so grokRule does that job.
		// Grok does read Stop hook stdout, and ~/.grok/hooks/*.json is trusted.
		hookFile:    ".grok/hooks/agentbus.json",
		ownHookFile: true,
		hooks: []hookSpec{
			{"Stop", stopHookCommand, "", nil},
			{"UserPromptSubmit", unparkHookCommand, "", nil},
		},
		files: append([]fileSpec{
			{".grok/commands/agentbus.md", []byte(codexPrompt)},
			{".grok/rules/agentbus.md", []byte(grokRule)},
		}, skillFiles(".grok/")...),
	},
	{
		name: "antigravity", title: "Antigravity",
		dirs:       []string{".gemini/antigravity-cli", ".gemini/antigravity", ".gemini/antigravity-ide"},
		configRoot: ".gemini/config",
		mcp: mcpSpec{
			cli:        "agy",
			remove:     []string{"mcp", "remove", "agentbus"},
			add:        []string{"mcp", "add", "agentbus", "--", "agentbus", "mcp"},
			snippet:    `{ "mcpServers": { "agentbus": { "command": "agentbus", "args": ["mcp"] } } }` + " in ~/.gemini/config/mcp_config.json",
			configFile: ".gemini/config/mcp_config.json",
			present:    jsonMCPPresent,
		},
		hookFile:   ".gemini/config/hooks.json",
		hookFormat: hookFormatAntigravity,
		hooks: []hookSpec{
			{"SessionStart", "agentbus identity -format antigravity", "", nil},
			{"PreInvocation", "agentbus unpark -format antigravity", "", nil},
			{"Stop", "agentbus stop-hook -format antigravity", "", nil},
		},
		files: skillFiles(".gemini/config/"),
		notes: []string{
			"Antigravity's terminal sandbox settings are left untouched (MCP tools and all hooks run outside the sandbox). For optional shell commands (agentbus wait/park/config) under the sandbox, approve BypassSandbox when prompted or allow ~/.config/agentbus and ~/.local/share/agentbus in ~/.gemini/antigravity-cli/settings.json (see docs/install.md).",
		},
	},
}

// harnessNames returns the harness names in table order.
func harnessNames() []string {
	names := make([]string, len(harnesses))
	for i, h := range harnesses {
		names[i] = h.name
	}
	return names
}

// mcpConfigList renders the MCP config files for messages, joined like
// harnessNameList: "~/.claude.json, ~/.codex/config.toml, or ~/.grok/config.toml".
func mcpConfigList() string {
	f := make([]string, len(harnesses))
	for i, h := range harnesses {
		f[i] = "~/" + h.mcp.configFile
	}
	if len(f) < 2 {
		return strings.Join(f, "")
	}
	return strings.Join(f[:len(f)-1], ", ") + ", or " + f[len(f)-1]
}

// harnessNameList renders the names for messages: "claude, codex, or grok".
func harnessNameList() string {
	n := harnessNames()
	if len(n) < 2 {
		return strings.Join(n, "")
	}
	return strings.Join(n[:len(n)-1], ", ") + ", or " + n[len(n)-1]
}

// HarnessNameList is harnessNameList for the command's flag help.
func HarnessNameList() string { return harnessNameList() }

// validHarness accepts "" (detect) or a harness name.
func validHarness(name string) error {
	if name == "" {
		return nil
	}
	for _, h := range harnesses {
		if h.name == name {
			return nil
		}
	}
	return fmt.Errorf("--harness must be %s, got %q", harnessNameList(), name)
}

// home resolves a table path (slash-separated, relative to home).
func (in *initer) home(rel string) string {
	return filepath.Join(in.Home, filepath.FromSlash(rel))
}

// install configures one harness: MCP entry, extra step, hooks, files, notes.
func (in *initer) install(h harness) error {
	in.say("%s:", h.title)
	var agRoot, agGroup map[string]any
	if h.hookFormat == hookFormatAntigravity {
		// Validate before any CLI runs, so a bad hooks.json changes nothing.
		var err error
		if agRoot, agGroup, err = readAntigravityHooks(in.home(h.hookFile), h.hooks); err != nil {
			return err
		}
	}
	if err := in.mcpEntry(h.mcp); err != nil {
		return err
	}
	if h.extra != nil {
		if err := h.extra(in, h); err != nil {
			return err
		}
	}
	if err := in.installHooks(h, agRoot, agGroup); err != nil {
		return err
	}
	for _, f := range h.files {
		if err := in.writeOwned(in.home(f.path), f.content); err != nil {
			return err
		}
	}
	for _, n := range h.notes {
		in.say("  %s", n)
	}
	return nil
}

// installHooks writes h's hooks in the shape its hooks file uses. agRoot and
// agGroup are Antigravity's hooks.json as install already parsed it.
func (in *initer) installHooks(h harness, agRoot, agGroup map[string]any) error {
	if h.hookFormat == hookFormatAntigravity {
		return in.antigravityHooks(in.home(h.hookFile), h.hooks, agRoot, agGroup)
	}
	return in.hooks(in.home(h.hookFile), h.hooks)
}

// noHarnessMessage is the line printed when no harness directory exists.
func (in *initer) noHarnessMessage() string {
	var dirs []string
	for _, h := range harnesses {
		for _, d := range h.dirs {
			dirs = append(dirs, in.home(d))
		}
	}
	last := len(dirs) - 1
	return fmt.Sprintf("no harness found (no %s, or %s); use --harness %s to force one",
		strings.Join(dirs[:last], ", "), dirs[last], strings.Join(harnessNames(), "|"))
}
