package cli

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"time"
)

// HookInput is every hook stdin field agentbus reads. Claude Code and Codex
// send snake_case, Grok Build and Antigravity camelCase. Fields a harness
// does not send stay zero.
type HookInput struct {
	Cwd                string `json:"cwd"`
	SessionID          string `json:"session_id"`
	Source             string `json:"source"`
	AgentType          string `json:"agent_type"`
	AgentID            string `json:"agent_id"`
	HookEvent          string `json:"hook_event_name"` // Claude Code's event name
	StopHookActive     bool   `json:"stop_hook_active"`
	StopHookActiveGrok bool   `json:"stopHookActive"`

	// NotificationType is the Claude Code Notification hook's type.
	NotificationType string `json:"notification_type"`

	// Prompt is the UserPromptSubmit prompt text (Claude Code and Codex).
	Prompt string `json:"prompt"`

	HookEventName      string   `json:"hookEventName"`
	ConversationID     string   `json:"conversationId"`
	RootConversationID string   `json:"rootConversationId"`
	TerminationReason  string   `json:"terminationReason"`
	WorkspacePaths     []string `json:"workspacePaths"`
	ContinuationActive bool     `json:"continuationActive"`
	ExecutionNum       int      `json:"executionNum"`
	InvocationNum      int      `json:"invocationNum"`

	// TranscriptPath and ArtifactDirectoryPath name the Antigravity product
	// directory (agyProduct). They are classified, never stored.
	// A value that is not a JSON string is ignored (left empty), not Partial.
	TranscriptPath        pathField `json:"transcriptPath"`
	ArtifactDirectoryPath pathField `json:"artifactDirectoryPath"`

	// Partial is set by ReadHookInput when a field of the wrong type was
	// skipped. The Antigravity adapters, whose schema is fixed and whose
	// executionNum gates a Stop, reject such input rather than read the
	// skipped field as zero.
	Partial bool `json:"-"`
}

// pathField is a string that decodes any non-string JSON value (a number, an
// object, null) as empty without an error, so ReadHookInput does not flag it
// Partial and the Antigravity adapters still accept the event.
type pathField string

// UnmarshalJSON implements json.Unmarshaler.
func (p *pathField) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) != nil {
		s = ""
	}
	*p = pathField(s)
	return nil
}

// ReadHookInput decodes one JSON object from r within wait. It returns false
// when the input does not arrive in time or does not decode (an array,
// truncated JSON); JSON null yields the zero value and true. A field of the
// wrong type does not discard the rest: the fields that did decode come back
// with true (a numeric session_id must not cost the hook its cwd). The
// read runs in a goroutine, so a reader that never delivers cannot hang the
// caller.
func ReadHookInput(r io.Reader, wait time.Duration) (HookInput, bool) {
	type result struct {
		hi HookInput
		ok bool
	}
	got := make(chan result, 1)
	go func() {
		var hi HookInput
		err := json.NewDecoder(r).Decode(&hi)
		// A wrong-typed field (Field is set) leaves the rest decoded; a
		// wrong-typed whole value (an array) has no Field and decodes nothing.
		var ute *json.UnmarshalTypeError
		if errors.As(err, &ute) && ute.Field != "" {
			hi.Partial, err = true, nil
		}
		got <- result{hi, err == nil}
	}()
	select {
	case res := <-got:
		if !res.ok {
			return HookInput{}, false
		}
		return res.hi, true
	case <-time.After(wait):
		return HookInput{}, false
	}
}

// StdinHookInput is ReadHookInput for a process's stdin, except that a
// terminal (character device) is never read: run by hand, the command must
// not wait for typing.
func StdinHookInput(in *os.File) (HookInput, bool) {
	if fi, err := in.Stat(); err != nil || fi.Mode()&os.ModeCharDevice != 0 {
		return HookInput{}, false
	}
	return ReadHookInput(in, hookInputWait)
}
