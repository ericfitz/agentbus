// Package repoconfig reads and edits the per-repository Agentbus file,
// .local/agentbus.json, which names the identity to register and the
// channels to subscribe persistently.
package repoconfig

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ericfitz/agentbus/internal/bus"
)

// DefaultChannels is the persistent list when the file has no "channels" key.
// "tasks" was here through ADR 0007; ADR 0013 dropped it: task lists are
// per effort (tasks/<effort>), subscribed by whoever works on one, not a
// default every registration picks up.
var DefaultChannels = []string{"general", "memory"}

// File is a parsed .local/agentbus.json. Raw holds every key so writers
// preserve ones they do not understand.
type File struct {
	Path     string
	Identity string
	Raw      map[string]any
}

func pathIn(dir string) string { return filepath.Join(dir, ".local", "agentbus.json") }

// Load reads exactly dir/.local/agentbus.json. os.IsNotExist(err) is true
// when the file is absent.
func Load(dir string) (*File, error) {
	p := pathIn(dir)
	body, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	raw := map[string]any{}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	if raw == nil { // the file held "null"
		return nil, fmt.Errorf("%s: must be a JSON object", p)
	}
	id, _ := raw["identity"].(string)
	if id == "" {
		return nil, fmt.Errorf("%s: missing identity", p)
	}
	if err := bus.NameRule(id); err != nil {
		return nil, fmt.Errorf("%s: identity %q: %w", p, id, err)
	}
	return &File{Path: p, Identity: id, Raw: raw}, nil
}

// Find walks up from dir to the nearest .local/agentbus.json, stopping at the
// nearest .git. It returns (nil, nil) when no file is found. A file that is
// unreadable or malformed, or whose identity fails bus.NameRule, returns an
// error naming the path.
func Find(dir string) (*File, error) {
	for {
		f, err := Load(dir)
		if err == nil {
			return f, nil
		}
		if !os.IsNotExist(err) {
			return nil, err
		}
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return nil, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil, nil
		}
		dir = parent
	}
}

// Channels returns the persistent channel list: DefaultChannels when the key
// is absent, otherwise the deduplicated entries in file order. Entries that
// are not strings or fail bus.ChannelNameRule are returned in bad and omitted.
func (f *File) Channels() (channels []string, bad []string) {
	v, ok := f.Raw["channels"]
	if !ok {
		return append([]string(nil), DefaultChannels...), nil
	}
	channels = []string{}
	list, isList := v.([]any)
	if !isList { // fail closed: no channels, and say what shape the file needs
		return channels, []string{"channels: expected a list of channel names"}
	}
	seen := map[string]bool{}
	for _, e := range list {
		s, ok := e.(string)
		if !ok || bus.ChannelNameRule(s) != nil {
			bad = append(bad, fmt.Sprint(e))
			continue
		}
		if !seen[s] {
			seen[s] = true
			channels = append(channels, s)
		}
	}
	return channels, bad
}

// Create writes a new file at dir/.local/agentbus.json with the given identity
// and no channels key, creating .local/ if needed. It fails if the file exists.
func Create(dir, identity string) (*File, error) {
	if err := bus.NameRule(identity); err != nil {
		return nil, fmt.Errorf("identity %q: %w", identity, err)
	}
	f := &File{Path: pathIn(dir), Identity: identity, Raw: map[string]any{"identity": identity}}
	if _, err := os.Stat(f.Path); err == nil {
		return nil, fmt.Errorf("%s already exists", f.Path)
	}
	return f, f.write()
}

// AddChannel appends channel to the file's list (materializing DefaultChannels
// first when the key is absent), dedupes, writes the file, and returns the
// resulting list. channel must pass bus.ChannelNameRule.
func (f *File) AddChannel(channel string) ([]string, error) {
	if err := bus.ChannelNameRule(channel); err != nil {
		return nil, fmt.Errorf("channel %q: %w", channel, err)
	}
	// bus.DMPrefix ("dm/") already fails ChannelNameRule's '/' check above; the
	// bare name "dm" would not, and would otherwise resubscribe (and fail)
	// at every register. Direct-message inboxes are managed by register,
	// not the persistent list.
	if channel == "dm" || strings.HasPrefix(channel, bus.DMPrefix) {
		return nil, fmt.Errorf("channel %q: direct-message channels cannot be added to the persistent list; register manages your inbox", channel)
	}
	list, _ := f.Channels()
	found := false
	for _, c := range list {
		if c == channel {
			found = true
		}
	}
	if !found {
		list = append(list, channel)
	}
	return list, f.setChannels(list)
}

// RemoveChannel removes channel from the list (materializing DefaultChannels
// first when the key is absent), writes the file, and returns the resulting
// list. Removing an absent channel is a no-op that still writes.
func (f *File) RemoveChannel(channel string) ([]string, error) {
	list, _ := f.Channels()
	out := []string{}
	for _, c := range list {
		if c != channel {
			out = append(out, c)
		}
	}
	return out, f.setChannels(out)
}

// setChannels refuses to replace a channels value that is not a list.
func (f *File) setChannels(list []string) error {
	if v, ok := f.Raw["channels"]; ok {
		if _, isList := v.([]any); !isList {
			return fmt.Errorf("%s: channels must be a list of channel names; fix it by hand", f.Path)
		}
	}
	arr := make([]any, len(list))
	for i, c := range list {
		arr[i] = c
	}
	f.Raw["channels"] = arr
	return f.write()
}

// TagSubscriptions returns the persistent tag sets under "tag_subscriptions"
// (a list of lists of tag patterns, bus.NormalizeTagPatterns), each
// normalized; entries that are not a list of valid patterns are returned in
// bad and omitted. Absent key: none.
func (f *File) TagSubscriptions() (sets [][]string, bad []string) {
	list, _ := f.Raw["tag_subscriptions"].([]any)
	for _, e := range list {
		raw, ok := e.([]any)
		tags := make([]string, 0, len(raw))
		for _, v := range raw {
			s, isStr := v.(string)
			ok = ok && isStr
			tags = append(tags, s)
		}
		norm, err := bus.NormalizeTagPatterns(tags)
		if !ok || err != nil || len(norm) == 0 {
			bad = append(bad, fmt.Sprint(e))
			continue
		}
		sets = append(sets, norm)
	}
	return sets, bad
}

// Tags returns the repository's own approved tags under "tags" (spec
// 2026-09-29), normalized and deduplicated in file order; entries that are
// not a valid tag (bus.NormalizeTags: a pattern with * is not one) are
// returned in bad and omitted. Absent key: none. The
// list is register's repo_tags: additions to the machine's allowed tags.
func (f *File) Tags() (tags []string, bad []string) {
	list, _ := f.Raw["tags"].([]any)
	for _, e := range list {
		s, ok := e.(string)
		norm, err := bus.NormalizeTags([]string{s})
		if !ok || err != nil || len(norm) != 1 {
			bad = append(bad, fmt.Sprint(e))
			continue
		}
		if !slices.Contains(tags, norm[0]) {
			tags = append(tags, norm[0])
		}
	}
	return tags, bad
}

// AddTagSet appends a normalized pattern set (idempotent), writes, and
// returns the list.
func (f *File) AddTagSet(tags []string) ([][]string, error) {
	norm, err := bus.NormalizeTagPatterns(tags)
	if err != nil || len(norm) == 0 {
		return nil, fmt.Errorf("tags %q: must be 1-10 tags (1-32 characters of a-z, 0-9 and -, with at most one :) or tag prefixes ending in *", tags)
	}
	sets, _ := f.TagSubscriptions()
	if !slices.ContainsFunc(sets, func(s []string) bool { return slices.Equal(s, norm) }) {
		sets = append(sets, norm)
	}
	return sets, f.setTagSets(sets)
}

// RemoveTagSet removes a set (a no-op that still writes when absent).
func (f *File) RemoveTagSet(tags []string) ([][]string, error) {
	norm, err := bus.NormalizeTagPatterns(tags)
	if err != nil {
		return nil, err
	}
	sets, _ := f.TagSubscriptions()
	sets = slices.DeleteFunc(sets, func(s []string) bool { return slices.Equal(s, norm) })
	if sets == nil {
		sets = [][]string{}
	}
	return sets, f.setTagSets(sets)
}

func (f *File) setTagSets(sets [][]string) error {
	arr := make([]any, len(sets))
	for i, s := range sets {
		inner := make([]any, len(s))
		for j, t := range s {
			inner[j] = t
		}
		arr[i] = inner
	}
	f.Raw["tag_subscriptions"] = arr
	return f.write()
}

func (f *File) write() error {
	if err := os.MkdirAll(filepath.Dir(f.Path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(f.Raw, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	// An edit that changed nothing leaves the file alone.
	if old, err := os.ReadFile(f.Path); err == nil && bytes.Equal(old, data) {
		return nil
	}
	// Write to a sibling temp file and rename it into place so a concurrent
	// reader (another persistent edit, or a register) never sees a truncated
	// file. 0o644: the file holds no secrets.
	tmp, err := os.CreateTemp(filepath.Dir(f.Path), ".agentbus-*.json")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if werr != nil || cerr != nil {
		_ = os.Remove(tmp.Name())
		return errors.Join(werr, cerr)
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), f.Path)
}

// MaxRulesBytes is the largest rules_file Rules returns; a larger file is
// refused, never truncated.
const MaxRulesBytes = 8192

// Rules is the one reader of "rules_file" (#106, ADR 0042): the project's
// working-agreement rules, returned by register. It returns the file's text,
// or a problem line (never both); an absent key gives ("", ""). The file must
// be a regular, UTF-8 file of at most MaxRulesBytes inside the directory that
// holds .local and .git; a symlink leaving that directory is refused by
// os.Root. Reasons never carry a resolved path, an underlying error or file
// content (only the configured value, cut to 256 bytes, is echoed).
//
// shortcut: the Stat then Open pair can race a swap to a FIFO (the open then
// blocks) or to another regular file, and a hardlink to an outside file is
// not detected; the file is the user's own repository content, so upgrade
// only if an untrusted party can write to it.
func (f *File) Rules() (text, problem string) {
	raw, ok := f.Raw["rules_file"]
	if !ok {
		return "", ""
	}
	v, ok := raw.(string)
	if !ok {
		return "", "rules_file must be a string"
	}
	fail := func(reason string) (string, string) {
		return "", fmt.Sprintf("rules_file %q: %s", v[:min(len(v), 256)], reason)
	}
	root := filepath.Dir(filepath.Dir(f.Path))
	if _, err := os.Stat(filepath.Join(root, ".git")); err != nil {
		return fail("the directory holding .local has no .git")
	}
	if !filepath.IsLocal(v) {
		return fail("must be a relative path inside the repository")
	}
	// shortcut: Windows aliases (".git." and 8.3 short names such as GIT~1)
	// are not matched; upgrade if Windows users keep untrusted rules paths.
	if first, _, _ := strings.Cut(filepath.ToSlash(filepath.Clean(v)), "/"); strings.EqualFold(first, ".git") || strings.EqualFold(first, ".local") {
		return fail("must not be inside .git or .local")
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return fail("must be a regular file inside the repository")
	}
	defer func() { _ = r.Close() }()
	st, err := r.Stat(v)
	if errors.Is(err, fs.ErrNotExist) {
		return fail("not found")
	}
	if err != nil || !st.Mode().IsRegular() {
		return fail("must be a regular file inside the repository")
	}
	file, err := r.Open(v)
	if err != nil {
		return fail("must be a regular file inside the repository")
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, MaxRulesBytes+1))
	if err != nil {
		return fail("could not be read")
	}
	data = bytes.TrimPrefix(data, []byte("\uFEFF"))
	if len(data) > MaxRulesBytes {
		return fail("larger than 8192 bytes")
	}
	if !utf8.Valid(data) {
		return fail("must be UTF-8")
	}
	if strings.ContainsFunc(string(data), hiddenRune) {
		return fail("contains invisible or control characters")
	}
	return string(data), ""
}

// hiddenRune reports what bus.UnsafeLineRune refuses (controls, bidi
// formatting, line separators) except tab, newline and carriage return, plus
// the other format characters (unicode.Cf, which covers zero-width
// characters), the whole tag block (U+E0000-E007F, unassigned code points
// included) and the variation selectors, which hide text from a reader.
func hiddenRune(r rune) bool {
	if r == '\t' || r == '\n' || r == '\r' {
		return false
	}
	return bus.UnsafeLineRune(r) || unicode.Is(unicode.Cf, r) ||
		(r >= 0xE0000 && r <= 0xE007F) ||
		(r >= 0xFE00 && r <= 0xFE0F) || (r >= 0xE0100 && r <= 0xE01EF)
}
