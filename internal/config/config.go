// Package config loads and validates the single Agentbus JSON configuration file.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

type Config struct {
	DataDirectory          string `json:"data_directory"`
	SQLiteBudgetMiB        int    `json:"sqlite_budget_mib"`
	MessageRetentionHours  int    `json:"message_retention_hours"`
	CleanupFreePercent     int    `json:"cleanup_free_percent"`
	CleanupIntervalSeconds int    `json:"cleanup_interval_seconds"`
	CursorIdleHours        int    `json:"cursor_idle_hours"`
	TombstoneMinHours      int    `json:"tombstone_min_hours"`
	// TaskIdleHours, TaskExpiryHours, and MemoryExpiryHours are the
	// inactivity periods of ADR 0013: the TUI's idle marker for a task
	// channel, the maintenance tick's deletion of an inactive task channel,
	// and its tombstoning of an unaccessed memory. 0 disables the rule.
	// The four MemoryNoise* and MemoryIncorrectPrune* keys drive the tick's
	// memory hygiene (#53): a memory never reported USED is soft-pruned once
	// it has been served MemoryNoiseServes times since its grace period
	// began and that period (MemoryNoiseGraceHours) is over; a memory
	// flagged INCORRECT and not re-confirmed is soft-pruned after
	// MemoryIncorrectPruneHours and more than MemoryIncorrectPruneServes
	// serves. Either key of a rule at 0 disables that rule.
	TaskIdleHours                int               `json:"task_idle_hours"`
	TaskExpiryHours              int               `json:"task_expiry_hours"`
	MemoryExpiryHours            int               `json:"memory_expiry_hours"`
	MemoryNoiseGraceHours        int               `json:"memory_noise_grace_hours"`
	MemoryNoiseServes            int               `json:"memory_noise_serves"`
	MemoryIncorrectPruneHours    int               `json:"memory_incorrect_prune_hours"`
	MemoryIncorrectPruneServes   int               `json:"memory_incorrect_prune_serves"`
	ReceiptRetentionMinutes      int               `json:"receipt_retention_minutes"`
	MaxMessageKiB                int               `json:"max_message_kib"`
	SendMessagesPerSecond        int               `json:"send_messages_per_second"`
	SendKiBPerSecond             int               `json:"send_kib_per_second"`
	ReceiveDefaultCount          int               `json:"receive_default_count"`
	ReceiveMaxCount              int               `json:"receive_max_count"`
	ReceiveMaxWaitSeconds        int               `json:"receive_max_wait_seconds"`
	ResultDefaultKiB             int               `json:"result_default_kib"`
	DiscoveryEnabled             bool              `json:"discovery_enabled"`
	InspectionCommand            []string          `json:"inspection_command"`
	InspectionTimeoutSeconds     float64           `json:"inspection_timeout_seconds"`
	EmbeddingEndpoint            string            `json:"embedding_endpoint"`
	EmbeddingModel               string            `json:"embedding_model"`
	EmbeddingAPIKeyFile          string            `json:"embedding_api_key_file"`
	EmbeddingAPIKeyEnv           string            `json:"embedding_api_key_env"`
	EmbeddingQueryTimeoutSeconds float64           `json:"embedding_query_timeout_seconds"`
	LogLevel                     string            `json:"log_level"`
	TUIName                      string            `json:"tui_name"`
	Theme                        string            `json:"theme"`    // name of the entry in Themes the TUI applies
	Themes                       []Theme           `json:"themes"`   // named color sets; the TUI falls back to DefaultTheme per missing or invalid value
	Icons                        string            `json:"icons"`    // emoji (default), nerdfont, or custom
	IconMap                      map[string]string `json:"icon_map"` // custom: icon name -> glyph, overriding a subset of emoji
	// StatusHistoryCount is how many statuses per identity are kept;
	// StatusOfflineHours how long a non-live identity stays on the board;
	// StatusStaleMinutes how old a working status may be before the nudge
	// fires (0 disables it).
	StatusHistoryCount int `json:"status_history_count"`
	StatusOfflineHours int `json:"status_offline_hours"`
	StatusStaleMinutes int `json:"status_stale_minutes"`
	// UpgradeDrainMinutes is how long a coordinated upgrade waits for agents
	// to finish before it forces the restart.
	UpgradeDrainMinutes int `json:"upgrade_drain_minutes"`
	TUIRailWidth        int `json:"tui_rail_width"` // channel rail columns the TUI saves on < and >; 0 means the default
	// CodexWake lets `agentbus mcp` start a turn in an idle Codex thread when
	// a message arrives for its agent. A process reads it once, at register.
	CodexWake bool `json:"codex_wake"`
	// CodexWakeUnloaded (default false) lets a live agentbus process start an
	// unattended turn in a closed Codex thread when a direct message arrives
	// for that thread's agent. The turn runs under the thread's stored sandbox
	// and approval policy; with Codex's `approvals_reviewer = 'auto_review'`
	// such a turn can run commands outside the sandbox with no person present.
	// A process reads it once, at start.
	CodexWakeUnloaded bool `json:"codex_wake_unloaded"`
	// Tags is the allowed tag list (the core vocabulary by default; a file
	// that has the key replaces it wholesale). TagEnforcement is what the
	// MCP send tool does with a tag outside it: warn or reject. A process
	// reads both once, at start.
	Tags           []string `json:"tags"`
	TagEnforcement string   `json:"tag_enforcement"`
	// Channels and Agents hold per-channel and per-agent send rules for the
	// MCP send tool (#106, ADR 0042); a process reads them once, at start.
	Channels map[string]SendRules `json:"channels"`
	Agents   map[string]SendRules `json:"agents"`

	// Path is the config file that was loaded (or would have been). Not a setting.
	Path string `json:"-"`
}

func Default() Config {
	return Config{
		DataDirectory:                defaultDataDirectory(),
		SQLiteBudgetMiB:              2048,
		MessageRetentionHours:        168,
		CleanupFreePercent:           25,
		CleanupIntervalSeconds:       60,
		CursorIdleHours:              72,
		TombstoneMinHours:            72,
		TaskIdleHours:                168,
		TaskExpiryHours:              336,
		MemoryExpiryHours:            8760,
		MemoryNoiseGraceHours:        720,
		MemoryNoiseServes:            20,
		MemoryIncorrectPruneHours:    336,
		MemoryIncorrectPruneServes:   5,
		StatusHistoryCount:           20,
		StatusOfflineHours:           24,
		StatusStaleMinutes:           30,
		UpgradeDrainMinutes:          30,
		CodexWake:                    true,
		ReceiptRetentionMinutes:      60,
		MaxMessageKiB:                64,
		SendMessagesPerSecond:        100,
		SendKiBPerSecond:             1024,
		ReceiveDefaultCount:          100,
		ReceiveMaxCount:              1000,
		ReceiveMaxWaitSeconds:        60,
		ResultDefaultKiB:             64,
		DiscoveryEnabled:             true,
		InspectionCommand:            []string{},
		InspectionTimeoutSeconds:     5,
		EmbeddingQueryTimeoutSeconds: 10,
		LogLevel:                     "info",
		TUIName:                      DefaultTUIName(),
		Theme:                        "default",
		Themes:                       []Theme{DefaultTheme()},
		Icons:                        "emoji",
		Tags:                         DefaultTags(),
		TagEnforcement:               "warn",
	}
}

// Theme is one named set of TUI colors. Values are not validated at load
// time: the TUI substitutes DefaultTheme's value for any that is missing or
// not a color (see ColorIndex).
type Theme struct {
	Name              string `json:"name"`
	Background        string `json:"background"`
	Text              string `json:"text"`
	Dim               string `json:"dim"`
	Timestamp         string `json:"timestamp"`
	Tag               string `json:"tag"`
	Agent             string `json:"agent"`
	User              string `json:"user"`
	Memory            string `json:"memory"`
	Tasks             string `json:"tasks"`
	Health            string `json:"health"`
	Warn              string `json:"warn"`
	Error             string `json:"error"`
	Selection         string `json:"selection"`
	SelectionInactive string `json:"selection_inactive"`
	SelectionText     string `json:"selection_text"`
	Unsaved           string `json:"unsaved"`
}

// DefaultTheme is the built-in "default" theme and the per-value fallback.
func DefaultTheme() Theme {
	return Theme{Name: "default", Background: "default", Text: "default", Dim: "brightblack", Timestamp: "brightblack", Tag: "brightblack", Agent: "cyan", User: "yellow", Memory: "magenta", Tasks: "yellow", Health: "green", Warn: "yellow", Error: "red", Selection: "blue", SelectionInactive: "brightblack", SelectionText: "black", Unsaved: "yellow"}
}

// Colors lists the theme's values as (key, value) pairs in a fixed order,
// keyed by the JSON field names.
func (t Theme) Colors() [][2]string {
	return [][2]string{
		{"background", t.Background},
		{"text", t.Text},
		{"dim", t.Dim},
		{"timestamp", t.Timestamp},
		{"tag", t.Tag},
		{"agent", t.Agent},
		{"user", t.User},
		{"memory", t.Memory},
		{"tasks", t.Tasks},
		{"health", t.Health},
		{"warn", t.Warn},
		{"error", t.Error},
		{"selection", t.Selection},
		{"selection_inactive", t.SelectionInactive},
		{"selection_text", t.SelectionText},
		{"unsaved", t.Unsaved},
	}
}

// FindTheme returns the entry of Themes named name, or false.
func (c Config) FindTheme(name string) (Theme, bool) {
	for _, t := range c.Themes {
		if t.Name == name {
			return t, true
		}
	}
	return Theme{}, false
}

var ansiNames = []string{"black", "red", "green", "yellow", "blue", "magenta", "cyan", "white"}

// ColorForms is the accepted-values sentence for the TUI's theme warning.
const ColorForms = "black, red, green, yellow, blue, magenta, cyan, white, their bright forms such as brightblack, 0-15, or default"

// ColorIndex parses a color setting: the sixteen ANSI names (bright forms
// prefixed with "bright"), the integers 0-15, or "default" (-1);
// case-insensitive, surrounding whitespace ignored. Only ANSI colors are
// accepted on purpose: #RGB is rejected so a later version can add it
// without silently changing behavior.
func ColorIndex(s string) (int, error) {
	v := strings.ToLower(strings.TrimSpace(s))
	if v == "default" {
		return -1, nil
	}
	if n, err := strconv.Atoi(v); err == nil {
		if n < 0 || n > 15 {
			return 0, errors.New("index out of range")
		}
		return n, nil
	}
	base, bright := strings.CutPrefix(v, "bright")
	for i, name := range ansiNames {
		if base == name {
			if bright {
				i += 8
			}
			return i, nil
		}
	}
	return 0, errors.New("unknown color")
}

// DefaultTUIName is the OS user name, the identity `agentbus tui` registers
// under unless tui_name or --as says otherwise. On Windows user.Current
// returns DOMAIN\name; keep the part after the last backslash. A '/' would
// fail the bus's name rule, so it is replaced. Under go test it is fixed: the
// bus refuses names that look like it, and tests register names of their own.
func DefaultTUIName() string {
	if testing.Testing() {
		return "human"
	}
	u, err := user.Current()
	if err != nil || u.Username == "" {
		return "human"
	}
	name := u.Username
	if i := strings.LastIndex(name, `\`); i >= 0 {
		name = name[i+1:]
	}
	return strings.ReplaceAll(name, "/", "-")
}

// DefaultPath is the config file used when neither --config nor AGENTBUS_CONFIG
// is set: ~/.config/agentbus/config.json on Unix, %AppData%\agentbus\config.json
// on Windows.
func DefaultPath() (string, error) {
	return defaultConfigPath()
}

// ResolvePath is path, else AGENTBUS_CONFIG, else the default path.
func ResolvePath(path string) (string, error) {
	if path == "" {
		path = os.Getenv("AGENTBUS_CONFIG")
	}
	if path == "" {
		return DefaultPath()
	}
	return path, nil
}

// Load reads path (or AGENTBUS_CONFIG, or the default path), applies defaults,
// validates strictly, then applies AGENTBUS_DATA_DIR. A missing file means defaults.
func Load(path string) (Config, string, error) {
	c := Default()
	path, err := ResolvePath(path)
	if err != nil {
		return c, "", err
	}
	body, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return c, path, fmt.Errorf("read %s: %w", path, err)
	case len(bytes.TrimSpace(body)) == 0:
		// A missing file means defaults (handled above); an existing but
		// empty file is malformed, but json.Decode's bare "EOF" for it is
		// unhelpful, so name the problem instead.
		return c, path, fmt.Errorf("%s: file is empty, expected a JSON object", path)
	default:
		// Decoding a JSON array into a non-empty slice reuses its elements,
		// so the file's first theme would inherit the built-in default's
		// values; start from an empty list instead and put the built-in
		// "default" back below if the file did not define one.
		c.Themes = nil
		c.Tags = nil
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&c); err != nil {
			var ute *json.UnmarshalTypeError
			if errors.As(err, &ute) && (ute.Field == "channels" || ute.Field == "agents") {
				return c, path, fmt.Errorf("%s: %q must be an object keyed by name", path, ute.Field)
			}
			return c, path, fmt.Errorf("%s: %w", path, err)
		}
		if c.Tags == nil { // key absent ([] decodes non-nil)
			c.Tags = DefaultTags()
		}
		if _, ok := c.FindTheme("default"); !ok {
			c.Themes = append(c.Themes, DefaultTheme())
		}
		// The config file must hold exactly one JSON object: Decoder.Decode
		// only reads one value and, unlike json.Unmarshal, silently ignores
		// anything after it. A second Decode on the same stream must find
		// nothing but EOF, else there is trailing content (another object,
		// junk, ...).
		var trailing json.RawMessage
		if err := dec.Decode(&trailing); err != io.EOF {
			return c, path, fmt.Errorf("%s: must contain exactly one JSON object", path)
		}
		// A top-level `null`, or `null` for a non-nullable setting, decodes
		// into &c above with no error (encoding/json leaves a non-pointer
		// struct field unchanged for a null literal), silently keeping
		// defaults. Re-parse into a raw map to reject both explicitly: a
		// nil map means the top-level value was null (or not an object,
		// already rejected by the strict Decode above), and any raw field
		// value that is exactly the null literal names a null setting.
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(body, &raw); err != nil || raw == nil {
			return c, path, fmt.Errorf("%s: must be a JSON object, not null", path)
		}
		for key, v := range raw {
			if bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
				return c, path, fmt.Errorf("%s: %q must not be null", path, key)
			}
		}
	}
	if err := c.validate(); err != nil {
		return c, path, fmt.Errorf("%s: %w", path, err)
	}
	base := filepath.Dir(path)
	c.DataDirectory, err = resolve(base, c.DataDirectory)
	if err != nil {
		return c, path, err
	}
	if c.EmbeddingAPIKeyFile != "" {
		c.EmbeddingAPIKeyFile, err = resolve(base, c.EmbeddingAPIKeyFile)
		if err != nil {
			return c, path, err
		}
	}
	// AGENTBUS_DATA_DIR is resolved once here (leading ~/ to the home
	// directory, relative against the working directory) so every process
	// started from the same repository agrees on the path (ADR 0006).
	if d := os.Getenv("AGENTBUS_DATA_DIR"); d != "" {
		cwd, err := os.Getwd()
		if err != nil {
			return c, path, fmt.Errorf("resolve AGENTBUS_DATA_DIR: %w", err)
		}
		c.DataDirectory, err = resolve(cwd, d)
		if err != nil {
			return c, path, err
		}
	}
	c.Path = path
	return c, path, nil
}

func resolve(base, p string) (string, error) {
	if strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home directory: %w", err)
		}
		return filepath.Join(home, p[2:]), nil
	}
	if filepath.IsAbs(p) {
		return p, nil
	}
	return filepath.Join(base, p), nil
}

func (c *Config) validate() error {
	bounds := []struct {
		name     string
		v        int
		min, max int
	}{
		{"sqlite_budget_mib", c.SQLiteBudgetMiB, 64, 1048576},
		{"message_retention_hours", c.MessageRetentionHours, 1, 8760},
		{"cleanup_free_percent", c.CleanupFreePercent, 5, 90},
		{"cleanup_interval_seconds", c.CleanupIntervalSeconds, 5, 3600},
		{"cursor_idle_hours", c.CursorIdleHours, 1, 720},
		{"tombstone_min_hours", c.TombstoneMinHours, 72, 720},
		{"receipt_retention_minutes", c.ReceiptRetentionMinutes, 1, 1440},
		{"max_message_kib", c.MaxMessageKiB, 1, 1024},
		{"send_messages_per_second", c.SendMessagesPerSecond, 1, 10000},
		{"send_kib_per_second", c.SendKiBPerSecond, 64, 65536},
		{"receive_default_count", c.ReceiveDefaultCount, 1, 1000},
		{"receive_max_count", c.ReceiveMaxCount, 1, 10000},
		{"receive_max_wait_seconds", c.ReceiveMaxWaitSeconds, 0, 240},
		{"result_default_kib", c.ResultDefaultKiB, 1, 4096},
		// 0 disables the rule, so the floor is 0, not 1 (ADR 0013); 87600
		// (10 years) is a sane ceiling well above memory_expiry_hours'
		// 8760 default.
		{"task_idle_hours", c.TaskIdleHours, 0, 87600},
		{"task_expiry_hours", c.TaskExpiryHours, 0, 87600},
		{"memory_expiry_hours", c.MemoryExpiryHours, 0, 87600},
		{"memory_noise_grace_hours", c.MemoryNoiseGraceHours, 0, 87600},
		{"memory_noise_serves", c.MemoryNoiseServes, 0, 1000000},
		{"memory_incorrect_prune_hours", c.MemoryIncorrectPruneHours, 0, 87600},
		{"memory_incorrect_prune_serves", c.MemoryIncorrectPruneServes, 0, 1000000},
		{"status_history_count", c.StatusHistoryCount, 1, 200},
		{"status_offline_hours", c.StatusOfflineHours, 0, 720},
		{"status_stale_minutes", c.StatusStaleMinutes, 0, 1440},
		{"upgrade_drain_minutes", c.UpgradeDrainMinutes, 1, 1440},
		// 0 is unset; the TUI clamps any other value to the terminal.
		{"tui_rail_width", c.TUIRailWidth, 0, 1000},
	}
	for _, b := range bounds {
		if b.v < b.min || b.v > b.max {
			return fmt.Errorf("%s must be between %d and %d, got %d", b.name, b.min, b.max, b.v)
		}
	}
	if c.DataDirectory == "" {
		return errors.New("data_directory must be nonempty")
	}
	if c.ReceiveDefaultCount > c.ReceiveMaxCount {
		return errors.New("receive_default_count must be <= receive_max_count")
	}
	if c.InspectionTimeoutSeconds < 0.1 || c.InspectionTimeoutSeconds > 60 {
		return fmt.Errorf("inspection_timeout_seconds must be between 0.1 and 60, got %v", c.InspectionTimeoutSeconds)
	}
	if c.EmbeddingQueryTimeoutSeconds < 0.1 || c.EmbeddingQueryTimeoutSeconds > 120 {
		return fmt.Errorf("embedding_query_timeout_seconds must be between 0.1 and 120, got %v", c.EmbeddingQueryTimeoutSeconds)
	}
	if len(c.InspectionCommand) > 64 {
		return errors.New("inspection_command may have at most 64 entries")
	}
	enc, err := json.Marshal(c.InspectionCommand)
	if err != nil {
		return fmt.Errorf("inspection_command: %w", err)
	}
	if len(enc) > 32*1024 {
		return errors.New("inspection_command exceeds 32 KiB encoded")
	}
	if c.EmbeddingEndpoint != "" {
		if c.EmbeddingModel == "" {
			return errors.New("embedding_model is required when embedding_endpoint is set")
		}
		u, err := url.Parse(c.EmbeddingEndpoint)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return fmt.Errorf("embedding_endpoint: must be an absolute URL with scheme and host, got %q", c.EmbeddingEndpoint)
		}
	}
	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("log_level must be one of debug, info, warn, error, got %q", c.LogLevel)
	}
	if c.TUIName == "" {
		return errors.New("tui_name must not be empty")
	}
	for _, t := range c.Tags {
		if !ValidTag(t) {
			return fmt.Errorf("tags: %q is not a valid tag (1-32 characters of a-z, 0-9 and -, with at most one : between other characters)", t)
		}
	}
	switch c.TagEnforcement {
	case "warn", "reject":
	default:
		return fmt.Errorf("tag_enforcement must be one of warn, reject, got %q", c.TagEnforcement)
	}
	if err := validateSendRules("channels", c.Channels, channelKeyRe); err != nil {
		return err
	}
	return validateSendRules("agents", c.Agents, agentKeyRe)
}

// SaveTUIRailWidth sets tui_rail_width in the config file at path, keeping
// every other key as written (though not their order or spacing) and
// creating the file if it is missing. The write is atomic.
func SaveTUIRailWidth(path string, width int) error {
	_, err := editFile(path, true, func(raw map[string]json.RawMessage) []string {
		raw["tui_rail_width"] = json.RawMessage(strconv.Itoa(width))
		return []string{"tui_rail_width"}
	})
	return err
}

// SeedTags adds tags (the default list) and tag_enforcement ("warn") to the
// config file at path when each is absent, creating the file if it is
// missing, and returns the keys it added. With write false it only reports.
// A second run adds nothing and leaves the file untouched.
func SeedTags(path string, write bool) ([]string, error) {
	return editFile(path, write, func(raw map[string]json.RawMessage) []string {
		var added []string
		if _, ok := raw["tags"]; !ok {
			raw["tags"], _ = json.Marshal(DefaultTags())
			added = append(added, "tags")
		}
		if _, ok := raw["tag_enforcement"]; !ok {
			raw["tag_enforcement"] = json.RawMessage(`"warn"`)
			added = append(added, "tag_enforcement")
		}
		return added
	})
}

// editFile reads the config file at path as a JSON object (a missing or
// empty file is {}), applies edit, which returns the keys it changed, and,
// when write is true and edit changed any, writes the result atomically
// through a temp file in the same directory, keeping the file's mode (a new
// file is 0600).
//
// shortcut: read-modify-write is last-writer-wins against a concurrent
// agentbus TUI rail-width save; add a file lock if that loses a setting.
func editFile(path string, write bool, edit func(map[string]json.RawMessage) []string) ([]string, error) {
	raw := map[string]json.RawMessage{}
	mode := os.FileMode(0o600)
	// A symlinked config (a dotfiles repo) is edited in place at its target:
	// renaming over the link would replace it with a regular file.
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	body, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		// The loader treats an empty file as {}, so the saver does too.
		if len(bytes.TrimSpace(body)) > 0 {
			if err := json.Unmarshal(body, &raw); err != nil || raw == nil {
				return nil, fmt.Errorf("%s: must be a JSON object", path)
			}
		}
		if fi, err := os.Stat(path); err == nil {
			mode = fi.Mode().Perm()
		}
	}
	changed := edit(raw)
	if len(changed) == 0 || !write {
		return changed, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	out, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*.tmp")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(append(out, '\n')); err != nil {
		_ = tmp.Close()
		return nil, err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return nil, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	return changed, os.Rename(tmp.Name(), path)
}
