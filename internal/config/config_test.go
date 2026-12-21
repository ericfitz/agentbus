package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func write(t *testing.T, dir, body string) string {
	t.Helper()
	p := filepath.Join(dir, "config.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDefaultsWhenNoFile(t *testing.T) {
	t.Setenv("AGENTBUS_CONFIG", filepath.Join(t.TempDir(), "missing.json"))
	t.Setenv("AGENTBUS_DATA_DIR", "")
	c, _, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.SQLiteBudgetMiB != 2048 || c.ReceiveMaxWaitSeconds != 60 || c.LogLevel != "info" || c.Icons != "emoji" {
		t.Fatalf("defaults wrong: %+v", c)
	}
}

// TestDefaultTaskExpiry14Days (ADR 0024): a task list expires after 14 days
// (336 hours) of inactivity and is marked idle after 7 days (168 hours).
func TestDefaultTaskExpiry14Days(t *testing.T) {
	d := Default()
	if d.TaskExpiryHours != 336 || d.TaskIdleHours != 168 {
		t.Fatalf("task defaults wrong: expiry %d idle %d", d.TaskExpiryHours, d.TaskIdleHours)
	}
}

// TestExpiryDefaults (ADR 0013, ADR 0024): the three settings default to
// 7 days, 14 days, and 1 year in hours.
func TestExpiryDefaults(t *testing.T) {
	t.Setenv("AGENTBUS_CONFIG", filepath.Join(t.TempDir(), "missing.json"))
	t.Setenv("AGENTBUS_DATA_DIR", "")
	c, _, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.TaskIdleHours != 168 || c.TaskExpiryHours != 336 || c.MemoryExpiryHours != 8760 {
		t.Fatalf("expiry defaults wrong: %+v", c)
	}
}

// TestExpiryOverrideAcceptsZero: a file can set any of the three, including
// 0 (which disables the rule).
func TestExpiryOverrideAcceptsZero(t *testing.T) {
	p := write(t, t.TempDir(), `{"task_idle_hours": 1, "task_expiry_hours": 0, "memory_expiry_hours": 24}`)
	c, _, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.TaskIdleHours != 1 || c.TaskExpiryHours != 0 || c.MemoryExpiryHours != 24 {
		t.Fatalf("expiry overrides wrong: %+v", c)
	}
}

// TestRejectsNegativeExpiryHours: negative values are rejected at load,
// unlike 0 which means "never".
func TestRejectsNegativeExpiryHours(t *testing.T) {
	for _, key := range []string{"task_idle_hours", "task_expiry_hours", "memory_expiry_hours"} {
		p := write(t, t.TempDir(), `{"`+key+`": -1}`)
		if _, _, err := Load(p); err == nil || !strings.Contains(err.Error(), key) {
			t.Fatalf("%s: want range error naming the key, got %v", key, err)
		}
	}
}

func TestIconsAndIconMapFromFile(t *testing.T) {
	p := write(t, t.TempDir(), `{"icons": "custom", "icon_map": {"chat": "X"}}`)
	c, _, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.Icons != "custom" || c.IconMap["chat"] != "X" {
		t.Fatalf("icons wrong: %+v", c)
	}
}

func TestRejectsUnknownKey(t *testing.T) {
	p := write(t, t.TempDir(), `{"redis_budget_mib": 5}`)
	_, _, err := Load(p)
	if err == nil || !strings.Contains(err.Error(), "redis_budget_mib") {
		t.Fatalf("want unknown-key error naming the key, got %v", err)
	}
}

func TestThemesFromFileAndOldColorKeysRejected(t *testing.T) {
	p := write(t, t.TempDir(), `{"theme": "night", "themes": [{"name": "night", "agent": "BrightBlue"}]}`)
	c, _, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.Theme != "night" || len(c.Themes) != 2 || c.Themes[0].Agent != "BrightBlue" || c.Themes[0].Dim != "" {
		t.Fatalf("themes wrong: %+v", c.Themes)
	}
	if th, ok := c.FindTheme("night"); !ok || th.Agent != "BrightBlue" {
		t.Fatalf("FindTheme: %+v %v", th, ok)
	}
	if th, ok := c.FindTheme("default"); !ok || th != DefaultTheme() {
		t.Fatal("the built-in default theme stays available when the file's list lacks one")
	}
	c, _, err = Load(write(t, t.TempDir(), `{"themes": [{"name": "default", "agent": "white"}]}`))
	if err != nil || len(c.Themes) != 1 || c.Themes[0].Agent != "white" {
		t.Fatalf("a file may redefine default: %v %+v", err, c.Themes)
	}
	if d := Default(); d.Theme != "default" || len(d.Themes) != 1 || d.Themes[0] != DefaultTheme() || DefaultTheme().Agent != "cyan" {
		t.Fatalf("default theme wrong: %+v", d.Themes)
	}
	// A bad color is not a load error; the TUI substitutes the default.
	if _, _, err := Load(write(t, t.TempDir(), `{"themes": [{"name": "x", "warn": "#ff0"}]}`)); err != nil {
		t.Fatalf("theme colors must not be validated at load: %v", err)
	}
	if _, _, err := Load(write(t, t.TempDir(), `{"tui_warn_color": "red"}`)); err == nil || !strings.Contains(err.Error(), "tui_warn_color") {
		t.Fatalf("the old per-color keys are unknown fields now, got %v", err)
	}
}

func TestRejectsOutOfRange(t *testing.T) {
	p := write(t, t.TempDir(), `{"cleanup_free_percent": 95}`)
	_, _, err := Load(p)
	if err == nil || !strings.Contains(err.Error(), "cleanup_free_percent") || !strings.Contains(err.Error(), "90") {
		t.Fatalf("want range error naming key and bound, got %v", err)
	}
}

func TestRejectsTrailingObjectAfterConfig(t *testing.T) {
	p := write(t, t.TempDir(), `{"log_level":"debug"}{"log_level":"error"}`)
	_, _, err := Load(p)
	if err == nil || !strings.Contains(err.Error(), "exactly one JSON object") {
		t.Fatalf("want trailing-object error, got %v", err)
	}
}

func TestRejectsTrailingJunkAfterConfig(t *testing.T) {
	p := write(t, t.TempDir(), `{"log_level":"debug"} garbage`)
	_, _, err := Load(p)
	if err == nil || !strings.Contains(err.Error(), "exactly one JSON object") {
		t.Fatalf("want trailing-junk error, got %v", err)
	}
}

func TestRejectsTopLevelNull(t *testing.T) {
	p := write(t, t.TempDir(), `null`)
	_, _, err := Load(p)
	if err == nil || !strings.Contains(err.Error(), "null") {
		t.Fatalf("want top-level null rejected, got %v", err)
	}
}

func TestRejectsNullField(t *testing.T) {
	p := write(t, t.TempDir(), `{"sqlite_budget_mib": null}`)
	_, _, err := Load(p)
	if err == nil || !strings.Contains(err.Error(), "sqlite_budget_mib") || !strings.Contains(err.Error(), "null") {
		t.Fatalf("want sqlite_budget_mib null rejected, got %v", err)
	}
}

func TestRejectsEndpointWithoutModel(t *testing.T) {
	p := write(t, t.TempDir(), `{"embedding_endpoint": "http://localhost:11434/v1/embeddings"}`)
	_, _, err := Load(p)
	if err == nil || !strings.Contains(err.Error(), "embedding_model") {
		t.Fatalf("want embedding_model required, got %v", err)
	}
}

func TestRejectsNonURLEndpoint(t *testing.T) {
	p := write(t, t.TempDir(), `{"embedding_endpoint": "not-a-url", "embedding_model": "m"}`)
	_, _, err := Load(p)
	if err == nil || !strings.Contains(err.Error(), "embedding_endpoint") {
		t.Fatalf("want embedding_endpoint URL error, got %v", err)
	}
}

func TestDataDirEnvOverrideAndTilde(t *testing.T) {
	p := write(t, t.TempDir(), `{"data_directory": "~/x"}`)
	t.Setenv("AGENTBUS_DATA_DIR", "")
	c, _, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if c.DataDirectory != filepath.Join(home, "x") {
		t.Fatalf("tilde not resolved: %s", c.DataDirectory)
	}
	override := filepath.Join(t.TempDir(), "override")
	t.Setenv("AGENTBUS_DATA_DIR", override)
	c, _, err = Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.DataDirectory != override {
		t.Fatalf("env override ignored: %s", c.DataDirectory)
	}
}

func TestRejectsEmptyConfigFile(t *testing.T) {
	p := write(t, t.TempDir(), ``)
	_, _, err := Load(p)
	if err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("want empty-file error, got %v", err)
	}
}

func TestRejectsWrongType(t *testing.T) {
	p := write(t, t.TempDir(), `{"sqlite_budget_mib": "not-a-number"}`)
	_, _, err := Load(p)
	if err == nil || !strings.Contains(err.Error(), "sqlite_budget_mib") {
		t.Fatalf("want type error naming the key, got %v", err)
	}
}

func TestRejectsInvalidLogLevel(t *testing.T) {
	p := write(t, t.TempDir(), `{"log_level": "verbose"}`)
	_, _, err := Load(p)
	if err == nil || !strings.Contains(err.Error(), "log_level") {
		t.Fatalf("want log_level error, got %v", err)
	}
}

func TestRejectsReceiveDefaultAboveMax(t *testing.T) {
	p := write(t, t.TempDir(), `{"receive_default_count": 500, "receive_max_count": 100}`)
	_, _, err := Load(p)
	if err == nil || !strings.Contains(err.Error(), "receive_default_count") {
		t.Fatalf("want ordering error, got %v", err)
	}
}

func TestRejectsTooManyInspectionCommandEntries(t *testing.T) {
	entries := make([]string, 65)
	for i := range entries {
		entries[i] = "arg"
	}
	enc, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	p := write(t, t.TempDir(), `{"inspection_command": `+string(enc)+`}`)
	_, _, err = Load(p)
	if err == nil || !strings.Contains(err.Error(), "inspection_command") {
		t.Fatalf("want inspection_command entry-count error, got %v", err)
	}
}

func TestRejectsOversizedInspectionCommand(t *testing.T) {
	entries := make([]string, 64)
	for i := range entries {
		entries[i] = strings.Repeat("x", 600) // 64 * ~600B > 32 KiB encoded
	}
	enc, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	p := write(t, t.TempDir(), `{"inspection_command": `+string(enc)+`}`)
	_, _, err = Load(p)
	if err == nil || !strings.Contains(err.Error(), "32 KiB") {
		t.Fatalf("want inspection_command size error, got %v", err)
	}
}

// TestConfigPathParamTakesPrecedenceOverEnv covers the --config precedence
// Load implements: an explicit path always wins over AGENTBUS_CONFIG.
func TestConfigPathParamTakesPrecedenceOverEnv(t *testing.T) {
	dir := t.TempDir()
	envPath := write(t, dir, `{"log_level": "debug"}`)
	argPath := filepath.Join(dir, "arg-config.json")
	if err := os.WriteFile(argPath, []byte(`{"log_level": "warn"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENTBUS_CONFIG", envPath)
	c, gotPath, err := Load(argPath)
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != argPath || c.LogLevel != "warn" {
		t.Fatalf("explicit path must win over AGENTBUS_CONFIG: path=%s level=%s", gotPath, c.LogLevel)
	}
}

func TestRelativePathResolvesAgainstConfigDir(t *testing.T) {
	dir := t.TempDir()
	p := write(t, dir, `{"data_directory": "data", "embedding_endpoint": "http://h/v1/embeddings", "embedding_model": "m", "embedding_api_key_file": "key.txt"}`)
	t.Setenv("AGENTBUS_DATA_DIR", "")
	c, _, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.DataDirectory != filepath.Join(dir, "data") || c.EmbeddingAPIKeyFile != filepath.Join(dir, "key.txt") {
		t.Fatalf("relative paths not resolved: %+v", c)
	}
}

func TestRejectsEmbeddingQueryTimeoutOutOfRange(t *testing.T) {
	p := write(t, t.TempDir(), `{"embedding_query_timeout_seconds": 200}`)
	_, _, err := Load(p)
	if err == nil || !strings.Contains(err.Error(), "embedding_query_timeout_seconds") || !strings.Contains(err.Error(), "120") {
		t.Fatalf("want range error naming key and bound, got %v", err)
	}
}

func TestTUINameDefaultsToOSUser(t *testing.T) {
	c := Default()
	if c.TUIName == "" {
		t.Fatal("tui_name default must not be empty")
	}
	if strings.ContainsRune(c.TUIName, '/') {
		t.Fatalf("tui_name default %q must not contain '/'", c.TUIName)
	}
}

func TestTUINameFromFile(t *testing.T) {
	p := write(t, t.TempDir(), `{"tui_name": "eric"}`)
	c, _, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.TUIName != "eric" {
		t.Fatalf("want eric, got %q", c.TUIName)
	}
}

func TestRejectsEmptyTUIName(t *testing.T) {
	p := write(t, t.TempDir(), `{"tui_name": ""}`)
	_, _, err := Load(p)
	if err == nil || !strings.Contains(err.Error(), "tui_name") {
		t.Fatalf("want tui_name error, got %v", err)
	}
}

func TestDataDirEnvResolvesTildeAndRelative(t *testing.T) {
	p := write(t, t.TempDir(), `{}`)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for env, want := range map[string]string{
		"~/x":   filepath.Join(home, "x"),
		"rel/d": filepath.Join(cwd, "rel/d"),
	} {
		t.Setenv("AGENTBUS_DATA_DIR", env)
		c, _, err := Load(p)
		if err != nil {
			t.Fatal(err)
		}
		if c.DataDirectory != want {
			t.Fatalf("AGENTBUS_DATA_DIR=%s: got %s, want %s", env, c.DataDirectory, want)
		}
	}
}

func TestSaveTUIRailWidthRoundTrip(t *testing.T) {
	dir := t.TempDir()
	p := write(t, dir, `{"tui_name": "eric", "theme": "default"}`)
	if err := SaveTUIRailWidth(p, 30); err != nil {
		t.Fatal(err)
	}
	c, _, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.TUIRailWidth != 30 || c.TUIName != "eric" {
		t.Fatalf("rail %d, tui_name %q", c.TUIRailWidth, c.TUIName)
	}
	if runtime.GOOS == "windows" {
		return // Windows file modes carry only the read-only bit
	}
	if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode not kept: %v %v", fi, err)
	}
}

func TestSaveTUIRailWidthCreatesFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "config.json")
	if err := SaveTUIRailWidth(p, 22); err != nil {
		t.Fatal(err)
	}
	if c, _, err := Load(p); err != nil || c.TUIRailWidth != 22 {
		t.Fatalf("load: %v, %+v", err, c.TUIRailWidth)
	}
	if fi, err := os.Stat(p); runtime.GOOS != "windows" && (err != nil || fi.Mode().Perm() != 0o600) {
		t.Fatalf("new file mode = %v %v, want 0600", fi, err)
	}
}

func TestSaveTUIRailWidthRejectsNonObject(t *testing.T) {
	p := write(t, t.TempDir(), `[1]`)
	if err := SaveTUIRailWidth(p, 20); err == nil {
		t.Fatal("expected an error for a non-object config")
	}
}

// The loader accepts an empty config file, so the saver must too.
func TestSaveTUIRailWidthAcceptsEmptyFile(t *testing.T) {
	for _, body := range []string{"", " \n\t\n"} {
		p := write(t, t.TempDir(), body)
		if err := SaveTUIRailWidth(p, 24); err != nil {
			t.Fatalf("body %q: %v", body, err)
		}
		if c, _, err := Load(p); err != nil || c.TUIRailWidth != 24 {
			t.Fatalf("body %q: load: %v, %+v", body, err, c.TUIRailWidth)
		}
	}
}

func TestRejectsOutOfRangeRailWidth(t *testing.T) {
	p := write(t, t.TempDir(), `{"tui_rail_width": -1}`)
	if _, _, err := Load(p); err == nil || !strings.Contains(err.Error(), "tui_rail_width") {
		t.Fatalf("err = %v", err)
	}
}

// TestStatusConfig (#43): defaults and bounds.
func TestStatusConfig(t *testing.T) {
	t.Setenv("AGENTBUS_CONFIG", filepath.Join(t.TempDir(), "missing.json"))
	t.Setenv("AGENTBUS_DATA_DIR", "")
	c, _, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.StatusHistoryCount != 20 || c.StatusOfflineHours != 24 || c.StatusStaleMinutes != 30 {
		t.Fatalf("defaults wrong: %+v", c)
	}
	for _, body := range []string{
		`{"status_history_count": 0}`, `{"status_history_count": 201}`,
		`{"status_offline_hours": 721}`, `{"status_offline_hours": -1}`,
		`{"status_stale_minutes": 1441}`,
	} {
		if _, _, err := Load(write(t, t.TempDir(), body)); err == nil {
			t.Errorf("%s accepted", body)
		}
	}
	if _, _, err := Load(write(t, t.TempDir(), `{"status_offline_hours": 0, "status_stale_minutes": 0}`)); err != nil {
		t.Errorf("zero rejected: %v", err)
	}
}

// TestHygieneDefaults (#53): the four memory-hygiene keys default to 720 h,
// 20 serves, 336 h and 5 serves.
func TestHygieneDefaults(t *testing.T) {
	t.Setenv("AGENTBUS_CONFIG", filepath.Join(t.TempDir(), "missing.json"))
	t.Setenv("AGENTBUS_DATA_DIR", "")
	c, _, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.MemoryNoiseGraceHours != 720 || c.MemoryNoiseServes != 20 || c.MemoryIncorrectPruneHours != 336 || c.MemoryIncorrectPruneServes != 5 {
		t.Fatalf("hygiene defaults wrong: %+v", c)
	}
}

// TestHygieneOverrideAcceptsZero: 0 disables a rule, so it must load.
func TestHygieneOverrideAcceptsZero(t *testing.T) {
	p := write(t, t.TempDir(), `{"memory_noise_grace_hours": 0, "memory_noise_serves": 0, "memory_incorrect_prune_hours": 0, "memory_incorrect_prune_serves": 0}`)
	c, _, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.MemoryNoiseGraceHours != 0 || c.MemoryNoiseServes != 0 || c.MemoryIncorrectPruneHours != 0 || c.MemoryIncorrectPruneServes != 0 {
		t.Fatalf("hygiene overrides wrong: %+v", c)
	}
}

// TestRejectsOutOfRangeHygieneKeys: each key rejects -1, hours keys reject
// 87601 and serves keys reject 1000001, and the error names the key.
func TestRejectsOutOfRangeHygieneKeys(t *testing.T) {
	cases := []struct {
		key  string
		high int
	}{
		{"memory_noise_grace_hours", 87601},
		{"memory_noise_serves", 1000001},
		{"memory_incorrect_prune_hours", 87601},
		{"memory_incorrect_prune_serves", 1000001},
	}
	for _, c := range cases {
		for _, v := range []int{-1, c.high} {
			p := write(t, t.TempDir(), fmt.Sprintf(`{"%s": %d}`, c.key, v))
			if _, _, err := Load(p); err == nil || !strings.Contains(err.Error(), c.key) {
				t.Fatalf("%s=%d: want range error naming the key, got %v", c.key, v, err)
			}
		}
	}
}

func TestUpgradeDrainMinutes(t *testing.T) {
	t.Setenv("AGENTBUS_CONFIG", filepath.Join(t.TempDir(), "missing.json"))
	t.Setenv("AGENTBUS_DATA_DIR", "")
	c, _, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.UpgradeDrainMinutes != 30 {
		t.Fatalf("default = %d, want 30", c.UpgradeDrainMinutes)
	}
	for _, body := range []string{
		`{"upgrade_drain_minutes": 0}`, `{"upgrade_drain_minutes": -1}`,
		`{"upgrade_drain_minutes": 1441}`, `{"upgrade_drain_minutes": null}`,
	} {
		_, _, err := Load(write(t, t.TempDir(), body))
		if err == nil || !strings.Contains(err.Error(), "upgrade_drain_minutes") {
			t.Errorf("%s: want an error naming upgrade_drain_minutes, got %v", body, err)
		}
	}
	c, _, err = Load(write(t, t.TempDir(), `{"upgrade_drain_minutes": 1440}`))
	if err != nil || c.UpgradeDrainMinutes != 1440 {
		t.Fatalf("1440: %+v, %v", c.UpgradeDrainMinutes, err)
	}
}

func TestCodexWake(t *testing.T) {
	t.Setenv("AGENTBUS_CONFIG", filepath.Join(t.TempDir(), "missing.json"))
	t.Setenv("AGENTBUS_DATA_DIR", "")
	c, _, err := Load("")
	if err != nil || !c.CodexWake {
		t.Fatalf("no file: CodexWake = %v, err = %v; want true", c.CodexWake, err)
	}
	c, _, err = Load(write(t, t.TempDir(), `{}`))
	if err != nil || !c.CodexWake {
		t.Fatalf("{}: CodexWake = %v, err = %v; want true", c.CodexWake, err)
	}
	c, _, err = Load(write(t, t.TempDir(), `{"codex_wake": false}`))
	if err != nil || c.CodexWake {
		t.Fatalf("false: CodexWake = %v, err = %v; want false", c.CodexWake, err)
	}
	for _, body := range []string{`{"codex_wake": null}`, `{"codex_wake": "no"}`, `{"codex_wake": 0}`} {
		_, _, err := Load(write(t, t.TempDir(), body))
		if err == nil || !strings.Contains(err.Error(), "codex_wake") {
			t.Errorf("%s: want an error naming codex_wake, got %v", body, err)
		}
	}
}

func TestCodexWakeUnloaded(t *testing.T) {
	t.Setenv("AGENTBUS_CONFIG", filepath.Join(t.TempDir(), "missing.json"))
	t.Setenv("AGENTBUS_DATA_DIR", "")
	c, _, err := Load("")
	if err != nil || c.CodexWakeUnloaded {
		t.Fatalf("no file: CodexWakeUnloaded = %v, err = %v; want false", c.CodexWakeUnloaded, err)
	}
	c, _, err = Load(write(t, t.TempDir(), `{}`))
	if err != nil || c.CodexWakeUnloaded {
		t.Fatalf("{}: CodexWakeUnloaded = %v, err = %v; want false", c.CodexWakeUnloaded, err)
	}
	c, _, err = Load(write(t, t.TempDir(), `{"codex_wake_unloaded": true}`))
	if err != nil || !c.CodexWakeUnloaded {
		t.Fatalf("true: CodexWakeUnloaded = %v, err = %v; want true", c.CodexWakeUnloaded, err)
	}
	for _, body := range []string{`{"codex_wake_unloaded": null}`, `{"codex_wake_unloaded": "yes"}`, `{"codex_wake_unloaded": 1}`} {
		_, _, err := Load(write(t, t.TempDir(), body))
		if err == nil || !strings.Contains(err.Error(), "codex_wake_unloaded") {
			t.Errorf("%s: want an error naming codex_wake_unloaded, got %v", body, err)
		}
	}
}

func TestTagsDefaultAndOverride(t *testing.T) {
	t.Setenv("AGENTBUS_DATA_DIR", "")
	c, _, err := Load(filepath.Join(t.TempDir(), "missing.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Tags) != 35 || !slices.Contains(c.Tags, "kind:gotcha") || !slices.Contains(c.Tags, "area:macos") || c.TagEnforcement != "warn" {
		t.Fatalf("defaults wrong: %v %q", c.Tags, c.TagEnforcement)
	}
	c, _, err = Load(write(t, t.TempDir(), `{"tags":["x","env:prod"],"tag_enforcement":"reject"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(c.Tags, []string{"x", "env:prod"}) || c.TagEnforcement != "reject" {
		t.Fatalf("override wrong: %v %q", c.Tags, c.TagEnforcement)
	}
	c, _, err = Load(write(t, t.TempDir(), `{"tags":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Tags) != 0 {
		t.Fatalf("present empty list must replace the default, got %v", c.Tags)
	}
}

func TestSeedTags(t *testing.T) {
	t.Setenv("AGENTBUS_DATA_DIR", "")
	keys := func(t *testing.T, p string) map[string]json.RawMessage {
		t.Helper()
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]json.RawMessage{}
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	want := []string{"tags", "tag_enforcement"}

	p := filepath.Join(t.TempDir(), "sub", "config.json")
	if added, err := SeedTags(p, false); err != nil || !slices.Equal(added, want) {
		t.Fatalf("dry run: %v %v", added, err)
	}
	if _, err := os.Stat(p); err == nil {
		t.Fatal("write=false created the file")
	}
	added, err := SeedTags(p, true)
	if err != nil || !slices.Equal(added, want) {
		t.Fatalf("missing file: %v %v", added, err)
	}
	if m := keys(t, p); len(m) != 2 {
		t.Fatalf("file keys: %v", m)
	}
	if _, _, err := Load(p); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(p)
	if added, err := SeedTags(p, true); err != nil || len(added) != 0 {
		t.Fatalf("second run: %v %v", added, err)
	}
	if after, _ := os.ReadFile(p); !bytes.Equal(before, after) {
		t.Fatal("second run changed the file")
	}

	p = write(t, t.TempDir(), `{"log_level":"debug"}`)
	if added, err := SeedTags(p, true); err != nil || !slices.Equal(added, want) {
		t.Fatalf("existing file: %v %v", added, err)
	}
	if m := keys(t, p); string(m["log_level"]) != `"debug"` || len(m) != 3 {
		t.Fatalf("keys: %v", m)
	}
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o600 {
			t.Fatalf("mode %v", fi.Mode().Perm())
		}
	}

	p = write(t, t.TempDir(), `{"tags":["mine"]}`)
	if added, err := SeedTags(p, true); err != nil || !slices.Equal(added, []string{"tag_enforcement"}) {
		t.Fatalf("partial: %v %v", added, err)
	}
	var tags []string
	if err := json.Unmarshal(keys(t, p)["tags"], &tags); err != nil || !slices.Equal(tags, []string{"mine"}) {
		t.Fatalf("tags overwritten: %v %v", tags, err)
	}
}

// A symlinked config.json (dotfiles repo) stays a symlink; the target gets the keys.
func TestSeedTagsKeepsSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	t.Setenv("AGENTBUS_DATA_DIR", "")
	dotfiles, home := t.TempDir(), t.TempDir()
	target := write(t, dotfiles, `{"log_level":"debug"}`)
	link := filepath.Join(home, "config.json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := SeedTags(link, true); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("config.json is no longer a symlink: %v %v", fi, err)
	}
	b, _ := os.ReadFile(target)
	if !bytes.Contains(b, []byte(`"tags"`)) || !bytes.Contains(b, []byte(`"tag_enforcement"`)) {
		t.Fatalf("target missing the keys: %s", b)
	}
}
