package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"slices"
)

// antigravityGroup is the named hook group agentbus owns in Antigravity's
// hooks.json. Other top-level groups belong to the user.
const antigravityGroup = "agentbus"

// readAntigravityHooks parses and type-checks path. A missing file or a "null"
// body is an empty root. The top level must be an object, the "agentbus"
// group (when present) an object, and each managed event under it (when
// present) an array of objects; anything else is an error naming path, so
// nothing is changed before the file is fixed. group is the live "agentbus"
// map when present, else a new empty map not yet attached to root.
func readAntigravityHooks(path string, specs []hookSpec) (root, group map[string]any, present bool, err error) {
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
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, nil, false, bad("file is empty")
	}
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
	group = map[string]any{}
	if g := root[antigravityGroup]; g != nil { // null means absent
		if group, ok = g.(map[string]any); !ok {
			return nil, nil, false, bad("%q must be a JSON object", antigravityGroup)
		}
	}
	for _, hk := range specs {
		e := group[hk.event]
		if e == nil { // absent or null
			continue
		}
		arr, ok := e.([]any)
		if !ok {
			return nil, nil, false, bad("%s.%s must be an array", antigravityGroup, hk.event)
		}
		for _, h := range arr {
			if _, ok := h.(map[string]any); !ok {
				return nil, nil, false, bad("%s.%s must hold only objects", antigravityGroup, hk.event)
			}
		}
	}
	return root, group, true, nil
}

// antigravityHandlerIs reports whether h is agentbus's handler for command:
// the command matches exactly and the type is "command" or absent.
func antigravityHandlerIs(h any, command string) bool {
	m, ok := h.(map[string]any)
	if !ok {
		return false
	}
	if c, _ := m["command"].(string); c != command {
		return false
	}
	t, has := m["type"]
	return !has || t == "command"
}

// antigravityHooks merges specs into the "agentbus" group of hooks.json in one
// write. Handlers already present are left alone; a file with all of them is
// not rewritten. Unrecognized keys and other groups are kept.
func (in *initer) antigravityHooks(path string, specs []hookSpec) error {
	root, group, _, err := readAntigravityHooks(path, specs)
	if err != nil {
		return err
	}
	added := false
	for _, hk := range specs {
		entries, _ := group[hk.event].([]any)
		if slices.ContainsFunc(entries, func(h any) bool { return antigravityHandlerIs(h, hk.command) }) {
			in.say("  %s hook already present in %s", hk.event, path)
			continue
		}
		group[hk.event] = append(entries, map[string]any{"type": "command", "command": hk.command})
		added = true
	}
	if !added {
		return nil
	}
	root[antigravityGroup] = group
	data, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	return in.write(path, append(data, '\n'))
}

// removeAntigravityHooks removes only the exactly matching handlers, deletes
// an event key it emptied and the group when no key remains, and writes once,
// only when something was removed.
func (in *initer) removeAntigravityHooks(path string, specs []hookSpec) error {
	root, group, present, err := readAntigravityHooks(path, specs)
	if err != nil {
		return err
	}
	changed := false
	for _, hk := range specs {
		entries, _ := group[hk.event].([]any)
		var kept []any
		for _, h := range entries {
			if antigravityHandlerIs(h, hk.command) {
				changed = true
				continue
			}
			kept = append(kept, h)
		}
		if len(kept) == len(entries) {
			continue
		}
		if len(kept) == 0 {
			delete(group, hk.event)
		} else {
			group[hk.event] = kept
		}
	}
	if !present || !changed {
		in.say("  agentbus hooks not present in %s", path)
		return nil
	}
	if len(group) == 0 {
		delete(root, antigravityGroup)
	}
	data, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	return in.write(path, append(data, '\n'))
}
