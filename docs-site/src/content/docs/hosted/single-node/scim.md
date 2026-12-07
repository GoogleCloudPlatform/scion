---
title: SCIM Provisioning
description: Configure RFC 7643/7644 SCIM 2.0 user and group provisioning on your Scion Hub, manage SCIM bearer tokens, connect Microsoft Entra ID, Okta, or Google Cloud Identity, and understand local guardrails.
---

**What you will learn**: How to enable the SCIM 2.0 provisioning experiment, configure Hub SCIM settings, mint and rotate SCIM bearer tokens with zero downtime, connect Microsoft Entra ID, Okta, or Google Cloud Identity, understand non-amplification and local guardrails, and troubleshoot SCIM status codes and audit events.

:::note[Applies to any hosted tier]
SCIM 2.0 provisioning is a Hub feature that works the same way on a single-node or HA Hub. The current release supports **one identity provider per Hub** (single-tenant SCIM) and operates as an all-or-nothing opt-in while enabled.
:::

## Overview and security model

With SCIM 2.0 enabled, your identity provider (IdP) automates user and group lifecycle management against the Hub's RFC 7643 / RFC 7644 `/scim/v2/*` surface:

- **Protocol surface**:
  - **Discovery**: `GET /scim/v2/ServiceProviderConfig`, `GET /scim/v2/ResourceTypes` (`/{id}`), and `GET /scim/v2/Schemas` (`/{id}`). The Hub advertises `patch` and `filter` (`maxResults: 200`, default page size `50`) with `oauthbearertoken` authentication; `bulk`, `changePassword`, `sort`, and `etag` are not supported.
  - **Users**: `GET` and `POST /scim/v2/Users`, and `GET`, `PUT`, `PATCH`, and `DELETE /scim/v2/Users/{id}`.
  - **Groups**: `GET` and `POST /scim/v2/Groups`, and `GET`, `PUT`, `PATCH`, and `DELETE /scim/v2/Groups/{id}`.
- **Isolated credential boundary**: `UnifiedAuthMiddleware` intercepts `/scim/v2` and `/scim/v2/*` before every other authentication arm and never falls through. Only Hub-issued SCIM bearer tokens (`scion_scim_*`, stored as SHA-256 hashes) are accepted on `/scim/v2/*`; session cookies, user JWTs, User Access Tokens (`scion_pat_*`), agent tokens, broker HMAC signatures, federation tokens, and proxy-auth headers are rejected. Conversely, `scion_scim_*` tokens cannot authenticate to any non-SCIM `/api/v1/*` route.
- **Strict non-amplification**:
  - SCIM provisions human users with the Hub's non-privileged default role (`member` or `viewer` per `server.auth.default_user_role`) and **never** grants `admin`, `super-admin`, or any system-scope role binding.
  - Reserved or privileged addresses (`server.hub.admin_emails`, transport identities, reserved test identities, and synthetic federated emails) are refused on SCIM user creation (`403`).
  - SCIM cannot change a privileged user's email (`403`), cannot delete a privileged user (`403`), cannot deactivate or delete the last active super-admin or last active access-constraint administrator (`409 mutability`), and **cannot reactivate a suspended privileged user** (`403`; reactivating a privileged account always requires an interactive super-admin).
  - SCIM group endpoints ignore built-in `hub-members` and `project:*` groups and refuse (`403`) any write to a group (or descendant of a group) that carries a system-scope role binding or an Access Constraint.
- **Hardened offboarding**:
  - Deactivating a user (`active: false` via `PUT` or `PATCH /scim/v2/Users/{id}`, or `DELETE /scim/v2/Users/{id}` under `delete_mode: deactivate`) atomically marks the user `suspended`, increments `session_generation` (invalidating all web sessions and user/CLI JWTs immediately), and revokes all of the user's User Access Tokens (`scion_pat_*`) in one database transaction.
  - Post-commit, the Hub tears down live Conduit sessions and streams, revokes agent delegation grants for the suspended user, and invalidates the HA `ProxyUserCache` across replicas.
  - **Group memberships are preserved** on deactivation so audit trails stay intact and access restores cleanly if the user is later reactivated.
  - Updating a user's email via SCIM also increments `session_generation` and invalidates `ProxyUserCache` for both the old and new addresses.

### Prerequisites

- A running Hub (see [Hub Setup](/scion/hosted/single-node/hub-server/)) with a Hub **super-admin** account holding `hub.scim.read` and `hub.scim.update`.
- **Interactive session for SCIM admin mutations**: every mutating SCIM admin route (`PUT /api/v1/admin/scim/config`, `POST /api/v1/admin/scim/tokens`, `POST /api/v1/admin/scim/tokens/{id}/revoke`, and `DELETE /api/v1/admin/scim/tokens/{id}`) requires an interactive login (`scion hub auth login` or Web UI) and refuses User Access Tokens (`scion_pat_*` / `SCION_HUB_TOKEN`) with `403` (`details.reason: "CREDENTIAL_MANAGEMENT"`). Read routes (`GET /api/v1/admin/scim/config` and `GET /api/v1/admin/scim/tokens`) accept either an interactive session or a hub-boundary UAT carrying the `hub_scim:read` scope (RBAC permission `hub.scim.read`).
- A public HTTPS URL configured on the Hub (`server.hub.public_url`) reachable by your identity provider.
- **Database-backed operational settings** (standard SQLite or Postgres Hub). Hubs running without DB-backed operational settings return `501 not_implemented` on `PUT /api/v1/admin/scim/config`.
- Review `server.auth.authorized_domains`: SCIM refuses to provision or update a user to an email domain outside `authorized_domains` (`400 invalidValue`).

## Step 1: Enable the feature flag

SCIM 2.0 provisioning is gated by the **`hub.scim_provisioning`** [experiment](/scion/reference/experiments/) (server and web layers, alpha, off by default).

While `hub.scim_provisioning` is off:

- All `/api/v1/admin/scim/*` and `/scim/v2/*` routes return `404`.
- The **Admin → Integrations → SCIM** page is hidden.

Enable `hub.scim_provisioning` in **Admin → Operations Settings → Experiments**, via CLI, or by seeding it at startup (see [Seeding overrides at startup](/scion/reference/experiments/#seeding-overrides-at-startup)). No Hub restart is required.

```bash
scion hub experiments enable hub.scim_provisioning
```

Enabling the experiment exposes the admin configuration and token management surfaces while keeping `/scim/v2/*` closed (`404`) until you set `enabled: true` in Step 2. That lets you mint a bearer token and prepare your IdP before opening the provisioning endpoint.

## Step 2: Configure SCIM

SCIM settings live in the `scim` Layer-1 operational settings section (`server.scim`), persisted in the Hub database and propagated live across HA replicas without a restart.

:::note[`server-config` does not write `server.scim`]
`PUT /api/v1/admin/server-config` rejects any payload containing `server.scim` with `400 validation_failed` (`use PUT /api/v1/admin/scim/config`). Manage SCIM configuration only through **Admin → Integrations → SCIM**, `scion hub scim config`, or `PUT /api/v1/admin/scim/config`, which enforces super-admin `hub.scim.update`, interactive-session-only access, revision compare-and-set, and mandatory pre-write mutation auditing.
:::

| Field | Default | Bounds / values | Behavior |
| :--- | :--- | :--- | :--- |
| `enabled` | `false` | `true`, `false` | Master switch for `/scim/v2/*` and local SCIM guardrails while `hub.scim_provisioning` is on. |
| `delete_mode` | `deactivate` | `deactivate`, `safe_delete` | Controls `DELETE /scim/v2/Users/{id}` (see below). |
| `max_tokens` | `10` | `1` to `50` | Maximum concurrent active (non-revoked, unexpired) SCIM bearer tokens. |
| `token_max_expiry_days` | `365` | `1` to `365` | Maximum allowed lifetime in days when minting a SCIM bearer token. |
| `rate_limit_per_minute` | `120` | `1` to `10000` | Per-token request rate limit on `/scim/v2/*` (instantaneous burst capped at `500`). |

### Understanding `delete_mode`

- **`deactivate` (default)**: `DELETE /scim/v2/Users/{id}` runs the same atomic offboarding flow as `active: false` (suspends the account, increments `session_generation`, revokes all PATs, tears down live Conduit sessions, revokes agent delegations, invalidates `ProxyUserCache`, and preserves group memberships) and returns `204 No Content`.
- **`safe_delete`**: `DELETE /scim/v2/Users/{id}` attempts a full user deletion cascade. If deletion is blocked solely by active agents/delegations or sole project ownership, the Hub executes **fail-safe offboarding**: it atomically suspends the account and revokes all sessions, PATs, live Conduit sessions, and delegations before returning `409` (`scimType: "mutability"`). Access is severed immediately even when workloads or project ownership prevent deleting the row. Privileged users are always refused with `403`.

### Option A: Web UI

1. Sign in as a Hub super-admin and open **Admin → Integrations → SCIM** (`/admin/integrations/scim`).
2. Copy the displayed **SCIM Base URL** (`https://<your-hub-host>/scim/v2`) for your identity provider.
3. Configure **Delete Mode**, **Max Active Tokens**, **Max Token Expiry (Days)**, and **Rate Limit (Requests / Minute)**.
4. Toggle **Enable SCIM 2.0 Provisioning** on (either now or right after minting your first token in Step 3) and save.

### Option B: CLI

Ensure you have an active interactive CLI session (`scion hub auth login`):

```bash
scion hub scim config show

scion hub scim config set \
  --enabled=true \
  --delete-mode=deactivate \
  --max-tokens=10 \
  --token-max-expiry-days=365 \
  --rate-limit=120
```

Only the flags you pass are modified.

### Option C: API

- `GET /api/v1/admin/scim/config` (`hub.scim.read`) returns the effective configuration:
  ```json
  {
    "enabled": true,
    "max_tokens": 10,
    "token_max_expiry_days": 365,
    "rate_limit_per_minute": 120,
    "delete_mode": "deactivate"
  }
  ```
- `PUT /api/v1/admin/scim/config` (`hub.scim.update`, interactive session only) accepts any subset of those fields; omitted fields keep their current value. Concurrent modifications fail with `409 revision_conflict`.

## Step 3: Create and rotate SCIM bearer tokens

Each SCIM bearer token has the prefix `scion_scim_`, carries 256 bits of random entropy, and is stored in the Hub database only as a SHA-256 hash. The plaintext token is returned **once** on creation (`Cache-Control: no-store`).

- Default lifetime when omitted: **90 days** (capped at `token_max_expiry_days`).
- Token names must be 1 to 128 bytes, contain no control or formatting characters, and must not resemble a bearer token or credential value.

### Mint, list, revoke, and delete tokens

Use **Admin → Integrations → SCIM** in the Web UI, the CLI, or the `/api/v1/admin/scim/tokens` API:

```bash
# Mint a token (plaintext token is displayed once)
scion hub scim tokens create --name "entra-prod" --expires-in-days 90

# List active tokens (add --include-revoked to include revoked records)
scion hub scim tokens list

# Revoke a token immediately (idempotent, keeps metadata for audit)
scion hub scim tokens revoke <token-id>

# Permanently delete a token record
scion hub scim tokens delete <token-id>
```

Corresponding API routes (all mutations require `hub.scim.update` with an interactive session):

- `GET /api/v1/admin/scim/tokens[?include_revoked=true&limit=100&cursor=...]` (`hub.scim.read`)
- `POST /api/v1/admin/scim/tokens` with `{"name": "entra-prod", "expires_in_days": 90}` or `{"name": "entra-prod", "expires_at": "2027-01-01T00:00:00Z"}` (`expires_in_days` and `expires_at` are mutually exclusive; returns `201 Created` with one-time `token` field)
- `POST /api/v1/admin/scim/tokens/{id}/revoke` (`204 No Content`, idempotent)
- `DELETE /api/v1/admin/scim/tokens/{id}` (`204 No Content`)

### Zero-downtime token rotation

Because up to `max_tokens` (default `10`) tokens can be active at the same time, rotate tokens without interrupting IdP syncs:

1. Mint a replacement token (for example `scion hub scim tokens create --name "entra-prod-next" --expires-in-days 90`).
2. Paste the new `scion_scim_...` token into your IdP's provisioning settings and run the IdP's connection test.
3. Confirm the new token's `last_used` timestamp updates (the Hub throttles `last_used` writes to at most once every 60 seconds per token).
4. Revoke the old token with `scion hub scim tokens revoke <old-token-id>` (or in **Admin → Integrations → SCIM**).

## Step 4: Identity provider setup

Verify that both `hub.scim_provisioning` and `server.scim.enabled` are `true` before testing the connection from your IdP. In every provider below, the SCIM base URL is:

```text
https://<your-hub-host>/scim/v2
```

### Microsoft Entra ID

1. In the **Microsoft Entra admin center**, open your Scion **Enterprise application** (or create a non-gallery Enterprise application under **Enterprise applications → New application → Create your own application**).
2. Open **Provisioning → Get started** and set **Provisioning Mode** to **Automatic**.
3. Expand **Admin Credentials**:
   - **Tenant URL**: `https://<your-hub-host>/scim/v2`
   - **Secret Token**: paste your `scion_scim_...` bearer token.
   - Click **Test Connection**, verify it succeeds, and click **Save**.
4. Expand **Mappings** and verify attribute mappings:
   - **Provision Microsoft Entra ID Users**:
     - `userName` → the user's verified email attribute (for example `mail` or `userPrincipalName`, matching the email claim sent by OIDC sign-in)
     - `emails[type eq "work"].value` → same email attribute
     - `externalId` → `objectId`
     - `displayName` → `displayName`
     - `active` → `Not([IsSoftDeleted])`
   - **Provision Microsoft Entra ID Groups**:
     - `displayName` → `displayName`
     - `externalId` → `objectId`
     - `members` → `members`
5. Under **Users and groups**, assign the users and groups that should sync to Scion, then turn **Provisioning Status** to **On**.

:::tip[Microsoft Entra ID quirks handled natively]
Scion natively accepts Microsoft Entra ID's stringified booleans (`"True"` / `"False"`) in SCIM `PATCH` operations and supports Entra's `excludedAttributes=members` query parameter on `GET /scim/v2/Groups`. No special Entra feature flags are required.
:::

### Okta

1. In the **Okta Admin Console**, either open your existing Scion OIDC application and enable **SCIM** under **General → App Settings → Provisioning**, or add the **SCIM 2.0 Test App (OAuth Bearer Token)** integration from the catalog.
2. Open **Provisioning → Integration → Edit**:
   - **SCIM connector base URL**: `https://<your-hub-host>/scim/v2`
   - **Unique identifier field for users**: `userName`
   - **Supported provisioning actions**: enable **Push New Users**, **Push Profile Updates**, and **Push Groups**.
   - **Authentication Mode**: **HTTP Header**
   - **Authorization (Bearer)**: paste your `scion_scim_...` token (Okta sends it as `Authorization: Bearer <token>`).
   - Click **Test Connector Configuration** and save.
3. Open **Provisioning → To App → Edit** and enable **Create Users**, **Update User Attributes**, and **Deactivate Users**.
4. Assign users under **Assignments**, then open **Push Groups** to link or push the Okta groups you want synced as Scion groups. Push only team or project groups; do not push groups attached to system-scope admin roles or Access Constraints.

### Google Cloud Identity and Google Workspace

1. In the **Google Admin console**, open your custom SAML or OIDC app for Scion under **Apps → Web and mobile apps**.
2. Open **Auto-provisioning** (available on Google Cloud Identity / Workspace editions that support custom SCIM 2.0 auto-provisioning) and configure:
   - **SCIM 2.0 endpoint URL**: `https://<your-hub-host>/scim/v2`
   - **Access token / Bearer token**: paste your `scion_scim_...` token.
3. Verify attribute mappings:
   - `userName` and primary `emails` → Primary email
   - `displayName` → Full name
   - `externalId` → Immutable user ID
4. Select the target Organizational Units or Google Groups in scope and activate auto-provisioning. Scion supports user creation, profile updates, suspension (`active: false`), deletion (per `delete_mode`), and group creation, rename, deletion, and human member synchronization.

:::note[Editions without custom SCIM auto-provisioning]
If your Google Workspace or Cloud Identity plan does not include custom SCIM 2.0 connectors, you can continue using Google OAuth or OIDC sign-in with `server.auth.authorized_domains` (see [Authentication & Identity](/scion/hosted/single-node/auth/)).
:::

## Local guardrails while SCIM is enabled

While both `hub.scim_provisioning` and `server.scim.enabled` are `true`, the Hub enforces an all-or-nothing opt-in and protects IdP-owned attributes from local drift:

- **Manual provisioning and invites disabled**: Calling manual user provisioning (`POST /api/v1/users`, `scion hub users provision`) or user invite endpoints (`POST /api/v1/admin/invites`, `POST /api/v1/admin/users/invite`, `POST /api/v1/admin/users/invite/bulk`, `scion hub users invite`, or **Admin → Users → Invite User / Import CSV**) returns `409` with `details.reason: "scim_enabled"`. Provision users through your IdP instead.
- **Read-only locks on `scim_managed` users**:
  - Changing `displayName` or locally reactivating a suspended **non-privileged** `scim_managed` user (`PATCH /api/v1/users/{id}`) returns `409` with `details.reason: "scim_managed"`.
  - **Still allowed locally**: managing local RBAC roles and project role bindings, user preferences, break-glass local suspension (`status: "suspended"`), revoking sessions, and **interactive super-admin reactivation of a suspended privileged user** (since SCIM refuses to reactivate privileged accounts).
- **Read-only locks on `scim_managed` groups**:
  - Changing `name`, `description`, or `ownerId` (`PATCH /api/v1/groups/{id}`), deleting the group (`DELETE /api/v1/groups/{id}`), and adding or removing **human user** members (`POST` / `DELETE /api/v1/groups/{id}/members*` with `memberType: "user"`) return `409` with `details.reason: "scim_managed"`.
  - **Still allowed locally**: editing group `labels` and `annotations`, adding or removing nested `group` or `agent` memberships, and granting project role bindings to the synced group.
- **Disabling and re-enabling SCIM**: Setting `enabled: false` (via `/api/v1/admin/scim/config` or `scion hub scim config set --enabled=false`) immediately lifts local `scim_enabled` and `scim_managed` locks on previously synced users and groups while preserving their `scim_managed` and `scim_external_id` records. Re-enabling SCIM re-applies those locks without breaking IdP correlation.

## Troubleshooting and audit logs

### Common HTTP status codes

| Status | Endpoint / context | Likely cause | Remediation |
| :--- | :--- | :--- | :--- |
| `404` | `/api/v1/admin/scim/*` or `/scim/v2/*` | `hub.scim_provisioning` experiment is off, or `server.scim.enabled` is `false` (for `/scim/v2/*`). | Enable `hub.scim_provisioning` in **Admin → Operations Settings → Experiments**, and set `enabled: true` in **Admin → Integrations → SCIM**. |
| `401` | `/scim/v2/*` (`WWW-Authenticate: Bearer realm="scim"`) | Missing or malformed `Authorization: Bearer` header, non-SCIM credential (UAT, user JWT, proxy header), unknown token, revoked token, or expired token. | Mint or verify a valid `scion_scim_*` bearer token and update your IdP's Secret/Bearer Token field. |
| `403` | `/scim/v2/*` | Target email is reserved or privileged (`admin_emails`, transport, test, or synthetic federated email); attempted email change, deletion, or reactivation of a privileged user; or target group (or an ancestor) holds a system-scope role binding or Access Constraint. | Keep privileged/system-role accounts and governance groups managed locally by super-admins; scope IdP provisioning to standard user and team groups. |
| `403` | `/api/v1/admin/scim/*` mutations (`CREDENTIAL_MANAGEMENT`) | Request authenticated with a User Access Token (`SCION_HUB_TOKEN`) instead of an interactive session, or caller lacks `hub.scim.read` / `hub.scim.update`. | Sign in interactively as a super-admin (`scion hub auth login` or Web UI) and retry. |
| `409` | Local user/group APIs (`scim_enabled`, `scim_managed`) | Local provisioning/invite called while SCIM is enabled, or local edit attempted on a locked attribute of a `scim_managed` user or group. | Make the change in your IdP, or disable SCIM (`enabled: false`) before performing local recovery edits. |
| `409` | `/scim/v2/*` (`uniqueness`, `mutability`) | Duplicate email, `externalId`, or group display name (`uniqueness`); user deletion blocked by active agents or sole project ownership under `safe_delete` after fail-safe suspension (`mutability`); deletion already in progress; or last super-admin / admin lockout guard. | Resolve duplicate identifiers in your IdP; for blocked `safe_delete` users, stop/delete their agents and transfer sole-owned projects before retrying deletion. |
| `409` | `/api/v1/admin/scim/*` | Active token cap (`max_tokens`) reached on token creation, or concurrent config write (`revision_conflict`). | Revoke/delete an unused token or raise `max_tokens`; refresh and retry config saves. |
| `429` | `/scim/v2/*` (with `Retry-After`) | Per-token `rate_limit_per_minute` exceeded, or per-IP auth failure budget (10 failures/min, burst 10) exceeded. | Let the IdP honor `Retry-After`, fix invalid credentials causing auth failures, or raise `rate_limit_per_minute` for large initial syncs. |
| `501` | `PUT /api/v1/admin/scim/config` | Hub is not running with DB-backed operational settings. | Run the Hub with database-backed operational settings (SQLite or Postgres). |
| `503` | `/scim/v2/*` (with `Retry-After`, `application/scim+json`) | Hub is in maintenance mode, shutting down (`Connection: close`), or token store is temporarily unavailable. | Transient; compliant IdP provisioning engines back off and retry automatically once the Hub returns to service. |

### Audit logs

All SCIM control-plane and data-plane security events emit structured `auditevent` records in the **`scim`** family (raw bearer token values are never logged):

- **Control plane** (also recorded atomically in database mutation audits):
  - `config_update` (`changed_fields` list; mutation audit types `scim_config_update` and `scim_config_update_not_applied`)
  - `token_create`, `token_revoke`, `token_delete` (mutation audit types `scim_token_create`, `scim_token_revoke`, `scim_token_delete`)
- **Data plane**:
  - `auth_failure` with classified `failure_code`: `missing_credentials`, `malformed`, `invalid_token`, `revoked`, `expired`, `disabled`, `rate_limited`, or `other`
  - `user_provision` (`create` or `adopt`), `user_update`, `user_deactivate`, `user_delete` (`deactivate` or `safe_delete`)
  - `group_sync` (`create`, `update`, `patch`, or `delete`)

## See also

- [Authentication & Identity](/scion/hosted/single-node/auth/): OAuth, external OIDC login, `authorized_domains`, and session revocation.
- [Security Architecture](/scion/reference/security/): authentication contexts, credential isolation, and audit logging.
- [Experiments](/scion/reference/experiments/): enabling `hub.scim_provisioning` and seeding overrides.
- [Admin Settings Model](/scion/reference/admin-settings/): Layer-1 operational settings and dedicated write paths.
- [Identity & Access (RBAC)](/scion/hosted/ha/permissions/): groups, roles, and access constraints.
