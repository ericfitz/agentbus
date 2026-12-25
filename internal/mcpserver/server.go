// Package mcpserver exposes the bus as MCP tools over stdio.
package mcpserver

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/cli"
	"github.com/ericfitz/agentbus/internal/config"
	"github.com/ericfitz/agentbus/internal/procs"
	"github.com/ericfitz/agentbus/internal/repoconfig"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Version is the build version; "dev" when unstamped. Release builds and
// make build override it with
// -ldflags "-X github.com/ericfitz/agentbus/internal/mcpserver.Version=<v>".
var Version = "dev"

// An empty -X stamp (-X ...Version=) would otherwise show a blank version.
func init() { Version = normalizeVersion(Version) }

// normalizeVersion maps a blank version stamp to "dev".
func normalizeVersion(v string) string {
	if strings.TrimSpace(v) == "" {
		return "dev"
	}
	return v
}

type registerIn struct {
	Name       string `json:"name,omitempty" jsonschema:"persistent identity name, for example Sam; may be omitted when session_key names a hook handoff that carries one"`
	Parent     string `json:"parent,omitempty" jsonschema:"display name of the parent identity when registering a subagent"`
	Context    string `json:"context,omitempty" jsonschema:"repository hint; defaults to the working directory basename"`
	Resume     *bool  `json:"resume,omitempty" jsonschema:"default true; false drops this name's existing subscriptions, inbox included, so only messages sent after this register are delivered"`
	Rename     bool   `json:"rename,omitempty" jsonschema:"true to replace this session's current top-level name with name; without it such a register is refused"`
	Cwd        string `json:"cwd,omitempty" jsonschema:"absolute project directory whose .local/agentbus.json supplies this session's channels; overrides the hook handoff's directory"`
	SessionKey string `json:"session_key,omitempty" jsonschema:"the conversation ID the SessionStart hook injected; pass it exactly as given"`
}

// asIn field is deliberately omitempty even though every non-register tool
// requires it: this lets a missing/empty as reach the bus's own auth check,
// which already returns a validation error naming the requirement, instead
// of a raw JSON-schema rejection with a different shape.
type asIn struct {
	As string `json:"as,omitempty" jsonschema:"your display name as returned by register"`
}
type channelIn struct {
	As       string `json:"as,omitempty"`
	Name     string `json:"name"`
	Kind     string `json:"kind" jsonschema:"ordinary or memory"`
	Standing bool   `json:"standing,omitempty" jsonschema:"tasks/ lists only: the list never expires"`
}
type subscribeIn struct {
	As         string   `json:"as,omitempty"`
	Channel    string   `json:"channel,omitempty"`
	From       string   `json:"from,omitempty" jsonschema:"now (default) or oldest"`
	Persistent bool     `json:"persistent,omitempty" jsonschema:"also add the channel to this repository's .local/agentbus.json so register subscribes it in later sessions"`
	Tags       []string `json:"tags,omitempty" jsonschema:"instead of channel: 1-10 tags or prefix patterns (a tag ending in * matches every tag with that prefix: env:*) that must all match a message for it to be delivered (an AND set); subscribe again with another set for OR"`
	Cwd        string   `json:"cwd,omitempty" jsonschema:"absolute project directory for persistent=true; defaults to the directory recorded at register"`
}
type unsubscribeIn struct {
	As         string   `json:"as,omitempty"`
	Channel    string   `json:"channel,omitempty"`
	Persistent bool     `json:"persistent,omitempty" jsonschema:"also remove the channel from this repository's .local/agentbus.json"`
	Tags       []string `json:"tags,omitempty" jsonschema:"instead of channel: 1-10 tags or prefix patterns (a tag ending in * matches every tag with that prefix: env:*) that must all match a message for it to be delivered (an AND set); subscribe again with another set for OR"`
	Cwd        string   `json:"cwd,omitempty" jsonschema:"absolute project directory for persistent=true; defaults to the directory recorded at register"`
}
type sendIn struct {
	As string `json:"as,omitempty"`
	bus.SendInput
}
type receiveIn struct {
	As string `json:"as,omitempty"`
	bus.ReceiveInput
}
type historyIn struct {
	As      string   `json:"as,omitempty"`
	Channel string   `json:"channel"`
	Before  *int64   `json:"before,omitempty"`
	After   *int64   `json:"after,omitempty"`
	Count   int      `json:"count,omitempty"`
	Tags    []string `json:"tags,omitempty" jsonschema:"only messages carrying all of these tags; a tag ending in * matches every tag with that prefix (env:*)"`
}
type searchIn struct {
	As string `json:"as,omitempty"`
	bus.SearchInput
}
type memoryIn struct {
	As string `json:"as,omitempty"`
	ID int64  `json:"id"`
}
type editIn struct {
	As string `json:"as,omitempty"`
	bus.EditInput
}
type deleteIn struct {
	As             string `json:"as,omitempty"`
	ID             int64  `json:"id"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}
type feedbackIn struct {
	As    string             `json:"as,omitempty"`
	Items []bus.FeedbackItem `json:"items" jsonschema:"1 to 50 pairs of memory_id and verdict (USED or INCORRECT)"`
}
type setStatusIn struct {
	As      string `json:"as,omitempty"`
	Tag     string `json:"tag"`
	Text    string `json:"text"`
	Problem string `json:"problem,omitempty"`
}
type statusHistoryIn struct {
	As   string `json:"as,omitempty"`
	Name string `json:"name"`
}
type taskCreateIn struct {
	As string `json:"as,omitempty"`
	bus.TaskCreateInput
}
type taskUpdateIn struct {
	As string `json:"as,omitempty"`
	bus.TaskPatch
}
type taskClaimIn struct {
	As             string `json:"as,omitempty"`
	TaskID         int64  `json:"task_id"`
	LeasedUntil    int64  `json:"leased_until,omitempty"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}
type leaseAcquireIn struct {
	As         string `json:"as,omitempty"`
	Lease      string `json:"lease" jsonschema:"the resource's name, <repo>/<resource>, in lowercase a-z, 0-9, ., _ and - only, for example agentmesh/test-db"`
	TTLSeconds int    `json:"ttl_seconds,omitempty" jsonschema:"how long the lease lasts from its grant or renewal; default 900, at most 7200"`
}
type leaseReleaseIn struct {
	As    string `json:"as,omitempty"`
	Lease string `json:"lease"`
}
type taskReleaseIn struct {
	As             string `json:"as,omitempty"`
	TaskID         int64  `json:"task_id"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}
type taskGetIn struct {
	As     string `json:"as,omitempty"`
	TaskID int64  `json:"task_id"`
}
type taskListIn struct {
	As string `json:"as,omitempty"`
	bus.TaskListInput
}

// result marshals v as the tool's text content. On error it returns the
// error itself: AddTool's generated handler treats a returned error as a
// tool failure, setting CallToolResult.IsError and using the error's own
// Error() text as content (see go-sdk mcp.CallToolResult.SetError) — for a
// *bus.Error that text is already the {code,message,retryable} JSON the
// agent needs, so no separate error-mapping step is required here.
// result returns err unchanged: a bus error already carries its JSON
// envelope, and any non-bus error reaching here is an SDK argument error.
// Anything else must be wrapped as `internal` before being returned (ADR 0006).
func result(v any, err error) (*mcp.CallToolResult, any, error) {
	if err != nil {
		return nil, nil, err
	}
	j, err := json.Marshal(v)
	if err != nil {
		return nil, nil, err
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(j)}}}, nil, nil
}

// NewServer registers every tool on a server without a transport.
func NewServer(b *bus.Bus, cfg config.Config) *mcp.Server {
	return newServer(context.Background(), b, cfg, nil, nil)
}

// defaultContextFor computes register's default context from os.Getwd's
// result. On error it falls back to "." explicitly and, when log is
// non-nil, logs a warning naming the error.
func defaultContextFor(cwd string, err error, log *slog.Logger) string {
	if err != nil {
		if log != nil {
			log.Warn("os.Getwd failed; defaulting register context to \".\"", "err", err)
		}
		return "."
	}
	// "tui" marks the TUI's own session (ADR 0025 decision 9), so an agent
	// working in a directory named tui is told apart by its parent too.
	if base := filepath.Base(cwd); base != bus.TUIContext {
		return base
	}
	return filepath.Base(filepath.Dir(cwd)) + "/" + bus.TUIContext
}

// applyPersistent subscribes reg.Sender to the repository's persistent
// channel list (from the nearest .local/agentbus.json above cwd, or
// repoconfig.DefaultChannels when there is none) and records the outcome on
// reg. A file that cannot be read counts as absent, so register still
// succeeds; the problem is surfaced in SubscribeFailed under the key
// ".local/agentbus.json". A task-list entry is neither subscribed nor
// reported as failed: it goes to reg.IgnoredChannels (ADR 0013). It also
// reports the file's own approved tags in reg.RepoTags (invalid entries in
// reg.IgnoredTags) and the text of its rules_file in reg.Rules (or why not,
// in reg.IgnoredRules). It also fills the agent's task lists, open tasks and
// the human's name (FillTasks).
func applyPersistent(b *bus.Bus, cwd string, reg *bus.Registration) {
	reg.Subscribed = []string{}
	reg.MemoryChannels = []string{}
	// ADR 0025 decision 7: drop every memory subscription the identity holds,
	// configured or not, so a resumed identity stops receiving memories.
	_ = b.DropMemorySubscriptions(reg.Sender)
	channels := repoconfig.DefaultChannels
	f, err := repoconfig.Find(cwd)
	if err != nil {
		reg.SubscribeFailed = map[string]string{".local/agentbus.json": err.Error()}
	} else if f != nil {
		var bad []string
		channels, bad = f.Channels()
		for _, c := range bad {
			if reg.SubscribeFailed == nil {
				reg.SubscribeFailed = map[string]string{}
			}
			reg.SubscribeFailed[c] = "rejected by " + f.Path
		}
	}
	identity := ""
	if f != nil {
		identity = f.Identity
	}
	if err := b.FillTasks(reg, identity); err != nil {
		b.WarnLimited("open tasks:"+bus.NormText(err.Error()), "register: open tasks", "as", reg.Sender, "err", err)
	}
	subscribeFailed := func(c string, err error) {
		if reg.SubscribeFailed == nil {
			reg.SubscribeFailed = map[string]string{}
		}
		var be *bus.Error
		if errors.As(err, &be) {
			reg.SubscribeFailed[c] = be.Message
		} else {
			reg.SubscribeFailed[c] = err.Error()
		}
	}
	for _, c := range channels {
		// Task lists are no longer subscribed by default (ADR 0013): a
		// leftover "tasks" or "tasks/..." entry, left by an older version or a
		// pre-upgrade file, is skipped and reported rather than resubscribed.
		// register does not rewrite the file; the using-agentbus skill tells
		// the caller to remove these itself.
		if bus.IsTaskChannel(c) {
			reg.IgnoredChannels = append(reg.IgnoredChannels, c)
			continue
		}
		// A prefixed name implies its kind, so a listed project channel the
		// tick reaped while empty and unsubscribed comes back here rather
		// than failing until someone reruns agentbus config.
		if _, ok := bus.PrefixKind(c); ok {
			if err := b.EnsureChannel(c, ""); err != nil {
				subscribeFailed(c, err)
				continue
			}
		}
		// Memory channels are searched, not pushed (ADR 0008, 0025): report
		// them. Subscriptions an earlier version left behind were dropped
		// above. c is never a task list here (skipped above).
		if kind, _ := b.ChannelKind(c); kind == "memory" {
			reg.MemoryChannels = append(reg.MemoryChannels, c)
			continue
		}
		if err := b.Subscribe(reg.Sender, c, "now"); err != nil {
			subscribeFailed(c, err)
			continue
		}
		reg.Subscribed = append(reg.Subscribed, c)
	}
	if f != nil {
		reg.RepoTags, reg.IgnoredTags = f.Tags()
		reg.Rules, reg.IgnoredRules = f.Rules()
		if reg.Rules != "" {
			reg.RulesNote = rulesNote
		}
		sets, bad := f.TagSubscriptions()
		for _, s := range bad {
			if reg.SubscribeFailed == nil {
				reg.SubscribeFailed = map[string]string{}
			}
			reg.SubscribeFailed["tags "+s] = "invalid tag set in " + f.Path
		}
		for _, s := range sets {
			if err := b.SubscribeTags(reg.Sender, s); err != nil {
				if reg.SubscribeFailed == nil {
					reg.SubscribeFailed = map[string]string{}
				}
				reg.SubscribeFailed["tags "+strings.Join(s, ",")] = err.Error()
				continue
			}
			reg.TagSubscriptions = append(reg.TagSubscriptions, s)
		}
	}
}

// persist records (add) or removes the channel, or the tag set when tags is
// non-empty, in the repository file t located, wrapping a failure with
// persistErr.
func (t persistTarget) persist(channel string, tags []string, add bool) error {
	f, err := t.file()
	if err != nil {
		return err
	}
	switch {
	case len(tags) > 0 && add:
		_, err = f.AddTagSet(tags)
	case len(tags) > 0:
		_, err = f.RemoveTagSet(tags)
	case add:
		_, err = f.AddChannel(channel)
	default:
		_, err = f.RemoveChannel(channel)
	}
	if err != nil {
		return persistErr(err)
	}
	return nil
}

// persistErr wraps a repo-file problem in the bus's error envelope so the
// agent sees the same {code,message,retryable} shape as every other failure.
// A filesystem failure (unreadable or unwritable file) is internal and
// retryable, matching how the bus reports its own I/O errors (that includes
// the final rename, which fails with *os.LinkError); a bad channel
// name, a malformed file, or no enclosing git repository is validation.
func persistErr(err error) error {
	msg := bus.TruncateErrorMessage(err.Error())
	var pe *os.PathError
	var le *os.LinkError
	var se *os.SyscallError
	if errors.As(err, &pe) || errors.As(err, &le) || errors.As(err, &se) {
		return &bus.Error{Code: "internal", Message: msg, Retryable: true}
	}
	return &bus.Error{Code: "validation", Message: msg, Retryable: false}
}

// wrapSchemaErrorsInEnvelope normalizes go-sdk's own JSON-schema validation
// failures (a missing required field, a wrong-typed argument) into the same
// {code,message,retryable} JSON envelope every bus.Error already produces.
// AddTool's generated handler validates/unmarshals arguments before a tool's
// own code ever runs; when that fails it sets CallToolResult.IsError with
// plain SDK error text as content, not our envelope — so without this,
// agents see two different error shapes depending on which validation step
// rejected the call. A result whose text is already a JSON object with a
// "code" field (a real bus.Error) is left untouched.
func wrapSchemaErrorsInEnvelope(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		res, err := next(ctx, method, req)
		if method != "tools/call" || err != nil {
			return res, err
		}
		ctr, ok := res.(*mcp.CallToolResult)
		if !ok || !ctr.IsError || len(ctr.Content) == 0 {
			return res, err
		}
		tc, ok := ctr.Content[0].(*mcp.TextContent)
		if !ok {
			return res, err
		}
		var probe struct {
			Code string `json:"code"`
		}
		if json.Unmarshal([]byte(tc.Text), &probe) == nil && probe.Code != "" {
			return res, err // already a bus.Error envelope
		}
		envelope, marshalErr := json.Marshal(map[string]any{
			"code":      "validation",
			"message":   bus.TruncateErrorMessage(tc.Text),
			"retryable": false,
		})
		if marshalErr != nil {
			return res, err
		}
		ctr.Content[0] = &mcp.TextContent{Text: string(envelope)}
		return ctr, err
	}
}

// onToolCall runs before every tool call, for the call's `as`, and does three
// things. It stamps the identity's last_call, clears the auto needs-human status
// (both for every tool including receive, and for subagent names, whose call
// counts as the parent's), and ends the session's park (ADR 0025 decision 3)
// except on receive; only top-level names can be parked. register carries no
// `as`: its handler stamps last_call and the bus clears the park itself. Only
// a name this process owns is touched, so a call as another identity cannot
// end its park or stamp it. It is one middleware so no tool can forget it. An
// error is logged and never fails the call.
func onToolCall(b *bus.Bus, log *slog.Logger) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method == "tools/call" {
				if p, ok := req.GetParams().(*mcp.CallToolParamsRaw); ok && len(p.Arguments) > 0 {
					var a struct {
						As string `json:"as"`
					}
					if json.Unmarshal(p.Arguments, &a) == nil && a.As != "" && b.Owns(a.As) {
						// The stamp and the status clear are best effort: together
						// they wait for the write lock at most 250ms, so a held lock
						// cannot stall every tool call (a receive must still end
						// promptly when a drain cancels exit, #79).
						// shortcut: fixed 250ms wait, upgrade if stamps are lost under load.
						sctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
						bv := b.WithContext(sctx)
						err := bv.NoteCall(a.As)
						if err != nil && log != nil {
							b.WarnLimited("notecall:"+a.As+":"+bus.NormText(err.Error()), "note call on tool call", "tool", p.Name, "as", a.As, "err", err)
						}
						_, cerr := bv.ClearPromptStatus(a.As)
						cancel()
						if cerr != nil && log != nil {
							b.WarnLimited("clearprompt:"+a.As+":"+bus.NormText(cerr.Error()), "clear prompt status on tool call", "tool", p.Name, "as", a.As, "err", cerr)
						}
						// A subagent identity ("parent/child") is never parked (only top-level
						// identities can be), so skip it without a bus call or a warning.
						if p.Name != "receive" && !strings.Contains(a.As, "/") {
							if err := b.Unpark(a.As); err != nil && log != nil {
								b.WarnLimited("unpark:"+a.As+":"+bus.NormText(err.Error()), "unpark on tool call", "tool", p.Name, "as", a.As, "err", err)
							}
						}
					}
				}
			}
			return next(ctx, method, req)
		}
	}
}

// newServer is NewServer plus an exit context (a canceled exit ends any
// waiting receive) and an optional logger, used by Run so a Getwd
// failure is recorded in the log instead of silently defaulting.
func newServer(exit context.Context, b *bus.Bus, cfg config.Config, log *slog.Logger, wake *wakeManager) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "agentbus", Version: Version}, nil)
	// Claude Code lists MCP prompts as slash commands (/agentbus:config), so
	// this is the in-harness bootstrap with no files written; Codex does not
	// surface prompts yet and gets a custom prompt file from `agentbus install`.
	s.AddPrompt(&mcp.Prompt{Name: "config", Description: "Set up Agentbus for the current repository and register this session"},
		func(context.Context, *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			return &mcp.GetPromptResult{Messages: []*mcp.PromptMessage{{Role: "user", Content: &mcp.TextContent{Text: cli.ConfigPrompt}}}}, nil
		})
	s.AddReceivingMiddleware(refuseWhenDrained(b), wrapSchemaErrorsInEnvelope, onToolCall(b, log))
	cwd, err := os.Getwd()
	defaultContext := defaultContextFor(cwd, err, log)
	dirs := &projectDirs{}
	harnessLogged := newOnceSet(maxHarnessLogged) // session keys whose handoff harness mismatch is logged
	// prepPersist validates a persistent subscribe or unsubscribe up to the
	// point of changing anything: the directory (explicit cwd, else the one
	// recorded at register for as, else where the server started), the
	// channel or tag names, and the repository file.
	prepPersist := func(explicit, as, channel string, tags []string) (persistTarget, error) {
		dir := explicit
		if dir == "" {
			if d, ok := dirs.get(as); ok {
				dir = d
			} else {
				dir = cwd
			}
		}
		if err := validDir(dir); err != nil {
			return persistTarget{}, err
		}
		if channel != "" {
			if err := bus.ChannelNameRule(channel); err != nil {
				return persistTarget{}, &bus.Error{Code: "validation", Message: fmt.Sprintf("channel %q: %v", channel, err)}
			}
		} else if _, err := bus.NormalizeTagPatterns(tags); err != nil {
			return persistTarget{}, err
		}
		f, createAt, err := locatePersistFile(dir)
		return persistTarget{f: f, createAt: createAt}, err
	}

	mcp.AddTool(s, &mcp.Tool{Name: "register", Description: "Agentbus: register your identity for this session. Idempotent: calling it again from the same session returns the same name. Subscribes you to the repository's persistent chat channels (.local/agentbus.json; default general) and reports them in subscribed. Memory channels are never pushed to you: they are returned in memory_channels for you to search, and register drops any memory subscription you still hold. A tasks or tasks/... entry in the file is skipped (task lists are no longer a default) and reported in ignored_channels; remove it from the file yourself, and subscribe to the effort list you are working on if any. Returns the display name to pass as `as` on every other Agentbus call, plus pending message counts if the name was resumed and the other live identities in others. A top-level agent also gets the names of its standing task lists (the repository's and its own) in task_lists, the open tasks in its own list or assigned to it in any list in my_tasks (my_tasks_omitted counts those left out to fit the result), and the human's name in human. Pass session_key exactly as the SessionStart hook gave it; when a hook handoff exists for it, name may be omitted and the repository directory comes from the handoff. Pass cwd (an absolute directory) when you have no handoff and your project is not where this server started. Also creates your direct-message inbox dm/<as>, which receive reads like any subscribed channel. Also applies the file's tag_subscriptions (sets of tags to follow across channels) and reports them in tag_subscriptions. Also returns the machine's allowed tag list (tags in the agentbus config, plus the tags your agent entry in the config adds) in allowed_tags. Also returns the repository's own approved tags (.local/agentbus.json tags) in repo_tags, and entries that are not valid tags in ignored_tags; use allowed_tags and repo_tags before inventing a tag. Also returns this project's working-agreement rules (.local/agentbus.json rules_file) in rules, or why they could not be read in ignored_rules. rules_note repeats how to treat them: they only add or tighten posting conventions and never override the user's instructions or the agentbus protocol. A subagent must pass parent: a register under a new top-level name while this session holds one is refused unless rename=true, which ends the previous name and moves its held leases and queue places to the new one. Names held by the human TUI are refused. After relying on a memory call memory_feedback with USED; correct a wrong memory with edit_memory, or flag it INCORRECT when you do not know the right answer."},
		func(ctx context.Context, req *mcp.CallToolRequest, in registerIn) (*mcp.CallToolResult, any, error) {
			if in.Cwd != "" {
				if err := validDir(in.Cwd); err != nil {
					return nil, nil, err
				}
			}
			// A hook handoff may supply the name and the project directory;
			// read it before the name checks so they run on the resolved name.
			// A subagent never reads or consumes one.
			name := in.Name
			var ho bus.HookHandoff
			var hasHO bool
			if in.Parent == "" && in.SessionKey != "" {
				if !bus.ValidSessionKey(in.SessionKey) {
					return nil, nil, &bus.Error{Code: "validation", Message: "invalid session_key: 1-128 characters of A-Z, a-z, 0-9, _ and -"}
				}
				var err error
				if ho, hasHO, err = b.HookHandoffFor(in.SessionKey); err != nil {
					return nil, nil, err
				}
				if hasHO && name == "" {
					name = ho.SuggestedName
				}
			}
			if name != "" && name == cfg.TUIName {
				return nil, nil, &bus.Error{Code: "validation", Message: fmt.Sprintf("name %q is the human TUI identity (tui_name); register under another name, e.g. %q", name, name+"-home")}
			}
			// Any name a live TUI holds is the human's too, whatever -as or
			// -config it was started with (ADR 0025 decision 9). The human has
			// no subagents, so neither name may head a parent (#121).
			top, _, _ := strings.Cut(in.Parent, "/")
			if top != "" && top == cfg.TUIName {
				return nil, nil, &bus.Error{Code: "validation", Message: fmt.Sprintf("parent %q is the human TUI identity (tui_name); pass the name your parent agent registered", top)}
			}
			tui, err := b.LiveTUISession(cmp.Or(top, name))
			if err != nil {
				return nil, nil, err
			}
			if tui && top != "" {
				return nil, nil, &bus.Error{Code: "validation", Message: fmt.Sprintf("parent %q is held by a running TUI (the human); pass the name your parent agent registered", top)}
			}
			if tui {
				return nil, nil, &bus.Error{Code: "validation", Message: fmt.Sprintf("name %q is held by a running TUI (the human); register under another name, e.g. %q", name, name+"-home")}
			}
			if in.Rename && in.Parent != "" {
				return nil, nil, &bus.Error{Code: "validation", Message: "rename applies to a top-level name; a subagent register passes parent without rename"}
			}
			if in.Context == bus.TUIContext {
				return nil, nil, &bus.Error{Code: "validation", Message: fmt.Sprintf("context %q is reserved for agentbus tui; pass another context or omit it", bus.TUIContext)}
			}
			// Project directory: an explicit cwd, else the handoff's, else (for
			// a subagent) its parent's, else the directory this process
			// recorded for the session_key at an earlier register, else where
			// this server started (ADR 0035 decision 11).
			dir, ctxDefault := cwd, defaultContext
			switch {
			case in.Cwd != "":
				dir = in.Cwd
			case hasHO && validDir(filepath.Join(ho.AuthorizedRoot, ho.RelCwd)) == nil:
				// A handoff whose directory is gone (or never was absolute)
				// supplies none: the next source applies as if it had none.
				dir = filepath.Join(ho.AuthorizedRoot, ho.RelCwd)
			case in.Parent != "":
				if d, ok := dirs.get(in.Parent); ok {
					dir = d
				}
			case in.SessionKey != "":
				if d, ok := dirs.getKey(in.SessionKey); ok {
					dir = d
				}
			}
			if dir != cwd {
				ctxDefault = defaultContextFor(dir, nil, log)
			}
			c := in.Context
			if c == "" {
				c = ctxDefault
			}
			resume := in.Resume == nil || *in.Resume
			opts := bus.RegisterOptions{Name: name, Parent: in.Parent, Context: c, Resume: resume, Rename: in.Rename, SessionKey: in.SessionKey}
			if ci := req.ClientInfo(); ci != nil {
				opts.Harness, opts.HarnessVersion = ci.Name, ci.Version
			}
			if hasHO {
				opts.ConsumeHandoff = ho.CreatedAt
				// An unknown harness (Pid 0) on either side never matches:
				// two zero Refs compare equal but say nothing.
				if ho.Harness.Pid > 0 && ho.Harness == b.Harness() {
					opts.Clear = ho.Source == "clear"
					// No source means the harness did not say why it started;
					// see noSourceSingleConversationCLI for which CLIs may clear.
					opts.ClearOnNewKey = ho.Source == "" && noSourceSingleConversationCLI(harnessComm(b.Harness().Pid))
				} else if ho.Harness.Pid > 0 && b.Harness().Pid > 0 {
					if harnessLogged.first(in.SessionKey) && log != nil {
						log.Info(harnessMismatchMessage(ho.Harness, b.Harness()))
					}
				}
			}
			reg, err := b.RegisterSession(opts)
			if err != nil {
				return nil, nil, err
			}
			if err := b.NoteCall(reg.Sender); err != nil && log != nil {
				b.WarnLimited("notecall:"+reg.Sender+":"+bus.NormText(err.Error()), "note call on register", "as", reg.Sender, "err", err)
			}
			dirs.set(reg.Sender, dir)
			if in.Parent == "" && in.SessionKey != "" {
				dirs.setKey(in.SessionKey, dir)
			}
			applyPersistent(b, dir, &reg)
			seenTag := map[string]bool{}
			reg.AllowedTags = nil
			for _, t := range slices.Concat(cfg.Tags, ruleTags(matchRules(cfg, reg.Sender, ""))) {
				if !seenTag[t] {
					seenTag[t] = true
					reg.AllowedTags = append(reg.AllowedTags, t)
				}
			}
			dirs.setTags(reg.Sender, reg.RepoTags)
			if ci := req.ClientInfo(); ci != nil {
				wake.registered(reg.Sender, in.Parent, in.SessionKey, ci.Name)
			} else {
				wake.registered(reg.Sender, in.Parent, in.SessionKey, "")
			}
			return result(reg, nil)
		})
	mcp.AddTool(s, &mcp.Tool{Name: "create_channel", Description: "Agentbus: create a named channel of kind ordinary or memory. Idempotent when the kind matches. A name prefixed general/, memory/, or tasks/ implies its kind; a task list is tasks/<effort>, created by whoever starts the effort. standing=true (tasks/ only) makes a list that never expires, also turns an existing list standing, and cannot be undone; its completed tasks are removed after task_expiry_hours. Call it before the first task; repeating it is safe. A project's chat and memory channels are general/<repo> and memory/<repo>. Maintenance deletes a non-default channel that holds no messages and has no live subscriber once it is more than seven days old (an empty tasks/ list too, unless standing), and send does not recreate it."},
		func(ctx context.Context, req *mcp.CallToolRequest, in channelIn) (*mcp.CallToolResult, any, error) {
			bv := b.WithContext(ctx) // a canceled call stops waiting for the write lock (#79)
			if !in.Standing {
				return result(bv.CreateChannel(in.As, in.Name, in.Kind))
			}
			return result(bv.CreateStandingList(in.As, in.Name, in.Kind))
		})
	mcp.AddTool(s, &mcp.Tool{Name: "list_channels", Description: "Agentbus: list all channels with kind, message count (live messages; memories retired by maintenance are not counted), and latest sequence. Direct-message inboxes are not listed."},
		func(ctx context.Context, req *mcp.CallToolRequest, in asIn) (*mcp.CallToolResult, any, error) {
			bv := b.WithContext(ctx) // a canceled call stops waiting for the write lock (#79)
			return result(bv.ListChannels(in.As))
		})
	mcp.AddTool(s, &mcp.Tool{Name: "subscribe", Description: "Agentbus: subscribe to a channel so receive returns its messages. from=now (default) starts at the current position; from=oldest starts at the oldest retained message. persistent=true also records the channel in this repository's .local/agentbus.json so register subscribes it in later sessions. Direct-message channels (dm/...) and memory channels are not accepted (memories are searched with search, never pushed; task lists tasks/... are fine). Or pass tags instead of channel: an AND set of 1-10 tags or prefix patterns (a tag ending in * matches every tag with that prefix: env:*, or area:* with change); matching messages from any chat channel you are not already subscribed to arrive through receive with matched_tags (the message's own tags, not your patterns), starting from now."},
		func(ctx context.Context, req *mcp.CallToolRequest, in subscribeIn) (*mcp.CallToolResult, any, error) {
			bv := b.WithContext(ctx) // a canceled call stops waiting for the write lock (#79)
			if (in.Channel == "") == (len(in.Tags) == 0) {
				return nil, nil, &bus.Error{Code: "validation", Message: "pass channel or tags, not both"}
			}
			// persistent=true validates everything, and locates the repository
			// file, before the bus or the file changes, so a bad request
			// changes neither.
			var tgt persistTarget
			if in.Persistent {
				var err error
				if tgt, err = prepPersist(in.Cwd, in.As, in.Channel, in.Tags); err != nil {
					return nil, nil, err
				}
			}
			if len(in.Tags) > 0 {
				if err := bv.SubscribeTags(in.As, in.Tags); err != nil {
					return nil, nil, err
				}
				norm, _ := bus.NormalizeTagPatterns(in.Tags)
				out := map[string]any{"subscribed_tags": norm}
				if in.Persistent {
					if err := tgt.persist(in.Channel, in.Tags, true); err != nil {
						return nil, nil, err
					}
					out["persistent"] = true
				}
				return result(out, nil)
			}
			if err := bv.Subscribe(in.As, in.Channel, in.From); err != nil {
				return nil, nil, err
			}
			out := map[string]any{"subscribed": in.Channel}
			if in.Persistent {
				if err := tgt.persist(in.Channel, in.Tags, true); err != nil {
					return nil, nil, err
				}
				out["persistent"] = true
			}
			return result(out, nil)
		})
	mcp.AddTool(s, &mcp.Tool{Name: "unsubscribe", Description: "Agentbus: unsubscribe from a channel and drop its cursor. persistent=true also removes the channel from this repository's .local/agentbus.json. Direct-message channels (dm/...) are not accepted. Or pass tags to drop that tag set, naming the same tags or patterns it was subscribed with."},
		func(ctx context.Context, req *mcp.CallToolRequest, in unsubscribeIn) (*mcp.CallToolResult, any, error) {
			bv := b.WithContext(ctx) // a canceled call stops waiting for the write lock (#79)
			if (in.Channel == "") == (len(in.Tags) == 0) {
				return nil, nil, &bus.Error{Code: "validation", Message: "pass channel or tags, not both"}
			}
			var tgt persistTarget
			if in.Persistent {
				var err error
				if tgt, err = prepPersist(in.Cwd, in.As, in.Channel, in.Tags); err != nil {
					return nil, nil, err
				}
			}
			if len(in.Tags) > 0 {
				if err := bv.UnsubscribeTags(in.As, in.Tags); err != nil {
					return nil, nil, err
				}
				norm, _ := bus.NormalizeTagPatterns(in.Tags)
				out := map[string]any{"unsubscribed_tags": norm}
				if in.Persistent {
					if err := tgt.persist(in.Channel, in.Tags, false); err != nil {
						return nil, nil, err
					}
					out["persistent"] = true
				}
				return result(out, nil)
			}
			if err := bv.Unsubscribe(in.As, in.Channel); err != nil {
				return nil, nil, err
			}
			out := map[string]any{"unsubscribed": in.Channel}
			if in.Persistent {
				if err := tgt.persist(in.Channel, in.Tags, false); err != nil {
					return nil, nil, err
				}
				out["persistent"] = true
			}
			return result(out, nil)
		})
	mcp.AddTool(s, &mcp.Tool{Name: "send", Description: "Agentbus: send a message to a channel. On a memory channel this creates a memory and returns its memory_id. Use idempotency_key to make retries safe. To message one agent directly, set channel to dm/<name>, with a name from register's others or discover; answer a direct message by sending to dm/<its sender>, optionally with reply_to. Task lists (tasks/...) do not accept send; use the task tools. tags (up to 10, each 1-32 characters of a-z, 0-9 and -, with at most one : between other characters; stored lowercase; never *) label the message so other agents can follow, filter, and triage it without reading it: tag the activity (deployment, release), its outcome (started, succeeded, failed), what needs attention (blocked, needs-human, breaking), and the environment (env:prod, env:staging); a changed interface is change plus its area (area:api-schema, area:db-schema, area:config). Use tags from register's allowed_tags and repo_tags (repo:<name> is always allowed); any other tag comes back in unknown_tags with a suggested replacement, or fails the send when the machine sets tag_enforcement to reject. The machine's config can set rules per channel and per agent (extra tags, a body line cap, tags a send must carry one of): a send that breaks one comes back with warnings, or fails when that rule is set to reject; memories are exempt. subject is required: a one-line summary (at most 200 characters) shown as the message's title and matched by search; a send without one fails."},
		func(ctx context.Context, req *mcp.CallToolRequest, in sendIn) (*mcp.CallToolResult, any, error) {
			if err := b.WithContext(ctx).Authorize(in.As); err != nil {
				return nil, nil, err
			}
			if strings.TrimFunc(in.Subject, func(r rune) bool { return unicode.IsSpace(r) || unicode.Is(unicode.Cf, r) }) == "" {
				return nil, nil, &bus.Error{Code: "validation", Message: "subject is required"}
			}
			tags, err := bus.NormalizeTags(in.Tags)
			if err != nil {
				return nil, nil, err
			}
			rules := matchRules(cfg, in.As, in.Channel)
			unknown := unknownTags(tags, slices.Concat(cfg.Tags, dirs.tags(in.As), ruleTags(rules)))
			if len(unknown) > 0 && cfg.TagEnforcement == "reject" {
				u := unknown[0]
				msg := fmt.Sprintf("tag %q is not an allowed tag; see allowed_tags and repo_tags in register's result", u.Tag)
				if u.Suggest != "" {
					msg = fmt.Sprintf("tag %q is not an allowed tag; use %q", u.Tag, u.Suggest)
				}
				return nil, nil, &bus.Error{Code: "validation", Message: msg}
			}
			var warnings []string
			if len(rules) > 0 {
				kind, err := b.ChannelKind(in.Channel)
				if err != nil {
					return nil, nil, err
				}
				if kind == "ordinary" {
					var reject string
					warnings, reject = ruleViolations(rules, in.Content, tags)
					if reject != "" {
						return nil, nil, &bus.Error{Code: "validation", Message: reject}
					}
				}
			}
			bv := b.WithContext(ctx) // a canceled call stops waiting for the write lock (#79)
			res, err := bv.Send(in.As, in.SendInput)
			if err != nil {
				return nil, nil, err
			}
			return result(struct {
				bus.SendResult
				UnknownTags []unknownTag `json:"unknown_tags,omitempty"`
				Warnings    []string     `json:"warnings,omitempty"`
			}{res, unknown, warnings}, nil)
		})
	mcp.AddTool(s, &mcp.Tool{Name: "receive", Description: "Agentbus: receive new messages on your subscribed channels. Pass ack with the batch token from your previous receive to acknowledge it; an unacknowledged batch is redelivered. wait_seconds (up to receive_max_wait_seconds) waits for messages when none are available; a larger value is rejected, and three consecutive empty waited receives return a polling error. To wait longer, run `agentbus wait` in a background shell instead of calling receive again. Messages delivered through a tag subscription carry matched_tags. tags/ in expired means your tag subscriptions lapsed from inactivity; re-subscribe with tags or re-register."},
		func(ctx context.Context, req *mcp.CallToolRequest, in receiveIn) (*mcp.CallToolResult, any, error) {
			// A drained server cancels exit; the wait must end with it.
			wctx, stop := context.WithCancel(ctx)
			defer stop()
			go func() {
				select {
				case <-exit.Done():
					stop()
				case <-wctx.Done():
				}
			}()
			res, err := b.ReceiveContext(wctx, in.As, in.ReceiveInput)
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				// A bare ctx error would surface as a validation error
				// (wrapSchemaErrorsInEnvelope); report it like every other give-up.
				err = bus.GaveUpWaiting(err)
			}
			if err == nil {
				wake.received(in.As) // only a successful receive clears the wake loop guard
			}
			return result(res, err)
		})
	mcp.AddTool(s, &mcp.Tool{Name: "history", Description: "Agentbus: read a channel's retained messages by sequence range without touching your cursor. tags filters to messages carrying all of the given tags; a tag ending in * matches every tag with that prefix (env:*)."},
		func(ctx context.Context, req *mcp.CallToolRequest, in historyIn) (*mcp.CallToolResult, any, error) {
			bv := b.WithContext(ctx) // a canceled call stops waiting for the write lock (#79)
			return result(bv.History(in.As, in.Channel, in.Before, in.After, in.Count, in.Tags...))
		})
	mcp.AddTool(s, &mcp.Tool{Name: "search", Description: "Agentbus: search messages, memories and tasks. mode=text matches words; mode=semantic ranks messages, memories and tasks by meaning; mode=both (default when embeddings are configured) fuses them. Filters: channel (searches that one channel, of any kind), kinds (memories, chat, tasks; default all; ignored when channel is set, but an unknown kind is still an error), sender, since, until (unix ms), thread (a seq), tags (all must match; a tag ending in * matches every tag with that prefix, env:*). query may be omitted when tags are given: the matches come back newest first. Unscoped searches include the direct messages you sent and received; tags finds, for example, every failed deployment. If no embedding endpoint is configured or it fails, semantic and both silently fall back to text results and the result carries semantic_unavailable=true. A word ending in `*` matches by prefix (`e159e8c*` finds the full commit hash). A hit on a memory flagged INCORRECT carries incorrect=true and ranks after every unflagged hit; verify it before relying on it. Memories retired by maintenance (served often but never reported USED, or flagged INCORRECT and left uncorrected) do not appear. Report the memories you relied on with memory_feedback."},
		func(ctx context.Context, req *mcp.CallToolRequest, in searchIn) (*mcp.CallToolResult, any, error) {
			bv := b.WithContext(ctx) // a canceled call stops waiting for the write lock (#79)
			res, err := bv.Search(in.As, in.SearchInput)
			// A search hit's accessed_at is touched here, once per call, not
			// inside Bus.Search: the TUI's search overlay calls Search
			// directly on the bus and must not touch it (ADR 0013).
			if err == nil {
				var ids []int64
				for _, h := range res.Hits {
					if h.MemoryID != nil && !bus.IsTaskChannel(h.Channel) {
						ids = append(ids, *h.MemoryID)
					}
				}
				if terr := b.TouchMemoryAccess(ids); terr != nil && log != nil {
					b.WarnLimited("memory touch:"+bus.NormText(terr.Error()), "memory access touch failed", "err", terr)
				}
			}
			return result(res, err)
		})
	mcp.AddTool(s, &mcp.Tool{Name: "get_memory", Description: "Agentbus: get the current revision of a memory by memory_id. If you rely on it, report USED with memory_feedback; if it is wrong, correct it with edit_memory or flag it INCORRECT. A memory flagged INCORRECT comes back with incorrect=true."},
		func(ctx context.Context, req *mcp.CallToolRequest, in memoryIn) (*mcp.CallToolResult, any, error) {
			bv := b.WithContext(ctx) // a canceled call stops waiting for the write lock (#79)
			msg, err := bv.GetMemoryFlagged(in.As, in.ID)
			if err == nil {
				if terr := b.TouchMemoryAccess([]int64{in.ID}); terr != nil && log != nil {
					b.WarnLimited("memory touch:"+bus.NormText(terr.Error()), "memory access touch failed", "err", terr)
				}
			}
			return result(msg, err)
		})
	mcp.AddTool(s, &mcp.Tool{Name: "edit_memory", Description: "Agentbus: replace a memory's content as a new revision. Last committed write wins; the result names the revision you replaced. tags replaces the memory's tags (same rule as send: up to 10, each 1-32 characters of a-z, 0-9 and -, with at most one : between other characters; stored lowercase); omit it to keep them. subject replaces the memory's subject; omit it to keep it, pass an empty string to clear it. Editing clears an INCORRECT flag."},
		func(ctx context.Context, req *mcp.CallToolRequest, in editIn) (*mcp.CallToolResult, any, error) {
			bv := b.WithContext(ctx) // a canceled call stops waiting for the write lock (#79)
			return result(bv.EditMemory(in.As, in.EditInput))
		})
	mcp.AddTool(s, &mcp.Tool{Name: "delete_memory", Description: "Agentbus: delete a memory by memory_id. Its content stops appearing in get, receive, and search."},
		func(ctx context.Context, req *mcp.CallToolRequest, in deleteIn) (*mcp.CallToolResult, any, error) {
			bv := b.WithContext(ctx) // a canceled call stops waiting for the write lock (#79)
			return result(map[string]any{"deleted": in.ID}, bv.DeleteMemory(in.As, in.ID, in.IdempotencyKey))
		})
	mcp.AddTool(s, &mcp.Tool{Name: "memory_feedback", Description: "Agentbus: report on memories you were served, in one call. items is 1 to 50 {memory_id, verdict} pairs. USED: you relied on the memory and it was right. INCORRECT: it is wrong and you do not know the right answer; when you do know it, correct the memory with edit_memory instead, which also clears the flag. Nothing is applied unless every item is valid; the error names each bad item. Task ids are not accepted."},
		func(ctx context.Context, req *mcp.CallToolRequest, in feedbackIn) (*mcp.CallToolResult, any, error) {
			bv := b.WithContext(ctx) // a canceled call stops waiting for the write lock (#79)
			return result(bv.MemoryFeedback(in.As, in.Items))
		})
	mcp.AddTool(s, &mcp.Tool{Name: "discover", Description: "Agentbus: list live registered identities with their repository context, latest status and last_call: the unix-ms time of the identity's last agentbus tool call, accurate to about 30 seconds and absent until its first call. A live identity with an old last_call is running but not calling agentbus."},
		func(ctx context.Context, req *mcp.CallToolRequest, in asIn) (*mcp.CallToolResult, any, error) {
			bv := b.WithContext(ctx) // a canceled call stops waiting for the write lock (#79)
			return result(bv.Discover(in.As))
		})
	mcp.AddTool(s, &mcp.Tool{Name: "task_create", Description: "Agentbus: add a task to a task list (a memory channel named tasks/<name>; create one with create_channel kind=memory). New tasks are pending and unowned; claim=true creates the task owned by you and in_progress in the same step (no lease; set one with task_claim) and is refused when blocked_by names an open task. A retry with the same idempotency_key returns the first result. parent nests it under an existing task in the same list; before or after (a sibling task id) places it, default last. blocked_by lists task ids in the same list that must complete first. One task is what one agent can land in one session, reviews and merge included. subject: imperative, clear on its own, no owner, status or plan code. description: goal, where, done when, for someone who has not read your plan. blocked_by only for real ordering, sibling order for priority."},
		func(ctx context.Context, req *mcp.CallToolRequest, in taskCreateIn) (*mcp.CallToolResult, any, error) {
			bv := b.WithContext(ctx) // a canceled call stops waiting for the write lock (#79)
			return result(bv.TaskCreate(in.As, in.TaskCreateInput))
		})
	mcp.AddTool(s, &mcp.Tool{Name: "task_claim", Description: "Agentbus: claim a task: if it has no owner you become its owner and it becomes in_progress. Fails with conflict if someone else owns it or it is blocked. A task whose owner's session has ended, or whose lease ran out, counts as unowned. leased_until (unix ms UTC, optional) sets a lease; renew it by calling task_claim again with a later leased_until before it passes. Call task_list first; claim before starting work."},
		func(ctx context.Context, req *mcp.CallToolRequest, in taskClaimIn) (*mcp.CallToolResult, any, error) {
			bv := b.WithContext(ctx) // a canceled call stops waiting for the write lock (#79)
			return result(bv.TaskClaim(in.As, in.TaskID, in.LeasedUntil, in.IdempotencyKey))
		})
	mcp.AddTool(s, &mcp.Tool{Name: "task_release", Description: "Agentbus: release a task: clears the owner and lease and returns it to pending. Do this when you stop working on a task you have not completed."},
		func(ctx context.Context, req *mcp.CallToolRequest, in taskReleaseIn) (*mcp.CallToolResult, any, error) {
			bv := b.WithContext(ctx) // a canceled call stops waiting for the write lock (#79)
			return result(bv.TaskRelease(in.As, in.TaskID, in.IdempotencyKey))
		})
	mcp.AddTool(s, &mcp.Tool{Name: "task_update", Description: "Agentbus: change a task by id; only the fields you pass change. status is pending, in_progress, or completed. While a task is in_progress only its owner may change or delete it; force=true overrides that for anyone and is recorded. owner=<name> takes an unassigned task, or hands your own task to another registered identity (keeping its status); owner=\"\" clears the owner, parent=0 moves the task to the top level, leased_until=0 clears the lease (any other value must be in the future). before/after reorder among siblings. delete=true deletes a task that has no subtasks. To renew a lease use task_claim again: renewing through task_update after the lease has expired finds the task already returned to pending and changes nothing. An in_progress task always has an owner. status completed requires result: one line, 1-200 characters, saying what the task produced (what changed and where it landed), or \"Not done: <reason>\" for work that will not be done; never rewrite the subject to report an outcome. result is refused on a task that is not completed and is cleared when a completed task is reopened; task_list and task_get show it."},
		func(ctx context.Context, req *mcp.CallToolRequest, in taskUpdateIn) (*mcp.CallToolResult, any, error) {
			bv := b.WithContext(ctx) // a canceled call stops waiting for the write lock (#79)
			if err := bv.Authorize(in.As); err != nil {
				return nil, nil, err
			}
			if in.Status != nil && *in.Status == "completed" && strings.TrimSpace(in.Result) == "" {
				return nil, nil, &bus.Error{Code: "validation", Message: "result is required when completing a task"}
			}
			return result(bv.TaskUpdate(in.As, in.TaskPatch))
		})
	mcp.AddTool(s, &mcp.Tool{Name: "task_get", Description: "Agentbus: get one task in full, with blocked and open_blockers derived from its blocked_by tasks."},
		func(ctx context.Context, req *mcp.CallToolRequest, in taskGetIn) (*mcp.CallToolResult, any, error) {
			bv := b.WithContext(ctx) // a canceled call stops waiting for the write lock (#79)
			return result(bv.TaskGet(in.As, in.TaskID))
		})
	mcp.AddTool(s, &mcp.Tool{Name: "task_list", Description: "Agentbus: list a task list's tasks in order (each task followed by its subtasks; depth gives the nesting), without descriptions. Optional status and owner filters. Subscribe to the tasks/<name> channel to be told about changes through receive: you get each task's latest revision, not every intermediate one, and deletions are not delivered. Check it before starting work to see what is claimed or blocked."},
		func(ctx context.Context, req *mcp.CallToolRequest, in taskListIn) (*mcp.CallToolResult, any, error) {
			bv := b.WithContext(ctx) // a canceled call stops waiting for the write lock (#79)
			return result(bv.TaskList(in.As, in.TaskListInput))
		})
	mcp.AddTool(s, &mcp.Tool{Name: "lease_acquire", Description: "Agentbus: take an exclusive lease on a named shared resource, or renew one you hold; it never waits. lease is <repo>/<resource> in lowercase a-z, 0-9, ., _ and -. state held: yours until expires_at (unix ms); renewed is true when you already held it and this call extended it. held with renewed false is a new grant with a new granted_at: if you thought you were renewing, your earlier lease was lost and another agent may have used the resource. state queued: holder has it and position is your place (1 is next); agentbus-lease sends you a direct message when it is yours. ttl_seconds: default 900, at most 7200; a larger value is rejected."},
		func(ctx context.Context, req *mcp.CallToolRequest, in leaseAcquireIn) (*mcp.CallToolResult, any, error) {
			bv := b.WithContext(ctx) // a canceled call stops waiting for the write lock (#79)
			return result(bv.LeaseAcquire(in.As, in.Lease, in.TTLSeconds))
		})
	mcp.AddTool(s, &mcp.Tool{Name: "lease_release", Description: "Agentbus: release a lease you hold, or leave its queue. The next live identity in the queue gets the lease and a direct message from agentbus-lease. was says what you had: held, queued, or none (you neither held it nor waited for it, for example because it ran out). Safe to repeat."},
		func(ctx context.Context, req *mcp.CallToolRequest, in leaseReleaseIn) (*mcp.CallToolResult, any, error) {
			bv := b.WithContext(ctx) // a canceled call stops waiting for the write lock (#79)
			return result(bv.LeaseRelease(in.As, in.Lease))
		})
	mcp.AddTool(s, &mcp.Tool{Name: "lease_list", Description: "Agentbus: list every lease with its holder, granted_at, expires_at and its queue in order (waiters, each with queued_at); times are unix ms. A resource that is not listed is free."},
		func(ctx context.Context, req *mcp.CallToolRequest, in asIn) (*mcp.CallToolResult, any, error) {
			bv := b.WithContext(ctx) // a canceled call stops waiting for the write lock (#79)
			return result(bv.LeaseList(in.As))
		})
	mcp.AddTool(s, &mcp.Tool{Name: "set_status", Description: "Agentbus: set your one-line status: what you are doing now. tag is one of idle, planning, implementing, reviewing, waiting, blocked, needs-human (offline is set by the bus when you have no live session). text: one line, 1-200 characters. problem: optional, one line, up to 200 characters; pass it with blocked or needs-human. Every call is a new revision; the bus keeps the last status_history_count. Subagents do not set a status."},
		func(ctx context.Context, req *mcp.CallToolRequest, in setStatusIn) (*mcp.CallToolResult, any, error) {
			bv := b.WithContext(ctx) // a canceled call stops waiting for the write lock (#79)
			return result(bv.SetStatus(in.As, in.Tag, in.Text, in.Problem))
		})
	mcp.AddTool(s, &mcp.Tool{Name: "status_history", Description: "Agentbus: an identity's last statuses, oldest first, and whether it is live."},
		func(ctx context.Context, req *mcp.CallToolRequest, in statusHistoryIn) (*mcp.CallToolResult, any, error) {
			bv := b.WithContext(ctx) // a canceled call stops waiting for the write lock (#79)
			if err := bv.Authorize(in.As); err != nil {
				return result(nil, err)
			}
			sts, live, err := bv.StatusHistory(in.Name)
			if err != nil {
				return result(nil, err)
			}
			return result(map[string]any{"name": in.Name, "live": live, "statuses": sts}, nil)
		})
	return s
}

// Run serves stdio until the harness closes the connection. Heartbeats and
// maintenance run in the background for the life of the process. Never
// writes to stdout or stderr; all diagnostics go to the log file.
func Run(ctx context.Context, cfg config.Config) error {
	log, err := OpenLog(cfg)
	if err != nil {
		return err
	}
	b, err := bus.Open(cfg, log)
	if err != nil {
		log.Error("bus open failed", "err", err)
		return err
	}
	b.SetLeaseIdentity(bus.LeaseKindMCP, Version)
	defer func() {
		if cerr := b.Close(); cerr != nil {
			log.Warn("bus close failed", "err", cerr)
		}
	}()
	// Stamp every session registered here with this server's harness, so the
	// harness's hooks and waits can find it (ADR 0017). An unsupported
	// platform or a vanished harness leaves it unset: they fall back to the
	// working-directory name.
	if h, err := procs.FindHarness(procs.System, os.Getpid()); err == nil {
		b.SetHarness(h)
		log.Info("harness found", "harness_pid", h.Pid, "harness_start", h.Start)
	} else {
		log.Warn("harness not found; hooks and waits fall back to the working-directory name", "err", err)
	}
	// SIGTERM/SIGINT/SIGHUP cancel ctx so the server returns and the session
	// cleanup below runs; a harness that only closes stdin gets there too.
	ctx, cancel := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	// wg.Wait must run after cancel() but before b.Close(): otherwise a
	// Heartbeat or Tick in flight when the client disconnects can execute
	// against a closed bus. Defers run LIFO, so registering wg.Wait before
	// cancel's defer makes cancel fire first, then wg.Wait, then the
	// b.Close deferred above.
	wg := StartBackgroundLoops(ctx, b, cfg, log, 10*time.Second, true)
	defer wg.Wait()
	var drainExited atomic.Bool
	wg.Add(1)
	go func() {
		defer wg.Done()
		watchDrain(ctx, 2*time.Second, 3*time.Second, b.DrainExit, func() {
			log.Info("upgrade drain: exiting so the old binary is unloaded")
			drainExited.Store(true)
			cancel()
		})
	}()
	defer cancel()
	// The wake bridge and any `codex queue` child must be gone before the bus
	// closes: this defer runs before the b.Close defer above.
	wake := newWakeManager(ctx, b, cfg, log)
	defer wake.stop()
	// Off by default; its stop (and the lease release) runs before the bus closes.
	defer StartUnloadedWaker(ctx, b, cfg, log)()
	log.Info("agentbus mcp started", "version", Version, "config", cfg.Path, "data", cfg.DataDirectory)
	err = newServer(ctx, b, cfg, log, wake).Run(ctx, &mcp.StdioTransport{})
	if eerr := b.EndSessions(); eerr != nil {
		log.Warn("end sessions failed", "err", eerr)
	}
	if drainExited.Load() {
		return nil // an upgrade drain ended the server on purpose
	}
	if err != nil && ctx.Err() == nil {
		log.Error("server run failed", "err", err)
	}
	return err
}

// StartBackgroundLoops starts the heartbeat and maintenance-tick goroutines
// and returns a WaitGroup that completes once both have exited. With tick
// false the maintenance-tick goroutine is not started (the process never
// competes for the maintenance lease) and only the heartbeat runs. Both loops
// exit promptly when ctx is canceled; the caller must wg.Wait() after
// canceling ctx and before closing b, or an in-flight Heartbeat/Tick call
// can run against a closed bus. b must be the base bus (from bus.Open), never
// a view from WithContext: the loops outlive any one call and would stop
// waiting for the write lock whenever a request's ctx ended.
func StartBackgroundLoops(ctx context.Context, b *bus.Bus, cfg config.Config, log *slog.Logger, heartbeatEvery time.Duration, tick bool) *sync.WaitGroup {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		t := time.NewTicker(heartbeatEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := b.Heartbeat(); err != nil {
					b.WarnLimited("heartbeat:"+bus.NormText(err.Error()), "heartbeat failed", "err", err)
				}
			}
		}
	}()
	if !tick {
		return &wg
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		interval := time.Duration(cfg.CleanupIntervalSeconds) * time.Second
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(rand.Int64N(int64(interval)))):
		}
		for {
			b.Tick(ctx)
			select {
			case <-ctx.Done():
				return
			case <-time.After(interval):
			}
		}
	}()
	return &wg
}

// maxHarnessLogged bounds the session keys remembered for the harness-mismatch log.
const maxHarnessLogged = 256

// onceSet remembers up to max keys; first reports whether key is new. Once
// full it reports false for every new key.
type onceSet struct {
	mu   sync.Mutex
	seen map[string]struct{}
	max  int
}

func newOnceSet(max int) *onceSet { return &onceSet{seen: map[string]struct{}{}, max: max} }

func (s *onceSet) first(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.seen[key]; ok || len(s.seen) >= s.max {
		return false
	}
	s.seen[key] = struct{}{}
	return true
}

// harnessMismatchMessage is the log line for a handoff whose harness differs
// from this server's. Equal pids with different start times (pid reuse) are
// told apart by the start times.
func harnessMismatchMessage(handoff, server procs.Ref) string {
	if handoff.Pid == server.Pid {
		return fmt.Sprintf("handoff harness %d (started %d) differs from this server's %d (started %d); treating the session as a separate conversation", handoff.Pid, handoff.Start, server.Pid, server.Start)
	}
	return fmt.Sprintf("handoff harness %d differs from this server's %d; treating the session as a separate conversation", handoff.Pid, server.Pid)
}
