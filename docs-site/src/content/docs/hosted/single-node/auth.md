---
title: Authentication & Identity
description: Configuring authentication flows for Scion.
---

Scion implements a unified authentication system designed to secure communication between all components: the CLI, the Web Dashboard, the Hub, and individual Agents.

## Identity Types

Scion recognizes four primary identity types:

1.  **Users**: Humans interacting via the CLI or Web Dashboard. Authenticated via OAuth or Development tokens.
2.  **Agents**: Running LLM instances. Authenticated via short-lived JWTs issued by the Hub during provisioning.
3.  **Runtime Brokers**: Infrastructure nodes that execute agents. Authenticated via Broker tokens.
4.  **Development User**: A special identity used for local development and zero-config testing.

## Authentication Methods

Scion supports multiple authentication methods for different use cases:

- **OAuth (Google/GitHub)**: For production web and CLI authentication.
- **Development Auth**: For local development and testing.
- **User Access Tokens (UATs)**: For programmatic access and CI/CD pipelines.

## Tenancy: single- vs multi-user

**Tenancy** is whether a deployment serves one identity or many. It is **orthogonal** to the
availability tier — either hosted tier ([Single-node](/scion/hosted/single-node/overview/) or
[HA](/scion/hosted/ha/overview/)) can be single- or multi-user. [Local](/scion/choosing-a-mode/)
and [Workstation](/scion/workstation/workstation-server/) modes are single-user by construction.

- **Single-user** — one principal, with simple auth: a workstation developer token, or a single
  OAuth identity. There are no other users to isolate, so Groups and access policies are not
  needed.
- **Multi-user** — many principals authenticated through an OAuth identity provider (Google or
  GitHub). Access is governed by Hub **Groups** (named collections of users) and access policies
  that decide who can see and act on what.

Deciding to run multi-user is what turns on the rest of this page's OAuth setup, domain
authorization, and the RBAC model. For the authorization model itself — Groups, roles, and
policy bindings — see [Identity & Access (RBAC)](/scion/hosted/ha/permissions/).

:::note[Terminology]
Prefer **single-user / multi-user** over "single-tenant / multi-tenant"; in Scion, "multi-tenancy"
is reserved for organizational isolation, a different concern. See the
[Glossary](/scion/glossary/).
:::

### Who can sign in (user access mode)

:::caution[The default access mode is open]
The default user access mode is `open`: once OAuth is configured, any account that the identity provider accepts can sign in and gets an account with the default role described below (`member` unless changed). Choose a mode before the Hub is reachable by others.
:::

`server.auth.user_access_mode` controls who can sign in:

| Mode | Who can sign in |
|------|-----------------|
| `open` (default) | Any account the identity provider accepts, limited to `authorized_domains` when that list is set. |
| `domain_restricted` | Only accounts from `authorized_domains` (and `admin_emails`). Saving `domain_restricted` with an empty `authorized_domains` list is refused with `422 validation_error`. |
| `invite_only` | Only users who were invited or already have an account, still limited to `authorized_domains` when set. |

Accounts in `admin_emails` can always sign in. On a single-node Hub, set the initial values in `hub.env`; an admin can change them later in **Admin > Access Settings > Sign-in**:

```bash
SCION_SEED_SERVER_AUTH_USERACCESSMODE=invite_only
SCION_SEED_SERVER_AUTH_AUTHORIZEDDOMAINS=example.com
```

Or in `settings.yaml`:

```yaml
server:
  auth:
    user_access_mode: invite_only     # open (default) | domain_restricted | invite_only
    authorized_domains:
      - example.com
```

### Default role for new users

In a multi-user deployment, each user has a hub role: `admin`, `member` or `viewer`. Users listed in `admin_emails` are always admins. Everyone else gets the role set by `server.auth.default_user_role` (`member` by default) when their account is first created or activated. This includes the first sign-in of an invited or allow-listed user. Set it to `viewer` if new users should be able to work in projects they are added to, but not create projects of their own:

```yaml
server:
  auth:
    default_user_role: viewer   # member (default) | viewer | <custom-system-role> (experimental)
```

When the `hub.custom_default_user_role` [experiment](/scion/reference/experiments/) is enabled, `server.auth.default_user_role` can also be set to the name of an eligible custom system-scope role definition (selectable from **Admin > Access Settings > Sign-in**). Saving a custom default role atomically replaces the `hub-members` group's system-scope role binding (applying immediately to existing and future members rather than adding a second binding, while viewers remain unaffected); if the configured custom role is missing, becomes ineligible, or the experiment is disabled, the `hub-members` binding falls back to `hub-member` with a logged warning and a warning banner in **Admin > Access Settings > Sign-in**. See [Hub roles](/scion/hosted/ha/permissions/#hub-roles) for eligibility rules and details.

To pre-register people before their first sign-in (for example, under `invite_only`), use **Invite User** or **Import CSV** on **Admin > Users** (both accept multiple addresses, optionally pre-assign project roles, and display per-address results), `scion hub users invite` (`POST /api/v1/admin/users/invite/bulk`, which can invite multiple users and optionally grant them project roles), `scion hub users provision <email>`, or `POST /api/v1/users`. All of them create `invited` records and require the `user.invite` permission, which hub admins hold. The CLI and API accept an interactive sign-in or a hub-boundary user access token carrying `user:invite`; a token whose user lacks `user.invite` is refused. Granting project roles through the Web UI dialog or `scion hub users invite` also needs `user.read` and the authority to grant those roles. `scion hub users provision`, `POST /api/v1/users`, and the dialog when a display name is given are not available while the Hub runs with dev auth (see [Development Authentication](#development-authentication-dev-auth)). An optional display name is stored with `provision`; at first sign-in, a name supplied by the sign-in provider replaces it. The hub role is assigned at first sign-in as described above: an `invited` user cannot be granted a built-in system Hub role (`super-admin`, `hub-admin`, `hub-member`, `hub-viewer`, or `global-catalog-author`) before signing in — whether through `PATCH /api/v1/users/:id`, `POST /api/v1/admin/role-bindings`, `scion admin promote`, or membership in `hub-members` or any group closure carrying a built-in Hub role (`409` / `422`). You can add an `invited` user to other groups and grant them project role bindings ahead of time; those bindings grant authority only once the user signs in and their account becomes `active`. See the [API reference](/scion/reference/api/) and the [CLI reference](/scion/reference/cli/). For automated identity-provider lifecycle sync (Microsoft Entra ID, Okta, or Google Cloud Identity), enable [SCIM Provisioning](/scion/hosted/single-node/scim/); while SCIM is enabled, manual user provisioning and invite endpoints return `409 scim_enabled`.

You can also set it from **Admin > Access Settings > Sign-in**, or seed it with `SCION_SEED_SERVER_AUTH_DEFAULTUSERROLE=viewer`. Switching between `member` and `viewer` does not change existing users (change an individual user's role on **Admin > Users**); switching to or from a custom role updates the `hub-members` group binding immediately for all members. See [Hub roles](/scion/hosted/ha/permissions/#hub-roles) for what each role allows and how demotion from `admin_emails` works, and the [server configuration reference](/scion/reference/server-config/#authentication-serverauth) for the setting.

`server.auth.default_user_role` is a different setting from the deprecated federation `default_role` described under [OIDC-Based Federation](#oidc-based-federation) below, which is accepted for compatibility and has no effect.

### Deleting users

Deleting a user on **Admin > Users** (`DELETE /api/v1/users/{id}`) fails with `409 last_owner` if the user is the only usable owner of any project (an owner is usable when their owner binding is in effect and their account exists and is active; suspended, invited and deleted owners do not count), or holds the last owner binding of any project, even an expired one. The error's `details.projects` lists those projects. Transfer ownership or add another owner on each one, then delete the user again. If someone grants the user a role or changes one of their roles while the delete runs (for example, transfers a project to them) and that change commits first, the delete is aborted with `409 conflict` and nothing is changed; retry it. A concurrent revoke of one of the user's roles does not abort the delete. A grant that commits in the last moments before the delete itself commits is not detected and can leave a stale binding on the deleted user ([ptone/scion#2769](https://github.com/ptone/scion/issues/2769)). It also fails with `409 user_delete_blocked` while any of the user's agents has not been deleted, including a stopped one (unless the `hub.user_delete_force_cascade` experiment is on and you use [Force-deleting a user who has agents](#force-deleting-a-user-who-has-agents) below). The guard counts three kinds of agent as the user's: the agents the user owns, the agents whose ancestry root is the user (agents started by the user's agents, or by those agents' child agents), and the agents started by the user's own schedules. It does not count an agent started by a schedule that an agent created. The error's `details.agents` lists each such agent's `id`, `slug`, `projectId` and `deletionState` (empty, or `deleting`, `finalizing` or `failed` when a delete of that agent is under way or failed), so delete those agents first, including agents started by the user's agents. The same error lists in `details.edges` any active delegation from the user to an agent that exists and is not one of those agents (for example an agent another user owns); delete those agents too. Each list holds at most 50 entries, and `details.truncated` is `true` when there are more. A delegation to an agent that is gone, or to another user, does not block, and a successful delete deactivates every active delegation edge with the user as the delegator. The admin page lists these blockers when you open the delete dialog, and `GET /api/v1/users/{id}/delete-blockers` returns them without deleting. Deleting an agent does not delete the agents it started. An agent created for the user while the delete runs either finishes first, and the delete then fails with this error, or fails (`409 conflict` on the create API; a scheduled start fails and is logged) because the user or agent it belongs to no longer exists. A soft-deleted agent does not block the delete, but once the user is deleted, a soft-deleted agent of any of these three kinds cannot be restored: `POST /api/v1/agents/{id}/restore` fails with `409 conflict` because the user or agent it belongs to no longer exists. The deprecated allow-list delete (`DELETE /api/v1/admin/allow-list/{email}`) applies the same rules.

When the deletion succeeds, Scion also removes all of the user's role bindings (project, hub and system). It then removes the user's user-scope secrets and environment variables; this step is best effort, and anything it cannot remove (for example while an external secret backend is unavailable) is removed by a startup sweep once the backend is reachable. The sweep runs in the background after the Hub starts, within a time limit, and does not delay startup. If no secret backend is configured (for example because it failed to start), secrets whose value is stored in the Hub database are still removed; a secret that only references an external backend (GCP Secret Manager) is kept until a sweep can also remove its external value. Bindings left behind by deletions made before this change are not cleaned up. To clear such a binding when it is a project's only owner, add a real owner first, then remove the old binding from the project's members.

Schedules do not block a user delete. Once it succeeds, every active recurring schedule whose recorded authority is the user (the user last created, changed or resumed it; it may have been created by someone else), in any project, is paused with status reason `creator_deleted`, because none of its fires could be authorized. Anyone allowed to resume such a schedule who resumes it records their own authority, and it then runs as them (see [Schedules paused by the Hub](/scion/hosted/user/scheduling/#schedules-paused-by-the-hub)). This step is best effort: a schedule it misses, or one whose user was removed through the deprecated allow-list delete, is paused the next time it comes due. A schedule whose recorded authority is an agent is not affected by the user delete; it is paused when that agent is deleted.

Answers the user gave to agent decision prompts (the `web.decisions` [experiment](/scion/reference/experiments/)) are kept in the decision log after the user is deleted. The delete clears the user's id from each answer, but the **name and email recorded with the answer stay**, so the log still shows who decided. This is personal data the Hub retains on purpose. Chat retention never removes answers; deleting the project they belong to does.

After a user is deleted, that user's tokens stop working immediately. Requests that present a web or CLI sign-in token get `401` with the error code `user_not_found`. Requests that present one of the user's access tokens (`scion_pat_`) are also refused, with `401` and the error code `unauthorized`.

### Force-deleting a user who has agents

Behind the `hub.user_delete_force_cascade` [experiment](/scion/reference/experiments/) (on by default), an admin can delete a user whom agents or delegations depend on, instead of deleting those agents one by one. On **Admin > Users**, the delete dialog of such a user offers **Force delete**, which asks for confirmation naming how many agents it stops; the API is `DELETE /api/v1/users/{id}?force=true`. While the experiment is off, `force=true` is ignored and the delete is refused as described above.

A forced delete needs `user.delete` on the user and, for every one of the user's agents, the same permission an agent delete needs (`agent.delete` on that agent). If you may not delete one or more of them, the request is refused with `403 user_delete_force_forbidden`, `details.agents` lists those agents (`id`, `projectId`), and nothing changes. Like a plain delete, `GET /api/v1/users/{id}/delete-blockers`, and `GET /api/v1/users/{id}/deletion`, it accepts an interactive sign-in session or a hub-boundary user access token carrying `user:delete` (a token is refused with `403` and `details.reason` `system_role_binding_held` when the target user holds a direct system-scope role binding other than `viewer`; see [Hub-boundary tokens for user administration](/scion/hosted/user/personal-access-tokens/#hub-boundary-tokens-for-user-administration)). The last super-admin, admin lockout and last-owner guards apply as for a plain delete. If nothing blocks the delete, a forced delete is a plain delete (`204`).

Otherwise the delete runs in two steps:

1. **Revoke, at once.** In one transaction, the user's status becomes `deleting`, the user's role bindings are removed, the user's access tokens are revoked, and every active delegation from the user, together with the delegations and service-account assignments of each of the user's agents, is deactivated. The user cannot sign in or use any credential from then on, and the agents keep only the read access every agent has in its project. The request answers `202` with the deletion resource. Before it answers, the user's schedules are paused with `creator_deleted`, as after a plain delete. If an agent of the user appeared after the permission checks, the request is refused with `409 user_delete_blockers_changed` and nothing changes; retry it.
2. **Stop, then remove.** The Hub deletes each of the user's agents through the normal agent delete (deepest child agents first), retrying failures with a growing delay, and removes the user once every agent is **stopped** (the agent delete confirmed its runtime was torn down) or **removed** (its record is gone without that confirmation). The user's user-scope secrets and environment variables are then removed as after a plain delete.

While the deletion is in progress:

- `GET /api/v1/users/{id}/deletion`, and **Deletion status** on the user's row, show the state (`stopping`, then `completed`; the panel reloads every few seconds while the deletion is stopping), each agent's outcome (`pending`, `stopping`, `failed`, `stopped` or `removed`) with its latest error, and counts per outcome. The resource answers after the user is removed too.
- A plain delete, and any change to the user, is refused with `409 user_deletion_in_progress` (with `details.deletionId`). Another forced delete joins the deletion and retries its agents at once (**Retry** in the panel).
- Creating or restoring an agent for the user (an agent owned by the user, or started by one of the user's agents) is refused with `409 conflict`.

An agent whose Runtime Broker cannot be reached stays `failed`, and the deletion stays in progress, with no timeout: the Hub never reports an agent as stopped unless its teardown was confirmed. To finish, delete that agent from its page with force (`DELETE /api/v1/agents/{id}?force=true`); it is then reported as `removed`, and the completion records how many agents were stopped and how many were removed. An agent whose delete is refused because its saved placement is inconsistent also stays `failed`, and deleting it with force does not remove it: a force delete is refused for the same reason. Its latest error usually starts with `placement conflict:`, followed by the refusal code; if the refusal was recorded on another Hub process, or before the Hub restarted, it is the refusal's message alone, which links to the same section. See [Inconsistent agent placement](/scion/hosted/ha/multi-broker/#inconsistent-agent-placement). Turning the experiment off stops new forced deletes only: a deletion already accepted runs to completion, because the user's authority is already revoked and what remains is stopping the agents the requester was allowed to delete. While the experiment is off, the **Deletion status** panel and `GET /api/v1/users/{id}/deletion` are not available.

### Orphaned and revoked agents

An agent acts under authority delegated to it: by the user who created it, or by the agent that started it, and so on up to a user. The Hub computes each agent's **authority state** from that recorded chain whenever the agent is read, and shows it so you can see which agents cannot act:

| State | Meaning |
| :--- | :--- |
| `live` | The chain reaches an active user. |
| `orphaned` | The agent has an active delegation, but the chain reaches a principal that cannot authorize it. The cause says why: `delegator_deleted` (a user or agent on the chain was deleted, for example a parent agent that was deleted while its children kept running, or a user deleted before deletes were refused), `delegator_inactive` (the user at the root is suspended or being deleted), `delegator_revoked` (a parent agent's own delegation was revoked) or `chain_invalid` (the recorded chain cannot be resolved). |
| `revoked` | The agent's delegation was deactivated. The cause is the one recorded with it: `user_delete_cascade` for the agents of a [force-deleted](#force-deleting-a-user-who-has-agents) user, `delegator_deleted` for an agent whose delegating user was deleted. |
| `unrecorded` | The agent's delegation was never recorded (an agent from before delegations were recorded), or its last delegation was deactivated without a recorded cause. It is not reported as orphaned or revoked. |

An orphaned or revoked agent keeps running until it is stopped, but every request that needs its delegation is denied. Where the state shows:

- **Web:** an **Orphaned** or **Revoked** badge on the agent's page and in the project's agent list; its tooltip names the cause and the remediation.
- **CLI:** `scion list` marks the agent in the PHASE column, for example `running (ORPHANED)`, and `scion look` prints the cause on stderr. Both do so in human CLI mode only.
- **API:** `authority` on `GET /api/v1/agents/{id}`, and on agent lists with `include=authority`; a request made with an agent delegated credential gets none. The ID of the principal the cause names is shown only to readers who may read that principal; for a user, that is hub admins.
- **Operators:** `GET /api/v1/admin/orphaned-agents` pages over the hub's non-deleted agents and lists those whose computed state is orphaned or revoked (follow `nextCursor`; a page can be empty). It is an operator diagnostic under `hub.health.read`, the same permission as the admin health summary, and needs a sign-in session; access tokens are refused.

To remediate:

| Who | Action |
| :--- | :--- |
| Anyone who may delete the agent (its owner, a project admin, a hub admin) | Stop or delete the agent with the normal agent delete. This is the only remediation; an orphaned agent cannot be given a new delegator. |
| Hub admin | Find orphaned and revoked agents with `GET /api/v1/admin/orphaned-agents`, then delete them. |
| Admin of a forced user delete whose agent cannot be stopped | Retry the deletion, or delete the agent with force (`DELETE /api/v1/agents/{id}?force=true`) when its Runtime Broker is gone; it is then reported as `removed`. |

## OAuth Authentication

Scion supports OAuth authentication via Google and GitHub. OAuth credentials are configured separately for web and CLI clients due to different redirect URI requirements.

### Web OAuth Setup

Configure web OAuth with these environment variables:

```bash
export SCION_SERVER_OAUTH_WEB_GOOGLE_CLIENTID="your-client-id"
export SCION_SERVER_OAUTH_WEB_GOOGLE_CLIENTSECRET="your-client-secret"
export SCION_SERVER_OAUTH_WEB_GITHUB_CLIENTID="your-client-id"
export SCION_SERVER_OAUTH_WEB_GITHUB_CLIENTSECRET="your-client-secret"
```

On the web server, only `/assets/*`, `/shoelace/*`, `/brand/*` (in-memory decoded `data:` branding assets served with a sandboxed `Content-Security-Policy` and `X-Content-Type-Options: nosniff`), `/manifest.webmanifest` (rendered dynamically from the Hub's active [`server.hub.branding`](/scion/hosted/single-node/branding/) settings, emitting the stock manifest when unconfigured), and the exact static root-level files shipped in `web/public/` (`/apple-touch-icon.png`, `/favicon.ico`, `/favicon.svg`, `/icon-192.png`, `/icon-512.png`, `/icon-maskable-512.png`, and `/scion-notification-icon.png`) skip the web session check so the sign-in page and favicons can render. (The separate maintenance-mode middleware also allows `/brand/*`, app icons, and `/manifest.webmanifest` through so maintenance pages keep custom branding.) Every other root-level path (with or without a file extension, including `/robots.txt` and any path containing a backslash) requires a session, redirecting browsers to the sign-in page and returning `401` to other clients.

### CLI OAuth Setup

Configure CLI OAuth with these environment variables:

```bash
export SCION_SERVER_OAUTH_CLI_GOOGLE_CLIENTID="your-client-id"
export SCION_SERVER_OAUTH_CLI_GOOGLE_CLIENTSECRET="your-client-secret"
export SCION_SERVER_OAUTH_CLI_GITHUB_CLIENTID="your-client-id"
export SCION_SERVER_OAUTH_CLI_GITHUB_CLIENTSECRET="your-client-secret"
```

### External OIDC Login Provider Support

For enterprise SSO setups, Scion supports authenticating Web UI users via an external OpenID Connect (OIDC) identity provider (such as Okta, Keycloak, or Ping Identity) as an alternative to standard Google/GitHub OAuth.

#### How It Works
- **OIDC Discovery**: The Hub automatically discovers authorization and token endpoints by fetching the provider's standard metadata configuration from `{issuer_url}/.well-known/openid-configuration` with a **1-hour TTL discovery cache** to ensure high performance and zero-downtime key rotation.
- **Dynamic Login Button**: When enabled, the Web Dashboard dynamically renders a custom login button using your configured `display_name` alongside any active Google or GitHub OAuth buttons.
- **Public Client Support**: For OIDC public clients (like Keycloak public clients), the Hub allows the `client_secret` to be left empty or omitted, removing client secret validation from the token exchange workflow.

#### Redirect URI

When registering Scion as a client in your identity provider, set the **redirect URI** (sometimes called "callback URL") to:

```
<hub-base-url>/auth/callback/oidc
```

Replace `<hub-base-url>` with the web server's base URL, including the scheme, for example `https://hub.example.com`. The web base URL is resolved once at startup from operator inputs only (in order: `--base-url`, `SCION_SERVER_BASE_URL`, `server.hub.public_url` in the global `settings.yaml`, or a URL derived from a Cloud Run IAP audience; never from the database; see [Web Base URL](/scion/reference/server-config/#web-base-url)), and defaults to `http://localhost:<web port>`. This is the endpoint the IdP redirects users to after authentication.

The Hub builds the redirect URI from its web base URL, and marks the session cookie `Secure` when the base URL starts with `https://`. On any non-loopback listener, the server requires an `https://` web base URL and refuses to start with `http://`; plain `http://` is accepted only on a loopback listener (`localhost`, `127.0.0.0/8`, or `::1`). Whether an `http://` loopback redirect URI is accepted is up to your identity provider. The `issuer_url` must also use `https://` unless its host is `localhost` or `127.0.0.1`, and the Hub does not start otherwise.

#### Configuration

To enable the external OIDC login provider, add the `oidc_login` section under `server` in your Hub's static `settings.yaml` bootstrap file:

```yaml
server:
  oidc_login:
    enabled: true
    display_name: "Corporate SSO"                         # Text shown on the login button
    issuer_url: "https://sso.example.com/auth/realms/main" # Base OIDC issuer URL
    client_id: "scion-client"                              # Client ID registered with the provider
    client_secret: "secret-value"                          # Client secret (can be empty for public clients)
    scopes: ["openid", "email", "profile"]                 # Custom scopes (defaults to openid, email, profile)
```

Prefer `settings.yaml` for these keys. Underscored environment variables such as `SCION_SERVER_OIDC_LOGIN_ENABLED` are ignored, and the Hub logs a warning at startup for each one. The collapsed names (`SCION_SERVER_OIDCLOGIN_ENABLED`, `SCION_SERVER_OIDCLOGIN_ISSUERURL`, `SCION_SERVER_OIDCLOGIN_CLIENTID`, and so on) take effect only when `settings.yaml` has a `server:` section, as above. They are ignored on the legacy `server.yaml` path ([ptone/scion#3038](https://github.com/ptone/scion/issues/3038)).

:::tip[Troubleshooting: `invalid redirect_uri`]
If your identity provider returns an `invalid redirect_uri` error during login, verify that the redirect URI registered in your IdP matches `<hub-base-url>/auth/callback/oidc` exactly, including the scheme, hostname, port, and path. The value must be the web base URL (resolved from `--base-url`, `SCION_SERVER_BASE_URL`, `server.hub.public_url` in the global `settings.yaml`, or the Cloud Run IAP audience), plus `/auth/callback/oidc`.
:::

### Verified Email Requirement

Google, GitHub and external OIDC sign-in accept only an email address that the provider marks as verified. The Hub never falls back to an unverified address.

- **Google and OIDC**: the provider's verified-email claim must be true.
- **OIDC providers whose userinfo omits `email_verified`** (Microsoft Entra ID never sends it from userinfo, and its userinfo cannot be customised): the Hub checks the ID token from the same sign-in instead. It verifies the token's signature against the provider's `jwks_uri`, its issuer (the discovered issuer, which must equal `issuer_url`), its audience (your `client_id`), its expiry and its subject (the same `sub` as userinfo). The address is accepted only if the ID token carries the **same** email with `email_verified: true` or Microsoft's `xms_edov: true` ("the email domain owner has been verified"). A userinfo `email_verified: false` is always refused, whatever the ID token says.
- **GitHub**: the Hub always reads the account's full email list (the `user:email` scope) rather than trusting the public profile email. It uses the profile email if the list marks it verified, otherwise the primary verified email, otherwise any verified email.

:::tip[Microsoft Entra ID]
Register the Hub as a **Web** app (a confidential client with a client secret) with the redirect URI `<hub-base-url>/auth/callback/oidc`. Use the tenant-specific issuer `https://login.microsoftonline.com/<tenant-id>/v2.0`, not `common`, `organizations` or `consumers`. Under **Token configuration**, add the **ID** token optional claims `email` and `xms_edov`. The `email` claim comes from the user's `mail` attribute, so a user without one cannot sign in. Because `mail` is set by the tenant's administrators, they are trusted for every address in the tenant's verified domains: an address the Hub already knows from Google or GitHub sign-in maps to the same Hub user. Test a B2B guest account before inviting guests, and keep `server.auth.authorized_domains` set to your own domains.
:::

:::caution[Breaking change]
Users whose only email address is unverified at their provider can no longer sign in. They must verify an address with the provider (for GitHub, under **Settings > Emails**) and sign in again.
:::

### Multi-Identity User Profiles (Experimental)

When the [`hub.multi_identity`](/scion/reference/experiments/#server-experiments-with-notes) experiment is enabled on the Hub (server and web layers, alpha, **off by default**; classified `deny` for test-admin identities), a single Scion user profile can link multiple Google identities, choose a primary identity, and consolidate duplicate profiles. For the end-user workflow on `/profile/settings`, see [Linked Identities (Experimental)](/scion/hosted/user/multi-identity/).

#### Enabling the experiment

Enable `hub.multi_identity` from **Admin → Operations Settings → Experiments** or via the CLI:

```bash
scion hub experiments enable hub.multi_identity
```

While `hub.multi_identity` is off, all multi-identity API routes (`/api/v1/users/me/identities*`, `/api/v1/users/me/merge/*`, `/api/v1/admin/users/{userId}/identities*`, `/api/v1/admin/users/merge/*`, and `/api/v1/admin/users/merges`) return `404`, and all multi-identity Web UI controls are hidden.

#### Core behavior

- **Linking identities:** Users link additional Google accounts through an interactive browser session requiring step-up re-authentication (fresh sign-in within 15 minutes) and a Google OIDC PKCE + nonce verification flow (`email_verified: true`).
- **Primary identity:** One verified linked Google identity is marked primary, and `users.email` stays atomically synchronized to it. Users can promote any other verified linked Google identity to primary from an interactive session.
- **Unlinking and session revocation:** Users (with a fresh sign-in) and admins (with `user.update` and an interactive session) can unlink a non-last identity. The sole remaining interactive identity cannot be unlinked (`409 cannot_unlink_last_identity`), and unlinking the current primary requires promoting another verified identity first or supplying `newPrimaryIdentityId`. Unlinking immediately invalidates active web/CLI sessions, refresh tokens, and live streams authenticated via the unlinked identity.
- **`admin_emails` evaluation:** `server.hub.admin_emails` is evaluated across every verified linked identity on the profile. Linking or unlinking an identity atomically re-evaluates the user's Hub admin role against the remaining verified identities.

#### Controlling self-service merge (`server.auth.allow_self_service_merge`)

Self-service duplicate-account merge is governed by the Layer-1, database-authoritative access setting `server.auth.allow_self_service_merge` (default `true`):

- **Web UI:** Toggle **Allow self-service account merge** under **Admin → Access Settings → Sign-in** (`/admin/access-settings`). The toggle is hidden while `hub.multi_identity` is off, and the setting persists across experiment graduation.
- **Seeding:** Seed an initial value in `settings.yaml` (`server.auth.allow_self_service_merge`) or via `SCION_SEED_SERVER_AUTH_ALLOWSELFSERVICEMERGE=false`.
- **Live DB enforcement:** Every self-service merge endpoint (`start`, OAuth callback, `preview`, and `commit`) reads `allow_self_service_merge` live from the Hub database without caching. Turning it off immediately blocks any in-flight merge tickets and hides **Merge Another Account** on `/profile/settings`.
- **HTTP status codes:** Self-service merge endpoints return `403 self_service_merge_disabled` when `allow_self_service_merge` is `false` while `hub.multi_identity` is on, and `404` while `hub.multi_identity` is off.
- **Audit & authority:** Changes require the same admin authority as other Sign-in access settings, emit an audit event, and are denied to test-admin identities.

#### Admin user management (`/admin/users`)

When `hub.multi_identity` is enabled, **Admin → Users** (`/admin/users`) adds three admin surfaces (all mutating operations require an interactive human admin session; test-admin identities are denied):

- **Linked Identities inspection & unlink (`user.update`):** Open a user's row menu and select **Linked Identities** to inspect every linked external identity (email, hosted domain, primary status, last login) and unlink non-last identities. Unlinking the user's current primary identity prompts for a replacement primary identity.
- **Two-step duplicate-user merge (`user.merge`):** Click **Merge Users** in the toolbar (or **Merge into another user…** in a user's row menu) to open the **Merge Duplicate Users** → **Review & Commit User Merge** modal:
  1. **Preview (`POST /api/v1/admin/users/merge/preview`):** Select the **source** user (to be merged away and tombstoned) and the **target** user (surviving profile). The preview computes affected entity counts, colliding user-scoped keys (secrets, env vars, templates, skills, harness configs) with per-key `keep_target` or `rename_source` resolution choices, single-row conflict warnings, an **admin promotion warning** whenever `admin_emails` will promote the surviving profile to Hub admin on commit, and a deterministic `previewHash`.
  2. **Commit (`POST /api/v1/admin/users/merge/commit`):** Executes the merge inside a dual-locked transaction using `previewHash` (`409 stale_merge_preview` if either user changed since preview). Commits are blocked while the source user owns any running agents (`409 merge_blocked_running_agents` — stop them first) or when both users hold a `provider = "federation"` binding (`409 merge_federation_conflict`).
- **Merge History tab (`user.update`):** Select the **Merge History** tab on `/admin/users` to inspect completed duplicate-user merge audit records (`admin` and `self_service` modes), including source/target snapshots and timestamps.

#### Admin CLI commands

Admin multi-identity commands live under `scion hub users` (human-mode only; not available in agent mode) and require `hub.multi_identity` to be enabled:

```bash
# List a user's linked identities (requires user.update)
scion hub users identities alice@example.com
scion hub users identities <user-id> --json

# Preview a duplicate-user merge (default / --dry-run; requires user.merge + interactive session)
scion hub users merge --source alice@gmail.com --target alice@company.com --dry-run

# Commit a merge (fetches a fresh preview and prompts unless --yes is passed)
scion hub users merge --source alice@gmail.com --target alice@company.com --commit --yes

# Commit using a specific preview hash from a prior --dry-run
scion hub users merge --source <src-id> --target <tgt-id> --commit --preview-hash <hash> --yes

# Resolve colliding user-scoped keys with a default policy or per-key overrides
scion hub users merge alice@gmail.com alice@company.com --commit \
  --conflict-policy rename_source \
  --conflict secrets:API_KEY=keep_target --yes

# List completed merge audit records (requires user.update)
scion hub users merges --limit 25
scion hub users merges --cursor <cursor> --json
```

Notes on `scion hub users merge`:
- Accepts either `--source` / `--target` flags or two positional arguments (`<source> <target>`), not both.
- `--dry-run` and `--commit` cannot be combined.
- `--conflict-policy` (`keep_target` or `rename_source`) cannot be combined with `--preview-hash`; omit `--preview-hash` to compute a fresh preview with the default policy, or pass repeatable `--conflict category:key=keep_target|rename_source` overrides.

#### Operational notes

- **Tombstones and `DowngradeFloor` (`nightly-20261226`):** Committing a merge atomically transitions the source user to `users.status = 'merged'`, rewrites its email to `merged+<id>@merged.invalid`, bumps its `session_generation`, revokes its tokens/grants, and records an immutable manifest in `user_merges`. There is no automated merge rollback in v1 (linked identities can be unlinked manually if needed). Because older Hub binaries cannot scan the `'merged'` Ent enum value, `pkg/version.DowngradeFloor` is set to `nightly-20261226` — running Hubs refuse downgrades to builds older than that floor.
- **Domain-restricted Hubs:** Under `server.auth.authorized_domains` / `domain_restricted`, linking evaluates `authorized_domains` strictly against the **target identity's verified email** (an admin's existing profile does not grant a bypass for a non-authorized target domain). Self-service merge also refuses if the source profile holds any identity outside `authorized_domains`, whereas a Hub admin merge is permitted.
- **Why PATs remain profile-scoped:** [User Access Tokens](/scion/hosted/user/personal-access-tokens/) (`scion_pat_*`) and MCP OAuth tokens (`scion_oat_*`) are bound to `user_id` rather than a specific linked identity. Unlinking an identity immediately terminates interactive sessions and JWTs carrying that `login_identity_id` without disrupting profile-scoped PATs. During a duplicate-user merge, all PATs, API keys, agent delegation grants, and MCP OAuth grants belonging to the **source** profile are revoked so credentials are never silently transferred across profiles.

## Domain Authorization

You can restrict authentication to specific email domains using the `server.auth.authorized_domains` setting. This provides an additional layer of access control beyond OAuth authentication. See also [Who can sign in](#who-can-sign-in-user-access-mode) and [`server.auth.authorized_domains`: database-authoritative domain allowlist](/scion/reference/admin-settings/#serverauthauthorized_domains-database-authoritative-domain-allowlist).

### Configuration

Configure initial seed values in `settings.yaml`:

```yaml
server:
  auth:
    authorized_domains:
      - example.com
      - mycompany.org
```

Or set the seed environment variable with a comma-separated list of allowed domains:

```bash
# Seed the initial list when no managed access row is saved in the database
export SCION_SEED_SERVER_AUTH_AUTHORIZEDDOMAINS="example.com,mycompany.org"
```

### Precedence and Live Updates

`server.auth.authorized_domains` is a Layer-1 operational setting in the `access` section:

1. **Database (`managed`)**: A list saved through the Web UI (**Admin -> Access Settings -> Sign-in**), `PUT /api/v1/admin/server-config`, or `scion hub settings set` is loaded at startup and applied live across replicas without a restart.
2. **Seeded / bootstrap**: When no managed `access` row exists, the Hub uses the seeded `access` row (`settings.yaml` > `SCION_SEED_SERVER_AUTH_AUTHORIZEDDOMAINS` > defaults).

A save of `authorized_domains`, `user_access_mode`, or `admin_emails` (or a reset of the `access` section via `DELETE /api/v1/admin/server-config/sections/access`) that would leave the saving administrator's own email rejected is refused with `422 validation_error` (`"This authorized_domains list would refuse sign-in for your account. Include your email domain, or add your email to admin_emails."`), and saving `user_access_mode: domain_restricted` with no non-blank `authorized_domains` entries is likewise refused with `422 validation_error` naming `server.auth.authorized_domains`. If the saved settings would refuse sign-in for other active human administrators, the save succeeds with an advisory warning reporting the count of affected administrators (without naming emails or domains). For emergency lockout recovery, use `scion admin settings reset --section access` (see [Break-glass Admin Recovery](/scion/reference/admin-settings/#break-glass-admin-recovery)).

### Behavior

- **Empty list (default)**: All email domains are allowed.
- **Non-empty list**: Only emails from listed domains (or addresses in `server.auth.admin_emails`) can authenticate.
- **Case insensitive**: `Example.COM` matches `example.com`.
- **Exact match**: Subdomains must be listed explicitly.

## OIDC Identity Provider (IdP)

When enabled, the Scion Hub can act as a minimal OpenID Connect (OIDC) Identity Provider. This allows running agents inside containers to request short-lived, cryptographically signed OIDC tokens to prove their identity to external systems.

### Configuration
Enable the OIDC IdP feature in `settings.yaml`:

```yaml
server:
  oidc:
    enabled: true
    # IssuerURL defaults to the Hub's public endpoint if empty.
    # Must be valid HTTPS in hosted mode (HTTP allowed in workstation mode).
    issuer_url: "https://hub.scion.dev"
    token_lifetime: "15m"
    # Let agents request identity tokens (default false).
    agent_identity_tokens: true
```

### Granting agents the identity token scope
An agent can call `POST /api/v1/agent/identity-token` only when its Hub token carries the `agent:identity:token` scope. No agent role includes it. Set `server.oidc.agent_identity_tokens: true` to add it to every agent token the Hub mints for a role above `none`. Restart the Hub after changing it; running agents get the scope with their next token refresh.

The agent's delegation chain still decides whether the scope is issued:
- An agent created from a web or CLI session gets it, bounded by the live authority of the user who created it.
- An agent created by another agent gets it only if its parent's token carried it when the child was created.
- An agent created with a user access token, or whose chain has no recorded provenance, does not get it.
- Execution containers (shell agents) never get it.

Without the scope, the endpoint returns `403` with `agent not authorized to request identity tokens`. The delegation-standing check still applies to an agent that has the scope.

### Endpoints
When active, the Hub exposes standard OIDC discovery and key endpoints:
- `/.well-known/openid-configuration`: Returns OIDC discovery metadata.
- `/.well-known/jwks.json`: Publishes the public keys (JWKS) used to verify token signatures.
- `POST /api/v1/agent/identity-token`: Endpoint for agents to request tokens.

### Token Issuance and Rotation
- **Token Signing**: Tokens are RS256-signed using keys generated and managed by the Hub's secrets backend.
- **Key Rotation**: The Hub rotates signing keys every 24 hours automatically, maintaining a key overlap period to ensure seamless token verification during transitions.
- **Audience Scope**: Tokens are minted targeting specific external audiences.
- **Principal Kind Claim (`scion_token_kind`)**: Minted OIDC tokens include the `scion_token_kind` claim set to `"agent"` for agent identity tokens (`POST /api/v1/agent/identity-token`) and `"user"` for user-originated tokens, so relying parties and Workload Identity Federation attribute mappings can distinguish agent workloads from human principals.

### Agent Identity Token API
For programmatic or custom integrations where `sciontool` is not available, agents can request OIDC identity tokens directly from the Hub's token endpoint.

* **Endpoint:** `POST /api/v1/agent/identity-token`
* **Authentication:** Requires a valid Agent Token header (e.g. `X-Scion-Agent-Token: <scion JWT>`).
* **Request Body:** Must be JSON and include the mandatory `audience` parameter targeting the external service.

**Example Request:**

```http
POST /api/v1/agent/identity-token HTTP/1.1
Host: hub.scion.dev
X-Scion-Agent-Token: <agent_jwt_token>
Content-Type: application/json

{
  "audience": "https://vault.example.com"
}
```

:::caution[Audience is Mandatory]
The `audience` parameter is strictly required in the JSON body. If the `audience` field is missing, empty, or the request body is malformed, the Hub will immediately reject the call with an HTTP `400 Bad Request` status.
:::

**Example Response (HTTP 200 OK):**

```json
{
  "token": "eyJhbGciOiJSUzI1NiIsImtpZCI6Ii4uLiJ9...",
  "expires_at": "2026-08-11T12:15:00Z"
}
```

### In-Agent Retrieval
From inside any authorized agent container, retrieve an OIDC identity token using `sciontool`:

```bash
sciontool identity-token --audience="https://vault.example.com"
```

Use this token to authenticate agents to external services like HashiCorp Vault, AWS IAM Roles for Service Accounts (IRSA), or GCP Workload Identity Federation (WIF).

### Token Claims Reference

Both the **Hub Agent JWT** (HS256, used for agent-to-Hub API and Conduit calls) and the **OIDC Identity Token** (RS256, minted via `POST /api/v1/agent/identity-token` for external relying parties) carry the same shared agent identity claims. Hub-internal authorization claims (`scopes`, `scope_schema`) are strictly restricted to the Hub Agent JWT and are never emitted in OIDC Identity Tokens.

| Claim | Type | Hub Agent JWT | OIDC Identity Token | Source / Notes |
|---|---|---|---|---|
| `iss` | `string` | `"scion-hub"` | `server.oidc.issuer_url` (or Hub public endpoint) | Token-specific issuer |
| `sub` | `string` | Agent UUID | Agent UUID | Immutable agent ID (`store.Agent.ID`) |
| `aud` | `[]string` | `["scion-hub-api"]` | `[request.audience]` | Token-specific audience |
| `iat`, `exp`, `nbf`, `jti` | standard | Present (default `10h` TTL, `jti` recorded in DB) | Present (default `15m` TTL, stateless `jti`) | Per-token signing metadata |
| `project_id` | `string` | Present | Present | Project UUID (`agent.ProjectID`) |
| `agent_name` | `string` | Present (`omitempty`) | Present | Agent slug (`agent.Slug`), falling back to display name (`agent.Name`) |
| `ancestry` | `[]string` | Present (`omitempty`) | Present | Immutable delegation chain `[root_user, ..., parent_agent]` |
| `root_user` | `string` | Present (`omitempty`) | Present | Originating user (`ancestry[0]` when non-empty) |
| `scion_token_kind` | `string` | `"agent"` | `"agent"` | Distinguishes agent tokens from peer-hub user tokens (`"user"`) |
| `run_id` | `string` | Present (`omitempty`) | Present (`omitempty`) | Hub-minted run ID of the calling container; omitted for run-less tokens |
| `template` | `string` | Present (`omitempty`) | Present (`omitempty`) | Resolved template slug (`agent.Template`); omitted when empty (e.g., shell agents) |
| `role` | `string` | Present (`omitempty`) | Present (`omitempty`) | Tiered agent authorization role (`none`, `readonly`, `baseline`, `full`); omitted when unset |
| `broker` | `string` | Present (`omitempty`) | Present (`omitempty`) | Runtime Broker UUID (`agent.RuntimeBrokerID`); omitted for hub-direct managed agents |
| `scopes` | `[]string` | Present (`omitempty`) | **Not emitted** | Hub-internal API authorization scopes |
| `scope_schema` | `int` | Present (`1`) | **Not emitted** | Hub-internal scope vocabulary version |

Optional claims marked `omitempty` (`run_id`, `template`, `role`, `broker`) are omitted from the serialized JSON payload when empty. All OIDC identity token claims are advertised in `GET /.well-known/openid-configuration` under `claims_supported`.

### GCP Workload Identity Federation (WIF) Attribute Mapping

When registering a Scion Hub as an OIDC provider in a GCP Workload Identity Pool, you can map Scion's custom claims (`project_id`, `root_user`, `template`, `role`, `broker`, `run_id`) to pool attributes and restrict credential exchange with an attribute condition:

```bash
gcloud iam workload-identity-pools providers create-oidc scion-hub \
  --location="global" \
  --workload-identity-pool="scion-agents" \
  --issuer-uri="https://hub.scion.dev" \
  --allowed-audiences="https://iam.googleapis.com/projects/<PROJECT_NUMBER>/locations/global/workloadIdentityPools/scion-agents/providers/scion-hub" \
  --attribute-mapping="google.subject=assertion.sub,attribute.project_id=assertion.project_id,attribute.root_user=assertion.root_user,attribute.template=assertion.template,attribute.role=assertion.role,attribute.broker=assertion.broker" \
  --attribute-condition="assertion.scion_token_kind == 'agent' && assertion.project_id == '<SCION_PROJECT_UUID>' && assertion.template == 'deployer' && assertion.role == 'baseline'"
```

:::caution[Template Claim Trust Boundary]
Never authorize high-value cloud credentials on `assertion.template` alone. An agent with the `full` role holds both `project:agent:create` and `project:template:write`, so it can create or modify a project-scoped template with an arbitrary slug (or supply an arbitrary slug on a local-path Runtime Broker) and spawn a child agent under that slug. Template slugs are also scoped (global, project, or user) rather than globally unique.

Note that `assertion.role == 'baseline'` alone does not prevent a `full`-role agent in the same project from spawning a `baseline` child under a modified template. Always combine `assertion.template` with `assertion.project_id` and `assertion.role`, and for sensitive projects:
- Set `maxAgentRole: baseline` on the project (or require `size(assertion.ancestry) == 1` in the WIF condition so only human-created root agents qualify).
- In multi-broker projects, also pin `assertion.broker` to trusted Runtime Broker UUID(s) (and pair with `assertion.root_user` where appropriate).
:::

---

## OIDC-Based Federation

Scion supports inbound OIDC-based federation authentication. This allows external identities (such as other Scion Hubs, Google Cloud Service Accounts, or Firebase/Google users) to authenticate against the Hub API using OIDC ID tokens from trusted issuers.

### Configuration and Runtime Management

Federation authentication is feature-gated. It can be configured initially at bootstrap via the `server.federation` block in `settings.yaml`, or managed dynamically at runtime via the **Admin UI** (using the `opsettings` pattern).

#### Runtime Administration (Admin UI)
When running in database mode, administrators can manage OIDC federation configuration directly in the Admin UI without restarting the Hub:
* **Issuer CRUD**: Create, read, update, and delete trusted OIDC issuers dynamically. The interface provides conditional input fields based on the selected identity/issuer type.
* **Hot-Reloading**: Changes saved in the UI are immediately applied cluster-wide. The backend utilizes an `atomic.Pointer` to hot-reload the `FederationAuthenticator`, ensuring a zero-downtime, lock-free path for inbound federated requests.
* **Semantic Validation**: The Admin API performs strict semantic validation on save, preventing malformed issuer rules or invalid URLs from reaching the live runtime.
* **Project visitors**: When the `federation.project_visitors` experiment is on, the dialog for a `hub` or `user` issuer has the switch **Allow project owners to grant visitor access to users from this issuer**, bound to the issuer's `allow_visitor_grants` setting (off by default). While it is on, project owners and admins can add users of that issuer as visitors on the project's **Visitors** tab (see [the Web Dashboard](/scion/workstation/dashboard/#projects)). Turning it off refuses that issuer's visitors on their next request and keeps their grants, so turning it back on restores access.
* **Default Role (deprecated)**: The **Default Role** field is no longer shown for `user` issuers. The `default_role` key is still accepted in the configuration and ignored, and editing an issuer keeps a stored value unchanged.

#### Static Bootstrap Configuration (`settings.yaml`)
Alternatively, or for initial bootstrapping, you can configure federation statically in your configuration file.

:::note[OIDC Wiring Guarantee]
Federation and OIDC configurations are fully wired end-to-end into the server's config schemas (`config.GlobalConfig` and `V1ServerConfig`), ensuring no federation fields are silently dropped on file load. In combo-server setups, standard `/.well-known/` discovery endpoints are routed correctly and are not intercepted by the SPA catch-all routing.
:::

```yaml
server:
  federation:
    enabled: true
    trusted_issuers:
      - issuer_url: "https://hub.other-org.com"
        # Optional: Explicit JWKS URL (retrieved via discovery if omitted)
        jwks_url: "https://hub.other-org.com/.well-known/jwks.json"
        expected_audience: "https://hub.scion.dev"
        # Optional restriction lists
        allowed_projects: ["project-uuid-1", "project-uuid-2"]
        allowed_root_users: ["user@other-org.com"]
        # Default scopes/roles for identities from this issuer
        default_scopes: ["project:read", "agent:status:update"]
        issuer_type: "hub" # hub, service_account, or user
        # Optional (hub and user issuers): let project owners grant visitor
        # access to users of this issuer (federation.project_visitors)
        allow_visitor_grants: false
```

### How It Works
- **Multi-Issuer Support**: The federation authenticator handles multiple external trust domains simultaneously.
- **JWKS Caching**: Public verification keys are cached locally with RS256-signature pinning and automatic refresh to eliminate per-request latency.
- **Federation Access Middleware**: Requests carrying external OIDC tokens pass through the `RequireFederationAccess` scope-gated middleware, validating token authenticity, issuer rules, and matching scopes.
- **Identity Types**:
  - `hub`: Identifies requests originating from federated partner Hubs. A partner Hub marks each credential it signs with `scion_token_kind`: `agent` for agent identity tokens, `user` for user access credentials. Agent identity tokens, and credentials without the claim from Hubs that predate it, are read as agents, as before. A user access credential is accepted only when the issuer has `accept_user_tokens: true` and the `federation.project_visitors` experiment is on; it must carry a verified email and no agent claims, and must pass `allowed_emails` and `allowed_domains`. Any other `scion_token_kind` value is refused. A refused credential gets the same `401` as any other credential that fails verification.
  - `service_account`: Authenticates automated workloads via GCP Service Accounts or CI OIDC providers (such as GitHub Actions or GitLab CI). The `sub` claim is required and `email` is optional (leave `allowed_emails` empty for email-less CI issuers; when `allowed_emails` is set, email-less tokens fail closed). See [Federated Workloads (Experimental)](/scion/hosted/single-node/federated-workloads/) for registration and project grant recipes.
  - `user`: Maps OIDC tokens to standard user identities, with email and domain restrictions (`allowed_emails` supports wildcards such as `*@example.com`; `allowed_domains` requires an exact, case-insensitive match on the verified email's domain, with no wildcards or subdomain matching, on both the OIDC federation token path and the Google external bearer token path). The `default_role` key is deprecated: it is accepted and has no effect on what a federated user can do (it is also separate from `server.auth.default_user_role`, which applies to users who sign in through OAuth, OIDC login or an auth proxy).
- **Write limits for federated callers**: A federated caller keeps visitor rights on the resources it has been granted (and may read its own User-scope environment variables and secret metadata), but the Hub refuses its writes to profile and other non-agent resources (user-scope templates, skills and harness configs, imports, env vars and secrets, chat preferences, presence, and attachments outside a project) and refuses all Hub-scope (`scope=hub`) environment variable and secret operations. Federated callers also cannot redeem invites.

### External Bearer Tokens (Google credential pass-through)

An integration that sits in front of the Hub — for example the Gemini Enterprise A2A bridge — does not mint a Hub credential on the end user's behalf. It forwards the caller's **own** Google credential, verbatim, as the request's `Authorization: Bearer` header, on every request. There is no exchange step and no separate Hub-issued token to cache, refresh, or revoke.

This path activates once a `user`-type trusted issuer for `https://accounts.google.com` is configured with a non-empty `expected_audience`. Two credential shapes and two principal kinds are accepted:

| Principal | Google OIDC ID token (JWT) | Google OAuth2 access token (opaque) |
|---|---|---|
| **User** | Accepted: `aud` in `expected_audience`, verified email, `allowed_domains` (if set), then the Hub sign-in policy | Accepted: `azp` in `expected_audience`, verified email, `allowed_domains` (if set), then the Hub sign-in policy |
| **Service account** | Accepted: `aud` in `expected_audience`, verified email, GCP project (parsed from the email) in `allowed_gcp_projects` — unset admits none — and, if `allowed_emails` is set, the email matches it | **Always rejected** |

```yaml
server:
  federation:
    enabled: true
    trusted_issuers:
      - issuer_url: "https://accounts.google.com"
        jwks_url: "https://www.googleapis.com/oauth2/v3/certs"
        issuer_type: "user"
        # REQUIRED: the OAuth client ID whose tokens are accepted. Without
        # this, the path is disabled for this issuer, and a warning is
        # logged at startup and on reload.
        expected_audience: "1234567890-abc.apps.googleusercontent.com"
        # Optional: restrict USER principals to these email domains (exact,
        # case-insensitive, no wildcards, no subdomain matching). Each entry
        # must be a bare domain: no "@" or "*" (this is not the allowed_emails
        # pattern syntax), no "/" or ":" (not a URL), no whitespace, no
        # leading or trailing dot, and no ".." — config validation rejects
        # any entry that could never match. Omit to accept any verified
        # Google account that passes the Hub sign-in policy below.
        allowed_domains: ["example.com"]
        # Optional: admit SERVICE-ACCOUNT principals whose GCP project ID
        # (parsed from the service account's email) is listed (exact,
        # case-insensitive). Omitting this admits NO service accounts.
        allowed_gcp_projects: ["my-a2a-project"]
        # Recommended: also require a SERVICE-ACCOUNT principal's email to
        # match one of these. Without it, every service account in a listed
        # project is admitted. List exact addresses: a
        # "*@<project>.iam.gserviceaccount.com" pattern admits the whole
        # project again. This list is shared with the issuer's other uses
        # (see below), so keep any user patterns in it.
        allowed_emails:
          - "a2a-bridge@my-a2a-project.iam.gserviceaccount.com"
```

A verified **user** identity is still resolved through the same sign-in policy as interactive login (`admin_emails`, `authorized_domains`, `user_access_mode`) after the `allowed_domains` check passes — a listed domain narrows *which* users reach that policy, it does not replace it. A verified **service account** identity skips the sign-in policy entirely: membership in `allowed_gcp_projects` (and, when `allowed_emails` is set, a matching email) **is** the authorization decision for first-time admission. Both checks run on every request, so a service account removed from `allowed_emails` is refused on its next request even if it was already provisioned and its token is cached; its Hub user is kept, so suspend or delete it if it should not come back. Bypassing the sign-in policy does not extend to suspension: a service account that was already provisioned and is later suspended is refused on its next request exactly like a suspended user. A service account is never subject to `allowed_domains`, and a user is never subject to `allowed_gcp_projects`. On this path `allowed_emails` applies only to service accounts; users are narrowed by `allowed_domains` and the sign-in policy.

`allowed_emails` matches exactly (case-insensitively), or, for an entry that starts with `*`, as a suffix of the email: `*@example.com` matches any address at `example.com`, and a bare `*` matches every email, which is the same as leaving the list empty.

The issuer has only one `allowed_emails` list. Besides service accounts on this path, it also restricts users from this issuer on the OIDC federation token path, and visitor grants when `allow_visitor_grants` is on. If you rely on those, keep their user patterns (for example `*@example.com`) in the list next to the service-account addresses.

:::caution[Upgrade note]
Earlier versions ignored `allowed_emails` for service accounts on this path. If your Google issuer sets both `allowed_gcp_projects` and `allowed_emails`, and the list holds only user patterns, every service account is now refused with `401`. The server logs `service account email not allowed`. Add the service-account addresses you want to admit.
:::

The A2A bridge forwards Google credentials under the `hubBearer` auth scheme (`auth.scheme: hubBearer` in `scion-a2a-bridge.yaml`): it admits a caller by presenting the same token to the Hub's `GET /api/v1/auth/me`, then forwards that token verbatim on every downstream call. The Hub re-verifies the token on each request: a suspended user is refused on the next call. A revoked Google credential stops being accepted once the Hub's verification cache entry expires (at most 5 minutes, and never beyond the credential's own expiry).

**Response codes:**

| Condition | Status | Code |
|---|---|---|
| No Google trust configured, or the token isn't a shape this path recognizes | Falls through unchanged to whichever other authentication check applies to that credential | — |
| Per-client-IP rate limit exceeded (checked only on a credential-cache miss) | 429, with `Retry-After` | `rate_limited` |
| Verification failed, unverified email, a service account presented as an access token, or its project/domain/email isn't listed | 401 | `unauthorized` (message `invalid external bearer token`; the specific reason is logged, never returned) |
| Google's token-verification endpoints are unreachable or return an undecodable response | 503 | `upstream_unavailable` (message `external identity provider unavailable`; the upstream error is logged once, never returned) |
| An internal fault while resolving the verified identity to a Hub user (store error) | 503 | `store_error` |
| The resolved user is suspended | 403 | `user_suspended` |
| The Hub sign-in policy denies the user, or the identity fails auto-link checks | 403 | `forbidden` |

Upstream response text and decoder errors from Google's `tokeninfo`, `userinfo`, and JWKS endpoints (as well as OAuth token, userinfo, and device-flow endpoints and the Teams token endpoint) are sanitized before reaching error values or server log lines: control, format, and line-separator runes and invalid UTF-8 are replaced with `U+FFFD`, and the rendered text is capped at 512 bytes on a UTF-8 rune boundary (`…` when cut).

:::note[Every unrecognized opaque token is sent to Google]
Once a Google issuer is trusted, the Hub does not sniff a bearer token's prefix (e.g. `ya29.`) to decide whether it might be a Google access token — that prefix isn't part of Google's contract. Any bearer credential that reaches this path without being a JWT is treated as a candidate Google access token and introspected against Google's `tokeninfo` endpoint. A non-JWT credential intended for some other purpose will still just fail verification (401), but it does cost a Google round trip.
:::

:::note[Domain-scoped GCP projects]
A domain-scoped GCP project ID such as `example.com:proj` produces service-account emails whose domain is `proj.example.com.iam.gserviceaccount.com`, which parses to `proj.example.com`. List that parsed form — `proj.example.com`, not `example.com:proj` — in `allowed_gcp_projects`.
:::

`allowed_domains`, `allowed_gcp_projects` and `allowed_emails` are matched case-insensitively against the verified email; the configured lists themselves are kept exactly as written (not lower-cased or otherwise rewritten when the config loads).

---

## Development Authentication (Dev Auth)

To minimize friction during local setup, Scion includes a "Dev Auth" mode. When enabled, the Hub auto-generates a token and creates a "Development User" identity.

Dev auth is for a single-user workstation Hub. A hosted server (`--hosted`, or `server.mode: hosted`) refuses to start with dev auth enabled, from any source, whatever host it listens on; configure OAuth or proxy authentication instead. The only exception is a designated test hub: a hosted server started with `--test-mode` whose test mode startup requirements are all met (a pinned hub id that matches the `--test-mode` binding, `server.hub.class: test` and the test infrastructure marker for that hub id in the Hub database) may run with dev auth. If any requirement is unmet, it refuses to start. Pre-registering other users (`POST /api/v1/users`, `scion hub users provision`) is not available while the Hub runs with dev auth, for any caller, and returns `403` with `details.reason: dev_auth_not_supported`.

### Enabling Dev Auth
Start the server with the `--dev-auth` flag or set it in your `settings.yaml`:

```yaml
server:
  hub:
    host: 127.0.0.1
  auth:
    dev_mode: true
```

Or via environment variable:
```bash
export SCION_SERVER_AUTH_DEVMODE=true
```

Dev auth requires a loopback listen host (`127.0.0.1`, `::1`, or `localhost`). The server refuses to start when dev auth (`--dev-auth`, `server.auth.dev_mode`, or the workstation-mode default) is combined with a non-loopback host such as `0.0.0.0` (including an empty host, which normalizes to `0.0.0.0`), both when the web server is enabled and when the Hub API runs standalone with the web server disabled.

### Using the Developer Token
When the Hub starts with `dev_mode: true`, it writes the token to `~/.scion/dev-token`.
- **CLI**: The `scion` CLI automatically uses `~/.scion/dev-token` (or `SCION_DEV_TOKEN` / `SCION_DEV_TOKEN_FILE`) only when the target Hub endpoint is on loopback (`localhost`, `127.0.0.1`, or `::1`). For any non-loopback Hub, `SCION_DEV_TOKEN` and `SCION_DEV_TOKEN_FILE` are not sent and, when no other credential applies, print a one-line notice to stderr naming the Hub, and `~/.scion/dev-token` is not sent and prints no notice.
- **Web**: Browser sign-in in dev auth mode uses a single-use launch link rather than logging in automatically on page load. `scion server start` and `scion server open` (or `scion server open --print`) exchange the local dev token via `POST /auth/dev-launch` (`Authorization: Bearer <dev-token>`) for a short-lived, single-use code (valid for about two minutes, up to 32 pending codes) and open `GET /auth/dev-signin?code=<code...>`, which renders a minimal confirmation page without consuming the code (so chat link previews and prefetchers cannot burn it); submitting the confirmation form (`POST /auth/dev-signin`) consumes the code once and sets the browser session cookie. Visiting `/login` directly without a launch link does not sign in automatically (`POST /auth/dev-launch` and `/auth/dev-signin` return `404` when dev auth is off). When a signed-out browser opens a protected page, `/login?returnTo=<path>` (and `/auth/login`, including on a dev sign-in server when a web OAuth provider is configured) carries the requested local path through the OAuth flow so the callback redirects back to that page instead of `/`; non-local, absolute, or sign-in paths fall back to `/`.
- **Agent containers**: Hub-dispatched agents authenticate with the token the Hub issues for their run (`~/.scion/scion-token` or `SCION_AUTH_TOKEN`). The Runtime Broker passes an agent only its Hub-issued token (`StartOptions.ScionToken`) and never passes its own `SCION_DEV_TOKEN` or `SCION_AUTH_TOKEN` values into an agent's environment. If a Hub-dispatched agent starts without a Hub-issued token, the Runtime Broker removes any stale `~/.scion/scion-token` file from the agent home (failing the start if removal fails) and relays a warning to the Hub that the agent started without a Hub token and cannot reach the Hub. When a Hub and Runtime Broker run co-located with dev auth enabled, the Runtime Broker offers its dev token only to an agent that has no Hub-issued token, whose dispatch comes from the co-located Hub on a loopback endpoint, and whose Hub endpoint comes from the server's own configuration rather than from project settings or the agent's environment.

Alternatively, you can set the token in your environment for a loopback Hub:
```bash
export SCION_DEV_TOKEN=scion_dev_...
```

## Runtime Broker Security

Runtime Brokers use a robust security model to ensure that only authorized Hubs can dispatch commands and that agents remain isolated.

### HMAC-Based Authentication

Communication between the Hub and a Runtime Broker (in both directions) is secured using **HMAC-SHA256 request signing**. This provides several security benefits:
- **Mutual Authentication**: Both parties prove they possess the shared secret.
- **Payload Integrity**: The request body is included in the signature, preventing tampering.
- **Replay Protection**: Every signed request must include both an `X-Scion-Timestamp` header (within ±5 minutes) and a non-empty `X-Scion-Nonce` header (refused with `401 missing X-Scion-Nonce header` otherwise; every in-tree signer sends a random nonce). Both the Hub and the Runtime Broker's HMAC verification middlewares (and the Conduit RPC guard) record each verified signature for the clock-skew window and refuse any repeat within that window with `401 request already served`.

A shared secret is established during the `scion runtime-broker register` flow and is stored locally in `~/.scion/hub-credentials/<name>.json`, one file per Hub connection.

### Provider Authorization

The Hub enforces a "Provider" model for authorization. Even if a Runtime Broker is authenticated, it will only receive agent dispatch requests for **Projects** that it has been explicitly registered to provide for. This prevents a compromised Runtime Broker from accessing projects it shouldn't have access to.

### Secret Management

Runtime Brokers never store agent secrets (like API keys) on disk.
1. The Hub resolves secrets from all applicable scopes (user, project, Runtime Broker) via the configured secrets backend (e.g., GCP Secret Manager).
2. The Hub includes the resolved secrets in the `CreateAgent` command sent to the Runtime Broker over the TLS-secured control channel.
3. The Runtime Broker projects secrets into the agent container based on their type (environment variable, JSON file, or filesystem path).
4. When the agent is deleted, the secrets are purged from the host.

For details on configuring and managing secrets, see [Secret Management](/scion/hosted/user/secrets/).

## GCP Identity & Metadata Emulation

Scion provides a native mechanism to assign Google Cloud Platform (GCP) identities to agents, even when running on non-GCP infrastructure. This is achieved through an in-process metadata server emulator within `sciontool` that intercepts requests to the standard GCE metadata IP (`169.254.169.254`).

### Metadata Modes

When creating an agent, you can configure its **GCP Identity Mode**:

- **Block (Default on every runtime except Kubernetes)**: All requests to the metadata server are intercepted and return a 403 Forbidden. This ensures agents cannot expose the host's identity (e.g., when running on a GCE instance). On the Kubernetes runtime, Block is accepted but works differently: the agent pod runs as the runtime profile's block Kubernetes ServiceAccount, or the namespace's default ServiceAccount when none is configured, with no GCP credentials mounted. On Workload Identity nodes that ServiceAccount still receives a federated token, so the agent's GCP access is whatever IAM grants that ServiceAccount holds. An agent with no GCP identity mode configured gets Passthrough on Kubernetes. See the Kubernetes runtime note in [Permissions](/scion/hosted/ha/permissions/#hub-default-gcp-identity).
- **Assign**: Assigns a specific Google Service Account to the agent.
  - The agent's `sciontool` sidecar intercepts requests to the metadata server.
  - Token requests are proxied to the Scion Hub, which checks both the calling agent's live `gcp_service_account.use` authority and the recorded assigner's live `gcp_service_account.assign` authority on that Service Account (within the recorded permission ceiling; see [Token-Request Authority](/scion/hosted/ha/permissions/#token-request-authority)) before using its own permissions to generate a short-lived access or identity token (via `iam.serviceAccounts.getAccessToken` or `generateIdToken`).
  - The token is then returned to the agent, allowing it to use standard GCP SDKs (Application Default Credentials) as that specific Service Account.
- **Passthrough**: Requests are allowed to reach the actual host metadata server. Use with caution as this allows the agent to assume the identity of the underlying node. Security is tightened by restricting GCP identity passthrough to Runtime Broker owners and admin-role users on embedded (co-located) Runtime Brokers.

:::caution[Passthrough does not work in Cloud Run Sandboxes]
GCP identity passthrough mode does not work inside Cloud Run Sandbox (gVisor) runtimes because the real GCE metadata server is unreachable.

While the Hub automatically translates passthrough to assign mode at agent creation and PATCH time (using the Runtime Broker's host service account), explicitly configuring assign mode is recommended for clarity and consistency.
:::

#### Host networking on Docker and Podman

On the Docker runtime, an agent container runs with `--network=host` when its Hub endpoint is on loopback (`localhost`, `127.0.0.1`, `::1`, or `host.docker.internal`). On Docker and Podman, it also runs with `--network=host` whenever `SCION_FORCE_HOST_NETWORK` is set on the Runtime Broker. Because the container shares the host network namespace, `sciontool` cannot install its `iptables` rule for `169.254.169.254` without altering the host's own networking:

- **`assign`** is always refused under host networking.
- **`block`** is governed by the Runtime Broker's [`SCION_HOST_NETWORK_BLOCK_POLICY`](/scion/reference/server-config/#runtime-broker-environment-variables) environment variable:
  - `auto` (default when unset): refuses agent start when the Runtime Broker runs on a detected Linux cloud host (GCE, AWS EC2, Azure, Oracle Cloud, Alibaba Cloud, OpenStack, DigitalOcean, or Hetzner, identified from local DMI files under `/sys/class/dmi/id/`, `/run/cloud-init/instance-data.json`, or GCE guest-agent files with no network calls). On other hosts (such as a local workstation), the agent starts and the Runtime Broker logs and returns a warning that `169.254.169.254` is not blocked.
  - `strict`: always refuses agent start when `block` combines with host networking, even off-cloud.
  - `allow`: allows agent start under host networking even on a detected cloud host, logging a warning and appending an acknowledgement to the start warning.
  - Any unrecognized value is logged at `ERROR` and treated as `strict`.

To run agents with `block` or `assign` on a cloud VM, configure a non-loopback, bridge-reachable Hub URL (`SCION_SERVER_BASE_URL` or `server.hub.public_url`) so containers run on bridge networking, and leave `SCION_FORCE_HOST_NETWORK` unset on the Runtime Broker.

### Management UI & Hub-Minted Service Accounts

Administrators can manage available Service Accounts through the **Service Accounts** section in the Admin dashboard. 
- **Registration**: Register existing GCP Service Accounts by email. The system
  accepts service accounts with `@<project>.iam.gserviceaccount.com`,
  `@developer.gserviceaccount.com`, and `@appspot.gserviceaccount.com` suffixes.
- **Hub-Minted Accounts**: The Hub can directly manage and provision (mint) GCP service accounts based on your quota dashboard and capability controls.
- **Validation**: Scion auto-verifies that the Hub has the necessary permissions to act as the registered Service Account upon registration.
- **Assignment & Defaults**: Service Accounts can be assigned to agents during the creation flow. Projects also support default GCP identities that are automatically applied in the agent creation form.

### Security & Auditing

- **Runtime-Managed Metadata Interception (`SCION_METADATA_INTERCEPTION`)**: On Docker and rootful Podman in `block` or `assign` mode (outside `host` networking), agent images advertise `scion.sciontool.capabilities=netns-setup` (the Runtime Broker logs a diagnostic warning if the label is absent, allowing unlabeled images that include `sciontool netns-setup` to run). The Runtime Broker sets `SCION_METADATA_INTERCEPTION=required` and `SCION_METADATA_INTERCEPTION_SOURCE=runtime` on the agent container and grants no `CAP_NET_ADMIN` capability to the agent container itself. Instead, it launches a short-lived setup container (`scion-netns-setup-<id12>`, running `sciontool netns-setup`) sharing the agent's network namespace with reduced capabilities (`--cap-drop ALL --cap-add NET_ADMIN --cap-add NET_RAW --security-opt no-new-privileges`) and cleans it up on exit, error, timeout, or agent deletion. The setup container applies the optional egress firewall (`SCION_INIT_FIREWALL`, resolved across `ResolvedAuth`, agent `Env`—including bare names, where an unset bare name clears an earlier value—and environment-type secrets, and executing `init-firewall.sh` from a root-owned system directory with a 2-minute timeout) and installs the metadata interception rules: when the container network namespace has IPv6 enabled on any non-loopback interface, `ip6tables` installs TCP/80 `REJECT` rules for `fd20:ce::254` (GCE) and `fd00:ec2::254` (AWS) in all intercepted modes (`block` and `assign`), failing closed if the rules cannot be installed; it then installs the IPv4 filter `REJECT` rule (in `block` mode), inserts a narrowly scoped loopback filter `OUTPUT` `ACCEPT` rule (`127.0.0.1:<port>`) so the opt-in egress firewall works alongside `block`/`assign` metadata interception, and installs the IPv4 `REDIRECT` rule (`169.254.169.254:80` to the local metadata server) last so a passing redirect probe guarantees every rule is in place. If the image lacks `sciontool netns-setup`, the Runtime Broker removes the agent container and reports the typed `image_lacks_netns_setup` launch failure. On Docker and Podman, all agent containers also drop `CAP_NET_RAW` (`--cap-drop NET_RAW`) in every metadata and network mode: raw sockets and `cap_net_raw+ep` binaries fail with `EPERM`, while unprivileged ICMP `ping` continues to work where `net.ipv4.ping_group_range` allows. Requesting `SCION_INIT_FIREWALL` on Docker or Podman without runtime-managed metadata interception (`block` or `assign` on Docker or rootful Podman, outside `host` networking—including rootless Podman and `host` networking) is refused before container creation with launch code `firewall_requires_metadata_interception`. Because `SCION_*` is a reserved control-plane prefix, the Hub refuses `SCION_INIT_FIREWALL` via `hub env`, environment-type secrets, and member-written hosted config; operators configure it in Runtime Broker or profile settings. Before writing or staging any credential, `sciontool init` checks that the container does not use `host` networking and either `SCION_METADATA_INTERCEPTION_SOURCE=runtime` is present or, for rolling-upgrade compatibility with older Runtime Brokers that do not set the source marker, `sciontool init` is running as root with usable `CAP_NET_ADMIN`; otherwise it refuses start before credentials are written (`metadata_interception_marker_missing` when the source marker is missing or unrecognized and the legacy fallback cannot run, or `metadata_protection_unavailable` when required metadata protection cannot be set up). On the runtime-managed path, after starting the metadata listener, `sciontool init` verifies that traffic to `169.254.169.254` reaches the emulator via a per-boot random probe path returning a per-boot secret response token (`200 OK`, 210-second deadline exceeding the 3-minute setup timeout) and always runs a negative TCP connect probe against `fd20:ce::254:80` and `fd00:ec2::254:80` (failing closed if either connects) before running workspace git clone, pre-start hooks, sidecar services, or the harness; if verification fails (`metadata_protection_unavailable`), `sciontool init` removes staged transport and hub tokens and exits without starting the harness. On the legacy compatibility fallback path, `sciontool init` runs the optional firewall, installs the IPv4/IPv6 rules in-container, verifies both the token-authenticated redirect probe (10-second deadline) and the IPv6 negative probe, and strips `CAP_NET_ADMIN` from all capability sets across every OS thread before any untrusted code runs, cleaning up staged tokens and failing closed if any step fails. Because the agent container has no `CAP_NET_ADMIN` on the runtime-managed path, `sciontool metadata status` reports the `iptables` rules as installed by the runtime and verified by probe. In `passthrough` mode without `SCION_INIT_FIREWALL`, no setup container runs. For optional host-level `nftables`/`DOCKER-USER` and Kubernetes `NetworkPolicy` defense in depth, see [Metadata Host Hardening](/scion/hosted/single-node/metadata-host-hardening/) and [Security — Credentials Propagation](/scion/reference/security/#45-credentials-propagation).
- **Authorization Checks**: Administrative actions for GCP Service Account management require `project-owner` (`ActionManage`) permissions to enforce strict authorization boundaries. Every agent token request (`POST /api/v1/agent/gcp-token` and `POST /api/v1/agent/gcp-identity-token`, as well as `gs://` link fetches in chat) also verifies both the agent's live `gcp_service_account.use` authority and the recorded assigner's live `gcp_service_account.assign` authority on the assigned Service Account (see [Token-Request Authority](/scion/hosted/ha/permissions/#token-request-authority)).
- **Rate Limiting**: Token requests are rate-limited per-agent to prevent abuse.
- **Audit Logging**: The Hub logs a token request that fails at token generation at WARN level, and writes the token audit event for a successful mint only at DEBUG level (`hub.audit` subsystem), so at the default log level that event is not written. These records carry the `agent_id`, `project_id` and service account. In `enforce` mode the `actAs` check still writes an INFO record on each request, which names the service account and the recorded source but not the agent. Mints that do not pass through the Hub, such as Workload Identity on the Kubernetes runtime in `assign` mode, appear only in Google Cloud's audit logs. See [Token-request logging](/scion/hosted/ha/permissions/#token-request-logging).

## GitHub App Integration

Scion supports native GitHub App integration for short-lived, repository-scoped agent authentication with GitHub repositories. This section describes the **authorization model** behind project associations, token minting, and cross-project token sources.

For Hub-level setup, credentials, installations, extra-repos policy, repository routing, and troubleshooting, see [GitHub App Setup](/scion/hosted/single-node/github-app/). For project-level connection, token permissions, extra read-only repositories, and GitHub automation, see [Working with GitHub](/scion/hosted/user/github/).

### Project Association
Projects can be linked to a GitHub App installation only when the association is authorized. The Hub runs the same authorization check when an association is recorded automatically (on project creation, installation webhooks, and `POST /api/v1/github-app/installations/discover`) and on every token mint (agent create, start, restart, token refresh, status checks, Hub-side clones/pulls, skill/resource imports, trigger enrichment, and `github.comment`):

- **Host**: The project's `gitRemote` must parse as `owner/repo` on the configured GitHub host (`github.com`, or the host derived from `github_app.api_base_url`).
- **Coverage**: The installation must exist in the Hub store, have status `active`, and have `account_login` matching the remote owner (case-insensitive).
- **Proof** (one of):
  - **Admin binding**: A Hub user holding project update access and `hub.github_app.update` on the `hub` resource explicitly binds the installation (in the project GitHub page's **Connection** tab, via `scion project github bind`, or via `PUT /api/v1/projects/{id}/github-installation` with `{"installation_id": <int>}`), recording the server-owned `scion.dev/github-installation-binding` annotation (`installation_id`, normalized `remote`, `bound_by`, and `bound_at`). Admin bindings allow write-capable token permissions.
  - **Creator GitHub identity**: The project creator's user-scope `GITHUB_TOKEN` secret proves at least `pull` access to `owner/repo` via `GET /repos/{owner}/{repo}` on GitHub (`push` access allows write permissions; `pull`-only proof caps minted tokens to read-only). The App's own installation token is never used as proof.
- **Fail-closed**: Any inconclusive check (store or secret lookup error, GitHub API error, timeout, or rate limit) refuses with `association_check_failed` and mints no token; definitive failures refuse with `association_unauthorized`. Repeated identical token-mint refusals for the same project, installation, and reason are logged once per state change (logging again if the installation or refusal reason changes, or after a successful authorization).

#### Automation-created projects
Because auto-association at project creation, on webhooks, and via `POST /api/v1/github-app/installations/discover` enforces the same proof rules, a project with no creator or whose creator has no user-scope `GITHUB_TOKEN` secret with repository access (for example, a project created by a service account or automation) is never auto-associated. Bind these projects explicitly as an administrator (see [Hub admin binding](/scion/hosted/user/github/#option-1-hub-admin-binding-recommended)).

#### Re-validation at token mint
Every token mint re-validates the association live (creator GitHub repository-access checks are cached for 10 minutes on grants and 1 minute on denials, and invalidated whenever the association changes). For an admin binding, minting verifies that the annotation's `installation_id` matches the project's installation, its `remote` still matches the project's normalized `gitRemote`, and the `bound_by` user still exists, has `active` status, and is still granted `hub.github_app.update` on the `hub` resource by the Hub's authorization service (role bindings, not only `User.Role`).

If the binder is deactivated, deleted, or loses `hub.github_app.update`—or if the project's `gitRemote` changes—the admin binding stops validating. Unless the project creator's own user-scope `GITHUB_TOKEN` independently proves repository access, subsequent token mints are refused (`association_unauthorized`), the project's `githubAppStatus` is set to `error` (`association_unauthorized`), and another authorized administrator must re-bind the installation.

#### Cross-project token source and auditing existing associations
On agent create, start, restart, and token refresh, the Hub mints GitHub App installation tokens from the agent's own project, or, when the agent's project has no installation configured, from the project named by the `scion.dev/github-token-source-project` label only when the agent's authoritative source user is active and holds `agent.create` in that source project (and that source project's installation association is authorized).

Associations recorded before association authorization enforcement existed are not migrated; at their next token mint they are re-validated against the rules above and stop yielding tokens if neither an active admin binding nor creator `GITHUB_TOKEN` proof holds. Administrators holding `hub.github_app.read` can audit every associated project in the **Project Associations** section on **Admin → Integrations → GitHub** or at `GET /api/v1/github-app/installations/association-report` (cached for 10 minutes; optional `?refresh=true` forces a full rebuild, rate-limited to once per minute with `429` and `Retry-After`). Each entry reports `authorized`, `basis` (`admin_binding`, `creator_push`, or `creator_pull`), `write_allowed`, `error_code`, and `reason`. To remediate an unauthorized project, see [Connecting a project](/scion/hosted/user/github/#connecting-a-project).

### Default Token Permissions
When a project has no stored per-project GitHub token permissions, token minting intersects the default permission set (`contents: write`, `pull_requests: write`, `issues: write`, `metadata: read`) with the permissions granted to the GitHub App and caps any `write` to `read` for `pull`-only creator proofs. Projects with explicit stored permissions request their stored set unchanged (still capped to read-only under a `pull`-only proof, which drops `workflows: write` because GitHub has no read level for it). See [Token permissions](/scion/hosted/user/github/#token-permissions) in Working with GitHub.

### Webhook Secret
Moved to [Where the secrets live](/scion/hosted/single-node/github-app/#where-the-secrets-live), [Webhook failures](/scion/hosted/single-node/github-app/#webhook-failures), and [Running without webhooks](/scion/hosted/single-node/github-app/#running-without-webhooks) in GitHub App Setup.

### Private Key Precedence
Moved to [Where the secrets live](/scion/hosted/single-node/github-app/#where-the-secrets-live) in GitHub App Setup.

### Permissions and Events for GitHub Triggers
Moved to [Step 1: Register the GitHub App on GitHub](/scion/hosted/single-node/github-app/#step-1-register-the-github-app-on-github) and [Repository routing](/scion/hosted/single-node/github-app/#repository-routing) in GitHub App Setup. For project-level trigger rules and commands, see [Working with GitHub](/scion/hosted/user/github/#automation).

### Upgrading an Existing App for Triggers
Moved to [Upgrading an existing App for triggers](/scion/hosted/single-node/github-app/#upgrading-an-existing-app-for-triggers) in GitHub App Setup.


## Session Revocation

Administrators can force any user to re-authenticate by revoking all of their active web sessions. This is useful for incident response, credential compromise, or when offboarding a user who is still logged in.

- **Web Dashboard**: On the Admin Users page, open the actions menu for a user and select **Revoke Sessions**.
- **API**: `POST /api/v1/users/:id/revoke-sessions` (requires admin privileges).

Revocation increments the user's `session_generation` counter and takes effect immediately across every user-authenticated surface:
- **Cookie-based web sessions**: invalidated on the next HTTP request, redirecting the browser to the login page.
- **Hub-issued user JWTs (`access`, `refresh`, and `cli` tokens)**: carry the `sg` claim and are checked against the user's stored `session_generation` on token validation and refresh. Any token whose `sg` is absent or does not equal the user's current `session_generation` is rejected with `401` (`session_revoked` when `sg` is behind or absent, or `session_generation_ahead` if `sg` is ahead).
- **Conduit sessions and user streams**: when a Conduit session or stream is authenticated with a Hub user token, the Hub captures the token's `session_generation` and compares it on the session handshake and on the periodic stream re-check, closing the session or stream (`session revoked`, `4401` on attach streams) as soon as the user's `session_generation` changes.

User Access Tokens (`scion_pat_`), agent tokens, dev tokens, and trusted-proxy sessions are unaffected; revoke those through their own mechanisms ([UATs](/scion/hosted/user/personal-access-tokens/), agent credential reset via [`scion reset-auth`](/scion/reference/cli/#scion-reset-auth)).

## CLI Authentication

Users can authenticate the CLI against a Scion Hub using the following flow:

1.  **Login**: `scion hub auth login` opens a browser to the dashboard login page.
2.  **Exchange**: After successful login, the dashboard provides a token (or the CLI exchanges a code).
3.  **Storage**: The token is stored in `~/.scion/config.json`.

## Agent Authentication

Agents are automatically authenticated. When the Hub dispatches an agent to a Runtime Broker, it includes a one-time-use **Agent Token**.
- The agent uses this token for all calls back to the Hub (e.g., updating status, streaming logs).
- Tokens are scoped to the specific agent and its project.
- Tokens have a default expiration of **10 hours** (`DefaultAgentTokenDuration`), and `sciontool` automatically refreshes the token approximately 2 hours before expiry so long-running agents maintain valid authorization throughout extended tasks.
- See [Token Claims Reference](/scion/hosted/single-node/auth/#token-claims-reference) for the complete Hub Agent JWT and OIDC Identity Token claim matrix.
- A Hub-dispatched create, start, or restart requires this Hub-issued token: if the Hub issues none, the Runtime Broker removes any previous `~/.scion/scion-token` file and fails the start with `500 runtime_error` (`the hub issued no agent token for this start; check the hub's agent token service`), starting no container (and leaving the agent stopped on a restart). The Runtime Broker never substitutes its own `SCION_AUTH_TOKEN` or `SCION_DEV_TOKEN`, and any `SCION_AUTH_TOKEN` configured in an agent's or harness-config's environment settings is stripped and ignored with a start warning.
- When `server.keyring_file` is configured (or `server.jwt.emit_version` is `"keyring"`), the Hub signs agent and user JWTs with the active generation of the keyring's signing ring (writing that generation's key ID in the JWT protected `kid` header when `emit` is `"versioned"` or `server.jwt.emit_version` is `"keyring"`) and verifies tokens by `kid` against the keyring while still accepting unversioned tokens during rotation (`signing.legacy_read_ids` / `server.jwt.accept_legacy`; see [`server.keyring_file`](/scion/reference/server-config/#environment-variables)).

## User Access Tokens

For programmatic access (e.g., CI/CD pipelines), the Hub supports **user access tokens (UATs)**.
- Tokens can be generated via the Web Dashboard or CLI (`scion hub token create`).
- Tokens are prefixed with `scion_pat_` (a legacy artifact of the older "personal access token" name).
- Use the `Authorization: Bearer <token>` header in your requests.
- User- and Hub-level environment variables and secrets (`scope=user` and `scope=hub`) require an interactive login (`scion hub auth login` or a web session) and refuse user access tokens with `403 Forbidden` (`details.reason: "CREDENTIAL_MANAGEMENT"`).

See [User Access Tokens](/scion/hosted/user/personal-access-tokens/) for the full user-facing guide.