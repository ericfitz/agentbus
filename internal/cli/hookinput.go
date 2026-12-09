package cli

import (
	"encoding/json"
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
	StopHookActive     bool   `json:"stop_hook_active"`
	StopHookActiveGrok bool   `json:"stopHookActive"`

	HookEventName      string   `json:"hookEventName"`
	ConversationID     string   `json:"conversationId"`
	RootConversationID string   `json:"rootConversationId"`
	TerminationReason  string   `json:"terminationReason"`
	WorkspacePaths     []string `json:"workspacePaths"`
	ContinuationActive bool     `json:"continuationActive"`
	ExecutionNum       int      `json:"executionNum"`
	InvocationNum      int      `json:"invocationNum"`
}

// ReadHookInput decodes one JSON object from r within wait. It returns false
// when the input does not arrive in time or does not decode (a wrong type,
// an array, truncated JSON); JSON null yields the zero value and true. The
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
