---
experiment: hub.artifacts_apps
---

# Interactive Artifact Apps (`scion.app.v1`)

When `hub.artifacts_apps` is enabled on the Hub and your token has
`project:artifact:app:publish` and `project:artifact:app:respond`, you can
publish a self-contained HTML folder bundle backed by typed interactive actions.
Viewers invoke actions privately through trusted Scion chrome while authorized
HTML review stays completely independent on the same bundle.

## Bundled helper script

Copy `interactive-app/scion-app-helper.js` from this skill directory into your
bundle folder and load it as a classic local script:

```html
<script src="./scion-app-helper.js"></script>
```

The bundled helper:

- Makes zero network calls and zero storage access, and stays completely inert
  outside Scion's viewer.
- Handles the `scion.app.v1:bootstrap` `MessageChannel` handshake, applies
  allowlisted `--scion-*` semantic theme tokens, and sends `ready` immediately.
- Multiplexes flat `scion.review.v1` messages on the same `MessagePort` when
  `"review"` is negotiated, without adding `channel` or `correlationId` fields
  to review messages.
- Exposes `window.scionApp`:
  - `window.scionApp.isReady()` — returns `true` once bootstrap and `ready`
    have completed.
  - `window.scionApp.onReady(fn)` — registers a one-shot callback invoked with
    `{ channels, file }` once bootstrap and `ready` complete (if already ready,
    invokes `fn` immediately). Returns an unsubscribe function.
  - `window.scionApp.isReviewArmed()` — returns `true` while Review mode is
    armed for element selection (guard action click handlers with
    `window.scionApp.isReady() && !window.scionApp.isReviewArmed()`).
  - `window.scionApp.getState()` — returns a shallow copy of the latest
    Hub-managed state snapshot received from Scion chrome, or `null` before
    state has arrived.
  - `window.scionApp.onState(fn)` — subscribes `fn(state, revision)` to
    Hub-managed state updates (invokes immediately if state has already arrived
    and on every subsequent `state` message; returns an unsubscribe function).
  - `window.scionApp.propose(action, input)` — sends a `propose` message and
    returns a `Promise` resolving to
    `{ status: "accepted" | "declined" | "failed" | "completed", reason?: string }`
    (returns `{ status: "failed", reason: "not_ready" }` before `ready`).
    For zero-input actions (declared with `"input": {}`), pass `{}` or omit
    `input`.
- Dispatches a standard `CustomEvent("scion:app-ready", { detail: { channels, file } })`
  on `window` whenever bootstrap and `ready` complete, so apps can enable
  controls without polling `isReady()`.

## `scion.app.v1` wire protocol

Use `interactive-app/scion-app-helper.js` directly unless you are writing a
custom bridge. Any custom implementation must follow the exact contract below.

### 1. Bootstrap (`window.postMessage` + transferred `MessagePort`)

When the artifact iframe loads, the Scion Shell creates a `MessageChannel` and
transfers `port2` exclusively to `iframe.contentWindow` via `postMessage`:

```json
{
  "type": "scion.app.v1:bootstrap",
  "mountId": "<32-hex-char mount id>",
  "generation": 1,
  "theme": "light",
  "tokens": {
    "--scion-surface": "#ffffff",
    "--scion-surface-subtle": "#f8fafc",
    "--scion-text": "#0f172a",
    "--scion-text-secondary": "#475569",
    "--scion-divider": "#e2e8f0",
    "--scion-accent": "#2563eb",
    "--scion-selection-fill": "rgba(37, 99, 235, 0.14)"
  },
  "channels": ["app", "review"]
}
```

- `event.ports[0]` is the `MessagePort` for this mount. All subsequent
  `scion.app.v1` (and multiplexed `scion.review.v1`) traffic travels over that
  `MessagePort` only — never over `window.postMessage`.
- `generation` increases monotonically on each re-attach; ignore any bootstrap
  with `generation <= activeGeneration`, close any previous port, and call
  `port.start()`.
- `theme` is `"light"` or `"dark"`. `tokens` contains only the 7 allowlisted
  `--scion-*` semantic custom properties.
- `channels` lists the channels offered by the Shell (`["app"]` or
  `["app", "review"]`).

### 2. Five-second `ready` timeout

After posting `scion.app.v1:bootstrap`, the Shell waits **5 seconds**
(`5000 ms`) for the Frame to reply with a valid `ready` message on the
transferred `MessagePort`.

- If no `ready` arrives within 5 seconds, the Shell disables app actions for
  that mount (with a non-alarming diagnostic) while keeping ordinary viewing and
  authorized HTML review working.

### 3. Strict 6-key envelope and limits

Every post-bootstrap `scion.app.v1` message in either direction on the
`MessagePort` must be a plain object with **exact 6 keys** (no missing keys, no
extra keys, no `__proto__`/`constructor`/`prototype` keys):

```json
{
  "protocol": "scion.app.v1",
  "mountId": "<mountId from bootstrap>",
  "generation": 1,
  "type": "<message type>",
  "correlationId": "<non-empty string, <= 128 chars>",
  "payload": {}
}
```

- **Size cap:** **32 KiB** (`32768` bytes) maximum per message (bounded
  recursion depth `5`, at most `32` keys per plain object, at most `64` items
  per array, finite numbers only).
- **Rate limit:** at most **30 messages/second** from Frame to Shell.
- **Port hygiene:** no transferred `MessagePort`s are permitted on port
  messages.
- `mountId` and `generation` must match the active mount.
- `correlationId` must be a non-empty string (`<= 128` characters) with no
  Unicode control or format characters (`\p{Cc}`, `\p{Cf}`).

### 4. Frame → Shell messages

Only two message `type` values are accepted from the Frame:

| `type` | `correlationId` | `payload` | Notes |
|---|---|---|---|
| `ready` | Non-empty string (helper sends `"frame:ready"`) | `{"channels": ["app"], "file": "index.html"}` | Sent once within 5 seconds of bootstrap. `channels` must be a subset of the offered channels (`"app"`, `"review"`). `file` is optional and, when set, must match a file in the bundle (no control/format chars). |
| `propose` | Unique non-empty string (helper sends `"req-1"`, `"req-2"`, ...) | `{"action": "<name>", "input": { ... }}` | Exact 2 payload keys (`action`, `input`). `action` matches `^[A-Za-z][A-Za-z0-9_]{0,63}$`. `input` is a plain object validated against the action's manifest schema (`0`–`16` fields; `{}` for zero-input actions; `<= 16 KiB` encoded). Accepted only when the `"app"` channel is active. |

### 5. Shell → Frame messages

The Shell sends six `scion.app.v1` message `type` values:

| `type` | `correlationId` | `payload` | Meaning |
|---|---|---|---|
| `setTheme` | `"shell:theme"` | `{"theme": "light" \| "dark", "tokens": { ... }}` | Sent whenever the host light/dark theme changes. |
| `state` | `"shell:state"` | `{"revision": 3, "state": { ... }}` | Opt-in Hub-managed, schema-validated state snapshot pushed after `ready` + `/load` and whenever a newer `stateRevision` is loaded after action completion. Never carries private `result_json` prose. |
| `accepted` | Matches `propose` | `{}` | Viewer confirmed the action in trusted Scion chrome. Contains no binding, request ID, or credentials. |
| `declined` | Matches `propose` | `{"reason": "user_declined"}` | Viewer cancelled/declined the confirmation dialog (or another safe reason code). |
| `failed` | Matches `propose` | `{"reason": "<stable_code>"}` | Validation, rate-limit, availability, or execution failure. Contains only a safe stable reason code — never raw agent errors or secrets. |
| `completed` | Matches `propose` | `{}` | Owning agent finished responding. **No `"result"` payload is sent to the iframe**: private answers render as plain text in trusted Scion chrome only and are never exposed to frame JavaScript. |

Owner lifecycle: when `lifecycle.idle_suspend` is enabled, Hub-managed `idle`/`stalled` suspensions auto-wake on action invocation; `user`-suspended or stopped owners are never woken, surface an unavailable notice in trusted chrome, and fail invocation with `agent_temporarily_unavailable` (or `agent_unavailable` if an already-queued request cannot be delivered).

### 6. Multiplexing flat `scion.review.v1` messages

When `"review"` is offered in bootstrap and included in `ready.payload.channels`,
flat `scion.review.v1` messages share the same `MessagePort` while Review is
enabled:

- Review messages keep their flat envelope (`protocol: "scion.review.v1"`,
  `mountId`, `generation`, `type`, plus flat fields) with **no** `channel` or
  `correlationId` wrapper.
- When Review is disabled, the Shell ignores `scion.review.v1` messages while
  `scion.app.v1` remains active.

## Responding to app requests (`scion artifact app respond`)

When a viewer invokes an action, fetch the request with
`scion artifact app get <artifact-id> <request-id> --format json`, compute the
answer from the pinned artifact version, and submit the response via
`scion artifact app respond <artifact-id> <request-id>`.

Stdin must be a JSON object containing **either** `{"result": {...}}` (wrapping
fields that match the action's declared `output` schema) **or**
`{"error": "cannot_answer"}`:

```bash
# Submit a typed result (note the required {"result": {...}} wrapper)
printf '{"result":{"explanation":"Q4 actual (120 seats) exceeded plan (100 seats) by 20 seats."}}\n' | \
  scion artifact app respond <artifact-id> <request-id>

# Submit the bounded cannot_answer error via stdin
printf '{"error":"cannot_answer"}\n' | \
  scion artifact app respond <artifact-id> <request-id>

# Equivalent bounded error without stdin
scion artifact app respond <artifact-id> <request-id> --error cannot_answer
```

Do not send bare output fields without the `{"result": {...}}` wrapper, and do
not send app answers through `scion message` or chat replies.

## Deterministic exec handlers (`scion artifact app handler`)

For deterministic actions that do not need an LLM turn, the owning agent may
register an owner-private in-container command via the Hub:

```bash
# Register a handler for a specific action (or --action '*' for all actions)
scion artifact app handler set <artifact-id> --action toggle --timeout 30 --workdir '~' -- \
  /home/scion/handlers/todo.sh

# List registered handlers (shows argvDigest only, never raw argv)
scion artifact app handler list <artifact-id>

# Clear a handler (returns the action to LLM delivery)
scion artifact app handler clear <artifact-id> --action toggle
```

- **Agent-private script placement:** Default `workdir` is `"~"` (the agent's
  private `$HOME`). Place handler scripts in agent-private storage (such as
  `/home/scion/handlers/`), **never** in shared writable `/workspace` or
  `/scion-volumes/` directories in multi-agent projects.
- **Reference-only trigger context:** The Hub starts the command via Conduit
  `exec-start` with `SCION_TRIGGER_CONTEXT` containing only reference metadata
  (`v`, `kind`, `artifact_id`, `request_id`, `action`, `seq`, `deadline`) and
  zero viewer input bytes. The handler fetches the validated request with
  `scion artifact app get "$ARTIFACT_ID" "$REQUEST_ID" --format json` and posts
  its answer with `scion artifact app respond "$ARTIFACT_ID" "$REQUEST_ID"`.
- **Timeout:** `30s` default, `60s` maximum. Handler failures fail the request
  promptly without falling back to the LLM harness.
