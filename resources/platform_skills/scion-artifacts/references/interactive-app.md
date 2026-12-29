---
experiment: hub.artifacts_apps
---

# Interactive Artifact Apps (`scion.app.v1`)

When `hub.artifacts_apps` is enabled on the Hub and your token has
`project:artifact:app:publish` and `project:artifact:app:respond`, you can
publish a self-contained HTML folder bundle backed by typed interactive actions.
Viewers invoke actions privately through trusted Scion chrome while authorized
HTML review stays completely independent on the same bundle.

## Scion interactive artifacts vs. standalone MCP Apps

For a Scion interactive artifact, declare typed actions in `scion-app.json` and
register the owner handler. For the Web bundle, keep the local
`scion-app-helper.js` for `scion.app.v1`. Scion packages the official MCP Apps
SDK (`@modelcontextprotocol/ext-apps`) in its own shared MCP shell
(`ui://scion/app-shell`) for supported controls — do not install npm packages,
load a CDN, or bundle another copy of the SDK inside your artifact folder.
Adding the SDK to your artifact does not make arbitrary HTML render in an MCP
host.

If you independently build and serve your own standalone MCP UI resource
outside Scion's artifact shell, bundle the SDK locally in that resource at
build time following the
[official MCP Apps build guide](https://modelcontextprotocol.io/extensions/apps/build).

## Bundled helper script

> **Maintained starter build packs:** Discover Hub- or project-installed
> interactive starter packs with `scion artifact build-pack list` and fetch one
> with `scion artifact build-pack get`. Their maintained sources, packager, and
> portable owner-setup recipes live in the repository under
> `resources/artifact-build-packs/`.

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
  - `window.scionApp.getStateRevision()` — returns the numeric revision of the
    latest Hub-managed state snapshot (`0` before state has arrived).
  - `window.scionApp.onState(fn)` — subscribes `fn(state, revision)` to
    Hub-managed state updates (invokes immediately if state has already arrived
    and on every subsequent `state` message; returns an unsubscribe function).
  - `window.scionApp.onSettlement(fn)` — subscribes
    `fn({ correlationId, status, reason })` to late terminal `completed` or
    `failed` messages that arrive after `propose()` already resolved with
    `accepted`. Returns an unsubscribe function.
  - `window.scionApp.propose(action, input)` — sends a `propose` message and
    returns a `Promise` resolving to
    `{ status: "accepted" | "declined" | "failed" | "completed", reason?: string, correlationId?: string }`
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

## Per-action confirmation policy (`actions[].confirmation`)

Each action in `scion-app.json` may declare an optional `confirmation` policy
(`"default"`, `"none"`, or `"always"`):

- **`"default"` (or omitted):** Follows the viewer's host confirmation mode —
  prompts when Confirm is On, and runs prompt-free when the viewer has turned
  Confirm Off (or enabled per-action skip in MCP). If a `"default"` action hits
  the shared burst limit of **10 prompt-free dispatches in 60 seconds** (or the
  Web tab is backgrounded), the host restores confirmation and falls back to
  the explicit confirmation dialog.
- **`"none"`:** Runs prompt-free under normal use (Web still prompts if the tab
  is backgrounded). After the shared burst limit of **10 prompt-free dispatches
  in 60 seconds**, the host **declines with `{ status: "declined", reason: "rate_limited" }`
  and shows a visible cooldown** — **no prompt fallback, no dispatch, and no
  automatic replay**.
- **`"always"`:** Always opens an explicit confirmation prompt, even when
  Confirm is Off or per-action skip is enabled.
- **Armed Review:** Blocks all actions with
  `{ status: "declined", reason: "review_active" }` regardless of confirmation
  policy.
- **Independent host authority:** Manifest `confirmation` is author guidance
  enforced strictly by the host viewer. Hosts advertise the
  `action_confirmation_v1` capability on `POST /app/load` (the Hub refuses to
  issue an actionable binding for manifests with non-default policies to clients
  that do not advertise `action_confirmation_v1`) and maintain approval state
  independently — the app cannot bypass confirmation or self-approve.

## Overlapping `propose()` calls

Scion chrome does **not** queue or replace overlapping `propose()` calls:

- **Confirmation dialog open:** Chrome holds at most one confirmation dialog at
  a time. Any `propose()` sent while a confirmation dialog is already open is
  immediately rejected with `declined` and `reason: "busy"`
  (`{ status: "declined", reason: "busy" }`).
- **Prompt-free dispatch (`confirmation: "none"`, or `"default"` with Confirm Off / skipped):**
  Chrome serializes prompt-free actions to one in-flight request at a time.
  While a prompt-free request is submitting or still non-terminal, overlapping
  `propose()` calls are immediately rejected with
  `{ status: "declined", reason: "busy" }`. Burst behavior after 10 prompt-free
  dispatches in 60 seconds depends on the action's `confirmation` policy above
  (`rate_limited` cooldown with no prompt fallback for `"none"`; fallback to
  explicit confirmation for `"default"`).
- **Manual confirm with an active request:** Once a viewer confirms and closes
  the dialog, a subsequent `propose()` opens a new confirmation dialog even if
  the earlier request is still running. If confirmed, the Hub admits the new
  request and multiple confirmed invocations can execute concurrently on the
  owning agent (chrome tracks the newly accepted request in the panel).
- **Review gestures:** Proposals sent while a Review selection/arm/draft gesture
  is active are rejected with `{ status: "declined", reason: "review_active" }`,
  regardless of confirmation policy.
- **Helper `Promise` settlement:** `window.scionApp.propose()` assigns a fresh
  `correlationId` (`req-1`, `req-2`, ...) and resolves as soon as chrome replies
  with `accepted` (before handler completion and before any follow-up `state`
  push), `declined`, or `failed`.

Handle `busy` and `rate_limited` declines gracefully rather than treating them
as fatal errors:

```js
const res = await window.scionApp.propose("toggle_task", { id: taskId });
if (res.status === "declined" && res.reason === "busy") {
  setStatus("Finish or cancel the open confirmation first.");
} else if (res.status === "declined" && res.reason === "rate_limited") {
  setStatus("Too many rapid actions — wait briefly before trying again.");
} else if (res.status === "failed") {
  setStatus("Action could not be sent: " + (res.reason || "unknown"));
}
```

## Optimistic updates (optional helper and worked example)

For low-latency interactive apps (such as boards, checklists, or toggles) that
want immediate visual feedback while waiting for the owning agent's saved state,
use the **optional** companion helper
`interactive-app/scion-optimistic-helper.js` alongside
`interactive-app/scion-app-helper.js`. Apps that do not load the companion
helper keep existing `scion.app.v1` behavior unchanged.

Copy both scripts into your bundle folder and load them in order as classic
local scripts (works identically in Scion Web and MCP `srcdoc` adapters):

```html
<script src="./scion-app-helper.js"></script>
<script src="./scion-optimistic-helper.js"></script>
<script src="./app.js"></script>
```

See the worked Tic-Tac-Toe example in `interactive-app/examples/tictactoe/`
(`index.html`, `styles.css`, `app.js`, `scion-app.json`, `scion-review.json`)
for a complete self-contained reference implementation.

### Rules for safe optimistic rendering

1. **Start previews in the play `click` handler — never `pointerdown` or
   `touchstart`:** `scion-app-helper.js` intercepts armed Review picks in a
   capture-phase `click` listener. Starting a pending preview on `pointerdown`
   or `touchstart` can flash a pending mark before Review consumes the click.
   Always start optimistic marks in the normal `click` handler after checking
   `window.scionApp.isReady() && !window.scionApp.isReviewArmed()`.
2. **Wait for matching saved state, not `accepted`:** `propose()` resolves with
   `{ status: "accepted", correlationId }` as soon as chrome submits the
   request — before the owner finishes (`completed`) and before the follow-up
   `state` push arrives, and the request can still fail later. Keep the pending
   mark visible (for example a faded mark plus a subtle pending dot) until a
   matching `state` snapshot arrives, then promote it to solid.
3. **Keep derived aggregates on saved state:** Leave turn indicators, scores,
   totals, and move history derived strictly from saved state until the
   matching saved state arrives. Keep transient pending UI (`aria-hidden` dots,
   temporary status copy) out of public `data-review-id` labels.
4. **Reconcile every non-happy path without replaying moves:**
   - **Declined / immediate failure:** remove the pending mark and surface the
     reason (`busy`, `review_active`, cancelled, or error).
   - **Late failure (after `accepted`):** `scion-optimistic-helper.js` listens
     to `window.scionApp.onSettlement()` and removes the pending mark,
     restoring the saved board and surfacing the failure.
   - **Conflict / stale state:** when `matchesState(state, revision, entry)`
     returns `"conflict"` (or `{ status: "conflict", message }`), remove the
     pending mark, render the saved state, and explain what changed.
   - **Uncertain outcome (timeout, disconnect, missing state after `completed`,
     or mount rotation):** clear the pending mark and recheck saved state
     without automatically replaying `propose()`.

```js
// Subscribe to saved state BEFORE creating the tracker so currentState is
// updated before the tracker reconciles pending entries and triggers render().
window.scionApp.onState(function (state, revision) {
  currentState = state;
  currentRevision = revision;
  render();
});

const optimistic = window.scionOptimistic.createTracker({
  app: window.scionApp,
  onChange: () => render(),
  onEvent: (ev) => {
    if (ev.type === "conflict") setFeedback(ev.message, true);
    else if (ev.type === "failed") setFeedback("Action failed — restored saved state.", true);
    else if (ev.type === "uncertain") setFeedback("Outcome unconfirmed — check saved state.", true);
  }
});

cellBtn.addEventListener("click", function () {
  if (!window.scionApp.isReady() || window.scionApp.isReviewArmed()) return;
  optimistic.submit({
    key: "cell:" + cellIdx,
    action: "make_move",
    input: { cell: cellIdx },
    preview: { cell: cellIdx, mark: currentState.turn, coord: "B2" },
    matchesState: (state, rev, entry) => {
      const val = state["c" + entry.preview.cell];
      if (val === entry.preview.mark && rev > entry.baseRevision) return "matched";
      if (val === "X" || val === "O") {
        return { status: "conflict", message: "Square was already taken by " + val + "." };
      }
      return "pending";
    }
  });
});
```

## Modeling state with `state.fields`

`scion-app.json` `state.fields` is a flat map of `1`–`64` **required** scalar
fields (`boolean`, `integer`, `enum`, or `string` with `maxLength` in `1..120`,
no arrays, nested objects, or `null` values; encoded snapshot `<= 16 KiB`):

- **Empty strings are valid for `string` fields:** `""` is accepted for any
  `string` field in `state.fields` (even though `maxLength` in the manifest must
  be in `1..120`). String values must be valid UTF-8 with no Unicode control
  (`\p{Cc}`) or format (`\p{Cf}`) characters. By contrast, `enum` fields require
  nonempty plain strings (`1`–`80` scalars) declared in their `enum` list.
- **Fixed-slot pattern for list-shaped apps:** Because `state.fields` does not
  support arrays or optional fields (and `completed` sends no `result` payload
  to the iframe), represent bounded lists with fixed numbered slots plus summary
  counters (for example, 12 slots × 3 fields = 36 fields, plus `task_count` and
  `done_count` = 38 fields, well within the 64-field cap). Populate unused slots
  with sentinel scalar values such as `id: 0`, `title: ""`, `done: false` and
  skip them when rendering:

```json
{
  "state": {
    "scope": "shared",
    "fields": {
      "task_count": { "type": "integer", "minimum": 0, "maximum": 12 },
      "slot_01_id": { "type": "integer", "minimum": 0, "maximum": 999999 },
      "slot_01_title": { "type": "string", "maxLength": 120 },
      "slot_01_done": { "type": "boolean" }
    }
  }
}
```

Unused slot snapshot example:

```json
{ "task_count": 0, "slot_01_id": 0, "slot_01_title": "", "slot_01_done": false }
```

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

### Reporting validation errors vs. `cannot_answer`

`{"error": "cannot_answer"}` (or `--error cannot_answer`) is intentionally the
only bounded protocol error. It marks the request `failed`, cannot be combined
with `"state"`, and displays a generic alert in trusted Scion chrome
(*"The owning agent could not answer this request."*).

- **Use `cannot_answer`** for unexpected, safety, or infrastructure failures
  where the handler cannot produce a valid response (for example, corrupted
  local storage, an unreadable artifact version, or an unsafe request).
- **Use typed `result` fields** for expected domain or validation failures
  (such as a missing item ID, invalid input, or a full list). Return a normal
  `{"result": {...}}` response matching the action's `output` schema and omit
  `"state"` so Hub-managed state remains unchanged. Because every `output`
  field is required (no optional fields or `null`), include a sentinel enum
  value such as `"none"` for successful responses.

#### Manifest (`scion-app.json`)

Declare explicit outcome fields in `actions[].output`:

```json
{
  "name": "add_task",
  "label": "Add task",
  "mode": "typed",
  "input": {
    "title": { "type": "string", "maxLength": 120 }
  },
  "output": {
    "ok": { "type": "boolean" },
    "error_code": { "enum": ["none", "invalid_input", "capacity_exceeded", "not_found"] },
    "message": { "type": "string", "maxLength": 240 }
  }
}
```

#### Handler response

Return typed `result` payloads for domain validation errors (omitting `"state"`),
and reserve `{"error": "cannot_answer"}` for unexpected failures:

```python
import json, subprocess

def respond(artifact_id, request_id, payload):
    subprocess.run(
        ["scion", "artifact", "app", "respond", artifact_id, request_id],
        input=json.dumps(payload),
        text=True,
        check=True,
    )

def handle_add_task(artifact_id, request_id, title, tasks):
    clean = title.strip()
    if not clean:
        respond(artifact_id, request_id, {
            "result": {
                "ok": False,
                "error_code": "invalid_input",
                "message": "Task title cannot be blank.",
            }
        })
        return
    if len(tasks) >= 12:
        respond(artifact_id, request_id, {
            "result": {
                "ok": False,
                "error_code": "capacity_exceeded",
                "message": "List is full (12/12 tasks). Delete a task first.",
            }
        })
        return
    # ... append task and build next_state ...
    respond(artifact_id, request_id, {
        "result": {
            "ok": True,
            "error_code": "none",
            "message": f"Added task: {clean}",
        },
        "state": next_state,
    })

# For unexpected/infrastructure failures (e.g., corrupted local storage):
# respond(artifact_id, request_id, {"error": "cannot_answer"})
```

#### Client and trusted chrome rendering

Because `completed` never forwards `"result"` to the iframe, Scion's trusted
app panel renders every `result` field as plain text (sorted alphabetically by
key: `error_code`, `message`, `ok`) directly to the viewer, while
`{"error": "cannot_answer"}` renders the generic failure alert.

In the iframe, pre-validate obvious constraints before calling `propose()`
(Scion chrome also rejects empty `""` strings on `input` `string` fields with
`{ status: "failed", reason: "invalid_input" }` before confirmation), surface
immediate `propose()` receipt errors inline, and re-render state from
`onState()` only when a successful action bumps the Hub-managed state revision.
Avoid writing per-viewer validation errors into `state.scope: "shared"` state,
since shared state is visible to all viewers:

```js
async function submitTask(rawTitle) {
  const title = rawTitle.trim();
  if (!title) {
    setInlineError("Task title cannot be blank.");
    return;
  }
  const st = window.scionApp.getState();
  if (st && st.task_count >= 12) {
    setInlineError("List is full (12/12 tasks). Delete a task first.");
    return;
  }

  setInlineError("");
  const res = await window.scionApp.propose("add_task", { title });
  if (res.status === "accepted") {
    // Trusted Scion chrome displays result.error_code / result.message when
    // the handler responds (or a generic alert if it returns cannot_answer).
    // If the action succeeds and updates state, onState() refreshes the list.
    setStatus("Submitted — check the Scion app panel for the outcome.");
  } else if (res.status === "declined" && res.reason === "busy") {
    setStatus("Finish or cancel the open confirmation first.");
  } else if (res.status === "failed") {
    setInlineError("Could not submit action: " + (res.reason || "unknown"));
  }
}
```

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

# Self-test a registered handler end to end through real Hub dispatch & schema validation
scion artifact app handler test <artifact-id> --action toggle --input '{"id":1}'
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
- **Self-test (`handler test`):** Runs the registered handler through real Hub
  Conduit dispatch and validates both action input and returned output/state
  schemas, exiting non-zero on failure. Any returned `state` is schema-validated
  without persisting to Hub app state; the handler command itself still executes
  locally inside the container, so any local file side effects are real.
- **Concurrent local-state writes:** Multiple confirmed invocations (from rapid
  manual-confirm clicks or multiple viewers on a `shared`-scope app) can execute
  your handler in parallel. If a handler mutates local files in agent-private
  storage, serialize the read-modify-write cycle with an exclusive lock (such as
  `fcntl.flock`) and commit writes atomically via a same-directory temp file and
  `os.replace`:

```python
import fcntl, json, os, tempfile

STATE_DIR = "/home/scion/todo-state"
LOCK_PATH = os.path.join(STATE_DIR, "tasks.lock")
STATE_PATH = os.path.join(STATE_DIR, "tasks.json")

with open(LOCK_PATH, "a") as lock_fd:
    fcntl.flock(lock_fd, fcntl.LOCK_EX)
    if os.path.exists(STATE_PATH):
        with open(STATE_PATH) as f:
            data = json.load(f)
    else:
        data = {"tasks": []}
    # ... mutate data ...
    fd, tmp_path = tempfile.mkstemp(dir=STATE_DIR, prefix=".tasks.", suffix=".tmp")
    with os.fdopen(fd, "w") as out:
        json.dump(data, out)
        out.flush()
        os.fsync(out.fileno())
    os.replace(tmp_path, STATE_PATH)
```

## In-app edit requests (`$scion_modify_app`)

Trusted Scion chrome allows authorized human users to request an app update
directly from the Scion app panel (`POST /api/v1/artifacts/{id}/app/modify`).

- **Grantable permission:** Only human users who hold a `write` (or `admin`)
  artifact grant (`read ⊂ review ⊂ write ⊂ admin`) see the **Edit app…**
  control and can submit modification requests. Ordinary viewers (`read`) and
  reviewers (`review`, including the automatic sponsor review grant) cannot
  submit `$scion_modify_app` requests until a steward or admin grants them
  `write`. To disallow user-driven edits, do not grant `write`, instruct the
  agent not to accept edit requests, and omit free-form text actions from
  `scion-app.json`.
- **Reserved Hub action:** Modification requests arrive with the reserved
  action name `$scion_modify_app` (never declared in `scion-app.json` and never
  routed to deterministic exec handlers) and input `{"instructions": "..."}`.
- **Handling a modify request:**
  1. Fetch the request with `scion artifact app get <artifact-id> <request-id> --format json`.
  2. Update the app bundle and publish a new version of the artifact:
     `scion artifact publish <dir> --version-of scion://artifact/<artifact-id> --app`
     (add `--entry <entry.html>` if the entry file is not `index.html`, and
     `--note "..."` to describe the update).
  3. Keep `state.fields` backward-compatible so existing `artifact_app_state`
     carries over across the reload (or update shared state afterward with
     `scion artifact app state set` against the new version).
  4. Respond to the original request with a short plain-text summary (do not
     include `"state"` on `$scion_modify_app` responses):
     `{"result": {"summary": "Added country flag emojis next to each city."}}`
     (or `{"error": "cannot_answer"}` if you decline or cannot apply the change).
- **Safe reload:** When the new version is published, viewers see a reload
  banner in the app panel with an **Auto-reload on idle / Manual** toggle and
  an always-available **Reload now** button. Reloading remounts the app
  controller against the new version and resets `autoConfirm` (`SEC-12472-2`).
