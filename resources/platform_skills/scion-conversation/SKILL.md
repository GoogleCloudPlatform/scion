---
name: scion-conversation
description: >-
  How to use the scion conversation command for managing conversations.
  Covers listing, creating, viewing, participant management, message retrieval,
  and emoji reactions. Complements the scion-messaging skill.
---

# Scion Conversation

## Overview

Use `scion conversation` to inspect and manage conversation metadata,
participants, and message history. Conversation commands require Hub mode.

This command does not send messages. Use `scion message` to write to a
conversation; see the `scion-messaging` skill for sending and reply-routing
guidance.

## When to Use

- See which conversations you participate in.
- Create a group conversation for multi-agent coordination.
- Read message history or catch up on recent activity.
- List or add participants, or leave a conversation.
- Retrieve a specific message by ID.
- Read, add, or remove emoji reactions on messages in native conversations.

**When NOT to use:** Do not use `scion conversation` to send messages. Use
`scion message` for writing into conversations. Avoid creating a conversation
for a one-off direct message; send it with `scion message @<agent-name>` instead.

## Conversation References

Conversation subcommands accept these reference formats:

- **`conv:<uuid>` or `<uuid>`**: Direct conversation ID (full 36-character UUID
  from `scion conversation list` or an inbound message envelope's
  `conversation.id`). Unique prefixes of at least 8 hex characters resolve
  against visible conversations, though full 36-character UUIDs are still
  recommended in briefs and handoffs; message IDs (`get-message`, `react`,
  `reactions`) require the full 36-character UUID. Posting to another pair's
  direct conversation fails as if the ID did not exist; see `scion-messaging`.
- **`@<agent-name>`**: The direct-message conversation with an agent.
- **`#<thread-name>`**: A named thread conversation.

## Functional Capabilities

**Reading:** `list`, `get`, `messages`, `catch-up`, and `get-message` discover
accessible conversations, inspect metadata (`get` — there is no `view` or `show`
subcommand), and read message history (`messages`, `catch-up`, displayed in
chronological order) or a single message (`get-message`). Plain table output
omits message IDs and truncates `NAME`/`FROM` at 20 runes and `MESSAGE` bodies
at 60 runes:

- Pass `--full` on `messages` or `catch-up` to print complete untruncated
  message bodies, full sender names, and message IDs in chronological order.
- Pass `--json` (or `--format json`) to read full JSON wrapper objects (`list`
  returns `conversations[]`, `total`, and `truncated`; `messages` and
  `catch-up` return `{items, nextCursor, totalCount, truncated}` with `items[]`
  ordered **newest-first** — unlike text output, which is chronological — and
  message text under `msg`, alongside `id`, `sender`, and `createdAt`).
  Pass `--limit <n>` or `--all` on `list`, `messages`, or `catch-up` to expand
  or remove the default page limit (a stderr notice reports when output is
  truncated).
- `get-message <conv-ref> <message-id>` requires the **full 36-character message
  UUID** (unlike conversation refs, 8-character message prefixes return HTTP 404).
  Pass `--body` to write exact raw message bytes to stdout with no added text
  (for `> file` redirection or large-DM offload retrieval).

**Administration:** `create`, `join`, `leave`, `participants`, and
`set-default` create coordination spaces and manage their membership and
default agent. A conversation name is the positional argument to `create`, not
a `--title` flag; names must start with an ASCII letter or digit, contain only
ASCII letters, digits, spaces, underscores, and hyphens, and be at most 100
characters (characters such as `:`, `#`, `.`, or parentheses return HTTP 400).
`join` is not idempotent: adding an existing participant returns HTTP 409, so
check `participants` first when membership is uncertain.

Run `scion conversation --help` for the full command reference and
`scion conversation <subcommand> --help` for authoritative usage, arguments,
and flags for an individual subcommand.

## Common Patterns

### Reply in the original conversation

Read the inbound envelope's `conversation.id`, add the `conv:` prefix, and send
the reply with `scion message`:

```bash
scion message conv:a1b2c3d4-... "Reply in the original conversation"
```

Do not use `scion conversation` to send the reply. See the `scion-messaging`
skill for the complete routing rules.

### Create a coordination space

```bash
scion conversation create "project-x coordination" --json
```

Capture the returned ID and share it as `conv:<id>` with participants. For a
user-facing group conversation, set the default agent right after creation so
unmentioned user replies route to that agent (pass the agent slug for a
project-scoped conversation, or the full agent UUID for a projectless group):

```bash
scion conversation set-default "conv:<id>" <agent-id-or-slug>
```

### Catch up and manage membership

Use `catch-up` to review recent activity without rereading the full history.
Before adding a participant whose membership is uncertain, inspect
`participants`; call `join` only when they are absent.

### Emoji reactions

When the Hub has `web.chat_reactions` enabled, native conversations support
curated emoji reactions on live messages:

- **Reading reactions:** `messages`, `catch-up`, `get-message`, and `watch`
  render each reaction event in chronological order as a `[reaction]` history
  line (for example `[reaction] alice 👍 (+1) on code-reviewer's message 1a2b3c4d… "Plan: migrate the…"` or `… removed …`) and show a summary line under
  ordinary messages that have reactions (for example `reactions: 👍 2 (alice, bob) · 👀 1 (code-reviewer)`). Pass `--json` to read the full `reactions`,
  `reactionEvent`, and `editedAt` fields.
- **Inspecting all actors:** Run `scion conversation reactions <ref> <full-msg-uuid>`
  for the uncapped list of every actor per emoji with their `reactedAt`
  timestamp. Compare `reactedAt` with the message's `editedAt` when deciding
  whether a reaction was given before or after an edit.
- **Adding or removing a reaction:**
  ```bash
  scion conversation react conv:<id> <full-msg-uuid> +1
  scion conversation react conv:<id> <full-msg-uuid> 👍
  scion conversation react conv:<id> <full-msg-uuid> +1 --remove
  ```
  Pass either a canonical glyph or its bare shortcode (no colons) from the
  curated 12-emoji set: `👍` (`+1`), `👎` (`-1`), `❤️` (`heart`), `🎉` (`tada`),
  `😄` (`smile`), `😕` (`confused`), `👀` (`eyes`), `✅` (`white_check_mark`),
  `❌` (`x`), `🚀` (`rocket`), `🙏` (`pray`), `🛑` (`stop_sign`). Adding an
  existing reaction or removing an absent one is idempotent.
- **No Hub-assigned meaning:** The Hub stores and returns emoji neutrally; it
  assigns no built-in meaning to any emoji (for example, `🛑` does not stop an
  agent automatically). Any semantic conventions (such as "👍 on a plan = go
  ahead, 🛑 = stop and ask") belong to your team, prompt, or template.
- **Reaction notices:** Effective reaction adds and removals are pushed to the
  target message's agent sender and to every agent the target message was routed
  to (excluding the reactor and any agent the reactor is not authorized to
  message). A reaction notice arrives with the normal `message` envelope type
  and is identified by its `reaction_op`, `reaction_emoji`, `reaction_name`,
  `reaction_target_id`, and `reaction_event_id` metadata plus a live excerpt
  (omitted if the target was deleted). A notice ID itself is not readable with
  `get-message`; pass `reaction_target_id` to `get-message` to fetch the target
  message instead. Rapid flapping is throttled to 6 notices per reactor, target,
  and recipient every 10 minutes; full history remains available via `catch-up`
  and `messages`.

## Relationship to `scion message`

The commands are complementary:

| Goal | Command |
|---|---|
| Send into a conversation | `scion message conv:<id> "text"` |
| Read full conversation history | `scion conversation messages conv:<id> --full` |
| Read conversation history as JSON | `scion conversation messages conv:<id> --json` |
| Fetch one full message body | `scion conversation get-message conv:<id> <full-msg-uuid> --body` |
| Add or remove an emoji reaction | `scion conversation react conv:<id> <full-msg-uuid> <emoji> [--remove]` |
| List all actors who reacted to a message | `scion conversation reactions conv:<id> <full-msg-uuid>` |
| Inspect or administer a conversation | `scion conversation get`, `participants`, `join`, or `leave` |

Use the `scion-messaging` skill for writing and reply routing, including the
structured-markdown format required for multi-sentence messages. Use this
skill for reading and conversation administration.

## Anti-Patterns

- Shortening or truncating UUIDs in briefs, handoffs, or message commands
  (`get-message`, `react`, `reactions` require full 36-character message UUIDs,
  and conversation prefixes can become ambiguous) — prefer full 36-character
  UUIDs.
- Relying on default `messages` or `catch-up` table output for full text — bodies
  truncate at 60 runes unless `--full` or `--json` is passed, or fetched with
  `get-message --body`.
- Trying to send through `scion conversation`; use `scion message` instead.
- Treating `scion conversation join` as idempotent; an existing participant
  produces HTTP 409.
- Creating a user-facing group conversation without calling
  `scion conversation set-default`, which leaves unmentioned user replies
  without a default agent.
- Creating a conversation for a one-off message; use `scion message @<agent>`
  for a direct message.
