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
or an external tool), run a short interview, recommend the narrowest
permissions that satisfy the job, explain every permission in plain language,
and generate a prefilled `/profile/tokens?...` link that the human opens to
review and submit.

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
   practical preset (`7` or `30` days by default) and ask for explicit
   justification before recommending `180` or `365` days.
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
- Prefer **short expiry** (`7` or `30` days).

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
| `expiry` | `7`, `30`, `90`, `180`, or `365` | Preset days only; defaults to `90`. |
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

## Hard Rules

- **Never put secrets, tokens, API keys, or sensitive values in URL parameters.**
  Query strings appear in browser history, chat logs, and redirects.
- **Never ask the user to paste a created access token back into chat**, and
  never use a user-minted token to escalate your own agent permissions.
- **Never claim the link creates a token automatically** or instruct the user
  to click through without reviewing the summary.
