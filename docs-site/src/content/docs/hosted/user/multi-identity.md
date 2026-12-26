---
title: Linked Identities (Experimental)
description: Link multiple Google accounts to one Scion profile, choose your primary identity, and merge duplicate profiles.
---

When your Hub administrator enables the [`hub.multi_identity`](/scion/reference/experiments/#server-experiments-with-notes) experiment, you can link multiple Google accounts (for example, a work Google Workspace account and a personal `@gmail.com` account) to a single Scion user profile. You can then sign in with any linked Google account while keeping one unified set of projects, agents, conversations, secrets, and access tokens.

:::note[Experimental feature]
Multi-identity profiles are currently experimental (`hub.multi_identity`, alpha, off by default). While the experiment is off, the **Linked Identities** card is hidden on `/profile/settings` and all multi-identity CLI commands and API endpoints return `404`.
:::

## Managing linked Google identities

Open **Profile → Settings** (`/profile/settings`) in the Web Dashboard and scroll to the **Linked Identities** card. Each linked Google account displays:

- Its verified email address and Google Workspace hosted domain badge (when present).
- A **Primary** badge on the identity whose email your Scion profile uses.
- A **Current session** badge on the identity that authenticated your active browser session.
- Its last sign-in timestamp.

### Linking another Google account

1. On `/profile/settings`, click **Link Google Account**.
2. If your last interactive sign-in was more than **15 minutes** ago, Scion prompts you to re-authenticate first (step-up verification, `403 step_up_required`) before starting the link.
3. Complete the Google sign-in and consent flow for the additional account. Scion verifies the account's signed OIDC ID token (with PKCE and nonce binding) and requires `email_verified: true`.

**Rules and conflicts:**

- **Domain-restricted Hubs:** When the Hub enforces `server.auth.authorized_domains` (or `domain_restricted` access mode), the Google account you are linking must itself satisfy `authorized_domains` (or `admin_emails`). Otherwise linking fails with `403 unauthorized_domain`.
- **Already claimed by another profile:** If the Google account already belongs to a different Scion profile, linking refuses with `409 identity_already_claimed` rather than silently merging accounts. Use [Merging a duplicate account](#merging-a-duplicate-account) instead (when self-service merge is enabled, the error banner offers a **Merge Another Account** button directly).
- **Non-human accounts:** GCP service accounts (`*.gserviceaccount.com`) cannot be linked to human profiles.

### Choosing your primary identity

Your **primary identity** supplies the email address stored on your Scion profile (`users.email`) and used across messaging, `@mentions`, notifications, and UI display.

To switch your primary identity, click **Make Primary** next to any other verified linked Google identity on `/profile/settings`. The change is atomic and takes effect immediately without signing you out.

### Unlinking an identity

To remove a linked Google account, click **Unlink** next to that identity on `/profile/settings` and confirm. Unlinking requires an interactive session with a fresh sign-in (within 15 minutes).

**Unlink guards and session invalidation:**

- **Last-identity guard:** You cannot unlink the sole remaining interactive identity on your profile (`409 cannot_unlink_last_identity`).
- **Primary-identity guard:** You cannot unlink your current primary identity without promoting another verified identity first (`409 cannot_unlink_primary_identity`). In the Web UI, the unlink confirmation dialog lets you select a replacement primary identity to promote and unlink atomically.
- **Immediate session invalidation:** Unlinking an identity immediately terminates every active web and CLI session, refresh token, and live stream authenticated via that identity. If you unlink the identity backing your current session, you are signed out immediately and prompted to sign in again with a remaining identity. Sessions authenticated via your other linked identities stay active.
- **Admin role re-evaluation:** If your Hub admin role came from an `admin_emails` entry matching only the unlinked identity, your role is re-evaluated immediately against your remaining verified linked identities.
- **Access tokens stay profile-scoped:** [User Access Tokens](/scion/hosted/user/personal-access-tokens/) (PATs) and MCP OAuth tokens are scoped to your Scion profile rather than an individual linked identity, so unlinking an identity does not revoke them. Revoke any token you no longer want from `/profile/tokens` (or `/profile/mcp-apps` for MCP OAuth grants).

## Merging a duplicate account

If you previously signed in with two different Google accounts and ended up with two separate Scion profiles, you can consolidate the duplicate (**source**) profile into your current (**target**) profile using self-service merge.

:::note[Hub policy]
Self-service merge is controlled by the Hub administrator setting `server.auth.allow_self_service_merge` (enabled by default when `hub.multi_identity` is on). If your Hub administrator disables it, the **Merge Another Account** button is hidden on `/profile/settings` and self-service merge endpoints return `403 self_service_merge_disabled`. Contact a Hub administrator to perform an admin-assisted merge instead.
:::

### Two-step preview and commit flow

1. Sign in to the Scion profile you want to **keep** (the target profile) and open `/profile/settings`.
2. Click **Merge Another Account** (or the inline **Merge Another Account** button shown after a `409 identity_already_claimed` link attempt).
   - Step-up re-authentication (fresh sign-in within 15 minutes) is required before starting and before committing.
3. Authenticate with the duplicate Google account (the source profile) in the Google OAuth flow to prove live control of both accounts.
4. **Review the preview:** Scion opens a confirmation dialog showing:
   - Affected entity counts (linked identities, projects, agents, group memberships, role bindings, secrets, environment variables, templates, skills, conversations, and messages).
   - **Key conflicts** for colliding user-scoped names (secrets, environment variables, templates, skills, harness configs) where you can choose `keep_target` (default; drops the source entry) or `rename_source` (preserves the source entry with a `-merged-<shortid>` / `_MERGED_<shortid>` suffix).
   - **Single-row conflicts** (for example, terminal workspaces, execution containers, or personal delegates that exist on both profiles, where the target profile's row is kept).
   - Any **blockers** that must be resolved before committing.
5. **Commit the merge:** Confirm the dialog to commit using the preview's `previewHash`. If either profile changed while you were reviewing the preview, commit fails with `409 stale_merge_preview`; re-run the preview and confirm again.

### Merge blockers and restrictions

- **Running agents on the source profile (`409 merge_blocked_running_agents`):** Stop all running agents owned by the source profile before committing the merge. The preview lists the blocking agent IDs.
- **No privilege escalation (`403 merge_privilege_escalation`):** Self-service merge cannot absorb a source profile with a higher Hub role, an `admin_emails` identity when the target is not a Hub admin, or system-scoped role bindings that the target does not already hold. Higher project-scoped or group-scoped roles on the source profile are allowed. Contact a Hub administrator when an admin account needs to be merged.
- **Domain-restricted Hubs:** On a `domain_restricted` Hub, self-service merge refuses if the source profile holds any identity outside `authorized_domains`. A Hub administrator can still perform the merge.
- **Federation conflict (`409 merge_federation_conflict`):** Two profiles that both have a `provider = "federation"` binding cannot be merged.
- **Source credentials are revoked:** On commit, all active sessions, User Access Tokens, API keys, agent delegation grants, and MCP OAuth grants belonging to the source profile are revoked (re-issue any needed tokens under the surviving profile), and the source profile is permanently tombstoned (`status = "merged"`).

## CLI commands

The `scion hub profile identities` commands manage your linked Google identities from the CLI. They are available in **human mode only** (never inside agent containers) and require `hub.multi_identity` to be enabled on the Hub.

```bash
# List linked identities on your profile (shows primary and current session)
scion hub profile identities list
scion hub profile identities list --json

# Open (or print) the Hub web UI URL to link an additional Google account
scion hub profile identities link
scion hub profile identities link --no-browser
scion hub profile identities link --json

# Promote a linked identity (by ID or email) to primary
scion hub profile identities set-primary alice@example.com

# Unlink a non-last identity (prompts for confirmation unless --yes is passed)
scion hub profile identities unlink alice@gmail.com --yes

# Atomically promote a replacement primary identity and unlink the current primary
scion hub profile identities unlink alice@example.com --new-primary alice@gmail.com --yes
```

| Subcommand | Flags | Notes |
| :--- | :--- | :--- |
| `list` | `--json` | Prints `ID`, `PROVIDER`, `EMAIL`, `DOMAIN`, `PRIMARY`, `SESSION`, and `LAST LOGIN`. |
| `link` | `--no-browser`, `--json` | Opens or prints `<hub-url>/profile/settings`. Linking always completes in the browser so CSRF cookies, step-up re-authentication, and Google OIDC PKCE verification stay in one interactive session. |
| `set-primary <identity-id-or-email>` | `--json` | Requires an interactive CLI login session (access tokens are refused). |
| `unlink <identity-id-or-email>` | `--new-primary <identity-id-or-email>`, `--yes`, `--json` | Requires an interactive CLI login session with recent sign-in. Refuses without a terminal unless `--yes` (or `--non-interactive`) is passed. |

## Related

- [Auth & Tenancy — Multi-Identity User Profiles (Admin Guide)](/scion/hosted/single-node/auth/#multi-identity-user-profiles-experimental)
- [Experiments Reference (`hub.multi_identity`)](/scion/reference/experiments/#server-experiments-with-notes)
- [User Access Tokens](/scion/hosted/user/personal-access-tokens/)
