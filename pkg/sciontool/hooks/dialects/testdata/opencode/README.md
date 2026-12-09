# OpenCode 2.0 hook-usage fixtures

Both files here are built from real, live captures of `@opencode/cli@2.5.0`
(installed fresh from npm), driven against a local, credential-free mock
model server implementing the OpenAI-compatible chat-completions streaming
API (`@ai-sdk/openai-compatible`, custom `baseURL` on `127.0.0.1`). No real
model provider or credentials were used for either file.

## `bus-events-2.5.0.json`

Raw OpenCode 2.0 bus events (`{ id, created, type, data, ... }`, the shape
delivered by `ctx.event.subscribe({ signal })`) and tool hook events
(`ctx.tool.hook("execute.before" | "execute.after")`), captured via a
throwaway logging plugin in an isolated sandbox (`env -i`, isolated `HOME`,
`XDG_*`, and git working directory). Eight real capture runs:

- **`multistep`** — interactive `opencode --standalone --auto --prompt` in a
  120x36 `tmux` pane, driving a scripted 3-step tool loop (`shell` `ls -la`,
  `read` `README.md`, then a final answer with no more tool calls). Emits
  `session.created` first, `session.execution.started`, three paired
  `session.step.started` / `session.step.ended` events (with non-zero input,
  output, reasoning, and cache-read tokens), `tool.execute.before`/`after`
  for `shell` and `read`, `session.text.delta` streaming chunks, and
  `session.execution.succeeded`.
- **`fork`** — `opencode run --standalone --auto --continue --fork` against
  the `multistep` session store. Confirms V2 session fork copies history in
  SQLite and does **not** replay historical `session.step.ended` events onto
  the bus (only the forked session's single new step fires).
- **`tool_error`** — `opencode run --standalone --auto` calling `read` on a
  missing file (`does-not-exist.txt`) followed by `shell` running `exit 42`.
  Captures `tool.execute.after` with `status: "error"` (missing file) vs
  `status: "completed"` (non-zero shell exit).
- **`llm_error_400`** — `opencode run --standalone --auto` against a mock
  model returning non-retryable HTTP 400 (with a synthetic secret string in
  the error body). Captures `session.step.started` → `session.step.failed` →
  `session.execution.failed` (single turn-end, V2 `{ type, status }` error).
- **`llm_retry_recover`** — `opencode run --standalone --auto` against a mock
  model returning HTTP 500 on attempt 1 and HTTP 200 on attempt 2. Captures
  two `session.step.started` events sharing the same `assistantMessageID`
  around `session.retry.scheduled`, followed by one `session.step.ended` and
  `session.execution.succeeded`.
- **`abort_sigint`** — `opencode run --standalone --auto` interrupted with
  `SIGINT` mid-stream. Captures `session.step.failed` with
  `error.type: "aborted"` followed by `session.execution.interrupted` with
  `reason: "user"`.
- **`permission`** — `opencode run --standalone` (without `--auto`) with
  `"permission": { "shell": "ask" }` configured. Captures `permission.asked`
  (carrying `action` and `resources`) followed by `tool.execute.after`
  (`status: "error"`) and `permission.replied` (`reply: "reject"`).
- **`subagent`** — `opencode run --standalone --auto` invoking the V2
  `subagent` tool. Captures child `session.created` with `parentID` set,
  child `session.execution.started` / `session.step.*` /
  `session.execution.succeeded` firing before the parent finishes, and the
  parent's final `session.execution.succeeded`.

### Filtering

Each run goes through the same filtering steps:

1. **Type filter.** Only these bus event types are kept (the ones
   `scion-bridge.js`'s `route()` consumes, plus `session.retry.scheduled` and
   `session.text.delta` kept deliberately to prove they are ignored):
   `session.created`, `session.execution.started`,
   `session.execution.succeeded`, `session.execution.failed`,
   `session.execution.interrupted`, `session.step.started`,
   `session.step.ended`, `session.step.failed`, `session.retry.scheduled`,
   `session.text.delta`, `permission.asked`, `permission.replied`. All
   `tool.execute.before` and `tool.execute.after` hook records are kept.
2. **Delta cap.** `session.text.delta` is capped at 2 kept records per run.
3. **Record wrapper.** Each kept record is stored as `{ run, kind, payload }`.

### Scrubs

Exactly four substitutions are applied verbatim everywhere they occur:

- the capture sandbox's scratch project directory path → `/workspace/project`;
- the git snapshot hash recorded on step events → `<git-snapshot-hash>`;
- the capture's internal OpenCode project ID → `<project-id>`;
- the ephemeral loopback mock server port → `18421`.

## `hook-payloads-2.5.0.jsonl`

The real stdin lines that the shipped `scion-bridge.js` wrote to a stub
`sciontool` binary while running the `multistep` scenario live against
`@opencode/cli@2.5.0` (`opencode --standalone --auto --prompt` in `tmux`).
Starts with `session.created` (`session-start`), followed by
`session.execution.started`, three paired `session.step.started` /
`session.step.ended` records with `tool.execute.before` /
`tool.execute.after` for `shell` and `read`, and finishes with
`session.execution.succeeded`. One scrub: the `read` tool's `tool_input`
path → `/workspace/project/README.md`.
