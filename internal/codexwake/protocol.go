// Package codexwake wakes an idle Codex agent. This file holds the wire types
// of the Codex app-server protocol that the read-only status client uses;
// testdata/schema/0.177.4 is the reference. No frame carries "jsonrpc".
package codexwake

import (
	"encoding/json"
	"fmt"
)

// Status is the "type" of a Codex ThreadStatus, verbatim. Values other than
// the constants below can occur; callers must treat them as unknown.
type Status string

const (
	StatusIdle        Status = "idle"
	StatusActive      Status = "active"
	StatusNotLoaded   Status = "notLoaded"
	StatusSystemError Status = "systemError"
)

// RPCError is a JSON-RPC error object returned by the daemon.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("codex app-server error %d: %s", e.Code, e.Message)
}

// Methods the client may send. Nothing else is ever written.
const (
	methodInitialize   = "initialize"
	methodInitialized  = "initialized"
	methodLoadedList   = "thread/loaded/list"
	methodThreadRead   = "thread/read"
	notifStatusChanged = "thread/status/changed"
)

// optOutMethods are notifications the daemon is asked not to send. The
// daemon may ignore the field; the reader drops what arrives anyway. Codex
// 0.178.0 accepts the field (testdata/spike-0.178.0-probe.jsonl, line 3) and
// honors it: with it no remoteControl/status/changed followed initialize; a
// recording without it had one. thread/goal/updated and thread/closed were
// not emitted in either run.
var optOutMethods = []string{
	"thread/goal/updated",
	"account/updated",
	"remoteControl/status/changed",
	"thread/closed",
}

type clientInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type initializeCapabilities struct {
	OptOutNotificationMethods []string `json:"optOutNotificationMethods"`
}

type initializeParams struct {
	ClientInfo   clientInfo             `json:"clientInfo"`
	Capabilities initializeCapabilities `json:"capabilities"`
}

type loadedListParams struct {
	Cursor *string `json:"cursor,omitempty"`
	Limit  int     `json:"limit,omitempty"`
}

type loadedListResult struct {
	Data       []string `json:"data"`
	NextCursor *string  `json:"nextCursor"`
}

type threadReadParams struct {
	ThreadID string `json:"threadId"`
}

// threadReadResult decodes only thread.status.type; pointers and RawMessage
// let a malformed response be told apart from an empty one.
type threadReadResult struct {
	Thread *struct {
		Status *struct {
			Type json.RawMessage `json:"type"`
		} `json:"status"`
	} `json:"thread"`
}

// frame is any inbound message: a response (id, no method), a notification
// (method, no id) or a server request (both).
type frame struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *RPCError       `json:"error"`
}

type statusChangedParams struct {
	ThreadID string `json:"threadId"`
}
