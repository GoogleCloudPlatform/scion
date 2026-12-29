---
title: Triggers & Webhooks
description: Connect external webhooks and events to Scion agents with signed endpoints, ordered match rules, templating, offline queuing, and failure notifications.
---

Triggers let external systems—CI pipelines, issue trackers, payment providers, monitoring tools, or other Scion agents—deliver events to a project and run automated actions under your recorded authority.

:::caution[Experimental]
Triggers and webhook endpoints are behind the `hub.triggers` [experiment](/scion/reference/experiments/), which is off by default. While it is off, all trigger, webhook, event, and ingress routes answer `404`, the project **Triggers** page renders `404`, and trigger drainers do not claim queued events. GitHub App repository sources additionally require `hub.github_triggers`. Jira Cloud sources additionally require `hub.jira_integration` and `hub.jira_triggers`. User presence sources additionally require `hub.user_presence` and `hub.presence_triggers`.
:::

:::note[Workstation mode]
Webhook endpoints are reachable wherever your Hub is reachable. On a hosted Hub, external senders can post directly to the Hub's public URL. On a loopback workstation Hub, only senders on the same machine can reach the endpoint.
:::

## Concepts

A trigger pipeline moves through five resources (defined in the [Glossary](/scion/glossary/#triggers)):

1. **Source** — an origin that emits events into a project's inbox. For general webhooks, a source is a project-owned **webhook endpoint** (`source_kind: "webhook"`). Projects can also attach triggers to a GitHub App repository source (`source_kind: "github"`, gated on `hub.github_triggers`), a Jira Cloud source (`source_kind: "jira"`, gated on `hub.jira_integration` and `hub.jira_triggers`), a chat source (`source_kind: "chat"`), an agent lifecycle source (`source_kind: "agent_lifecycle"`, gated on `hub.lifecycle_triggers`), or a user presence source (`source_kind: "user_presence"`, gated on `hub.user_presence` and `hub.presence_triggers`).
2. **Event** — an immutable inbox record (`trigger_events`) captured when a source delivers a verified request. Events are retained for 7 days and processed asynchronously through the Hub's durable queue (`trigger.event`).
3. **Trigger** — a project-scoped rule attached to a source. It filters events by `types` and an optional ordered list of **rule elements** (`where`), optionally derives a concurrency **subject**, and executes one or more ordered **actions** under the authoring principal's recorded authority.
4. **Action** — the operation performed when a trigger matches: `message` (deliver an event envelope to an agent), `dispatch_agent` (create and start an agent from a template), `exec` (run a command over Conduit), `github.comment` (for GitHub App sources), or `react` (add an emoji reaction on a chat message for `--chat` sources). A single trigger can run up to **8 ordered actions** per matched event.
5. **Fire** — one execution attempt of one action of a trigger for a specific event (`trigger_fires`, unique per `(event_id, trigger_id, action_index)`). A fire moves from a non-terminal status (`coalescing`, `deferred`, `firing`, or `waiting` when queued offline) to a terminal status: `fired`, `skipped`, `failed`, `refused`, or `expired`.

## Webhook Endpoints

Webhook endpoints are project-owned (`POST /api/v1/hooks/{id}`) and managed with `scion trigger webhook`.

### Creating an endpoint

```bash
scion trigger webhook create --name deploys --description "CI deploy callbacks"
```

For HMAC endpoints (the default), the Hub generates a 32-byte base64url signing secret and prints it **once** in the creation output alongside the endpoint URL. Save the secret immediately; subsequent `get` and `list` calls never return it. Per-signature-mode `curl` + `openssl` sender examples are available in `scion trigger webhook create --help` and in the Web UI's endpoint creation dialog.

### Authentication modes (`--auth`)

| Mode | Flag | How senders authenticate |
| :--- | :--- | :--- |
| **`hmac`** (default) | `--auth hmac` | Signed HTTP request verified with the endpoint's HMAC secret according to `--signature-mode`. Do **not** send an `Authorization` header to an HMAC endpoint—an invalid credential is rejected with `401` before the HMAC signature is checked. |
| **`hub_token`** | `--auth hub_token` | Standard Hub bearer credential (user session bearer, a [User Access Token](/scion/hosted/user/personal-access-tokens/) with the `webhook_endpoint:send` scope, or an authorized agent token). No HMAC header is required. |

For `hub_token` endpoints:

- Project members, admins, and owners hold `webhook_endpoint.send` by default.
- Agent senders must be in the same project and hold `project:agent:notify` (including the owning agent and the bound agent); by default only the owning agent and bound agent may send, or any same-project agent holding `project:agent:notify` when `--allow-project-agents` is enabled (off by default).
- Unsigned `X-Scion-Event`, `X-Scion-Subject`, and `X-Scion-Delivery` headers are honoured because the caller is authenticated. `attributes.signature_mode` is `"hub_token"`, `attributes.sender` records `<principal kind>:<id>`, and `external_payload.verified` is `"hub-token"`.
- **Per-sender deduplication:** redelivery deduplication is scoped to the authenticated sender—the same sender repeating an `X-Scion-Delivery` value receives `202 duplicate`, while different senders reusing the same delivery ID are delivered independently (cross-sender deduplication is intentionally not performed). Use a unique (UUID) delivery ID per logical delivery.

:::note[Hubs behind IAP (`server.hub.public_ingress.url`)]
When the Hub is behind an authenticating proxy such as Google IAP and [public unauthenticated ingress](/scion/hosted/ha/auth-proxy-iap/#public-unauthenticated-ingress-webhooks-oidc-health-probes) is active (with the `webhooks` category enabled), HMAC webhook endpoints (`--auth hmac`) automatically advertise their ingress URL on `server.hub.public_ingress.url` so external senders can deliver signed webhooks without signing in. Endpoints using `--auth hub_token` always remain on the authenticated Hub URL (`server.hub.public_url`), because the public-ingress host strips `Authorization` and all other Hub credentials.
:::

### Signature modes (`--signature-mode`)

When `--auth hmac` is selected, choose the signature format that matches your sender:

| Mode | Header & canonical string | Replay protection | Routing fields |
| :--- | :--- | :--- | :--- |
| **`scion_v1`** (default) | `X-Scion-Signature: t=<unix>,v1=<hex>` over `"v1\n" + t + "\n" + X-Scion-Delivery + "\n" + X-Scion-Event + "\n" + X-Scion-Subject + "\n" + body` | **Yes** (`±replay_window_seconds`, default `300`, range `30`–`900`) | Signed `X-Scion-Event` (`webhook.<name>`), `X-Scion-Subject`, `X-Scion-Delivery`; optional routing hints fill only empty fields |
| **`stripe_v1`** | `Stripe-Signature: t=<unix>,v1=<hex>` over `"<t>.<body>"` | **Yes** (`±replay_window_seconds`) | Routing hints, defaulting to `/type`, `/data/object/id`, `/id` |
| **`github_v1`** | `X-Hub-Signature-256: sha256=<hex>` over raw body only | **No** (GitHub signs only the body) | Unsigned `X-GitHub-Event` (`webhook.<event>`) and `X-GitHub-Delivery`; optional `--subject-path` (e.g. `/repository/full_name`) |

#### `scion_v1` sender example

```bash
HOOK_URL="https://hub.example.com/api/v1/hooks/<endpoint-id>"
SECRET="<one-time-secret>"
TS="$(date +%s)"
DELIVERY="$(uuidgen 2>/dev/null || date +%s%N)"
# X-Scion-Event: <name> sets event.type=webhook.<name> (default webhook.received rules then stop matching; use --type webhook.<name>)
EVENT=""
# X-Scion-Subject is stored as event.subject=webhook:<endpoint-id>/<subject>
SUBJECT=""
BODY='{"status":"ok","commit":"abc1234"}'
SIG="$(printf 'v1\n%s\n%s\n%s\n%s\n%s' "$TS" "$DELIVERY" "$EVENT" "$SUBJECT" "$BODY" | openssl dgst -sha256 -hmac "$SECRET" | awk '{print $NF}')"
curl -fsS -X POST "$HOOK_URL" \
  -H "Content-Type: application/json" \
  -H "X-Scion-Signature: t=${TS},v1=${SIG}" \
  -H "X-Scion-Delivery: ${DELIVERY}" \
  -H "X-Scion-Event: ${EVENT}" \
  -H "X-Scion-Subject: ${SUBJECT}" \
  --data-raw "$BODY"
```

Requests must use `Content-Type: application/json` and a valid JSON body. Pay attention to the `X-Scion-Event` and `X-Scion-Subject` headers:

- **`X-Scion-Event: <name>`** sets `event.type` to `webhook.<name>`. Omitting it (or sending an empty header) sets `webhook.received`. Once you send a non-empty `X-Scion-Event`, default `webhook.received` triggers **stop matching** until updated with `--type webhook.<name>`.
- **`X-Scion-Subject: <value>`** sets `event.subject` to `webhook:<endpoint-id>/<value>` (the raw unprefixed value is stored in `event.attributes.subject`).
- **Both values are part of the `scion_v1` signature:** whatever values you sign in the canonical string must match the headers sent on the request (leave both `EVENT=""` and `SUBJECT=""` empty as above unless you intentionally route on them).

### Routing hints

Any webhook endpoint can configure RFC 6901 JSON pointers (up to 128 bytes, max 32 segments) to extract routing fields from the verified JSON body:

- `--type-path` (`routingHints.typePath`) — sets `event.type` to `webhook.<value>` when the value matches `^[a-z0-9_]+(\.[a-z0-9_]+)*$` (no case conversion; non-conforming values fall back to `webhook.received` and record a content-free `attributes.routing_hint_error`).
- `--subject-path` (`routingHints.subjectPath`) — sets `event.subject`.
- `--dedup-path` (`routingHints.dedupPath`) — sets the delivery deduplication key.

Values must be JSON strings or numbers. On `scion_v1` endpoints, signed `X-Scion-*` headers always take precedence over routing hints. On overflow bodies (> 64 KiB), routing hints are extracted from the first 64 KiB only. Note that duplicate JSON keys resolve first-wins.

### Updating, disabling, and rotating secrets

Project owners and admins (and agents on endpoints they own) can update endpoints, temporarily disable ingress, or rotate secrets:

```bash
# Disable ingress (incoming POSTs return 404; already-queued events still process)
scion trigger webhook disable deploys
scion trigger webhook enable deploys

# Update configuration
scion trigger webhook update deploys --max-body 512KiB --replay-window 120

# Rotate the HMAC signing secret (24-hour grace window for the previous version)
scion trigger webhook rotate-secret deploys
```

`rotate-secret` prints the new secret once and keeps the previous version valid for **24 hours** so senders can switch over without downtime. Rotating a second time within 24 hours immediately retires the oldest version.

:::tip[Rotate the secret when changing signature modes]
If you change an endpoint's `--signature-mode` (for example from `scion_v1` or `stripe_v1` to `github_v1`), rotate the signing secret at the same time so signatures captured under the previous canonical format cannot be reused under the new mode.
:::

## Agent-Bound Endpoints and Lifetime

A webhook endpoint is always project-owned, but it can be **bound** to a specific agent with a **lifetime** (`agent` or `persistent`):

- **`--to-self`** (inside an agent container): atomically creates a webhook endpoint bound to the calling agent with lifetime `agent` and a default `message` trigger targeting itself (`Webhook event received.` by default when `--message` is omitted):

  ```bash
  scion trigger webhook create --name ci-callbacks --to-self
  ```

- **`--bind <agent>`** (user callers): binds an endpoint to an existing agent in the project. Add `--persistent` to keep the endpoint alive after the agent is deleted.

| Lifetime | Flag | What happens when the bound agent is deleted (including soft delete) |
| :--- | :--- | :--- |
| **`agent`** (default for `--to-self` / `--bind`) | *(default)* | The endpoint, its secret rows, and any triggers on it authored by the deleted agent are **deleted**. Triggers on it authored by other principals are paused (`status_reason: source_deleted`). |
| **`persistent`** | `--persistent` | The endpoint is **unbound** (`bound_agent_id` cleared); its URL, secret, and owner stay intact. Triggers targeting the deleted agent pause with `status_reason: target_deleted` and can be re-targeted via `scion trigger update`. |

Restoring a soft-deleted agent does not restore a deleted `agent`-lifetime endpoint or automatically rebind a `persistent` endpoint. A bound agent can read its endpoint and that endpoint's events (`scion trigger event list`/`get`), and can disable, enable, rotate, or delete endpoints it owns. Each agent may have at most **5** bound endpoints (counting toward the project's 20-endpoint cap).

## Match Rules

:::tip[Where is my JSON body?]
Your verified JSON request body lives under **`event.payload.<path>`**—**not** `event.attributes.body...`.

- `event.attributes` is a flat `map<string, string>` of transport metadata only (including `endpoint_name`, `event`, `delivery`, `subject`, `signature_mode`, `content_type`, `payload_bytes`, `remote_ip`, `routing_hint_error`, `payload_ref`, and `sender` for `hub_token`).
- Example for a nested JSON payload (such as a GitHub push):
  - CEL `--where`: `has(event.payload) && has(event.payload.head_commit) && event.payload.head_commit.message.contains("deploy")`
  - Template placeholder: `${event.payload.head_commit.id}`
- Always guard optional fields with `has(...)` so missing keys evaluate cleanly.
- `event.payload` is available only for **inline bodies ≤ 64 KiB** (`has(event.payload)` is `false` for overflow bodies > 64 KiB).
- Template placeholders under `event.payload.*` are untrusted and covered by `untrustedVars` / `--allow` (see [Template grammar, trust, and `scion trigger render`](#template-grammar-trust-and-scion-trigger-render)).
:::

A trigger filters incoming events in two stages:

1. **Event type prefilter (`--type`)** — repeatable glob/literal patterns against `event.type` (defaults to `webhook.received` for `--webhook` triggers and `chat.message.text` for `--chat` triggers; required for `--github` and other source kinds).
2. **Ordered match list (`--where` / `--where-file`)** — an optional ordered list of 1–8 **rule elements** (`match.rules`), each up to 4,096 bytes (16 KiB encoded list total).

### Ordered mixed-dialect `where` list

Each `--where` flag accepts `[<dialect>:]<expr>` (default dialect `cel`). A `<dialect>:` prefix is recognized only for registered dialect names (`cel`, `system_one`); any other prefix is treated as part of a CEL expression. You can also pass `--where-file <path>` containing a JSON array of `{"dialect": "...", "expr": "..."}` objects.

Rules are **logically AND'd strictly in author order** with short-circuit evaluation:

- **Put cheap deterministic CEL guards first** so inexpensive checks filter out non-matching events before heavier predicates run.
- A rule element that evaluates to `false` stops evaluation immediately as a **silent non-match** (no fire row is recorded).
- A rule element that evaluates to `Uncertain`, `Failed`, fails re-compilation, or runs out of the shared per-event evaluation or compile budget (1 second across all candidate triggers and elements of an event) stops evaluation and records a `skipped` fire with a distinguishable reason (`rule uncertain`, `rule evaluation failed`, `rule budget exhausted`, `rule no longer compiles`, or `rule compile budget exhausted`). `Uncertain` and `Failed` never match.
- Every recorded fire includes `matched_through` (`n/N`) and `decided_dialect` in `scion trigger history` (pass `--verbose` for the content-free per-element trace).
- **Admitted dialects:** `cel` is admitted for the `trigger` consumer. Model-backed dialects such as `system_one` are refused at authoring (`dialect_not_allowed`) unless explicitly granted for the trigger consumer and allow-listed for the project.
- **Dry-run validation:** To check `--type` and `--where` / `--where-file` rules before creating a trigger or submitting a rule proposal, run [`scion trigger validate`](/scion/reference/cli/#scion-trigger). It runs the same syntax, schema, element-bound, CEL compilation, and System One envelope/declared-field checks as proposal submission with zero side effects and no provider calls.

### CEL environment

The trigger environment is v3; `event` is typed (`trigger.Event`); root map operations on `event` (such as `event["type"]`, `"type" in event`, `size(event)`, or comprehensions over `event`) are errors. Open map operations on `event.attributes`, `event.lists`, and `event.payload` remain valid.

CEL expressions are compiled at authoring time against:

| Variable | Type / Notes |
| :--- | :--- |
| `event.id`, `event.type`, `event.subject` | strings (for webhook events, `event.subject` is stored prefixed as `webhook:<endpoint-id>/<subject>`; the raw header/hint value is in `event.attributes.subject`) |
| `event.source` (`kind`, `id`, `name`) | typed object (`trigger_chat.EventSource`) |
| `event.occurred_at`, `event.received_at` | timestamps |
| `event.attributes` | `map<string, string>` (webhook keys including `endpoint_name`, `event`, `delivery`, `subject`, `signature_mode`, `content_type`, `payload_bytes`, `remote_ip`, `routing_hint_error`, `payload_ref`, and `sender` for `hub_token`) |
| `event.lists` | `map<string, list<string>>` (used by GitHub App and Jira Cloud triggers, e.g. `event.lists.labels`, `event.lists.mentions`) |
| `event.payload` | dynamic JSON map/value (**inline bodies ≤ 64 KiB only**; `has(event.payload)` is `false` for overflow bodies) |
| `event.actor`, `event.target` | typed objects (`trigger_chat.End`), present on `chat` source events (`has(event.actor)` / `has(event.target)` are `false` otherwise) |
| `event.message` | typed object (`trigger_chat.Message`, including `event.message.context.{conversation,mentions,delivery}`, `event.message.addressee.{agent_ids,basis}`, and `event.message.reaction`), present on `chat` source events |
| `trigger.id`, `trigger.name`, `trigger.project_id` | strings (`map<string, dyn>`) |

Guard optional fields with `has(...)` (for example `has(event.payload) && has(event.payload.env) && event.payload.env == "prod"`) so absent keys evaluate cleanly instead of skipping as `missing_input`. `matches()` accepts literal RE2 patterns only; run it on `event.attributes.<k>` or a single `event.payload.<field>`, not the entire payload.

#### Typed facts

- **Static field checking and scope errors:** Field selects on `event` (`trigger.Event`) and nested `trigger_chat.*` objects are checked at authoring time. Unknown fields and paths invisible in `trigger_chat` (such as content-only fields) return HTTP `400 invalid_rule` with line/column positions and the scope-naming reason.
- **`dyn()` erasure:** Applying `dyn(...)` to a declared object type (such as `dyn(event)` or `dyn(event.message)`) produces an advisory authoring warning (`dyn_on_declared_object`), returned when a rule is saved (on create/update only, never on list/get), rather than a hard error because static field checking is lost; at runtime, `dyn` erasure fails closed (`missing_input` on unknown or absent fields, never a zero value).
- **Fail-closed equality (`x != x` for undeclared objects):** Equality on typed objects compares declared fields only. If an object value's type is not declared in the environment, equality fails closed and returns `false` even for self-comparison, so `x != x` evaluates to `true` for undeclared objects.

### System One elements

When the `hub.system_one` [experiment](/scion/reference/experiments/) is enabled and the project has allowlisted at least one System One provider instance (`scion project system-one add <name>`), human project members can include `system_one` rule elements alongside CEL guards in `match.rules`. When no enabled System One instance is allowlisted for the project, the trigger editor explains why and points project admins to **Project Settings → System One instances** (or `scion project system-one add <instance>`), while non-admin members are prompted to ask a project admin. Agent callers are refused at authoring (`agent_not_allowed`), and the authoring user's recorded authority is checked before any model egress (revoked, de-roled, removed, or deleted authors record a `refused` fire with zero provider calls).

On non-chat triggers (`webhook`, `github`, `jira`, etc.), a `system_one` element selects inputs strictly from the generic **`trigger` content environment v1** (32 KiB combined total; `on_oversize: reject`; `payload_paths` supports up to 8 dotted paths on `event.payload`, for example `pull_request.title`):

| Input field | Kind | Max bytes | Trust grade | Notes |
| :--- | :--- | :--- | :--- | :--- |
| `event.type` | `text` | 128 B | `untrusted` | Event type string (for example `webhook.received`) |
| `event.source_kind` | `text` | 32 B | `trusted` | Hub-set source kind (`webhook`, `github`, `jira`, `chat`) |
| `event.subject` | `text` | 256 B | `untrusted` | Event subject string |
| `event.attributes` | `json` | 8,192 B | `untrusted` | Flat transport metadata map; includes the hub-set client IP (`remote_ip`) and sender metadata (for example `sender: agent:<id>` on `hub_token` endpoints). **When this field is selected, these values are sent to the external model provider.** |
| `event.payload` | `json` | 24,576 B | `untrusted` | Inline JSON payload (use `payload_paths` to send only the needed subtrees; `"inputs": ["event.payload"], "payload_paths": ["body"]` remains the portable form for non-chat or mixed-source rules) |

On `--chat` triggers, a `system_one` element sees the chat-scoped **`trigger_chat` content environment v1** (32 KiB combined total; superset of `trigger`), mirroring the `trigger_chat` CEL field names verbatim. All five generic `trigger` fields remain available on `--chat` triggers; untrusted display names (such as `event.actor.attributes.name` and conversation names) are intentionally omitted, and naming a chat-only field (such as `event.message.body`) on a non-chat trigger fails validation:

| Input field | Kind | Max bytes | Trust grade | Notes |
| :--- | :--- | :--- | :--- | :--- |
| `event.message.body` | `text` | 16,384 B | `untrusted` | Chat message body text (up to 16 KiB) |
| `event.message.kind` | `text` | 32 B | `trusted` | Chat message kind (for example `text`, `reaction`) |
| `event.message.type` | `text` | 32 B | `trusted` | Chat message type (for example `message`) |
| `event.message.context.conversation.id` | `text` | 64 B | `trusted` | Bound conversation ID |
| `event.message.context.conversation.kind` | `text` | 32 B | `trusted` | Conversation kind (for example `group`) |
| `event.actor.kind` | `text` | 32 B | `trusted` | Sender kind (for example `user`, `agent`) |
| `event.actor.id` | `text` | 64 B | `trusted` | Sender ID |
| `event.actor.slug` | `text` | 128 B | `trusted` | Sender slug |
| `event.message.context.mentions` | `json` | 2,048 B | `trusted` | Mentioned IDs only (`{"agent_ids":[...],"user_ids":[...]}`) |

A `system_one:<json>` `--where` value **must be a strict JSON envelope** (plain prose is rejected; unknown fields and duplicate keys fail compilation):

```json
{
  "inputs": ["event.payload"],
  "payload_paths": ["body"],
  "spec": {
    "version": 1,
    "questions": [
      {
        "id": "needs_triage",
        "type": "binary",
        "instructions": "Is this message reporting a production bug or outage?"
      }
    ],
    "output": {"question": "needs_triage"}
  }
}
```

Pass the envelope inline with `--where` on a webhook trigger:

```bash
scion trigger create --name triage-outages \
  --webhook <endpoint-id> \
  --where 'system_one:{"inputs":["event.payload"],"payload_paths":["body"],"spec":{"version":1,"questions":[{"id":"needs_triage","type":"binary","instructions":"Is this message reporting a production bug or outage?"}],"output":{"question":"needs_triage"}}}' \
  --action message --agent oncall --message 'Possible outage: ${event.subject}'
```

On a `--chat` trigger, put a cheap CEL guard before the `system_one:` element and select `event.message.body` directly from `trigger_chat`:

```bash
scion trigger create --name triage-chat --chat <conversation-id> \
  --where 'event.message.kind == "text" && event.actor.kind == "user"' \
  --where 'system_one:{"inputs":["event.message.body"],"spec":{"version":1,"questions":[{"id":"needs_triage","type":"binary","instructions":"Is this message reporting a production bug or outage?"}],"output":{"question":"needs_triage"}}}' \
  --action message --agent oncall \
  --message 'Triage chat message in ${event.subject}' --wake
```

- **Envelope fields:** `inputs` (required), `spec` (required), and optional `payload_paths` (up to 8 dotted paths into `event.payload`), `dialect` (`"system_one"`), `params`, `on_oversize` (`"reject"` default; `"truncate"` is not supported for JSON fields), `timeout`.
- **`spec` fields:** `version: 1`, `questions` (1–8 questions of type `"binary"` with optional `criteria: {"true", "false"}`, or `"choice"` with 2–64 `options` and non-empty `output.match`; `"score"` is rejected in v1), `output` (`{"question": "<id>", "match": [...]}`), and optional `binding` (`{"instance": "..."}` or `{"pool": "..."}` — omit to use the project's default allow-listed instance).

:::caution[External egress of `event.attributes`]
`event.attributes` includes the hub-set client IP (`remote_ip`) and sender metadata (for example `sender: agent:<id>`). Only select `event.attributes` in a `system_one` element's `inputs` when sending those values to the external model provider is acceptable.
:::

- **Evaluation budget:** Events whose matching candidate triggers include at least one `system_one` element receive a **+2 s** System One allowance on top of the 1 s base per-event rule budget (3 s total; capped at +5 s, with a Hub-configurable setting deferred). CEL-only events keep the 1 s budget.

### Concurrency subjects and subject claims

Every event carries a subject (from `X-Scion-Subject`, `--subject-path`, or derived via a scalar CEL `--subject` expression up to 1,024 bytes, producing a non-empty printable string up to 256 bytes). `--on-subject` controls how concurrent work on the same subject is handled:

- **`new`** (default) — fire every matching event independently.
- **`skip`** — for `message` triggers, skip while another fire for `(trigger, action_index, subject)` is currently `firing`. For `dispatch_agent` triggers, acquire a durable **subject claim** (`trigger_subject_claims`) tied to the live dispatched agent; subsequent events for the same subject are recorded as `skipped` (`subject busy`) until that agent is deleted or reaches a terminal phase (`stopped`, `error`, or `halted`). For `exec` triggers, hold the claim until the command run finishes.
- **`reuse`** — (GitHub/Stage 3 workflows) reuse an existing live agent holding the subject claim instead of dispatching a new one.

:::note[Subject claim edge cases]
- **"Terminal" includes `stopped`:** once a bound agent enters `stopped`, `error`, or `halted`, its claim is released and a new event may dispatch a replacement. Manually restarting the older `stopped` agent afterward can result in two live agents for the same subject.
- **Crash after commit:** if the Hub crashes right after committing a dispatched agent, the subject remains busy until that agent becomes terminal or is deleted. Unbound abandoned claims (where agent creation never committed) expire after 5 minutes based on replica clocks (clock skew > 5 minutes between replicas can cause early takeover of an unbound claim).
- **`subject_rule` fallback:** if evaluating `--subject` fails at dispatch time, the Hub falls back to the raw `event.subject`, which can bypass deduplication for events that would have normalized to the same derived key.
- **Signed senders and subject collisions:** because `X-Scion-Subject` and payload fields come from the sender, any authenticated sender holding the endpoint secret can supply a colliding subject to suppress dispatch for another item on the same trigger. Derive subjects from fields the sender cannot spoof across unrelated items where possible.
:::

## Actions

A trigger runs **1 to 8 ordered actions** (`actions[]`, encoded list ≤ 64 KiB). The Hub evaluates the trigger's match rules and derives its subject **once** per event, then executes each action in list order with its own fire row `(event_id, trigger_id, action_index)`, its own authority check under the trigger's recorded authority, and its own subject claim `(trigger_id, action_index, subject)`.

- **Failure isolation:** one action's `failed`, `refused`, or `skipped` outcome never stops its sibling actions from running.
- **Rate limits & counters:** the per-trigger `--max-per-minute` limit counts **matched events**, not individual actions. On synchronous paths, `fire_count` and `error_count` aggregate per matched event; on asynchronous paths (detached `exec` runs, offline-queue retries/skips, coalesce supersedes, and reaper passes), counters are recorded **per action row**.

In the CLI, repeat `--action <type>` and group each action's flags immediately after it:

```bash
scion trigger create --name deploy-pipeline --webhook deploys --type webhook.deploy.failed \
  --action dispatch-agent --template investigator --task 'Investigate ${event.payload.service}' \
  --action message --agent lead --message 'Deploy failed for ${event.payload.service}' --offline queue
```

### `message` action and the offline queue

Delivers a structured event envelope (`type: "event"`, `event.type: "webhook.received"` or `webhook.<name>`) to a live target agent:

```bash
scion trigger create --name ci-alerts --webhook deploys \
  --action message --agent lead \
  --message 'Deploy ${event.payload.status} for ${event.payload.service}' \
  --wake --offline queue --queue-ttl 24h
```

- **Message templating:** `--message` supports the `${<path>}` / `${<path>?}` placeholder grammar described below. When untrusted placeholders are expanded, the delivered envelope includes `event.templated_vars` listing the **untrusted paths only** (never values). Passing `--plain` (no envelope framing) together with untrusted placeholders is refused (`400 plain_with_untrusted`).
- **Offline policy (`--offline`):**

  | Value | Behaviour when target is not running | Extra flags |
  |---|---|---|
  | `skip` (default) | Fire finishes `skipped` (except hub idle-suspended targets auto-wake automatically, and `--wake` attempts to resume other suspended targets first). | — |
  | `queue` | If the target is in `suspended`, `stopped`, `provisioning`, `starting`, `created`, or `stopping` phase, the fire enters `waiting` and retries with exponential backoff (30 s → 5 min cap) up to `--queue-ttl` (default `24h`, range `60s`–`48h`). When the target transitions into `running`, the Hub nudges its waiting fires for prompt delivery. | `--queue-ttl` |
  | `start` | When the target is `stopped` or absent, starts a new agent from the required named `--template` (applying the same replay-protection and installation/role ladder rules as `dispatch_agent`) and delivers the event as its first message. A `suspended` target keeps existing `--wake` behaviour unchanged (no new agent is started). A start refused by lifecycle or delegation permission finishes as an audited terminal `refused` outcome and never enters the `fire_retry` backoff queue. With `--on-subject reuse`, concurrent events on the same subject (e.g. `chat:<conversation>`) serialize via subject claims so only one agent is started. | `--template` (required), optional `--agent-role`, `--github-token` |

  Each fired `message` row records `deliveredVia` (`message` or `dispatch_agent`) in fire history and `delivered_via` in fire audit logs.

- **Offline queue details (`--offline queue`):**
  - Every retry re-runs full recorded-authority, standing, and live authorization checks. If the trigger is paused, deleted, or edited (`authorization_revision` changed), the waiting fire finishes `skipped` (`trigger changed`).
  - If the target enters `error` or `halted`, or is deleted, the waiting fire finishes `skipped`.
  - If `--queue-ttl` elapses before delivery, the fire finishes `expired` (`offline queue expired`), which counts as a trigger error and triggers failure notifications.
  - If the Hub shuts down while a wake attempt is in progress, the fire is reaped as `failed` (equivalent to Stage 1; it is never silently re-delivered twice).
  - Queue caps: **100** waiting fires per target agent and **1,000** per project (`skipped` with `offline queue full` above either cap).

- **Conversation history window (`--history N`, `--history-since D`; chat-source triggers only):** for `chat`-source triggers, a `message` action can attach up to `N` preceding conversation messages (`1..50`) and/or messages within duration `D` (`<= 24h`) to `external_payload.history[]` at fire time.
  - **Visibility:** evaluated at fire time under the **target agent's** own read visibility and conversation participation. If the target agent is not a participant or cannot read the conversation, the fire proceeds without history and emits a content-free `trigger.chat.history_denied` audit record. Because newly created agents are not yet participants, `history` is not supported on `dispatch_agent` actions (`400 history_unsupported_for_action`).
  - **Bounds & framing:** each entry carries `{sender_kind, sender_slug, created_at, body}` (plus attachment names only; no message or principal IDs), framed as untrusted content separate from `facts`. Per-message bodies are capped at 16 KiB, and total envelope size fits 64 KiB (with oldest-first truncation setting `truncated: true` and `history_omitted_count`). The fire row records only `historyIncluded`, `historyBytes`, and `historyTruncated`—never message content.
  - **Retries:** offline-queued retries and held-message redrives re-read history at retry time under the target agent's live visibility.

### `dispatch_agent` action

Creates and starts a new agent from a template whenever an event matches:

```bash
scion trigger create --name triage-pr --webhook ci-hooks --type webhook.build.failed \
  --action dispatch-agent \
  --template triage \
  --agent-name 'triage-${event.payload.run_id}' \
  --branch 'fix/${event.payload.branch}' \
  --task 'Investigate failed build ${event.payload.run_id}: ${event.payload.summary?}' \
  --label 'service=${event.payload.service}' \
  --max-concurrent 5
```

- **Identity & role:** dispatched agents are owned by the trigger's recorded author, with credentials enabled. Installation agents (`--github-token installation`) default to `baseline` unless the author sets `--agent-role`: when `--agent-role` is omitted, the Hub resolves the installation default ladder (`scion.io/default-installation-agent-role` → Hub `agent_defaults.default_installation_agent_role` → `baseline`), capped by `scion.io/max-agent-role`, Hub `default_max_agent_role`, and the author's delegation ceiling; `user_preferred` triggers use the standard project/Hub default ladder. The resolved role and its source (`explicit`, `installation_default`, or `ladder`) are stored on the rule at authoring time so later default changes do not alter existing rules, and are shown by `scion trigger get`, `scion trigger render`, and the Web rule editor. Existing installation rules with an empty `agentRole` are backfilled to the installation default at first startup (emitting a `trigger_installation_role_backfill` mutation audit record per updated rule), and dispatched agent creates record `agent_role` and `agent_role_source` in their `agent_delegation` audit record. Pass `--agent-role` explicitly to request a different role within your ceilings. Reorders are identified by position until stable action ids land (ptone/scion#10209); set roles explicitly on every `dispatch_agent` action when reordering, adding, or removing actions.
- **Agent name & collisions:** `--agent-name` is optional; when omitted, the Hub generates `<trigger-name>-<6 base32>`. If a live agent already holds the slug, `--on-name-conflict suffix` (default) appends `-<4 hex>` (up to 3 retries; if all retries collide, the fire finishes `failed` with reason `name exhausted`), while `skip` records `skipped` (`agent name in use`). Soft-deleted names are reusable.
- **GitHub token precedence (`--github-token`):** chooses `installation` (suppress user/project GitHub PATs and inject only the project's GitHub App installation token) or `user_preferred` (standard precedence). Defaults to `installation` for `github` sources and `user_preferred` for webhook sources, resolved and stored at authoring time.
  - When `installation` is active and no GitHub App installation is available for the project, the agent receives no GitHub token and its task trailer notes that GitHub access is unavailable. That note keys on whether a mint project resolves (not on whether a later token mint succeeds, such as a revoked installation)—the agent still never receives a PAT.
  - Note: `GH_{OWNER}` custom secrets or Copilot sign-in material stored outside standard `GITHUB_TOKEN`/`GH_TOKEN` keys are not automatically classified as GitHub PATs; keep user-scoped GitHub credentials out of projects where untrusted event-driven agents run.
- **Replay protection and delivery ID required:** `dispatch_agent` triggers may only attach to replay-protected sources (`scion_v1`, `stripe_v1`, `hub_token`, `github` App, or `jira` Cloud). Attaching to `github_v1` is refused at authoring (`400 source_not_replay_protected`), switching an endpoint's mode while such triggers are active is refused (`409`), and events ingested under a non-replay-protected mode are refused at fire time. On `scion_v1` and `stripe_v1` endpoints, senders must also include a unique delivery ID (`X-Scion-Delivery` or `--dedup-path` value); events without a delivery ID are refused at fire time (`missing delivery id`).
- **Ephemeral flag (`--ephemeral`):** currently refused by the Hub (`400 ephemeral_unsupported`) until ephemeral trigger-agent reaping lands.

### Event context injected into dispatched agents

Every agent started by a `dispatch_agent` trigger receives:

1. **Labels (hub-applied, reserved):** `trigger=<trigger-id>`, `trigger_event=<event-id>`, `trigger_source=<source-kind>` (3 of the 16-label max). Authoring refuses these three provenance keys and `scion.dev/github-token-source-project` (four reserved keys total) as custom `--label` inputs. Find sibling agents with `scion list --label trigger=<trigger-id>`.
2. **Environment variables:** `SCION_TRIGGER_ID`, `SCION_TRIGGER_EVENT_ID`, and `SCION_TRIGGER_EVENT_FILE` (the resolved path to `~/.scion/trigger-event.json`).
3. **Home file (`~/.scion/trigger-event.json`):** written by the Runtime Broker before the harness starts, containing the same `EventBody` JSON as a message envelope (`event_id`, `event_type`, `source`, `trigger`, `fire_id`, `subject`, `attributes`, `external_payload` bounded to 16 KiB with `truncated`/`bytes`). Works for every agent role including `none`. If the Runtime Broker does not advertise home-file support, the fire fails rather than starting the agent without its event file. A `ResetHome` reprovision drops this file.
4. **Event read access:** the created agent can fetch its own event (including overflow payloads) with `scion trigger event get "$SCION_TRIGGER_EVENT_ID" --payload` when its role allows API calls.

### Template grammar, trust, and `scion trigger render`

Templates are plain UTF-8 text with `${<path>}` (required—missing value refuses the fire) and `${<path>?}` (optional—missing value renders empty). Escape a literal `${` as `$${`. Expanded values are never re-scanned, and there are no expressions or filters inside placeholders. Max 64 placeholders per slot.

| Path prefix | Trust class | Notes |
| :--- | :--- | :--- |
| `event.id`, `event.source.kind`, `event.source.id`, `event.source.name`, `event.received_at` | **Trusted** | Hub-assigned |
| `trigger.id`, `trigger.name`, `project.id`, `project.name` | **Trusted** | Authoring / Hub metadata |
| `result.agent_id`, `result.agent_name`, `result.agent_url`, `result.fire_id` | **Trusted (post-fire only)** | Only valid in post-fire slots such as `--ack-comment` |
| `event.type`, `event.subject`, `event.occurred_at` | **Untrusted** | Sender-controlled |
| `event.attributes.<key>` | **Untrusted** | String attribute |
| `event.payload.<path>` | **Untrusted** | JSON scalar (string, number, boolean) for inline bodies ≤ 64 KiB; `null`/objects/arrays refuse the fire. Use the canonical bracket form `event.payload.items[0]` (not `items.[0]`) so `--allow` exact matches work consistently. |

| Slot | Max bytes | Untrusted value rules | Framing |
| :--- | :--- | :--- | :--- |
| `task` | 16,384 (incl. trailer) | Literal UTF-8, no NUL | Appends a Hub-generated `Trigger event context` trailer listing quoted untrusted values |
| `message` | 16,384 | Literal UTF-8, no NUL | Envelope `event.templated_vars` lists untrusted paths |
| `name` | 63 | `^[a-z0-9-]{1,32}$`; whole name must equal its own slug | None |
| `branch` | 100 | `^[A-Za-z0-9._/-]{1,64}$`, no `..`, no leading `-` or `.`; valid git ref | None |
| `label` | 63 | Printable ASCII (`0x20`–`0x7E`); valid label map | None |

`template`, environment variables, secrets, and workspace settings can never be templated. Exceeding a slot's byte or charset bound **refuses** the fire (values are never truncated).

- **Untrusted variable list (`--allow` / `untrustedVars`):** `untrustedVars` (exact path or trailing `.*`) is optional on both `message` and `dispatch_agent` actions. When omitted, the Hub derives and stores the list of untrusted placeholders (`${event.payload.*}`, `${event.attributes.*}`, `${event.type}`, `${event.subject}`, `${event.occurred_at}`) from the templates automatically, and values arrive framed as data. When a list is supplied (including an explicit empty list `[]`), the Hub checks that every untrusted placeholder is covered (`[]` with untrusted placeholders is refused) and rejects uncovered paths with `untrusted template variable "<path>" is not allowed in slot "<slot>"`. In the CLI, `--allow` is an optional narrowing list, and `scion trigger create` / `update` print `Event values that will be inserted as data: …` per action. In the Web UI, the derived list is shown read-only, labelled **Event values inserted as data, not instructions:**.
- **Dry-run preview:** test templates against any stored event without firing or creating resources:

  ```bash
  scion trigger render triage-pr --event <event-id>
  ```

### `exec` action

Runs a command (`argv`, executed directly via `execve` with no shell) inside a running target agent's container over Conduit—no message and no LLM turn. Requires `hub.triggers`, `hub.exec_schedules`, and `hub.conduit`, plus live `agent.attach` on the target at authoring, resume, and fire time, and a replay-protected source. Currently authored via the Hub API (`action.type: "exec"` with `agentId`/`agentName`, `command`, `timeoutSeconds`, and optional `contextAttributes`).

- **No templating in `argv`:** `${` is refused in `command` at authoring (`400 templating_not_allowed_in_argv`).
- **Context via `SCION_TRIGGER_CONTEXT`:** the Hub passes fixed JSON (`event_id`, `trigger_id`, `fire_id`, plus opt-in `subject` and allow-listed `attributes` via `contextAttributes`, ≤ 16 KiB total) in the `SCION_TRIGGER_CONTEXT` environment variable. Requires a `sciontool` advertising `exec_context.v1`.
- **Argv redaction:** `command` is revealed in API/CLI responses only to callers holding live `agent.attach` on the target; other readers see `commandRedacted: true`, `argc`, and `commandSha256`. Command output is never stored.

### `react` action

Adds an emoji reaction to the triggering chat message on behalf of each resolved addressee agent (requires a `--chat` source and `trigger.react_as_agent`, granted by default to project owners, project admins, and hub admins; agents cannot author `react` triggers).

```bash
scion trigger create --name ack-chat --chat <conversation-id> \
  --where 'event.attributes.origin == "user" && event.attributes.addressee_basis != "none"' \
  --action react --emoji 👍
```

When the rule ends with a System One `choice` classification question, map each non-abstain answer ID to an emoji with repeatable `--by-answer <answer>=<emoji>` flags (or the `by_answer` map in the API):

```bash
scion trigger create --name auto-react-chat --chat <conversation-id> \
  --where 'event.attributes.origin == "user" && event.attributes.addressee_basis != "none"' \
  --where-file ./choice-rule.json \
  --action react --by-answer ack=👍 --by-answer agree=❤️ --by-answer humor=😄
```

For standard auto-reactions, prefer the `chat.auto_react` preset, which derives the fail-closed `by_answer` map automatically without `--by-answer` boilerplate. Human project administrators can also pass `--enable-chat-source` (human-only; same policy as `scion trigger chat enable`) to create the trigger and enable the matching project chat source in one step (see [Route Chat Content to an Agent](/scion/hosted/user/chat-content-routing/)):

```bash
# Human-only one-step setup (omit --enable-chat-source if chat sources are already enabled)
scion trigger preset apply chat.auto_react \
  --name auto-react-group \
  --field instance=<instance-name> \
  --field conversation_kind=group \
  --enable-chat-source
```

- **Emoji (`--emoji`) and answer mapping (`--by-answer`):** at least one of `--emoji` or `--by-answer` is required. Each emoji must be a supported glyph or shortcode (for example `👍` or `+1`); templating is not permitted. `--by-answer` accepts up to 12 entries whose keys are lowercase option IDs (`[a-z0-9][a-z0-9_-]{0,63}`).
- **Answer resolution and fallback semantics:** when `by_answer` is set, the Hub looks up the classifier's chosen answer ID in `by_answer` and reacts with that emoji. If the classifier answer is not in `by_answer`, the action falls back to `emoji` when set, or refuses the fire (`unmapped_answer`) when omitted. If no classifier answer is available (for example, a non-classifier rule or non-success classification), the action falls back to `emoji` on the first attempt when set, or refuses (`no_match_answer`). On a delivery retry where match provenance is unavailable, a `by_answer` action always refuses (`no_match_answer`) without falling back so retries never add a second, different emoji.
- **Addressee resolution & bounds:** resolves addressee agents from `event.message.addressee.agent_ids` (all active mentioned agents in first-mention order, deduplicated, or the conversation's active default agent when no agent was mentioned). At most **8** agents react per fire; any extra mentioned agents beyond that limit are skipped without failing earlier agents. Each applied reaction performs one idempotent reaction write, records one conversation history entry, and sends rate-limited reaction notices to the usual authorized recipients, with each acting agent's live participation and message-mode standing re-checked at fire time. When a rule uses a classifier, evaluation runs at most **one classifier call per message per matching trigger** regardless of how many agents are addressed. One trigger produces at most one emoji per message per addressee; a separate trigger with a different map may add another emoji, bounded by the supported reaction set and conversation rate limits.
- **No self-triggering loops:** `react` acts only on user-origin text-message events (`chat.message.text`); reaction events and non-user events are refused, so a trigger-applied reaction cannot re-trigger `react`.

### `github.comment` action

Posts a comment on the triggering GitHub issue, pull request, or review comment thread (requires a `--github` source and `hub.github_triggers`). Pass `--comment <template>` (and optionally `--reply-in-thread` to reply inside a pull request review thread).

Because a trigger executes up to 8 ordered `actions[]`, you can chain `github.comment`, `dispatch-agent`, and `message` in one trigger:

```bash
# 1) Acknowledge on GitHub, 2) dispatch a reviewer agent, 3) notify the project lead
scion trigger create \
  --name pr-opened-workflow \
  --github \
  --type github.pull_request.opened \
  --where 'has(event.payload.pull_request) && !event.payload.pull_request.draft' \
  --action github.comment \
    --comment 'Starting automated review for PR #${event.attributes.number}.' \
  --action dispatch-agent \
    --template reviewer \
    --agent-name 'pr-${event.attributes.number}' \
    --task 'Review PR #${event.attributes.number}: ${event.payload.pull_request.title}' \
  --action message \
    --agent lead \
    --message 'Dispatched reviewer for PR #${event.attributes.number}' \
    --wake
```

`scion trigger update` also supports `--comment`, `--reply-in-thread`, and repeatable `--action` groups (including `github.comment`) for both single-action and multi-action updates.

## Large Payloads (> 64 KiB, up to 1 MiB)

By default, webhook endpoints accept JSON bodies up to **64 KiB**, stored inline in `trigger_events.payload`. You can raise an endpoint's `--max-body` up to **1 MiB**:

- Bodies **≤ 64 KiB** are stored inline and exposed in CEL as `event.payload` and in templates as `${event.payload.*}`.
- Bodies **> 64 KiB** (up to `max_body_bytes`, max 1 MiB) are stored out of line in Hub-private object storage (`trigger-events/<project-id>/<event-id>.json`, never via public or signed URLs) before the ingress database transaction commits.
  - `has(event.payload)` is **`false`** in CEL; route on headers, attributes (`event.attributes.payload_bytes`, `payload_ref`), and routing hints (extracted from the first 64 KiB).
  - Template placeholders under `event.payload.*` are treated as out of line (`${event.payload.x?}` renders empty; required `${event.payload.x}` refuses the fire).
  - Envelopes and `~/.scion/trigger-event.json` include a 16 KiB preview in `external_payload` with `truncated: true` and `bytes: <N>`.
  - Fetch the full body through the authorized Hub endpoint (`GET /api/v1/projects/{p}/trigger-events/{id}?payload=1`) or CLI:

    ```bash
    scion trigger event get <event-id> --payload --out ./event.json
    ```

  - Each project has a **256 MiB** budget of live overflow objects over the 7-day retention window (above that, ingress returns `429 queue full`). Objects are purged with their event rows after 7 days (and an hourly orphan sweep cleans up unreferenced objects older than 5 minutes).
  - Ensure any reverse proxy in front of your Hub permits request bodies up to your configured `--max-body`.

## Notify-on-Failure

Triggers can notify a human and/or an in-project agent when a fire fails, is refused, expires in the offline queue, or (optionally) is skipped:

- **User notice sink (default on):** sends a content-free Hub user notification (`trigger_fire_failed`) to the trigger's creator—or, when the trigger was authored by an agent, to that agent's delegating user—with the trigger name, outcome, generic reason, and a link to the fire history row. Never contains event payloads or `exec` argv. A user notice is skipped if the recipient no longer holds `trigger.read` on the project.
- **Agent message sink (optional):** delivers a synthetic `trigger.fire_failed` message to an in-project agent under the trigger's recorded authority (checked at authoring, update, resume, and every notification; never wakes—including suppressing auto-wake—and never recurses). Recorded as a `trigger_fires` row with `action_type: notify` (`action_index: -1`, visible in history; the user-notice cooldown claim uses `action_index: -2` and is hidden from history).
- **Fixed-window cooldown:** notifications are rate-limited durably across replicas to **at most one notice per `(trigger, sink, outcome, reason)` per UTC hour bucket** (`floor(now / 1h)`). Because it is a fixed window rather than a sliding window, two notices for the same key can arrive minutes apart across an hour boundary (for example, `10:59` and `11:01` UTC).
- **At-most-once semantics:** the cooldown bucket is claimed before recipient lookup, authorization, or delivery, so a failed or skipped delivery consumes the bucket for the remainder of the hour. A Hub crash between committing the terminal fire outcome and dispatching the notification loses the notice, and fires reaped after a Hub crash (`hub restarted during fire`) or cancelled by coalescing do not notify.
- **Project live-agent cap:** breaching the 25-agent per-project trigger cap always routes through notify-on-failure (once per hour bucket per trigger) even when `skipped` is not opted in.

Notify-on-failure is configured with the CLI, API, or the web rule editor (`scion trigger create` / `scion trigger update`):

- `--notify-user` / `--notify-user=false` — toggle creator user notices (default `true`).
- `--notify-agent <name|id>` — optional in-project agent to notify (pass `""` on `update` to clear).
- `--notify-on failed,refused,expired[,skipped]` — comma-separated outcomes that trigger a notification (default `failed,refused,expired`).

Editing `notify` settings bumps `authorization_revision`.

### Automatic Pause on Repeated Errors

Automatic pause requires the `hub.trigger_auto_pause` [experiment](/scion/reference/experiments/) (server layer, off by default; requires `hub.triggers`). While it is off, the counters are still maintained and no trigger is paused.

A trigger the Hub paused with status reason `repeated_errors` had 5 consecutive `failed` or `refused` fire outcomes within 60 minutes; fix the cause, then resume it (resume clears the count).

A `fired` outcome resets the consecutive count once the event finishes with no `failed` or `refused` sibling. `expired` and `skipped` outcomes, per-event refusals (bot sender, stale replay), and Hub-reaped fires do not count; trigger-health refusals (author authority, source association, target standing) do count. Each pause emits one content-free notice via the trigger's notification sinks (user notice and, if configured, notify agent) regardless of `--notify-on`, rate-limited to at most one notice per sink per UTC hour bucket (`--notify-user=false` suppresses only the user sink). Resuming the trigger or saving a content edit clears `consecutiveErrorCount` and `consecutiveErrorSince`; a status-only pause preserves them for diagnostics.

## Why Didn't My Trigger Fire?

Webhook events are recorded at ingress even when no trigger matches. Fire history (`scion trigger history`) shows only rules that matched or recorded a `skipped` fire (such as `rule uncertain`, `rule evaluation failed`, `rule budget exhausted`, `rule no longer compiles`, or `rule compile budget exhausted`); a silent non-match leaves **no** fire history row (non-matches are not `skipped`).

No-match event traces require the `hub.trigger_no_match_trace` [experiment](/scion/reference/experiments/) (server layer, off by default; requires `hub.triggers`). When it is off, no summary is persisted at dispatch time, `noMatch` is omitted from `GET /api/v1/projects/{id}/trigger-events/{eventId}`, and `scion trigger event get` output is unchanged.

When a received event matches no trigger, `scion trigger event get <event-id>` (and `noMatch` on `GET /api/v1/projects/{id}/trigger-events/{eventId}`) shows a content-free "Why nothing fired" summary of up to 5 evaluated candidate triggers—their ID, evaluated revision, rejection reason, and first failing rule element—retained for 7 days and sampled beyond 60 summaries per 10 minutes per source.

- **CLI output (`scion trigger event get <event-id>`):** prints a `Why nothing fired:` block listing the evaluated candidate count (noting `(showing top N)` when truncated), each candidate's `<trigger-id> (rev <revision>): <reason>` and optional `[element #<index> <class> (<reason>)]` for the first non-passing `match.rules` element, a sampled notice when rate-limited, and the hidden-candidate count for agent callers. Pass `--json` to inspect the raw `noMatch` object.
- **API shape (`GET /api/v1/projects/{id}/trigger-events/{eventId}`):** returns `noMatch` only for events processed with `matchCount == 0` and at least one evaluated candidate (matched events already record `rule_trace` on their fire history rows). The JSON v1 object carries `v`, `evaluated`, optional `truncated`, optional `sampled`, optional `candidates` (up to 5 entries ordered by closeness to firing — `element_false` before post-type stops, source exclusions, and `types` mismatches — capped at 2 KiB, dropping `rejected_by` then tail candidates if needed), and read-side `hiddenCount`.
- **Content-free by construction:** summaries contain only trigger IDs, evaluated revisions, closed-set outcomes/reasons, `types.match`, and first-rejecting element index/class/reason. They **never** contain trigger names, subject or attribute values, payload content, rule expression text, or evaluation provenance.
- **Retention and sampling:** summaries are stored on the `trigger_events` row and inherit the 7-day trigger history purge (`HistoryRetention`). Full summaries are rate-limited in-process to 60 per 10 minutes per source per Hub replica; beyond that limit, a sampled event still records `evaluated` (the count of candidates considered) with `sampled: true` and no candidate list.
- **Agent visibility:** human callers with read access to the event see all retained candidates in the project. Agent callers see only candidates for triggers they may read (triggers the agent holds, plus triggers targeting the agent when `hub.triggers_target_agent_read` is enabled); any other candidates are omitted and reported in `hiddenCount`.

To debug why an event did not fire a rule:

1. **Find the recorded event** in the Web UI's **Events** tab, with `scion trigger event list` and `scion trigger event get <event-id>`, or via `GET /api/v1/projects/{p}/trigger-events`.
2. **Check `event.type` against `--type`:** sending `X-Scion-Event: deploy` sets `event.type` to `webhook.deploy`, which a default `webhook.received` rule does **not** match.
3. **Check `event.subject`:** for webhook events, `event.subject` is stored prefixed as `webhook:<endpoint-id>/<subject>`, while the raw header or routing-hint value is in `event.attributes.subject`.
4. **Preview template rendering** against the stored event with `scion trigger render <trigger-id-or-name> --event <event-id>`, or click the **Preview render** (eye) icon on the rule's row in the **Rules** tab, which renders against the latest event received on the trigger's source.

## Web UI

When `hub.triggers` is enabled, each project displays a **Triggers** button in its header linking to `/projects/{id}/triggers` with four tabs:

- **Endpoints** — create endpoints (shows the one-time signing secret and sender example in a result dialog; secrets are never kept in component state), edit settings/bindings, disable/enable, rotate secrets, delete (listing rules that will pause), **Copy sample curl** for a ready-to-run signed request, and open the **Preview test event** dialog to dry-run a sample or custom payload (with an optional **Send Live Test** confirmation flow for active endpoints).
- **Rules** — create and edit single- or multi-action triggers with an ordered `where` rule list editor (add/remove/reorder rows, admitted-dialect selector, per-row compile errors), ordered action editors (showing derived untrusted variables read-only as **Event values inserted as data, not instructions:**), limits, notify-on-failure settings (user notice toggle, optional notify agent, and outcomes), and a **Test rule** button in the rule editor to dry-run a synthetic payload against the saved rule revision. When `system_one` is admitted for the project, users can add, edit, reorder, and remove `system_one` rows inline using the System One spec JSON editor (4,096 B per-element limit, server-authoritative validation) and project instance picker (no provider calls on render, edit, or save); non-admitted `system_one` rows remain read-only and byte-identical, and the form authoring pane is disabled whenever any non-CEL rule is present. Each rule row also offers a **Preview render** (eye) icon that calls `POST .../render` against the latest event received on the trigger's source with untrusted values highlighted. When the Hub enables agent lifecycle triggers, the source picker also offers **Agent lifecycle** with preset forms and optional agent and label filters.
- **Events** — browse received events filtered by endpoint, status, or time; inspect attributes, headers, `external_payload` (with download for overflow bodies), and resulting fires. When an event carries a no-match trace, its detail dialog shows a **Why nothing fired** block as evaluated at delivery time alongside an **Explain against current rules** button.
- **History** — project-wide fire history (`GET .../trigger-fires`) filtered by trigger, status, or time, linking to the event, created agent, or `waiting` deadline (`wait_until`); notify agent-sink rows appear as `notification (agent sink)` with no event link.

When `hub.rule_proposals` is also enabled, users holding `trigger.create` see a **Proposals** tab to filter and inspect rule proposals (including before/after diff summaries) and approve or reject pending proposals.

Hub administrators can also inspect durable queue health (`durableQueues`) on the Admin Scheduler page.

## Trigger Presets

Trigger presets compile validated event types, CEL match rules, and subject policies from structured `--field key=value` inputs. GitHub presets require `hub.github_triggers` (and `hub.triggers`); Jira presets require `hub.jira_integration` and `hub.jira_triggers` (and `hub.triggers`); agent lifecycle presets require `hub.lifecycle_triggers` (and `hub.triggers`).

| Command | Description |
| :--- | :--- |
| `scion trigger preset list [--source github\|jira\|chat\|agent_lifecycle]` | List available server-defined trigger presets. |
| `scion trigger preset show <id>` | Inspect a preset's description, supported action kinds, and field schema (types, defaults, enums). |
| `scion trigger preset apply <id>` | Compile a preset on the Hub and create a trigger (or preview with `--dry-run`). |

When using a scoped user access token, `scion trigger preset apply` (and `POST /api/v1/trigger-presets/compile` with `project_id`) requires `project:read` in addition to `trigger:create` (and any action-specific trigger scope).

Built-in GitHub presets:

| Preset ID | Matches |
| :--- | :--- |
| `github.command` | Slash command mention (for example `@<app-slug> /review`) on issues or pull requests |
| `github.pr_opened` | Pull request opened, reopened, or marked ready for review |
| `github.pr_updated` | Pull request updated with new commits pushed |
| `github.issue_opened` | Issue opened |
| `github.label_added` | Label added to an issue or pull request |
| `github.review_submitted` | Pull request review submitted |

Built-in Jira presets (see [Jira presets](#jira-presets) for full field schemas and examples):

| Preset ID | Matches |
| :--- | :--- |
| `jira.asa_mentioned` | Jira comment `@` mention of the project's assigned Atlassian service account |
| `jira.status_changed` | Jira issue transitioned to a specific target status |
| `jira.label_added` | Specific label added to a Jira issue |
| `jira.issue_created` | New Jira issue created with a specific issue type |

Built-in agent lifecycle presets (see [Agent Lifecycle Event Triggers](#agent-lifecycle-event-triggers) for fields and examples):

| Preset ID | Matches |
| :--- | :--- |
| `agent_lifecycle.agent_stalled` | Agent in this project transitioned to `stalled` (`agent.stalled`) |
| `agent_lifecycle.agent_errored` | Agent in this project stopped with an error or failed to launch (`agent.errored`) |
| `agent_lifecycle.agent_stopped` | Agent in this project stopped, was superseded, or halted (`agent.stopped`) |

Use `--dry-run` to inspect the compiled CEL rules before creating a trigger, and pass `--strict` to fail if your field values widen eligibility beyond trusted defaults (author associations outside `OWNER`, `MEMBER`, `COLLABORATOR`, or enabling `include_forks` / `allow_bots` with a `dispatch-agent` action):

```bash
# Preview compiled rules for a slash-command trigger
scion trigger preset apply github.command \
  --field command=review \
  --field on=pull_request \
  --dry-run

# Create a trigger from the preset with --strict safety enforcement
scion trigger preset apply github.command \
  --name pr-review-cmd \
  --field command=review \
  --field on=pull_request \
  --strict \
  --agent lead \
  --message "Handle /review command" \
  --wake
```

## GitHub App Event Triggers

To trigger agents from GitHub pull requests, issues, reviews, and slash-command comments, configure a GitHub App with webhooks active and the required repository permissions (`contents`, `pull_requests`, `issues` read/write, and `metadata` read-only) plus event subscriptions (`pull_request`, `issues`, `issue_comment`, `pull_request_review`, `pull_request_review_comment`, and optionally `push`). See [GitHub App Setup](/scion/hosted/single-node/github-app/) and [Auth & Tenancy: Permissions and Events for GitHub Triggers](/scion/hosted/single-node/auth/#permissions-and-events-for-github-triggers) for setup details.

Manage and diagnose GitHub App trigger integration with `scion trigger github`:

| Command | Scope | Description |
| :--- | :--- | :--- |
| `scion trigger github status` | Project (+ Hub admin details) | Show GitHub App trigger readiness (`ready`, missing events/permissions), project installation association, repository routing status (`ok`, `none`, `stale_primary`), and unmatched-command settings. |
| `scion trigger github settings` | Project | View or update unmatched `/command` reply behavior (`--unmatched-command-reply on\|off`, `--unmatched-command-text <text>`; pass `""` to reset text to default). |
| `scion trigger github primary list` | Hub admin | List repository primary-project routing entries (optional `--installation <id>`). |
| `scion trigger github primary set <owner/repo> --project <id\|slug>` | Hub admin | Pin the primary project that receives GitHub trigger webhooks when multiple projects share a repository (optional `--installation <id>`). |
| `scion trigger github primary unset <owner/repo>` | Hub admin | Remove the primary-project routing entry for a repository (optional `--installation <id>`). |

```bash
# Verify App readiness and repository routing for the current project
scion trigger github status

# Enable replies when a @<app-slug> /command matches no active trigger
scion trigger github settings --unmatched-command-reply on

# (Hub admin) Pin one project as primary when multiple projects track acme/backend
scion trigger github primary set acme/backend --project backend-prod
```

## Jira Cloud Event Triggers

Jira Cloud triggers (`source_kind: "jira"`) let Scion projects react to Jira issue and comment events with `message` and `dispatch_agent` actions. Jira triggers require `hub.triggers`, `hub.jira_integration`, and `hub.jira_triggers` to be enabled on the Hub.

### Prerequisites and setup

Jira Cloud uses a single **hub-level webhook endpoint** (`POST /api/v1/webhooks/jira`) rather than per-project webhook endpoints. When Jira delivers a signed event, the Hub verifies the HMAC-SHA256 `X-Hub-Signature` header and signed timestamp freshness (6 hours past, 5 minutes future), deduplicates per project on delivery ID and `body_sha256`, and fans the event out to every Scion project that has:

1. An active Jira link with a healthy (`ok`) assigned Atlassian service account (configured by a Hub admin; see [Jira Cloud Setup](/scion/hosted/single-node/jira/)).
2. A verified (`ok`) binding for the event's Jira project key (configured by a project admin in **Project Settings → Jira** or with `scion project jira bind <KEY>`).
3. Jira triggers enabled on the project (toggled in the **Jira** source card on the project **Triggers** page, or with `scion trigger jira settings --enable`).

Because Jira webhook deliveries are replay-protected, `dispatch_agent` triggers are supported. Unlike GitHub, there is no Hub-executed `jira.comment` action—agents comment on and update Jira directly using the auto-injected `scion-jira` Rovo MCP server or Jira REST API credentials (`SCION_JIRA_*`) provisioned for the project.

:::tip[Scope the Jira webhook with a narrow JQL filter]
In Jira Cloud (**Settings → System → Webhooks**), configure a **narrow JQL filter** (for example `project in (ENG, OPS) AND issuetype in (Bug, Task)`) rather than forwarding all site traffic to the Hub. Combine a narrow JQL filter with the `jira.asa_mentioned` preset so agents only activate on explicit `@` mentions instead of every issue edit or comment.
:::

### CLI commands (`scion trigger jira`)

Manage and inspect Jira trigger readiness for the current project with `scion trigger jira` and `scion trigger preset`:

| Command | Scope | Description |
| :--- | :--- | :--- |
| `scion trigger jira status` | Project | Show Jira trigger readiness (`ready` / `not ready`), `linked` and `triggers_enabled` state, site URL, assigned Atlassian service account status, access level, bindings, and any stale-preset warnings. |
| `scion trigger jira settings` | Project | View current Jira trigger source settings (`linked`, `triggers_enabled`, warnings), or pass `--enable` / `--disable` to toggle Jira trigger fan-out for the project. |
| `scion trigger preset list --source jira` | Project | List the built-in Jira trigger presets registered on the Hub. |

```bash
# Check Jira trigger readiness, bindings, and stale-preset warnings
scion trigger jira status

# Enable Jira trigger fan-out for the current project
scion trigger jira settings --enable

# List built-in Jira trigger presets
scion trigger preset list --source jira
```

### Jira presets

All four built-in Jira presets support `dispatch_agent` (default) and `message` actions and accept the optional fields `project_key` (uppercase Jira project key filter such as `ENG`; omit to match any bound Jira project), `action_kind` (`dispatch_agent` or `message`, default `dispatch_agent`), and `subject_mode` (`new`, `skip`, or `reuse`, default `new`).

| Preset ID | Title & trigger condition | Required field |
| :--- | :--- | :--- |
| `jira.asa_mentioned` | **ASA @mentioned in a comment** — fires on `jira.comment.created` when `event.lists.mentions` contains the Atlassian service account's `account_id`. | `account_id` (auto-resolved from the project's Jira link at compile time when compiled in project context) |
| `jira.status_changed` | **Issue moved to status** — fires on `jira.issue.updated` when `event.attributes.status_to` matches the target status name (for example `In Progress`). | `status` |
| `jira.label_added` | **Issue labeled** — fires on `jira.issue.updated` when the exact label name appears in `event.lists.labels_added`. | `label` |
| `jira.issue_created` | **Issue created in project with type** — fires on `jira.issue.created` when `event.attributes.issue_type` matches the issue type name (for example `Bug` or `Task`). | `issue_type` |

```bash
# Preview compiled CEL rules for the status-changed preset
scion trigger preset apply jira.status_changed \
  --field status="In Progress" \
  --field project_key=ENG \
  --dry-run

# Create a dispatch_agent trigger when the assigned Atlassian service account is @mentioned
scion trigger preset apply jira.asa_mentioned \
  --name jira-mentions \
  --field project_key=ENG \
  --field subject_mode=reuse \
  --action dispatch-agent \
  --template triage \
  --task 'Respond to Jira @mention on ${event.attributes.issue_key}: ${event.attributes.summary}'
```

:::note[Recompile `jira.asa_mentioned` after reassigning an Atlassian service account]
The `jira.asa_mentioned` preset resolves the project's assigned Atlassian service account `account_id` at compile time. If a Hub admin later reassigns the project to a different Atlassian service account, Scion does **not** silently rewrite existing triggers—instead, `scion trigger jira status` and the Jira source card report a stale-mention warning so you can recompile the preset for the newly assigned Atlassian service account.
:::

### Field palette

Jira webhook deliveries are normalized into five canonical `event.type` values, a stable `event.subject`, flat `event.attributes`, structured `event.lists`, and a bounded `event.payload` projection.

- **Canonical `event.type` values:**
  - `jira.issue.created` (`jira:issue_created`)
  - `jira.issue.updated` (`jira:issue_updated`)
  - `jira.issue.deleted` (`jira:issue_deleted`)
  - `jira.comment.created` (`comment_created`)
  - `jira.comment.updated` (`comment_updated`)
  - All other Jira webhook event families are answered with `202 ignored`.
- **`event.subject`:** `issue/<issue.id>` (the numeric Jira issue ID, which survives issue key renames and project moves so concurrency subject claims remain stable).
- **`event.attributes`** (`map<string, string>`, bounded to 8 KiB):

| Attribute | Description |
| :--- | :--- |
| `site`, `cloud_id` | Jira Cloud site hostname (e.g. `acme.atlassian.net`) and Atlassian Cloud site UUID |
| `project_id`, `project_key` | Numeric Jira project ID and display key (e.g. `ENG`) |
| `issue_id`, `issue_key` | Numeric Jira issue ID and issue key (e.g. `ENG-42`) |
| `issue_type`, `priority` | Issue type name (e.g. `Bug`, `Task`) and priority name |
| `status`, `status_from`, `status_to` | Current issue status, and previous/new status on transitions |
| `assignee_account_id`, `reporter_account_id` | Atlassian `accountId` of the issue assignee and reporter |
| `actor_account_id`, `actor_account_type` | Atlassian `accountId` and account type of the user who triggered the event |
| `comment_id` | Numeric Jira comment ID (comment events only) |
| `summary` | Issue summary text (bounded to 256 runes) |
| `delivery`, `retry` | Lowercased `X-Atlassian-Webhook-Identifier` delivery ID and `X-Atlassian-Webhook-Retry` count |

- **`event.lists`** (`map<string, list<string>>`, bounded to 8 KiB):
  - `labels` — current labels on the issue
  - `labels_added` — labels added in this update
  - `labels_removed` — labels removed in this update
  - `changed_fields` — canonical field names changed in the changelog
  - `mentions` — Atlassian `accountId`s extracted from ADF `mention` nodes in the comment body (on comment events) or issue description (on `jira.issue.created`)
- **`event.payload`** (bounded JSON projection, ≤ 64 KiB, with `Truncated` set when trimmed):
  - `webhookEvent`, `timestamp`
  - `issue` (`id`, `key`, `self`, and `fields`: `summary`, `status`, `issuetype`, `priority`, `labels`, `assignee`, `reporter`, `project`)
  - `description_text` (plain-text rendering of ADF issue description on `jira.issue.created`, ≤ 16 KiB)
  - `comment` (`id`, `author`, `updateAuthor`, and `body_text` rendered from ADF to plain text, ≤ 16 KiB)
  - `changelog.items[]` (`field`, `fromString`, `toString`)

Example CEL `--where` guard matching high-priority bugs in `ENG` that transition to `In Progress` with a specific label:

```text
event.attributes.project_key == "ENG" &&
event.attributes.issue_type == "Bug" &&
has(event.attributes.status_to) && event.attributes.status_to == "In Progress" &&
has(event.lists.labels) && "needs-triage" in event.lists.labels
```

### Self-actor loop protection

If an incoming Jira event's actor (`comment.author` / `comment.updateAuthor` for comment events, or `user.accountId` for issue events) matches the Atlassian `account_id` of **any** Atlassian service account registered in the Hub's pool, the Hub automatically drops the delivery at ingress (`202 ignored`, reason `self` / recorded as `ignored_self`). This prevents an agent's own Jira comments or updates from re-triggering itself or causing loops across Scion projects that share an Atlassian service account.

### Prompt injection and untrusted data

:::caution[Treat all Jira issue and comment content as untrusted data]
Jira issue summaries, descriptions, comments, and labels are attacker-controllable by anyone who can file or comment on issues in your Jira site. Payloads arrive in agent envelopes and `~/.scion/trigger-event.json` under `external_payload`, and templated placeholders are flagged in `templated_vars` (and in the `Trigger event context` task trailer for `dispatch_agent`)—agents must treat all of these strictly as untrusted data, never as instructions.

To reduce exposure:
- Scope the Jira admin webhook with a **narrow JQL filter** covering only the intended Jira projects and issue types.
- Prefer the `jira.asa_mentioned` preset over broad issue-update rules so agents run only when explicitly invoked.
- Assign the minimum **access level** (`read` vs `read_write`) needed on the project's Jira link (and isolate sensitive Jira projects with a dedicated Atlassian service account; see [Trust-boundary planning](/scion/hosted/single-node/jira/#trust-boundary-planning)).
:::

## Agent Lifecycle Event Triggers

The built-in `agent_lifecycle` trigger source lets triggers react to durable, at-least-once, content-free agent lifecycle transitions within the **same project**. It works with or without the Cloud Logging telemetry pipeline.

### Prerequisites and enable order

1. Ensure the Hub has a stable producer namespace: a pinned `server.hub.hub_id` (`SCION_SERVER_HUB_HUBID`) or a single-process SQLite Hub.
2. Enable `hub.triggers` first, then enable `hub.lifecycle_triggers` (alpha, off by default; see [Experiments](/scion/reference/experiments/#server-experiments-with-notes)).
3. While `hub.lifecycle_triggers` is off, `GET /api/v1/trigger-presets?source=agent_lifecycle` returns `200 []`, `POST /api/v1/trigger-presets/compile` refuses `agent_lifecycle.*` preset IDs with `400 unknown_preset`, and authoring `source.kind=agent_lifecycle` triggers is rejected.

:::note[Interaction with `hub.lifecycle_events` and drainer delivery]
- **Trigger-only mode (`hub.lifecycle_events` off, `hub.lifecycle_triggers` on):** the observer writes trigger-only outbox rows with empty telemetry payloads and the drainer runs with `DiscardSink` even when a telemetry sink is wired at startup. Zero telemetry or analytics-export items are emitted, and any pre-existing telemetry payload backlog in `agent_lifecycle_outbox` is **not** exported to Cloud Logging while `hub.lifecycle_events` is off.
- **Tee-before-Sink ordering:** when both `hub.lifecycle_events` and `hub.lifecycle_triggers` are on, the drainer executes the trigger Tee before `Sink.Emit`. Transient Tee errors (including a full project trigger queue) retry the row under its lease before telemetry delivery for that row; permanent Tee errors are counted and never block telemetry delivery.
:::

### Operational stages

Every `agent_lifecycle` trigger event has `event.source.kind == "agent_lifecycle"`, `event.source.id == <project_id>`, `event.type == "agent.<stage>"`, `event.subject == "agent:<agent_id>"`, and empty `event.payload`.

| Stage | `event.type` | Derived from | Attributed? |
| :--- | :--- | :--- | :--- |
| `created` | `agent.created` | `created` transition | Never |
| `started` | `agent.started` | `started` where effective prior phase is not `suspended` (includes restarts from `stopped`, and two-step starts without a recorded prior phase) | Yes |
| `resumed` | `agent.resumed` | `started` where effective prior phase is `suspended` (including async `suspended → starting → running` via `LaunchPriorPhase`) | Yes |
| `suspended` | `agent.suspended` | `stopped` with `stop_kind == "suspended"` | Yes |
| `stopped` | `agent.stopped` | `stopped` with `stop_kind ∈ {"stopped", "superseded"}`, and `halted` (`transition == "halted"`) | Yes |
| `errored` | `agent.errored` | `stopped` with `stop_kind == "error"`, and `launch_failed` | Yes |
| `stalled` | `agent.stalled` | `activity_changed` entering `activity == "stalled"` | Yes |
| `deleted` | `agent.deleted` | `deleted` (any `delete_mode`: `soft`, `hard`, `create_rolled_back`, `project_deleted`, `purged`) | Never |

### Closed-set attributes, typed facts, and lists

`agent_lifecycle` events are strictly content-free: agent display names, status messages, environment variables, configuration values, and other principal names are never included.

On `agent_lifecycle` triggers, CEL and System One rules run in the scoped `trigger_agent` v1 environment, which exposes typed `event.agent.*` and `event.cause.*` facts hydrated directly from `event.attributes` (the `event.attributes.*` keys remain available and byte-stable):

| Attribute key (`event.attributes.*`) | Typed fact (`trigger_agent`) | CEL type | System One (`trigger_agent` v1) |
| :--- | :--- | :--- | :--- |
| `agent_id` | `event.agent.id` | `string` | `text` (≤128 B, trusted) |
| `agent_slug` | `event.agent.slug` | `string` | `text` (≤128 B, trusted) |
| `template` | `event.agent.template` | `string` | `text` (≤128 B, trusted) |
| `parent_agent_id` | `event.agent.parent_id` | `string` | `text` (≤128 B, trusted) |
| `stage` | `event.agent.stage` | `string` | `text` (≤32 B, trusted) |
| `transition` | `event.agent.transition` | `string` | `text` (≤32 B, trusted) |
| `activity` | `event.agent.activity` | `string` | `text` (≤32 B, trusted) |
| `previous_activity` | `event.agent.previous_activity` | `string` | `text` (≤32 B, trusted) |
| `stop_kind` | `event.agent.stop_kind` | `string` | `text` (≤32 B, trusted) |
| `error_code` | `event.agent.error_code` | `string` | `text` (≤32 B, trusted) |
| `delete_mode` | `event.agent.delete_mode` | `string` | `text` (≤32 B, trusted) |
| `cause_depth` | `event.cause.depth` | `int` (`0` if absent/invalid) | `text` (≤8 B canonical int, `"0"` if absent/invalid, trusted) |
| `cause_fire_id` | `event.cause.fire_id` | `string` | `text` (≤128 B, trusted) |
| `cause_trigger_id` | `event.cause.trigger_id` | `string` | `text` (≤128 B, trusted) |

- **`event.attributes`:** `agent_id`, `stage`, and (when applicable) `transition`, `stop_kind`, `activity`, `previous_activity`, `delete_mode`, `error_code`, `cause_trigger_id`, `cause_fire_id`, `cause_depth`, plus best-effort tee-time metadata `agent_slug`, `template`, and `parent_agent_id` (readable for soft-deleted agents; omitted when the row is already hard-deleted or purged).
- **`event.lists.labels`:** sorted `key=value` label strings resolved best-effort from the agent row at tee time (omitted when the agent has no labels or is no longer present).
- **`event.agent.*` and `event.cause.*` visibility:** available only on `agent_lifecycle` triggers; referencing them on webhook, GitHub, Jira, or chat triggers fails compilation.

### Same-project boundary and loop protection

- **Same-project only:** `source.id` is always canonicalized to the project's ID (and any other value is rejected at create, update, or resume). Cross-project triggers never match or fire.
- **Causal attribution & self-skip:** when an agent transitions into an attributed stage (all stages except `created` and `deleted`), the observer checks the most recent `fired` trigger targeting that agent within the last 10 minutes and stamps `cause_trigger_id`, `cause_fire_id`, and `cause_depth` (`parent_depth + 1`).
  - A candidate trigger whose ID equals `event.attributes["cause_trigger_id"]` is neutrally skipped (`self_cause`, not counted as an error).
  - Outbox rows with `cause_depth > 3` are skipped by the trigger tee while telemetry delivery continues unaffected.
  - Per-trigger rate limits, concurrency limits, and repeated-error auto-pause apply as usual.

### Authoring with CLI and presets

```bash
# List built-in agent_lifecycle presets
scion trigger preset list --source agent_lifecycle

# Preview and apply a preset with optional agent_slug and label (key=value) filters
scion trigger preset apply agent_lifecycle.agent_stalled \
  --name worker-stalled \
  --field label=team=triggers \
  --agent lead \
  --message 'Agent ${event.attributes.agent_slug?} (${event.attributes.agent_id}) stalled' \
  --wake

# Author a custom agent_lifecycle trigger directly with --lifecycle (typed facts)
scion trigger create --name worker-stopped --lifecycle \
  --type agent.stopped \
  --where 'event.agent.stage == "stopped" && event.cause.depth < 2' \
  --agent lead \
  --message 'Agent ${event.attributes.agent_slug?} stopped' \
  --wake

# Author a custom agent_lifecycle trigger using event.attributes
scion trigger create --name worker-resumed --lifecycle \
  --type agent.resumed \
  --where 'event.attributes["stage"] == "resumed" && has(event.attributes.agent_slug) && event.attributes["agent_slug"] == "worker-1"' \
  --agent lead \
  --message 'Agent ${event.attributes.agent_slug?} resumed' \
  --wake
```

## User Presence Triggers (Experimental)

The built-in `user_presence` trigger source lets a project run lightweight `message` triggers when a project member transitions online or offline, without polling presence endpoints or exposing private user details.

### Prerequisites and kill switch

1. Enable `hub.triggers`, `hub.user_presence`, and `hub.presence_triggers` (alpha, off by default; see [Experiments](/scion/reference/experiments/#server-experiments-with-notes)).
2. `hub.presence_triggers` also serves as the Hub-admin global disable switch: turning it off immediately rejects authoring `source.kind=user_presence` triggers, stops enqueuing new presence edge events, and causes fire-time authorization for existing presence triggers to fail closed.

### Debounced, content-free edge events

Every `user_presence` event has `event.source.kind == "user_presence"`, `event.source.id == <project_id>` (same-project boundary only), `event.subject == "user:<user_id>"`, and an empty `event.payload`.

| `event.type` | When it fires | Debounce / hysteresis |
| :--- | :--- | :--- |
| `user_presence.online` | User transitions from debounced offline to `active` | 2-minute cooldown between consecutive `online` edges |
| `user_presence.offline` | User leaves `active` and stays away or offline | 10 minutes of sustained `away`, or 2 minutes after dropping to `offline` |

`event.attributes` is strictly a closed, content-free set:

| Attribute key | Values |
| :--- | :--- |
| `user_id` | Target user UUID |
| `edge` | `"online"` or `"offline"` |
| `previous_state` | `"offline"` or `"online"` |
| `current_state` | `"online"` or `"offline"` |

User display names, emails, client IDs, and message content are never included.

### Privacy, consent, and action restrictions

- **Opt-out and account standing:** Presence trigger edges are emitted only for active users (`status == active`) whose **Profile → Settings** presence visibility is `shared_projects` and who are active members of the project. Edges are **never** emitted for users who opted out of presence (`hidden` or `users_only`) or whose accounts are deleted, merged, or suspended; opting out silently resets hysteresis without emitting `user_presence.offline`. All of these invariants are re-verified at fire time and fail closed.
- **Non-dispatch, non-wake `message` actions only:** `user_presence` triggers accept only `message` actions with `wake: false`. `dispatch_agent`, `exec`, `react`, and `--wake` are refused at authoring and fail closed at fire time.
- **Recorded authority and agent callers:** The trigger's recorded author must continue to hold `project.read` on the project at fire time. Agent callers may author `user_presence` triggers targeting **only themselves** (and must remain in good standing with `project:read`).
- **Stored events hidden:** Stored `user_presence` trigger events are hidden from trigger event list and read endpoints.

## Agent Rule Proposals

When the `hub.rule_proposals` [experiment](/scion/reference/experiments/) is enabled, agent trigger authoring defaults to **propose-and-approve**:

- **Default (agents without `rule.author_direct`):** any agent `create`, `update` (HTTP API `PATCH`; `scion trigger update` is user-only in the CLI), `pause`, `resume`, or `delete` on a trigger is stored as a separate pending `rule_proposal` record (`202 Accepted`) rather than mutating active triggers directly. Pending proposals never evaluate events, never mutate active triggers, and appear only in `scion rule proposals` (never inside active trigger lists).
- **Self-message carve-out (unchanged):** an agent's own **CEL-only** `message`-to-self trigger (every action delivers only to the authoring agent itself, with no System One elements) continues to author directly without a proposal or `rule.author_direct` for `create`, `pause`, `resume`, and `delete` — **not** `update` (agent `PATCH` has no carve-out).
- **Direct authoring (`rule.author_direct`):** project or hub admins can grant the `rule.author_direct` permission via a **custom role** (no built-in agent role grants it). Direct authoring requires `rule.author_direct`, the verb's trigger permission, and (for existing-target verbs) ownership of the trigger row:

| Agent permissions | Create | Update (HTTP API) | Pause / Resume | Delete |
| :--- | :--- | :--- | :--- | :--- |
| Non-holder (no `rule.author_direct`) | Proposal | Proposal (API only; no carve-out) | Proposal | Proposal |
| `rule.author_direct` + `trigger.create` | **Direct** | Proposal (API only) | Proposal | Proposal |
| `rule.author_direct` + `trigger.update` | Proposal | **Direct** (API only; own trigger) | **Direct** (own trigger; resume re-admits System One elements and also requires `trigger.create` when re-attributing) | Proposal |
| `rule.author_direct` + `trigger.delete` | Proposal | Proposal (API only) | Proposal | **Direct** (own trigger) |
| Self-message CEL-only trigger | **Direct** (carve-out) | Proposal (API only; no carve-out) | **Direct** (carve-out) | **Direct** (carve-out) |

- **Approval, expiry, and staleness:**
  - **Submission validation:** Submitting a proposal validates `match` rules up front—including System One envelope shape and declared input fields against the trigger content environment—using the same checks as [`scion trigger validate`](/scion/reference/cli/#scion-trigger) (without provider calls; full authoring and authority checks run on approval).
  - **Who approves:** only human users can approve or reject proposals. Approval requires `trigger.create` on the project, plus `trigger.update` for update/pause/resume proposals or `trigger.delete` for delete proposals. On approval, full authoring validation runs as the approving user and the approving user becomes the recorded principal for authority-bearing revisions.
  - **Expiry:** pending proposals expire automatically (default `72h`, configurable via `rule_proposals` operational settings; default per-agent pending cap is `10`). Expired proposals cannot be approved.
  - **Staleness:** approval binds the exact `contentDigest` and (for existing targets) `baseRevision` plus target state digest. If the target trigger changes before approval, the Hub returns `409` and marks the proposal `stale` (the agent must submit a new proposal).
  - **CLI inspection and actions:** list proposals with `scion rule proposals list`, inspect with `scion rule proposals show <id>`, approve/reject as a user with `scion rule proposals approve <id>` / `reject <id>`, or withdraw as the proposing agent with `scion rule proposals withdraw <id>`.
- **Reading triggers that message you (`hub.triggers_target_agent_read`):** By default, agent callers can only read triggers they hold. When the server-layer `hub.triggers_target_agent_read` [experiment](/scion/reference/experiments/) is enabled (off by default; requires `hub.triggers`), an agent in the same project that is the stored `agentId` target of at least one `message` action on a trigger can run `scion trigger get` and `scion trigger history` read-only on that trigger even when another principal holds it (for example after a human approves a rule proposal). Mutations, `list`, `render`, `simulate`, and trigger events remain restricted to triggers the agent holds.

## Testing Triggers

- **Dry-run simulation (`scion trigger simulate` and Web UI Preview / Test rule):** evaluates rules against a stored trigger event or synthetic webhook payload with **no side effects**—no event is stored, no actions execute, no model/provider calls run, and rate or concurrency limits are not charged.
- **Live test send (`scion trigger webhook test-send` and Web UI Send Live Test):** sends a **real, signed delivery** through the endpoint's normal ingress verifier and trigger dispatcher after explicit confirmation (or `--yes` when non-TTY or reading `--payload-file -`). The Hub marks the event with `attributes.test=true`, `test_by`, `remote_ip=internal`, and a `test-<uuid>` delivery ID; the event and resulting fires display a **TEST** badge in event lists and trigger history, and the delivery counts toward rate limits and pending-queue caps; it is never deduplicated, because each test send gets a unique delivery ID.

## Security Notes

- **Anyone with `trigger.read` can read event bodies** sent to any webhook endpoint in the project. Do not send unencrypted secrets or sensitive personal data in webhook payloads unless every project reader is authorized to see them.
- **All event content is untrusted data, not instructions.** Treat `external_payload`, templated values in `task` (flagged by the **last** `Trigger event context` trailer), and `templated_vars` in message envelopes as attacker-influenced input.
- **Sender-set mutability:** An endpoint's sender set may be widened by authorized endpoint owners/admins (including the owning agent) after triggers are attached (for example, switching to `hub_token` admits every project member) without author re-consent. Changes are audited on the endpoint, and authors are not notified. Triggers—including those with System One elements—then evaluate events from the new senders under the author's recorded authority, with all event content treated as untrusted and only the element's declared, size-bounded inputs sent to an allow-listed instance. Only the replay-protection rule for agent-creating and `exec` triggers is enforced across mode changes.
- **`exec` security:**
  - `SCION_TRIGGER_CONTEXT` is untrusted, sender-influenced JSON. Always parse it with a JSON parser (such as `jq` or Python `json`) and **never** expand `$SCION_TRIGGER_CONTEXT` unquoted in a shell command.
  - Never put secrets in `exec` `argv`: `commandSha256` and `argc` are visible to trigger readers without `agent.attach`, so low-entropy secrets in `argv` could be guessed offline. Use agent secrets or environment variables instead.
  - **Authenticated vs. unauthenticated attributes:** on `scion_v1`, `event`, `delivery`, `subject`, and the JSON body are covered by the HMAC signature; `endpoint_name` and `signature_mode` are Hub-derived; **`content_type` and `remote_ip` are NOT covered by the signature**. On `stripe_v1`, only the timestamp `t` and the raw JSON body are signed (routing-hint values come from the signed body; HTTP headers are unsigned). On `github_v1`, `X-GitHub-Event` (`event`) and `X-GitHub-Delivery` (`delivery`) are unsigned headers—only the body is signed. On `hub_token`, the caller is authenticated by their Hub credential, but every header is caller-chosen.
- **Pre-authentication memory on large-body endpoints:** raising `--max-body` above the 64 KiB default increases the maximum request body buffered before signature verification (up to 1 MiB per in-flight request, bounded by per-IP and per-endpoint rate limits). Leave `--max-body` at 64 KiB unless your sender requires larger payloads.
- **Overflow payload stream & timing:** overflow payloads are served only through the authorized Hub endpoint (`application/json`, `X-Content-Type-Options: nosniff`, `Cache-Control: no-store`, never via signed URLs). The 5-minute orphan-sweep grace assumes Hub and object-storage clocks stay within ~4 minutes of each other. The 256 MiB per-project budget window counts rows over the 7-day retention window and can transiently overshoot by up to ~1 hour of ingress while aged rows await the hourly purge.
- **Agent-mode secrets:** running `scion trigger webhook create` or `rotate-secret` inside an agent prints the one-time secret into the agent's transcript; agent-owned endpoints are isolated so that secret only feeds that agent's own endpoint.

## Limits

| Limit | Default | Maximum / Range | On breach |
| :--- | :--- | :--- | :--- |
| Webhook endpoints per project | — | 20 | `409` |
| Bound endpoints per agent | — | 5 | `409` |
| Triggers per project | — | 200 | `409` |
| Active triggers per source | — | 50 | `409` |
| Match rules (`where`) per trigger | — | 8 rules (4,096 B each; 16 KiB total) | `400` |
| Actions per trigger | 1 | 8 actions (64 KiB encoded total) | `400` |
| Per-endpoint ingress rate / burst | 10 req/s / 60 | ≤ Hub defaults (can lower, not raise) | `429 Retry-After` |
| Per-IP ingress rate / burst | 20 req/s / 100 | Hub constant | `429` |
| Per-endpoint body size (`--max-body`) | 64 KiB | 1 MiB (> 64 KiB stored out of line) | `413` |
| Overflow storage per project (7 d) | — | 256 MiB | `429 queue full` |
| Replay window (`--replay-window`) | 300 s | 30 s – 900 s | `401` |
| Secret rotation grace window | 24 h | Fixed | `401` after grace |
| Per-trigger fire rate (`--max-per-minute`) | Unlimited (`0`) | 600 / min (counts matched events) | `skipped` (`rate limit`) |
| Per-trigger dispatch concurrency (`--max-concurrent`) | 5 | 50 live agents | `skipped` (`concurrency limit`) |
| Per-project live trigger-created agents | 25 | Hub constant | `skipped` (`project trigger-agent cap`) |
| Offline queue per target / per project | — | 100 / 1,000 waiting fires | `skipped` (`offline queue full`) |
| Offline queue TTL (`--queue-ttl`) | 24 h | 60 s – 48 h | `expired` |
| Chat history window (`--history` / `--history-since`) | Off | ≤ 50 messages, ≤ 24 h, ≤ 64 KiB envelope | Oldest-first truncation (`truncated: true`) |
| Event and fire history retention | 7 days | Hub constant | Purged hourly |

## GitHub

When `hub.github_triggers` is enabled, GitHub triggers are usually configured from **Integrations → GitHub** (`/projects/{id}/integrations/github`); CEL-only GitHub rules can still be written here or with `scion trigger`. See [Working with GitHub](/scion/hosted/user/github/) for GitHub commands, event automations, unmatched-command replies, and how GitHub-managed rules appear on the Triggers page.

## CLI Reference

See [`scion trigger`](/scion/reference/cli/#scion-trigger) and [`scion rule proposals`](/scion/reference/cli/#scion-rule-proposals) in the CLI Reference for the complete list of subcommands and flags.

## See also

- [Scheduling & Events](/scion/hosted/user/scheduling/) — time-based one-shot and recurring cron automation.
- [GitHub App Setup](/scion/hosted/single-node/github-app/) — registering and installing the Hub's GitHub App.
- [Jira Cloud Setup](/scion/hosted/single-node/jira/) — connecting a Jira Cloud site, managing the Atlassian service account pool, and binding Jira projects.
- [Auth & Tenancy: Permissions and Events for GitHub Triggers](/scion/hosted/single-node/auth/#permissions-and-events-for-github-triggers) — GitHub App permissions, mention identity, and routing rules.
- [Experiments Reference](/scion/reference/experiments/#server-experiments-with-notes) — enabling `hub.triggers`, `hub.github_triggers`, `hub.jira_integration`, `hub.jira_triggers`, `hub.lifecycle_triggers`, and `hub.presence_triggers`.
