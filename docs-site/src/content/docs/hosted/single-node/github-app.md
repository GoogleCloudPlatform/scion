---
title: GitHub App Setup
description: Register a GitHub App, connect it to your Scion Hub, and give agents short-lived GitHub installation tokens.
---

**What you will learn**: How to register a GitHub App for your Hub, configure its credentials in **Admin → Integrations → GitHub**, install and sync it on a GitHub organization or account, set the extra read-only repositories policy and repository routing, and verify, troubleshoot and rotate the integration.

:::note[Applies to any hosted tier]
The GitHub App integration is a Hub feature. It works the same way on a single-node or HA Hub, and on a workstation server that GitHub can reach. For the authorization model behind it, see [GitHub App Integration](/scion/hosted/single-node/auth/#github-app-integration) in Auth & Tenancy. For project-level setup (connecting a project, token permissions, extra read-only repositories, and GitHub automation), see [Working with GitHub](/scion/hosted/user/github/).
:::

## Overview

With a GitHub App configured, the Hub mints **GitHub App installation tokens** for each project's repository instead of relying on long-lived personal access tokens:

- **Scoped, short-lived tokens**: each token is limited to the project's repository and to the project's token permissions, and expires after about an hour (GitHub's limit).
- **Automatic refresh**: on agent create, start and restart the Hub injects a fresh token as `GITHUB_TOKEN`. Inside the container `sciontool` refreshes it about 10 minutes before it expires, and its git credential helper (`sciontool credential-helper`) supplies a current token to `git` on demand.
- **Installation tracking**: the Hub records each installation of the App and keeps its status (`active`, `suspended`, `deleted`) current from webhooks, discovery and a periodic health check.
- **GitHub triggers (optional)**: with webhooks and the `hub.triggers` and `hub.github_triggers` [experiments](/scion/reference/experiments/#server-experiments-with-notes) enabled, GitHub events can start or message agents. Installation-token agents dispatched by GitHub triggers default to the `baseline` agent role (configurable via project annotation `scion.io/default-installation-agent-role` or Hub `agent_defaults.default_installation_agent_role`; see [GitHub triggers reference](/scion/hosted/user/github-triggers/#security-guidance)). This guide covers the Hub-level App settings, readiness checks, and repository routing; project-level automation is documented in [Working with GitHub](/scion/hosted/user/github/#automation).

If a project has no usable installation, agents fall back to a `GITHUB_TOKEN` secret, as described in [Projects (Hub-managed vs Linked)](/scion/workstation/git-projects/#option-b-personal-access-tokens).

### Prerequisites

- A running Hub (see [Hub Setup](/scion/hosted/single-node/hub-server/)) and a Hub admin account. Reading or updating `/api/v1/github-app` routes, syncing installations, and binding an installation to a project require the `hub.github_app.read` or `hub.github_app.update` permission, which Hub admins hold.
- Permission to create a GitHub App for, and install it on, the GitHub organization or personal account that owns your repositories.
- A public HTTPS URL for the Hub (`server.hub.public_url`) if you want webhooks — or, on a Hub behind an authenticating proxy such as Google IAP, an active [public unauthenticated ingress](/scion/hosted/ha/auth-proxy-iap/#public-unauthenticated-ingress-webhooks-oidc-health-probes) origin (`server.hub.public_ingress.url`). GitHub must be able to reach `<webhook-origin>/api/v1/webhooks/github`. The setup redirect after installation (`/github-app/setup`) only needs to be reachable from the installing user's browser and always stays on `server.hub.public_url`.

## Step 1: Register the GitHub App on GitHub

1. On GitHub, open **Settings → Developer settings → GitHub Apps → New GitHub App**. To create the App for an organization, start from the organization's settings instead.
2. Fill in the general settings:

   | GitHub field | Value |
   | :--- | :--- |
   | **GitHub App name** | Any unique name, for example `acme-scion`. Its slug forms the installation URL. |
   | **Homepage URL** | Your Hub's public URL. GitHub requires a value; the Hub does not use it. |
   | **Callback URL** / **Request user authorization (OAuth) during installation** | Leave empty and unchecked. The Hub does not use the App's user authorization flow. |
   | **Setup URL** (under *Post installation*) | `https://<hub-public-url>/github-app/setup` (always the authenticated Hub origin, never `server.hub.public_ingress.url`). Check **Redirect on update** so the Hub also hears about repository selection changes made from GitHub. |
   | **Webhook → Active** | Checked if the Hub is reachable from GitHub; otherwise uncheck it (see [Running without webhooks](#running-without-webhooks)). |
   | **Webhook URL** | `https://<hub-public-url>/api/v1/webhooks/github`, or `https://<public-ingress-host>/api/v1/webhooks/github` when `server.hub.public_ingress.url` is active (advertised automatically by `GET /api/v1/github-app` unless the `webhooks` category is disabled). |
   | **Webhook secret** | A long random value, for example from `openssl rand -hex 32`. Keep it for Step 2. |

3. Under **Permissions**, set the repository permissions. The Hub's default token permissions are `contents`, `pull_requests` and `issues` at write and `metadata` at read, so for full functionality grant:

   | Repository permission | Access |
   | :--- | :--- |
   | **Contents** | Read and write |
   | **Pull requests** | Read and write |
   | **Issues** | Read and write |
   | **Metadata** | Read-only (selected automatically) |
   | **Checks** | Read-only (optional; needed only for `github.check_suite` triggers and the `ci_completed` preset) |

   Grant **Checks** (read-only) if you use `github.check_suite` triggers or the `ci_completed` preset; grant **Checks** (at the level needed), **Actions**, or **Workflows** if you also give a project those token permissions (see [Token permissions](/scion/hosted/user/github/#token-permissions)). **Workflows** (read and write; GitHub offers no read-only level) is what lets agents push changes to `.github/workflows/`; **Actions** does not. With it, an agent in a project that opts in can change workflows that run with the repository's secrets, so grant it only if some project needs it.

   :::caution[Token permissions are capped at the App's permissions]
   For a project without its own token permissions, the Hub caps the defaults at what the App grants: it drops any permission the App lacks and lowers `write` to `read` where the App grants only read. An App with only **Contents** and **Metadata**, for example, gets git-only tokens and stays healthy (`ok`) as long as at least one default permission overlaps. The Hub refuses the token and marks the project `degraded` (`permission_denied`) if the App grants none of the defaults, or fails closed (`token_mint_failed`) if it can't read the App's permissions.

   Project token permissions you set explicitly are not capped: if they ask for more than the App grants, GitHub refuses the token and the project shows `degraded` (`permission_denied`).
   :::

4. Under **Subscribe to events**, configure the webhook event subscriptions:
   - **Required for GitHub triggers:** **Pull requests**, **Issues**, **Issue comments**, **Pull request reviews**, and **Pull request review comments** (plus **Installation** and **Installation repositories**, which GitHub sends to every App with an active webhook and the Hub always handles for installation lifecycle tracking). The Hub reports trigger readiness only when these five trigger events are subscribed and **Contents**, **Issues**, **Pull requests** (read-and-write), and **Metadata** (read-only) are granted.
   - **Optional families:**
     - **Push** — enables `github.push` triggers (needs **Contents**, already granted above).
     - **Check suite** — enables `github.check_suite` triggers and the `ci_completed` preset (needs **Checks: Read-only** above).

   `scion trigger github status` and the **Triggers Readiness** section also list optional event families that are not subscribed and missing optional permissions (and trigger creation and validation warn when targeting an unsubscribed optional family); GitHub's **Recent Deliveries** remains the ground truth.
5. Under **Where can this GitHub App be installed?**, choose **Only on this account** to keep it to your organization or account, or **Any account** to let others install it.
6. Click **Create GitHub App** and note the **App ID** shown on the App's settings page.
7. Under **Private keys**, click **Generate a private key**. GitHub downloads a `.pem` file. The Hub accepts PKCS#1 (`BEGIN RSA PRIVATE KEY`) and PKCS#8 (`BEGIN PRIVATE KEY`) RSA keys.

:::danger[Protect the private key]
The private key lets anyone act as your App on every installation. Store it as a secret, never commit it, and delete local copies once the Hub has it.
:::

## Step 2: Configure the GitHub App on the Hub

Configure the App either in the web UI, which is the usual path, or in deployment configuration. The non-secret fields form the `github_app` section of the [Layer-1 operational settings](/scion/reference/admin-settings/): `app_id`, `api_base_url`, `webhooks_enabled`, `installation_url`, `private_key_path`, `app_slug`, `command_mention_aliases`, and `extra_repos_policy`.

### Option A: Web UI (recommended)

1. Sign in as a Hub admin and open **Admin → Integrations → GitHub** (`/admin/integrations/github`).
2. Fill in the **GitHub App Configuration** section:
   - **App ID**: the numeric App ID from Step 1.
   - **API Base URL**: leave empty for `github.com`. For GitHub Enterprise Server, enter the API URL, for example `https://github.example.com/api/v3`; for GitHub Enterprise Cloud with data residency, `https://api.<subdomain>.ghe.com`. The Hub derives the git host that project remotes must use from this URL.
   - **Private Key (PEM)**: paste the full contents of the `.pem` file.
   - **Webhook Secret**: the webhook secret from Step 1.
   - **Webhooks**: turn on if you configured an active webhook.
   - **Public Installation URL**: `https://github.com/apps/<app-slug>/installations/new`. Project pages show this link to admins whose project has no installation yet.
3. Click **Save GitHub App Configuration**. The badge in the section header changes to **Configured** once the App ID and a private key are present.

The save is applied to the running Hub without a restart, except for setting or changing `app_id` (see [Restart once after the first configuration](#restart-once-after-the-first-configuration)). The Hub stores the private key and webhook secret as Hub-scoped secrets named `GITHUB_APP_PRIVATE_KEY` and `GITHUB_APP_WEBHOOK_SECRET`, and the other fields in the `github_app` section of the Hub database. The UI never shows the stored secrets again: leave a secret field empty to keep its current value. When the `github_app` section is managed in the database, **Reset to bootstrap** reverts the non-secret fields to their deployment-provided values.

The same save is available as `PUT /api/v1/github-app` with any of `app_id`, `private_key`, `webhook_secret`, `api_base_url`, `webhooks_enabled`, `installation_url`, and `extra_repos_policy`. Because it manages credentials, this route requires an interactive session and refuses user access tokens with `403`.

### Option B: Deployment configuration

Set the App in `settings.yaml` under `server.github_app`, or through environment variables:

```yaml
server:
  github_app:
    app_id: 123456
    private_key_path: /etc/scion/github-app.pem
    webhooks_enabled: true
    installation_url: https://github.com/apps/acme-scion/installations/new
    extra_repos_policy: project_admin
```

| Setting | Environment variable |
| :--- | :--- |
| `app_id`, `api_base_url`, `webhooks_enabled`, `installation_url`, `private_key_path`, `extra_repos_policy` (seed values for the Layer-1 section) | `SCION_SEED_SERVER_GITHUBAPP_APPID`, `SCION_SEED_SERVER_GITHUBAPP_APIBASEURL`, `SCION_SEED_SERVER_GITHUBAPP_WEBHOOKSENABLED`, `SCION_SEED_SERVER_GITHUBAPP_INSTALLATIONURL`, `SCION_SEED_SERVER_GITHUBAPP_PRIVATEKEYPATH`, `SCION_SEED_SERVER_GITHUBAPP_EXTRAREPOSPOLICY` |
| `private_key` (PEM contents) | *(none — upload in **Admin → Integrations → GitHub**, set `private_key_path`, or set `server.github_app.private_key` in `settings.yaml`)* |
| `webhook_secret` | *(none — save in **Admin → Integrations → GitHub** or set `server.github_app.webhook_secret` in `settings.yaml`)* |

The non-secret values seed the `github_app` section until an admin saves it in the UI; after that the database value wins (see [Admin Settings Model](/scion/reference/admin-settings/)). `private_key` and `webhook_secret` are read only at startup and are never written to the database.

Administrators can also set optional trigger mention settings in the `github_app` operational settings section: `app_slug` (fallback override when `GET /app` metadata is unavailable) and `command_mention_aliases` (additional `@<alias>` handles accepted alongside `@<app-slug>`).

### Where the secrets live

- **Private key**: the Hub uses the first one it finds: a key held in memory (from `private_key` in `settings.yaml`, or from a UI save since the last restart), then the file at `private_key_path`, then the stored `GITHUB_APP_PRIVATE_KEY` secret.
- **Webhook secret**: a value from `settings.yaml` (or a UI save since the last restart) wins over the stored `GITHUB_APP_WEBHOOK_SECRET` secret.
- **Storage**: with an external secret backend (such as GCP Secret Manager, `server.secrets.backend`), the two secrets are stored there. Otherwise the default `local` backend stores them in the Hub database, encrypted with the Hub's value cipher. The cipher is keyed from the keyring's `encryption` ring when [`server.keyring_file`](/scion/reference/server-config/#environment-variables) is set, and otherwise from the legacy key derived from the session secret. The secrets are stored as plaintext only when the Hub has neither a keyring file nor a session secret.

:::caution[Choose one source for each secret]
Because a startup value wins, a key set by `private_key_path` or `settings.yaml` replaces a key uploaded in the UI at the next restart. When that happens, **Admin → Integrations → GitHub** shows an override warning along with the active key source. Configure each secret in one place only, and rotate it in that same place.
:::

### Restart once after the first configuration

The agent dispatcher attaches the App's token minter at startup, and only when an App ID is set then. After setting `app_id` for the first time, restart the Hub so agents receive App tokens when they start. A save that changes `app_id` is reported as pending a restart for this reason. Discovery, webhooks and the project status check work without the restart.

The periodic installation health check needs no restart. It runs every 24 hours when `webhooks_enabled` is on and every 6 hours when it is off. Saving `app_id` or `webhooks_enabled`, in the UI or the API, reschedules it at once, and clearing `app_id` stops it.

## Step 3: Install the App and sync installations

1. Open the App's public page (`https://github.com/apps/<app-slug>`, the same as the **Public Installation URL**) and click **Install**, or use **Install App** in the App's settings.
2. Choose the organization or account and select **All repositories** or the repositories your agents will work on.
3. GitHub redirects the browser to the Setup URL. The Hub looks the installation up on GitHub, records it with its account and repository list, associates matching projects when the association is authorized, and redirects to the **GitHub App Setup** page (`/github-app/installed`), which lists your GitHub projects and their status.

The Hub also learns about installations in these ways:

- **Webhooks**: `installation` events (`created`, `deleted`, `suspend`, `unsuspend`, `new_permissions_accepted`) and `installation_repositories` events (`added`, `removed`) update the stored installation.
- **Discovery**: **Discover from GitHub** in the **Installations** section of **Admin → Integrations → GitHub**, or `POST /api/v1/github-app/installations/discover`, lists every installation of the App from GitHub, records or updates each one, and associates matching authorized projects. Use it after installing without a Setup URL or webhook, or to catch up after missed deliveries.
- **Manual record**: `POST /api/v1/github-app/installations` with `installation_id` and `account_login` records an installation without contacting GitHub. It does not associate any projects: bind them or run discovery afterwards.

The **Installations** section shows each installation's account, type, repository count, ID and status. `GET /api/v1/github-app/installations` returns the same records, with optional `account_login` and `status` filters.

## Extra read-only repositories policy

When the `hub.github_extra_repos` [experiment](/scion/reference/experiments/#server-experiments-with-notes) is enabled, a project associated with a GitHub App installation can list sibling repositories from the same installation for read-only cloning and Hub-side `gh://` skill resolution.

The Hub-level `github_app.extra_repos_policy` setting controls who may edit a project's extra repositories list and whether extra-read token minting is allowed hub-wide. Configure it in the **Extra Read-Only Repositories Policy** section on **Admin → Integrations → GitHub**, via `PUT /api/v1/github-app` (`{"extra_repos_policy": "..."}`), or in `settings.yaml` under `server.github_app.extra_repos_policy`:

| Value | UI label | Effect |
| :--- | :--- | :--- |
| `project_admin` *(default)* | **Project admins (default)** | Project admins (callers with project update access) and Hub admins can configure extra read-only repositories in the project's installation. |
| `hub_admin` | **Hub admins only** | Only Hub admins with `hub.github_app.update` can modify extra read-only repositories on projects. |
| `off` | **Disabled** | Blocks all edits and immediately refuses extra-read token minting across the Hub. |

Any unrecognized value fails closed as disabled until a valid policy is saved. For project-level setup and agent behavior, see [Extra read-only repositories](/scion/hosted/user/github/#extra-read-only-repositories) in Working with GitHub.

## Repository routing

When the `hub.github_triggers` [experiment](/scion/reference/experiments/#server-experiments-with-notes) is enabled and multiple projects on the same Hub are associated with the same installation and repository (`owner/repo`), GitHub trigger events fan out to every candidate project unless a Hub admin pins a **primary project** for that repository.

Manage primary projects in any of three ways:

- **Web UI**: open **Admin → Integrations → GitHub** and scroll to the **Repository Routing** section. Filter by installation if you have more than one, pick a project in the **Primary project** column (or `— fan out to all —` to clear it), and check the **Status** badge:
  - `ok`: a primary project is pinned and is a current candidate for the repository.
  - `none`: no primary project is set; events fan out to all candidate projects (rows with more than one project show a `multi-project` warning badge).
  - `stale_primary`: the pinned primary project is no longer an active candidate; the Hub fails open and fans out to all candidate projects rather than dropping events until an admin selects a new primary or clears it.
- **CLI**: use `scion trigger github primary list`, `scion trigger github primary set <owner/repo>`, and `scion trigger github primary unset <owner/repo>`.
- **API**: `GET /api/v1/github-app/repo-routing` (optional `?installation=<id>`), `PUT /api/v1/github-app/repo-routing/{owner}/{repo}` (`{"installation_id": <id>, "primary_project_id": "<project-id>"}`; returns `409 not_a_candidate` if the project is not a current candidate), and `DELETE /api/v1/github-app/repo-routing/{owner}/{repo}?installation=<id>`.

Deleting a project automatically clears any primary-routing entries that pointed to it.

## Upgrading an existing App for triggers

If your GitHub App was originally registered for Git authentication alone, upgrade it before using GitHub triggers (`hub.triggers` and `hub.github_triggers`):

1. **Enable webhooks** on the GitHub App (`<webhook-origin>/api/v1/webhooks/github`, where `<webhook-origin>` is `server.hub.public_ingress.url` when public ingress is active or `server.hub.public_url` otherwise) and ensure **Webhooks** is enabled and a matching **Webhook Secret** is saved in **Admin → Integrations → GitHub**.
2. **Update Permissions & events on GitHub**:
   - Raise **Issues** repository permission to **Read and write** (keeping **Contents: Read and write**, **Pull requests: Read and write**, and **Metadata: Read-only**), and optionally grant **Checks: Read-only** (optional; needed for `github.check_suite` triggers and the `ci_completed` preset). `Issues` read access is required for GitHub to deliver `issue_comment` events on both issues and pull request conversations, and write access is required for comment replies.
   - Under **Subscribe to events**, check **Pull requests**, **Issues**, **Issue comments**, **Pull request reviews**, and **Pull request review comments** (plus **Push** if you want push triggers, and **Check suite** if you want `github.check_suite` triggers or the `ci_completed` preset), keeping **Installation** and **Installation repositories** enabled, then save changes.
3. **Have installation owners accept the new permissions**: event subscription changes for already-granted permissions take effect immediately, whereas any permission change (such as raising **Issues** to read-and-write or adding **Checks: Read-only**) requires each installation's organization or account owner on GitHub to re-approve the App's updated permissions. Until accepted, token mints requesting `issues: write` fail and GitHub withholds events that depend on the newly added or raised permissions for that installation. Once accepted, GitHub sends `installation` (`action: "new_permissions_accepted"`), which refreshes the Hub's cached App metadata and resets affected projects from `degraded` (`permission_denied`) back to `unchecked`.
4. **Verify readiness**: open the **Triggers Readiness** section on **Admin → Integrations → GitHub** (click **Sync Permissions** in the **Installations** section first if webhooks did not refresh the cached metadata, then click **Refresh**), run `scion trigger github status`, or inspect `triggers` on `GET /api/v1/github-app` to confirm `ready` is `true` with empty `missing_events` and `missing_permissions`.
5. **Verify live event deliveries**: open your App's settings on GitHub → **Advanced → Recent Deliveries** and filter by event as the ground truth for whether GitHub is sending a given event family (including optional families such as `push` and `check_suite`, which readiness reports as optional missing items rather than blocking `ready`).

## Step 4: Associate projects and verify agent access

A project uses an installation only when the **association is authorized** (the project remote matches the App's GitHub host, the installation is `active` for that owner, and either a Hub admin bound it or the project creator's user-scope `GITHUB_TOKEN` proves repository access). The full authorization and re-validation rules are documented in [Project Association](/scion/hosted/single-node/auth/#project-association).

All project-level setup — connecting a project, configuring token permissions, adding extra read-only repositories, setting up GitHub automation, and checking connection status — is done under **Integrations → GitHub** (`/projects/{id}/integrations/github`) or with `scion project github`. See [Working with GitHub](/scion/hosted/user/github/).

### Automatic association

Moved to [Creator proof (self-service)](/scion/hosted/user/github/#option-2-creator-proof-self-service) in Working with GitHub. For the underlying authorization rules, see [Project Association](/scion/hosted/single-node/auth/#project-association).

### Admin binding

Moved to [Hub admin binding](/scion/hosted/user/github/#option-1-hub-admin-binding-recommended) in Working with GitHub (using the project GitHub page's **Connection** tab or `scion project github bind|unbind`).

### Project token permissions

Moved to [Token permissions](/scion/hosted/user/github/#token-permissions) in Working with GitHub (using the project GitHub page's **Agent access** tab or `scion project github permissions`).

### Verify

Moved to [Checking, configuring, or removing a connection](/scion/hosted/user/github/#checking-configuring-or-removing-a-connection) in Working with GitHub.

## Step 5: Verification, troubleshooting and rotation

### Check the Hub's configuration

On **Admin → Integrations → GitHub**, you can inspect:

- **GitHub App Configuration**: status (**Configured** / **Not configured**), active private key source, and the last seen GitHub API rate limit.
- **Installations**: recorded installations, plus **Discover from GitHub** and **Sync Permissions** (`POST /api/v1/github-app/sync-permissions`), which re-reads the App's permissions from GitHub and marks any project whose stored token permissions exceed them — or any default-permissions project when the App grants none of the defaults — as `degraded` (`permission_denied`). The periodic health check runs the same comparison.
- **Triggers Readiness** (when `hub.github_triggers` is enabled): shows whether webhooks, the webhook secret, subscribed events, and App permissions satisfy trigger requirements, along with the cached `@<app-slug>` and last check time. The same data is returned under `triggers` by `GET /api/v1/github-app` and displayed by `scion trigger github status`.
- **Project Associations**: lists every associated project's repository, authorization `basis` (`admin_binding`, `creator_push`, or `creator_pull`), write access, extra-repos count, and authorization status, with a **Refresh** button. The API equivalent is `GET /api/v1/github-app/installations/association-report` (add `?refresh=true` to rebuild it; rebuilds are rate-limited to one per minute with `429` and `Retry-After`).

`GET /api/v1/github-app` returns `app_id`, `api_base_url`, `webhooks_enabled`, `installation_url`, `extra_repos_policy`, `configured`, `has_private_key`, `private_key_source`, `private_key_overrides_secret`, `has_webhook_secret`, and `rate_limit` (plus `triggers` when `hub.github_triggers` is enabled). Secrets are never returned.

### Project status codes

A project's GitHub App status is `unchecked`, `ok`, `degraded` or `error`, with one of these error codes:

| Code | Meaning | Fix |
| :--- | :--- | :--- |
| `private_key_invalid` | GitHub rejected the App's JWT. | Upload a current private key for this App ID. |
| `app_not_found` | GitHub does not know the App ID. | Correct the **App ID** (and **API Base URL** for GitHub Enterprise). |
| `installation_revoked` | The installation no longer exists. | Reinstall the App on the account, then run **Discover from GitHub**. |
| `installation_suspended` | The installation is suspended. | Have the account owner unsuspend it on GitHub. |
| `repo_not_accessible` | The installation does not cover the repository. | Add the repository to the installation on GitHub. |
| `permission_denied` | Stored project token permissions ask for more than the App or installation grants, or the project uses the defaults and the App grants none of them. | Add the permission to the App and have the installation owner accept it, or set the project's token permissions to what the App grants. |
| `association_unauthorized` | The association failed the host, account or proof check. | Bind the installation as an admin, or have the creator store a `GITHUB_TOKEN` with access to the repository. |
| `association_check_failed` | The association check could not complete. | Retry; check the Hub logs for GitHub errors or rate limits. |
| `token_mint_failed` | Other token mint failures, such as a missing App ID or private key. | Check the configuration and the Hub logs. |

### Webhook failures

Check **Advanced → Recent Deliveries** in the App's settings on GitHub for the Hub's response:

- **`413`** (`payload_too_large`): the webhook request body exceeded the Hub's 10 MiB limit (`request body too large`). Oversized bodies are rejected before signature checking, so GitHub receives `413` without authenticating the delivery.
- **`503`** (`GitHub webhook is not configured`): the Hub has no webhook secret. It rejects every delivery rather than accept unsigned events. Set the webhook secret.
- **`401`** (`invalid webhook signature`): the secret on GitHub and on the Hub differ, or a proxy altered the body or dropped the `X-Hub-Signature-256` header.
- **No delivery reached the Hub**: check that `<webhook-origin>/api/v1/webhooks/github` (`server.hub.public_ingress.url` when public ingress is active, otherwise `server.hub.public_url`) is reachable from GitHub through your firewall and reverse proxy.

A `ping` delivery answers `{"status":"pong"}`. Content events answer `{"status":"ignored"}` unless both trigger experiments are on.

### Running without webhooks

If GitHub cannot reach the Hub, leave the App's webhook inactive. The Hub then learns about installations from the Setup URL redirect, from discovery, and from the health check every 6 hours, and token mints report revoked or suspended installations when agents start. GitHub triggers need webhooks.

`webhooks_enabled` does not switch webhook processing on or off: a signed delivery is processed whenever it arrives. The setting chooses the health check interval and is one of the conditions for trigger readiness.

### Rotate the private key

GitHub allows several active private keys per App, so you can rotate without downtime:

1. In the App's settings on GitHub, generate a new private key.
2. Give the Hub the new key where the current one is configured: paste it into **Private Key (PEM)** on **Admin → Integrations → GitHub** and click **Save GitHub App Configuration** (applied immediately), or replace the file at `private_key_path` (or `private_key` in `settings.yaml`) and restart the Hub.
3. Click **Recheck Status** on a project's GitHub page, or click **Sync Permissions** in **Installations**, to confirm that the Hub authenticates with the new key.
4. Delete the old key on GitHub.

Tokens already given to agents stay valid until they expire. To roll back, restore the old key on the Hub before deleting it on GitHub.

### Rotate the webhook secret

GitHub accepts only one webhook secret per App, so deliveries fail with `401` between changing it on GitHub and on the Hub. Keep that window short:

1. Generate a new secret.
2. Save it on GitHub (**Webhook secret** in the App's general settings).
3. Immediately save the same value as **Webhook Secret** on **Admin → Integrations → GitHub** (applied without a restart), or update `webhook_secret` in `settings.yaml` and restart the Hub.
4. In **Recent Deliveries** on GitHub, redeliver any delivery that failed during the change, or click **Discover from GitHub** to resynchronize installations.

## See also

- [Working with GitHub](/scion/hosted/user/github/): project-level connection, token permissions, extra read-only repositories, and GitHub automation.
- [Auth & Tenancy: GitHub App Integration](/scion/hosted/single-node/auth/#github-app-integration): association authorization model, re-validation at mint, and cross-project token source rules.
- [Triggers & Webhooks](/scion/hosted/user/triggers/): generic event triggers, webhook sources, and `scion trigger`.
- [Projects (Hub-managed vs Linked)](/scion/workstation/git-projects/): creating git projects and the personal access token alternative.
- [Agent Credentials](/scion/local/agent-credentials/): how agents receive GitHub credentials.
- [Admin Settings Model](/scion/reference/admin-settings/): Layer-1 sections, seeds and managed sections.
