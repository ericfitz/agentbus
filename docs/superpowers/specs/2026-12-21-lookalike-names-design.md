# Refuse lookalike agent and channel names (#116)

Status: shipped in 1.28.0; amended 2026-12-24 (see the end). Use case: one person, one machine, a few agents per repo.

## Why

An agent can register a name or create a channel that reads like an existing one (`tmі` with a
Cyrillic і next to `tmi`, `Sam` next to `sam`) and be mistaken for it by other agents. #112 and
#115 closed this for the two reserved names only.

## Decisions (human-made, Eric, 2026-12-21)

1. Rule A: refuse a new agent or channel name that looks like an existing one; non-Latin names
   stay allowed. Not a ban on confusable characters, not ASCII-only.
2. Ships in 1.28.0; the release is held for it.
3. Existing agent names are live or remembered: any name with a session row or a remaining
   subscription (an offline agent's dm inbox included).

## Approaches

- **Compare a strict skeleton in Go at create time (chosen).** One function reduces a name;
  register and channel creation compare the new name's skeleton with every existing name's. No
  schema change; a few dozen names per call at this use case's scale.
- Store a skeleton column with an index: enforced in SQL, but needs a migration on top of schema
  20 and still a non-unique index, because existing data may already hold colliding pairs.
- Reuse the #115 reserved-name matcher: rejected. Its non-ASCII wildcard and dropped punctuation
  would refuse most non-Latin names and treat `tasks/foo-bar` like `tasks/foobar`.

## Design (Claude's calls, open to veto)

- **Strict skeleton** (`lookalikeKey`): NFKC; drop default-ignorable code points and variation
  selectors; replace each code point in the #115 `confusableASCII` table with its ASCII;
  lowercase; read `i` and `1` as `l` and `0` as `o`. Whitespace and format (Cf) characters are
  dropped too (security review: `tmi ` and `tmi` + U+2800 looked like `tmi`). Other punctuation
  is kept. Two names collide when
  their keys are equal and the names are not. The per-rune fold is one helper shared with the
  #115 `skeleton`, whose only difference is that it drops punctuation, so a later confusables fix
  lands in both. The table has no ASCII sources, so `foo-bar` and `foo.bar` stay distinct.
- **Agents**: one helper runs where register inserts a new session row (the keyless and keyed
  inserts, which cover new top-level names, subagent display names and a rename's new name). It
  refuses with `validation` a name that is not already held (no session row and no subscription
  under that exact name) whose key equals the key of a name that is. A name that already exists
  always re-registers as itself; `restore` (putting back a row the process already held) is not
  checked. A rename to a case or lookalike variant of the same name (`tmi` to `Tmi`) is refused,
  because the old name's subscriptions keep it existing; this fails closed.
- **Channels**: `create_channel` and the caller-named uses of `EnsureChannel` (the CLI in
  init.go and the MCP recreate path) refuse a name that does not exist whose key equals an
  existing channel's. `EnsureChannel` gains a transaction so the check and insert share it.
  Not checked, because they write only the bus's own fixed or derived names: `ensureDefaults`
  (`general`, `memory`; a failure there would stop the bus opening), `ensureOrdinaryChannel`,
  and `RenameChannel` (only the init migration to `general/<identity>` calls it).
- **Error**: `name %q looks like existing %q`, naming one existing match.
- **Existing data**: colliding pairs already in the database stay; only new names are checked.
- The check runs inside the same transaction as the insert, so two concurrent creates cannot
  both pass.

## Non-goals

- Lookalikes that confusables.txt does not list (the #115 limit, e.g. U+2202).
- ASCII-only lookalikes beyond `l`/`i`/`1` and `o`/`0` (`rn` for `m`): the table has no ASCII sources.
- Comparing agent names with channel names.
- Message subjects, tags, bodies.

## Left to the builder

- Where `lookalikeKey` lives (next to `skeleton` in sessions.go is fine) and how the
  existing-name query unions sessions and subscriptions.
- Tests: one case per session insert site (keyless, keyed), one for `create_channel` and one
  for `EnsureChannel`, a re-register of an existing name, and a non-Latin name that collides
  with nothing.

## Amendment 2026-12-24

**Human decision (Eric):** an offline name blocks lookalikes only until it has been inactive for
14 days (`rememberedNameMs`). Live names always block. This amends decision 3, under which a
remembered name blocked forever: an agent once registered as `Foo` kept `foo` out until
`agentbus reset`. Accepted trade-off: after that, a lookalike of a long-gone agent can register,
and the old name can still re-register as itself beside it.

Activity is the newest `last_activity` of the name's subscriptions; register now refreshes the
inbox row's, so an agent that registers without receiving stays remembered.

Follow-ups built with it (Claude's calls):

- The suffix walk steps over a suffixed name that looks like another's (`tmi2` beside `TMI2`)
  instead of failing the register.
- With `discovery_enabled` false, a refusal does not name the existing agent or channel.
- A repository channel that `register` cannot recreate reports the reason in `subscribe_failed`.
- A capital outside the table folds as its lowercase form when that is in the table, so most
  non-Latin case variants collide (not all: `Β` reads as `b`, `β` does not); two blanks Go's tables do not
  mark (U+16FE4, U+1D159) are ignored.

Known limit: a subagent's `parent` is not tied to the caller. Codex subagents register from their
own process, so the bus cannot tell them from a stranger; names are not credentials (ADR 0005).

## Amendment 2026-12-25 (#121, Claude's calls)

- The heartbeat refreshes a live session's inbox row hourly, so the 14 days run from the end of the
  session, not from its last register or receive.
- Each name in a subagent's parent path is checked like a name, and an empty or reserved part is refused. It is still not tied to the calling process, because
  Codex subagents register from their own.
- The suffix walk also steps over a used-before name that looks like another live or remembered one.
- `tui_name` always blocks its lookalikes, even if no agentbus TUI has run, and the suffix walk never
  hands it out. A lookalike registered before this can still re-register, and still blocks a new
  `tui_name`. A lookalike of it is refused anywhere in a subagent's path.
- A name with nothing visible, or with a symbol that looks like `/`, is refused; a letter that looks
  like one (Katakana no) is not.
