package repoconfig

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func writeFile(t *testing.T, dir, body string) string {
	t.Helper()
	p := filepath.Join(dir, ".local", "agentbus.json")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestFindWalksUpAndStopsAtGit(t *testing.T) {
	outer := filepath.Join(t.TempDir(), "outer")
	inner := filepath.Join(outer, "inner")
	sub := filepath.Join(inner, "a", "b")
	_ = os.MkdirAll(sub, 0o755)
	_ = os.MkdirAll(filepath.Join(outer, ".git"), 0o755)
	_ = os.MkdirAll(filepath.Join(inner, ".git"), 0o755)
	writeFile(t, outer, `{"identity":"Outer"}`)

	f, err := Find(sub)
	if err != nil || f != nil {
		t.Fatalf("outer file must not leak past inner .git: %v %v", f, err)
	}
	p := writeFile(t, inner, `{"identity":"Inner"}`)
	f, err = Find(sub)
	if err != nil || f == nil || f.Identity != "Inner" || f.Path != p {
		t.Fatalf("%+v %v", f, err)
	}
}

func TestFindReportsMalformedAndInvalidIdentity(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, `{not json`)
	if _, err := Find(dir); err == nil {
		t.Fatal("malformed file must error")
	}
	writeFile(t, dir, `{"identity":"has/slash"}`)
	if _, err := Find(dir); err == nil {
		t.Fatal("invalid identity must error")
	}
}

func TestLoadNullFile(t *testing.T) {
	dir := t.TempDir()
	p := writeFile(t, dir, "null")
	f, err := Load(dir)
	if err == nil || !strings.Contains(err.Error(), p) || !strings.Contains(err.Error(), "must be a JSON object") || f != nil {
		t.Fatalf("Load = %v, %v; want an error naming %s", f, err, p)
	}
}

func TestLoadNotExist(t *testing.T) {
	_, err := Load(t.TempDir())
	if !os.IsNotExist(err) {
		t.Fatalf("want IsNotExist, got %v", err)
	}
}

func TestChannelsDefaultsWhenKeyAbsent(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, `{"identity":"Sam"}`)
	f, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, bad := f.Channels()
	if !reflect.DeepEqual(got, []string{"general", "memory"}) || len(bad) != 0 {
		t.Fatalf("%v %v", got, bad)
	}
}

func TestChannelsEmptyListMeansNone(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, `{"identity":"Sam","channels":[]}`)
	f, _ := Load(dir)
	got, _ := f.Channels()
	if len(got) != 0 {
		t.Fatal(got)
	}
}

func TestChannelsDedupesAndReportsBad(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, `{"identity":"Sam","channels":["reviews","general","reviews","bad/name",7]}`)
	f, _ := Load(dir)
	got, bad := f.Channels()
	if !reflect.DeepEqual(got, []string{"reviews", "general"}) {
		t.Fatal(got)
	}
	if !reflect.DeepEqual(bad, []string{"bad/name", "7"}) {
		t.Fatal(bad)
	}
}

func TestChannelsAcceptsTaskListRejectsBadTaskName(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, `{"identity":"Sam","channels":["tasks/work","tasks/","tasks/a/b"]}`)
	f, _ := Load(dir)
	got, bad := f.Channels()
	if !reflect.DeepEqual(got, []string{"tasks/work"}) {
		t.Fatal(got)
	}
	if !reflect.DeepEqual(bad, []string{"tasks/", "tasks/a/b"}) {
		t.Fatal(bad)
	}
}

func TestAddChannelAcceptsTaskListRejectsBadTaskName(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, `{"identity":"Sam"}`)
	f, _ := Load(dir)
	got, err := f.AddChannel("tasks/work")
	if err != nil || !reflect.DeepEqual(got, []string{"general", "memory", "tasks/work"}) {
		t.Fatalf("%v %v", got, err)
	}
	for _, bad := range []string{"tasks/", "tasks/a/b"} {
		if _, err := f.AddChannel(bad); err == nil {
			t.Fatalf("AddChannel(%q): expected error", bad)
		}
	}
}

func TestAddChannelMaterializesDefaultsAndPreservesUnknownKeys(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, `{"identity":"Sam","future":{"x":1}}`)
	f, _ := Load(dir)
	got, err := f.AddChannel("reviews")
	if err != nil || !reflect.DeepEqual(got, []string{"general", "memory", "reviews"}) {
		t.Fatalf("%v %v", got, err)
	}
	f2, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := f2.Raw["future"]; !ok {
		t.Fatal("unknown key dropped")
	}
	again, _ := f2.AddChannel("reviews")
	if !reflect.DeepEqual(again, []string{"general", "memory", "reviews"}) {
		t.Fatal("duplicate added:", again)
	}
	body, _ := os.ReadFile(f.Path)
	if body[len(body)-1] != '\n' {
		t.Fatal("file must end with newline")
	}
}

func TestAddChannelRejectsInvalidName(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, `{"identity":"Sam"}`)
	f, _ := Load(dir)
	if _, err := f.AddChannel("bad/name"); err == nil {
		t.Fatal("expected error")
	}
}

// TestAddChannelRejectsDMChannels reproduces F5: a persisted "dm" or
// "dm/x" channel resubscribes at every register and fails every time (DM
// inboxes are managed by register, not the persistent list). "dm/x" already
// fails bus.NameRule's '/' check; the bare name "dm" did not.
func TestAddChannelRejectsDMChannels(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, `{"identity":"Sam"}`)
	f, _ := Load(dir)
	for _, bad := range []string{"dm", "dm/Sam", "dm/Sam/impl"} {
		if _, err := f.AddChannel(bad); err == nil {
			t.Fatalf("AddChannel(%q): expected error", bad)
		}
	}
}

// A channels value that is not a list is the user's to fix: neither writer
// replaces it.
func TestChannelWritersRefuseWrongShape(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".local", "agentbus.json")
	const body = `{"identity":"x","channels":"general/x"}`
	writeFile(t, dir, body)
	f, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.AddChannel("general/y"); err == nil {
		t.Error("AddChannel accepted a channels value that is not a list")
	}
	if _, err := f.RemoveChannel("general/y"); err == nil {
		t.Error("RemoveChannel accepted a channels value that is not a list")
	}
	if got, _ := os.ReadFile(path); string(got) != body {
		t.Fatalf("file rewritten: %s", got)
	}
}

func TestRemoveChannel(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, `{"identity":"Sam","future":{"x":1}}`)
	f, _ := Load(dir)
	got, err := f.RemoveChannel("memory")
	if err != nil || !reflect.DeepEqual(got, []string{"general"}) {
		t.Fatalf("%v %v", got, err)
	}
	got, err = f.RemoveChannel("nope")
	if err != nil || !reflect.DeepEqual(got, []string{"general"}) {
		t.Fatalf("%v %v", got, err)
	}
	f2, _ := Load(dir)
	ch, _ := f2.Channels()
	if !reflect.DeepEqual(ch, []string{"general"}) {
		t.Fatal(ch)
	}
	if _, ok := f2.Raw["future"]; !ok {
		t.Fatal("unknown key dropped by RemoveChannel")
	}
}

func TestCreate(t *testing.T) {
	dir := t.TempDir()
	f, err := Create(dir, "Sam")
	if err != nil || f.Identity != "Sam" {
		t.Fatalf("%v %v", f, err)
	}
	if _, err := Create(dir, "Sam"); err == nil {
		t.Fatal("second create must fail")
	}
	if _, err := Create(t.TempDir(), "bad/name"); err == nil {
		t.Fatal("invalid identity must fail")
	}
	ch, _ := f.Channels()
	if !reflect.DeepEqual(ch, []string{"general", "memory"}) {
		t.Fatal(ch)
	}
}

func TestWriteUsesInitFileMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows file modes carry only the read-only bit")
	}
	f, err := Create(t.TempDir(), "Sam")
	if err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(f.Path)
	if err != nil || st.Mode().Perm() != 0o644 {
		t.Fatalf("mode %v err %v", st.Mode(), err)
	}
}

func TestWriteLeavesNoTempFile(t *testing.T) {
	dir := t.TempDir()
	f, err := Create(dir, "Sam")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.AddChannel("reviews"); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(filepath.Join(dir, ".local"))
	if len(entries) != 1 || entries[0].Name() != "agentbus.json" {
		t.Fatalf("unexpected entries: %v", entries)
	}
}

func TestTagSubscriptionsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	f, err := Create(dir, "repo")
	if err != nil {
		t.Fatal(err)
	}
	if sets, bad := f.TagSubscriptions(); len(sets) != 0 || len(bad) != 0 {
		t.Fatalf("absent key: %v %v", sets, bad)
	}
	if _, err := f.AddTagSet([]string{"Bug", "agentbus"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.AddTagSet([]string{"agentbus", "bug"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.AddTagSet([]string{"bad tag"}); err == nil {
		t.Fatal("invalid tag must be rejected")
	}
	g, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	sets, bad := g.TagSubscriptions()
	if len(sets) != 1 || sets[0][0] != "agentbus" || sets[0][1] != "bug" || len(bad) != 0 {
		t.Fatalf("%v %v", sets, bad)
	}
	g.Raw["tag_subscriptions"] = []any{[]any{"ok"}, "not a list", []any{"no spaces"}}
	if sets, bad := g.TagSubscriptions(); len(sets) != 1 || len(bad) != 2 {
		t.Fatalf("bad entries reported: %v %v", sets, bad)
	}
	if sets, err := f.RemoveTagSet([]string{"bug", "agentbus"}); err != nil || len(sets) != 0 {
		t.Fatalf("%v %v", sets, err)
	}
}

func TestTagsNormalizesDedupesAndReportsBad(t *testing.T) {
	dir := t.TempDir()
	long33 := strings.Repeat("a", 33)
	writeFile(t, dir, `{"identity":"Sam","tags":["TMI","tmi","api-schema","repo:tmi","",7,"a_b","env:*","`+long33+`"]}`)
	f, _ := Load(dir)
	got, bad := f.Tags()
	if !reflect.DeepEqual(got, []string{"tmi", "api-schema", "repo:tmi"}) {
		t.Fatal(got)
	}
	if !reflect.DeepEqual(bad, []string{"", "7", "a_b", "env:*", long33}) {
		t.Fatal(bad)
	}
}

func TestTagSubscriptionsAcceptPatterns(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, `{"identity":"Sam","tag_subscriptions":[["ENV:*","failed"],["env_*"],["*"],["change","area:*"]]}`)
	f, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	sets, bad := f.TagSubscriptions()
	if !reflect.DeepEqual(sets, [][]string{{"env:*", "failed"}, {"area:*", "change"}}) {
		t.Fatalf("sets: %v", sets)
	}
	if !reflect.DeepEqual(bad, []string{"[env_*]", "[*]"}) {
		t.Fatalf("bad: %v", bad)
	}
	if _, err := f.AddTagSet([]string{"repo:tmi*"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.AddTagSet([]string{"e*v"}); err == nil {
		t.Fatal("an invalid pattern must be rejected")
	}
	sets, err = f.RemoveTagSet([]string{"FAILED", "env:*"})
	if err != nil || !reflect.DeepEqual(sets, [][]string{{"area:*", "change"}, {"repo:tmi*"}}) {
		t.Fatalf("remove by normalized pattern set: %v %v", sets, err)
	}
	g, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	// A write stores only the valid sets (setTagSets), so the two bad
	// entries are gone from the file.
	if sets, bad := g.TagSubscriptions(); !reflect.DeepEqual(sets, [][]string{{"area:*", "change"}, {"repo:tmi*"}}) || len(bad) != 0 {
		t.Fatalf("written file: %v %v", sets, bad)
	}
}

func TestTagsAbsentKeyMeansNone(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, `{"identity":"Sam"}`)
	f, _ := Load(dir)
	if got, bad := f.Tags(); len(got) != 0 || len(bad) != 0 {
		t.Fatal(got, bad)
	}
}

// An edit that leaves the content unchanged does not rewrite the file.
func TestUnchangedEditDoesNotRewrite(t *testing.T) {
	dir := t.TempDir()
	p := writeFile(t, dir, "{\n  \"channels\": [\n    \"general/x\"\n  ],\n  \"identity\": \"x\"\n}\n")
	past := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(p, past, past); err != nil {
		t.Fatal(err)
	}
	f, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.AddChannel("general/x"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.RemoveChannel("general/absent"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(past) {
		t.Fatalf("file rewritten: mtime %v, want %v", info.ModTime(), past)
	}
	if _, err := f.AddChannel("general/y"); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(p); info.ModTime().Equal(past) {
		t.Fatal("a real change was not written")
	}
}

func TestChannelsWrongShapeFailsClosed(t *testing.T) { // the user config's map form pasted here
	f := &File{Raw: map[string]any{"channels": map[string]any{"general": map[string]any{}}}}
	got, bad := f.Channels()
	if len(got) != 0 || len(bad) != 1 || !strings.Contains(bad[0], "expected a list") {
		t.Fatalf("Channels() = %v, %v", got, bad)
	}
}
