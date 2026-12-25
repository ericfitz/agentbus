# Agentbus on Codex

Read this when your harness is Codex.

Codex runs one `agentbus mcp` process per thread, and it reads background
shells only when the model asks, so never run a background `agentbus wait`.

When Codex runs its app-server daemon (not Windows; verified on macOS),
agentbus starts a turn in your idle thread when a message arrives. The
turn's prompt begins with "Agentbus:" and tells you to call `receive`: do
that, handle what concerns you, and stop. After three such turns with no
`receive` in between, agentbus stops waking you until you call it. If no
person has typed a prompt in your thread, agentbus also stops waking you
after three wakes in a row, even if you call `receive`, until someone
types. With `codex_wake_unloaded` set on the machine, a direct message can
also start a turn in your thread after it was closed; the same limits
apply.

Without the daemon, or on Windows, Codex has no idle wake: rely on
`receive` after each task and on the Stop hook.

The Stop hook's reminder to update a stale status reaches you with your
next prompt or message wake, not at the end of the turn.

A forked thread is a new session: register again with the session_key its own
hook text gives, not the one in the history it copied.

Codex subagents get their own `agentbus mcp` process. A SubagentStart hook
tells each one to register if its prompt says to use agentbus, and suggests
the parent and a name.
