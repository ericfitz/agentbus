package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// UninstallOptions configures Uninstall. Zero values mean "detect".
type UninstallOptions struct {
	Harness  string // "", "claude", "codex", "grok", or "antigravity": force one harness
	DryRun   bool   // print actions, change nothing
	Home     string // home directory; defaults to os.UserHomeDir
	LookPath func(string) (string, error)
	Run      func(name string, args ...string) error

	Purge      bool                   // also delete the config file and the bus data
	ConfigPath string                 // configuration file for --purge; "" means the default
	In         io.Reader              // the purge confirmation; defaults to os.Stdin
	OS         string                 // defaults to runtime.GOOS
	Executable func() (string, error) // defaults to os.Executable
}

// Uninstall reverses `install` for the harnesses on this machine: the MCP
// entry, the hooks and the files. With Purge it also deletes the config file
// and the bus data once no session is live. Per-repository identity files are
// left alone. It ends by saying where the agentbus binary is.
func Uninstall(o UninstallOptions, out io.Writer) error {
	if err := validHarness(o.Harness); err != nil {
		return err
	}
	if o.Home == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		o.Home = h
	}
	if o.LookPath == nil {
		o.LookPath = exec.LookPath
	}
	if o.Run == nil {
		o.Run = execRun
	}
	if o.In == nil {
		o.In = os.Stdin
	}
	if o.OS == "" {
		o.OS = runtime.GOOS
	}
	if o.Executable == nil {
		o.Executable = os.Executable
	}
	in := &initer{
		InitOptions: InitOptions{Harness: o.Harness, DryRun: o.DryRun, Home: o.Home, LookPath: o.LookPath, Run: o.Run},
		out:         out,
	}
	did := false
	for _, h := range harnesses {
		if !in.wants(h) {
			continue
		}
		did = true
		if err := in.uninstall(h); err != nil {
			return err
		}
	}
	if did {
		in.say("done: restart the harness")
	} else {
		in.say("%s", in.noHarnessMessage())
	}
	var purgeErr error
	if o.Purge {
		purgeErr = in.purge(o)
	}
	in.say("%s", binaryPointer(o.OS, o.Executable))
	return purgeErr
}

// binaryPointer says where the agentbus binary is and how to remove it:
// uninstall never deletes the binary it is running from.
func binaryPointer(osName string, exe func() (string, error)) string {
	var b strings.Builder
	dir := ""
	if p, err := exe(); err == nil {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			p = r
		}
		dir = dirOf(osName, p)
		b.WriteString(p + "\n")
	}
	b.WriteString("the agentbus binary is still installed; if you installed it with Homebrew (brew uninstall agentbus) or winget (winget uninstall ericfitz.agentbus), use that, otherwise delete the file")
	if osName == "windows" {
		if dir == "" {
			dir = "its directory"
		}
		b.WriteString("\nif install.ps1 put it on your PATH, remove " + dir + " from your user PATH")
	}
	return b.String()
}

// dirOf is the directory of p. For a Windows path it splits at either
// separator, so the result does not depend on the OS running this code.
func dirOf(osName, p string) string {
	if osName != "windows" {
		return filepath.Dir(p)
	}
	i := strings.LastIndexAny(p, `/\`)
	if i < 0 {
		return "."
	}
	if i == 0 || p[i-1] == ':' {
		return p[:i+1]
	}
	return p[:i]
}

// uninstall reverses install for one harness. The hook file is parsed before
// anything changes, so an invalid file leaves the harness untouched.
func (in *initer) uninstall(h harness) error {
	in.say("%s:", h.title)
	hookPath := in.home(h.hookFile)
	if h.hookFormat == hookFormatAntigravity {
		root, group, err := readAntigravityHooks(hookPath, h.hooks)
		if err != nil {
			return err
		}
		in.removeMCP(h.mcp)
		if err := in.removeAntigravityHooks(hookPath, h.hooks, root, group); err != nil {
			return err
		}
	} else {
		events := make([]string, 0, len(h.hooks))
		for _, hk := range h.hooks {
			events = append(events, hk.event)
		}
		root, _, present, err := readHookFile(hookPath, events)
		if err != nil {
			return err
		}
		in.removeMCP(h.mcp)
		if err := in.removeHooks(h, hookPath, root, present); err != nil {
			return err
		}
	}
	for _, f := range h.files {
		p := in.home(f.path)
		if err := in.removeStaleBackup(p); err != nil {
			return err
		}
		if _, err := os.Stat(p); err != nil {
			if os.IsNotExist(err) {
				in.say("  %s not present", p)
				in.removeEmptyParents(p, in.configRootOf(h)) // an interrupted run may have left it empty
				continue
			}
			return err
		}
		if err := in.remove(p); err != nil {
			return err
		}
		in.removeEmptyParents(p, in.configRootOf(h))
	}
	return nil
}

// readHookFile parses and type-checks a nested hooks file. A missing file or
// a "null" body is an empty root; "null" means absent at every level. The top
// level must be an object, "hooks" an object, and each listed event an array;
// anything else is an error naming path, so nothing is changed before the file
// is fixed. hooks is the live root["hooks"] map when present, else a new map
// not yet attached to root. present is false only for a missing file.
func readHookFile(path string, events []string) (root, hooks map[string]any, present bool, err error) {
	body, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return map[string]any{}, map[string]any{}, false, nil
	}
	if err != nil {
		return nil, nil, false, err
	}
	bad := func(format string, a ...any) error {
		return fmt.Errorf("%s: %s (fix or remove it, then rerun)", path, fmt.Sprintf(format, a...))
	}
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		return nil, nil, false, bad("%v", err)
	}
	if v == nil { // "null"
		return map[string]any{}, map[string]any{}, true, nil
	}
	root, ok := v.(map[string]any)
	if !ok {
		return nil, nil, false, bad("top level must be a JSON object")
	}
	hooks = map[string]any{}
	if hv := root["hooks"]; hv != nil {
		if hooks, ok = hv.(map[string]any); !ok {
			return nil, nil, false, bad(`"hooks" must be a JSON object`)
		}
	}
	for _, ev := range events {
		if e := hooks[ev]; e != nil {
			if _, ok := e.([]any); !ok {
				return nil, nil, false, bad("hooks.%s must be an array", ev)
			}
		}
	}
	return root, hooks, true, nil
}

// removeMCP unregisters the MCP server through the harness CLI, or prints
// what to remove by hand when the CLI is missing. A failure is reported, not
// fatal: agentbus may never have been registered.
func (in *initer) removeMCP(m mcpSpec) {
	if _, err := in.LookPath(m.cli); err != nil {
		in.say("  %s CLI not on PATH; remove this yourself:\n  %s", m.cli, m.snippet)
		return
	}
	args := strings.Join(m.remove, " ")
	if err := in.run(m.cli, m.remove...); err != nil {
		in.say("  %s %s failed (agentbus may not have been registered): %v", m.cli, args, err)
		return
	}
	if !in.DryRun {
		in.say("  unregistered the agentbus MCP server via %s %s", m.cli, args)
	}
}

// removeHooks strips h's agentbus hooks from the parsed hook file in one
// write, deleting the file when it is agentbus's alone and nothing is left.
func (in *initer) removeHooks(h harness, path string, root map[string]any, present bool) error {
	hooks, _ := root["hooks"].(map[string]any)
	changed := false
	for _, hk := range h.hooks {
		entries, ok := hooks[hk.event].([]any)
		if !ok {
			continue
		}
		var kept []any
		for _, e := range entries {
			left, removed, drop := stripHookCommands(e, h.hooks)
			changed = changed || removed
			if !drop {
				kept = append(kept, left)
			}
		}
		if len(kept) == 0 {
			if len(entries) == 0 {
				continue // the user's own empty list; this run did not empty it
			}
			delete(hooks, hk.event)
		} else {
			hooks[hk.event] = kept
		}
	}
	if !present || !changed {
		in.say("  agentbus hooks not present in %s", path)
		return nil
	}
	if len(hooks) == 0 {
		delete(root, "hooks")
	}
	if h.ownHookFile && len(root) == 0 {
		if err := in.remove(path); err != nil {
			return err
		}
		in.removeEmptyParents(path, in.configRootOf(h))
		return nil
	}
	data, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	return in.write(path, append(data, '\n'))
}

// stripHookCommands removes from one outer hook entry every inner hook that
// runs one of specs' commands. It returns the entry to keep, whether anything
// was removed, and whether to drop the entry (no inner hook is left). An entry
// that is not a hook object is kept unchanged.
func stripHookCommands(entry any, specs []hookSpec) (kept any, removed, drop bool) {
	m, ok := entry.(map[string]any)
	if !ok {
		return entry, false, false
	}
	inner, ok := m["hooks"].([]any)
	if !ok {
		return entry, false, false
	}
	var left []any
	for _, ih := range inner {
		match := false
		for _, s := range specs {
			// Uninstall keeps its substring match, for the spec command and
			// for every command it replaced; only install's rewrite is exact.
			one := map[string]any{"hooks": []any{ih}}
			if hasHookCommand(one, s.command) || slices.ContainsFunc(s.replaces, func(r string) bool { return hasHookCommand(one, r) }) {
				match = true
				break
			}
		}
		if match {
			removed = true
		} else {
			left = append(left, ih)
		}
	}
	if !removed {
		return entry, false, false
	}
	if len(left) == 0 {
		return nil, true, true
	}
	m["hooks"] = left
	return m, true, false
}

// configRootOf is the harness's configRoot under home, or "" when it has none.
func (in *initer) configRootOf(h harness) string {
	if h.configRoot == "" {
		return ""
	}
	return in.home(h.configRoot)
}

// removeEmptyParents removes the now-empty directories above path, going up
// and stopping at the first one that is not empty or that sits directly under
// home (the harness's own directory, which agentbus did not create). A
// non-empty stop is a directory it never removes, nor anything above it.
func (in *initer) removeEmptyParents(path, stop string) {
	if in.DryRun {
		return
	}
	home := filepath.Clean(in.Home)
	if stop != "" {
		stop = filepath.Clean(stop)
	}
	for dir := filepath.Dir(path); dir != stop && dir != home && filepath.Dir(dir) != home && filepath.Dir(dir) != dir; dir = filepath.Dir(dir) {
		if fi, err := os.Lstat(dir); err != nil || !fi.Mode().IsDir() {
			return // gone, or a symlink: never unlink the user's link
		}
		if os.Remove(dir) != nil { // not empty
			return
		}
	}
}
