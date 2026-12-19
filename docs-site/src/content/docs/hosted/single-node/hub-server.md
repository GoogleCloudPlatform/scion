---
title: Setting up the Scion Hub
description: Installation and configuration of the Scion Hub (State Server).
---

**What you will learn**: How to deploy, secure, and operate the Scion Hub infrastructure, including setting up persistence, configuring runtime brokers, and managing user access.

The **Scion Hub** is the central brain of a hosted Scion architecture. It maintains the state of all agents, projects, and runtime brokers, and provides the API used by the CLI and Web Dashboard.

## Core Responsibilities

- **Central Registry**: Maintains a record of all Projects (projects), Runtime Brokers, and Templates.
- **Identity Provider**: Manages user authentication (OAuth) and issues scoped JWTs for Agents and Brokers.
- **State Store**: Tracks the lifecycle, status, and metadata of all agents.
- **Task Dispatcher**: Routes agent commands from the CLI or Dashboard to the correct Runtime Broker via persistent WebSocket connections.

## Running the Hub

The Hub is part of the main `scion` binary. You can start it using the `server start` command. A full and complete production startup command will look something like this:

```bash
# Start the Hub, Web Dashboard, and a local Runtime Broker

SCION_SERVER_SESSION_SECRET=\${SCION_SERVER_SESSION_SECRET} scion --global server start --foreground --hosted --enable-hub --enable-runtime-broker --enable-web --runtime-broker-port 9800 --web-port 8080 --storage-bucket \${SCION_HUB_STORAGE_BUCKET} --auto-provide

```

:::caution[Session Secret Security]
Pass the session secret via the `SCION_SERVER_SESSION_SECRET` environment variable (e.g., through a systemd `EnvironmentFile`), **not** via the `--session-secret` CLI flag. CLI arguments are visible to any local user via `ps(1)` and `/proc/pid/cmdline`.
:::

:::note[Debug logging]
Debug logging is off by default and should stay off in production. To troubleshoot, turn it on temporarily: set `SCION_LOG_LEVEL=debug` in the Hub's environment and restart the Hub. The `--debug` startup flag turns on server debug mode, which also includes debug logs. When you are done, remove the variable or flag and restart again.
:::

This is often best managed through something like systemd

### Hub vs. Broker Processes
While they can run in the same process—known as **Combo Mode** (the default for `scion server start` with no flags, which runs in workstation mode)—they serve distinct roles:
- **The Hub** is the stateless control plane. It provides the API and Web Dashboard, and should be accessible via a public or internal URL.
- **The Broker** is the execution host. It registers with a Hub and executes agents. Brokers can run behind NAT or firewalls, as they establish outbound connections to the Hub. You can connect multiple external brokers to a single Hub.

In combo mode on GCP (Cloud Run Instances or GCE), the co-located broker
automatically detects the host's GCP service account email and project ID
from the GCE metadata server at registration time. There is no need to
configure these manually.

If you prefer to run the server in the background:
```bash
scion server start
```

To manage the background daemon, use:
- `scion server status`
- `scion server restart`
- `scion server stop`



## Configuration

The Hub is configured via the `server` section in `~/.scion/settings.yaml`.

### Basic Example
```yaml
schema_version: "1"
server:
  log_level: info
  hub:
    port: 9810       # Used in standalone mode only
    host: 127.0.0.1  # Loopback required when auth.dev_mode is true
  database:
    driver: sqlite
    url: hub.db
  auth:
    dev_mode: true
```

:::note[Combined Mode]
When running with `--enable-web`, the Hub API is mounted on the web server's port (default 8080) and the standalone Hub listener is not started. The `hub.port` setting only applies when the Hub runs without `--enable-web`.
:::

:::note[Cloud Run Instance defaults]
On Cloud Run Instances, the Hub automatically detects the environment and
applies the correct `cloudrun-sandbox` runtime profile as the default. You
do not need to configure `profiles` or `runtimes` manually — the embedded
defaults match the tier.
:::

See the [Server Configuration Reference](/scion/reference/server-config/) for all available fields.

## Authentication

The Hub supports multiple end-user authentication modes to balance ease of development with production security.

### OAuth 2.0 (Production)
Scion supports Google and GitHub as identity providers. Configuration requires creating OAuth Apps in the respective provider consoles.
See the [Authentication Guide](/scion/hosted/single-node/auth/) for detailed setup instructions.

### Dev Auth (Local Development, workstation mode)
For local testing, the Hub can auto-generate a development token:
```yaml
server:
  hub:
    host: 127.0.0.1
  auth:
    dev_mode: true
```
Dev auth requires a loopback listen host (`127.0.0.1`, `::1`, or `localhost`), both when the web server is enabled and when the Hub API runs standalone without `--enable-web`. The token is written to `~/.scion/dev-token` on startup. The CLI automatically uses this token for a loopback Hub, and browser sign-in uses a single-use launch link opened or printed by `scion server start` or `scion server open` (`POST /auth/dev-launch`, confirmation page on `GET /auth/dev-signin`, and redemption on `POST /auth/dev-signin`).

### User Access Tokens (Programmatic)

The Hub supports long-lived **user access tokens (UATs)** for CI/CD or other programmatic integrations. See [User Access Tokens](/scion/hosted/user/personal-access-tokens/).

## GCP Identity & Hub-Minted Service Accounts

The Scion Hub can manage and provision Google Cloud Platform (GCP) Service Accounts directly. This allows agents to authenticate to Google Cloud services via metadata server emulation, avoiding the need to distribute static credential files. 

### Configuration

To enable GCP identity management, the Hub itself must run with a GCP identity (e.g., attached to its GCE instance or GKE pod) that has the `iam.serviceAccounts.getAccessToken` permission for the target Service Accounts.

Ambient GCP credential detection is controlled by the Layer-0 startup setting `server.hub.gcp_ambient_identity` (env `SCION_SERVER_HUB_GCPAMBIENTIDENTITY`). On **workstation** and **test-class** (`server.hub.class: test`) Hubs it defaults to **off** so local or test instances do not silently adopt developer `gcloud` ADC or host VM credentials; set `server.hub.gcp_ambient_identity: true` to opt in. On other hosted Hubs it defaults to **on** and logs a prominent startup warning when ambient credentials are auto-detected — set `server.hub.gcp_ambient_identity: true` to confirm explicitly, or `false` to disable ambient GCP identity in any mode. See [Running a credential-free local or test Hub](/scion/reference/server-config/#running-a-credential-free-local-or-test-hub).

Minting new Service Accounts needs more than that. The Hub creates each account with its own identity, sets IAM policy on it, and deletes it again if a follow-up grant fails, so the Hub's identity needs `roles/iam.serviceAccountAdmin` on the Hub's GCP project (`roles/iam.serviceAccountCreator` alone is not enough). The Hub also needs `iamcredentials.googleapis.com` enabled to issue tokens for the accounts it mints. The single-node VM deploy script (`scripts/single-node-vm/deploy.sh`) enables the API, and grants the role to the hub VM's service account by default (config key `hub_sa_minting`). On other deployments, grant them yourself:

```bash
gcloud projects add-iam-policy-binding PROJECT_ID \
  --member="serviceAccount:HUB_SA_EMAIL" \
  --role="roles/iam.serviceAccountAdmin" --condition=None
gcloud services enable iamcredentials.googleapis.com --project=PROJECT_ID
```

`roles/iam.serviceAccountAdmin` applies to every Service Account in the project. Agents in `passthrough` GCP identity mode use the same credentials as a co-located Hub, so they hold this role too. Use `passthrough` for getting started only, and `assign` or `block` beyond that.

Administrators can configure Service Accounts via the Web Dashboard:
1. Navigate to the **Service Accounts** section in the Admin dashboard.
2. View the service account quota dashboard and configure minting capability controls.
3. Register existing GCP Service Accounts by email, or configure the Hub to mint new ones dynamically.

### Default Project Identities

Projects can be configured with default GCP identities that are automatically verified upon registration and automatically applied in the agent creation form. 

### Security & Authorization

Administrative actions for GCP Service Account management require `project-owner` (`ActionManage`) permissions to enforce strict security boundaries. Direct API access to Hub secrets from agents is explicitly blocked to prevent credential leakage.

For more details on how agents assume these identities via metadata server emulation, see the [Authentication Guide](/scion/hosted/single-node/auth/#gcp-identity--metadata-emulation).

### gs:// links in chat

An agent's assigned GCP Identity has a second use beyond Vertex AI: a
`gs://bucket/object` reference that an **agent** posts in Native Web Chat
becomes a clickable link. Clicking it fetches the object through the Hub using
the sending agent's *current* assigned Service Account, through a token minted on
demand with only the read-only `devstorage.read_only` scope — never the
broader scope the agent itself uses for Vertex AI or other Google Cloud
calls, and never a token the browser can see or reuse directly.

- **What links, and when**: only a `gs://` reference inside a message an
  agent sent. The same text in a message you send does not link — the
  Hub only ever reads an object on an agent's behalf, never a human's.
- **Which identity is used**: the sending agent's *current* assigned Service
  Account at the moment you click, resolved fresh from the message each
  time — not a snapshot from when the message was originally posted. If the
  agent's identity was later reassigned or removed, the fetch uses the new
  identity (or fails, if none is assigned).
- **Whose authority is checked**: the same rule as an agent's own token
  request (see [Token-Request Authority](/scion/hosted/ha/permissions/#token-request-authority)).
  The principal recorded as the source of the agent's assignment must still
  hold `gcp_service_account.assign` on the account and, in
  `gcp_iam_check_mode: enforce`, still pass the `actAs` check, and an
  access constraint on the sending agent applies as it does to the agent's
  token request. The sending agent must also be in good standing, as for its
  own token request: a suspended (held) agent, an agent below a suspended or
  deleted parent, or an agent whose root user is inactive or no longer in the
  project cannot open links. If any of these fails, the link fails like any
  other unavailable object.
- **Size limits and previews**: objects up to 10 MiB can be opened. PNG,
  JPEG, GIF and WebP objects preview as images; other text — including SVG,
  which is always shown as source rather than rendered — previews inline up
  to 512 KB (larger text offers Download only); binary objects show "This
  file can't be previewed." with Download.
- **Errors and the Cloud Console fallback**: an object that can't be opened
  (not found, access denied, or no Service Account currently usable) shows
  a single generic message rather than revealing which case applied; an
  object over 10 MiB shows a size-limit message instead. Every such case also
  offers an **Open in Cloud Console** link, so you can still inspect the
  object with your own Google identity and permissions.

## Project Settings & Agent Limits

The Hub provides a comprehensive UI for configuring project-level settings, ensuring administrators have control over resource allocation and project configurations. Access these settings via the Web Dashboard for any project you manage.

### Configuration Tabs

The Project Settings **Configuration** section includes tabs for agent defaults and Runtime Brokers (alongside the **Project Resources** section for project-scoped environment variables, secrets, shared directories, templates, harness configs, pre-start hooks, GCP service accounts, and skills):

- **General**: Configure the project's display name, description, and template sync settings. For git-backed projects, you can specify default branches. For hub-managed projects, you can configure external git repositories to load templates from.
- **Limits**: Define constraints on agent execution to prevent resource exhaustion.
  - **Hub-level Defaults**: Administrators can configure global default limits that apply to all projects. When a project setting is unset and the Hub has a fallback default configured for it (`GET /api/v1/projects/{projectId}/settings/resolved`), the Project Settings UI shows a **Hub fallback** badge next to the field (without revealing the server's value; see [Resolved Project Settings](/scion/reference/project-settings-resolved/)).
  - **Project-level Limits**: Overrides can be set per-project (in the Web UI or via [`scion project settings`](/scion/reference/cli/#scion-project)).
  - Limits automatically pre-populate the agent creation form and restrict maximum concurrency, runtime duration, and storage.
- **Agent Resources**: Configure default CPU, memory, and disk requests and limits for new agents.
- **Runtime Brokers**: Link and manage the auxiliary Runtime Brokers (e.g., specific Kubernetes clusters or remote Docker hosts) authorized to execute agents for this project.

### Template Synchronization

Projects support loading templates from external Git repositories, which is especially useful for non-Git-backed (hub-managed) projects. The UI accepts bare host/org/repo URLs (e.g., `github.com/org/repo`) and automatically normalizes them, appending `/.scion/templates/` unless a deeper path is specified. This synchronization can be manually triggered via the UI to immediately pull the latest templates.

## Server Maintenance & Updates

The Scion Hub provides a built-in maintenance administration panel in the Web Dashboard for managing routine server operations, updates, and synchronization.

### Maintenance Panel Operations

Administrators can trigger critical infrastructure operations directly from the dashboard:

- **Update Binary from Release (`update-binary`)**:
  - **When to run:** Run from the **Server Version & Updates** card (or via API) on binary-tier deployments (single-node VMs installed from GitHub releases) to upgrade or downgrade on demand; daily automatic updates handle routine upgrades when enabled. Updates are started from the Maintenance page only; the **Operations Settings** page header shows the running version and effective channel read-only, with a **Manage updates in Maintenance** link for super-admins.
  - **What it changes:** Takes a `target_version` (and `confirm_downgrade` equal to the resolved target tag when installing an older release above the Hub's downgrade floor; downgrades are refused without confirmation with `409 downgrade_requires_confirmation`, below the floor with `below_downgrade_floor`, and on non-SQLite stores with `downgrade_unsupported_driver`), runs an installer preflight, downloads the release and any installed Runtime Broker plugins (`scion-plugin-<name>` in `~/.scion/plugins/broker`) from pinned GitHub release asset URLs, verifies per-asset SHA256 checksums against `SHA256SUMS` and the binary's `version` output, snapshots the SQLite database and `settings.yaml` into `<install_root>/snapshots/` (keeping the last five; skipped on PostgreSQL), swaps the `scion` and plugin binaries in atomically (retaining plugin copies in `<install_root>/releases/<tag>/plugins/` on the `/opt/scion` symlink layout, restoring the previous plugin binaries on failure or startup rollback, removing its download directory before the restart, and marking its `.scion-update-` plugin staging directory `applied` once the new builds are installed so the next Hub start or update removes it, while moving any staging directory kept by a failed restore aside under `.scion-plugins-kept-` for the operator), logs a `==> Settings check` warning section when `settings.yaml` has operator warnings (such as unset `server.trusted_proxies`), and restarts the Hub (briefly interrupting connectivity; marking the update verified once the Hub API listener binds, rolling back repeated boot crashes via `scion-hub-rollback.service`, and reporting status at `GET /api/v1/admin/maintenance/update-status`). See [Maintenance (`server.maintenance`)](/scion/reference/server-config/#maintenance-servermaintenance).
  - **Dry run:** No dry-run mode; use **Check for Updates** first (preflight and downgrade-floor checks refuse invalid targets before installing).
  - **Re-run safety:** Safe to re-run; refuses the already-running version and serializes with `rebuild-server` and **Restart Hub** (`409 Conflict` while another is active).
- **Rebuild Server from Git (`rebuild-server`)**:
  - **When to run:** Run on source-tier deployments (Hubs configured with a git repository checkout) to deploy the latest commit from the configured or selected branch. When a repository path is configured, the **Server Version & Updates** card offers it under **Build from Git**.
  - **What it changes:** Runs installer preflight, fetches and hard-resets the configured git checkout (`git reset --hard`, discarding uncommitted local changes in `repo_path`), runs `make web`, rebuilds the `scion` binary (stamping the commit and build time into it), takes the same pre-update SQLite database and `settings.yaml` snapshot as **Update Binary** (skipped on PostgreSQL), installs the binary through the Hub's installer as `git-<sha12>` (staged at `<repo>/scion.rebuild` with sudoers rules on a starter hub, or into `releases/git-<sha12>/` on the `/opt/scion` layout), and restarts the Hub (briefly interrupting connectivity; the run stays `restarting` until the Hub is back on that build). It replaces the binary only, never the systemd unit: on a starter hub it compares the installed unit with `scripts/starter-hub/scion-hub.service.tmpl` in the checked-out tree and, if they differ, logs and displays a "re-provision needed" banner with the `scripts/starter-hub/gce-start-hub.sh --full` recovery steps (clearing after a matching rebuild).
  - **Dry run:** No dry-run mode; use **Check for Updates** first (preflight checks block before building on errors unless explicitly forced).
  - **Re-run safety:** Safe to re-run; serialized with `update-binary` and **Restart Hub** (`409 Conflict` while another is active).
- **Rebuild Web Frontend (`rebuild-web`)**:
  - **When to run:** Run on source-tier Hubs when only web frontend assets changed and you do not need to rebuild or restart the Go server binary.
  - **What it changes:** Fetches and hard-resets the configured git checkout (`git reset --hard`, discarding uncommitted local changes in `repo_path`) and runs `make web` to recompile web frontend assets on disk without restarting the Hub; changes take effect on the next page load. Both **Rebuild Server** and **Rebuild Web** validate the branch name (the run's `branch` parameter, or the configured repository branch) before running any git command: a name that starts with `-` is refused ("a branch name cannot start with '-'"), a name that `git check-ref-format --branch` rejects is refused ("not a valid git branch name"), and a name that `git check-ref-format --branch` expands to another branch (such as `@{-1}`) is refused ("name the branch itself"; if git cannot run, the error begins with "could not validate branch"). With git 2.44 or later, they also pass `--end-of-options` before the branch to `git checkout` and `git reset` (older releases of those two commands do not accept `--end-of-options`).
  - **Dry run:** No dry-run mode.
  - **Re-run safety:** Safe to re-run.
- **Rebuild Container Binaries (`rebuild-container-binaries`)**:
  - **When to run:** Run on source-tier developer Hubs with `SCION_DEV_BINARIES` set after updating Go source in `repo_path` so newly started agent containers mount updated `scion` and `sciontool` binaries.
  - **What it changes:** Runs `make container-binaries` in `repo_path` and overwrites Linux binaries in `.build/container/` (does not pull from git and does not restart the Hub; running containers keep their existing binaries until recreated).
  - **Dry run:** No dry-run mode.
  - **Re-run safety:** Safe to re-run.
- **Pull Container Images (`pull-images`)**:
  - **When to run:** Run on single-node or co-located Hub hosts with a local container runtime (`docker`, `podman`, or `container`) and configured `runtime.image_registry` after new harness images are published.
  - **What it changes:** Pulls `{registry}/scion-{harness}:{tag}` (default tag `latest`, optional API parameters `registry` and `tag`) into the Hub host's local container image cache only (does not pull images on remote Runtime Brokers; running containers are unaffected until recreated).
  - **Dry run:** No dry-run mode.
  - **Re-run safety:** Safe to re-run; unchanged layers are reused by the container runtime.
- **Build Harness Config Image (`build-harness-config-image`)**:
  - **When to run:** Run on single-node or workstation Hubs from a harness config's detail page (or via API with required parameter `harness_config_id`) after creating or editing a harness config's bundled `Dockerfile`. Disabled on HA hubs (refused with `403 Forbidden`), where harness-config images are built and pushed by operator CI/CD.
  - **What it changes:** Materializes the harness config's files and builds a container image via the local container runtime against the configured image registry.
  - **Dry run:** No dry-run mode.
  - **Re-run safety:** Safe to re-run; rebuilds and overwrites the target image tag.
- **Sandbox Passthrough Translation Review (`passthrough-translation-review`)**:
  - **When to run:** Run on Hubs with `gcpIamCheckMode=enforce` after broker IAM or role changes to audit `cloudrun-sandbox` agents whose GCP identity passthrough was translated to the broker's host service account.
  - **What it changes:** Nothing in default report-only mode (including runs started from the Maintenance UI). Via API with `{"params":{"block":"true"}}`, sets each failing agent's GCP identity to `block`, deactivates its service account assignment, and adds `scion.dev/gcp-identity-review=blocked` (recreate the agent to restore). Agents with `error` or `skipped` outcomes are never changed.
  - **Dry run:** Default mode is report-only (effectively a dry run).
  - **Re-run safety:** Safe to re-run.
- **Chat Retention Preview (`chat-retention-preview`)** and **Chat Retention Run (`chat-retention-run`)**:
  - **When to run:** Run from **Admin → Operations Settings → Lifecycle & Retention** (**Chat retention** panel) or the maintenance operations API (not shown as cards on **Admin → Maintenance**); available while the `hub.chat_retention` experiment is on (on by default). Run `chat-retention-preview` before enabling retention or tightening the window (works whether or not retention is enabled); run `chat-retention-run` after previewing and taking a database backup when draining a large backlog faster than the background sweep ticks (refused with `409 chat_retention_disabled` while disabled).
  - **What they change:** `chat-retention-preview` deletes nothing and records a dry-run preview summary row in `chat_retention_runs` (per-project counts only, optional API parameter `messages_retention_days` `"7"`–`"36500"`). `chat-retention-run` permanently deletes messages from conversations/topics deleted past `deleted_conversation_grace_days` and messages older than the saved window, along with dependent rows and unreferenced attachment bytes, without per-tick time budgets (chunk pauses stay; 24h cap) after waiting for any active tick.
  - **Dry run:** `chat-retention-preview` is itself a dry run; `chat-retention-run` has no dry-run flag (preview first with `chat-retention-preview`).
  - **Re-run safety:** Both are safe to re-run (idempotent). See [Chat Retention](/scion/reference/admin-settings/#chat-retention).
- **Decision Retention Preview (`decision-retention-preview`)** and **Decision Retention Run (`decision-retention-run`)**:
  - **When to run:** Run from **Admin → Operations Settings → Lifecycle & Retention** (**Decision retention** panel) or the maintenance operations API (not shown as cards on **Admin → Maintenance**); available while the `hub.decision_retention` experiment is on (on by default). Run `decision-retention-preview` before enabling settled-decision retention or changing windows/overrides (works whether or not retention is enabled); run `decision-retention-run` after previewing and taking a database backup when draining a large backlog (refused with `409 decision_retention_disabled` while disabled or with no active window).
  - **What they change:** `decision-retention-preview` deletes nothing and records a dry-run preview summary row in `decision_retention_runs` (per-project decision and answer counts only). `decision-retention-run` permanently deletes whole prompt messages whose decisions are all settled and inactive past their project's effective window, along with their answers, updates the decision facet summary, and runs without per-tick time budgets (24h cap) after waiting for any active tick.
  - **Dry run:** `decision-retention-preview` is itself a dry run; `decision-retention-run` has no dry-run flag (preview first with `decision-retention-preview`).
  - **Re-run safety:** Both are safe to re-run (idempotent). See [Decision Retention](/scion/reference/admin-settings/#decision-retention).
- **Restart Hub**: Initiates a fire-and-forget server restart (`POST /api/v1/admin/maintenance/restart`) via systemd, restricted to administrators. A modal confirmation dialog prevents accidental triggers of restarts. It is refused with `409 Conflict` while an **Update Binary** or **Rebuild Server** run is running, and once accepted it holds back new update and rebuild runs (also `409 Conflict`) until the Hub is back, for at most 2 minutes. An update that is already waiting for its own restart does not block it.

### Daily Automatic Release Updates

On the **Admin → Maintenance** page, the **Server Version & Updates** card includes an **Update automatically every day** control with a UTC hour selector (`00:00`–`23:00`, default `04:00` UTC). When enabled and active, the Hub installs the newest release on its committed channel at most once per UTC day without an operator clicking **Update**.

- **Immediate save, no restart required:** Toggling the checkbox or changing the UTC hour saves immediately via `PUT /api/v1/admin/maintenance/auto-update` (separate from the **Update** button). Changes take effect on the next scheduler tick (within about 10 minutes) without restarting the Hub. Enabling the control does **not** trigger an immediate update; use **Update** to install now.
- **Availability and disabled reasons:** The control is shown in the **Release binary** panel and can be toggled when the Hub's committed state is release mode following `latest` on a configured or detected release channel, the host has a supported installer (`symlink` or `sudo-install`), automatic updates are not locked by server configuration, and the channel/release pickers match the Hub's committed channel and `latest`. Otherwise it is disabled with a note explaining why:
  - **Picker differs from the Hub's current channel or `latest`:** *"Applies to the hub's current channel (`<channel>`, latest). Update to change channel first."* If automatic updates are already enabled and you update to `latest` of another channel, the setting carries over and follows the new committed channel after verification.
  - **Hub is pinned to a specific release tag:** *"Paused while the hub is pinned to `<tag>`."* The stored on/off preference is preserved and resumes automatically once the Hub returns to `latest`.
  - **Hub runs in Git mode:** *"Automatic updates are unavailable while the hub runs in Git mode. Update to a release binary first."*
  - **Unsupported installer:** Shows the installer's reason from `update-status` (for example, hosts not using the `/opt/scion` symlink layout or supported `sudo-install` setup).
  - **No effective release channel:** *"No release channel is configured for this hub."*
  - **Locked by configuration:** *"Automatic updates are disabled by server configuration (`server.maintenance.update_policy: disabled`)."*
- **Daily window and cadence:** The `release-auto-update` recurring singleton runs every ~10 minutes and evaluates updates during a 2-hour UTC window starting at `<windowStartHourUtc>:00` UTC (default `04:00` UTC, just after the ~03:00 UTC nightly release cut). Each Hub adds a stable per-Hub offset of `0`–`59` minutes (derived from its Hub ID) into the window to spread catalog checks.
  - **At most one attempt per UTC day:** The Hub records the attempt date before querying GitHub, so an update's own restart inside the window—or a failed catalog check (`skipped:check_failed`)—never triggers a second attempt the same day. Windows starting at `23:00` UTC span midnight (`23:00`–`01:00` UTC) and count as one window.
  - **Missed windows are skipped:** If the Hub is offline for the entire window, no catch-up update runs later in the day; the next attempt waits for the following day's window.
  - **Maintenance mode and concurrent operations:** While Hub maintenance mode is enabled, the job skips without consuming the day's attempt (`skipped:maintenance_mode`). If another update, rebuild, or Hub restart is already in flight, the attempt is skipped (`skipped:in_flight`).
- **Failure and rollback suppression:** Automatic updates never downgrade (they never pass `confirm_downgrade`, and `update-binary` still enforces the downgrade floor). If an automatic update ends `failed` or `rolled_back`, the Hub records that target tag as `suppressedTag` and skips it on subsequent days (`skipped:suppressed`) until a newer release appears on the channel, which clears the suppression. Manual updates via **Update** or the API are never blocked by suppression.
- **Precedence with `settings.yaml`:** The UI/API setting (`system.auto_update`) overrides `server.maintenance.update_policy` when the config is `notify`, `auto`, or unset (including the implicit `disabled` default on `source`-tier deployments). Setting `server.maintenance.update_policy: disabled` **explicitly** in `settings.yaml` hard-locks automatic updates off (`source: "config-locked"`) and disables the UI control and API writes (`409 auto_update_locked`). See [Maintenance (`server.maintenance`)](/scion/reference/server-config/#maintenance-servermaintenance) for the full configuration and API reference.
- **Status display:** When active, the card's **Pin** row appends *"· updates automatically daily"*, the update-available banner appends *"Will install automatically at `<time>`"* (or *"within the next few minutes"*), and the control shows:
  - **Next check:** Formatted in your browser's display timezone with the UTC timestamp in a tooltip (or *"within the next few minutes"* while inside an unattempted window).
  - **Last automatic update / check:** The last target tag and outcome (`started`, `verified`, `failed`, `rolled_back`, `no_update`, or `skipped:*`), with a **View run** link for update runs.
  - **Suppressed release warning:** *"Skipped `<tag>` after a failed update; waiting for a newer release."* when a failed or rolled-back target is being skipped.
- **Behaviour during an update:** An automatic update runs the same `update-binary` path as a manual update—preflight, checksum verification, pre-update SQLite and `settings.yaml` snapshot, atomic binary swap, and Hub restart (see [Maintenance (`server.maintenance`)](/scion/reference/server-config/#maintenance-servermaintenance)). Choose an off-hours UTC window so the Hub restart causes minimal disruption.
- **Audit events:** Changes and automatic runs are logged to the `hub.audit` stream with `event_type: "maintenance_auto_update"`:
  - `setting_changed`: emitted on `PUT /api/v1/admin/maintenance/auto-update` with the admin actor and old/new `enabled` and `hour_utc` values.
  - `run_started`: emitted when the job starts an `update-binary` run (actor `system:auto-update`, `from`, `target`, `run_id`).
  - `run_outcome`: emitted when the job reconciles a terminal run outcome (`verified`, `failed`, or `rolled_back`, logged at `WARN` for `failed` and `rolled_back`). Reconciliation runs on the next `release-auto-update` tick (about every 10 minutes) whether or not automatic updates are still enabled, so a run's outcome, its `suppressedTag`, and the `run_outcome` event are recorded even if an administrator disabled automatic updates while the run was in flight.

### Migrations

The panel also lists one-time data migrations, with **Run** for a pending migration and **Retry** for a failed one. Timezone handling — including automatic startup timestamp normalization (`utc-timestamp-normalize`, which runs automatically on both SQLite and Postgres and no longer has a manual card) — is described in [Times and timezones: Operator steps](/scion/reference/times-and-timezones/#operator-steps). On SQLite, the automatic start-up repair of unreadable timestamp rows, and the Hub's automatic run of `utc-timestamp-normalize` at start (in the background, while the Hub serves requests), first write a one-time snapshot next to the database file (`<db>.pre-utc-timestamp-normalize-<time>.bak`); both use the same file, and a later run reuses it. Requests wait while the snapshot is copied. It needs about the database's size in free disk space and contains secrets, so store it like the database. Start-up removes these snapshots, and the `<db>.pre-fk-reconcile-<id>-<time>.bak` snapshot taken before the foreign-key repair, 7 days after their last use; a snapshot that a repair still needs is kept. To keep one longer, copy it elsewhere.

**Migrate Local Secrets to GCP Secret Manager (`secret-hub-id-migration`)** moves secrets whose value is stored in the Hub database into GCP Secret Manager (only on a Hub with the GCP Secret Manager secret backend). **When to run:** run once when moving database-stored secrets to GCP Secret Manager, or to repair encoded values copied by an earlier release. Each secret's migration, live writes, and deletes are serialized per secret (using an in-process lock and, on PostgreSQL, a per-secret advisory lock), so the migration can run safely while the Hub is serving traffic once all Hub replicas are running this release; live writes to the exact secret being migrated wait briefly and then apply on top. Each value is re-read under the lock, decoded with the Hub's local key, written, and read back; only then is the secret switched to Secret Manager conditionally on its database row ID, version, reference, and type as defense-in-depth (for example during a rolling upgrade where an older replica does not take the lock, or if a database connection drops mid-RPC) so a concurrent rotation's database row is never overwritten. If a row still changes or is deleted before the switch, or if acquiring a secret's lock times out, the migration keeps the current database row, marks the run incomplete, and lists the secret so you can retry or re-set it (or delete it from Secret Manager if it was deleted). A secret that does not decode, cannot be written, does not read back the same, or changed concurrently keeps its current database state, and the run fails and lists it (a secret that does not decode by its record ID only), so fix the cause (re-setting any secret reported as changed concurrently) and run it again. Secrets already in Secret Manager are checked too: a value that an earlier run copied in its encoded form is decoded and rewritten, and one that looks like an encoded value but does not open under the local key (for example because its key is no longer in the ring) keeps the run failing and is listed by key and scope. **That repair works only while the local key that encoded the value is still present**, so keep the Hub's local encryption key (its key in the `encryption` ring of `server.keyring_file`, or the legacy server secret on a Hub without a keyring file) until this migration completes. **Re-run safety:** safe to re-run (via API after completion, or **Retry** after failure); already-verified secrets are skipped. A Hub that completed this migration under an earlier release, before it decoded and verified values, shows it as pending again after the upgrade (once; nothing runs on its own): run a dry run, then run it. Values are never logged. **Dry run:** supported (`{"params":{"dryRun":true}}`), which decodes and checks every secret without writing or taking secret locks (rejected after the migration has completed).

**Project Storage Migration (`project-storage-migrate`)** moves project files from the hub's older storage locations into the project storage layout that agents mount. **When to run:** run once before starting agents on a hub whose workspace storage is shared (`nfs`, `cloudrun-volume` or `gke-shared-volume`) when the project **Files** tab shows a migration notice. On local storage it does nothing. On Kubernetes, agent pods do not mount `gke-shared-volume` yet, so agents there work in an `emptyDir` workspace rather than in this layout; see [Stopping, Starting and Restarting Agents](/scion/hosted/ha/kubernetes/#stopping-starting-and-restarting-agents). **What it changes:** the migration moves four things for each project:

- the hub-managed project tree on the share and the hub's own `~/.scion/projects/<slug>`, into `projects/<project id>/workspace`;
- the project configuration in the old `.scion` (`settings.yaml`, `project-id`, `project-slug`, `templates/`, `harness-configs/`; never broker records such as `agents/`), copied into `projects/<project id>/.scion`;
- the hub's local shared-dir content, into `projects/<project id>/shared-dirs/<name>` (each Runtime Broker also moves its own node-local shared directories from `~/.scion/project-configs/<slug>__<id8>/shared-dirs/<name>` into `<ProjectRoot>/shared-dirs/<name>` on its first start after upgrade);
- stopped (`stopped` or `halted`, not running or `error`) Cloud Run agents' legacy `agents/<agent id>/{home,secrets}` directories on the workspace share, into the unified `<subpath_root>/<project id>/agents/<slug>/{home-,secrets-}<agent id>` layout under the project's provisioning locks (running agents are deferred; starting a Cloud Run agent whose legacy home has not yet been moved is refused).

A tree is renamed only when its target does not exist yet and the filesystem supports an atomic no-replace rename. NFS does not, so on NFS the tree is copied and its source kept, which needs room for a second copy until you delete the `.migrated-<time>` directory. Otherwise only the files missing from the target are copied, and no file in the target is ever overwritten. Each conflict is listed, and the source is kept beside itself as `<name>.migrated-<time>`.

Old trees are found by project slug. A tree can therefore belong to a deleted project whose slug a new project reuses, so the migration first checks the project ID recorded in the tree. It looks in `.scion/project-id`, in the project ID keys of `.scion/settings.yaml` (current and pre-rename keys), and in the hub's workspace record. A tree whose recorded ID names another project is never migrated. A tree that records no ID is left in place and listed in the log with what was checked. To migrate it, run the migration with `{"params":{"adoptUnverified":"<slug>[,<slug>...]"}}`, or `"true"` for all projects. Symlinks and special files are never followed or copied; they are listed instead. If a broker in the hub process still uses `~/.scion/projects/<slug>`, that tree is only copied from and is left in place. Migrated files are given the agents' uid and gid from the storage configuration. If the export refuses that (root squash), the log says so; fix ownership as described in the [hybrid tier guide](https://github.com/GoogleCloudPlatform/scion/blob/main/docs/deploy/hybrid-tier.md). Once every step for a project has succeeded and its workspace on the shared storage holds content, the project's old workspace copy in object storage is deleted; otherwise it is kept, because it may be the only copy. Per-agent sync objects are kept. Run it before starting agents in the affected projects. While it moves a project's files it holds that project's provisioning locks, so an agent start for the project waits for it and may fail cleanly if the wait is too long; start the agent again afterwards. Every file is copied under a temporary name (`.scion-migrate-tmp-*`) and gets its final name only once it is complete, so an interrupted run never leaves a partial file under a real name; the next run removes such leftovers. A git checkout's `.git` is copied last, under a temporary name (`.git.scion-migrating`), and renamed into place only once every copyable entry is present with identical content (symlinks and special files are never copied; they are listed); if an entry differs (for example after a crash), it is left under the temporary name and the project is reported as still pending. Run the migration again to resume it. A git project whose old tree has no `.git` is reported as migrated with a warning: its first agent start refuses the workspace (not empty, no provisioning marker, no `.git`) until you move the non-git entries out or re-clone. **Dry run:** run with `{"params":{"dryRun":true}}` first to see the plan without changing anything (rejected after completion). **Re-run safety:** safe to run again; interrupted runs resume cleanly and a second run reports `moves=0`.

### Starred messages maintenance

Starred messages are a built-in feature of native chat. For what users see, see [Starred messages](/scion/hosted/user/messaging/#starred-messages).

- **Background cleanup**: Each Hub instance checks a batch of up to 500 stars every 10 minutes. It removes stars whose message, conversation, project or owner was deleted, and updates a star whose message moved to another conversation. It never removes a star because of a permission or an account status: a star the owner can no longer read stays hidden and comes back if access is restored.

### Legacy chat attachment backfill

After `hub.attachment_artifacts` is enabled and validated on a Hub with artifact storage configured, administrators can copy existing legacy local-disk chat attachments into the artifact service as message-scoped artifacts while keeping historical attachment URLs resolvable:

```bash
# Preview counts without uploading bytes or writing artifact rows
scion admin attachments backfill --dry-run

# Run the backfill (resumable and idempotent; default batch size 100)
scion admin attachments backfill
```

The command calls `POST /api/v1/admin/attachments/backfill` (human mode only; requires `hub.maintenance.execute` on the Hub). It uploads each linked attachment's bytes once into the content-addressed artifact blob store, creates one `message`-scoped artifact per live linked message (with `legacy_attachment_id` set so existing `/api/v1/chat/attachments/<id>` URLs continue to resolve with the same read rule), skips and reports unlinked uploads and files missing on disk, and continues past per-item errors without aborting. It is safe to re-run after an interruption or completion: already-backfilled items are skipped without creating duplicates, and legacy files on disk and message metadata are never deleted by the backfill.

### Operation Execution & History

All maintenance tasks executed through the panel are tracked. The maintenance interface provides:
- Real-time log capture for active operations.
- Execution history detailing operation duration, completion status, and log archives.
- Automated cleanup of stalled operations during server startup.

#### Concurrency Guard

To guarantee server stability, the Hub enforces a strict **concurrency guard** on all maintenance operations:
- **Mutual Exclusion:** Running multiple operations (such as parallel `go build` compilations) simultaneously is rejected.
- **Conflict Rejection:** Any new maintenance request initiated while another is active returns a `409 Conflict` HTTP status code. This prevents resource exhaustion or server outages from concurrent builds. **Update Binary**, **Rebuild Server** and **Restart Hub** form one group: none of them starts while another is in progress (Restart Hub only waits for a running update or rebuild), and the `409` error names the blocking operation (and its run, when the blocker is an update or rebuild run; a pending Hub restart has no run).
- **Status Monitoring:** Operators can trace progress and view active logs on the dashboard's maintenance interface.

## Persistence

The Hub requires a database to store its state.

### SQLite (Default)
Ideal for local development or single-node deployments. The database is a single file (defaulting to `~/.scion/hub.db`).
```yaml
server:
  database:
    driver: sqlite
    url: /path/to/your/hub.db
```

:::tip[Separate storage when running a co-located Runtime Broker]
On SQLite, the Hub serializes writes through a single database connection (`max_open_conns: 1`) and syncs its WAL to disk on commit. When a Runtime Broker runs on the same host, heavy disk I/O from agent workspaces and build caches can delay SQLite commits and cause short Hub request stalls (visible as high `commit_ms` in [Transaction diagnostics](/scion/reference/server-config/#transaction-diagnostics)).

Put the Hub database on separate storage (a different disk or volume) from agent workspaces and build caches—using `server.database.url`, `SCION_SERVER_DATABASE_URL`, or `--db` on `scion server start`—or run agents on a separate host via a remote Runtime Broker.
:::

### PostgreSQL (Production)
Required for high-availability (multi-instance) deployments, and also usable for a single Hub. The URL is a standard Postgres connection string. The same settings can come from `SCION_SERVER_DATABASE_DRIVER` and `SCION_SERVER_DATABASE_URL`.
```yaml
server:
  database:
    driver: postgres
    url: "postgres://user:password@localhost:5432/scion?sslmode=disable"
```

Setting `driver: postgres` alone does **not** enable multi-instance HA mode. A hosted Hub treats the deployment differently depending on whether it is a single-node PostgreSQL Hub or a multi-instance HA deployment:

- **Single-node PostgreSQL (`server.hub.ha: false`, the default):**
  - Local filesystem storage (`~/.scion/storage` or `--storage-dir`) is supported; GCS storage is optional.
  - Conduit (`hub.conduit`) remains enabled by default without requiring `server.hub.conduit.internal_listen` or peer auth.
  - PostgreSQL connection-pool defaults and the `search_path` schema-shadowing guard are active, and `server.database.url` must be non-empty.
  - Postgres `LISTEN/NOTIFY` is attempted for events and broker commands, with graceful fallback to in-process / no-op on error.
  - An explicit `server.hub.hub_id` (or `SCION_SERVER_HUB_HUBID`) is recommended (the Hub logs a startup advisory if unset); it is required to use GCS storage portably and to enable the `hub.lifecycle_events` observer.
- **Multi-instance HA:** Triggered when any of three routes is active — `server.hub.ha: true` (`SCION_SERVER_HUB_HA=true`), Cloud Run (`K_SERVICE` set), or `server.storage.provider: gcs` with `server.auth.mode: proxy`. In hosted mode (`--hosted`, or `server.mode: hosted` / `SCION_SERVER_MODE=hosted`), the Hub enforces all HA startup checks and refuses to start without an explicit `server.hub.hub_id`, `server.database.driver: postgres` with a non-empty `server.database.url`, GCS storage (`server.storage.provider: gcs` with a bucket), and a durable session/signing secret (or keyring file), plus the IAP settings when `server.auth.mode` is `proxy` (see [Deploy on GCP](/scion/hosted/ha/setup-gcp/)). Events and Runtime Broker commands fail closed on Postgres `LISTEN/NOTIFY`, and `hub.conduit` defaults off unless explicitly enabled with HA Conduit relay settings.

See [Database (`server.database`)](/scion/reference/server-config/#database-serverdatabase) and [`server.hub.ha`](/scion/reference/server-config/#hub-settings-serverhub) for the fields.

To move an existing SQLite Hub to Postgres, follow this cutover checklist:

1. **Dry-run cutover preflight before stopping the live Hub:** Validate your target `settings.yaml`, hosted/HA startup requirements, PostgreSQL connectivity, and `search_path` schema-shadowing guard without mutating files or database state:

   ```bash
   # Check the target PostgreSQL DSN and settings.yaml read-only (works while the SQLite Hub is still running)
   scion server migrate --preflight-only \
     --to "postgres://scion:secret@db.example.com:5432/scion?sslmode=require" \
     --config ~/.scion/settings.yaml \
     --hosted

   # Optional: run settings-only startup preflight against a staged settings.yaml
   scion server preflight --settings-only --config ~/.scion/settings.yaml --hosted
   ```

   Blocking findings exit with status `3`; non-blocking advisories (such as an unpinned `server.hub.hub_id` on single-node PostgreSQL, missing durable session secret/keyring, or localhost hub endpoint fallback) print as warnings and exit `0`.

2. **Stop the source SQLite Hub** so no new writes occur during copy.

3. **Run `scion server migrate`** against an empty PostgreSQL database (passing `--config` automatically re-runs the target startup-config preflight before copying):

   ```bash
   scion server migrate \
     --from sqlite:///var/lib/scion/hub.db \
     --to "postgres://scion:secret@db.example.com:5432/scion?sslmode=require" \
     --config ~/.scion/settings.yaml \
     --hosted
   ```

   If you run the Discord plugin against SQLite, also run `scion-plugin-discord migrate` (below) into the same PostgreSQL instance before restarting the Hub.

4. **Update `settings.yaml`** (or `SCION_SERVER_DATABASE_DRIVER` / `SCION_SERVER_DATABASE_URL`) to set `server.database.driver: postgres` and `server.database.url`, and optionally pin `server.hub.hub_id` (required for `hub.lifecycle_events` and portable GCS prefixes).

5. **Run full read-only preflight against the populated PostgreSQL database** (optional sanity check before starting):

   ```bash
   scion server preflight --config ~/.scion/settings.yaml --hosted
   ```

6. **Start the Hub and verify health and Conduit:** Start the Hub (`scion server start --hosted --enable-hub ...`), confirm `/healthz` reports `status: "healthy"`, and verify an agent Conduit session (for example `scion attach <agent>` or `scion exec <agent> -- true`).

**Preconditions and guarantees:**

- **Source stopped:** The SQLite file is opened read-only (`PRAGMA query_only`) and read inside a single snapshot transaction. The command refuses to run if `hub_instances` shows a live Hub heartbeat; stop the source Hub first (or pass `--source-running-ok` if a crashed Hub never recorded `stopped_at`).
- **Source schema current:** Before copying, the command verifies that every Ent table/column and non-Ent migration ledger (`webchat_migrations`, `artifact_migrations`) matches the current `scion` version. If the source schema is older, start the Hub once on the SQLite database with this `scion` version, stop it, and re-run `scion server migrate`. A source database written by a newer `scion` version is refused.
- **Empty target & atomic rollback:** `scion server migrate` only copies into an empty PostgreSQL database (a populated target is refused). All Ent tables, M2M join tables, `webchat_*`, and `artifact*` tables are copied in foreign-key order inside a single PostgreSQL transaction, all PostgreSQL sequences are reset, and per-table `COUNT(*)` totals are verified before commit. Any failure rolls back cleanly, leaving target data tables empty so re-running is safe.
- **External state:** Secrets ciphertext, secret references, and artifact metadata are copied verbatim without decrypting or moving external blobs. Configure the PostgreSQL Hub with the same secret backend, encryption keys, and artifact storage as the source Hub.
- **Reporting & options:** On completion, the command prints a per-table report (source, filtered, target, status), reset sequences, and a summary line; pass `--json` for machine-readable JSON output on stdout, and `--ignore-source-table=<name>` (repeatable) to acknowledge any legacy unclassified SQLite tables. The SQLite file is kept unless you pass `--drop-source`.

When the Hub switches to `driver: postgres`, hub-managed chat plugins (such as `scion-plugin-discord`) automatically receive the Postgres connection settings on next start. If you run the Discord plugin against SQLite, migrate its database into the same Postgres instance before restarting the Hub:

```bash
scion-plugin-discord migrate \
  --from /var/lib/scion/discord.db \
  --to "postgres://scion:secret@db.example.com:5432/scion?sslmode=require"
```

The plugin migration opens the SQLite file strictly read-only, copies all durable tables (`channel_links`, `user_mappings`, `thread_defaults`, `notification_prefs`) and `conversation_context` with idempotent upserts, skips ephemeral cache/TTL tables (`user_project_agents`, `pending_ask_users`, `callback_lookups`), and verifies per-table `COUNT(*)` equality between source and target.

## Storage Backends

The Hub stores agent templates and other artifacts.

- **Local File System**: Default when no bucket is configured. Stores files in `~/.scion/storage` (or `server.storage.local_path` / `--storage-dir`).
- **Google Cloud Storage (GCS)**: Recommended for cloud deployments (`server.storage.provider: gcs`). Set `server.storage.bucket` (or the `SCION_SERVER_STORAGE_BUCKET` environment variable); when a bucket is set and `server.storage.provider` is unset or `local`, the Hub defaults the provider to `gcs`.
  - **Fail-closed startup on hosted Hubs:** In hosted mode with a bucket configured, or in any hosted HA deployment, remote storage errors fail closed and refuse Hub startup instead of falling back to local filesystem storage. Non-hosted Hubs still log a warning and fall back to local storage.
  - **Signed-URL identity on GCE VMs without a key file:** When using GCS with Application Default Credentials (no service account key file), the Hub signs download and upload URLs through the IAM Credentials API (`iamcredentials.googleapis.com` `SignBlob`) as its attached service account. Alongside `roles/storage.objectAdmin` on the bucket (or project), the Hub's service account needs `iam.serviceAccounts.signBlob` on **itself** (for example `roles/iam.serviceAccountTokenCreator` or a minimal custom role) and, on a GCE VM, a VM access scope that covers IAM credentials (`--scopes=cloud-platform` or `https://www.googleapis.com/auth/iam`). GCE's default narrow VM scopes omit IAM and cause `SignBlob` to fail with `ACCESS_TOKEN_SCOPE_INSUFFICIENT` (HTTP `502` on agent creation). See [Deploy on GCP — 2d. Blob Signing on Itself](/scion/hosted/ha/setup-gcp/#2d-hub-runner-sa--blob-signing-on-itself-for-signed-urls).

Template and harness-config files are stored by content: each file is stored once under `<template or harness-config path>.blobs/<sha256>` and never overwritten, and uploads are staged under `<path>.staging/` until the push is committed. A Runtime Broker that downloads a template or harness-config in this layout while a new version is pushed gets either the old version or the new one, never a mix. A commit does not delete the files a new version dropped. The Hub deletes stored files that no template or harness-config references, and abandoned staged uploads, once they are older than 24 hours (the grace period can be raised but not set below 1 hour). It does this every hour, and an admin can trigger it on demand through the maintenance operations API (`POST /api/v1/admin/maintenance/operations/template-blob-gc/run`, hidden from the **Admin → Maintenance** page), which covers harness-configs too, with an optional `grace` parameter (for example `48h`).

Cross-broker bundle moves (`scion reincarnate --broker` in `bundle` transfer mode) stage temporary workspace and `$HOME` archives under `hubs/<hubID>/move-bundles/<reincarnationID>/` (or `move-bundles/<reincarnationID>/` when `hub_id` is unset) and delete them when the move completes or fails. As cleanup for crashed or interrupted moves, an orphan sweep runs every 5 minutes alongside the stale-reincarnation sweep whenever Hub storage is configured (including when the `hub.agent_move_bundle` experiment is off, so leftovers from earlier moves are still removed). Each pass pages through all `<reincarnationID>/` prefixes, skips any non-terminal move or malformed ID, and deletes at most 100 eligible orphaned prefixes per pass — deleting a prefix only when its reincarnation record is missing or terminal with `updated_at` older than the 1-hour grace period (strictly above the 15-minute signed-URL TTL); any remaining expired orphans are deleted on subsequent 5-minute passes. On GCS, also configure the [7-day bucket lifecycle backstop](/scion/hosted/ha/setup-gcp/#1c-gcs-bucket) for `move-bundles/`.

Templates and harness-configs stored before this layout keep their old layout (one object per file path) until their next commit (a push, a file edit, or a re-import), which moves them to the new layout. That commit then removes the old copy, unless another template or harness-config of the same kind still uses the same path or a path inside it. If a file in the old copy no longer matches its recorded hash (for example, two rows once shared the path), the commit keeps the content that is actually stored and records its real hash. A Runtime Broker that is downloading the old copy at that moment can fail once; it retries and gets the new version.

The Hub no longer copies Hub-managed workspaces to Runtime Brokers through its storage bucket. A Runtime Broker reaches a Hub-managed workspace through the Hub's shared project storage (`server.project_storage` with `nfs`), or runs on the Hub's host. A create sent to a remote Runtime Broker that can do neither fails up front with `409`. The only exception is a linked project with no git remote (registered from an existing checkout) on a Hub with local project storage. It keeps its workspace on that Runtime Broker (filled by the CLI workspace upload and `scion sync to`), and the Hub's Files tab answers `409` for it.

- For Hub-managed projects and shared-workspace git projects, the Hub's project **Files** tab, workspace archive download and resource import resolve `projects/<uuid>/workspace` on a shared project storage backend (`nfs`, `cloudrun-volume`, `gke-shared-volume`) or `~/.scion/projects/<slug>` on the `local` backend. They answer `409` for `empty-per-agent` projects, and the Files tab and archive answer `503` if a shared backend's mount point is missing.
- `POST /api/v1/projects/{id}/workspace/pull` works only for shared-workspace git projects. It answers `409` otherwise, or when the workspace is not provisioned, and refuses SSH or scp-style repository URLs (`ssh://`, `git+ssh://`, `ssh+git://`, `git@host:path`) with `422` (`a project git secret authenticates https only; use an https repository URL` when a project git credential is configured, or `an ssh repository URL is not supported for hub-side git; use an https repository URL` otherwise; see [Git that Scion runs on the host](/scion/local/workspace/#git-that-scion-runs-on-the-host)).
- On a shared backend, project create seeds `projects/<uuid>/.scion`, and on project delete the Hub, its only remover, removes `projects/<uuid>` from its own mount of the share, so every Hub replica must have the share mounted (see [cleanup on project delete](/scion/reference/server-config/#cleanup-on-project-delete)).
- For a linked project in a per-agent git mode, the **Files** tab resolves only a co-located Runtime Broker's local path. It answers `409` when the project is served only by remote Runtime Brokers. The linked-project workspace cache and `POST /api/v1/projects/{id}/workspace/sync` have been removed and answer `404`.
- The CLI workspace upload of a non-git checkout still goes through the Hub's GCS bucket. A Hub with GCS storage asks the Runtime Broker to download it through Hub-signed URLs: the broker requests pages of short-lived (15 minute), GET-only URLs, one per file, from the Hub (`POST /api/v1/runtime-brokers/{id}/agents/{agentId}/workspace-download`) and fetches the files directly from the bucket. The broker needs no Google Cloud credentials and no access to the bucket. The Hub lists and signs with its own storage credential and serves only the broker the agent is assigned to. A Runtime Broker from before this change ignores the request and downloads with its own credentials, from the bucket the Hub names in the create request (or its own GCS storage bucket setting). With no bucket at all, it fails the create up front with `422 workspace_storage_unconfigured`. A download mode the broker does not know fails the create with `422 workspace_download_mode_unsupported`.
- The broker downloads the whole upload into a staging directory next to the workspace before it changes the workspace. A project workspace is then put in place with one rename, so a failed or interrupted download never leaves a partial workspace that a later create would reuse. A per-agent workspace is updated in place after the download completes.
- Roll out the Hub before the Runtime Brokers. A broker only takes the signed-URL path when the Hub asks for it, so either order keeps today's behaviour, and upgrading the Hub first lets each broker use the new path as soon as it is upgraded.

## Deployment

### GCE VM

The most direct path to getting a deployed demonstration hub is to use the GCE setup scripts in `/scripts/starter-hub` (the Developer Hub tier)

### Cloud Run, GKE (GCP)
The Hub is designed to be stateless and is highly compatible with Google Cloud Run. 
- Use **Cloud SQL** (PostgreSQL) for the database.
- Use **Cloud Storage** for template persistence.
- Connect the Hub to Cloud SQL using the Cloud SQL Auth Proxy or a VPC connector.

See [Cloud Run](/scion/hosted/single-node/hub-setup-cloudrun/) and [Helm](/scion/hosted/ha/helm/).

## Discord Integration

The Hub supports native Discord webhooks to broadcast persistent agent messages, notifications, and `ask_user` requests to a Discord channel.

To configure Discord notifications, set the `discord_webhook_url` in your `server` configuration block (or via the `SCION_DISCORD_WEBHOOK_URL` environment variable):

```yaml
server:
  discord_webhook_url: "https://discord.com/api/webhooks/YOUR_WEBHOOK_ID/YOUR_WEBHOOK_TOKEN"
```

Once configured, the Hub will automatically forward messages with severity-based color coding. Urgent messages or explicit requests for user input can also trigger role or user mentions, ensuring that critical requests receive immediate attention.

## Observability

The Hub supports structured logging and can forward its internal logs and traces to an OpenTelemetry-compatible backend (like Google Cloud Logging/Trace).

To enable log forwarding, set `SCION_OTEL_LOG_ENABLED=true` and `SCION_OTEL_ENDPOINT`. See the [Observability Guide](/scion/hosted/single-node/observability/) for full details on centralizing system logs and agent metrics.

## Monitoring

The Hub exposes health check endpoints:
- `/healthz`: Basic liveness check. Returns `200` while serving and `503` once graceful shutdown has begun (so load balancers stop routing before the listener closes); while serving, the body's `status` is `healthy`, `degraded` (the server is up, but a non-critical check such as the co-located broker is failing), or `unhealthy` (a critical check — the database, or the configured shared workspace storage mount — is failing), with `checks` naming any failing subsystem and `storage_provider` reporting only the active object storage provider name (`local`, `gcs`, or `s3`; bucket and prefix are omitted from unauthenticated `/healthz` and reported instead in the authenticated admin health summary and `scion doctor`). On a single-node setup (Hub + co-located runtime broker), the co-located broker check reports `healthy`, `unhealthy: registration failed`, or `unhealthy: registration pending` — a failed registration is not retried, so `status` stays `degraded` until the broker configuration is fixed and the server is restarted. The single-node workstation setup runs combined (web server + Hub on one port), so the web server answers `/healthz` and nests the Hub's own health under `hub` — the check is at `hub.checks.colocated_broker`, not top-level `checks.colocated_broker` (that path is only for a standalone Hub with no web server). `scion server status` reports a degraded server as running and names the failing checks (in either shape); an unhealthy one is reported as `unhealthy` with its checks. `scion server start` names them too, but only when it waits to open a browser (an interactive, non-headless terminal with web enabled, and `SCION_NO_BROWSER` unset): it waits up to 20 seconds for `healthy`, then opens the browser anyway with a warning if the server is still degraded. Other `start` invocations print nothing about it. Separately, every daemon `scion server start` and `scion server restart` waits about 30 seconds at most for each started listener (web, standalone Hub, runtime broker) to answer `/healthz` with any status before it returns, and exits non-zero, leaving the server running, if one does not.
- `/readyz`: Readiness check (verifies database connectivity, that the artifact store has finished initializing when artifacts are enabled, and, when a non-`local` workspace storage backend is configured, that its mount is available; on `nfs` the Hub must also see the share itself, so on a Hub with at least one project, an empty mount point or a missing `<subpath_root>` is not ready, and a state-only Hub on a shared layout is not supported; see [project storage](/scion/reference/server-config/)). Because `/healthz` reports liveness as soon as the HTTP listener binds — before post-listener subsystems such as the artifact store finish initializing — scripts, tests, and probes that require artifact routes to be servable should wait for `/readyz` (`200`), not `/healthz`. Artifact requests that arrive while the artifact store is still initializing receive `503 Service Unavailable` with a `Retry-After` header. Unaffected by the co-located broker check above — use `/readyz`, not `/healthz`, for Kubernetes/Cloud Run readiness probes.
- `/health`: Legacy/alternative liveness check endpoint.

### Reverse Proxy / GFE Interception Handling

In distributed or hosted deployments (such as Google Cloud Run behind a Google Front End), reverse proxies may intercept calls to `/healthz` and return a non-JSON response (e.g. `text/plain`). 

To prevent connectivity and status reporting issues:
- **Hub Client Fallback**: The Scion Hub client automatically detects non-JSON `2xx` responses from reverse proxies on `/healthz` and transparently falls back to `/health`. If both fail, it appends a helpful diagnostic tip suggesting a Cloud Run or GFE configuration review.
- **Broker Client Diagnostics**: If the Runtime Broker client receives a non-JSON `2xx` response on `/healthz`, it blocks the call and returns a precise error indicating that a reverse proxy (e.g., GFE) is likely intercepting `/healthz` and provides troubleshooting guidance.

Logs are output to `stdout` in either `text` (default) or `json` format, suitable for collection by systems like Fluentd, Cloud Logging, or Prometheus.
