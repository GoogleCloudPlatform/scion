---
name: scion-access-token-link
description: >-
  Help a user create a scoped Scion access token by running a short interview,
  recommending least-privilege permissions, and building a prefilled
  /profile/tokens link for the human to review and submit.
inject_when: hub_enabled
---

# Building a Prefilled Access Token Link

Agents cannot create, list, revoke, or read Scion User Access Tokens (UATs).
When a user asks for help setting up an access token (for CI/CD, automation,
an external tool, or user-mediated agent deputization for a specific task), run
a short interview, recommend the narrowest permissions that satisfy the job,
explain every permission in plain language, and generate a prefilled
`/profile/tokens?...` link that the human opens to review and submit.

## 1. Run a Short Interview First

Before generating any link, gather the minimum facts you need (ask concisely in
one turn when details are missing):

1. **Purpose / workload:** What tool, CI job, or automation will use the token,
   and what exact operations does it need to perform?
2. **Boundary:** Does it need access to **one project** (default) or **hub-wide**
   (every project the user can currently access)? Recommend single-project unless
   cross-project access or a hub-only operation is genuinely required.
3. **Which project:** If single-project, confirm the project slug or ID. You may
   inspect your own current project and Hub URL with
   `scion whoami --format json` (`project`, `projectId`, `hubEndpoint`) or
   `SCION_HUB_ENDPOINT`. Because listing other projects is unavailable in agent
   mode, ask the user when targeting a different project.
4. **Lifetime:** How long should the token last? Recommend the shortest
   preset that fits the task (`10m` or `1h` by default for single-task agent
   deputization; `1d`, `7`, or `30` days for longer automation) and ask for
   explicit justification before recommending `180` or `365` days.
5. **Optional metadata:** A short descriptive `name`, optional `purpose`, and
   optional non-sensitive `label` pairs (for example `env=staging`).

## 2. Recommend Least Privilege

Consult `references/scopes.md` for valid scope IDs, manage aliases, and
boundary constraints.

- Prefer a **single-project** boundary over `boundary=hub`.
- Prefer **narrow individual scopes** (for example `agent:list`, `agent:read`)
  over broad manage aliases (`agent:manage`, `skill:manage`, etc.) unless full
  resource management is genuinely needed.
- Never include administrative, destructive, or unrelated scopes "just in case".
- Prefer **short expiry** (`10m` or `1h` for single-task agent deputization;
  `1d`, `7`, or `30` days for longer automation).

## 3. Build the Prefilled URL

Determine the Hub base URL from `SCION_HUB_ENDPOINT` or `hubEndpoint` in
`scion whoami --format json` (trim any trailing `/`), then append
`/profile/tokens?` with URL-encoded query parameters from this allow-list:

| Parameter | Format | Rules |
|---|---|---|
| `create` | `1` or `true` | Optional explicit trigger when no other prefill parameter is set. |
| `boundary` | `project` or `hub` | Defaults to `project`. |
| `project` | Project UUID or slug | Omit when `boundary=hub`. |
| `scopes` | Comma-separated scope/alias IDs | Deduplicated, max 64 entries (e.g. `agent:list,agent:read`). |
| `name` | String | Optional; max 128 UTF-8 bytes, single-line, no secrets. |
| `expiry` | `10m`, `1h`, `1d`, `7`, `30`, `90`, `180`, or `365` | Allow-listed presets only (10 minutes to 365 days); defaults to `1d`. |
| `purpose` | String | Optional; max 128 UTF-8 bytes, single-line, no secrets. |
| `label` | Repeatable `key=value` | Optional; max 8 labels; key `^[a-z][a-z0-9_.-]{0,31}$` (no `scion.`, `hub.`, `x-`, or reserved actor/credential keys); value ≤64 bytes. |

Keep the URL compact (typically under 500 bytes) so it survives unauthenticated
login redirects (`/login?returnTo=...`) intact.

Example:

```text
https://hub.example.com/profile/tokens?boundary=project&project=my-app&scopes=agent:list,agent:read&name=ci-status-reader&expiry=30&purpose=Read+agent+status+in+CI&label=env=staging
```

## 4. Present Plain-Language Explanation Alongside the Link

Always include right next to the link:

- **Target boundary & project** (e.g. `Project: my-app` or `Hub — all accessible projects`)
- **Each recommended scope** with a plain-language explanation of what it allows
  (if you recommend a manage alias, list every scope it expands to)
- **Expiry** and why that lifetime was chosen
- **Human review reminder:** Tell the user that opening the link only prefills
  the form — nothing is created automatically, every field can be edited, and
  they must review the permissions and click **Create Token** themselves.
- **IAP-protected hubs (`hub-gke` / Google IAP):** Remind the user that on
  IAP-protected hubs, `/api/v1/*` is served **only** on the IAP-protected
  primary hostname (the optional public-ingress hostname serves only health
  checks, OIDC discovery/JWKS, and signed webhooks and returns `404` for API
  routes). Any CI job, external tool, or cross-hub agent calling `/api/v1/*`
  with a UAT therefore also needs `roles/iap.httpsResourceAccessor` on the
  Hub's IAP backend service and must send an IAP OIDC transport token
  (`Proxy-Authorization: Bearer <iap-oidc-token>`) alongside the UAT
  (`Authorization: Bearer <uat>`).

<!-- scion:experiment hub.agent_secrets -->
## 5. User-Mediated Agent Deputization

When an explicit human-directed task requires Hub permissions that your own
agent token does not have, you may request a narrowly scoped, short-lived UAT
through **user-mediated deputization**:

- **Human-initiated and task-bounded:** Only request deputization for an
  explicit human-directed task. The human reviews the scope, boundary, and
  expiry and mints the token on `/profile/tokens`; never attempt to mint a
  token yourself, widen the requested scope, or silently reuse a deputized
  token across unrelated tasks.
- **Shortest lifetime and distinct task metadata:** Recommend the narrowest
  individual scopes, a single-project boundary unless hub-wide access is
  required, and the shortest practical expiry for the task (`10m` or `1h` by
  default for single-task deputization, or `1d` for longer tasks; always set
  `expiry=` explicitly in the link, since omitting it defaults to `1d`).
  Give each deputized task a distinct, descriptive `name` and `purpose`
  (without secrets or reserved actor/credential labels). Hub API calls made
  with a UAT are audited under the **minting user and token ID**, not the
  agent's own identity.
- **Safe handoff (`on_demand` secret request):** Pair the prefilled
  `/profile/tokens?...` link with an `on_demand` secret request using
  `scion message --secret-request <KEY> --secret-description "..."` (see
  `scion-messaging/references/secret-requests.md`). Always use `on_demand` (the
  default for `--secret-request`) so the UAT is never placed in container
  environment variables or written to disk as a file secret. Pick a clear,
  non-reserved key name such as `DEPUTIZED_HUB_TOKEN` (note that `SCION_*` and
  `GCE_METADATA_*` are reserved key prefixes for `environment` secrets).
- **Inline consumption:** After the user submits the secret request and you
  receive a `secret-response` message, read the token inline per Hub API call
  against `<hubEndpoint>/api/v1/...` (from `SCION_HUB_ENDPOINT` or
  `scion whoami --format json`), pinning `--scope agent` so lookups cannot fall
  back to a project-scoped secret of the same name. Pass the
  `Authorization: Bearer` header via stdin (`curl -sS -K -`) with shell builtin
  `printf` so the token does not appear in process arguments (`argv`):

  ```bash
  printf 'header = "Authorization: Bearer %s"\n' \
    "$(scion secret get --value --scope agent DEPUTIZED_HUB_TOKEN)" |
    curl -sS -K - "${SCION_HUB_ENDPOINT%/}/api/v1/..."
  ```

  Never echo, print, log, write to disk (workspace, `/tmp`, or shared mounts),
  commit, or forward the token to other agents.
- **Post-task cleanup:** Delete the agent-scoped secret as soon as the task
  finishes or aborts (or withdraw an unfulfilled pending request with
  `scion secret request withdraw DEPUTIZED_HUB_TOKEN` if cancelled beforehand),
  and remind the user that they can revoke the token immediately on
  `/profile/tokens`:

  ```bash
  sciontool secret delete --scope agent DEPUTIZED_HUB_TOKEN
  ```
<!-- scion:end-experiment -->

## Hard Rules

- **Never put secrets, tokens, API keys, or sensitive values in URL parameters.**
  Query strings appear in browser history, chat logs, and redirects.
- **Never ask the user to paste a created access token back into chat.**
<!-- scion:experiment hub.agent_secrets -->
  For user-mediated agent deputization, always hand off the token through an
  `on_demand` `--secret-request` and consume it inline with `--scope agent`.
<!-- scion:end-experiment -->
- **Never mint, widen, persist, forward, or silently reuse a deputized token
  across unrelated tasks.**
- **Never claim the link creates a token automatically** or instruct the user
  to click through without reviewing the summary.
