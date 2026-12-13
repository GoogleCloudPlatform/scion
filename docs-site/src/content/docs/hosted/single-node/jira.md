---
title: Jira Cloud Setup
description: Connect a Jira Cloud site to your Scion Hub, manage the Atlassian service account pool, assign projects, and plan trust boundaries.
---

**What you will learn**: How to enable the Jira Cloud integration experiment, connect a Jira Cloud site, rotate webhook secrets, register Atlassian service accounts (ASAs) and Rovo MCP API keys, assign ASAs and bind Jira projects with access proof, plan trust boundaries, and troubleshoot health-sweep states.

:::note[Applies to any hosted tier]
The Jira Cloud integration is a Hub feature. It works the same way on a single-node or HA Hub, and on a workstation server that can reach Atlassian Cloud. The current release supports **one Jira Cloud site per Hub** (Jira Cloud only; Jira Data Center / Server is not supported).
:::

## Overview

With the Jira Cloud integration configured, a Hub admin connects a single Jira Cloud site and maintains a **pool of Atlassian service accounts (ASAs)**. Hub admins assign one pool ASA and an access level (`read` or `read_write`) to each Jira-linked Scion project, and project admins bind specific Jira Cloud projects after the Hub proves the assigned ASA can see them:

- **Hub-managed credentials**: OAuth 2.0 `client_credentials` secrets (`client_secret`) stay on the Hub as internal secrets and never leave it. The Hub mints short-lived (60-minute) bearer tokens narrowed to each project's access level.
- **Rovo MCP support (optional)**: each pool ASA can hold optional Rovo MCP API keys (`mcp_api_key` for `read_write` projects and `mcp_read_api_key` for `read` projects).
- **Access-proved project bindings**: binding a Jira project key requires a live proof (`GET /rest/api/3/project/{key}`) using the assigned ASA, and a periodic 6-hour health sweep re-checks every ASA and current-site binding.
- **Terminology**: Scion uses **Atlassian service account (ASA)** in all UI, CLI, and docs to distinguish Atlassian org service accounts from GCP service accounts.

### Prerequisites

- A running Hub (see [Hub Setup](/scion/hosted/single-node/hub-server/)) and a Hub admin account holding `hub.jira.read` and `hub.jira.update`.
- Every mutating Jira route (`/api/v1/jira`, `/api/v1/jira/webhook-secret/rotate`, `/api/v1/jira/service-accounts*`, and project assign/bind/unbind/verify routes) requires an **interactive session** and refuses user access tokens with `403`.
- Atlassian organization admin permissions to create Atlassian service accounts, OAuth 2.0 credentials, and (optionally) API keys, and to enable Rovo MCP API-token authentication.
- Jira site admin permissions to grant ASAs Jira project roles and register a Jira admin webhook.
- A public HTTPS URL for the Hub (`server.hub.public_url`) if you plan to receive Jira webhooks.

## Step 1: Enable the experiment

The Jira Cloud integration is gated by the **`hub.jira_integration`** [experiment](/scion/reference/experiments/) (server and web layers, alpha, off by default).

While `hub.jira_integration` is off:

- All `/api/v1/jira*` and `/api/v1/projects/{id}/jira*` API routes answer `404`.
- The **Admin → Integrations → Jira** tab and the **Project → Integrations → Jira** card are hidden.
- The periodic Jira health sweep is a no-op.

Enable `hub.jira_integration` in **Admin → Experiments** (or seed it in deployment configuration; see [Experiments](/scion/reference/experiments/#seeding-overrides-at-startup)). No Hub restart is required.

## Step 2: Configure the Jira Cloud site and webhook

Configure the Hub's Jira Cloud site in **Admin → Integrations → Jira** (`/admin/integrations/jira`, **Jira Site** section), via the CLI (`scion hub jira set`), or via `PUT /api/v1/jira`.

The non-secret site fields live in the `jira` Layer-1 operational settings section (`server.jira.*`; see [Admin Settings Model](/scion/reference/admin-settings/)). No field in `server.jira` requires a Hub restart.

| Field (`server.jira.*`) | Default | Notes |
| :--- | :--- | :--- |
| `site_url` | *(empty)* | Required to connect a site. Must be HTTPS and match a single-label `*.atlassian.net` subdomain (no userinfo, explicit port, path, query, or fragment). |
| `cloud_id` | *(auto-resolved)* | Atlassian Cloud UUID. Automatically resolved from `{site_url}/_edge/tenant_info` on save unless explicitly overridden. |
| `webhooks_enabled` | `false` | Master switch for Jira webhook handling. |
| `mcp_enabled` | `false` | Hub-wide switch for `scion-jira` Rovo MCP server injection. |
| `mcp_url` | `https://mcp.atlassian.com/v2/mcp` | HTTPS URL for the Atlassian Rovo MCP server. |
| `api_base_url` | `https://api.atlassian.com` | HTTPS base URL for Atlassian REST API calls. |
| `auth_url` | `https://auth.atlassian.com` | HTTPS base URL for Atlassian OAuth token minting. |

### Option A: Web UI

1. Sign in as a Hub admin and open **Admin → Integrations → Jira** (`/admin/integrations/jira`).
2. In the **Jira Site** section, enter your **Site URL** (for example `https://acme.atlassian.net`). Leave **Cloud ID** blank to resolve it automatically from `{site_url}/_edge/tenant_info`, or enter a UUID override.
3. Toggle **Webhooks** and **MCP** as needed, and optionally set **MCP URL**.
4. Click **Save**. The Hub validates the URL, resolves `cloud_id`, and reports `cloud_id_resolved` readiness immediately.

### Option B: CLI

```bash
scion hub jira set \
  --site-url https://acme.atlassian.net \
  --webhooks \
  --mcp

scion hub jira show
```

`scion hub jira set` accepts `--site-url`, `--cloud-id`, `--mcp-url`, `--webhooks`/`--no-webhooks`, `--mcp`/`--no-mcp`, and `--force`. Only flags you pass are modified.

### Option C: API

- `GET /api/v1/jira` (`hub.jira.read`) returns the effective site config, `configured`, `webhook_secret_set`, `previous_secret_expires_at`, `webhook_url`, and `readiness` (`cloud_id_resolved`, plus delivery fields when webhook ingress is enabled). Secrets are never returned.
- `PUT /api/v1/jira[?force=true]` (`hub.jira.update`, session-only) updates any supplied fields and resolves `cloud_id` when `site_url` changes or `cloud_id` is empty.
- `DELETE /api/v1/jira[?force=true]` (`hub.jira.update`, session-only) disconnects the site (`site_url`, `cloud_id`, `webhooks_enabled`, and `mcp_enabled` are cleared).

Changing `site_url` or `cloud_id`, or disconnecting the site while Scion projects hold Jira links, returns `409 jira_site_has_links` unless you pass `?force=true` (`--force` in the CLI). See [Site change and A→B→A behavior](#site-change-and-aba-behavior) before forcing a site change.

### Webhook URL and secret rotation

The Hub exposes one hub-level webhook URL for the connected Jira site:

```text
https://<server.hub.public_url>/api/v1/webhooks/jira
```

The exact URL is shown in **Admin → Integrations → Jira → Webhook** and returned in `webhook_url` by `GET /api/v1/jira` and `scion hub jira show`.

Unlike GitHub Apps, **the Hub generates the Jira webhook signing secret**:

1. Click **Rotate Webhook Secret** in **Admin → Integrations → Jira → Webhook**, run `scion hub jira rotate-webhook-secret`, or call `POST /api/v1/jira/webhook-secret/rotate`.
2. Copy the generated secret immediately. It is a 256-bit random value stored as the Hub-scoped internal secret `JIRA_WEBHOOK_SECRET` and is returned **once** (`Cache-Control: no-store`; the CLI prints it to stdout only).
3. In Jira Cloud (**Settings → System → Webhooks**), create or update the admin webhook with the Hub's webhook URL, paste the generated secret, and configure a narrow JQL filter covering only the Jira projects you want to deliver.

**Zero-downtime rotation (24-hour grace period):** when you rotate an existing webhook secret, the Hub preserves the previous secret in `JIRA_WEBHOOK_SECRET_PREVIOUS` for **24 hours** and reports `previous_secret_expires_at` on `GET /api/v1/jira` and in the rotate response. Update the secret in Jira's webhook settings before that window expires. Because Jira's webhook form cannot display a saved secret, losing the value means rotating again.

## Step 3: Set up the Atlassian service account (ASA) pool

Atlassian allows **5 free Atlassian service accounts per organization** (or up to 250 with Atlassian Guard Standard). Because Scion pools ASAs at the Hub level, this quota caps the number of **distinct trust boundaries**, not the number of linked Scion projects.

### Create the ASA and credentials in Atlassian

1. In Atlassian Administration, create an Atlassian service account (for example `scion-eng-agents`) and grant it Jira project roles **only** in the Jira projects that belong to its trust boundary (see [Trust-boundary planning](#trust-boundary-planning)).
2. Create an OAuth 2.0 `client_credentials` credential for the ASA with the minimum scopes needed:
   - **Read-only ASA**: `read:jira-work`, `read:jira-user`
   - **Read-write ASA**: `read:jira-work`, `write:jira-work`, `read:jira-user` (do **not** grant admin scopes)
3. *(Optional, for Rovo MCP)* Create API keys for the ASA:
   - A read-write API key (`mcp_api_key`) for Scion projects assigned `read_write`.
   - A separate read-only API key (`mcp_read_api_key`) for Scion projects assigned `read`.
4. *(Optional, for Rovo MCP)* In **Atlassian Administration → Rovo → Rovo MCP server**, enable **Authentication via API token**. Without this setting, the Hub's non-blocking MCP probe fails with `401` (`mcp_api_token_auth_disabled`).

### Access levels and the Rovo MCP read-key note

When a Hub admin assigns a pool ASA to a Scion project, they choose an `access_level`:

| Access level | OAuth token scope requested at mint | Rovo MCP key used |
| :--- | :--- | :--- |
| `read` | Narrowed to `read:jira-work read:jira-user` | `mcp_read_api_key` |
| `read_write` | Unscoped (receives all scopes granted to the ASA's OAuth credential; requires `write:jira-work` in `granted_scopes`, else `422 access_level_not_allowed`) | `mcp_api_key` |

:::caution[Read-only projects need a dedicated `mcp_read_api_key`]
Atlassian API keys cannot be narrowed at request time. A Scion project assigned `access_level=read` does **not** fall back to the ASA's `mcp_api_key`. If `mcp_read_api_key` is not set on the ASA, `mcp_available` is `false` and Rovo MCP is omitted for that project.
:::

### Register, verify, rotate, and remove pool ASAs

The Jira site must be configured with a resolved `cloud_id` before registering an ASA or rotating its OAuth credentials (otherwise the Hub returns `422 jira_site_not_configured`).

Register an ASA in **Admin → Integrations → Jira → Atlassian Service Accounts**, via `POST /api/v1/jira/service-accounts`, or via the CLI:

```bash
scion hub jira service-account add eng-agents \
  --client-id "<oauth-client-id>" \
  --client-secret-file /path/to/client_secret \
  --mcp-api-key-file /path/to/mcp_rw_key \
  --mcp-read-api-key-file /path/to/mcp_ro_key
```

The CLI reads secrets exclusively from files or stdin (`-`, at most one flag per command), never as direct flag values, so secrets stay out of shell history. One trailing newline is trimmed from each file.

During registration (and on OAuth credential updates), the Hub:

1. Mints an unscoped token from `{auth_url}/oauth/token` and records `granted_scopes` (rejects with `422 asa_auth_failed` on auth failure).
2. Calls `GET {api_base_url}/ex/jira/{cloud_id}/rest/api/3/myself` to record the ASA's `account_id` and `display_name` (rejects with `409 asa_account_id_conflict` if that Atlassian account is already in the pool).
3. Runs a non-blocking Rovo MCP `initialize` probe for each supplied MCP key and records `mcp_ok` / error code.
4. Stores secrets as Hub-scoped internal secrets under `jira.asa.<id>.client_secret`, `jira.asa.<id>.mcp_api_key`, and `jira.asa.<id>.mcp_read_api_key`. Generic secret APIs reject writes under the reserved `jira.asa.` prefix (and its GCP Secret Manager sanitized `jira-asa-` form), while ordinary user/project secrets such as `jira-api-token` or `JIRA_API_TOKEN` remain allowed.

**Rotating credentials and MCP keys:**

```bash
# Rotate the read-write Rovo MCP API key (and/or read-only key or OAuth secret)
scion hub jira service-account update eng-agents \
  --mcp-api-key-file /path/to/new_mcp_rw_key

# Remove an optional MCP key
scion hub jira service-account update eng-agents --clear-mcp-read-api-key

# Re-verify an ASA on demand
scion hub jira service-account verify eng-agents
```

- Updating OAuth credentials verifies that the new credentials resolve to the **same** Atlassian `account_id`; switching to a different Atlassian account returns `409 asa_account_id_mismatch` (register a new ASA instead).
- `PUT /api/v1/jira/service-accounts/{id}` requires the `updated` timestamp for optimistic concurrency (`409 version_conflict` on stale writes); the CLI fetches and sends it automatically.
- Key age (`mcp_key_set_at`, `mcp_read_key_set_at`) is displayed in the Admin UI. Rotating a key on a shared ASA affects every assigned Scion project at its agents' next start.

**Removing an ASA:**

```bash
scion hub jira service-account remove eng-agents
```

`DELETE /api/v1/jira/service-accounts/{id}` returns `409 asa_in_use` while any Scion project is assigned to the ASA. Pass `--force` (`?force=true`) to delete the referencing project links, their bindings, the ASA row, and all `jira.asa.<id>.*` secrets.

## Step 4: Assign projects, bind Jira keys, and verify

### Assign an ASA to a Scion project (Hub admin)

Only Hub admins (`hub.jira.update`, interactive session) can assign or unassign a pool ASA on a Scion project:

- **Web UI**: **Admin → Integrations → Jira → Linked Projects**, or the inline assign control on **Project → Integrations → Jira**.
- **CLI**:
  ```bash
  scion hub jira assign <project> --service-account eng-agents --access read-write
  scion hub jira links
  scion hub jira unassign <project>
  ```
  `--access` defaults to `read` and accepts `read` or `read-write` (`read_write`).
- **API**: `PUT /api/v1/projects/{id}/jira` (`{"service_account_id": "<uuid>", "access_level": "read"|"read_write"}`), `DELETE /api/v1/projects/{id}/jira`, and `GET /api/v1/jira/links`.

When reassigning an already-linked project to a different ASA while a site is configured, the Hub immediately re-proves all current-site bindings with the new ASA. Passing rows are stamped with the new ASA; failing rows record `last_error_code` and keep their prior ASA stamp (deriving `reproof_required`).

### Bind Jira projects with access proof (Project admin or Hub admin)

Once a Scion project has an assigned ASA, a project admin (`project.update`, interactive session) or Hub admin (`hub.jira.update`, interactive session) binds one or more Jira Cloud project keys. Agent identities are refused on all binding mutations.

- **Web UI**: **Project → Integrations → Jira → Jira Project Bindings**.
- **CLI**:
  ```bash
  scion project jira bind ENG
  scion project jira unbind ENG
  ```
  If multiple bindings share the same key across sites (after a site change), pass `--jira-project-id <numeric-id>` or the numeric ID directly to `unbind`.
- **API**: `POST /api/v1/projects/{id}/jira/bindings` (`{"jira_project_key": "ENG"}`) and `DELETE /api/v1/projects/{id}/jira/bindings/{jira_project_id}`.

**How access proof works and why it matters:**

1. On bind, the Hub mints a `read`-scoped token from the project's assigned ASA and calls `GET /ex/jira/{cloud_id}/rest/api/3/project/{key}`.
2. On HTTP `200`, the Hub records the stable numeric `jira_project_id`, display `jira_project_key`, `cloud_id`, and `verified_service_account_id`.
3. On HTTP `403` or `404`, the Hub rejects the bind with `422 jira_project_not_visible`. Grant the assigned ASA a Jira project role in that Jira project and retry.

Because webhooks arrive at a single hub-level endpoint covering the whole Jira site, **access proof is the security boundary that prevents unauthorized event delivery**: a project admin cannot bind a Jira project their assigned ASA cannot read just to receive its webhook payloads.

### Verify and check status

- **Re-prove bindings on demand**: click **Verify** in **Project → Integrations → Jira**, run `scion project jira verify`, or call `POST /api/v1/projects/{id}/jira/verify`. This re-proves every current-site binding with the assigned ASA (it does not re-verify the ASA itself; use `scion hub jira service-account verify <name>` for that).
- **Check project status**: open **Project → Integrations → Jira**, run `scion project jira status` (or `scion project jira`), or call `GET /api/v1/projects/{id}/jira`. This read-only view is also available in agent mode (`project.jira`, `project.jira.status`) and returns the assigned ASA's name, display name, and account ID (never `client_id` or secrets), `access_level`, `mcp_available`, peer projects sharing the ASA (`shared_with`), derived link/binding status, and `effective_ready`.

## Trust-boundary planning

:::danger[The trust boundary is the Atlassian service account, not the Scion project]
Atlassian OAuth scopes restrict **actions** (`read` vs `read_write`), not **which Jira projects** a token or Rovo MCP API key can reach. Any token minted for an ASA—and any Rovo MCP API key belonging to that ASA—can access **every** Jira project that ASA is permitted to see on the Jira site.
:::

Plan your ASA pool around these rules:

- **Shared-ASA blast radius**: all Scion projects assigned to the same pool ASA share one trust boundary. Every project sharing that ASA can bind any Jira project the ASA can see, and agents in any of those Scion projects receive credentials that reach all of those Jira projects.
- **Isolate sensitive Scion projects with a dedicated ASA**: if a Scion project handles restricted Jira projects (for example security, HR, or incident response), create a separate ASA in Atlassian, grant it roles **only** in those restricted Jira projects, register it in the Hub pool, and assign it exclusively to that Scion project.
- **Audit open "any logged-in user" Jira projects**: Jira projects whose permission scheme grants browse/read access to "any logged-in user" (or broad default groups) are visible to **every** ASA on the Jira site, even if you never explicitly granted the ASA a role in that project. Access proof only proves that a bound Jira project is visible—not that other Jira projects are hidden. Review permission schemes in Jira if you need strict isolation.
- **Visibility in Scion**: Scion surfaces shared ASAs in two places—**Project → Integrations → Jira** (and `scion project jira status`) lists the other Scion projects sharing the same ASA (`shared_with`, filtered to projects the caller can read plus a count of hidden peers), and **Admin → Integrations → Jira → Atlassian Service Accounts** lists every ASA's assigned projects.

## Operational notes and troubleshooting

### `server-config` is a second write path for `server.jira`

Because `jira` is a Layer-1 operational settings section, Hub admins can also read and write `server.jira.*` through `PUT /api/v1/admin/server-config` (see [Admin Settings Model](/scion/reference/admin-settings/)). This write path works **even while `hub.jira_integration` is off**, which allows pre-configuring or seeding non-secret Jira site settings before enabling the experiment. Secret keys (`webhook_secret`, `client_secret`, `mcp_api_key`, `mcp_read_api_key`) are stripped and rejected by `server-config`.

### Recovering an invalid file-mode `api_base_url` or `auth_url`

When the Hub runs in file mode (without DB-backed operational settings), `server.jira` is persisted in `settings.yaml`. Neither the Admin UI nor `scion hub jira set` exposes `api_base_url` or `auth_url`, yet `PUT /api/v1/jira` validates every field in the effective configuration before saving. If `settings.yaml` contains an invalid `api_base_url` or `auth_url`, saves from the UI or `scion hub jira set` fail with `422` naming the offending field. Recover by either:

- editing `server.jira.api_base_url` / `server.jira.auth_url` directly in `settings.yaml`, or
- calling `PUT /api/v1/jira` directly with a valid HTTPS URL (or `""` to reset to the default).

### Operations while the Jira site is disconnected

When no Jira site with a resolved `cloud_id` is configured (before initial setup or after `DELETE /api/v1/jira?force=true`):

- **Allowed without live proof**: assigning or reassigning an ASA (`PUT /api/v1/projects/{id}/jira` / `scion hub jira assign`) **succeeds** without re-proving bindings. Existing bindings keep their prior `cloud_id` and `verified_service_account_id` stamps, so they derive `site_mismatch` while disconnected and `reproof_required` if the original site is later reconnected. Unbinding (`DELETE .../bindings/{id}`) and unassigning (`DELETE /api/v1/projects/{id}/jira`) also succeed.
- **Refused with `422 jira_site_not_configured`**: operations that require live calls to the Jira site—registering an ASA (`POST /api/v1/jira/service-accounts`), updating an ASA's OAuth credentials (`PUT /api/v1/jira/service-accounts/{id}`), verifying an ASA (`POST .../verify`), binding a Jira project (`POST .../bindings`), and verifying project bindings (`POST .../verify`).

### Health sweep and derived binding states

The Hub runs a periodic **Jira health sweep every 6 hours** (coordinated as a cluster singleton across HA replicas under `LockJiraHealthCheck`, where other replicas skip if a sweep is already running) and paces all outbound Atlassian API calls at **≤ 2 req/s** (500 ms minimum spacing, zero burst) to stay within Jira Cloud rate limits. The sweep is a no-op while `hub.jira_integration` is off.

In addition to the 6-hour schedule, connecting or changing the Jira Cloud site via `PUT /api/v1/jira` or `PUT /api/v1/admin/server-config` (when the site has a resolved `cloud_id`) triggers an asynchronous, coalesced **prompt health sweep**. If another sweep already holds `LockJiraHealthCheck`, the prompt trigger retries lock acquisition with bounded exponential backoff (up to 30 minutes, canceled cleanly on shutdown) and then sweeps the current persisted site configuration rather than dropping the trigger.

On each run, the sweep:

1. For each pool ASA, mints a token, calls `GET /rest/api/3/myself`, checks that the returned `accountId` still matches the registered ASA, and refreshes `granted_scopes` and `display_name`.
2. For each **current-site** binding on every project link assigned to that ASA, calls `GET /rest/api/3/project/{id}` and refreshes `jira_project_key` if the project was renamed in Jira.
3. **Never deletes bindings automatically** and skips old-site bindings untouched so their derived `site_mismatch` status stands.
4. **Reconciles orphaned hub-internal secrets**: removes hub-scoped internal `jira.asa.<uuid>.{client_secret,mcp_api_key,mcp_read_api_key}` secrets left behind by crashed registrations or failed post-delete sweeps once they are at least **10 minutes** old and have no matching ASA row (leaving `JIRA_WEBHOOK_SECRET`, non-internal secrets, and non-UUID keys untouched).

#### ASA status and error codes

| State / error code | Meaning | How to fix |
| :--- | :--- | :--- |
| `ok` | OAuth `client_credentials` mint and `GET /rest/api/3/myself` succeeded with matching `accountId`. | No action needed. |
| `auth_failed` (`asa_auth_failed`) | Atlassian rejected the OAuth credentials (`401`/`403` or `invalid_client`/`unauthorized_client`/`access_denied`/`invalid_grant`), or the hub-internal `client_secret` is missing. | Rotate the OAuth credentials (`scion hub jira service-account update`) or re-register the ASA. |
| `auth_failed` (`account_id_mismatch`) | `GET /rest/api/3/myself` returned a different Atlassian `accountId` than the registered ASA. | Register a new pool ASA instead of re-pointing credentials to a different Atlassian account. |
| `invalid_scope` | Recorded in `last_error_code` without failing the whole ASA when Atlassian rejects a requested OAuth scope. | Check and update the OAuth credential scopes in Atlassian Administration, then re-verify. |
| `atlassian_upstream_error`, `atlassian_timeout`, `atlassian_network_error` | Transient Atlassian or network errors. Logged without marking healthy ASAs or bindings failed. | Retry on demand once Atlassian recovers, or wait for the next sweep. |
| `mcp_api_token_auth_disabled` / `mcp_forbidden` | Rovo MCP `initialize` probe returned `401` or `403` during registration/verify. | For `401`, enable **Authentication via API token** in **Atlassian Administration → Rovo → Rovo MCP server**. For `403`, check the API key's scopes and org policy. |

#### Derived binding states

Per-binding state is **derived at read time** (never stored). The first matching rule wins:

| Priority | Derived binding state | Condition | How to fix |
| :--- | :--- | :--- | :--- |
| 1 | `site_mismatch` | `binding.cloud_id` does not match the current persisted `cloud_id`, or no site is configured. | Re-bind the Jira project key on the current site (`scion project jira bind <KEY>`), or unbind it. If the new site's numeric project ID collides with a different old-site key, the Hub returns `409 previous_site_binding_conflict`—unbind the old row first, then bind the new key. |
| 2 | `reproof_required` | `binding.verified_service_account_id` does not match the link's current `service_account_id` (the ASA changed since the last successful proof). | Ensure the current ASA has a Jira role in the project, then run **Verify** (`scion project jira verify`) or re-bind, or unbind the project. |
| 3 | `proof_failed` | `last_error_code` is set (for example `jira_project_not_visible` when `GET /rest/api/3/project/{id}` returns `403` or `404`). | Restore the ASA's Jira project role and run **Verify**, or wait for the next 6-hour sweep; or unbind. |
| 4 | `ok` | Proved on the current site with the current ASA and no recorded error. Renamed Jira project keys are refreshed automatically by the health sweep. | No action needed. |

The **link status** is also derived: `no_bindings` when there are no bindings, `ok` when at least one binding is `ok`, or the most severe binding state (`site_mismatch` > `reproof_required` > `proof_failed`) otherwise. Only `ok` bindings count as active for delivery and readiness (`effective_ready` requires a configured site with resolved `cloud_id`, an ASA in state `ok`, and either no bindings or at least one `ok` binding).

### Site change and A→B→A behavior

Forcing a site change from site A to site B (`PUT /api/v1/jira?force=true` or `DELETE /api/v1/jira?force=true`) persists only the new site configuration and **writes nothing to project links or bindings**:

- While on site B (or disconnected), bindings stamped with site A derive `site_mismatch`. Both `Verify` and the health sweep skip those rows without clearing their proof stamps or errors.
- If you re-bind a key on site B that happens to have the same numeric `jira_project_id` and the same key, the row is updated in place (`200`, `updated: true`). If the numeric ID matches a **different** key, the Hub refuses with `409 previous_site_binding_conflict` so the old binding is not silently overwritten.
- If you switch **back from site B to site A**:
  - Untouched bindings whose `verified_service_account_id` still matches the project's current ASA immediately return to derived `ok` (or retain their previous `proof_failed` state and `last_error_code` if they had already failed on site A), and the Hub automatically triggers an asynchronous **prompt health sweep** so those bindings are re-proved against site A right away rather than waiting up to 6 hours.
  - Bindings on a project that was **reassigned to a different ASA** while on site B (or while disconnected) derive **`reproof_required`** (never `ok`) until re-proved with the current ASA.

### Atlassian host restrictions for `auth_url`, `mcp_url`, and `api_base_url`

All Jira endpoint URLs must use HTTPS with no userinfo, and `site_url` must match a single-label `*.atlassian.net` host. In addition, the Hub restricts `auth_url`, `mcp_url`, and `api_base_url` to HTTPS Atlassian domains (`atlassian.com`, `*.atlassian.com`, `atlassian.net`, and `*.atlassian.net`) at both the API write layer (`PUT /api/v1/jira`, returning `400 validation_error`) and the outbound client layer (`jira_invalid_config`), and refuses redirects to non-HTTPS or non-Atlassian hosts (or more than 3 redirects).

For local testing or staging against mock Atlassian servers, operators can set the **operator-only** override in `settings.yaml`:

```yaml
server:
  jira:
    allow_non_atlassian_endpoints: true
```

`server.jira.allow_non_atlassian_endpoints` defaults to `false`. It is stripped from DB operational settings and **cannot** be set or changed via the Admin UI, CLI, `PUT /api/v1/jira`, or `PUT /api/v1/admin/server-config`.

## See also

- [GitHub App Setup](/scion/hosted/single-node/github-app/): Hub-level GitHub App setup and rotation.
- [Experiments](/scion/reference/experiments/): enabling `hub.jira_integration` and seeding experiment overrides.
- [Admin Settings Model](/scion/reference/admin-settings/): Layer-1 operational settings (`server.jira`) and `server-config`.
- [Server Configuration Reference](/scion/reference/server-config/): `server.hub.public_url` and Hub settings.
- [Secrets & Environment](/scion/hosted/user/secrets/): how Hub-scoped internal secrets differ from user and project secrets.
