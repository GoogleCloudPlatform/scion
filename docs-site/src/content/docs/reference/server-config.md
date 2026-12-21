---
title: Server Configuration (Hub & Runtime Broker)
description: Configuration reference for Scion Hub and Runtime Broker services.
---

This document describes the configuration for the Scion Hub (State Server) and the Scion Runtime Broker.

## Configuration Location

Server configuration is defined in the `server` section of your `settings.yaml` file.

- **Primary**: `~/.scion/settings.yaml` (Global settings)
- **Legacy**: `server.yaml` in `~/.scion`, in the `--config` path, or in the working directory (Deprecated, but supported as a fallback when `settings.yaml` has no `server` key)

:::tip[Migration]
To move a `server.yaml` into `settings.yaml`, copy its contents under a top-level `server:` key in `~/.scion/settings.yaml`, then remove `server.yaml`. `scion config migrate` merges a `server.yaml` only while it converts a legacy (unversioned) `settings.yaml`; it skips a file that already has `schema_version`. There is no `--server` flag yet.
:::

## Structure

```yaml
schema_version: "1"
server:
  env: prod
  log_level: info
  
  hub:
    port: 9810
    host: "0.0.0.0"
    public_url: "https://hub.scion.dev"
    
  broker:
    enabled: true
    port: 9800
    broker_id: "generated-uuid"
    
  database:
    driver: sqlite
    url: "hub.db"
    
  auth:
    dev_mode: false
```

## Section Reference

### Hub Settings (`server.hub`)

Controls the central Hub API server.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `port` | int | `9810` | HTTP port to listen on (standalone mode). In combined mode (`--enable-web`), the Hub API is served on the web port instead and this setting is ignored. |
| `host` | string | `"0.0.0.0"` | Network interface to bind to. |
| `ha` | bool | `false` | Explicitly marks this Hub as a multi-instance HA deployment. In hosted mode (`--hosted`), Hosted HA guards are active when any of three triggers holds: `server.hub.ha: true`, Cloud Run (`K_SERVICE` set), or a remote object storage provider (`server.storage.provider: gcs` or `s3`) with `server.auth.mode: proxy`. Selecting `server.database.driver: postgres` alone does **not** enable HA mode. Layer-0 operator-only, read once at startup; refused by `PUT /api/v1/admin/server-config` in every mode and omitted from `GET`. Env: `SCION_SERVER_HUB_HA`. |
| `public_url` | string | | The externally accessible URL of the Hub (used for callbacks). Layer-1 operational setting editable in the admin UI (seed: `SCION_SEED_SERVER_HUB_ENDPOINT`). Resolved at startup as described in [Hub Endpoint Resolution](#hub-endpoint-resolution): database `endpoints.public_url` (managed or seeded), else operator fallback (`--base-url`, `SCION_SERVER_BASE_URL`, `settings.yaml`, IAP derivation, or `localhost`). The web server's base URL uses only operator inputs and never reads the database; see [Web Base URL](#web-base-url). See [`server.hub.public_url`](/scion/reference/admin-settings/#serverhubpublic_url-database-authoritative-public-url). |
| `content_url` | string | | Optional content host: a second public address, apart from `public_url`, on which shared artifact links and HTML artifact views are served. `https://host[:port]` only (`http` only for `localhost` or a loopback address), with no path, query, fragment or user info. Refused on save when it is on the same host name as `public_url`, `agent_endpoint`, or `public_ingress.url`, at any scheme or port, and ignored at runtime in that case. A value on the same registrable domain as `public_url` (for example `content.example.com` for a Hub at `hub.example.com`) is refused on save and ignored at runtime unless `content_url_allow_same_site` is set; with the override it is accepted and logs a warning, because it is not a separate security origin for cookies. The supported setup is a content host on a different registrable domain, such as `example-content.net`. On a database-backed Hub, the `GET /api/v1/admin/server-config` response and the **Admin > Server Config > General** page (Hub API Server card) report `content_url_status` (`state`: `unset`, `in_effect` with `effective`, `ignored_invalid`, `refused_same_host`, `ignored_same_site` with `override_key: "server.hub.content_url_allow_same_site"`, `ignored_agent_endpoint_host`, or `ignored_public_ingress_host`). On a request whose `Host` is this value the Hub serves only the artifact share and view routes and answers `404` to everything else. Admins set it; user access tokens cannot. Applied without a restart; when it changes or is cleared, the previous host is no longer confined and is served like any other host, so remove its DNS record or proxy route at the same time (the Hub's cookies stay host-only). See [`server.hub.content_url`](/scion/reference/admin-settings/#serverhubcontent_url-the-content-host) and [Content host](/scion/reference/security/#6-content-host). Seed env: `SCION_SEED_SERVER_HUB_CONTENTURL`. |
| `content_url_allow_same_site` | bool | `false` | Override that lets `content_url` be on `public_url`'s registrable domain. Without it such a value is refused on save and ignored at runtime, because a content host on the Hub's registrable domain is not a separate security origin for cookies: the browser treats the two hosts as same-site, and a cookie scoped to that domain reaches both. The supported setup is a content host on a different registrable domain. With the override the value is accepted and the Hub logs a warning. A value on `public_url`'s own host name stays refused. Admins set it; user access tokens cannot. Applied without a restart, and every change is audited like `content_url`. Seed env: `SCION_SEED_SERVER_HUB_CONTENTURLALLOWSAMESITE`. |
| `agent_endpoint` | string | | Optional override of `public_url` used **only** for the Hub URL injected into agents (`SCION_HUB_ENDPOINT`). Use when agents reach the Hub on a different address than users — e.g. an internal VPC URL — while invite links, chat-bridge links, the OIDC issuer default, and the `cloudrun_invoker` audience default keep using `public_url`. Must be `scheme://host[:port]` only: `http` or `https`, an IP literal or a hostname of letters, digits, `_`, `-`, and `.`, no path, query, fragment, or credentials (a trailing `/` is stripped); the Hub fails to start otherwise. When unset, agents receive the Hub's regular endpoint (`public_url`, or the endpoint the Hub resolves when `public_url` is unset). **Scope:** injected into agents on every broker attached to this Hub, including remote brokers — see [Splitting the agent endpoint from the public URL](#splitting-the-agent-endpoint-from-the-public-url). **Security:** an `http://` value sends agent bearer tokens and fetched secrets unencrypted; prefer `https://` unless the network is trusted and isolated. |
| `internal_url` | string | | Optional Hub URL that hub-managed broker plugins (Slack, Discord, Telegram, Teams) call the Hub API on: the `hub_url` they receive. Use it when `public_url` goes through an auth proxy or reverse proxy the plugins cannot pass, for example `http://127.0.0.1:8080` on the Hub host. It is not a public endpoint, and nothing else reads this key. Plugins also receive `public_url`, but **no plugin reads it yet**: Slack, Teams, Telegram and Discord still build registration links from `hub_url`, so setting `internal_url` puts this address into those links (see the warning under [Plugin API URL and public URL](#plugin-api-url-and-public-url)). When unset, plugins receive `public_url` as `hub_url` too, as before. Same form as `agent_endpoint` (`scheme://host[:port]`); the Hub fails to start otherwise. Read once at startup. Settable only in the settings file or with `SCION_SERVER_HUB_INTERNALURL`: refused by `PUT /api/v1/admin/server-config` in every mode, and `GET` leaves it out. See [Plugin API URL and public URL](#plugin-api-url-and-public-url). |
| `public_ingress` | object | | Operator-only configuration for the Hub's non-IAP public ingress origin on the shared `:8080` listener (`url`, `disabled_categories`). Active only when the [`hub.public_ingress`](/scion/reference/experiments/#server-experiments-with-notes) experiment is enabled and `url` is set. Read once at startup; refused by `PUT /api/v1/admin/server-config` in every mode and omitted from `GET`. See [Public ingress](#public-ingress-serverhubpublic_ingress). |
| `monitoring_dashboard_url` | string | | Optional link to an external monitoring dashboard for this Hub, such as a Cloud Monitoring or Grafana dashboard. Must be an absolute `http` or `https` URL with a host, at most 2048 characters, with no user credentials, a port (if any) from 1 to 65535, and no whitespace (including Unicode spaces such as U+00A0), control characters (C0, DEL or C1), bidirectional formatting characters, invisible format characters (U+00AD, U+180E, U+200B to U+200D, U+2060, U+FEFF) or U+FFFD; a path, query and fragment are allowed. Any other value is rejected with `422` when saved through the admin API. When set, the Health page header shows **Open monitoring dashboard**, which opens the URL in a new tab; when unset, no link is shown. Editable in **Server Config** and applied without a restart. Only callers with `hub.health.read` receive it (as `links.monitoring_dashboard` in the health summary); it is not part of `/api/v1/settings/public`. Seed env: `SCION_SEED_SERVER_HUB_MONITORINGDASHBOARDURL`. |
| `gcp_project_id` | string | | The Hub's GCP project. Layer-0, read once at startup: set it in `settings.yaml` (`server.hub.gcp_project_id`) or with `SCION_SERVER_HUB_GCPPROJECTID`, which wins over the file. A legacy `server.yaml` `hub.gcpProjectId` is read only when `settings.yaml` has no `server` key: a `settings.yaml` with a `server` block replaces `server.yaml` as a whole (see [Which GCP project the Hub uses](#which-gcp-project-the-hub-uses)). Used as the project for service account minting and as the Policy Troubleshooter quota project; when it is unset, both use the project of the GCP metadata server on GCE, GKE or Cloud Run. It is also the export project of the Hub's own metrics and traces, and turns metrics export on when [`observability.metrics_enabled`](#observability-export-serverhubobservability) is unset. Not editable in the admin UI, and refused by `PUT /api/v1/admin/server-config` in every mode, workstation included (`GET` leaves it out), because it selects the service account minting project. See [Which GCP project the Hub uses](#which-gcp-project-the-hub-uses). |
| `gcp_ambient_identity` | bool | mode default | Controls whether the Hub probes ambient GCP Application Default Credentials at startup for GCP agent identity features (token generation, service-account minting, and Policy Troubleshooter `actAs` checks). When unset: defaults to `false` on workstation Hubs and test-class Hubs (`server.hub.class: test`), and `true` on other hosted Hubs (logging a prominent startup warning when ambient credentials are auto-detected and used). Set explicitly to `true` or `false` in `settings.yaml` or via `SCION_SERVER_HUB_GCPAMBIENTIDENTITY` to override the default in any mode. Layer-0, read once at startup; refused by `PUT /api/v1/admin/server-config` in every mode and omitted from `GET`. See [Running a credential-free local or test Hub](#running-a-credential-free-local-or-test-hub). |
| `observability` | object | | Switches for the Hub's own metrics and trace export. See [Observability export](#observability-export-serverhubobservability). |
| `branding` | object | | Hub-wide UI appearance and branding settings (`name`, `short_name`, `subtitle`, `attribution`, `corners`, `font_sans`, `agent_avatars`, `agent_avatar_motion`, `agent_harness_badge`, `agent_model_badge`, `logo`, `icons`, `harness_icons`, `accent_color`, `palette_mode`, `palette`). Live-applied Layer-1 section; refused to user access tokens. See [Appearance & Branding](/scion/hosted/single-node/branding/). |
| `gcp_iam_check_mode` | string | `"off"` | Controls whether IAM `actAs` permission is checked when binding a GCP service account to an agent. Supported values: `"off"` (no check; default) or `"enforce"` (uses Policy Troubleshooter to enforce `iam.serviceAccounts.actAs`). `"enforce"` is strongly recommended for any Hub where agents receive GCP identities; see the caution under [GCP IAM Check Mode](#gcp-iam-check-mode) for what `"off"` permits. See the security/permissions reference for details on roles and caches. |
| `gcp_iam_deny_unknown_policy` | string | `"fail-open"` | Behavior when Policy Troubleshooter cannot evaluate deny policies (e.g. if the Hub lacks org-level reviewer roles). Supported values: `"fail-open"` (allow if no explicit deny is found; default) or `"fail-closed"` (treat as indeterminate and deny). |
| `read_timeout` | duration | `"30s"` | HTTP read timeout. |
| `write_timeout` | duration | `"60s"` | HTTP write timeout. |
| `admin_emails` | list | `[]` | List of emails granted super-admin access. Listed users are always admins: they are promoted on sign-in and at hub startup. When the list is non-empty, an admin whose email is removed from it is demoted to [`default_user_role`](#authentication-serverauth) at the next hub restart or their next sign-in, whichever comes first. At restart, startup reconciliation runs after operational settings are loaded, so both `admin_emails` and `default_user_role` come from the effective operational settings in the database (`hub_settings`, managed or seeded from `settings.yaml`, `--admin-emails`, or `SCION_SEED_SERVER_HUB_ADMINEMAILS`), matching login-time behavior. Two exceptions: admins with a protected `admin-api` binding (promoted from **Admin > Users**, the users API, or `scion admin promote`) stay admins, and nobody is demoted if the startup safety check failed (for example, no existing user matched the list at startup and there were no protected admins); demotions resume only after the configuration is fixed and the hub is restarted. Roles set from the admin UI for users who were never config admins (`member`, `viewer`) are not changed by this list. |
| `allowed_import_sources` | list | `[]` | Additional source prefixes, beyond `https://github.com`, that a hosted Hub may fetch on its own host when importing or discovering templates and harness-configs (import, discover, harness-config reimport). Each entry is an `https://` URL prefix (no username, password, port other than 443, query or fragment) or a Cloud Storage prefix (`gs://<bucket>/<prefix>` or `:gcs:<bucket>/<prefix>`), matched on whole path segments. Plain `http://`, `:local:`, other rclone backends, and rclone connection strings with inline options are never accepted. HTTP downloads reach public addresses on port 443 only; redirects are blocked on allowlisted non-GitHub `https://` sources. **Warning:** `gs://` sources are read using the Hub's own service account, so every project member who can import can read whatever those prefixes expose; never allowlist the Hub's own storage bucket or any prefix holding private data. Workstation hubs are exempt. The Hub fails to start on an invalid entry. Read once at startup; settings file only (no environment variable; refused by `PUT /api/v1/admin/server-config` in every mode, and `GET` leaves it out). See [Sources a hosted Hub imports from](/scion/local/templates/#sources-a-hosted-hub-imports-from). |
| `allowed_clone_hosts` | list | `[]` | Optional allow-list of Git hosts (and optionally owner/group prefixes) that bounds the Hub's project remotes, clones, pulls, and fetches (applies to project create, registration, clone, import, remote updates, clone-URL label updates, shared-workspace pulls, workspace migration probes, and broker-side agent clone dispatches). Unset or empty preserves default behaviour (any `https`, `ssh`, or `git` host accepted by the clone-URL check). Each entry is `host[:port]` or `host[:port]/owner` (for example `github.com`, `github.com/my-org`, `gitlab.com/my-group/sub`, or `ghe.corp.internal:8443`); schemes, userinfo, wildcards, queries, fragments, and `.`/`..` path segments are rejected. Host matching is exact and case-insensitive across `https://`, `ssh://`, `git://`, and SCP-style (`git@host:owner/repo`) URLs: subdomains and lookalike hosts never match. Entries without an explicit port match only the scheme's default port (`443`, `22`, `9418`); entries with a port match only that exact port. Owner prefixes match on whole path segments (nested groups such as `group/subgroup/repo` are supported). When set, clone URLs must match a strict whole-URL grammar (`[A-Za-z0-9._~-]+` userinfo, `[A-Za-z0-9._-]+` path segments with at least two segments): URLs with query strings, fragments, percent-encoding, single-segment paths, `~user` home paths, leading `/` in SCP paths, userinfo on `git://`, or non-ASCII characters are refused. A refused clone URL returns HTTP `422` naming the normalized host before any filesystem or network work. On Helm deployments (`deploy/helm/scion-hub`), configure this under `config.extra.server.hub.allowed_clone_hosts`. The Hub fails to start on an invalid entry. Read once at startup; settings file only (no environment variable; refused by `PUT /api/v1/admin/server-config` in every mode, and `GET` leaves it out). |
| `import_fetch_max_concurrent` | int | `4` | Maximum number of remote import, discovery, and reimport fetches that may run concurrently across the Hub (templates, harness-configs, skill directories, and project bundles). Values of `0` or less use the default (`4`); values above `64` are clamped to `64` with a warning in the Hub log. Requests beyond the limit fail fast with HTTP `429` (`import_fetch_busy`) and a `Retry-After` header, or an in-band `import_fetch_busy` error event with `retryAfterSeconds` on NDJSON streaming responses. Startup-only: restart required to change. Env: `SCION_SERVER_HUB_IMPORTFETCHMAXCONCURRENT`. |
| `experiments` | map | `{}` | Initial hub-wide experiment overrides seeded into the Hub database at startup (keyed by experiment name, e.g. `web.decisions: true`). Applied only when the `experiments` database row is absent or has origin `seeded` (adding absent keys only); once an admin edits or resets an experiment via the Admin UI, CLI, or API (`managed`), startup seeding leaves the row untouched. Unknown or retired experiment names log a warning and are skipped; malformed syntax or invalid booleans fail startup. Env: `SCION_SEED_SERVER_HUB_EXPERIMENTS` (comma-separated `name=bool` pairs, which take precedence over this map). See [Experiments — Seeding overrides at startup](/scion/reference/experiments/#seeding-overrides-at-startup). |
| `auto_suspend_stalled` | bool | `false` | Suspend an agent when the Hub marks it `stalled`, unless its harness does not support session resume. See [Auto-Suspend of Stalled Agents](/scion/local/agent-lifecycle/#auto-suspend-of-stalled-agents). Editable in **Operations Settings**. Seed env: `SCION_SEED_SERVER_HUB_AUTOSUSPENDSTALLED`. |
| `stalled_threshold` | duration | `"5m"` | How long a `running` agent with a recent heartbeat may go without activity events before the Hub marks it `stalled`. A value under `2m` falls back to the default. Agents in `thinking` use at least `20m` (`max(stalled_threshold, 20m)`). Editable in **Operations Settings**. Applied without a restart when settings are stored in the database; in file mode, at the next restart. Seed env: `SCION_SEED_SERVER_HUB_STALLEDTHRESHOLD`. |
| `auto_suspend_idle` | bool | `false` | Suspend a `running` agent whose activity has been `idle`, `completed` or `harness_error` for longer than `idle_suspend_after`, with suspend reason `idle`. Takes effect only while the [`lifecycle.idle_suspend`](/scion/reference/experiments/#server-experiments-with-notes) experiment is on. An interrupted idle suspend is completed by the sweep, and one whose stop never lands is abandoned (see below). See [Auto-Suspend of Idle Agents](/scion/local/agent-lifecycle/#auto-suspend-of-idle-agents). Editable in **Operations Settings**. Seed env: `SCION_SEED_SERVER_HUB_AUTOSUSPENDIDLE`. |
| `idle_suspend_after` | duration | `"15m"` | The idle auto-suspend grace period: how long an agent must hold a suspend-eligible activity (`idle`, `completed`, `harness_error`) before `auto_suspend_idle` suspends it. Minimum `5m`; a shorter value falls back to the default. The Hub checks every 5 minutes. Editable in **Operations Settings**. Seed env: `SCION_SEED_SERVER_HUB_IDLESUSPENDAFTER`. |
| `auto_shutoff_enabled` | bool | `false` | Automatically stop running agents once per local calendar day at `auto_shutoff_time` in `auto_shutoff_timezone`. Takes effect only while the [`hub.auto_shutoff`](/scion/reference/experiments/#server-experiments-with-notes) experiment is on (default off; setting or changing `auto_shutoff_*` values while off returns `412 experiment_disabled`). Stop-only: agents are never auto-started or auto-waked. Requires a valid `auto_shutoff_time` and `auto_shutoff_timezone` when `true` (fails safe to disabled otherwise). See [Automatic End-of-Day Agent Shut-off](/scion/local/agent-lifecycle/#automatic-end-of-day-agent-shut-off). Editable in **Operations Settings**. Hot-reloaded. Seed env: `SCION_SEED_SERVER_HUB_AUTOSHUTOFFENABLED`. |
| `auto_shutoff_time` | string | `""` | Local 24-hour wall-clock time in strict `HH:MM` format (`00:00` to `23:59`, e.g. `"17:00"`) at which automatic end-of-day agent shut-off runs. Required when `auto_shutoff_enabled` is `true`. Editable in **Operations Settings**. Hot-reloaded. Seed env: `SCION_SEED_SERVER_HUB_AUTOSHUTOFFTIME`. |
| `auto_shutoff_timezone` | string | `""` | Portable IANA timezone name (e.g. `"America/Edmonton"`, `"UTC"`) used to evaluate `auto_shutoff_time`. Non-portable tzdata names (`Local`, `localtime`, `posixrules`, `Factory`, `right/*`, `posix/*`) are rejected. Required when `auto_shutoff_enabled` is `true`. Editable in **Operations Settings**. Hot-reloaded. Seed env: `SCION_SEED_SERVER_HUB_AUTOSHUTOFFTIMEZONE`. |
| `auto_shutoff_exempt_projects` | list | `[]` | List of project IDs exempted from automatic end-of-day agent shut-off; running agents in these projects are left running. Leading or trailing whitespace is rejected with HTTP 422 on save; valid entries are deduplicated on save (startup and seed normalization trims whitespace). Editable in **Operations Settings**. Hot-reloaded. Seed env: `SCION_SEED_SERVER_HUB_AUTOSHUTOFFEXEMPTPROJECTS` (comma-separated project IDs). |
| `background_liveness_cap_local` | duration | `"2h"` | Maximum duration a low-CPU post-startup background process (such as a job waiting on a build lock or an exposed dev server) keeps a local-runtime agent (`docker`, `podman`, `container`) from auto-suspending after its last activity or CPU work. Does not suppress `stalled`. Set to `"0s"` to disable. Hot-reloaded. Seed env: `SCION_SEED_SERVER_HUB_BACKGROUNDLIVENESSCAPLOCAL`. |
| `background_liveness_cap_reserved` | duration | `"30m"` | Maximum duration a low-CPU post-startup background process keeps a reserving-runtime agent (`kubernetes`/`k8s`, `remote`, `cloudrun`, `cloudrun-sandbox`, `substrate`, or any unknown/empty runtime) from auto-suspending after its last activity or CPU work, bounding how long pod requests or instance allocations remain held at zero CPU. Does not suppress `stalled`. Set to `"0s"` to disable. Hot-reloaded. Seed env: `SCION_SEED_SERVER_HUB_BACKGROUNDLIVENESSCAPRESERVED`. |
| `soft_delete_retention` | duration | | Duration to retain soft-deleted agents (e.g., `"72h"`). Seed env: `SCION_SEED_SERVER_HUB_SOFTDELETERETENTION`. The same window applies to agent directories that stale-directory cleanup keeps because their workspace may hold work: once it has passed, the next agent create or start that uses the same agents directory removes them, and the removal is logged. That local check reads this value only from `~/.scion/settings.yaml` on the machine that holds the directory (the CLI machine, or the Runtime Broker). A value set in a `scion server start --config` file or in the Hub's admin settings is not seen there. Unset or `0` keeps such directories until they are deleted. |
| `soft_delete_retain_files` | bool | `false` | Preserve workspace files during the soft-delete period. When the retention window passes, the Hub asks the agent's Runtime Broker to remove the kept files before it purges the record. While that removal runs, the Runtime Broker refuses a start of the agent with a retryable `409 retained_purge_in_progress`. A Runtime Broker that cannot be reached, or whose removal keeps failing, is retried on every purge run for up to 30 days past the window; after that the record is purged and the files are reported as left on that Runtime Broker. |
| `audit_retention_days` | int | `90` | Number of days to retain mutation audit records in the Hub database. An hourly singleton maintenance job (`audit-record-cleanup`) deletes mutation audit records older than this window. Set to `0` to disable automatic cleanup and retain records indefinitely. Negative values are rejected at Hub startup. Startup-only: restart required to change. Env: `SCION_SERVER_HUB_AUDITRETENTIONDAYS`. |
| `launch_timeout` | duration | `"5m"` | Whole-launch budget for an asynchronous create or start, from the moment the Hub begins the launch until the agent reaches a terminal Hub state. A launch that has not reached one by this deadline is ended and the agent is set to `error` (`launch_timeout`). A Go duration string such as `"15m"`. There is no upper limit. A non-zero value below `30s` is replaced by the default (`5m`) with a warning in the Hub log. In `settings.yaml`, a value that is not a valid duration is ignored and the default applies. Raise it for clusters with slow pod starts. Startup-only: restart required to change. Env: `SCION_SERVER_HUB_LAUNCHTIMEOUT`. |
| `launch_keepalive_seconds` | int | `15` | Keepalive interval, in seconds, that the Hub sends to the Runtime Broker with each asynchronous create or start. A launch whose broker sends no report for 8x this interval (120s at the default) is ended and the agent is set to `error` (`broker_lost`). Values of `0` or less use the default. Startup-only: restart required to change. Env: `SCION_SERVER_HUB_LAUNCHKEEPALIVESECONDS`. |
| `missing_agent_grace` | duration | `"3m"` | How long a `running` (or `stopping`) agent may be absent from its Runtime Broker's heartbeat before the Hub marks it `error` with exit reason `container_missing` (an existing `preempted` or `evicted` exit reason and its message are kept). Applies only when the broker is online, reported a complete runtime inventory, and sent a recent previous heartbeat; agents with a lifecycle operation in progress are skipped. Values below `"1m"` fall back to the default. Env: `SCION_SERVER_HUB_MISSINGAGENTGRACE`. |
| `start_claim_lease_ttl` | duration | `"90s"` | Lease of the claim the Hub takes before dispatching any agent start; the Hub process running the start renews it every third of this. Allowed `30s` to `5m`; other values fall back to the default. Hot-reloaded. Seed env: `SCION_SEED_SERVER_HUB_STARTCLAIMLEASETTL`. |
| `start_max_duration` | duration | `"12m"` | Hard deadline on any agent start, including a wait for another Hub node to dispatch it. Minimum `11m` (the broker's pod-ready bound plus a minute). Hot-reloaded. Seed env: `SCION_SEED_SERVER_HUB_STARTMAXDURATION`. |
| `start_unconfirmed_hold` | duration | `"17m"` | Longest time a start whose outcome is unknown (for example a dispatch timeout) keeps other starts of the agent waiting, until the runtime shows whether it created anything. Minimum `16m` (the Runtime Broker's 15-minute bound on a synchronous start, plus a minute). Hot-reloaded. Seed env: `SCION_SEED_SERVER_HUB_STARTUNCONFIRMEDHOLD`. |
| `start_create_unconfirmed_hold` | duration | `"16m"` | `start_unconfirmed_hold` for a new agent's create-and-start. The Runtime Broker may go on starting the agent for up to 15 minutes after the Hub stops waiting for it, so the allowed range is `16m` up to `start_unconfirmed_hold`. A value from an earlier release below the minimum (for example `5m`) is raised to `16m` with a warning, and a lower `start_unconfirmed_hold` (for example `13m`) to `16m`; such values still save. Hot-reloaded. Seed env: `SCION_SEED_SERVER_HUB_STARTCREATEUNCONFIRMEDHOLD`. |
| `perf_trace` | bool | `false` | Turns on per-request performance tracing for diagnosis. Observe only. See [Request performance tracing](#request-performance-tracing) and the [developer guide](/scion/contributing/perf-tracing/). Startup-only: restart required to change. Env: `SCION_SERVER_HUB_PERFTRACE`. |
| `csp_report_raw_samples` | bool | `false` | Adds each browser policy report's `sample` to its `csp_violation` log record. Off by default: a sample can hold the start of page content (for a Trusted Types report, the text passed to the API, such as a chat message), and log records follow your log retention. Turn it on only for a short diagnosis, then off. See [Browser Policy Reports](/scion/reference/api/#browser-policy-reports-hub). Startup-only: restart required to change. Env: `SCION_SERVER_HUB_CSPREPORTRAWSAMPLES`. |
| `membership_sweep_report_only` | bool | `false` | Puts the membership-standing sweep in report-only mode: it logs and audits (`agent_hold_would_set`) each agent it would hold and stop, and holds and stops none. Off by default (the sweep enforces). Holds from membership changes made while it is on still apply. Set it on every replica: the sweep runs on whichever replica takes its lock, and a replica left enforcing holds the listed agents at its next sweep. For the first boot after an upgrade; see [Upgrading: report-only first boot](/scion/reference/agent-suspension/#upgrading-report-only-first-boot). Startup-only: restart required to change. Env: `SCION_SERVER_HUB_MEMBERSHIPSWEEPREPORTONLY`. |
| `cors` | object | | CORS configuration (see below). |
| `conduit` | object | | Conduit relay settings (see [Conduit](#conduit-serverhubconduit)). |
| `port_proxy` | object | | Agent port proxy settings (see [Port proxy](#port-proxy-serverhubport_proxy)). |
| `sse` | object | | Browser events stream settings (see [Events streams](#events-streams-serverhubsse)). |
| `platform_request_timeout` | duration | | Request timeout of the platform in front of the Hub, for example the Cloud Run service timeout. No default. When set, the events stream maximum age and the conduit `lifetime_cap` are lowered to 0.8 of it (see [Platform request timeout](#platform-request-timeout)). Between `"150s"` and `"24h"`. Startup-only: restart required to change. Env: `SCION_SERVER_HUB_PLATFORMREQUESTTIMEOUT`. |
| `chat` | object | | Web chat limits (see [Chat search](#chat-search-serverhubchatsearch)). |
| `schedules` | object | | Limits on recurring schedules (see [Recurring schedules](#recurring-schedules-serverhubschedules)). |
| `default_message_mode` | string | `"project"` | [Message mode](/scion/reference/messaging-authorization/) of a new agent when neither the create request, its template nor its parent agent sets one: `none`, `owner`, `direct`, `tree` or `project`. `hub` is refused: hub mode is granted per agent. Existing agents keep their mode. Startup-only: restart required to change. Env: `SCION_SERVER_HUB_DEFAULTMESSAGEMODE`. |
| `message_ready_hold` | duration | `"5m"` | Maximum time the Hub holds a message addressed to an agent that is still starting or resuming (`hold_kind=ready`) before expiring it to `failed` (`agent did not become ready`). Minimum `90s`; shorter positive values are raised to `90s`. An unparsable duration logs a warning and falls back to the default (`5m`). Startup-only: restart required to change. Env: `SCION_SERVER_HUB_MESSAGEREADYHOLD`. |
| `uploads` | object | | Web upload limits (see [Uploads](#uploads-serverhubuploads)). |
| `init_firewall` | object | | Hub-wide operator-authoritative egress firewall policy sealed onto every broker dispatch and unioned with `server.broker.init_firewall` when an agent opts into `SCION_INIT_FIREWALL` (see [Hub Init Firewall](#hub-init-firewall-serverhubinit_firewall)). Startup-only: restart required to change. |
| `image_digests_file` | string | | Path to a deploy-time JSON manifest (max 1 MiB) mapping bundled `scion-*` image names to immutable `sha256` digests: `{"version": "<release>", "digests": {"scion-claude": "sha256:<64-hex>", ...}}`. Every key must be a lowercase single-segment OCI image name (`^[a-z0-9][a-z0-9._-]{0,127}$`), every digest must match `^sha256:[0-9a-f]{64}$`, and `digests` must be non-empty; an unreadable or invalid file fails Hub startup. When the [`hub.image_digest_pinning`](/scion/reference/experiments/#server-experiments-with-notes) experiment is enabled, the Hub pins bundled `scion-*` images whose tag is `latest` or absent to `@sha256:<digest>` on create, start, and restart dispatch (explicit non-`latest` tags, user-supplied digests, and non-bundled images are untouched). Layer-0 operator-only: read once at startup, never API-writable (refused by `PUT /api/v1/admin/server-config` and omitted from `GET`). Overridden by `SCION_IMAGE_DIGESTS_FILE`. |

#### Public ingress (`server.hub.public_ingress`)

Operator-only configuration for the Hub's non-IAP public ingress origin on the shared `:8080` listener. Active only when the [`hub.public_ingress`](/scion/reference/experiments/#server-experiments-with-notes) experiment is enabled and `url` is set. If `url` is set while `hub.public_ingress` is disabled, the Hub logs a startup warning and leaves the role inactive. Read once at startup; refused by `PUT /api/v1/admin/server-config` in every mode and omitted from `GET`.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `url` | string | | External origin (`https://host[:port]`, or `http` for loopback only; no path, query, fragment, userinfo, or IPv6 literal) confined by the `public_ingress` role of the host-role guard. Must use a host name distinct from `public_url`, `content_url`, and `agent_endpoint`; conflicts fail startup. Env: `SCION_SERVER_HUB_PUBLICINGRESS_URL`. |
| `disabled_categories` | list | `[]` | Optional list of compiled public-ingress route categories to disable (narrowing only, never widening). Allowed values: `health`, `oidc`, `webhooks`. Unknown values fail startup. Disabling `webhooks` keeps advertised webhook URLs on `public_url`; disabling `oidc` keeps `jwks_uri` on `issuer_url` / `public_url`. Set in `settings.yaml` (no direct `SCION_SERVER_*` environment variable; set via `HUB_PUBLIC_INGRESS_DISABLED_CATEGORIES` in `scripts/starter-hub` or `hub.publicIngress.disabledCategories` in Helm). |

When fronting `public_ingress.url` with a reverse proxy or load balancer, also configure [`server.trusted_proxies`](#runtime-broker-transport-and-trusted-proxies) with the proxy's source IP or CIDR range so per-IP webhook rate limits key on real caller IPs. See [Proxy Auth (Google IAP) — Public unauthenticated ingress](/scion/hosted/ha/auth-proxy-iap/#public-unauthenticated-ingress-webhooks-oidc-health-probes) and [Security Reference — Public Unauthenticated Ingress](/scion/reference/security/#64-public-unauthenticated-ingress-and-the-three-origin-model).

#### Hub Init Firewall (`server.hub.init_firewall`)

Controls the hub-wide operator-authoritative egress allowlist and SSH opt-in sent on every create, start, and restart dispatch. The Runtime Broker re-validates the hub policy and takes the **union** with its own `server.broker.init_firewall` (deduped domains, `allow_ssh` enabled if either source sets it, capped at 64 entries per source and 128 combined). Invalid entries fail hub startup.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `allow_domains` | list | `[]` | Extra DNS hostnames sent to every Runtime Broker and unioned with `server.broker.init_firewall.allow_domains` and `init-firewall.sh`'s built-in allowlist (max 64 unique entries). Each entry is trimmed, lowercased, and validated as a multi-label ASCII DNS name; wildcards, IP literals, CIDRs, `localhost`, and shell metacharacters are rejected. Env: `SCION_SERVER_HUB_INITFIREWALL_ALLOWDOMAINS` (comma-separated). |
| `allow_ssh` | bool | `false` | Allow outbound SSH (`tcp/22`) to any IPv4 host when the opt-in egress firewall is active. Off by default; SSH to allowlisted hosts (such as GitHub) works without this flag. Env: `SCION_SERVER_HUB_INITFIREWALL_ALLOWSSH`. |

**Trust model and version skew.** The Hub's dispatch send wrappers unconditionally overwrite the top-level `initFirewall` wire field from `server.hub.init_firewall` immediately before every broker transport call; no user, template, harness-config, secret, or parent agent can set or widen it. Both the Hub and the Runtime Broker must support `initFirewall` for hub-sourced domains to apply; an older Runtime Broker ignores the unknown field and fails safe with its own config and the built-in list. See [Broker Init Firewall](#broker-init-firewall-serverbrokerinit_firewall) for the CDN/IP-set warning and the DNS egress rules.

#### Recurring schedules (`server.hub.schedules`)

Limits on recurring (cron) schedules of every kind (`message`, `dispatch_agent`, `exec`) and every author. They are checked whenever a schedule is armed: on create, on a cron change, and on enable or resume. Schedules that are already active keep running when the limits change; a paused schedule that breaks them must be edited before it can be resumed. Startup-only: restart required to change.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `min_interval` | duration | `"5m"` | Shortest interval a schedule's cron expression may fire at, from its minute and hour fields (for example `0,1 * * * *` fires one minute apart and is refused at `5m`). `"0s"` turns the check off; at most `"24h"`. The default matches the default `launch_timeout`: a `dispatch_agent` schedule starts an agent on every fire, and a wake-message schedule every minute keeps an agent from ever idling. Refused with `400`. Env: `SCION_SERVER_HUB_SCHEDULES_MININTERVAL`. |
| `max_active_per_project` | int | `100` | Most active recurring schedules one project may hold, of every kind together (exec schedules also keep their own limits). `0` means no cap; at most `10000`. Refused with `429` (`quota_exceeded`). Env: `SCION_SERVER_HUB_SCHEDULES_MAXACTIVEPERPROJECT`. |

The user who created a schedule can pause or delete it even without the `scheduled_event.update` or `scheduled_event.delete` permission (project members hold neither), when signed in interactively and still able to read the project's schedules. Resuming and editing still need `scheduled_event.update`.

#### CORS (`server.hub.cors`)

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `enabled` | bool | `true` | Enable CORS. |
| `allowed_origins` | list | `["*"]` | Allowed origins. |

#### Conduit (`server.hub.conduit`)

Settings for the in-process conduit relay and its stream grants. They take effect only when the `hub.conduit` [experiment](/scion/reference/experiments/) is on. All of them are read at startup, so a change needs a restart. An invalid value is a startup error, not silently ignored.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `grant_key_activation` | duration | `"15m"` | Delay between publishing a new grant signing key and signing with it. Minimum `"1m"`. Targets must refresh their keys at least this often. Flag: `--conduit-grant-key-activation`. Env: `SCION_SERVER_HUB_CONDUIT_GRANTKEYACTIVATION`. |
| `tcp_allowed_ports` | list of int | `[]` | Additional agent-local ports a TCP stream grant may target, on every agent, besides that agent's exposed ports. The reserved ports (9810, 18380, 18381) are always refused. Empty means exposed ports only; this setting never narrows access to exposed ports. Flag: `--conduit-tcp-allowed-ports`. Env: `SCION_SERVER_HUB_CONDUIT_TCPALLOWEDPORTS` (comma-separated). |
| `disable_ssh` | bool | `false` | Turn off the agents' embedded SSH server: `scion ssh`, `scion tunnel --ssh`, `scion ssh-config` and VS Code Remote-SSH (shell, `exec`, `sftp`, and SSH port and socket forwarding). TCP tunnels, the port proxy and terminal attach keep working. The Hub refuses SSH tunnels as soon as it restarts with the setting, and agents started after the change do not serve SSH at all. Env: `SCION_SERVER_HUB_CONDUIT_DISABLESSH`. |
| `deny_ports` | list of int | `[]` | Agent-local ports no tunnel may reach, on every agent: TCP tunnels, the port proxy (over Conduit or the port-forward tunnel), and SSH `direct-tcpip` forwarding. It wins over exposed ports and `tcp_allowed_ports`. The Hub refuses TCP streams and proxy requests to these ports, and agents started after the change refuse them as well, including SSH forwarding, which the Hub cannot see. Env: `SCION_SERVER_HUB_CONDUIT_DENYPORTS` (comma-separated). |
| `disable_ssh_socket_forwarding` | bool | `false` | Refuse SSH Unix socket forwarding (`direct-streamlocal`) to every socket in the agent. Applied by agents started after the change. Env: `SCION_SERVER_HUB_CONDUIT_DISABLESSHSOCKETFORWARDING`. |
| `internal_listen` | string | | `host:port` of the internal relay API listener, used by multi-node deployments. It serves only the internal relay API and must be reachable only inside the cluster or VPC, never publicly. Without `internal_tls_cert_file` and `internal_tls_key_file` it must be a loopback address (a loopback IP literal: 127.0.0.0/8 or `::1`, not `localhost`); see **TLS on the internal hop** below. Setting `internal_advertise` without it is a setting error: an HA hub refuses to start, and a single-node hub logs it and runs without the relay. Flag: `--internal-listen`. Env: `SCION_SERVER_HUB_CONDUIT_INTERNALLISTEN`. |
| `internal_advertise` | string | | Base URL (`http(s)://host:port`) other hub nodes use to reach this node's internal listener. It must be `https://` unless its host is loopback (a loopback IP literal: 127.0.0.0/8 or `::1`, not `localhost`). Default: `POD_IP` with the listen port, else the listen host if it is not a wildcard, with `https://` when the listener serves TLS. Flag: `--internal-advertise`. Env: `SCION_SERVER_HUB_CONDUIT_INTERNALADVERTISE`. |
| `internal_tls_cert_file` | string | | Path of the PEM certificate chain the internal listener serves TLS with. Set together with `internal_tls_key_file`. Re-read when the file changes (at most once a minute), so a rotated certificate needs no restart. Flag: `--internal-tls-cert-file`. Env: `SCION_SERVER_HUB_CONDUIT_INTERNALTLSCERTFILE`. |
| `internal_tls_key_file` | string | | Path of the PEM private key of `internal_tls_cert_file`. Flag: `--internal-tls-key-file`. Env: `SCION_SERVER_HUB_CONDUIT_INTERNALTLSKEYFILE`. |
| `internal_tls_ca_file` | string | | Path of the PEM CA bundle every internal hop client verifies peers with. When set it replaces the system roots. A private or internal CA **requires** it: the system roots do not validate such a certificate, and the hop then fails. Read at startup. Flag: `--internal-tls-ca-file`. Env: `SCION_SERVER_HUB_CONDUIT_INTERNALTLSCAFILE`. |
| `internal_tls_server_name` | string | | Name internal hop clients verify in the peer certificate instead of the dialed host, so one certificate (for example with the name `scion-relay.internal`) can serve every node dialed by its pod IP. Set the same value on every node. Default: the dialed host. Flag: `--internal-tls-server-name`. Env: `SCION_SERVER_HUB_CONDUIT_INTERNALTLSSERVERNAME`. |
| `peer_auth` | string | `"auto"` | Relay-peer authentication: `auto`, `oidc` or `hmac`. Requests between relays are always signed with a key derived from `peer_secret`, the [`server.keyring_file`](#environment-variables) signing ring (when `peer_secret` is unset, carrying `X-Conduit-Peer-Key-Id` and `X-Conduit-Peer-Signature-Version: 2` when `signing.emit` is `"versioned"`), or the hub's signing secret, which is required in every mode. `oidc` also requires a Google OIDC ID token, `auto` adds the ID token on GCP, and `hmac` uses the signature alone. Used only when this node serves the internal relay API (`internal_listen` set, or any HA hub): a single-node hub without `internal_listen` starts its relay with no relay-peer authentication and refuses requests to and from other relays. Env: `SCION_SERVER_HUB_CONDUIT_PEERAUTH`. |
| `peer_service_accounts` | list | own service account | With OIDC peer auth, the service-account emails allowed to call the internal relay API. The hub logs a warning at startup when the default resolves to a Compute Engine default service account. Env: `SCION_SERVER_HUB_CONDUIT_PEERSERVICEACCOUNTS` (comma-separated). |
| `peer_audience` | string | `"scion-conduit-relay-peer"` | With OIDC peer auth, the ID token audience. It must be identical on every hub node. Env: `SCION_SERVER_HUB_CONDUIT_PEERAUDIENCE`. |
| `reconnect_window` | duration | `"5s"` | Jitter window sent with a planned close: targets redial after a random delay within it. Between `"0s"` and `"5m"`. Flag: `--conduit-reconnect-window`. Env: `SCION_SERVER_HUB_CONDUIT_RECONNECTWINDOW`. |
| `authz_recheck_interval` | duration | `"60s"` | Period of the authorization re-check sweep of open user streams: port proxy streams (including user requests on the legacy port-forward tunnel), terminal attach streams on the agent's Conduit session, and `scion tunnel` streams. User streams are also re-checked when the user's access changes and when the hub's event connection is re-established; Runtime Broker placement lookups are shared across streams evaluated in the same sweep. A stream whose active user lost the permission is closed with `4403 forbidden` (or `4401 authz_expired` if the user is no longer active) within one interval even if the revocation event is missed; revocations normally close it at once. Between `"1s"` and `"10m"`. Flag: `--conduit-authz-recheck-interval`. Env: `SCION_SERVER_HUB_CONDUIT_AUTHZRECHECKINTERVAL`. |
| `lifetime_cap` | duration | `"3500s"` | Lifetime cap of a conduit session. Set it below the platform's connection limit (Cloud Run request timeout, load balancer or proxy timeout). 60 seconds before the cap the relay sends `GoAway`: the session takes no new streams, the agent reconnects, and streams still open are closed with `4503 relay_restart` within 30 seconds and never later than the cap. A PTY client sees that close as `4503` and reconnects. Server-sent events are not affected. Between `"90s"` and `"24h"`. When [`platform_request_timeout`](#platform-request-timeout) is set, the cap is lowered to 0.8 of it (never below `"90s"`). Each session gets its own jittered cap so sessions opened together do not all reconnect together: between 80% and 120% of the cap when `platform_request_timeout` is set, and between 80% and 100% of it otherwise, because the cap is then the platform limit itself. Flag: `--conduit-lifetime-cap`. Env: `SCION_SERVER_HUB_CONDUIT_LIFETIMECAP`. |
| `shutdown_grace` | duration | | Time the platform allows between `SIGTERM` and killing the hub process. No default; the Cloud Run deployment profiles set `"10s"`. While the conduit relay runs, the hub handles `SIGTERM` (and `SIGINT`) by sending `GoAway` to every conduit session before its listeners close, with a drain deadline of at most `shutdown_grace` minus 2 seconds when this key is set (a value of 2 seconds or less gives a 1 ms deadline); when it is unset there is no cap and the drain deadline stays 30 seconds. Agents open a replacement session and streams still open at the deadline are closed with `4503 relay_restart`. In external relay mode with the ingress proxy serving there is no relay in the hub: the hub stops proxying conduit dials, asks the relays to drain the sessions it proxied, and closes the proxied connections still open when that drain step ends (see [Separate Conduit Relays](/scion/hosted/ha/separate-relay/#hub-ingress)). When set, it is also the whole hub process's shutdown budget: the co-located Runtime Broker's shutdown, the HTTP drain and the background teardown each get a share of `shutdown_grace` minus 2 seconds (half of `shutdown_grace` when it is 4 seconds or less), and the process exits within `shutdown_grace` even if a step has not finished (exit status 1 in that case). When it is unset, the drain stays 30 seconds and each shutdown step keeps its own bound, so one stop can take a minute or more (up to 35 seconds for the co-located broker, then up to 30 seconds of HTTP drain): on a hub run by systemd or Kubernetes, set it below the stop timeout (for example `"20s"` for a 30-second stop timeout). From the first `SIGTERM` or `SIGINT`, `/healthz` and `/readyz` answer `503` and new requests other than health checks and Runtime Brokers' own requests get `503` with `Retry-After`; a second signal forces the shutdown (exit status 1). Must be a duration greater than 0. Read at startup; a change needs a restart. Env: `SCION_SERVER_HUB_CONDUIT_SHUTDOWNGRACE`. |
| `shutdown_lame_duck` | duration | see description | How long the hub keeps its HTTP listeners open after marking itself shutting down (`/healthz` and `/readyz` answer `503`; new non-broker requests get retryable `503` with `Retry-After` and `Connection: close`) before closing listeners for HTTP drain, so load balancers observe the unhealthy status before connections close. Defaults to `"0s"` when `shutdown_grace` is unset, or `min(6s, clamp)` when `shutdown_grace` is set (`"0s"` disables it even when `shutdown_grace` is set). When `shutdown_grace` is set, the effective window is clamped to at most `(httpDrainEnd - T0) - 1s` (i.e. `3S/4 - 1s`, where `S = max(shutdown_grace - 2s, shutdown_grace/2)`) so HTTP drain, the `4503 relay_restart` flush, and the exit watchdog remain within `shutdown_grace`. Interruptible by a second `SIGINT` or `SIGTERM`. Must be a duration greater than or equal to 0. Read at startup; a change needs a restart. Env: `SCION_SERVER_HUB_CONDUIT_SHUTDOWNLAMEDUCK`. |
| `proxy_session_max_age` | duration | `"1h"` | How long a user's Conduit session admitted through trusted-proxy authentication (no bearer credential, so no expiry of its own) may open new tunnels, counted from admission. After it, a new tunnel request on that session is refused with `401`; tunnels already open are unaffected. Between `"5m"` and `"1h"`. Env: `SCION_SERVER_HUB_CONDUIT_PROXYSESSIONMAXAGE`. |
| `stream_authz_max` | object | see description | Authorization interval of open streams, per originating principal kind (`user`, `broker`, `agent`). When a stream reaches its interval, the hub re-checks the principal: if the permission still holds, the stream is renewed for one more interval; if an active user lost permission, it is closed with `4403 forbidden`, and if the user is no longer active it is closed with `4401 authz_expired` (`4404 target_not_found` if the agent is gone). If the check cannot be evaluated (for example a store outage), the stream is never renewed or closed early; it is closed with `4401 authz_expired` at the end of its current interval. Revocations and the `authz_recheck_interval` sweep close a revoked stream sooner, but never extend it. Defaults: `user` `"8h"`, `broker` `"24h"`, `agent` `"24h"`, each between `"1m"` and `"168h"`. Only `user` is enforced today (port proxy streams, including user requests on the legacy port-forward tunnel, terminal attach streams on the agent's Conduit session, and `scion tunnel` streams); the `broker` and `agent` values are validated but not yet applied. Flag: `--conduit-stream-authz-max-user`. Env: `SCION_SERVER_HUB_CONDUIT_STREAMAUTHZMAX_USER`, `SCION_SERVER_HUB_CONDUIT_STREAMAUTHZMAX_BROKER`, `SCION_SERVER_HUB_CONDUIT_STREAMAUTHZMAX_AGENT`. |
| `instance_id` | string | see description | This node's relay instance id. It must be unique among live hub processes: a relay that starts with an id already in use takes it over from the other process. Up to 128 printable ASCII characters, no spaces. Default: `POD_NAME` when set, else the host name plus a random per-process suffix. Env: `SCION_SERVER_HUB_CONDUIT_INSTANCEID`. |
| `relay_mode` | string | `"in_process"` | Where conduit sessions are held. `in_process` runs a relay in every hub process. `external` runs none: separate relay processes (`scion server --role relay`, see [Relay Settings](#relay-settings-serverrelay)) hold the sessions, and the hub serves no conduit sessions itself. External mode requires `peer_secret`, `internal_listen` (the relays call the hub internal API on it) and the `hub.conduit` experiment; startup fails without them. Layer 0 (bootstrap); read at startup, restart required. Env: `SCION_SERVER_HUB_CONDUIT_RELAYMODE` (or `SCION_SERVER_HUB_CONDUIT_RELAY_MODE`). |
| `ingress` | string | `"proxy"` | How a hub in external relay mode serves a conduit dial. `proxy` reverse-proxies the dial to the relay chosen by selection, over a `relay-peer` leg; it requires HMAC peer authentication: under any other resolved `peer_auth` (OIDC, including `auto` on GCP) the hub starts with the proxy off and conduit dials get `503` `conduit_not_serving` (cause `ingress_requires_hmac`). `redirect` answers with the chosen relay's public URL. Ignored with `relay_mode: in_process`. Layer 0 (bootstrap); read at startup, restart required. Env: `SCION_SERVER_HUB_CONDUIT_INGRESS`. |
| `target_stream_deadlines` | string | `"off"` | Whether targets enforce user streams' authorization deadlines locally. `off` leaves enforcement with the hub or relay node that holds the stream. With `enforce`, a target closes a user stream at its authorization deadline unless it is renewed. The hub publishes the value to targets with the grant keys (`GET /api/v1/conduit/grant-keys`). User streams to targets that support renewal carry their deadline in the open grant, and the node holding the stream renews it at about 80% of the interval, in both modes (in external relay mode, hub-held streams renew over the bridge to the separate relay, and tunnels held by a separate relay are re-checked and renewed by that relay's stream scheduler when the forwarding relay advertises `tunnel_recheck`, carrying route `relay_tunnel` in refusals and unstamped counts). With `enforce`, an open stream that the hub or relay cannot keep renewed is refused with `503 unavailable` (reason `stream_renewal_unavailable`) on tunnels, the port proxy and PTY attach. Today that covers a relay-held tunnel forwarded by an older relay that does not support tunnel re-check, and users whose identity has no renewal path (federated users, whose grants carry no deadline under `off`). The hub logs a warning at startup when `enforce` is set with `relay_mode: external`. Also with `enforce` and `relay_mode: external`, a user stream to an agent whose sciontool does not support stream renewal is refused before it opens: `409 agent_upgrade_required` (reason `stream_renewal_unsupported`) on tunnels and the port proxy, and `503 runtime_attach_unsupported` with the same reason on PTY attach. Restart such an agent on an image whose sciontool supports stream renewal. In that mode a user PTY attach never uses the runtime broker's terminal path, and goes over the agent's own session instead. In that mode user requests never fall back to the older routes: when the agent has no conduit session, or conduit is not available on the hub, the port proxy and PTY attach answer with a retryable 503 (`unavailable`), and exposed ports that only the port-forward tunnel can serve (a non-loopback host) are unavailable. Because streams are renewed in both modes, streams opened under `off` keep being renewed after a switch to `enforce`. A stream that stops being renewed, for example one held by a node that is no longer running, ends at its deadline (at most the configured user `stream_authz_max`). Requires the `hub.conduit` experiment. Set it in the settings file or the environment; `scion server start` has no flag for it. Env: `SCION_SERVER_HUB_CONDUIT_TARGETSTREAMDEADLINES` (or `SCION_SERVER_HUB_CONDUIT_TARGET_STREAM_DEADLINES`). |
| `peer_secret` | string (secret) | | Dedicated relay-peer secret: the HMAC key of every call between the hub and separate relays, and between relays, is derived from it (unless `peer_key_file` and `peers` are configured; see below). Raw octets, used as given: no decoding. Exactly one trailing newline is removed, then the value must hold at least 32 octets, at least 16 of them distinct. Generate one with `openssl rand -base64 32` and use the output as it is. Required in external relay mode and on `--role relay` when `peer_key_file` is not set, where startup fails without it; in `in_process` mode it is validated but not used; the hub also refuses to start if it equals the session secret. It is independent of the session secret: a relay never holds the session secret. Never stored in the database or logged, and never returned by the server-config API; a non-empty value in a server-config `PUT` is refused, and an empty or null value is ignored. It is never passed into agent or workload environments. Prefer a file-mounted `settings.yaml` over the environment. Layer 0 (bootstrap); read at startup, restart required. Env: `SCION_SERVER_HUB_CONDUIT_PEERSECRET` (or `SCION_SERVER_HUB_CONDUIT_PEER_SECRET`). |
| `peer_key_file` | string | | Opt-in per-peer Ed25519 private key file (`0600` owner-only JSON `{"keyId": "<id>", "privateKey": "<base64 32-byte seed or 64-byte Ed25519 key>"}`) used by this hub or separate relay to sign relay-peer requests with `X-Conduit-Peer-Signature-Version: 3` (`scion-conduit-peer-v3`) and `X-Conduit-Peer-Key-Id`. Set together with `peers` (if either `peer_key_file` or `peers` is set, both are required, and this node's own `instance_id` must appear in `peers` with its role — `"hub"` or `"relay"` — and a matching `keyId` and public key). When configured, this node signs its outbound relay-peer calls with its Ed25519 key instead of a shared secret and verifies each inbound v3 call only against the enrolled public keys and role of the caller named in `X-Conduit-Peer-Caller` (`hub:` calls require `role: "hub"`, `relay:` calls require `role: "relay"`), so a compromised relay's key cannot forge calls from another relay or from a hub. Never returned by the server-config API (`PUT` refuses a non-empty `peer_key_file` or `peers`). Layer 0 (bootstrap); read at startup, restart required. Env: `SCION_SERVER_HUB_CONDUIT_PEERKEYFILE`. |
| `peers` | list | | Enrolled relay-peer public keys for per-peer Ed25519 authentication (`peer_key_file`): each entry has `id` (the peer's `server.hub.conduit.instance_id`), `role` (`"relay"` or `"hub"`), and `keys` (one or more `{"keyId": "<id>", "publicKey": "<base64 32-byte Ed25519 public key>"}` entries so keys can rotate with overlap). Layer 0 (bootstrap); read at startup in `settings.yaml`, restart required. |

**Restricting what users reach in agents.** `disable_ssh`, `deny_ports` and `disable_ssh_socket_forwarding` help when agents share their container with local services that users of the Hub should not reach through it, such as a credential proxy or a control socket. The Hub sends them to each agent at create, start and restart as `SCION_CONDUIT_POLICY`, replacing any value from project, template or agent env, and `sciontool` enforces them where it makes the connection. Only agents running a `sciontool` that knows the setting enforce it; the Hub-side checks (SSH tunnels, TCP ports, the port proxy) apply to every agent. An agent that cannot read the value, including one that meets a field it does not know, refuses SSH and every port until its image is updated. `deny_ports` and `disable_ssh_socket_forwarding` restrict forwarding only. They are not a boundary against a user who can run commands in the agent: an SSH shell, or a terminal attached with `agent.attach` (the tmux session), can connect to any local service itself. `disable_ssh` removes the SSH shell but not terminal attach; a service that users with `agent.attach` must not reach should not run in the agent's container.

**Rotating grant keys.** `POST /api/v1/admin/conduit/grant-keys/rotate` (unscoped Hub administrators only, `hub.conduit_grant_keys.execute`) rotates in a new grant signing key with an overlap window: grants signed with the outgoing key stay valid until the earlier of their own expiry and the outgoing key's `NotAfter`. Once the new key activates, the outgoing key can no longer sign; the Hub keeps only its public half. After `NotAfter` the Hub stops publishing the key, but keeps its public half for the stream renewal check for one `stream_authz_max.user` interval plus 30 seconds. The response lists only key IDs and timestamps.

**Revoking a grant key.** To withdraw a grant key at once, rotate first, wait until the new key is active (`activate_at` in the rotate response), then call `POST /api/v1/admin/conduit/grant-keys/revoke` with `{"kid": "<old key id>"}` (same permission as rotate). The key stops verifying anything at once. Streams whose latest grant it signed are not renewed again and end at their current authorization deadline. The key that signs now cannot be revoked.

**Upgrading hub replicas.** Upgrade all hub replicas to this version before the next grant key rotation, and not within one overlap window of a rotation (the activation delay plus the overlap, about 1 hour 15 minutes with the defaults). An upgraded hub does not rewrite a stored key ring that has one active key and no successor.

**TLS on the internal hop.** The internal hop (between hub nodes, and between hubs and separate relays) carries user and agent credentials and session content, so it is never plaintext off the host. With `internal_listen` set, the hub or relay refuses to start when:

- `internal_listen` is not a loopback address (a loopback IP literal: 127.0.0.0/8 or `::1`, not `localhost`) and `internal_tls_cert_file` and `internal_tls_key_file` are not set;
- `internal_advertise`, or on a separate relay `server.relay.hub_internal_url`, is `http://` to a host that is not loopback.

Hub and relay clients also refuse to send anything to a peer endpoint that is `http://` to a host that is not loopback. Only loopback IP literals count; a host name, `localhost` included, is never resolved for this decision and is refused. There is no override. To fix a refusal, give every node a certificate and set `internal_tls_cert_file` and `internal_tls_key_file`. If that certificate comes from a private or internal CA, also set `internal_tls_ca_file` on every node. Alternatively, bind `internal_listen` to `127.0.0.1` behind a TLS terminator on the same host, and advertise that terminator's `https://` address. When upgrading multi-node hubs or separate relays, set these keys on every node in the settings file or the environment (not as `--internal-tls-*` flags, which older binaries refuse) before upgrading, then upgrade all hubs and relays together; see [Upgrading](/scion/hosted/ha/separate-relay/#upgrading).

**Hosted HA.** Hosted HA mode is active in `--hosted` mode when any of three triggers holds: `server.hub.ha: true` (`SCION_SERVER_HUB_HA=true`), Cloud Run (`K_SERVICE` set), or a remote object storage provider (`server.storage.provider: gcs` or `s3`) with `server.auth.mode: proxy`. (Using `server.database.driver: postgres` on a single-node Hub without one of these triggers does not enable Hosted HA.) In an HA deployment `hub.conduit` defaults off; when explicitly enabled, each hub node runs a relay that other nodes must reach directly, so the hub refuses to start when:

- the grant key ring is not stored with the shared at-rest key;
- it runs on Cloud Run (`K_SERVICE` is set), whose instances are not individually addressable;
- `internal_advertise` uses the public hub host or a `*.run.app` host;
- the relay is not addressable at its internal endpoint, or answers its self-check as another instance.

Outside HA, a relay that cannot start is logged and the hub serves without it.

#### Port proxy (`server.hub.port_proxy`)

Settings for the agent port proxy (`/api/v1/agents/{id}/ports/{port}/...`) when it runs over the agent's Conduit session (the `hub.conduit` [experiment](/scion/reference/experiments/)). Read at startup, so a change needs a restart. An invalid value is a startup error.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `response_header_timeout` | duration | `"60s"` | How long the proxy waits for the service on the agent port to send its response headers, counted from when the request has been sent. This includes the WebSocket handshake. If the headers do not arrive in time, the proxy cancels the upstream request, answers `504` (code `runtime_error`; a browser gets the proxy error page) and counts it in `scion.hub.port_proxy.upstream_timeout`. The response body has no time limit: server-sent events, downloads, chunked responses and upgraded WebSockets keep flowing once the headers have arrived. Between `"5s"` and `"10m"`; `0` is not accepted. Env: `SCION_SERVER_HUB_PORTPROXY_RESPONSEHEADERTIMEOUT`. |
| `view_ttl` | duration | `"2h"` | With the `hub.port_view` [experiment](/scion/reference/experiments/) on, how long a page link stays valid. The hub creates one when a user opens an exposed port from the hub. Opening the port's link from the hub again creates a new one. The lifetime is fixed when the link is created; using the link does not extend it. Between `"15m"` and `"24h"`. Env: `SCION_SERVER_HUB_PORTPROXY_VIEWTTL`. |

#### Events streams (`server.hub.sse`)

Settings for the browser events stream (`/events`, server-sent events), which the web UI keeps open for live updates (agent heartbeats that change no visible state do not emit status events on `/events`). Read at startup, so a change needs a restart. An invalid value is a startup error. Both are Layer 0: a hosted Hub's server-config API refuses them. For concurrency, memory, and timeout sizing on request-counted platforms such as Cloud Run, see [Sizing for Long-Lived Connections](/scion/hosted/ha/sizing/).

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `max_connection_age` | duration | `"10m"` | Maximum age of an events stream. At that age the Hub sends a `reconnect` event and closes the stream, and the browser reconnects at once. Each stream gets its own age between 80% and 120% of this value, so streams opened together do not all reconnect together. When [`platform_request_timeout`](#platform-request-timeout) is set, the value is first lowered to 0.8 of it. Between `"1m"` and `"24h"`. Env: `SCION_SERVER_HUB_SSE_MAXCONNECTIONAGE`. |
| `heartbeat_interval` | duration | `"30s"` | Interval between the heartbeat events of an events stream. The web client treats a stream that has been silent for 75 seconds as dead, so the maximum is `"1m"`. Between `"5s"` and `"1m"`. Env: `SCION_SERVER_HUB_SSE_HEARTBEATINTERVAL`. |
| `max_streams_per_user` | integer | `8` | Maximum concurrent events streams one user may hold on a single Hub instance. When exceeded, the Hub closes the user's oldest stream with `event: superseded` (`{"reason":"cap"}`), logs a warning, and increments `scion.hub.sse.cap_reached`. Between `1` and `1000`. Env: `SCION_SERVER_HUB_SSE_MAXSTREAMSPERUSER`. |

Each stream's maximum age is recorded on the stream and appears as `max_age_ms` in its `events stream closed` log line.

#### Platform request timeout

Many platforms and proxies end a request after a fixed time, for example the Cloud Run service request timeout (300 seconds by default, at most 3600). Long-lived requests that run into that limit are cut by the platform instead of being ended by the Hub, and while they stay open each one holds a request slot (on Cloud Run, one unit of `containerConcurrency`).

Set `server.hub.platform_request_timeout` to the platform's timeout. The Hub then ends events streams and conduit sessions before it:

- Events stream maximum age: `min(sse.max_connection_age, 0.8 × platform_request_timeout)`, then the per-stream jitter of ±20%. With a 900-second timeout and the defaults, streams end after 8 to 12 minutes, well before 900 seconds.
- Conduit lifetime cap: `min(conduit.lifetime_cap, 0.8 × platform_request_timeout)`, never below 90 seconds, then the per-session jitter of ±20%.

```yaml
server:
  hub:
    platform_request_timeout: "900s"   # the Cloud Run service timeout
```

When the Hub runs on a Cloud Run service (`K_SERVICE` is set) and `platform_request_timeout` is not set, it logs one warning at startup that names the setting. Startup continues. See [Sizing for Long-Lived Connections](/scion/hosted/ha/sizing/#cloud-run-startup-warning) for the full warning text, the request-slot model, and the recommended Cloud Run concurrency, memory, and timeout pairing.

#### Chat search (`server.hub.chat.search`)

Bounds on web chat search, so one search cannot stall the hub. Each search runs with a time limit that starts when it takes its slot and covers finding the caller's visible projects, the database query and the direct-message filters; a search that reaches it is stopped in the database and answered with `503` (code `SEARCH_TIMEOUT`), never `500`. Each user runs at most one search at a time, and a hub-wide cap applies; a search over either limit is answered at once with `429` (code `SEARCH_BUSY`, `Retry-After: 1`), never queued. On a SQLite hub, searches read through a separate read-only connection, so a slow search does not hold the connection other requests use. On a Postgres hub, searches share the main connection pool, so the hub-wide cap is lowered to a quarter of `database.max_open_conns` (at least 1). A search that takes 500 ms or more, times out or fails writes one `chat search slow` log line with its shape (duration, backend, scope, term length, result count), never the search text, a request id or any other identifier; a search the client abandons writes no line at the default log level (only a debug line). Every search that runs is counted in the histogram `hub_chat_search_duration_seconds` (attributes `backend`, `path`, `scope`, `outcome`: `ok`, `timeout`, `canceled` or `error`), and refused searches in the counter `hub_chat_search_busy_total`. Read at startup; restart required to change.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `timeout` | duration | `"3s"` | Time limit of one search; a positive Go duration. The admin settings update refuses an invalid value with `422`; at startup an invalid value is logged and the default used. Env: `SCION_SERVER_HUB_CHAT_SEARCH_TIMEOUT`. |
| `max_concurrent` | int | `2` | Searches running hub-wide at once. `0` means the default. On SQLite it is also the size of the read-only search connection pool. On Postgres, where search shares the main connection pool, the hub lowers it to a quarter of `database.max_open_conns` (at least 1; 1 with the default pool of 5) and logs one startup line with the configured and effective values. Env: `SCION_SERVER_HUB_CHAT_SEARCH_MAXCONCURRENT`. |

#### Uploads (`server.hub.uploads`)

Per-file limits for files users upload from the web UI: chat attachments (legacy attachment store), and project workspace and shared directory files (the **Files** tab and terminal drag and drop). Both are Layer-1 operational settings in the `uploads` section, applied live across replicas without a restart: you can set them through `PUT /api/v1/admin/server-config` as a Hub admin, in `settings.yaml`, or with the environment variables below. The web UI reads them from `GET /api/v1/settings/public` (`uploads`) and refuses a file over the limit before sending it. Single-request workspace and shared-directory uploads are also bounded by the 100 MiB total request body cap. All sizes are in bytes; `0` means the default.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `max_attachment_size` | int | `10485760` (10 MiB) | Per-file limit of a chat attachment stored by the Hub's attachment store. Attachments stored in the artifact service keep that service's `artifacts.max_file_bytes` limit instead. At most 100 MiB (`104857600`). Seed env: `SCION_SEED_SERVER_HUB_UPLOADS_MAXATTACHMENTSIZE`. |
| `max_workspace_file_size` | int | `52428800` (50 MiB) | Per-file limit of an upload to a project workspace or shared directory. At most 1 GiB (`1073741824`). Legacy single-request multipart uploads remain clamped to 100 MiB (`104857600`); larger files use resumable chunked uploads. Seed env: `SCION_SEED_SERVER_HUB_UPLOADS_MAXWORKSPACEFILESIZE`. |

#### Observability export (`server.hub.observability`)

Switches for the Hub's own metrics export (Cloud Monitoring) and trace export (Cloud Trace). These switches are separate from the agent `telemetry.*` settings. Both are Layer-1 settings in the `hub_observability` section. You can set them on **Admin → Operations Settings → Observability**, through `PUT /api/v1/admin/server-config` as a Hub admin, or seed them in `settings.yaml` / with the `SCION_SEED_*` environment variables below. The Hub creates its exporters once at startup, so a change applies after a restart. A save lists both keys under `pending_restart` ("applies after restart").

| Field | Type | Default | Seed environment variable | Layer | Restart | Description |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| `metrics_enabled` | bool | unset | `SCION_SEED_SERVER_HUB_OBSERVABILITY_METRICSENABLED` | 1 (`hub_observability`) | required | `true`: the Hub exports its metrics. `false`: it does not. Unset: metrics export runs when `server.hub.gcp_project_id` is set, as before this switch existed. |
| `tracing_enabled` | bool | unset | `SCION_SEED_SERVER_HUB_OBSERVABILITY_TRACINGENABLED` | 1 (`hub_observability`) | required | `true`: the Hub exports traces. `false`: it does not. Unset: trace export runs when `SCION_TRACING_ENABLED` and `server.hub.gcp_project_id` are both set, as before this switch existed. |

**Precedence.** The general rule for Layer-1 keys applies (see [Precedence](#precedence)). A database row an admin has saved (`managed`) wins over `settings.yaml` and `SCION_SEED_*`, which only seed absent or `seeded` rows.

**Export project.** When a switch is `true`, the exporter sends data to `server.hub.gcp_project_id` if the operator set it (environment, else the server settings file: `settings.yaml`, or a legacy `server.yaml` when `settings.yaml` has no `server` key). Otherwise it uses the project of the GCP metadata server, the same fallback service account minting uses; off GCP the metadata server is not queried. If no project resolves, the Hub logs a warning that names `SCION_SERVER_HUB_GCPPROJECTID` and starts without that exporter. Startup never fails for this. An unset switch keeps the earlier rule, which only considers an operator-set project ID. The export project, endpoint and credentials cannot be edited in the admin UI. The page shows the export project and its source (`env`, `file` or `metadata`) read-only, together with each exporter's state at startup and the reason for it.

#### Which GCP project the Hub uses

The Hub reads every one of these sources once, at startup. A change applies after a restart.

| Use | Project, first match wins |
| :--- | :--- |
| Hub metrics export (Cloud Monitoring) and trace export (Cloud Trace) | 1. `server.hub.gcp_project_id`: `SCION_SERVER_HUB_GCPPROJECTID`, else the server settings file (see below). 2. The project of the GCP metadata server (on GCE, GKE or Cloud Run only). The page shows the source as `env`, `file` or `metadata`. |
| Metrics dashboard (the Hub queries Cloud Monitoring for agent usage) | 1. `telemetry.cloud.gcp_project_id` from the `telemetry` operational settings (or seeded via `settings.yaml` / `SCION_SEED_TELEMETRY_CLOUD_GCPPROJECTID`). 2. The `project_id` of the `scion-telemetry-gcp-credentials` Hub secret. 3. `server.hub.gcp_project_id` as configured above. The metadata server is not asked on this path. |
| Service account minting and the Policy Troubleshooter quota project | 1. `server.hub.gcp_project_id` as configured above. 2. The project of the GCP metadata server. |

**Server settings file.** The Hub reads its server settings from one file, not key by key: when `settings.yaml` has a `server` key, that block is used as a whole and a legacy `server.yaml` is ignored (the Hub logs a deprecation warning when both exist). So a `server.yaml` `hub.gcpProjectId` is not read when `settings.yaml` has a `server` block, even one without `gcp_project_id`; move it to `server.hub.gcp_project_id`. Only when `settings.yaml` has no `server` key is `server.yaml` read, and then its `hub.gcpProjectId` applies.

`server.hub.gcp_project_id` is settable only in the settings file or the environment: the server-config API refuses it in every mode.

**Upgrade note:** earlier releases ignored `server.hub.gcp_project_id` in `settings.yaml`. A Hub whose `settings.yaml` already sets it now uses that value at the next start: Hub metrics export turns on while `server.hub.observability.metrics_enabled` is unset, metrics and traces go to that project, and service account minting and the Policy Troubleshooter use it instead of the metadata server project. `SCION_SERVER_HUB_GCPPROJECTID` still wins. Remove the key, or set it to the project you want, before upgrading. A legacy `server.yaml` `hub.gcpProjectId` behaves as before: it applies only when `settings.yaml` has no `server` key.

**Startup log.** The Hub logs one line for each exporter. The line says whether the exporter is on or off and why, and names the export project when it is on. For example:

```text
Hub trace export: off (server.hub.observability.tracing_enabled unset; off because SCION_TRACING_ENABLED is not set)
Hub metrics export: on (project: my-project (source: metadata); server.hub.observability.metrics_enabled=true)
WARNING: Hub metrics export: off (server.hub.observability.metrics_enabled=true but no export project resolved (...); starting without the exporter. Set SCION_SERVER_HUB_GCPPROJECTID or run on Google Cloud)
```

Metrics are exported every 60 seconds and every trace is sampled. Neither can be configured.

#### Running a credential-free local or test Hub

By default, **workstation Hubs** (`server.mode: workstation` / `scion server start` without `--hosted`) and **test-class Hubs** (`server.hub.class: test`) do **not** probe ambient GCP Application Default Credentials (`GOOGLE_APPLICATION_CREDENTIALS`, `gcloud auth application-default login`, or the GCE metadata server) at startup for GCP agent identity features (agent token generation, service-account minting, and Policy Troubleshooter `actAs` checks).

| Hub mode / class | `server.hub.gcp_ambient_identity` unset | `true` | `false` |
| :--- | :--- | :--- | :--- |
| Workstation (`!hosted`) | Off (no ADC or metadata probes) | On (explicit opt-in) | Off |
| Hosted test-class (`server.hub.class: test`) | Off (no ADC or metadata probes) | On (explicit opt-in) | Off |
| Hosted (non-test) | On (logs a prominent startup warning when ambient credentials are found and used) | On (no auto-detect warning) | Off (no ADC or metadata probes) |

To run a completely credential-free local or test Hub — even on a developer laptop or CI runner that has `gcloud` ADC or a VM service account in its environment:

1. **Ambient GCP identity (off by default on workstation and test-class Hubs):** leave `server.hub.gcp_ambient_identity` unset, or set it explicitly to `false` in `settings.yaml` (or `SCION_SERVER_HUB_GCPAMBIENTIDENTITY=false`) on any hosted Hub:

   ```yaml
   schema_version: "1"
   server:
     hub:
       gcp_ambient_identity: false
   ```

2. **Storage and secrets:** keep the default local backends (`server.storage.provider: local`, `server.secrets.backend: local`) so the Hub does not contact Cloud Storage or Secret Manager.
3. **Observability export:** leave `server.hub.observability.metrics_enabled` and `tracing_enabled` unset (and do not set `server.hub.gcp_project_id` or `SCION_TRACING_ENABLED`) so no Cloud Monitoring or Cloud Trace exporters start.
4. **Host harness logins (workstation only, optional):** if you also want agents on a workstation Hub to ignore harness login files in your home directory, set `use_host_credentials: false` (see [Host credential files on a workstation](/scion/local/agent-credentials/#host-credential-files-on-a-workstation)).

To opt in to ambient GCP identity on a workstation or test-class Hub — or to confirm explicit intent and silence the auto-detection startup warning on a hosted Hub — set `server.hub.gcp_ambient_identity: true` in `settings.yaml` or `SCION_SERVER_HUB_GCPAMBIENTIDENTITY=true` in the environment. Because this setting controls whether the Hub adopts host credentials at startup, it is Layer-0 and never writable through `PUT /api/v1/admin/server-config`.

#### Asynchronous agent create

A synchronous Hub agent create holds the create request open while the Runtime Broker provisions the workspace and starts the agent. Each dispatch to the broker is bounded by the Hub's fixed 180-second request timeout. The Hub extends that request's write deadline to cover it, and `scion start` and `scion create` wait up to 4 minutes for the answer, so the synchronous path is still not suited to agents that take longer than that to start.

Asynchronous create is always on. For eligible creates that opt in, the Hub answers as soon as the broker accepts the create. The agent is returned in a pre-running phase with an active launch, and the broker finishes the start in the background:

- **Opt-in per request.** A create is asynchronous when the request opts in (`acceptAsyncLaunch`). Provision-only creates and reprovisioning are always synchronous. `scion start` and `scion resume` opt in on every Hub create and then poll the agent until it is `running`, `error`, or `stopped`. By default they wait for the Hub's remaining launch budget plus 30 seconds (5 minutes when the Hub does not report a budget); `--wait-timeout` overrides this and `--no-wait` returns once the Hub has accepted. See [`scion start`](/scion/reference/cli/#scion-start-or-run). The web UI's create form also opts in: the agent page shows the current launch step while the agent provisions, and if the create does not complete, its failure code and reason with **Delete** and **Create again**. Scheduled agent creates opt in server-side. The Discord integration's `/scion thread` opts in unless its `async_create` setting is `false`; it reports each launch step in the thread and binds the thread once the agent is running. Requests that do not opt in are synchronous.
- **The wait is not the launch.** If the CLI stops waiting (the wait budget runs out, or Ctrl-C), the launch continues on the Hub and broker, and the agent still comes up. Run `scion start <agent>` again to resume waiting.
- **Bounded by `launch_timeout`.** A launch that has not reached a terminal Hub state by its deadline is ended: the broker stops it shortly before the deadline, and the Hub sets the agent to `error` with launch error `launch_timeout` shortly after. Starting such an agent is refused with `agent_create_incomplete`; delete it and create it again.
- **Broker did not take the launch.** If the broker refuses the create, cannot be reached, or acknowledges a different launch, the Hub ends the launch with launch error `dispatch_failed` ("the runtime broker did not accept the launch"), so `scion start` and other clients following the launch stop waiting and report the failure. A create usually removes the agent in that case. An agent kept after a failed env submission or workspace finalize stays in `provisioning`. When the send fails in a way that shows nothing started on the broker (for example the connection to the Runtime Broker failed before any request was sent, or the broker refused the request with a 4xx status), the Hub releases the start claim at once so you can submit the env again right away; when the failure does not prove nothing started (for example a 5xx gateway error or a mismatched launch acknowledgement), submit the env again once the Hub has released the unconfirmed claim after `start_create_unconfirmed_hold` (16 minutes by default). If such an agent later stops or fails, starting it is refused with `agent_create_incomplete`; delete it and create it again.
- **Starts during a launch.** While a launch is in progress and before its deadline, a start or restart of that agent returns the launching agent with HTTP 200 instead of starting it again (a restart adds the warning `agent is launching; restart not performed`), and `scion start` keeps waiting. Restore, reincarnate, and wake are refused with `agent_launching`.

**Requirements.** The Hub, the Runtime Broker, and the CLI must all run a version that includes asynchronous create. A broker that reports no async launch support, or that answers the create synchronously, gets the synchronous create, so mixing versions is safe but slow starts on an older broker keep the synchronous limits. A broker runtime that cannot serve an asynchronous launch (currently `substrate`) also falls back to the synchronous create.

**Broker restarts during a launch.** The Runtime Broker keeps each asynchronous launch it has accepted in a launch journal on disk, so a launch is not left waiting for the Hub's `broker_lost` or `launch_timeout` when the broker stops or crashes:

- **Graceful stop (SIGTERM).** The broker first refuses new creates, starts and restarts with HTTP 503, error code `broker_draining` and `Retry-After: 5`. It stops each launch in progress and reports it failed with launch error `broker_restarted` ("the runtime broker shut down during the launch"). When the Hub confirms, the broker removes what the launch created. It waits up to 10 seconds for this, out of its shutdown budget (30 seconds, or its share of `shutdown_grace` when that is set). A report that is not delivered in that time stays in the journal for the next start. The Hub treats `broker_draining` as a start the broker did not act on: it releases the agent's start claim at once, so a retry after the drain is not blocked, and the start and restart actions (`POST /api/v1/agents/{id}/start` and `/restart`) answer with a retryable HTTP 503, error code `broker_draining`, and the broker's `Retry-After`. Stops, deletes and launch reports are still served while the broker drains. When the Hub and the broker run in one server process (for example the workstation server, or a combined Hub and broker deployment), the drain runs while the in-process Hub still accepts the brokers' launch reports: the Hub refuses new user requests once the shutdown begins, but keeps its listener open until every Runtime Broker instance in the process has stopped, and only then begins its own HTTP drain. A report that is not delivered in time stays in the journal and is sent when the server starts again.
- **Crash or kill.** When the broker starts again with the same state directory, it reports each unfinished launch failed with `broker_restarted` ("the runtime broker restarted during the launch"). The report goes out under the old broker process's identity. When the Hub confirms, the broker removes the launch's runtime resources (pods, secrets, containers). It also removes the agent's files if the launch was a create and still owns them. A launch whose success was decided but not yet delivered is reported as succeeded, and nothing is removed. If the Hub gives no definitive answer in time (from a running Runtime Broker or from recovery), the Runtime Broker keeps the journal entry, as `terminal_pending`, and the launch marker, so the next Runtime Broker start resends the report; after 5 unanswered attempts or 24 hours since the first, recovery logs a warning and removes the record with no cleanup, leaving the rest to `scion delete`.
- **Failed cleanup.** If removing what a launch created fails, the journal keeps the launch as `cleanup_pending`, and the next start of the Runtime Broker retries the cleanup it recorded (only the launch's own resources, when that was the scope). After 5 failed attempts, or 24 hours after the first failure, the Runtime Broker logs it, drops the record, and leaves the rest to `scion delete`.
- **What the journal holds.** It lives under `<state-dir>/launches/`, where the state directory is `<server.broker.state_dir>/<broker-id>` (by default `~/.scion/runtime-broker-state/<broker-id>`). Directories are mode 0700 and files 0600. Entries hold only identifiers: launch, agent, run and project IDs, the agent name and project path, the runtime name, the latest step and the created resource handles. They never hold environment variables, secrets, tokens or the request.
- **Local filesystem only.** Each broker process locks its own journal with `flock`. Broker replicas that share one broker ID must each use a local filesystem or a distinct state directory, because `flock` is not reliable on NFS or other shared filesystems.
- **Ephemeral homes.** Crash recovery needs the state directory to survive the restart. The Hub chart keeps the broker home on an `emptyDir` by design: a container restart in the same pod keeps it, but a new pod does not. A graceful stop still reports in-flight launches. After a crash that ends in a new pod, or a reschedule that does not stop the pod gracefully, nothing reports those launches: the Hub ends each one as `broker_lost` once the broker has sent no report for 8 times `launch_keepalive_seconds` (120 seconds by default), or as `launch_timeout` if the launch deadline comes first. Runtime resources the launch had already created (pods, secrets) are not removed then; `scion delete` removes them with the agent. To recover such launches instead, choose a persistent state directory (next item).
- **Choosing a persistent state directory.** To recover launches after a crash or a new pod, set `server.broker.state_dir` (or `SCION_SERVER_RUNTIMEBROKER_STATEDIR`) to a directory that survives the restart: on Kubernetes, a volume of your choice mounted into the broker container, for example a `PersistentVolumeClaim` per replica. The chart does not add one; that is an operator decision. The directory must be on a local filesystem, not NFS or another shared filesystem (see above), and each replica that shares a broker ID needs its own. Keep the path the same across restarts. Changing it starts the broker with an empty state directory: launches journalled under the old path are not recovered, and `scion runtime-broker deregister --purge-local` removes the directory under the current setting only. It reads `server.broker.state_dir` from the global settings and environment of the shell that runs it, so run it where the broker's setting applies (on Kubernetes, inside the broker container). If it cannot resolve the setting, it removes nothing and exits non-zero.
- **Grace period.** The Hub chart sets `terminationGracePeriodSeconds: 45` on its combined Hub and broker pod (`hub.terminationGracePeriodSeconds`), so the drain and the rest of the shutdown fit before the pod is killed. For broker pods you deploy another way, set 45 yourself: the Kubernetes default of 30 seconds leaves little margin.

**Slow pod starts.** On clusters with slow node provisioning, for example GKE Autopilot cold starts where a new node is added and the agent image takes several minutes to pull, raise `launch_timeout` so the launch is not ended first:

```yaml
server:
  hub:
    launch_timeout: "15m"
```

`launch_timeout` and `launch_keepalive_seconds` are read only at Hub startup; restart the Hub after changing them. They cannot be set through the admin server-config API (see [Layer 0](#layer-0--bootstrap-file--env-only)).

**Retired setting.** The `server.hub.async_agent_launch` setting (env `SCION_SERVER_HUB_ASYNCAGENTLAUNCH`) has been retired and is ignored. A Hub that still has it set logs this warning at startup: "server.hub.async_agent_launch is retired and ignored; asynchronous agent launch is always on". Remove it. An admin server-config save (`PUT /api/v1/admin/server-config`) that still carries the key is refused with 422 and the same message.

**Brokers on a Cloud Run service.** An asynchronous launch keeps running in the Runtime Broker after the create response. A broker hosted on a Cloud Run service therefore needs CPU allocated outside requests: deploy the service with `--no-cpu-throttling`, and keep its minimum instances above zero.

- **Symptoms.** If the service allocates CPU only during requests (the Cloud Run default), the launch stalls after the create response. The broker stops reporting, so the Hub ends the launch and sets the agent to `error` with launch error `broker_lost` (or `launch_timeout`). With minimum instances at zero, idle scale-in can also end a broker mid-launch, with the same result.
- **Startup warning.** The server cannot see the service's CPU setting. When the Runtime Broker is enabled and the process runs on a Cloud Run service (`K_SERVICE` set, `CLOUD_RUN_INSTANCE` unset), it logs this warning once at startup: "If this Cloud Run service allocates CPU only during requests, async agent launches will stall after the create response and be reaped. Deploy with --no-cpu-throttling and set SCION_CLOUDRUN_CPU_ALWAYS_ALLOCATED=true to silence this."
- **Silencing it.** Set the environment variable `SCION_CLOUDRUN_CPU_ALWAYS_ALLOCATED=true` on a service deployed with `--no-cpu-throttling`. It is an assertion, not a check: remove it if you redeploy with CPU throttling. The Cloud Run deploy script (`scripts/cloudrun/deploy.sh`) sets both.

**Brokers using the `cloudrun-sandbox` runtime.** On the single-node [Cloud Run Instance tier](/scion/hosted/single-node/hub-setup-cloudrun/), the Runtime Broker runs on the Cloud Run Instance and starts each agent as a Cloud Run Sandbox. Eligible creates that opt in are asynchronous:

- **Launch timeout.** Set `launch_timeout` to at least `"60s"`. A sandbox start may not finish within a shorter budget, and the launch is then ended with `launch_timeout`.
- **CPU after the create response (not verified).** Async on this runtime assumes the Cloud Run Instance keeps CPU allocated while the broker finishes the launch in the background after the create response. This has not been verified on a live Instance. If the Instance does not keep CPU allocated, launches stall after the create response and the Hub ends them with `broker_lost` or `launch_timeout`. The startup warning above covers Cloud Run services only and is not logged on an Instance.

**Runtime Brokers using the `cloudrun` runtime.** The `cloudrun` runtime starts each agent as a Cloud Run Instance. Each Instance declares container port 18381, where `sciontool init` opens a startup listener, and its startup probe checks that port (every 10 seconds, up to 24 failures) instead of the platform default port 8080. Eligible creates that opt in are asynchronous, as on other runtimes. If a launch fails or is ended, the Runtime Broker deletes the Instance the launch created, including one whose create request was cut off but which the platform created anyway.

- **Restarts.** The runtime does not set a restart policy on the Instance, so the platform's default restart behavior applies: an agent that exits with code 0 may not be restarted. Restart it with `scion resume`.
- **Launch timeout.** Set `launch_timeout` to at least `"120s"`; the default (`"5m"`) is above this. The figure comes from measurements on the live Instances API: an Instance whose image was already cached was ready about 8 seconds after the create was accepted (worst of the cached runs), and the single start measured with an image not yet pulled took about 46 seconds. The broker waits for the create to finish and stops the launch 20 seconds before its deadline, so an uncached start needs a deadline of about 66 seconds. Allowing about 54 seconds more, close to double, for the work the broker does before the create and for larger images and slower pulls than the single uncached start measured, gives 120 seconds. Raise it further for large agent images.
- **Resources.** The agent's resolved `resources` set the Instance container's CPU and memory limits. Cloud Run has limits only, so each takes `limits`, or `requests` when no limit is set; with neither, the platform default applies (2 vCPU, 2048Mi (2Gi)). Unless `runtime.enforce_resource_defaults` is false, `limits.cpu` always has a value, because the built-in default `limits.cpu: "2"` applies here as on other runtimes, so `requests.cpu` takes effect only when it is above 2 (it then raises the limit to match); with the defaults off, `requests.cpu` applies when `limits.cpu` is unset. CPU must be 1, 2, 4, 6 or 8 vCPU, memory 512Mi to 32Gi in whole `Mi` or `M`, and memory must fall in the range the vCPU count allows (1 vCPU up to 4Gi; 2 up to 8Gi; 4 from 2Gi to 16Gi; 6 from 4Gi to 24Gi; 8 from 4Gi to 32Gi). A resource left unset is checked at its platform default, so `limits.cpu: "6"` also needs `limits.memory` of at least `4Gi`. Values outside these limits fail before anything is provisioned, with a message naming the field, the quoted value and the platform rule: a synchronous create, start or restart answers HTTP 400 (`validation_error`), and an asynchronous launch ends with launch error `container_config`. Errors name the CPU limit as the resolved `resources.limits.cpu`, which the built-in default or a larger `requests.cpu` may have set. Cloud Run Instances keep CPU allocated for their whole lifetime; the runtime does not set the request-based `cpu_idle` option. `resources.disk` is not applied; the Runtime Broker logs the effective CPU and memory, and any unapplied disk, when it creates the Instance.
- **Clone-per-agent.** A clone-per-agent agent gets its own workspace on the NFS share, `<subpath_root>/<project-id>/agents/<agent>/workspace`, next to its home, and the Instance mounts it at `/workspace`. The project's shared workspace is neither cloned nor mounted for it. `sciontool init` clones the repository into the empty workspace inside the container on the agent's first start; a later start, resume or restart finds it populated and keeps the agent's work (it only refreshes the git credential helper). Deleting the agent removes its workspace. An agent created before this layout keeps working in the project's shared checkout, in shared-plain mode, until it is recreated. The workspace is on the share, but everything else the agent writes, to the container's root filesystem or `/tmp`, is held in memory and counts against the Instance's memory limit. Empty-per-agent is still not supported on this runtime. Moving a clone-per-agent agent to another Runtime Broker with its workspace (an `export` move) is refused on every runtime other than Kubernetes, by the `workspace_on_export` move check.
- **Project shared directories.** Each project shared directory is mounted into the Instance as an inline NFS volume from `<subpath_root>/<project-id>/shared-dirs/<name>` on the workspace share, at `/scion-volumes/<name>` (or `<workspace>/.scion-volumes/<name>` when `in_workspace` is set, honoring `read_only`). The Runtime Broker must have the share mounted under `nfs.mount_root` so it can create and harden each shared-directory leaf before the Instance starts; starts with shared directories on a non-NFS backend, on the deprecated split `server.shared_dir_storage` export, or without a broker mount of the share fail closed before any Instance is created. After upgrading to a version with shared-directory mounts, an existing Instance on NFS project storage whose project has shared directories is recreated once on its next start because its volume specification changes; its NFS-backed workspace and home survive the recreation.

#### Asynchronous agent start

Asynchronous start, resume and restart of an existing agent is always on. The Hub answers a start that opted in as soon as the Runtime Broker accepts it, as it does for an asynchronous create. The answer shows the agent in phase `starting` with an active `launch` (kind `start`, or `restart` for a restart). The broker then reports the outcome, and the agent moves to `running`, or to its failure phase with `launch.error` set.

- **Who opts in.** The `scion start` and `scion resume` commands ask for it, so they are asynchronous wherever the Runtime Broker supports it, and they wait for the launch to finish. Lifecycle API callers opt in with the body `{"acceptAsyncLaunch":true}` on `POST /api/v1/agents/{id}/start` or `/restart`. Messages that wake an agent (`--wake`), `scion reincarnate` and starts the Hub schedules itself stay synchronous.
- **Which starts.** A start of an agent at rest (`stopped`, `suspended`, `halted` or `error`, including an `error` agent that remembers an earlier phase; see resume memory below), and the start leg of a restart. The restart's stop leg stays synchronous. The first start of a `created` or `provisioning` agent stays synchronous, and so does a start of an agent that is already running. The Runtime Broker must support it too (it advertises `asyncStart`). An older broker answers synchronously, and the start then completes as before. `launch_timeout` must be more than 20 seconds.
- **Every Hub node must run a version that supports it.** Each such node advertises `async_start_v1` in its hub-instance registry row (the one the health summary lists). The Hub checks this before every asynchronous start: while any live Hub instance lacks `async_start_v1`, starts stay synchronous, so a rolling upgrade from a version that writes the hub-instance registry stays synchronous until the last node is upgraded. The check sees only nodes that write the registry. A node on a version from before the hub-instance registry writes no row and is not counted. In the health summary's **Hub instances** table such a node does not appear, and when it is the node serving the page, the table is hidden; if no node writes the registry (every node is on such a version), the table is hidden whichever node serves the page. The Hub logs `async start disabled: hub instance <label> (version <version>) lacks async_start_v1`, once per change of the answer or its reason. Each Hub re-reads the registry in the background every 15 seconds, so the answer stays current however rarely starts arrive, and a start never waits for the read. A freshly started Hub process runs starts synchronously until its first read, within about 15 seconds. If registry reads fail, or none has succeeded for a minute, starts run synchronously, and the Hub logs a failed read at most once every 5 minutes. A node whose registry row has not been written for 45 seconds (stale) or that stopped cleanly is not counted, so a node whose registry writes fail stops blocking after 45 seconds.
- **Failure phase.** A failed asynchronous restart ends `stopped`. A failed start from `stopped` or `error` returns to that phase. A failed start from `suspended` or `halted` ends `error` with resume memory (below), so a client that waits for a phase still sees the failure. A failed asynchronous restart never revokes the agent's credential.
- **Resume memory.** When an asynchronous start from `suspended` or `halted` fails, the agent shows `error` and remembers the phase it started from (`launch.resumePhase` in the API). A later `scion resume`, the web Start button, or a message with `--wake` then behaves as it would have for that phase; a plain `scion start` is refused with `409 agent_exists_resumable`. Any later phase other than `starting` or `error` clears this memory.
- **Runtime Broker side.** A Runtime Broker that can run a start in the background reports `asyncStart` in its capabilities (registration, heartbeat and `/api/v1/info`). The Hub's start must carry the launch fields and the agent's Hub ID; otherwise, or on a runtime that cannot launch in the background (currently `substrate`), the broker starts the agent synchronously as before. The broker keeps a background start in the launch journal like a create (a failed launch report also records the launch step it failed at), and a stop, delete or newer start of the agent ends it (if one arrives during admission or before handoff, the start answers `409 start_cancelled`). A failed or abandoned start removes the pods, secrets or containers it created but never the agent's files; this holds for a restart too, which the broker records as a start. The Runtime Broker also includes the Hub-minted `runId` on its launch reports: if a launch fails on the Runtime Broker after the agent was already observed `running` (`running_observed`), the Hub still applies the failed launch report (moving the agent to `error` or its start-kind failure phase, recording `launch.error` and `launch.step`, settling the start claim, releasing quota, and answering `applied` so the Runtime Broker cleans up) when `runId` matches the agent's current run, the agent is in `running` or `error` with no live activity, no other start, delete or reincarnation claim holds it, and the error code is not `broker_restarted`.

#### Agent lifecycle events

Agent lifecycle events are the `hub.lifecycle_events` [experiment](/scion/reference/experiments/), off by default. With it on, every authoritative agent transition (create, launch, start, task completion via `activity_changed`, stop, halt, delete, restore, and configuration and label changes) records one versioned `agent.lifecycle` event in the same database transaction that commits it. The Hub then delivers the event to the Cloud Logging log `scion-analytics`. An admin turns it on or off in **Admin → Operations Settings → Experiments**; no restart is needed.

- **Requirements.** Events are recorded only when the Hub ID is pinned (`server.hub.hub_id`, or a single-process SQLite hub's persisted ID file) and the server's Cloud Logging is enabled (`SCION_CLOUD_LOGGING` or the telemetry setting). A workstation server bound only to loopback, on SQLite with dev auth, writes the events to stdout instead. Otherwise the Hub records nothing and reports why.
- **Enable it on every replica together.** A replica with the experiment off records nothing. The next recorded event for an affected agent is then preceded by an explicit gap marker (`resynced`), so the loss stays visible. Replicas running an older release drop `activity_changed` events while versions are mixed (their drainer rejects unknown transitions as `invalid_payload`), so upgrade all replicas together.
- **Turning it off** stops new events. Events already recorded are still delivered; turning it off discards nothing pending.
- **Diagnostics** are Hub metrics plus a server-log line on every change: `lifecycle_observer_state` (`enabled`, `disabled_experiment_off`, `disabled_unpinned_hub_id`, `disabled_no_sink`), `lifecycle_sink_kind` (`cloud_logging`, `stdout`, `none`), `lifecycle_drainer_state`, and the delivery and loss counters (`lifecycle_outbox_dropped`, `lifecycle_resyncs`, `lifecycle_build_failures`, `lifecycle_ambiguous_transitions`, `lifecycle_unconfirmed_starts`, `lifecycle_attribution_stale`).
- **Bounded retention.** Undelivered events wait in a database outbox for up to 72 hours or 100,000 rows. Anything trimmed is counted and logged with its event IDs.
- **Run attribution.** Each event names the launch it belongs to (`launch_id`) only when the Hub can prove the pairing of that run with the agent's generation. The Hub keeps that state in the lifecycle cursor (a schema migration adds its columns; it is additive, with no backfill). The counter `lifecycle_attribution_stale` (exported as `lifecycle_attribution_stale_total`) records cursors whose attribution could not be trusted and was reset to unattributed.
  - **Absent `launch_id`.** On a lifecycle event, an absent `launch_id` means the run attribution is unknown or unverified: the producer could not prove which launch the transition belongs to. It does NOT mean zero usage, that no run existed, or a launch-to-generation mapping, and it does not open or close a matched usage interval. Consumers must not join usage to such an event by launch, must not pair launch-less events by adjacency, and must not infer a launch from neighbouring events. On a closure without `launch_id`, `incarnation_id` and `segment_metadata_revision` describe an unattributed segment; they also must not be used to infer the launch. The transition itself is real and counts in coverage accounting. Usage that cannot be attributed stays in totals and in coverage accounting as unmatched; it is never treated as zero and never dropped.
  - **Closures after a started.** A closing event without `launch_id` can follow an earlier `started` that named a run. The producer then could not prove the pairing at close time, for example after a run-mismatch delete. This does not retract the earlier event, and it is not zero usage. Do not infer the run from the earlier event or from `incarnation_id` and `segment_metadata_revision`. The matched interval is simply not available.
  - **Malformed segments.** A segment whose stored identity is malformed (only reachable through corruption or an unsupported writer) is discarded without a closing event. The stream marks the loss with one `resynced` event (`cause=unobserved_change`, `gap=true`, no `launch_id`), and the `lifecycle_attribution_stale_total` diagnostic and a log line record it too. That `resynced` signals incomplete transition history. It is not a replacement terminal, a proven run mapping, a matched interval or evidence of zero usage.
  - **Unknown history.** Agents that existed before attribution tracking was enabled, whose tracking state was lost, or that went through many delete-and-restore cycles keep an "unknown history" mode. For them, a failed start that reverts to the previous run leaves the following events without `launch_id` until the next qualifying fresh mint observed by the hub, which restores normal attribution for the newly minted run. A successful start alone is not that trigger, and it is not evidence that observation was continuous. Do not delete agents to clear this mode.
  - **Continuity.** Run attribution in lifecycle events assumes the lifecycle observer ran continuously, on compatible hub builds, since a known baseline. After the observer was off, after a downgrade, or with mixed hub versions writing agents, attribution for the affected agents is not guaranteed for that period: changes that returned to the same run while unobserved cannot be detected. Treat such periods as unverified. A `resynced` event with cause `no_cursor` marks an agent whose earlier history the Hub never observed; its existing run stays unattributed until the next qualifying fresh mint.

#### Request performance tracing

`perf_trace: true` (env `SCION_SERVER_HUB_PERFTRACE=true`) records where Hub API requests and SSE connections spend their time, and how many authorization store reads and decision-audit records each request causes. It is for diagnosing slow agent lists, mainly on a test or staging Hub. On a production Hub, turn it on only for a short diagnosis window: the log volume grows by one line per request. It is off by default. For a how-to (reading the log lines, running the `perf/bench` harness, and using the counts as regression budgets), see [Hub Performance Tracing and Benchmarks](/scion/contributing/perf-tracing/).

```yaml
server:
  hub:
    perf_trace: true
```

**Observe only.** Tracing never changes an authorization decision, a decision-audit record (content, count or delivery; records are delivered asynchronously and can be lost, see [Log delivery guarantees](#log-delivery-guarantees)), a response body, filtering, sorting, redaction or lineage. The only change a client can see is the extra response headers described below, and only an unscoped local platform admin who asks for them can see it.

**What it records.** Each Hub API request writes one `perf_trace` log line (subsystem `hub.perf-trace`); an SSE connection writes one at connect and one at close (`sse_stage`). A line holds:

- `endpoint`: a fixed endpoint class, for example `agents.global.legacy`, `agents.global.sorted`, `agents.project.legacy`, `agents.project.sorted`, `agents.project.sorted_agent`, `sse.events`, or `other`.
- `phase_<name>_us` and `phase_<name>_n`: time (microseconds) and count per phase. Phases are `list_scope_authz` (list-level authorization before rows are read), `list_db_read` (agent row and member reads; database time only), `list_read_authz` (per-row read decisions), `enrich`, `capabilities` (per-item capabilities and the env-view decision), `messageability`, `scope_capabilities`, `serialize` (encoding and writing the body), and for SSE `sse_expand`, `sse_authorize` and `sse_write`.
- `store_<method>_n` and `store_<method>_us`, `authz_store_calls`, `authz_store_us`: reads the authorization service makes to prepare its inputs (groups, role bindings, role definitions, access constraints, delegation edges, and user, agent, project and membership rows), counted after request-local reuse.
- `audit_records`, `audit_allow`, `audit_deny`, `audit_other`, `audit_emit_us`: decision records counted in memory. With the default sampling setting, each authorization decision emits one record, so `audit_records` is the request's decision count. `audit_emit_us` measures the emitter call. This path performs no database write.
- `db_wait_count`, `db_wait_us`, `db_in_use`, `db_open`: connection-pool waits during the request and pool use when the line is written (the end of the request), when the database driver reports them. In the response headers they are taken when the response starts. The pool is shared, so waits include concurrent requests.
- `elapsed_us`, `method`, `request_id` (for correlation only), and for SSE `sse_events`.

**Counted scope.** The store counts cover the authorization service's request-path reads of the methods above. Relationship progeny lookups and reads inside a store transaction are not counted, and work handed to a detached background context after the request ends records into a trace that is no longer logged. `capabilities` also includes the rare re-list read decision for a sorted-list row whose authorization inputs changed between reads.

**Response headers.** Only an unscoped local platform admin (a local user with the admin role, not using a scoped access token, not federated) who sends `X-Scion-Perf-Trace: 1` also gets `X-Scion-Perf-Endpoint`, `X-Scion-Perf-Phases`, `X-Scion-Perf-Phase-Counts`, `X-Scion-Perf-Store-Calls`, `X-Scion-Perf-Store-Us`, `X-Scion-Perf-Decisions` and, when available, `X-Scion-Perf-DB`. Values are `name=integer` pairs; durations are microseconds. The headers are set when the response starts, so they omit `serialize`. No other caller gets them: not unauthenticated endpoints, agents, brokers, scoped tokens, federated identities or non-admin users. Their requests are still traced and logged. The `perf/bench` API benchmark records the headers with `--want-perf-trace`, and for its non-admin caller joins the hub's `perf_trace` log lines by request ID with `--hub-perf-log`. Counts (store calls, decisions, phase counts) do not depend on machine speed, so they suit CI budgets; durations do not.

**What the counts reveal.** The counts are not just timing. A deny count is the number of candidate rows hidden from the caller (on a filtered list, whether one specific agent exists). Store-call counts hint at owner, delegator and group structure behind the rows. DB pool figures describe process-wide load. That is why the headers go only to unscoped local platform admins, and why the log line belongs with other operator logs.

**Cardinality and privacy.** Phase names, store methods, endpoint classes and audit outcomes are fixed sets. No path, query, ID, name, email, token, secret or configuration value is logged or used as a label.

**Overhead.** With tracing off, no middleware or decorator is installed, and each recording point in the list handlers is one context lookup that finds nothing. With tracing on, each recorded phase or store read adds two clock reads and an uncontended lock, plus a few hundred bytes and one log line per request.

### Relay Settings (`server.relay`)

Settings of a separate relay process, `scion server --role relay` (external relay mode, `server.hub.conduit.relay_mode: external`). Settings the relay shares with the hub's relay, such as `internal_listen`, `peer_auth`, `peer_secret` and `lifetime_cap`, stay under [`server.hub.conduit`](#conduit-serverhubconduit). All of them are Layer 0 (bootstrap) and read at startup, so a change needs a restart.

A separate relay requires targets (agents and Runtime Brokers) on version X or later. Until then, and until its other production gates are met, the separate relay runs on development and test hubs only.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `hub_internal_url` | string | | Base URL (`http(s)://host:port`) of the hub internal API the relay calls for admission, RPCs and re-checks. Any hub replica serves it, so it may be a load-balanced internal address; it must be reachable only inside the cluster or VPC. It must be `https://` unless its host is loopback (a loopback IP literal: 127.0.0.0/8 or `::1`, not `localhost`; see **TLS on the internal hop** in the conduit settings above). Layer 0; restart required. Env: `SCION_SERVER_RELAY_HUBINTERNALURL` (or `SCION_SERVER_RELAY_HUB_INTERNAL_URL`). |
| `public_url` | string | | The relay's own public URL, recorded as its `relay_instances.public_endpoint`. A user authenticated by Google IAP is admitted through a relay only with the hub's own IAP configuration (`auth.proxy.iap` with its audience, Google's issuer and key endpoint), so clients must reach the hub's IAP backend; trusted-proxy identity headers are never accepted from a relay. Layer 0; restart required. Env: `SCION_SERVER_RELAY_PUBLICURL` (or `SCION_SERVER_RELAY_PUBLIC_URL`). |
| `singleton` | bool | `false` | Experimental. Asserts a non-HA singleton relay. Required on Cloud Run (`K_SERVICE` set), where the relay refuses to start without it; set it together with `max_instances=1`, `min_instances=1` and `cpu_idle=false`. Allowed elsewhere, where it labels the relay non-HA. The relay lists the feature `singleton` in its `relay_instances` row, retries its startup self-check for up to 60s, and reports other live relays sharing its internal endpoint in the gauge `scion.relay.singleton_endpoint_peers`. Upgrade the hubs, which migrate the database, before the relays. Layer 0; restart required. Env: `SCION_SERVER_RELAY_SINGLETON`. |

**Relay database access.** A relay reads its own configuration file, never the hub's, and connects with the `database.url` in it. Give the relay a relay-scoped, least-privilege database role with exactly these rights: read and write on `relay_instances` and `conduit_sessions`; read, insert and update on `conduit_principal_epochs` (no delete); and read on the hub settings table, of which it reads only the `experiments` row to follow `hub.conduit`. On PostgreSQL, setting `server.database.relay_role` (`SCION_SERVER_DATABASE_RELAYROLE`) on the Hub makes Hub schema migration (`CompositeStore.Migrate` / `scion server migrate`) verify that the named role exists and apply those exact idempotent grants in `current_schema()` automatically on startup and upgrade. On PostgreSQL the relay LISTENs on the hub's dedicated `scion_ev_conduit` channel, never on the hub's other event channels. The hub notifies that channel, in the same transaction as its own notice, of each revocation and settings change a relay acts on, with the subject and identifiers only. Grant the role table rights only (PostgreSQL does not restrict LISTEN by role). It needs nothing else, and never reads token, credential or secret tables. At startup the relay logs the configuration files it loaded and its database driver, never the connection string or its credentials.

### Broker Settings (`server.broker`)

Controls the Runtime Broker service.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `enabled` | bool | `false` | Whether to start the broker service. |
| `port` | int | `9800` | HTTP port to listen on. |
| `write_timeout` | duration | `"210s"` | HTTP write timeout of the broker's server. Keep it above the Hub's fixed 180-second request timeout to the broker (the default leaves 30 seconds of margin); a lower value can cut off an answer the Hub is still waiting for. Env: `SCION_SERVER_RUNTIMEBROKER_WRITETIMEOUT`. |
| `broker_id` | string | | Unique UUID for this Runtime Broker. It names the Runtime Broker's state directory (`<state_dir>/<broker-id>`), so it must be a single path element: an empty ID, `.`, or an ID containing `..`, `/`, `\` or NUL is refused on join and on credential save. A value written by hand (for example with `scion config set`) is caught when the server starts, which refuses to start with it. |
| `broker_name` | string | | Name the broker registers under on the Hub. Default: the hostname (`Hosted Broker` for a broker run with a co-located Hub). |
| `broker_nickname` | string | | Same as `broker_name`, and takes precedence over it. Set by `scion runtime-broker register --broker-name`. |
| `hub_endpoint` | string | | The Hub URL this broker connects to. |
| `container_hub_endpoint` | string | | The Hub URL this broker gives its Docker and Podman agents in place of the agent Hub endpoint, whatever that endpoint is. Use it when this broker's containers reach the Hub at another address than remote brokers do, for example `http://scion-hub.internal:8080` for Docker agents on a broker colocated with the Hub, an internal `https://` address on a broker in the Hub's private network, or `http://host.containers.internal:8080` for local development. A plaintext `http://` value must be a host alias of the agent's runtime (see [Hub Endpoint Resolution](#hub-endpoint-resolution)); any other address needs `https://`. Kubernetes, Cloud Run and Apple container agents keep the agent Hub endpoint (Apple container agents still get this value in place of a `localhost` endpoint). |
| `state_dir` | string | `~/.scion/runtime-broker-state` | Base directory of the broker's runtime state: the [launch journal](#asynchronous-agent-create), dispatch attempts and pending env-gather. The broker uses `<state_dir>/<broker-id>`. Must be an absolute path or start with `~/`; a relative path refuses startup. Read at startup. Runtime Broker instances (`instances`) do not use it and keep their default directories; setting it on a process that hosts them logs a warning. |
| `broker_token` | string | | Authentication token for the Hub. |
| `auto_provide` | bool | `false` | Automatically add as provider for new projects. |
| `allow_container_script_harnesses` | bool | `true` | Allow the Runtime Broker to run container-script harnesses (`provision.py`) and stage fallback `capture_auth.py` assets. When `false`, dispatches whose harness-config uses scripted provisioning (or whose staged hook wrapper cannot be evaluated cleanly) fail closed with `403`, and fallback `capture_auth.py` is not staged. Env: `SCION_SERVER_RUNTIMEBROKER_ALLOWCONTAINERSCRIPTHARNESSES`. |
| `conduit_deliver_runtimes` | list | `["cloudrun", "kubernetes", "docker"]` | Runtime names whose agents may deliver messages over Conduit when the Hub enables `hub.conduit_deliver`. Valid values: `cloudrun`, `kubernetes`, `docker`, `podman`, `container` (Apple Container), `substrate`, `cloudrun-sandbox`. An unknown runtime name fails server startup; an explicit empty list (`[]`) in `settings.yaml` disables Conduit delivery on all runtimes. Brokers connected to several hubs always use exec regardless of this setting. Env: `SCION_SERVER_RUNTIMEBROKER_CONDUITDELIVERRUNTIMES` (comma-separated; an empty environment variable is treated as unset, so use `[]` in `settings.yaml` to disable). |
| `init_firewall` | object | | Operator-authoritative egress firewall policy applied when an agent opts into `SCION_INIT_FIREWALL` on a runtime-managed `netns-setup` path (see [Broker Init Firewall](#broker-init-firewall-serverbrokerinit_firewall)). |
| `cors` | object | | Broker CORS configuration; off by default (see [Broker CORS](#broker-cors-serverbrokercors)). |
| `instances` | list | | Runtime Broker instances this process hosts; see [Runtime Broker Instances](/scion/hosted/ha/multi-broker/#runtime-broker-instances). Several entries are accepted, each with a unique `key`; the Hub may run in the same process or remotely (see the link). Read only from the global `settings.yaml` (not `server.yaml` or project settings). Each entry has `key` (immutable local key: lower-case letters, digits and `-`, starting and ending with a letter or digit, up to 63 characters), `name` (the name registered with the Hub), and `runtime_target` (see [Runtime target](#runtime-target-serverbrokerinstancesruntime_target)). An entry may also set `agent_defaults`, the workload defaults of the agents it runs (see below). |

**Single-process requirement for co-located instances.** When `server.broker.instances` runs co-located with the Hub in the same `scion server` process, each Runtime Broker instance ID must be hosted by at most one server process at a time. Every co-located start replaces that instance's stored HMAC secret in the Hub database, and startup refuses to activate a co-located instance (`instance_in_use`) when another live server process already holds its local lock or has a fresh online heartbeat for that instance ID. Multi-replica Hub deployments sharing a database must run Runtime Broker instances on separate remote Runtime Broker hosts rather than co-locating the same `server.broker.instances` across Hub replicas.

#### Broker Init Firewall (`server.broker.init_firewall`)

Controls the operator-authoritative egress allowlist and SSH opt-in applied when an agent enables the opt-in init firewall (`SCION_INIT_FIREWALL=1` or `true`). Invalid entries fail broker startup.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `allow_domains` | list | `[]` | Extra DNS hostnames appended to `init-firewall.sh`'s built-in allowlist (max 64 unique entries). Each entry is trimmed, lowercased, and validated as a multi-label ASCII DNS name; wildcards, IP literals, CIDRs, `localhost`, and shell metacharacters are rejected. Env: `SCION_SERVER_RUNTIMEBROKER_INITFIREWALL_ALLOWDOMAINS` (comma-separated). |
| `allow_ssh` | bool | `false` | Allow outbound SSH (`tcp/22`) to any IPv4 host when the opt-in egress firewall is active. Off by default; SSH to allowlisted hosts (such as GitHub) works without this flag. Env: `SCION_SERVER_RUNTIMEBROKER_INITFIREWALL_ALLOWSSH`. |

**Trust model and CDN warning.** `server.broker.init_firewall` and `server.hub.init_firewall` are operator-authoritative: the Runtime Broker re-validates the Hub's top-level `initFirewall` policy, takes the union with its own `server.broker.init_firewall` (capped at 128 combined domains), passes `SCION_INIT_FIREWALL_ALLOW_DOMAINS` and `SCION_INIT_FIREWALL_ALLOW_SSH` only into the short-lived `sciontool netns-setup` container's argv on Docker and Podman, strips all `SCION_INIT_FIREWALL_*` variables from the agent container environment, and ignores them on in-container `sciontool init` paths. Templates, harness-configs, secrets, and parent agents cannot widen the allowlist. Domains are resolved to IPv4 addresses at startup into an `ipset`; allowing a hostname behind a shared CDN or multi-tenant front-end permits traffic to other services sharing those edge IPs.

**DNS egress.** `init-firewall.sh` allows DNS (`udp/53` and `tcp/53`) only to the IPv4 and IPv6 `nameserver` addresses in the agent container's `/etc/resolv.conf` (on Docker and Podman, the `sciontool netns-setup` container joins the agent's network namespace and reuses that file), not to port 53 on any host, and accepts DNS replies only as established traffic. IPv6 nameservers get `tcp/53` as well as `udp/53`, matching IPv4, so truncated answers can fall back to TCP. On the legacy in-container `sciontool init` path the script reads the agent container's own `/etc/resolv.conf`, so the allowed DNS servers are only as trustworthy as that file. Scion agents run on Docker's default bridge network, where that file lists the host's upstream nameservers; on a user-defined Docker network it lists only Docker's embedded resolver (`127.0.0.11`), which forwards queries to non-loopback upstream servers from inside the container, those queries are not allowed, and the firewall install fails closed. If the file lists no valid nameserver, the script fails closed and the agent does not start. The configured resolver still forwards any query, so data can leave the container encoded in DNS names the sender controls; filtering egress by name instead of by the addresses resolved at startup is future work ([GoogleCloudPlatform/scion#4955](https://github.com/GoogleCloudPlatform/scion/issues/4955)).

#### Broker CORS (`server.broker.cors`)

Nothing in Scion calls the Runtime Broker from a browser: the Hub reaches it with signed server-side requests or over the control channel. CORS on the broker is therefore off by default, and the broker sends no CORS headers.

CORS headers are added only to requests that pass broker authentication. Broker authentication runs first, and preflight (`OPTIONS`) requests are not exempt from it, so a broker with HMAC keys refuses an unsigned preflight before CORS applies. Allowing an origin therefore helps only a caller that can sign its requests.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `enabled` | bool | `false` | Enable CORS on the broker API. A missing `server.broker.cors` block means off. |
| `allowed_origins` | list | `[]` | Origins that get CORS headers on authenticated broker requests. Enabling CORS without listing origins allows none. `"*"` allows every origin; the broker logs a warning at startup when it is set. |
| `allowed_methods` | list | `GET, POST, PUT, PATCH, DELETE, OPTIONS` | Methods sent in `Access-Control-Allow-Methods` for an allowed origin. |
| `allowed_headers` | list | `Authorization, Content-Type, X-Scion-Broker-Token, X-API-Key, X-Scion-Broker-ID, X-Scion-Timestamp, X-Scion-Nonce, X-Scion-Signature, X-Scion-Signed-Headers` | Headers sent in `Access-Control-Allow-Headers` for an allowed origin. |
| `max_age` | int | `3600` | Preflight cache lifetime in seconds. |

Env: `SCION_SERVER_RUNTIMEBROKER_CORS_ENABLED`, `SCION_SERVER_RUNTIMEBROKER_CORS_ALLOWEDORIGINS` (comma-separated), and the matching names for methods, headers and max age.

:::note[Upgrade note]
Earlier releases enabled broker CORS by default for every origin. A deployment that relied on that must now set `server.broker.cors.enabled: true` and list its origins in `allowed_origins`.
:::

#### Runtime target (`server.broker.instances[].runtime_target`)

The runtime target of one Runtime Broker instance, and the instance's own infrastructure defaults. Each default keeps its usual precedence: an agent's own value still wins over it, and an unset field falls back to the same global setting as before. All fields are local operator policy and are read only from the global `settings.yaml`; only the publishable subset (`type`, `display_name`, Cloud Run `region`, and the Kubernetes namespace, defaults, and placement fields) is reported in `runtimeTargetPresentation`, while Docker `hardened`, kubeconfig paths and contexts, service-account policy, and Cloud Run `project_id`, `service_account`, `block_service_account`, `assignable_service_accounts`, `network`, `subnetwork`, and `credentials_file` never leave the host. Unknown keys and invalid values refuse startup with an error that names the settings path. A field for another target type (for example a Kubernetes or Cloud Run field on a `docker` instance, or `hardened` on a `kubernetes` or `cloudrun` instance) is refused with `field not valid for runtime target type <type>`.

| Field | Type | Applies to | Description |
| :--- | :--- | :--- | :--- |
| `type` | string | all | `docker`, `kubernetes`, or `cloudrun` (experimental: requires `hub.flat_cloudrun_target` and a co-located Hub in the same process; on a remote host without a co-located Hub, `cloudrun` instances are not activated). Required. |
| `display_name` | string | all | Non-sensitive name shown in the UI. Default: the type. |
| `hardened` | bool | docker | Default: `false`. Opt-in hardened Docker mode: starts agent containers with `--security-opt no-new-privileges`, `--cap-drop ALL` adding back only the minimal capabilities `sciontool init` needs before dropping privileges (`SETUID`, `SETGID`, `CHOWN`, `FOWNER`, `DAC_OVERRIDE`, `KILL`; never `NET_ADMIN`, `NET_RAW`, or `SYS_ADMIN`; metadata interception and optional `init-firewall.sh` run in the short-lived `netns-setup` sidecar, and GCS FUSE mounts are refused), removes `/etc/sudoers.d` grants (`scion`, `scion-firewall`) and strips `sudo`'s setuid bit at container init, and fails closed if a root container cannot drop to a non-zero UID/GID. Local operator policy: excluded from `ExecutionScope` and never published in `runtimeTargetPresentation`. |
| `context` | string | kubernetes | Context in the loaded kubeconfig. Default: its current context. |
| `namespace` | string | kubernetes | Namespace for the instance's agents. Default: `SCION_K8S_NAMESPACE`, `POD_NAMESPACE`, the service account's namespace, else `default`. |
| `kubeconfig` | string | kubernetes | Absolute path of the instance's own kubeconfig file, then its only configuration and credential source. Default: the process's normal kubeconfig loading. |
| `kubernetes_block_service_account` | string | kubernetes | Kubernetes ServiceAccount for pods whose GCP identity mode resolves to `block`. |
| `kubernetes_service_account_mappings` | map | kubernetes | GCP service account email to the Kubernetes ServiceAccount bound to it through Workload Identity, for GCP identity mode `assign`. |
| `workload_identity_pool` | string | kubernetes | The cluster's GKE Workload Identity pool, `<cluster-project-id>.svc.id.goog`. Reported on every heartbeat (`workloadIdentityTargets`, with the instance's activated `namespace`, `profile` empty, and capability `wiTargetsV1`) so the Hub grants `roles/iam.workloadIdentityUser` on Hub-minted GCP service accounts at mint while [`hub.k8s_workload_identity_setup`](/scion/reference/experiments/#server-experiments-with-notes) is on; see [Workload Identity binding at mint](/scion/hosted/ha/kubernetes/#workload-identity-binding-at-mint). Read from the startup snapshot; never published in `runtimeTargetPresentation`, and redacted from Runtime Broker API responses unless the viewer holds `hub.config.read`. |
| `create_service_accounts` | bool | kubernetes | Default: `false`. When `true` and [`hub.k8s_workload_identity_setup`](/scion/reference/experiments/#server-experiments-with-notes) is on, an unmapped Hub-minted GCP service account looks up the conventional `<account ID>` Kubernetes ServiceAccount by name in the instance's namespace (never listing `serviceaccounts`), creates it if missing, reuses it only when it carries both `app.kubernetes.io/managed-by: scion` and `iam.gke.io/gcp-service-account: <email>`, and otherwise refuses with `400 identity_ksa_conflict`. Requires `get` and `create` on `serviceaccounts` in the instance namespace. Read from the startup snapshot; never published in `runtimeTargetPresentation`. |
| `shared_dir_storage_class` | string | kubernetes | Default storage class for shared directory PVCs (must support ReadWriteMany). An agent's own `kubernetes.shared_dir_storage_class` wins. |
| `shared_dir_size` | string | kubernetes | Default size of each shared directory PVC, a positive Kubernetes quantity such as `40Gi`. Default: `10Gi`. An agent's own `kubernetes.shared_dir_size` wins. |
| `safe_to_evict` | bool | kubernetes | `false` adds the `cluster-autoscaler.kubernetes.io/safe-to-evict: "false"` annotation to agent pods (on GKE Autopilot this requests extended run duration). `true` or unset adds nothing. An agent's own `kubernetes.safeToEvict`, `true` or `false`, wins. |
| `priority_class_name` | string | kubernetes | Default PriorityClass of agent pods (DNS-1123 subdomain). The PriorityClass must already exist on the cluster. An agent's own `kubernetes.priorityClassName` wins. |
| `gke` | bool | kubernetes | `true` turns on GKE mode for the instance. `false` or unset detects a GKE cluster automatically. |
| `node_selector` | map | kubernetes | Node labels (key to value) every agent pod of the instance must match. See [Runtime Broker instance placement](#runtime-broker-instance-placement). |
| `tolerations` | list | kubernetes | Tolerations of every agent pod of the instance, each with `key`, `operator` (`Equal` or `Exists`; empty means `Equal`), `value` and `effect` (`NoSchedule`, `PreferNoSchedule`, `NoExecute`, or empty for any). An empty key requires `Exists`, and `Exists` requires an empty value. |
| `runtime_class_name` | string | kubernetes | RuntimeClass of every agent pod of the instance (DNS-1123 subdomain). The RuntimeClass must already exist on the cluster. |
| `project_id` | string | cloudrun | GCP project ID (`6`–`30` characters: lowercase letters, digits, hyphens) hosting the Cloud Run instances. Required for `cloudrun`. Execution scope identity resolves the project's numeric project number (`cloudrun:<projectNumber>/<region>`). Never published in `runtimeTargetPresentation`. |
| `region` | string | cloudrun | GCP region (such as `us-central1`). Required for `cloudrun`. Published as-is in `runtimeTargetPresentation`. |
| `service_account` | string | cloudrun | Dedicated user-managed IAM service account (`<name>@<project>.iam.gserviceaccount.com`) that Cloud Run agent instances run as in explicit `passthrough` mode (authorized for the broker owner, a Hub admin, or a caller in a project with an owner-consented, dispatchable provider link, requiring `iam.serviceAccounts.actAs` on this account under `gcp_iam_check_mode: enforce` or logging `mechanism=check-disabled` with `authPath` when `"off"`; see [Passthrough Mode Security & PATCH Parity](/scion/hosted/ha/permissions/#passthrough-mode-security--patch-parity)). Required for `cloudrun`; project default compute (`<number>-compute@developer.gserviceaccount.com`) and App Engine (`<project_id>@appspot.gserviceaccount.com`) service accounts and Google-managed service agents (`service-<number>@...`, `@gcp-sa-...`) are refused, and at startup the account must differ from the `credentials_file` principal (and impersonation source) and from the probed project's default compute service account. Excluded from `ExecutionScope`, never published in `runtimeTargetPresentation`, and stored as the broker row's private GCP host pair (refreshed on co-located activation without `HostIdentity` metadata observation, or claimed on remote `scion runtime-broker register --instance` under `evaluateHostSAClaim` — changing `service_account` later on a remote instance requires clearing or API-updating the stored host-SA pair and re-running `register --instance`), shown in broker responses and user-facing `403` refusals only to callers with `update` on the broker. |
| `block_service_account` | string | cloudrun | Dedicated zero-role user-managed IAM service account (`<name>@<project>.iam.gserviceaccount.com`) that Cloud Run agent instances run as when the agent's GCP identity is unset, `block`, or a confined default `passthrough`. **Required for `cloudrun`.** Must pass the same user-managed service-account, default-account, service-agent, principal-separation, and probed compute-default checks as `service_account`, and must differ case-insensitively from `service_account`. Excluded from `ExecutionScope` and never published in `runtimeTargetPresentation`. |
| `assignable_service_accounts` | list | cloudrun | Optional allow-list of at most `64` unique lowercase user-managed IAM service account emails (`<name>@<project>.iam.gserviceaccount.com`) that this instance may attach natively in GCP identity mode `assign` (`service_account` may also appear here; `block_service_account`, duplicates, default service accounts, Google service agents, the `credentials_file` principal or impersonation source, and the probed compute-default account are refused). Empty or omitted refuses every `assign` dispatch on this instance with `400` naming `server.broker.instances[<key>].runtime_target.assignable_service_accounts`. Excluded from `ExecutionScope` and never published in `runtimeTargetPresentation`. |
| `network` | string | cloudrun | Direct VPC egress network (resource name or `projects/<project>/global/networks/<name>`). At least one of `network` or `subnetwork` is required for `cloudrun` so instances reach the NFS workspace share. Never published in `runtimeTargetPresentation`. |
| `subnetwork` | string | cloudrun | Direct VPC egress subnetwork (resource name or `projects/<project>/regions/<region>/subnetworks/<name>`). At least one of `network` or `subnetwork` is required for `cloudrun`. Never published in `runtimeTargetPresentation`. |
| `credentials_file` | string | cloudrun | Clean absolute path (not `/`, no `~`, environment variables, path list, or relative segments) to this instance's own GCP credentials file. Required for `cloudrun`. Checked at startup (must be a regular file, not a symlink or directory, and not group- or world-writable), and used as the sole credential source for Cloud Resource Manager project-number resolution (`cloudrun:<projectNumber>/<region>`), the Cloud Run runtime, and [`scion doctor`](/scion/reference/cli/#scion-doctor) diagnostics including `iam.serviceAccounts.actAs` across `service_account`, `block_service_account`, and `assignable_service_accounts` (ambient ADC is never used). Never published in `runtimeTargetPresentation`. |

:::caution[Required `block_service_account` and GCP credential preflight on Cloud Run]
Every `cloudrun` instance must set `runtime_target.block_service_account` to a customer-managed service account with zero IAM roles, and the instance's `credentials_file` principal needs `roles/iam.serviceAccountUser` (`iam.serviceAccounts.actAs`) on `service_account`, `block_service_account`, and every account in `assignable_service_accounts` (verified by `scion doctor`). Existing `cloudrun` entries without `block_service_account` fail validation on upgrade and are not activated. Existing Cloud Run agents with no GCP identity switch from `service_account` to `block_service_account` and recreate their Cloud Run instance on the next start (workspaces and Agent homes remain on NFS), and the Hub's auth preflight treats `unset`, `block`, and confined-`passthrough` agents on Cloud Run as having no ambient GCP credentials (`agentGCPCredentialsAvailable = false`), so harnesses that require Google Cloud credentials (such as Vertex AI) must use `assign` (explicitly or via a project/Hub default rung) or explicit `passthrough`.
:::

Cloud Run instances (`type: cloudrun`, gated by `hub.flat_cloudrun_target`) always apply native Cloud Run identity regardless of [`hub.cloudrun_native_identity`](/scion/reference/experiments/#server-experiments-with-notes), without sending service-account capability reports on heartbeats. Projects can set a per-broker default service account in project settings (`defaultGCPIdentityServiceAccountIDByBroker` on [`PUT /api/v1/projects/{id}/settings`](/scion/reference/api/#projects-apiv1projects), or `scion project identity default set --broker <broker> <sa>`). See [Per-Broker Default Service Accounts](/scion/hosted/ha/permissions/#per-broker-default-service-accounts) and [Runtime Broker Instances](/scion/hosted/ha/multi-broker/#runtime-broker-instances).

When any `server.broker.instances` entry has `type: cloudrun`, [`server.project_storage`](#project-storage-serverproject_storage) must set both `backend: nfs` (with at least one share in `nfs.shares`) and `homes: nfs`. Cloud Run rewrites label keys to GCP's label rules (`sanitizeGCPLabelKey`, turning dots into underscores), so ownership checks on a `cloudrun` instance read `scion.runtime_broker_id` and the identity labels (`scion.project_id`, `agent_id`, `scion.name`) under their GCP-sanitized label keys (`runtime.LabelKey`), while `checkOwnerLabel` refuses a launch whose `scion.runtime_broker_id`, `scion.project_id`, `agent_id`, or `scion.name` label value would be rewritten by `sanitizeGCPLabelValue` and ownership checks require exact value equality.

A runtime target does not choose where its agents' storage lives: [`server.project_storage`](#project-storage-serverproject_storage) does, for every instance of the process. The former `shared_dir_storage_backend`, `shared_dir_storage_backends`, `home_storage_backend` and `home_storage_leaf` fields are removed. An instance that sets them refuses startup with an error that names the field, `server.project_storage` and `volumes:`. See [Removed storage overrides](#removed-storage-overrides). For a node-local directory, use a `volumes:` entry.

#### Runtime Broker instance placement

`node_selector`, `tolerations` and `runtime_class_name` place the instance's agent pods on the nodes the operator chooses, whatever template the agent uses, including `default`. Unlike the other defaults in the table, the operator owns them, so an agent's own value does not win:

- An agent's `kubernetes.nodeSelector` may add keys the runtime target does not set. It cannot change the value of a key the runtime target sets, including the pool key `scion.dev/pool`. A differing value refuses the start.
- Each of an agent's `kubernetes.tolerations` must match one of the runtime target's tolerations exactly: the same key, operator (empty counts as `Equal`), value and effect. A broader `Exists` toleration does not cover a different entry. When the runtime target sets no tolerations, any agent toleration is refused, including one with an empty key and `Exists`. While placement is set, an agent toleration with an empty key and `Exists` is refused even when the runtime target has the same entry.
- An agent cannot choose or change the runtime class. An agent `kubernetes.runtimeClassName` must be empty or equal to the runtime target's value.

A refused start is reported as a validation error that names the field and whether it comes from the request or the agent's stored configuration. The check runs before the start creates, changes or stops anything. Node selector entries combine: an agent-added key narrows placement further, and a key with no matching nodes leaves the pod pending. An agent-added key can also steer a pod onto any pool whose nodes carry no taint, because only the runtime target's keys are fixed. Tolerations stay limited to the runtime target's. A node selector and a toleration are independent: Scion never derives one from the other, so a tainted pool needs both.

The values are read from the instance's settings when it starts, so a change takes effect when the Runtime Broker restarts. Existing pods keep their placement. The Brokers page shows the instance's reported placement read-only, as defaults for new agents. In GCP identity `block` mode the Workload Identity node label is still added after this placement.

```yaml
server:
  broker:
    instances:
      - key: agents
        name: agents
        runtime_target:
          type: kubernetes
          namespace: agents
          node_selector:
            scion.dev/pool: agents
          tolerations:
            - key: scion.dev/pool
              operator: Equal
              value: agents
              effect: NoSchedule
          runtime_class_name: gvisor
```

`gvisor` is an example: Scion does not create RuntimeClasses or check that one exists.

At agent launch (create, start, and restart), both flat Kubernetes instances (`server.broker.instances[].runtime_target`) and regular (legacy) Kubernetes Runtime Brokers (`runtimes.<name>` and `profiles.<name>`) check and enforce these rules before provisioning or stopping anything. On a regular Runtime Broker:

- Every Kubernetes runtime entry in `runtimes` that targets the same cluster (`context`) and `namespace` must agree on its `node_selector`, `tolerations` and `runtime_class_name`; a disagreement refuses the launch (and is rejected when saving `runtimes` in [admin settings](/scion/reference/admin-settings/)).
- A profile's placement layers over its runtime entry's placement: `node_selector` merges per key with the profile winning (except `scion.dev/pool`, which a profile may repeat with the same value or omit when the runtime sets it, but cannot change), `tolerations` merge by exact tuple (`key`, `operator` with empty normalized to `Equal`, `value`, `effect`) preserving order, and `runtime_class_name` from the profile wins when set. Even when neither the runtime entry nor the profile sets any placement field, the resulting empty policy is operator-owned, so an agent's own tolerations or `runtimeClassName` are still refused unless the operator policy includes them.
- On a restart, if the Hub does not supply the project path on a legacy Kubernetes Runtime Broker (for example a call from an older Hub or for an orphaned agent) and the project settings therefore cannot be loaded, the restart is refused before the stop leg runs so the running pod is not torn down.

Saving or resetting `runtimes` or `profiles` in [admin settings](/scion/reference/admin-settings/) checks the Kubernetes placement rules across both sections together; see [Legacy host placement check](#legacy-host-placement-check).

##### Before upgrading

An agent that sets its own tolerations or runtime class while the instance's runtime target (or, on a regular Runtime Broker, the resolved runtime entry and profile) sets none is refused at its next start or restart. Running agents keep their pods until then. Before upgrading a host with flat instances or a regular Kubernetes Runtime Broker:

1. Run `scion doctor` with the new release. On a host with flat instances, the `flat-placement-preflight` check scans the stored configuration of every agent each flat instance owns; on a host without flat instances, `legacy-placement-preflight` scans the host's settings and agents (see [Legacy host placement check](#legacy-host-placement-check)). Neither check changes anything, and both report counts only: agents with tolerations while the operator policy sets none (`agent_tolerations_without_operator_policy`), agents with a runtime class while the operator policy sets none (`agent_runtime_class_without_operator_policy`), and agents they could not check (`incomplete`). They show no agent names or configuration values. An agent can be counted in both categories.
2. Treat `incomplete` as unfinished: fix unreadable agent records or configurations, then run the check again.
3. For agent tolerations, decide whether each belongs to the instance or profile/runtime entry. If it does, add it to the runtime target's (or runtime entry's / profile's) `tolerations`; otherwise remove it from the agent's configuration. Tolerations match by key, operator (empty counts as `Equal`), value and effect; a broad `Exists` toleration on the operator policy does not cover a different agent entry. A toleration added to a runtime target, runtime entry, or profile applies to every agent that uses it.
4. For an agent runtime class, either set `runtime_class_name` on the runtime target (or runtime entry / profile) or remove the agent's class. An agent cannot choose a class on its own; repeating the operator policy's class is accepted.
5. Restart the Runtime Broker (or save the updated `runtimes` / `profiles` in admin settings) to activate the changes, then run `scion doctor` again until every count and `incomplete` are zero.

The check always shows these two counts. It also counts agents the operator policy would refuse for another reason: a toleration that is not among the policy's (`agent_toleration_not_in_policy`), a runtime class that differs from the policy's (`agent_runtime_class_differs`), a node selector key the policy sets to another value (`agent_pool_selector_conflict` for `scion.dev/pool`, `agent_selector_conflicts_operator` otherwise), a toleration that matches all taints (`agent_match_all_toleration`) and an invalid placement field (`agent_invalid_placement_field`). These appear only when counted.

#### Legacy host placement check

On a host without flat instances, `scion doctor` reports a `legacy-placement-preflight` line. It changes nothing and shows counts only, never names or values. It covers this host's global settings file and the agents in the global project, the hub-managed projects and the project you run it in.

- **Settings:** runtime entries and profiles whose placement the Hub refuses when they are saved: `settings_malformed_placement` (a misspelt key such as `nodeSelector`, or a wrong shape), `settings_invalid_placement_field`, `settings_placement_on_non_kubernetes`, `settings_profile_runtime_missing` (a profile with placement whose runtime entry does not exist), `settings_sibling_placement_disagreement` (entries with the same context and namespace but different placement) and `settings_pool_selector_conflict` (a profile that changes `scion.dev/pool`). The line names the sections to repair.
- **Agents:** the same agent categories as the flat check, against the runtime entry and profile each agent uses. With no Kubernetes placement configured, agent tolerations and runtime classes count as `agent_tolerations_without_operator_policy` and `agent_runtime_class_without_operator_policy`.
- **Incomplete coverage:** `incomplete` counts agents whose record, configuration, profile or runtime cannot be read or resolved here. `not enumerated` names sources the check cannot list: linked projects other than the current one (run `scion doctor` inside each). Neither is a clean result.

Settings stored in the Hub are reported by `placement_preflight` in the server config view (see [admin settings](/scion/reference/admin-settings/)). Repair the named settings first, then the counted agents, and run the check again.

#### Instance agent defaults (`server.broker.instances[].agent_defaults`)

An optional block of workload defaults for the agents a Runtime Broker instance runs. A template, the agent's own configuration, or the request wins over `agent_defaults`, and an unset value falls through to global defaults. The block is read from `settings.yaml` only and is never sent to the Hub. Unknown keys are refused at startup, naming the settings path.

| Key | Type | Precedence |
| :--- | :--- | :--- |
| `default_harness_config` | string | Below the template's and the agent's stored harness config; above the top-level `default_harness_config`. |
| `image_registry` | string | Above the top-level `image_registry` of the settings file; below a saved Hub top-level value and the node's `SCION_IMAGE_REGISTRY` (see [Image registry order](/scion/reference/settings-precedence/#image-registry-order)). |
| `volumes` | list of volume mounts | Appended after the harness config's volumes. For read-only bundles on Kubernetes, see [OCI image volumes](/scion/hosted/ha/kubernetes/#image-volumes). |
| `resources` | resource spec | The agent's own resources win over it; it wins over the Hub `agent_defaults.resources` and `default_resources`. |
| `harness_overrides.<harness-config>` | `image`, `image_pull_policy`, `user`, `auth_selected_type`, `env`, `volumes`, `resources` | Applied over `harness_configs.<harness-config>`, as a profile's harness override is. An explicit `image` outranks the template and inline images (only a request image beats it). Its `resources` rank above the agent's own. An empty `env` value in any override marks a key the user must supply. Validated like a profile's harness override. |
| `secrets` | list of secret declarations (no values) | Required secrets, between the harness config's secrets and the template's. |
| `clone_depth` | `"full"` or an integer from 1 | Below the template's or agent's `clone_depth`; unset keeps the default shallow clone. |
| `sparse_paths` | list of strings | Below the template's or agent's `sparse_paths`; unset keeps a full working tree for `clone-per-agent` workspaces. |

```yaml
server:
  broker:
    instances:
      - key: docker-1
        name: docker-1
        runtime_target:
          type: docker
        agent_defaults:
          image_registry: registry.example.com/team
          resources:
            requests:
              memory: 2Gi
          harness_overrides:
            claude:
              auth_selected_type: vertex-ai
```

#### Runtime Broker environment variables

These environment variables are read by the Runtime Broker process when launching Docker or Podman agent containers:

| Variable | Default | Description |
| :--- | :--- | :--- |
| `SCION_FORCE_HOST_NETWORK` | unset | When set to any non-empty value, forces agent containers to run with `--network=host` whenever a Hub endpoint is configured. Without it, only Docker uses host networking, and only for a loopback Hub endpoint (`localhost`, `127.0.0.1`, `::1`, or `host.docker.internal`). |
| `SCION_HOST_NETWORK_BLOCK_POLICY` | `auto` | Controls how the Runtime Broker handles an agent whose GCP identity metadata mode is `block` when the container runs with `--network=host` (where in-container `iptables` interception of `169.254.169.254` cannot be installed). `auto` (or unset) refuses agent start on a detected Linux cloud host (GCE, AWS EC2, Azure, Oracle Cloud, Alibaba Cloud, OpenStack, DigitalOcean, or Hetzner, detected from local DMI, `cloud-init`, or GCE guest-agent files) and allows it with a warning on other hosts; `strict` always refuses `block` under host networking; `allow` allows agent start even on a detected cloud host and logs a warning. Any unrecognized value is logged at `ERROR` and treated as `strict`. See [Host networking on Docker and Podman](/scion/hosted/single-node/auth/#host-networking-on-docker-and-podman). |

### Database (`server.database`)

Persistence settings for the Hub.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `driver` | string | `"sqlite"` | Database driver: `sqlite` or `postgres`. Selecting `postgres` does not enable multi-instance HA mode by itself (set `server.hub.ha: true` or another Hosted HA trigger for multi-replica deployments). |
| `url` | string | `"hub.db"` | Connection string or file path. |
| `max_open_conns` | integer | sqlite: `1`; postgres: `5` | Maximum number of open connections. For `sqlite` this is always `1`, whatever is configured, to serialize writes. For `postgres` a value of `1` or less takes the default. Settings file only: no environment variable sets it. |
| `max_idle_conns` | integer | sqlite: `1`; postgres: `2` | Maximum number of idle connections in the pool. For `postgres` a value of `1` or less takes the default; for `sqlite`, a value of `0` or less. Settings file only: no environment variable sets it. |
| `event_pool_max_conns` | integer | postgres: `4` | PostgreSQL only. Maximum connections in the event publisher `pgxpool` (`0` or less takes the default). The dedicated `LISTEN` connection is outside this pool. Ignored on SQLite. Settings file only: no environment variable sets it. |
| `command_bus_max_conns` | integer | postgres: `2` | PostgreSQL only. Maximum connections in the command bus `pgxpool` (`0` or less takes the default). The dedicated `LISTEN` connection is outside this pool. Ignored on SQLite. Settings file only: no environment variable sets it. |
| `plugin_max_open_conns` | integer | postgres: `5` | PostgreSQL only. Maximum open connections injected into hub-managed broker plugins as `database_max_open_conns` (`1` or less takes the default because HA plugins pin one connection for an advisory lock). For `scion-teams`, the hub-injected `database_max_open_conns` takes precedence over `db_max_open_conns`. Standalone `scion-telegram` and `scion-discord` also default to `5` per store pool and accept `DATABASE_MAX_OPEN_CONNS` (note that standalone processes open both a lock store and a broker store plus a 2-connection runtime pool and 1 `LISTEN` connection). Ignored on SQLite. Settings file only: no environment variable sets it. |
| `conn_max_lifetime` | duration | sqlite: unlimited; postgres: `"30m"` | Maximum time a connection may be reused (Go duration, for example `"30m"`). Empty takes the default; `"0"` means unlimited. Settings file only: no environment variable sets it. |
| `conn_max_idle_time` | duration | sqlite: no limit; postgres: `"5m"` | Maximum time a connection may sit idle in the pool before it is closed (Go duration). Set it shorter than the server-side or proxy idle timeout so idle connections are recycled first. Empty takes the default; `"0"` means no idle limit. Settings file only: no environment variable sets it. |
| `allow_shadowed_schema` | bool | `false` | PostgreSQL only. Lets the Hub start, and the maintenance commands that migrate its database run, when the schema migration would create a new table set that hides existing Hub tables in a later schema on the `search_path`. See [PostgreSQL `search_path` check](#postgresql-search_path-check). Env: `SCION_SERVER_DATABASE_ALLOWSHADOWEDSCHEMA`. |
| `relay_role` | string | `""` | PostgreSQL only. Optional role name (for example `"my-hub-relay"`) to which Hub schema migration grants the minimum privileges required by separate conduit relays (`scion server --role relay`): `CONNECT` on `current_database()` and `USAGE` on `current_schema()` when missing, `SELECT/INSERT/UPDATE/DELETE` on `relay_instances` and `conduit_sessions`, `SELECT/INSERT/UPDATE` on `conduit_principal_epochs`, and `SELECT` on `hub_settings`. Startup fails if the named role does not exist. Ignored on SQLite and on `--role relay`. Env: `SCION_SERVER_DATABASE_RELAYROLE`. |
| `tx_diagnostics` | object | see below | Transaction-hold and lock-wait diagnostics. See [Transaction diagnostics](#transaction-diagnostics). Settings file only. |

:::caution[Multiple non-hosted Hubs sharing a database]
Running multiple non-hosted (workstation) Hub processes against the same database — or on the same compute node — is unsupported. In non-hosted mode, `hub_id` is derived from the host and persisted locally for workstation stability, so multiple processes sharing a host or database resolve the same Hub instance ID and conflate per-Hub state, logs, and metrics. For multi-instance Hub deployments backed by a shared PostgreSQL database, use [HA hosted](/scion/hosted/ha/overview/) mode with an explicit `server.hub.hub_id`.
:::

#### Transaction diagnostics

The Hub measures how long each database transaction and connection checkout holds its connection, and how long each request waits to get one. SQLite runs one writer at a time, and the Hub's SQLite pool has a single connection, so one slow holder makes every other database request wait behind it. These diagnostics name the holder and the waiters.

| Field (`server.database.tx_diagnostics.*`) | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `enabled` | bool | `true` | Install the diagnostics. `false` opens the database exactly as without them. |
| `hold_warn_threshold` | duration | `"2s"` | Log a transaction or connection checkout held at least this long. `"0"` turns these lines off; metrics are still recorded. |
| `lock_wait_warn_threshold` | duration | `"1s"` | Log a request that waited at least this long for a connection. `"0"` turns these lines off. |
| `warn_interval` | duration | `"1m"` | At most one line per call site and kind per interval. Must be positive; `"0"` or a negative value fails startup. Lines dropped by this limit are counted in the next line's `suppressed`. |

The lines are WARN records from the `hub.db` subsystem:

- `db_tx_long_hold`: `kind` (`tx`, or on SQLite `conn` for a held connection with no transaction line), `op` (the calling function), `site` (the first three calling frames, extended past internal store frames when needed to name the caller), `hold_ms`, `begin_ms`, `stmts`, `stmt_ms` (time in SQL), `commit_ms` (time in the transaction's COMMIT; on SQLite that includes writing and syncing the WAL, so a slow disk shows up here; on a `kind=conn` line, `begin_ms` and `commit_ms` add up the transactions run during that checkout), `idle_ms` (time the connection was held outside BEGIN, SQL and COMMIT, such as Go work inside a transaction), `max_stmt_ms`, `rows_affected`, `outcome`, and on SQLite `waiters_max` (requests from the ent client that waited during the hold) and `busy`.
- `db_lock_wait`: `op`, `site`, `wait_ms`, `req` (`tx`, `exec` or `query`) and `outcome` (`acquired`, `canceled`, `deadline` or `error`). On SQLite it also names who held the connection during the wait: `holders` (how many connection checkouts overlapped the wait; many short ones mean a queue rather than one slow holder), `top_holder_op`, `top_holder_site` and `top_holder_ms` (the holder with the most time in the wait), and, when the waiter gave up, `holder_open_op`, `holder_open_site` and `holder_open_ms` (the checkout still holding the connection at that moment).

A write made outside an explicit transaction commits inside its own statement, so its commit time is part of that statement's `stmt_ms` and is not reported as `commit_ms`. Both carry `suppressed` and `dropped` (lines lost because the log queue was full). Per-waiter lines cover requests made through the ent client. Waits of the raw-SQL stores appear in aggregate, in the `scion.db.pool.connections.wait_duration` metric. Startup schema migrations run through the same path, so a long migration can log one or more lines at boot; they are expected and are not a stall.

When metrics export is on, the Hub also records the histograms `scion.db.tx.hold.duration` (labels `op`, `kind`, `outcome`, `pool`), `scion.db.tx.lock_wait.duration` and `scion.db.tx.commit.duration` (labels `op`, `outcome`, `pool`), the counter `scion.db.pool.connections.wait_duration` (ms), and `scion.db.diag.warn.dropped`. For `scion.db.tx.hold.duration`, `kind=conn` holds shorter than 1 ms are not recorded, so the `kind=conn` count is not a checkout count; `kind=tx` holds are always recorded. The `op` label is capped at 256 values; further call sites are reported as `other`.

#### PostgreSQL `search_path` check

On PostgreSQL, the Hub's schema migration looks up and creates its tables in `current_schema()`, the first existing schema on the connection's `search_path`. If that schema has no Hub tables but a later schema on the `search_path` does, the migration would create a new, empty table set in the first schema. That set would hide the existing data, and the Hub would start up looking like a new install. This can happen with:

- a custom `search_path`, such as `custom,public`, where `custom` has no Hub tables and `public` holds them;
- the default `"$user", public`, when a schema named after the database user exists and is empty.

So before migrating, the Hub server and every maintenance command that migrates the Hub database check the schemas on the `search_path`. A schema counts as holding Hub tables when it has both the `agents` and `runtime_brokers` tables. If the current schema has none and a later schema does, the Hub refuses to start (and the command refuses to migrate), and the error names both schemas. To fix it, change the connection's `search_path` so the schema with the Hub tables comes first, or drop the current schema if nothing else uses it.

If you do want a new table set in the current schema, set `server.database.allow_shadowed_schema: true` (or `SCION_SERVER_DATABASE_ALLOWSHADOWEDSCHEMA=true`). The Hub, or the command, then logs a warning that names both schemas and continues.

A fresh database (no Hub tables in any schema on the `search_path`) and an existing install whose current schema holds the Hub tables start as before. SQLite is not affected. The same check and override apply to the maintenance commands that migrate the database: `server migrate` (on its PostgreSQL destination), `server backfill` and `server migrate-dm-keys` (including their default dry-run mode), `server recover-authz`, `server test-infra mark`, and `hub secret migrate` (except with `--dry-run`, which does not migrate). These commands read the override from the server settings or the environment, as the Hub does.

:::caution[Permanent decision-audit data removal]
Any schema-migration entry point may permanently drop `decision_audits` and its data through `entc.AutoMigrate`, directly or through `CompositeStore.Migrate`. Export first if preservation is required. During Hub schema migration on PostgreSQL, the drop takes an `ACCESS EXCLUSIVE` table lock while the existing advisory schema lock is held.

Direct maintenance callers include:

- `server recover-authz`: SQLite/PostgreSQL through `CompositeStore.Migrate`.
- `hub secret migrate`: SQLite/PostgreSQL through `CompositeStore.Migrate`, except with `--dry-run`.
- `server backfill` and `server migrate-dm-keys`: SQLite/PostgreSQL through `entc.AutoMigrate`, including their default dry-run mode.
- `server migrate`: `entc.AutoMigrate` on the PostgreSQL destination only; the SQLite source is read-only and unaffected. If the source still contains a legacy `decision_audits` table, start the Hub once on the SQLite database with this `scion` version (or acknowledge it with `--ignore-source-table=decision_audits`).

These direct calls run outside the Hub's advisory schema lock. Mixed old replicas may report degraded legacy health as well as write failures after the drop. Rolling back to an old binary can recreate an empty table but cannot restore the deleted data.
:::

:::caution[Duplicate rows removed before schema migration]
Three tables get a unique index that older Hubs did not enforce, so an existing database can hold rows the index rejects. Before the schema migration, every migrate entry point runs the same pre-migration steps (`entadapter.PreMigrate`), in this order:

1. `access_policies`: a NULL `scope_id` becomes an empty string, so the next step also finds those duplicates.
2. `access_policies`: one row is kept per (`name`, `scope_type`, `scope_id`), the oldest by `created`.
3. `delegation_edges`: one active edge is kept per (`delegate_type`, `delegate_id`, `scope_type`, `scope_id`), the oldest by `created`. Inactive edges are kept.
4. `agent_session_metrics`: one row is kept per agent, session ID and segment start (`started_at`), the earliest stored. Older Hubs stored every report, so a database can hold repeated rows for one segment. Rows for separate segments of a resumed session are kept.

The steps are idempotent and do nothing on a fresh database. They run on Hub start (`CompositeStore.Migrate`, which `server recover-authz` and `hub secret migrate` also use), and in `server backfill`, `server migrate-dm-keys` and `server migrate` (on the PostgreSQL destination) before those commands call `entc.AutoMigrate`. `server backfill` and `server migrate-dm-keys` run them only with `--execute`, so their default dry run removes no rows (it still applies the schema migration); on a database holding such duplicates the dry run therefore fails with a unique-constraint error. Rerun with `--execute`, or start the Hub once on the new version, to remove them. `server migrate` opens its SQLite source read-only and does not de-duplicate it, so duplicate `access_policies` rows in an older source still fail the copy; start the Hub on the source database with the new version first (or run `server backfill --execute` against it), then copy. The read-only `server attribution-report` runs no migration and no pre-migration steps.
:::

:::caution[Postgres: `broker_dispatch` index on upgrade]
On Postgres, auto-migrate creates the `brokerdispatch_state_updated_at` index on `broker_dispatch (state, updated_at)` with a plain `CREATE INDEX`, which blocks writes to the table while it builds. On a large deployment, create the index before upgrading so auto-migrate finds it already in place:

```sql
CREATE INDEX CONCURRENTLY IF NOT EXISTS brokerdispatch_state_updated_at ON broker_dispatch (state, updated_at);
```
:::

:::caution[`messages` indexes on upgrade]
On Postgres, auto-migrate creates these `messages` indexes with a plain `CREATE INDEX`:

- `message_project_id_created_id` on `(project_id, created, id)`, for project message pages.
- `message_sender_id_created_id` on `(sender_id, created, id)` and `message_recipient_id_created_id` on `(recipient_id, created, id)`, for participant reads such as the agent DM inter-agent view.
- `message_project_id_sender_created_id` on `(project_id, sender, created, id)`, for the inter-agent view's lookup by sender name.
- `message_sender_id_recipient_id_created_id` on `(sender_id, recipient_id, created, id)` (partial, `WHERE recipient_id IS NOT NULL`), for sender/recipient pair lookups such as mention deduplication.

Each build blocks writes to messages until the startup migration commits; during a rolling deploy, writes from the other Hub instances wait too. On a large deployment, create the indexes before upgrading so auto-migrate finds them already in place:

```sql
CREATE INDEX CONCURRENTLY IF NOT EXISTS message_project_id_created_id ON messages (project_id, created, id);
CREATE INDEX CONCURRENTLY IF NOT EXISTS message_sender_id_created_id ON messages (sender_id, created, id);
CREATE INDEX CONCURRENTLY IF NOT EXISTS message_recipient_id_created_id ON messages (recipient_id, created, id);
CREATE INDEX CONCURRENTLY IF NOT EXISTS message_project_id_sender_created_id ON messages (project_id, sender, created, id);
CREATE INDEX CONCURRENTLY IF NOT EXISTS message_sender_id_recipient_id_created_id ON messages (sender_id, recipient_id, created, id) WHERE recipient_id IS NOT NULL;
```

On SQLite, the first start after upgrading builds the same indexes before the Hub serves requests, holding the database write lock: allow a few seconds per million messages.

The three participant and sender indexes take disk space too: about 370 MiB per million messages on SQLite. The cost is per message, whatever the message length. The sender/recipient pair index adds to it by holding both IDs of every message with a recipient.
:::

### Authentication (`server.auth`)

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `mode` | string | | Human auth mode. `"proxy"` is the only value the server checks: it then uses the proxy authenticator configured under `proxy` and offers no OAuth providers. Any other value, including unset (the default), `"oauth"` and `"dev"`, leaves the hub handling authentication itself. |
| `dev_mode` | bool | `false` | Enable insecure development authentication. This (or the `--dev-auth` flag) is the dev auth switch; `mode` does not enable it. Requires a loopback listen host (`127.0.0.1`, `::1`, or `localhost`), both when the web server is enabled and when the Hub API runs standalone with the web server disabled. Browser sign-in uses single-use launch links minted by `POST /auth/dev-launch`; `GET /auth/dev-signin` renders a confirmation page without consuming the code and `POST /auth/dev-signin` redeems it (all return `404` when `dev_mode` is `false`). |
| `dev_token` | string | | Static token for dev mode. |
| `dev_token_file` | string | `~/.scion/dev-token` | File the dev mode token is read from, or written to if it does not exist. A relative path is resolved against the global config directory (`~/.scion`). |
| `authorized_domains` | list | `[]` | Limit access to specific email domains. Layer-1 operational setting (seed: `SCION_SEED_SERVER_AUTH_AUTHORIZEDDOMAINS`); managed in **Admin → Access Settings → Sign-in**. See [`server.auth.authorized_domains`](/scion/reference/admin-settings/#serverauthauthorized_domains-database-authoritative-domain-allowlist). |
| `user_access_mode` | string | `"open"` | Who may sign in: `"open"` (any verified email, subject to `authorized_domains` if set), `"domain_restricted"` (email domain must be in `authorized_domains`; saving `"domain_restricted"` with an empty `authorized_domains` list is refused with `422 validation_error` naming `server.auth.authorized_domains`), or `"invite_only"` (the email must belong to an invited, allow-listed or existing user). Users in `admin_emails` are always allowed. Saves that would refuse sign-in for other active human administrators return an advisory warning stating the count of affected administrators (without naming emails or domains). |
| `default_user_role` | string | `"member"` | Hub role given to a user when their account is first created or activated: first sign-in, including the first sign-in of an invited or allow-listed user. Built-in values: `"member"` or `"viewer"` (`"admin"` and built-in system role names are rejected; use `admin_emails`). Behind the `hub.custom_default_user_role` [experiment](/scion/reference/experiments/), can also be set to the name of an eligible custom system-scope `RoleDefinition` (non-system, `scope_type: system`, and containing none of the 9 bare catalog write permissions `skill.{create,update,delete}`, `template.{create,update,delete}`, or `harness_config.{create,update,delete}`; catalog read/list permissions `skill.{read,list}`, `template.{read,list}`, `harness_config.{read,list}` — contained to the `global` catalog for all non-admin system roles — and global write twins `skill.*_global` and `template.*_global` are allowed). A custom default role is unified with the `hub-members` group's single system-scope binding: saving it atomically replaces the `hub-members` group binding in the same transaction, changing access for existing and future members immediately and surviving restarts (direct Role Bindings mutations on `hub-members` return `409 managed_by_default_user_role`). Saving a custom role while the experiment is off returns `412 experiment_disabled`, and saving enforces `CanDelegate`. If a configured custom role is missing, becomes ineligible, or the experiment is disabled at runtime, the `hub-members` binding falls back to `hub-member`, the Hub logs a warning, and `GET /api/v1/admin/server-config` returns `default_user_role_warning`. Users in `admin_emails` are always admins. Switching between `"member"` and `"viewer"` does not affect existing users. It is also the role given to an admin who is removed from `admin_emails`. See [Hub roles](/scion/hosted/ha/permissions/#hub-roles). Seed env: `SCION_SEED_SERVER_AUTH_DEFAULTUSERROLE`. |
| `allow_self_service_merge` | bool | `true` | Allow users to merge duplicate accounts themselves on `/profile/settings` when the `hub.multi_identity` [experiment](/scion/reference/experiments/#server-experiments-with-notes) is enabled. Layer-1 DB-authoritative setting in the `access` section (seed env: `SCION_SEED_SERVER_AUTH_ALLOWSELFSERVICEMERGE`); managed in **Admin → Access Settings → Sign-in** (toggle hidden while `hub.multi_identity` is off). Read live from the database on every self-service merge request: when `false` and `hub.multi_identity` is on, self-service merge endpoints return `403 self_service_merge_disabled` and in-flight merge tickets are blocked; while `hub.multi_identity` is off, they return `404`. Changes are audited and denied to test-admin identities. See [Multi-Identity User Profiles (Admin Guide)](/scion/hosted/single-node/auth/#multi-identity-user-profiles-experimental). |
| `agent_run_scope` | string | `"off"` | How the Hub treats the run an agent token was issued for. Agent tokens carry a `run_id` claim. `"off"` ignores it; `"observe"` compares it with the agent's current run and logs and counts mismatches (metric `scion.hub.agent_token.run_scope`) without refusing any request. Enforcement cannot be selected yet. Read at startup, so a change needs a Hub restart. Environment: `SCION_SERVER_AUTH_AGENTRUNSCOPE`. |
| `agent_run_scope_legacy_until` | string | | RFC 3339 time after which agent tokens issued without a `run_id` claim are no longer accepted by the run check (in `observe` mode, counted as mismatches). Empty means no cut-off. Environment: `SCION_SERVER_AUTH_AGENTRUNSCOPELEGACYUNTIL`. |

### Proxy Auth (`server.auth.proxy`)

Proxy authentication configuration (consulted when `server.auth.mode` is set to `"proxy"`). See [Proxy Auth (Google IAP)](/scion/hosted/ha/auth-proxy-iap/) for the full deployment guide, and [Generic JWT proxy provider](/scion/hosted/ha/auth-proxy-iap/#generic-jwt-proxy-provider) for bespoke auth proxies.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `provider` | string | | Selects the proxy auth provider: `"iap"` or `"jwt"`. |
| `require_trusted_proxy_ip` | bool | `false` | Deprecated; has no effect. The Hub logs a warning at startup when set to `true`. Remove it from settings. |
| `driver_principals` | list | `[]` | Exact emails (no wildcards) of the browser drivers, such as a test-UI service account, that may carry test identity browser sessions through the proxy. A driver principal never gets a hub account: without a test identity session, page navigations and assertion-only API requests get `403` (`driver_principal_has_no_session`), and API requests with its ID token never act as it (`401` or `403`). Startup only; never writable through the settings API and not shown by it. A hub whose `mode` is not `"proxy"` refuses to start with a non-empty list. See [Browser Sessions as Test Identities](/scion/contributing/test-identity-browser-sessions/#iap-fronted-hubs). |
| `driver_token_audience` | string | | The IAP OAuth client ID. On `/api/v1/` requests, a driver's Google ID token with exactly this audience is replaced by the test identity session it carries (only when every condition in the how-to holds). Unset: never replaced. Startup only; never writable through the settings API and not shown by it. |

#### Google IAP Settings (`server.auth.proxy.iap`)

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `audience` | string | | **MANDATORY for IAP.** The expected audience claim (`aud`) in the IAP-signed JWT assertion. Supported formats are Cloud Run native path or GCE/GKE GCLB backend service path. |
| `issuer` | string | `"https://cloud.google.com/iap"` | The expected JWT issuer. Override only for mock/testing setups. |
| `jwks_url` | string | `"https://www.gstatic.com/iap/verify/public_key-jwk"` | The URL to retrieve public keys for signature verification. Override only for testing. |

#### Generic JWT Settings (`server.auth.proxy.jwt`)

Used when `provider` is `"jwt"`. Exactly one key source — `public_key_file`, `jwks_url`, or `jwks_file` — must be set; the Hub refuses to start otherwise.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `header` | string | `"X-Auth-Proxy-JWT"` | HTTP header carrying the signed JWT assertion. |
| `identity_headers` | string[] | | Additional user identity headers set by the front proxy (for example email or user ID headers) to strip before forwarding requests to an agent's exposed port. |
| `algorithm` | string | | **Required.** The single accepted signing algorithm. Must be asymmetric: `RS256`, `RS384`, `RS512`, `ES256`, `ES384`, `ES512`, `PS256`, `PS384`, or `PS512`. |
| `issuer` | string | | If set, must match the JWT `iss` claim. Empty skips issuer validation. |
| `audience` | string | | If set, must be contained in the JWT `aud` claim. Empty skips audience validation. |
| `public_key_file` | string | | Key source: path to a PEM-encoded public key (PKIX, PKCS1, or an X.509 certificate). Loaded once at startup. |
| `jwks_url` | string | | Key source: JWKS endpoint. Keys are cached and refreshed hourly and on an unknown `kid`, with the last-good key set served if the endpoint fails. |
| `jwks_file` | string | | Key source: path to a local JWKS JSON document. Loaded once at startup; keys are matched by `kid`. Changes require a restart. |
| `claims.email` | string | `"email"` | Claim holding the user's email. The claim is required on every token. |
| `claims.subject` | string | `"sub"` | Claim holding the stable subject ID. Falls back to the email when absent. |
| `claims.display_name` | string | `"name"` | Claim holding the display name. |
| `claims.domain` | string | `"hd"` | Claim holding the hosted domain. |

### Transport Auth (`server.auth.transport`)

Transport auth configuration for the platform guard (IAP or Cloud Run invoker). See [Proxy Auth (Google IAP)](/scion/hosted/ha/auth-proxy-iap/) for the full deployment guide.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `mode` | string | `"none"` | Transport auth mode: `none`, `iap`, or `cloudrun_invoker`. |
| `oidc_audience` | string | | OIDC audience for transport tokens. For `iap`: the IAP OAuth client ID. For `cloudrun_invoker`: the Hub URL (auto-derived from `hub.public_url` if empty). |
| `platform_auth_sa` | string | | Dedicated service account the Hub impersonates to mint OIDC ID tokens for agents. This account is never provisioned as a Hub user and is never issued user credentials, even if it signs in. |

#### Agent transport environment variables

When transport auth is configured, the Hub injects these environment variables into agent containers at dispatch time:

| Variable | Description |
| :--- | :--- |
| `SCION_TRANSPORT_TOKEN` | Initial Google OIDC ID token for the transport layer. Bootstrap only: `sciontool init` moves it to `~/.scion/transport-token` and removes it from the child environment. If the file cannot be written, the value stays in the environment and is used until it expires. |
| `SCION_TRANSPORT_TOKEN_FILE` | Set by `sciontool init` for child processes. Path of the transport token file, which every refresh rewrites. |
| `SCION_TRANSPORT_AUDIENCE` | Audience the transport token was minted for. |
| `SCION_TRANSPORT_TOKEN_EXPIRY` | Expiry of the initial token, in RFC 3339 format. Bootstrap only: removed by `sciontool init` together with `SCION_TRANSPORT_TOKEN`. |
| `SCION_TRANSPORT_MODE` | Transport mode (`iap` or `cloudrun_invoker`). Injected alongside the other three transport vars so that in-agent clients can select the correct header placement. |

#### Broker transport configuration

Brokers are long-lived originators that mint their own OIDC tokens (via GKE Workload Identity or ambient GCE SA). Transport settings are configured via environment variables or per-connection credentials-file fields.

**Environment variables** (for containerized brokers):

| Variable | Description |
| :--- | :--- |
| `SCION_TRANSPORT_MODE` | Transport mode: `iap` or `cloudrun_invoker`. |
| `SCION_TRANSPORT_AUDIENCE` | OIDC audience — the custom OAuth 2.0 Client ID (for `iap`) or Hub URL (for `cloudrun_invoker`). |

**Credentials-file fields** (per hub connection, in `~/.scion/hub-credentials/<name>.json`, persisted by `scion runtime-broker register` or `scion runtime-broker join`):

| Field | Type | Description |
| :--- | :--- | :--- |
| `transportMode` | string | Transport mode: `iap` or `cloudrun_invoker`. |
| `transportAudience` | string | OIDC audience for the transport token. |

Environment variables override credentials-file values. Per-connection credentials-file fields support the multi-hub scenario where each hub has a different IAP OAuth client ID.

### OAuth (`server.oauth`)

OAuth provider credentials.

```yaml
server:
  oauth:
    web:
      google: { client_id: "...", client_secret: "..." }
      github: { client_id: "...", client_secret: "..." }
    cli:
      google: { client_id: "...", client_secret: "..." }
```

### Storage (`server.storage`)

Backend for storing templates, skills, harness configs, artifacts, and transfer bundles. All keys are Layer-0 (restart required).

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `provider` | string | `"local"` | Storage provider: `local`, `gcs`, or `s3`. When `bucket` is non-empty and `provider` is unset or `local`, the Hub defaults the provider to `gcs`. Env: `SCION_SERVER_STORAGE_PROVIDER`. CLI: `--storage-provider`. |
| `bucket` | string | `""` | Object storage bucket name (GCS or S3, no scheme prefix). Env: `SCION_SERVER_STORAGE_BUCKET`. CLI: `--storage-bucket`. |
| `local_path` | string | `""` | Local directory for `local` storage. Env: `SCION_SERVER_STORAGE_LOCALPATH`. CLI: `--storage-dir`. |
| `region` | string | `""` | Cloud region for S3-compatible storage (e.g. `us-east-1`, `auto`). Required for AWS S3 when `endpoint` is unset (or set `AWS_REGION`); defaults to `us-east-1` when a custom `endpoint` is configured. Env: `SCION_SERVER_STORAGE_REGION`. |
| `endpoint` | string | `""` | Custom `http://` or `https://` endpoint URL for S3-compatible storage (e.g. MinIO, Cloudflare R2, Ceph RGW). Must include a host and no embedded credentials, query string, or fragment. Env: `SCION_SERVER_STORAGE_ENDPOINT`. |
| `force_path_style` | bool | `false` | Force path-style addressing (`https://<endpoint>/<bucket>/<key>`) for S3-compatible storage. Env: `SCION_SERVER_STORAGE_FORCEPATHSTYLE` (or `SCION_SERVER_STORAGE_FORCE_PATH_STYLE`). |

**Hosted fail-closed behavior:** On a hosted Hub (`--hosted` / `server.mode: hosted`) with `bucket` configured, or on any hosted HA Hub, remote storage initialization failures (missing bucket, credential resolution error, unsupported provider, or client initialization failure) **fail closed** and abort Hub startup rather than falling back to local filesystem storage. Non-hosted Hubs still log a warning and fall back to `local_path` (`--storage-dir`) and then `~/.scion/storage`.

Static S3 credentials are never placed in `settings.yaml`. The Hub checks its `SecretBackend` at Hub scope for `S3_ACCESS_KEY_ID` and `S3_SECRET_ACCESS_KEY` (failing closed if only one is set) and otherwise uses the AWS SDK v2 default credential chain (`AWS_ACCESS_KEY_ID` / `AWS_SECRET_ACCESS_KEY`, IRSA, Pod Identity, EC2 IMDS, or shared AWS config). See [S3-Compatible Object Storage](/scion/hosted/ha/object-storage-s3/) for AWS S3, MinIO, Cloudflare R2, and Helm examples.

### Secrets (`server.secrets`)

Backend for managing encrypted secrets. The `local` backend is read-only and rejects secret write operations. Configure `gcpsm` to enable full secret management.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `backend` | string | `"local"` | Secrets backend: `local` or `gcpsm`. The `local` backend rejects writes; use `gcpsm` for production. |
| `gcp_project_id` | string | | GCP Project ID for Secret Manager. Required when `backend` is `gcpsm`. |
| `gcp_credentials` | string | | Path to GCP service account JSON or the JSON content itself. Optional if using Application Default Credentials. |
| `gcp_replication_locations` | list of strings | `[]` | GCP regions for user-managed secret replication (e.g. `["us-east1", "europe-west1"]`). When non-empty, secrets are created with user-managed replication restricted to these regions instead of automatic global replication. Required for GCP orgs enforcing `constraints/gcp.resourceLocations`. See [User-Managed Replication Locations](/scion/hosted/user/secrets/#user-managed-replication-locations). |

### Project Storage (`server.project_storage`)

The one storage block of a Hub and its Runtime Brokers. `backend` places the workspace **and** the shared directories of every project, with one value for both. `homes` places agent home directories, and is the only per-data-class choice. The block replaces [`server.workspace_storage`](#workspace-storage-serverworkspace_storage), [`server.shared_dir_storage`](#shared-directory-storage-servershared_dir_storage) and [`server.home_storage`](#agent-home-storage-serverhome_storage), which are deprecated and will be removed in a later release (see [Migrating from the deprecated blocks](#migrating-from-the-deprecated-blocks)).

```yaml
server:
  project_storage:
    backend: nfs        # local | nfs | cloudrun-volume | gke-shared-volume
    homes: local        # local | nfs (nfs needs backend nfs)
    nfs:
      mount_root: /mnt/scion-nfs
      subpath_root: projects
      shares:
        - id: shared
          server: 10.0.0.2
          export: /scion-projects
          pv_name: scion-projects-pvc
```

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `backend` | string | `"local"` | Where workspaces and shared directories live: `"local"` (node-local directories), `"nfs"` (an NFS export), `"cloudrun-volume"` (a Cloud Run platform-managed volume) or `"gke-shared-volume"` (a GKE shared CSI-backed PVC). Names are case-sensitive. |
| `homes` | string | `"local"` | Where agent home directories live: `"local"` (in the pod, or on the broker host) or `"nfs"` (on the `nfs` share of this block). `"nfs"` needs `backend: nfs`. See [Agent home storage](#agent-home-storage-serverhome_storage). |
| `nfs.*` | object | | The NFS block, with the same fields and defaults as [`server.workspace_storage.nfs`](#workspace-storage-serverworkspace_storage): `mount_root`, `mount_options`, `auto_mount`, `uid`, `gid`, `storage_class`, `subpath_root` and `shares` (`id`, `server`, `export`, `pv_name`). Used when `backend` is `"nfs"`. |
| `cloudrun_volume.*` | object | | `volume_name` and `subpath_root`, as in [`server.workspace_storage.cloudrun_volume`](#workspace-storage-serverworkspace_storage). Used when `backend` is `"cloudrun-volume"`. |
| `gke_shared_volume.*` | object | | `volume_name`, `pv_claim_name` and `subpath_root`, as in [`server.workspace_storage.gke_shared_volume`](#workspace-storage-serverworkspace_storage). Used when `backend` is `"gke-shared-volume"`. |
| `homes_options.*` | object | | The operational knobs of agent homes, with the meaning and defaults they had under `server.home_storage`: `leaf` (`pod`), `stop_grace_seconds` (`30`), `termination_wait_seconds` (`15`), and `skeleton_max_bytes` (`268435456`). See [Agent home storage](#agent-home-storage-serverhome_storage). |

The operational content of the deprecated sections still applies to the same fields under `server.project_storage`: [startup validation](#startup-validation) of the backend blocks, [subpath_root](#subpath_root), [NFS mounts on the Runtime Broker](#nfs-mounts-on-the-runtime-broker), [NFS workspaces on Kubernetes](#nfs-workspaces-on-kubernetes), [cleanup on project delete](#cleanup-on-project-delete), the [503 safety gate](#ephemeral-storage--503-safety-gate), [agent groups on NFS shared directories](#agent-groups-on-nfs-shared-directories) and the `cloudrun` runtime's need for the `nfs` backend. For deployment patterns covering canonical-writer NFS exports (`all_squash` + setgid), per-host service UID/GID alignment, scoped git trust, and the `.scion-export-owner` health check, see [Shared Project Storage](/scion/hosted/ha/shared-project-storage/).

#### Where each data class lives

| `backend` | Workspaces | Shared directories |
| :--- | :--- | :--- |
| `local` | Node-local | Node-local, next to the project's local config |
| `nfs` | `<mount_root>/<share id>/<subpath_root>/<project id>/...` on the export | `<subpath_root>/<project id>/shared-dirs/<name>` on the same export, on every runtime, including Docker and Podman |
| `cloudrun-volume`, `gke-shared-volume` | `<subpath_root>/<project id>/...` on the volume | `<subpath_root>/<project id>/shared-dirs/<name>` on the same volume |

- **Docker and Podman follow the backend.** With `backend: nfs`, shared directories are bind-mounted from the export on Docker and Podman too. Before this block existed, a broker with `server.workspace_storage.backend: nfs` and no `server.shared_dir_storage` kept Docker shared directories node-local; that is no longer the case. For shared directories already on node-local disk: the Hub's `project-storage-migrate` maintenance migration (Admin → Maintenance, or `POST /api/v1/admin/maintenance/migrations/project-storage-migrate/run`; run it with `dryRun` first) moves the Hub's own trees (and moves stopped (`stopped` or `halted`, not running or `error`) Cloud Run agents' legacy `agents/<agent id>/{home,secrets}` directories on the workspace share into the unified `<subpath_root>/<project id>/agents/<slug>/{home-,secrets-}<agent id>` layout under the project's provisioning locks; running agents are deferred and a Cloud Run agent whose legacy home has not yet been moved is refused at start); each Runtime Broker moves its own node-local shared dirs (`~/.scion/project-configs/<slug>__<id8>/shared-dirs/<name>`) into `<ProjectRoot>/shared-dirs/<name>` on the share on its first start after upgrade with its shared-dir layout on the share (copy-only, never overwriting; the source is kept as `<name>.migrated-<ts>`).
- **Hub-seeded `.scion` on the share, broker-local agent state.** On a shared backend (`nfs`, `cloudrun-volume`, `gke-shared-volume`), the Hub seeds `<ProjectRoot>/.scion` (`project-id`, `project-slug`, and where applicable `settings.yaml`) at project create, clone, and register for per-agent git projects (`clone-per-agent` and `empty-per-agent`) as well as Hub-managed and shared-workspace projects (and provisions `<ProjectRoot>/workspace` at Hub-managed project create). The Runtime Broker runs Hub-managed projects from `<ProjectRoot>` (`<subpath_root>/<project id>`) and reads `<ProjectRoot>/.scion`, while keeping every agent's state directory (`agent-info.json`, local Agent home copy, worktree state) broker-local under `~/.scion/project-configs/<slug>__<id8>/.scion/agents` (falling back to `~/.scion/projects/<slug>/.scion/agents` for pre-upgrade agents). With `backend: nfs`, `clone-per-agent` and `empty-per-agent` workspaces live on the share at `<subpath_root>/<project id>/agents/<slug>/workspace` on Kubernetes and on the local container runtimes (Docker, rootful Podman and Apple `container`, which bind-mount that directory from the Runtime Broker's mount of the share; rootless Podman does not support NFS workspace storage), and a workspace path requested for such a `clone-per-agent` agent (`--workspace`) is ignored. On Docker, Podman, and Apple `container`, the NFS container bind check (`nfsBindScope`) admits only the project workspace (`<subpath_root>/<project id>/workspace`) or, for `clone-per-agent` and `empty-per-agent` on the shared layout, the starting agent's own existing workspace (`<subpath_root>/<project id>/agents/<slug>/workspace`), as a clean absolute path with no `..` and no symbolic links below the share mount point; another agent's workspace, `agents/` itself, or any nested path is refused. On Cloud Run Instances (the `cloudrun` runtime), `clone-per-agent` workspaces also live on the share. An agent created before its project moved to the shared layout, whose workspace is not in its directory on the share and whose broker-local workspace holds files other than `.scion` and `.scion-volumes`, is refused at start on a local container runtime with `409` (if the broker-local workspace holds only `.scion` and `.scion-volumes`, start on the share proceeds): the Runtime Broker log names the workspace, and deleting the agent removes it, so move any work out first, then recreate the agent. Agent homes on the shared export use one path shape across Kubernetes and Cloud Run: `<subpath_root>/<project id>/agents/<slug>/home-<agent id>`.
- **Volume backends open the shared-directory write gate.** Because `cloudrun-volume` and `gke-shared-volume` put shared directories on the volume, a Cloud Run Hub accepts shared-directory writes on those backends. A Cloud Run Hub without a shared backend refuses them with `503` and error code `shared_dir_writes_unavailable`, whose message names `server.project_storage`.
- **Removing a shared directory deletes it.** Removing a shared directory declaration deletes its directory on the shared backends, as it does on local disk.
- **Node-local directories are volumes.** A directory that must stay on the node, such as a build cache, is an ordinary `volumes:` entry on a profile, harness config or template, not a storage backend.

#### Configuration source (Layer-0)

`server.project_storage` is a [Layer-0](#layer-0--bootstrap-file--env-only) setting. The Hub and every Runtime Broker read it from their own global `settings.yaml` at startup; the Hub also reads `SCION_SERVER_PROJECT_STORAGE_*` environment variables. It is never read from the database or from a project's settings. On a workstation Hub, a `PUT /api/v1/admin/server-config` body that sets `server.project_storage` writes it into `settings.yaml` and lists the key in the response's `reload.requires_restart`; a hosted Hub refuses it with `422` (see [Layer-0 edits by deployment mode](/scion/reference/admin-settings/#layer-0-edits-by-deployment-mode)). The admin UI has no field for it. Either way, a change needs a restart. Configure the same block on the Hub and on every Runtime Broker that serves its hub-native projects (see [Layout identity check](#layout-identity-check)).

#### Validation

The Hub refuses to start, and `scion config validate` reports an error, when the conditions below hold. The error names the field at fault. `scion config migrate` still converts a file whose storage block breaks a [field rule](#field-rules), and reports each such field as a warning, so that you can fix the converted file.

A Runtime Broker with an invalid block still starts, so that you can stop and delete its existing agents, but it has no storage. It does not fall back to the local layout. It logs the error at startup and refuses every agent create, start and restart with `422` and error code `storage_invalid`, naming the fields at fault. Its `GET /healthz` status is `degraded`, with the check `project_storage: unavailable`. Its storage descriptor is marked invalid, so the Hub also refuses shared-mode dispatches to it (see [Layout identity](#layout-identity-check)). Stop, delete, logs and status keep working. Fix the block and restart the broker.

On a workstation Hub, the admin settings API (`PUT /api/v1/admin/server-config`) checks a storage block by the same rules before it writes anything. It refuses an invalid block with `422` (`validation_error`), and the error's `details.errors` lists each field with its rule. Nothing is written, and nothing is reported as needing a restart.

- `server.project_storage` is set together with any of `server.workspace_storage`, `server.shared_dir_storage` or `server.home_storage`. Exactly one storage block configures a deployment; the error names the blocks to remove.
- the backend block is invalid, by the same rules as [`server.workspace_storage`](#startup-validation), reported under `server.project_storage`;
- a field of the selected backend block breaks one of the [field rules](#field-rules) below;
- `homes` is not `local` or `nfs`, or is `nfs` while `backend` is not `nfs`;
- a `homes_options` value is invalid;
- (Hub) the Hub cannot build its storage layout: for example, the share's host base is not an absolute path, because `nfs.mount_root` is empty or relative. The Hub serves files from its own mount, so it refuses to start rather than refuse every shared-directory request later;
- (Hub) the global settings file, in any format, has a storage block key (`project_storage`, `workspace_storage`, `shared_dir_storage` or `home_storage`) as a parsed mapping key, but the block was not loaded: for example a block not under `server:`, a missing `schema_version: "1"`, or a server section that fails to decode. The Hub refuses to fall back to the local backend. A comment, or a key such as `shared_dir_storage_class` that only contains the name, never triggers this.

#### Field rules

These rules apply to the backend block that `backend` selects. They apply to a block synthesized from the deprecated blocks too, and its errors name the deprecated keys.

| Field | Rule |
| :--- | :--- |
| `nfs.mount_root` | An absolute, clean path (no trailing `/`, no `.` or `..` components). |
| `nfs.shares[].id` | Required, at most 63 bytes, and unique. It is used as one directory name under `mount_root`, so it must not contain `/`, `\`, whitespace, NUL or control characters, and must not be `.` or `..`. Existing ids such as `scion-hub1` stay valid. |
| `nfs.shares[].server` | Required. An IPv4 address or an RFC 1123 hostname. No leading `-`, whitespace, `,` or `/`. IPv6 literals are not supported. |
| `nfs.shares[].export` | Required. An absolute, clean path of at most 1024 bytes, without `..` components, whitespace, `,` or NUL. |
| `nfs.mount_options` | Comma-separated options. Each is a lower-case name (letters, digits, `_`), optionally followed by `=` and a value made of letters, digits and `._:/+-`. Empty options are not allowed. `suid` and `dev` are refused, as is `nosuid`, `nodev` or `rw` with a value. Mount options are hardened separately. |
| `nfs.shares[].pv_name`, `nfs.storage_class`, `gke_shared_volume.pv_claim_name` | Empty, or a DNS-1123 subdomain: lower-case letters, digits, `-` and `.`, at most 253 bytes. |
| `cloudrun_volume.volume_name`, `gke_shared_volume.volume_name` | One directory name, by the same rule as `nfs.shares[].id`. |
| `subpath_root`, `nfs.uid`, `nfs.gid` | As described for [`server.workspace_storage`](#startup-validation). |

For the shared-directory export of a transitional split (see below), `server` and `export` are optional, because that export is never mounted by the broker. If you set them, they must follow the same rules.

#### Migrating from the deprecated blocks

Without `server.project_storage`, the Hub and the Runtime Brokers synthesize it from the deprecated blocks at startup:

- `server.workspace_storage` gives `backend` and the backend blocks.
- `server.home_storage.backend` gives `homes`; its other fields give `homes_options`.
- `server.shared_dir_storage` decides where shared directories go:
  - `nfs` on the same tree as the workspace (same NFS server, export and `subpath_root`): nothing changes.
  - `nfs` while the workspace is not on `nfs`: shared directories (and `nfs` homes) stay on the `shared_dir_storage` export and workspaces stay where they are. This transitional split exists only for synthesized configurations; it cannot be written as a `server.project_storage` block.
  - `local` while the workspace is on `nfs`: shared directories are now placed on the export with the workspace, and a warning says so.
  - unset while the workspace is on `nfs`: shared directories follow the workspace onto the export on every runtime (Docker, Podman and Apple agents kept them node-local before), and a warning says so. For existing data: the Hub's `project-storage-migrate` maintenance migration (Admin → Maintenance, or `POST /api/v1/admin/maintenance/migrations/project-storage-migrate/run`; run it with `dryRun` first) moves the Hub's own trees; each Runtime Broker moves its own node-local shared dirs into `<ProjectRoot>/shared-dirs/<name>` on the share on its first start after upgrade with its shared-dir layout on the share (copy-only, never overwriting; the source is kept as `<name>.migrated-<ts>`).
  - unset, or `local`, while the workspace is on `cloudrun-volume` or `gke-shared-volume`: shared directories stay where they are today (their own claims on Kubernetes) until `server.project_storage` is written. The Hub then treats them as non-durable, so a Cloud Run Hub refuses shared-directory writes with `503`. Writing the block moves shared directories onto the volume, and **the contents of the existing per-directory claims are not moved automatically**. While such a claim still exists, every agent start that now places that directory on the volume returns a warning naming the claim. Scion never deletes those claims.

Every synthesis logs a startup warning that names the deprecated blocks in use and prints the exact `server.project_storage` block to write, with defaults filled in. The Hub's `project_storage_config` health check reports `degraded` until the block is written. For the transitional split, the printed block is `backend: nfs` on the shared-directory export: writing it moves workspaces onto the export too, because one backend places both.

Synthesis is refused, and startup fails, only when the deprecated blocks are ambiguous:

- `workspace_storage` and `shared_dir_storage` are both `nfs` but name different trees (a different NFS server or export, or a different `subpath_root`; the share id and `mount_root` are host-local naming and may differ). One storage block places both, so choosing either would hide the other's data. Move one tree onto the other's share, then write `server.project_storage` naming it.
- `home_storage.backend` is `nfs` but neither `workspace_storage` nor `shared_dir_storage` is `nfs`, so there is no share for the homes.

For example, a deployment with workspaces and shared directories on the same export and the broker home leaf:

```yaml
# Before (deprecated)
server:
  workspace_storage:
    backend: nfs
    nfs:
      mount_root: /mnt/scion-nfs
      shares:
        - id: shared
          server: 10.0.0.2
          export: /scion-projects
          pv_name: scion-projects-pvc
  shared_dir_storage:
    backend: nfs
    nfs:
      mount_root: /mnt/scion-nfs
      shares:
        - id: shared
          server: 10.0.0.2
          export: /scion-projects
          pv_name: scion-projects-pvc
  home_storage:
    leaf: broker
```

```yaml
# After
server:
  project_storage:
    backend: nfs
    nfs:
      mount_root: /mnt/scion-nfs
      shares:
        - id: shared
          server: 10.0.0.2
          export: /scion-projects
          pv_name: scion-projects-pvc
    homes_options:
      leaf: broker
```

Remove all three deprecated blocks in the same edit, on the Hub and on every Runtime Broker, and restart. Check the edited file with `scion config validate`. For data that the new block places elsewhere, such as hub-local workspaces and node-local shared directories: the Hub's `project-storage-migrate` maintenance migration (Admin → Maintenance, or `POST /api/v1/admin/maintenance/migrations/project-storage-migrate/run`; run it with `dryRun` first) moves the Hub's own trees; each Runtime Broker moves its own node-local shared dirs into `<ProjectRoot>/shared-dirs/<name>` on the share on its first start after upgrade with its shared-dir layout on the share (copy-only, never overwriting; the source is kept as `<name>.migrated-<ts>`). No `scion` CLI command runs this migration; see [Maintenance Panel Operations](/scion/hosted/single-node/hub-server/).

#### Removing a shared directory deletes its data

Removing a shared-directory declaration through the Hub deletes that directory and its contents on a shared backend (`nfs`, `cloudrun-volume`, `gke-shared-volume`, and the shared-directory export of the transitional split). The deletion uses the same confined, symlink-refusing walk as project deletion. The local backend is unchanged: the local directory is deleted, as before. The Required `scratchpad` cannot be removed while `project_defaults.default_scratchpad` is on (`409`).

#### Removed storage overrides

Storage placement is no longer chosen per runtime, per profile, per instance, per shared directory or per agent. These keys are removed:

- `shared_dir_storage_backend` and `shared_dir_storage_backends` on `runtimes.<name>`, `profiles.<name>` and `server.broker.instances[].runtime_target`;
- `home_storage_backend` and `home_storage_leaf` on the same three places.

Settings validation (`scion config validate`), the Hub admin settings API (`PUT /api/v1/admin/server-config`) and Runtime Broker instance loading reject them with an error that names the key, `server.project_storage` and `volumes:`.

Startup reports them and agent start refuses them:

- **Startup reports.** When the settings file, or the runtimes and profiles stored in the Hub, still carry one of these keys on `runtimes.<name>` or `profiles.<name>`, the Hub, the Runtime Broker and a flat host log an error at startup that names each key, where it was found and the migration below. The process keeps running. The Hub's `storage_overrides` health check reports `degraded`, a Runtime Broker's `/healthz` reports `storage_overrides`, and `GET /api/v1/admin/server-config` lists the messages in `storage_override_errors`. A fix to the Hub's stored settings clears the Hub's entry when it is saved; the Hub reads the settings file at startup, so a fix there clears its entry when the Hub restarts. A Runtime Broker re-reads its settings within 30 seconds.
- **Agent start refuses.** The Runtime Broker refuses to start an agent whose profile, or that profile's runtime entry, carries one of these keys. The refusal comes before anything is created, with `422` and error code `storage_migration_required`. Agents of other profiles start normally. An agent whose shared-directory backend record from an earlier version (`shared-dir-storage.json`, or the `.retired` copy of it) pins shared directories to `nfs` is refused the same way while the shared-directory layout is not shared. The record is kept. If that data was copied elsewhere or is deliberately left behind, removing the record lets the agent start on the current layout.

To migrate a `shared_dir_storage_backend: nfs` override, edit the settings and remove the key:

- set `server.shared_dir_storage.backend: nfs` (transitional: shared directories of every runtime then use that export, and workspaces stay where they are), or
- write `server.project_storage` with `backend: nfs` (this also moves workspaces onto the export).

Check `shares[0].pv_name` and `subpath_root` against the live export. Kubernetes agents mounted that claim at `<subpath_root>/<project id>/shared-dirs/<name>`, so these two decide where the existing shared-directory data is. Keep `shares[0].server` and `export` accurate as well. For a `home_storage_backend: nfs` override, set `server.home_storage.backend: nfs` (or `homes: nfs` in `server.project_storage`). Then run `scion config validate`. Stored runtimes and profiles are edited in the Hub admin settings; a save drops the removed keys.

Agents no longer record their own shared-directory backend, and the operation that changed an agent's recorded shared-directory backend is removed. For a node-local directory, use a `volumes:` entry instead.

#### Layout identity check

Every Runtime Broker reports its storage layout in its heartbeat descriptor: the backend, for `nfs` the share server, export, `subpath_root` and the export identity marker, and `homes`. When the Hub's own backend is shared (not `local`), it compares a broker's report with its own layout:

- **Dispatch refusal**: the Hub refuses to dispatch an agent of a hub-native project in the shared-plain or worktree-per-agent sharing mode to a broker whose layout disagrees, with `409` and a message naming each differing field (for example `nfs export: differs`) and asking for the same `server.project_storage` on the broker. The refusal never includes the configured values; `details.storageLayoutDiff` lists the field names. The hub log has the full values. A broker that reports no layout (an older version) is refused the same way; upgrade it. Linked projects, which the broker provides from its own path, and per-agent workspace modes are not checked.
- **Health**: the admin health summary shows the differences as `layout_mismatch` in the broker's storage entry and counts the broker as a problem. A hub admin sees the values on both sides; any other reader sees the differing fields by name only.
- **Broker records**: `GET /api/v1/runtime-brokers` and `GET /api/v1/runtime-brokers/{id}` include the NFS server, export, subpath root and export identity marker, and the volume claim, of a broker's storage descriptor for hub admins only (and for the broker reading its own record). Other readers see the backend, homes and share health; the value fields are omitted and the descriptor carries `redacted: true`. The project registration response follows the same rule for the linked broker. Agent-move refusals between brokers on different exports also name the differing fields only.

### Workspace Storage (`server.workspace_storage`)

:::caution[Deprecated]
`server.workspace_storage` is deprecated and will be removed in a later release. Write [`server.project_storage`](#project-storage-serverproject_storage) instead: its `backend`, `nfs`, `cloudrun_volume` and `gke_shared_volume` fields are the fields below, and they place shared directories as well as workspaces. Until you write it, this block is [synthesized](#migrating-from-the-deprecated-blocks) into it; setting both refuses startup. The field descriptions and the operational notes in this section apply to both blocks.
:::

Configures the backend and mount settings for storing and managing agent workspaces. This is a critical setting for high-availability deployments where multiple Hub and Broker replicas need shared, durable access to project workspaces.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `backend` | string | `"local"` | Storage backend pivot: `"local"` (node-local directories), `"nfs"` (Network File System mounts), `"cloudrun-volume"` (Cloud Run platform-managed volume mounts), or `"gke-shared-volume"` (GKE shared CSI-backed PVC mounts). Names are case-sensitive; any other value stops the Hub at startup. |
| `nfs.mount_root` | string | | The host base directory under which NFS exports are mounted. If it is a symlink, the Runtime Broker resolves it, so the share paths that the `nfs_mounts` check of `GET /healthz` and `scion doctor` report are under the resolved directory, not the configured one. |
| `nfs.mount_options` | string | `"vers=3,hard,nconnect=4,_netdev"` | Standard mount options passed to the `mount.nfs` utility. The broker always adds `nosuid,nodev` as the last options; they cannot be turned off. |
| `nfs.auto_mount` | boolean | `false` | Whether the Runtime Broker mounts the shares itself. See [NFS Mounts on the Runtime Broker](#nfs-mounts-on-the-runtime-broker). Requires the broker to run as root. |
| `nfs.uid` | integer | `1000` | Node-independent owner UID for NFS-backed workspace trees to ensure consistent container write permissions. Ignored by the Kubernetes runtime, where agents always run as uid `1000`; when it is set to another value, the broker logs a warning the first time an agent starts on Kubernetes with that value in each broker process, so it appears again after a broker restart. Must be between 0 and 4294967294; 0 or unset means `1000`. |
| `nfs.gid` | integer | `1000` | Node-independent owner GID for NFS-backed workspace trees. Must be between 0 and 4294967294; 0 or unset means `1000`. |
| `nfs.storage_class` | string | | The Kubernetes StorageClass name used to dynamically allocate volumes on GKE. |
| `nfs.subpath_root` | string | `"projects"` | The base folder within the share for project workspaces. See [subpath_root](#subpath_root). |
| `nfs.shares` | list of objects | `[]` | List of NFS share objects. Each share requires: `id` (stable ID), `server` (IP address or hostname), `export` (exported path, e.g., `/scion-workspaces`), and optional `pv_name`. With `pv_name`, Kubernetes pods mount that PersistentVolumeClaim by `subPath`. Without it, they mount each directory as an inline `nfs` volume of its server path, with no NFS mount options, and the Runtime Broker must have the export mounted writably to create each directory first; see [Inline NFS volumes](/scion/hosted/ha/kubernetes/#inline-nfs-volumes-no-pv_name). |
| `cloudrun_volume.volume_name` | string | | **Required** when `backend` is `"cloudrun-volume"` (the settings schema checks this only for the selected backend). The name of the platform volume declared in the Cloud Run service specification. The Hub resolves workspaces under `/mnt/<volume_name>`, so the service must mount the volume at exactly that path; see the [Cloud Run volume example](/scion/hosted/ha/setup-gcp/#3d-deploy-the-hub-to-cloud-run) in the GCP HA setup guide. If it is missing or empty, the Hub refuses to start. |
| `cloudrun_volume.subpath_root` | string | `"projects"` | Sub-directory prefix within the Cloud Run volume. See [subpath_root](#subpath_root). |
| `gke_shared_volume.volume_name` | string | | **Required** when `backend` is `"gke-shared-volume"`; if it is missing or empty, the Hub refuses to start. The K8s volume name referencing the persistent volume claim (PVC). **The pod spec must mount that volume at `/mnt/<volume_name>`**: the Hub derives every workspace path from it, and a pod that mounts the PVC elsewhere fails readiness (`GET /readyz` returns `503`) rather than writing workspaces to ephemeral container storage. |
| `gke_shared_volume.pv_claim_name` | string | | The name of the GKE-managed PVC bound to the shared storage backend (e.g. Filestore). |
| `gke_shared_volume.subpath_root` | string | `"projects"` | Sub-directory prefix within the GKE volume. See [subpath_root](#subpath_root). |

:::note[Kubernetes runtime and `gke-shared-volume`]
The Hub keeps project files on a `gke-shared-volume` backend, but the `kubernetes` runtime does not mount it into agent pods yet: agent workspaces get an `emptyDir` volume and are lost when the Pod is deleted. The agent runtime logs a warning the first time an agent starts this way in each of its processes. Use `backend: nfs` for persistent agent workspaces on Kubernetes. See [Stopping, Starting and Restarting Agents](/scion/hosted/ha/kubernetes/#stopping-starting-and-restarting-agents) and [ptone/scion#1075](https://github.com/ptone/scion/issues/1075).
:::

:::note[Cloud Run runtime needs `nfs`]
The `cloudrun` runtime (Cloud Run Instances) only works with the `nfs` backend, backed by a Filestore share. It mounts the agent's workspace, home, and project shared directories (`<subpath_root>/<project id>/shared-dirs/<name>`, at `/scion-volumes/<name>` or `<workspace>/.scion-volumes/<name>` when `in_workspace` is set) from that share, and has no other way to provide them. Set `backend` to `"nfs"`, put the Filestore share's `server` and `export` in `nfs.shares[0]`, and mount the export on the Runtime Broker under `nfs.mount_root`, because the broker provisions workspaces and shared-directory leaves on the share. In `clone-per-agent` mode each agent mounts its own workspace directory on the share (`<subpath_root>/<project id>/agents/<slug>/workspace`, cloned inside the container on first start by `sciontool init`) rather than the shared `<subpath_root>/<project id>/workspace` checkout. With any other backend, or none, agent start on the `cloudrun` runtime fails right away with an error that says this, before any instance is created. The runtime's own `cloudrun.nfs_server` and `cloudrun.nfs_export` settings are optional. If you set them, they must match `nfs.shares[0]`. This does not apply to the `cloudrun-sandbox` runtime.
:::

:::note[Agent home and Hub credential on `cloudrun`]
On the `cloudrun` runtime the agent's home is always the agent's own home directory on the share (`<subpath_root>/<project id>/agents/<slug>/home-<agent id>`), mounted at `/home/<user>`, whatever `homes` is set to. At every start, before the instance is created or started, the Runtime Broker provisions the Agent home onto that directory through its own mount of the share (using a confined tree copy bounded at `4096` entries, `64 MiB`, and `32` directory levels; symbolic links, special files, and regular files with more than one hard link in the source are skipped without following links), so the Agent home sits at rest on the share. Files already in that directory that the broker does not provision are kept. A symbolic link there at a path the broker provisions is replaced, and its target is left untouched; any other entry of the wrong type at such a path (for example a directory where the broker provisions a file) makes the start fail until it is removed from the share. `project_storage.homes` does not apply to the `cloudrun` runtime: a broker with it set logs a warning at start, and `scion doctor` shows the same warning. `scion doctor` also runs a `Cloud Run Instance Service Account (actAs)` check (`iam.serviceAccounts.actAs` on `cloudrun.service_account`; the caller needs `roles/iam.serviceAccountUser` on that service account even when it is the Hub's own service account). Existing agents get the provisioned home at their next start. Only Runtime Broker hosts should mount the export. The harness credentials are never written to the share: they travel in the instance's staged secrets, and the instance keeps them (`SCION_HARNESS_SECRETS_DIR`), and the harness outputs (`SCION_HARNESS_OUTPUTS_DIR`), on a `16Mi` in-memory volume (`scion-mem`). The agent's Hub credential reaches the instance in its staged secrets (`SCION_HUB_TOKEN_STAGED`), alongside the agent's file secrets, and never as an environment variable of its own or in the command line. `sciontool init` writes it to `~/.scion/scion-token` (mode `0600`, owned by the agent user) in that home and removes it when the agent exits cleanly or is stopped (`EROFS` on read-only mounts inside the home during chown is logged at debug). After a crash, or when the instance is killed without a graceful stop, the file stays in the home until a later start replaces it or the agent is deleted; on a restart `sciontool init` keeps the file when it holds a more recently issued credential than the instance's staged one. The staged secrets, harness credentials included, are part of the Cloud Run instance's specification, so limit `run.*` read access on agent resources (for example `run.instances.get` and `run.services.get`) to operators. If the instance gets no usable credential, `sciontool init` logs an error naming what is missing (the credential, or the agent ID) instead of reporting the agent as hub-connected.
:::

#### Startup validation

The Hub checks `workspace_storage` (or the backend fields of `project_storage`) when it starts, and refuses to start with an error naming the bad field when:

- `backend` is not one of the four names above;
- `backend` is `"nfs"` and `nfs.shares` is empty;
- `backend` is `"cloudrun-volume"` or `"gke-shared-volume"` and the matching `volume_name` is missing or empty;
- the selected backend's `subpath_root` is invalid (see below).

A Runtime Broker that runs without the Hub does not refuse to start. If the block is invalid by these rules or by the [field rules](#field-rules), including an incomplete `nfs` block or an invalid `subpath_root` (values such as `projects/` or `./projects`, which earlier versions accepted and normalized, are invalid), the broker logs the error, skips its NFS mount checks and refuses every agent start, as described under [Validation](#validation).

The Hub's readiness check (`GET /readyz`) and its Cloud Run write guard still apply as further safeguards. A volume backend without a mount point fails readiness, and blocks workspace writes on Cloud Run.

#### subpath_root

`subpath_root` is the directory inside the share or volume that holds project trees, at `<subpath_root>/<project-id>/...`. It defaults to `"projects"` for every backend, and for the deprecated `shared_dir_storage.nfs`. It must be a clean relative path: no leading `/`, no `.` or `..` components, no empty components and no trailing `/`. If a value is not clean, the error names the clean value to use instead (for example `projects` for `projects/`). It may have several components, for example `team/projects`. The Cloud Run runtime's NFS export paths use the same `nfs.subpath_root`.

#### NFS Mounts on the Runtime Broker

When `backend` is `nfs`, the Runtime Broker reads this block from its global `settings.yaml` (never from project settings) and checks each share at `<mount_root>/<share id>`. The block must follow the [field rules](#field-rules): an absolute `mount_root`, and for every share a unique single-segment `id`, a `server` (a hostname or an IPv4 address), and an absolute `export`. If the block is invalid, the broker logs a warning, skips NFS handling and refuses agent starts (see [Validation](#validation)). With any other backend, the broker does no NFS handling at all.

- **`auto_mount: false` (default)**: The Runtime Broker only checks. It reads the host mount table (`/proc/mounts`) to confirm each share is mounted from the expected `server:export` with the `nosuid` and `nodev` options, at startup and then every minute. It never mounts or unmounts anything and never refuses agent creation on the `/proc/mounts` check alone. Mount each export on the host yourself with `nosuid,nodev`, for example with `/etc/fstab`. A share mounted without them is reported unhealthy (reason `mount_flags`), and agent creation, start and restart on a Docker, Podman or Apple runtime are refused with `503` (`nfs_unavailable`) until it is remounted with them.
- **`auto_mount: true`**: The Runtime Broker mounts missing shares in the background, and remounts a share that is mounted from the wrong source. Every mount it makes carries `nosuid,nodev` as its last options. A share mounted from the expected source without them is remounted in place (`mount -o remount,nosuid,nodev`); containers already running keep their current mount until they restart. The Runtime Broker must run as root: if it does not, it logs a warning at startup and only checks, without running `mount`. If the Runtime Broker's default runtime is Kubernetes or Cloud Run, it also only checks, because the platform mounts the export into the agent. Each mount command times out after 90 seconds, or sooner if the agent-create request ends.

With `auto_mount: true`, agent creation for a project on the `nfs` backend is decided by the runtime the agent is dispatched to. This check runs before anything is mounted. Only agent creation is checked by the mount gate; starting or restarting an existing agent is not, apart from the `nosuid,nodev` check below.

- **Docker, Podman, or Apple**: The Runtime Broker first makes sure the first share is mounted, because that share holds the workspaces. If it is not mounted, the Runtime Broker returns `503` with error code `nfs_unavailable` and a generic remediation message (share IDs, mount points, and server/export paths are logged on the Runtime Broker and omitted from client responses). `worktree-per-agent` workspaces are not supported on shared (`nfs`) project storage for Docker, Podman, or Apple `container` runtimes: agent create, start, and restart are refused before any side effects with `412` (`unsupported_capability`); use `clone-per-agent` on NFS or run the project on a Runtime Broker using local `project_storage`.
- **Kubernetes or Cloud Run (verify-only), and shared `project_storage` backends (`nfs`, `gke-shared-volume`, `cloudrun-volume`)**: On Kubernetes or Cloud Run, the Runtime Broker never mounts and does not refuse the request on the `/proc/mounts` `server:export` string match (which is advisory and logged as a warning when the container's mount source differs in form, such as hostname vs IP or a trailing slash). Whenever `server.project_storage` uses a shared backend (`nfs`, `gke-shared-volume`, or `cloudrun-volume`), the Runtime Broker checks that the configured share mount point and `<subpath_root>` are visible directories (`GET /healthz` reports `checks.project_storage: "unhealthy: share_not_visible (…)"` with overall status `degraded`, and the Runtime Broker heartbeat sends `project_storage: unhealthy` when absent), refuses creates, starts, restarts, and wakes on shared-storage projects with `503 project_storage_unavailable` and a path-free remediation message (forwarded by the Hub as `503 project_storage_unavailable`), and verifies that `<ProjectRoot>/.scion/project-id` matches the dispatched project (`409` on mismatch).

Whatever `auto_mount` is set to, creating, starting or restarting an agent on a Docker, Podman or Apple runtime for a project on the `nfs` backend first reads the mount table again. If the first share, or anything mounted at or below it, lacks `nosuid` or `nodev` (whatever its source), or the mount table cannot be read, the broker returns `503` with error code `nfs_unavailable`. This also applies when the broker's default runtime is Kubernetes or Cloud Run and the agent runs on another runtime; such a broker still reports the share healthy, so the refusal shows only in the `503` response and the broker log. Kubernetes and Cloud Run agents are not checked: the platform mounts the export. Kubernetes agent pods run as non-root without privilege escalation and drop all capabilities. Cloud Run NFS volumes take no mount options, and Cloud Run instances run sandboxed.

In both modes, NFS problems are logged and reported per share in the `nfs_mounts` check of `GET /healthz`. The overall status becomes `degraded` when a shared `server.project_storage` directory is not visible (`checks.project_storage`), or when all of these hold for `nfs_mounts`: `auto_mount` is on, the default runtime is not Kubernetes or Cloud Run, the first check has finished, and a share is unhealthy. Neither `nfs_mounts` nor `project_storage` affects `GET /readyz`, and the Runtime Broker keeps serving projects that do not use shared storage. The Runtime Broker also sends its health to the Hub on every heartbeat, and the admin Health page shows it in the **Health** column of the **Runtime brokers** card. That copy holds only `healthy` or `unhealthy` for `nfs_mounts` and `project_storage`. To see which share is failing and the mount error, query `GET /healthz` on the Runtime Broker itself. `scion doctor` runs the same check locally, using the same mount-table lookup. It reports whether NFS is configured, whether each share is mounted from the expected source with `nosuid,nodev`, and whether each server is reachable on TCP port 2049. A share that is not mounted is a warning when `auto_mount` is off, the share has a `pv_name`, or the default runtime is Kubernetes or Cloud Run (so the Runtime Broker does not mount it, as in `/healthz`), and a failure otherwise. One exception: with a Kubernetes default runtime and no `pv_name` on the first share, that share not being mounted is a failure, because agent Pods then mount the share inline and the Runtime Broker must create each directory through its own mount. A share mounted without `nosuid,nodev` is a failure when `auto_mount` is off and a warning when it is on (the broker remounts it); it is not reported when the default runtime is Kubernetes or Cloud Run. When the Hub or Runtime Broker runs as root and creates a new workspace or shared-directory leaf directory on the shared export, it `fchown`s that newly created leaf to `nfs.uid` and `nfs.gid` before applying `2775` and the default ACL, while keeping intermediate directories, `<ProjectRoot>/.scion`, and `<ProjectRoot>/provision` owned by the creator.

#### NFS Workspaces on Kubernetes

With the `nfs` backend, each Kubernetes agent pod gets a `workspace-provision` init container, whether the pod mounts the share through a bound PV claim (`nfs.shares[].pv_name`) or inline (no `pv_name`). It runs for both git and non-git agents. It creates the per-project subPath (or, if another pod is already provisioning it, waits for that pod to finish) and chowns it to the agent runtime uid (`1000`) and `nfs.gid` so the agent can write `/workspace`; `nfs.uid` is ignored on Kubernetes (see the `nfs.uid` row above). For git agents, it also clones the repository. The init container runs as root with only the `CHOWN`, `FOWNER`, and `DAC_OVERRIDE` capabilities and does not follow symlinks. If the chown fails, the agent start fails and the error names the failed init container, so the agent never runs with an unwritable workspace. A chown refused with `EPERM` on an entry that already has the wanted owner (uid `1000` and `nfs.gid`) does not count as a failure. That is what an export that maps root to an anonymous user (`root_squash` or `all_squash`) looks like to the init container. Such an export works only when it maps root to `anonuid=1000` and `anongid=<nfs.gid>`, with `nfs.uid` unset or `1000`: a Hub or Runtime Broker that runs as root gives each new workspace or shared-directory leaf it creates to `nfs.uid` (see above), and on such an export the init container cannot change that owner. With the default `anonuid=65534`, entries are owned by `65534` and the agent start fails.

Pods get `fsGroup` from `nfs.gid` (default `1000`). For shared directories on the NFS export, Scion also adds each shared directory's own group to the pod's supplementary groups (see [Agent groups](#agent-groups-on-nfs-shared-directories)), so `nfs.gid` does not need to match it.

#### Cleanup on project delete

On a shared backend (`nfs`, `cloudrun-volume`, `gke-shared-volume`, and the shared-directory export of the transitional split), deleting a project removes its `<subpath_root>/<project-id>` tree: workspace, project configuration, shared directories, provisioning state, worktrees and agent directories. The Hub is the only remover of this tree: it removes it in the background from its own mount of the share, once the delete has committed. Runtime Brokers never remove it. Every Hub replica must have the share mounted. The removal does not follow a symlink anywhere in the path. A removal that fails part-way (for example while an agent pod is still terminating) is retried once, and if it fails again the Hub's periodic maintenance pass retries it. If the Hub cannot see the share (the mount point has no `<subpath_root>` directory, or the check does not answer within 2 seconds), nothing is removed and the tree is kept for manual removal: the delete answers `200` with a `storageKept` item (code `shared-project-storage`) instead of `204`, the Hub writes an ERROR `project storage deletion` line with outcome `kept` that names the project ID, and its health reports the share as missing (on `nfs` the Hub is not ready while it has projects, see below; on the other shared backends `project_storage_tree` is degraded). When the deleted project was the last one, the Hub has no projects left and stays ready, so the ERROR log line is the only signal. If the project exists again by the time cleanup runs, the tree is kept.

**On `nfs`, the Hub must see the share, or it is not ready.** A state-only Hub (one without the share mounted) on a shared layout is not supported. The critical `workspace_storage` check of `GET /healthz` (and with it `GET /readyz`) checks the share itself, not only the mount point. When the `<subpath_root>` directory is missing below the mount and the Hub has at least one project, `workspace_storage` is `unhealthy: shared project storage is empty or not mounted` (the mount point has no entries at all) or `unhealthy: shared project storage has no project tree` (the share has entries, but no `<subpath_root>`). `/readyz` then answers `503` (`reason: workspace storage not available`) and `/healthz` reports `unhealthy`, so the replica leaves service. A check that does not answer within 2 seconds is `unhealthy: shared project storage check timed out`, and any other error is `unhealthy: shared project storage could not be checked`. A Hub with no projects yet stays ready on an empty share, because the `<subpath_root>` directory appears with the first project; if the Hub cannot read its project list, it counts as having projects. The mount stat, the share check and the project-list read share one 2-second bound, and repeated checks of the same share wait on one check in flight. These values never name a path, and none of them is logged: the check runs on every health call, so its value is the signal. A `<subpath_root>` that is a symlink is refused (never followed) and reads as `could not be checked`, so it keeps even a Hub with no projects not ready; make the sub-path root a plain directory on the share. The other shared backends (`cloudrun-volume`, `gke-shared-volume`) still report a missing project tree as the non-critical `project_storage_tree` check (`degraded`), which does not affect `/readyz` (on `nfs`, `project_storage_tree` is retired and folded into `workspace_storage`).

A forced project delete (`force=true`) that finds agent records does not remove the tree at once, because those agents may still be running. The Hub writes `provision/.scion-delete-after` into the tree, with the time after which it may be removed: now plus `server.hub.soft_delete_retention` when that is longer than 24 hours, otherwise now plus 24 hours. The Hub's periodic maintenance pass then removes the tree, the slug-named trees below and the workspace objects once that time has passed. If the project exists again by then, the tree is kept and the file is removed. A forced delete that finds no agent records removes the tree at once, like any other delete. On a backend that is not shared there is no tree to defer: a forced delete with agent records deletes the project's workspace objects (transfer staging) at once, as any delete does, and touches no Runtime Broker workspace. Two Hubs must not share one `<subpath_root>` on one share: each Hub removes and defers only by its own project records.

The Hub also removes, on a shared backend, the slug-named trees left from before the project storage layout: `hub-projects/<slug>` on the share and the Hub's `~/.scion/projects/<slug>`, with their `.migrated-<time>` copies. A tree is removed only when its identity markers (`.scion/project-id`, the project ID in `.scion/settings.yaml`, or, for the Hub's own `~/.scion/projects/<slug>` but not its copies, the Hub's workspace records) name the deleted project. A tree with no marker, or one that names another project, is kept and logged. When the Hub has object storage, it also deletes the project's workspace objects under `hubs/<hub-id>/workspaces/<project-id>/`.

Each provider Runtime Broker removes its own `~/.scion/projects/<slug>` directory and `project-configs` entry when no agents of the project remain on that broker: while the broker still lists any agent of the project in any phase (running, stopped, error, or halted), it keeps `~/.scion/projects/<slug>` whole and answers `409` (`agents still exist on this broker`), which the Hub logs, audits as `kept`, and reports in the delete response's `storageKept` list (code `runtime-broker-project-directory`, `200` instead of `204`) without failing the project delete (when removing an agent directory, the broker removes `scion-agent.json` first so an interrupted removal is not mistaken for a remaining agent). A Runtime Broker with Kubernetes runtimes also deletes, in its runtimes' default namespaces, the project's per-directory shared-directory PersistentVolumeClaims. It deletes only claims that carry the project-ID label of the deleted project, a `scion.shared-dir` label, and a `scion-shared-<project>-<dir>` name, and that no existing pod in the namespace references. A claim a pod still references is kept and logged as in use. A claim without the project-ID label is never deleted: when it has the project's name, it is listed in the Runtime Broker's log for an operator to check. The share's own claim (`pv_name`) is never deleted. A project's shared directory never reuses a claim of the same name that is labelled for another project. Known limitations: claims are not released in a namespace that agents were placed in through a `scion.namespace` or `namespace` agent label, in the namespace of a Kubernetes profile the Runtime Broker has not resolved since it started, by the Hub's embedded Runtime Broker, or for a git project linked at a local path on the Runtime Broker. Such claims are left in place, never deleted wrongly.

Deleting an agent also removes what the Hub owns of its storage on the share and in object storage: the agent's `home-<agent-id>` and `secrets-<agent-id>` under `<subpath_root>/<project-id>/agents/<slug>`, then that directory itself once it is empty, and the agent's objects under `hubs/<hub-id>/workspaces/<project-id>/<agent-id>/`. The agent's own workspace (and its worktree) is removed by its Runtime Broker, never by the Hub. While the workspace is still there (for example after a forced delete whose Runtime Broker could not be reached), the directory is kept and logged as pending removal by the Runtime Broker. This happens on a delete that removes the agent's files and is not a soft delete, or when the retained files of a soft-deleted agent are purged. A soft delete that keeps the files keeps it all. On Cloud Run (`cloudrun`), if a start fails because the instance create was refused before an instance could appear, the runtime also removes the agent directories (`home-<agent-id>`, `workspace`, and `agents/<slug>` if empty) that that start created on the share, while keeping any directories that already existed before the start.

Every removal is best-effort. A failure is logged and never fails or rolls back the delete; only a kept shared tree or a Runtime Broker `409` that keeps its project directory changes the delete's answer (see above). Each removed or kept tree, claim and object prefix is logged as one `project storage deletion` line. The line names the deleter (`hub` or `broker`), the tree, the project, the path and the outcome.

#### Ephemeral Storage & 503 Safety Gate

To protect deployments from silent data loss, the Hub implements a strict **503 Safety Gate**:
* If the Hub is deployed on serverless environments like Google Cloud Run with the `local` backend selected, its local workspace paths map to ephemeral, non-durable container storage.
* The Hub detects this non-durable state and refuses the project workspace file endpoints that change files (upload, inline file editing, and delete) and the shared-workspace `git pull` endpoint.
* These endpoints return `503 Service Unavailable` with error code `workspace_writes_unavailable` and a descriptive message rather than allowing writes to persist ephemerally on the container's scratch space, enforcing the transition to a durable backend (`nfs`, `cloudrun-volume`, or `gke-shared-volume`) for production.
* Shared-directory writes follow the same rule: on a Cloud Run Hub whose shared directories are not on a shared backend, they return `503` with error code `shared_dir_writes_unavailable`, and the message names `server.project_storage`.

### Shared Directory Storage (`server.shared_dir_storage`)

:::caution[Deprecated]
`server.shared_dir_storage` is deprecated and will be removed in a later release. Shared directories now follow [`server.project_storage.backend`](#project-storage-serverproject_storage), with the workspace. Until you write that block, this one is [synthesized](#migrating-from-the-deprecated-blocks) into it. Setting both refuses startup. The behaviour below for the `nfs` backend still applies to shared directories on a `server.project_storage` `nfs` backend.
:::

Selects where project [shared directories](/scion/local/workspace/#5-project-shared-directories) are stored. With the `nfs` backend, every Runtime Broker resolves a project's shared directories to the same path on one NFS export, so agents on different brokers — Docker, Kubernetes, or Cloud Run Instances (on `server.project_storage`) — see the same files.

This setting is **global-only**: each broker process reads it from its own global `settings.yaml`, never from project settings. It is a [Layer-0](#layer-0--bootstrap-file--env-only) setting and requires a restart to take effect.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `backend` | string | `"local"` | `"local"` (shared directories live next to the project's local config) or `"nfs"`. Any other value, including a different case, is rejected. |
| `nfs.mount_root` | string | | **Required for `nfs`.** Host directory under which the share is mounted, at `<mount_root>/<shares[0].id>`. Docker, Podman, and Apple runtimes bind-mount from here. |
| `nfs.shares` | list of objects | `[]` | **Required for `nfs`.** Only the first entry is used. `id` is required. `pv_name` names the static PersistentVolumeClaim that Kubernetes pods mount by `subPath`, and is required for Kubernetes brokers. |
| `nfs.subpath_root` | string | `"projects"` | Directory within the share that holds per-project trees. Must be a relative path. |
| `nfs.gid` | integer | | Optional. The only shared-directory group that agents may be given as a supplementary group. When set, a leaf owned by any other group is skipped with a warning. See [Agent groups](#agent-groups-on-nfs-shared-directories). |

Shared directories resolve to `<mount_root>/<share id>/<subpath_root>/<project id>/shared-dirs/<name>`. On Kubernetes, pods mount the `pv_name` claim with the matching `subPath` instead of creating a per-directory PVC.

The `nfs` backend fails closed. Agent start is refused when the block is incomplete, the host base directory does not exist, the runtime cannot mount that export (for example, `cloudrun-sandbox`, or `cloudrun` on the split `server.shared_dir_storage` export), or a shared-directory path resolves through a symlink. The NFS export itself must be provisioned and mounted before agents start. The `uid`, `mount_options`, `storage_class`, and `auto_mount` fields of the `nfs` block are ignored here.

With the `nfs` backend, the Hub and brokers also apply the following:

- **Symlink-safe access**: Every Hub operation on an NFS shared directory goes through the same confined resolver. This covers the web file browser, archive downloads, and shared-dir deletion. The resolver walks each path component with `O_NOFOLLOW`, anchored on the inode of the project's tree, and refuses any symlink in the path. A missing or incomplete `nfs` block, or an unusable host base directory, fails closed on the Hub as well as on agent start.
- **Leaf modes and ACLs**: A newly created shared directory gets mode `2775` (setgid, group-writable) and a minimal default POSIX ACL, so files agents create inside it inherit group write access regardless of umask. If the export does not support POSIX ACLs, a warning is logged once and the directory stays plain `2775` with no ACL. Files created inside such a directory follow each writer's umask (usually `022`), so they are not group-writable. Directories that already existed are never modified. See the [hybrid tier guide](https://github.com/GoogleCloudPlatform/scion/blob/main/docs/deploy/hybrid-tier.md) for the manual fix-up recipe.
- **Chat attachments**: Attachments are delivered into each recipient agent's inbox (`~/.scion/inbox/<message-id>/<name>`) when `hub.attachment_artifacts` is on, with no copy placed in the project's `scratchpad` shared directory on any conversation type or storage backend; sibling agents that may read the message can fetch its attachments with `scion conversation get-message --save-attachments`. The experiment is on by default wherever the artifact service is ready, including the workstation server and other Hubs with local storage (no object store is needed), and on Hubs whose resource storage is an object store; a stored override still applies. An attachment that is not stored as an artifact (for example while `hub.attachment_artifacts` is turned off) has no inbox delivery and is staged into the project's `scratchpad` shared directory at `.attachments/_webchat/<id>/<name>`, tagged with its shared directory (`attachment_mounts` in the delivered envelope). On shared storage (NFS) that legacy scratchpad copy is made only for project topic threads, resolved through the same confined resolver as the file browser; a direct or group conversation's legacy attachment is not copied there. On the workstation server (local storage) the legacy copy is how an agent reads the file, so it is made for every message, direct conversations included. The other agents of the project can then read a direct message's legacy attachment. This is a known limitation of that configuration, and it goes away once the Hub stores attachments as artifacts. Legacy files an agent attaches with `scion message --attach` are read from the same directory. Scratchpad copies older than `messaging.attachment_inbox_retention_days` (default 7) are removed by the Hub's hourly maintenance pass, on every backend.
- **Ownership on an export that does not squash ids**: the broker creates the project chain as its own user and never changes ownership. Upper directories get `2755` and the leaf `2775`, and each inherits the group of a setgid parent. Pods create nothing on this export; they mount the existing leaf by `subPath`. When agents with different uids share a directory, for example Docker agents and Kubernetes pods, give the share directory (`<mount_root>/<share id>`) a shared group with the setgid bit (for example `chgrp <gid>` and `chmod 2775`) so every leaf inherits it. Scion then adds that group to each agent that mounts the leaf; see [Agent groups](#agent-groups-on-nfs-shared-directories).
- **Existing upper directories**: the expected layout for an upper directory that already exists on the export is setgid, group `nfs.gid`, not writable by others, and owned by the broker user or `nfs.uid`. An existing upper directory that is group- or other-writable or owned by another user, and does not have that layout, is left as it is and logged once per process as a warning.
- **Cleanup on delete**: Deleting a project removes its whole `<subpath_root>/<project id>` tree from the export (see [cleanup on project delete](#cleanup-on-project-delete)). Removing a single shared directory declaration deletes that directory. Both are best-effort: failures are logged and never block or roll back the database change.
- **Startup summary**: At startup the server logs one `server.shared_dir_storage resolved layout: …` line, plus a warning if any ignored `nfs` fields are set.

#### Agent groups on NFS shared directories

Different kinds of agents can write to the same NFS shared directory (leaf): Docker or rootful Podman agents on brokers, and Kubernetes pods. They usually run with different uids, so each one can modify the others' files only through the leaf's group. For that to work:

- **New files must be group-writable.** Where the export supports POSIX ACLs, the leaf's default ACL makes new files group-writable whatever the writer's umask. Where it does not (for example NFSv4.1 exports, where Linux clients cannot use POSIX ACLs), Scion logs a warning once, and new files follow the writer's umask. Agents that were given NFS shared-directory groups (below) run with the group bits of their umask cleared (`022` becomes `002`; a stricter `077` becomes `007`), so files they create are group-writable without an ACL. Other writers, and agents on images without this support, use their own umask (usually `022`), and their files cannot be modified by the other kinds of agents.
- **Every writer must be in the leaf's group.** At each agent start, the broker reads the group of every NFS shared directory the agent mounts, from the leaf itself, and adds it to the agent:
  - Kubernetes: added to the pod's `supplementalGroups`. `fsGroup` is not changed, and a group equal to `fsGroup` is not repeated (the pod already holds it).
  - Docker and rootful Podman: added with `--group-add`. The agent image's `sciontool` must keep these groups when it switches from root to the agent user (for the harness, services, lifecycle hooks and commands run through the substrate exec endpoint); older images drop them and keep the previous behaviour.
  - Rootless Podman and Apple containers: not supported; the broker logs a warning and starts the agent without the group. Docker with `userns-remap` or a rootless `dockerd` also gets no effect from the group, because the leaf gid is not mapped into the container's user namespace; the broker does not detect this case.

  For safety, the broker skips a group (with a warning) when it is below `1000`, when it is an overflow id (`65534` or `4294967294`, which NFSv4 id mapping reports for unmapped groups), or when `nfs.gid` is set and does not match. If the group cannot be read, the agent starts without it. Agents without an NFS shared directory are unchanged. On an `all_squash` export the server maps every client to one identity, so the added group has no effect there.

With umask `002`, other files the agent creates later (for example in its home directory) are group-writable for its primary group too. OpenSSH refuses a group-writable ssh config or key file (such as `~/.ssh/config`). Under umask `002`, a file created without an explicit mode is group-writable; secrets and ssh tools create such files with mode `0600`.

Some files are not upgraded:

- Files created by a writer that passes an explicit restrictive mode (for example `open(..., 0644)`) stay non-group-writable; neither an ACL nor the umask can add permissions the creator did not request.
- Files copied or moved in with their modes preserved (for example `cp -p`, `rsync -a`, `tar -x` as the owner, or `mv` within the export) keep those modes.
- Leaves created outside Scion, or before Scion added the leaf ACL, keep their existing mode and ACL. Scion only sets modes and ACLs on leaves it creates. Fix them by hand (see the hybrid tier guide).

**Known limit, mixed writers**: when agents with different uids write to the same `nfs` directory and neither POSIX ACLs nor the cleared umask group bits apply, subdirectories and files they create follow each writer's umask, usually `022`, and one kind of agent cannot write into subdirectories the other created. Use the shared-group setup described above.

The `local` backend (or an unset `shared_dir_storage`) behaves as before.

```yaml
# Deprecated form; write server.project_storage instead
server:
  shared_dir_storage:
    backend: nfs
    nfs:
      mount_root: /mnt/scion-nfs
      subpath_root: projects
      shares:
        - id: shared
          server: 10.0.0.2
          export: /scion-shared
          pv_name: scion-shared-pvc
```

### Agent Home Storage (`server.home_storage`)

:::caution[Deprecated]
`server.home_storage` is deprecated and will be removed in a later release. Its `backend` is now [`server.project_storage.homes`](#project-storage-serverproject_storage) and its other fields are `server.project_storage.homes_options`, with unchanged meaning. Until you write that block, this one is [synthesized](#migrating-from-the-deprecated-blocks) into it. Setting both refuses startup. The behaviour below applies to `homes` and `homes_options`.
:::

Selects where the home directory of Kubernetes agents lives. With the default `local` value the home is inside the pod and is filled from the broker's copy at every start. With `nfs`, each agent's home is a directory on the NFS share of `server.project_storage` (which must have `backend: nfs`), kept across stops, restarts and pod replacements.

The `nfs` value takes effect when the hub's `hub.k8s_nfs_home` [experiment](/scion/reference/experiments/) is on (on by default). The export's group must be the pod group (gid 1000). See [Persistent Agent Home](/scion/hosted/ha/kubernetes/#persistent-agent-home-nfs) for how the home is created and used.

| `server.project_storage` field | Former `server.home_storage` field | Type | Default | Description |
|-------|------|------|---------|-------------|
| `homes` | `backend` | string | `local` | `local` or `nfs`. `nfs` needs `backend: nfs`. |
| `homes_options.leaf` | `leaf` | string | `pod` | How an agent's home directory is created on the export: `pod` (an init container in the agent's pod) or `broker` (the broker, through its own mount of the export at `nfs.mount_root`). |
| `homes_options.stop_grace_seconds` | `stop_grace_seconds` | int | `30` | Termination grace period of pods with an NFS home. |
| `homes_options.termination_wait_seconds` | `termination_wait_seconds` | int | `15` | How long a start waits, beyond the grace period, for the agent's previous pod to stop. Keep `stop_grace_seconds` plus this below 90 (the hub's start window; the broker request timeout is 120); the server warns at startup and `scion config validate` warns when it is not. |
| `homes_options.skeleton_max_bytes` | `skeleton_max_bytes` | int | `268435456` | Largest image home skeleton copied into a new home. |
| `homes_options.allow_incomplete_phases` | `allow_incomplete_phases` | bool | `false` | Deprecated no-op retained so existing settings files continue to parse without error. |

```yaml
server:
  project_storage:
    backend: nfs
    homes: nfs
    nfs:
      mount_root: /mnt/scion-nfs
      shares:
        - id: shared
          server: 10.0.0.2
          export: /scion-projects
          pv_name: scion-projects-pvc
    homes_options:
      leaf: pod
```

- **One choice for the deployment**: homes are placed by `server.project_storage.homes` alone. The former per-runtime, per-profile and per-instance `home_storage_backend` and `home_storage_leaf` keys are [removed](#removed-storage-overrides).
- **Kubernetes only**: agents on any other runtime always get a local home, whatever the settings say.
- **Share**: the home uses the first share and claim of the `server.project_storage` `nfs` block.
- **Hub agents only**: an NFS home is named after the agent's hub ID, at `<subpath_root>/<project id>/agents/<agent slug>/home-<agent id>` on the export. A start without a hub agent ID fails.
- **Read from global settings (Layer-0) or live Hub override (`home_storage`)**: `server.project_storage` itself is Layer-0 (read from `settings.yaml` at startup, restart-only). On DB-backed Hubs with `server.project_storage.backend: nfs` and `shares[0].pv_name` set (and `hub.k8s_nfs_home` enabled), Hub administrators can also configure the DB-only operational section `home_storage` (`homes`, `homes_options`) in **Admin → Server Config → Data & Storage** (`PUT /api/v1/admin/server-config`). The Hub pushes this override per dispatch to Kubernetes Runtime Brokers with no Hub or broker restart required. Existing agents keep their recorded `home-storage.json` (no migration), so switching with running agents is safe; newly created Kubernetes agents adopt the live override, and recorded NFS agents pick up updated timing/skeleton knobs on their next start.
- **Startup summary**: the startup log has a warning for each invalid value.

### Scheduler (`server.scheduler`)

Controls the background task scheduler in the Hub. This regulates the tick interval and concurrency of recurring maintenance tasks (such as telemetry aggregation, session cleanups, and heartbeats) to match database capacity.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `interval_seconds` | integer | `60` | The root ticker interval in seconds. All recurring background tasks fire at multiples of this interval. Increasing this value reduces database connection pressure on smaller deployments. |
| `max_concurrency` | integer | `2` | Limits the number of recurring maintenance tasks that can execute concurrently in a single tick. By default, this is capped at `2` to avoid database connection pool saturation. Set to `0` for unlimited concurrency (legacy behavior) or a higher value for larger deployments. |

:::note[Database Stability]
Configuring a modest concurrency limit (such as the default `2`) is highly recommended for small or single-node database instances to prevent sudden spikes in database connection usage.
:::

### Reincarnate (`server.reincarnate`)

Controls Hub-side reincarnation settings. `server.reincarnate` is a Layer 0 (startup settings file) section and is not editable through the operational database settings API.

#### Move bundle limits (`server.reincarnate.move_bundle`)

Bounds and timeouts for cross-broker bundle moves (`transferMode: "bundle"`, gated by [`hub.agent_move_bundle`](/scion/reference/experiments/#server-experiments-with-notes)). The Hub sends the resolved limits to the source and target Runtime Brokers on every precheck, export, and import request; zero, omitted, or negative values — as well as unparseable duration strings — fall back silently to the defaults below.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `workspace_max_bytes` | integer | `4294967296` (4 GiB) | Maximum uncompressed regular-file bytes allowed in a bundled workspace. |
| `workspace_max_entries` | integer | `250000` | Maximum entries (files, directories, symlinks) allowed in a bundled workspace. |
| `home_max_bytes` | integer | `1073741824` (1 GiB) | Maximum uncompressed regular-file bytes allowed in a bundled `$HOME` after exclusions. |
| `home_max_entries` | integer | `100000` | Maximum entries allowed in a bundled `$HOME` after exclusions. |
| `max_depth` | integer | `64` | Maximum directory depth allowed in a bundled root. |
| `max_path_len` | integer | `4096` | Maximum relative path length in bytes allowed in a bundled root. |
| `part_size` | integer | `67108864` (64 MiB) | Compressed tar.gz part size in bytes (`maxParts = ceil(max_bytes / part_size) + 8`). |
| `export_timeout` | duration string | `"20m"` | Whole source export job timeout. |
| `import_timeout` | duration string | `"20m"` | Whole target import job timeout. |
| `part_stall_timeout` | duration string | `"2m"` | Per-part no-progress transfer timeout. |

See [Moving an Agent to Another Runtime Broker](/scion/hosted/ha/multi-broker/#moving-an-agent-to-another-runtime-broker) for transfer modes, runtime support, exclusions, and staging cleanup.

### Maintenance (`server.maintenance`)

Controls how the Hub checks for and applies its own updates. The **deployment tier** sets the update mode: a `binary` Hub updates from release binaries (it checks the effective channel's latest installable release in the Hub's release catalog, read from the GitHub Releases API), while a `source` Hub rebuilds from its git checkout.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `deployment_tier` | string | `binary` if no repository path is configured, otherwise `source` | Update mode. `binary` updates from GitHub Releases; `source` updates from a git checkout. The single-node VM deploy script sets `binary`. |
| `release_channel` | string | Detected from the running version | Release channel to track: `nightly`, `preview`, or `stable`. When empty, the channel is derived from the version string (`v0.5.0` → `stable`, `v0.5.0-preview.1` or `v0.5.0-rc1` → `preview`, `nightly-*` → `nightly`). Development builds have no channel and skip scheduled checks. A Hub configured for another channel than the one it runs is offered that channel's latest release once it was published after the running one (for example, a nightly Hub set to `preview`). |
| `update_policy` | string | `notify` for `binary`, `disabled` for `source` | `notify` checks on a schedule (`check_interval_hours`) and shows an update-available banner in the admin UI, where an admin applies or dismisses it. `auto` enables daily automatic installation of the channel's latest release in the default `04:00` UTC window (at most once per UTC day, through the same installer as the admin UI) alongside the scheduled banner check. `disabled` turns off scheduled banner checks; when set **explicitly** in `settings.yaml`, it also hard-locks daily automatic updates off in the UI and API (`409 auto_update_locked`). Manual checks from the admin UI still work. |
| `check_interval_hours` | integer | `6` | How often the scheduled release check (`release-update-check`) refreshes the update-available banner. Minimum `1`. Each run is jittered by up to ±30 minutes. Does not govern the daily auto-update cadence. |
| `github_repo` | string | `GoogleCloudPlatform/scion` | GitHub repository whose releases the Hub lists and installs. |
| `install_root` | string | `/opt/scion` | Versioned install root (`releases/<tag>/scion`, `current`, `previous`) used by release self-update. `SCION_MAINTENANCE_INSTALL_ROOT` overrides it. The single-node VM deploy script writes it. |

Scheduled banner checks (`release-update-check`) run whenever `update_policy` is not `disabled`; a Hub in `source` mode skips them. Daily automatic updates are handled separately by the `release-auto-update` job and can be toggled with a chosen UTC hour from **Admin → Maintenance** (or `PUT /api/v1/admin/maintenance/auto-update`) without a restart—overriding `notify`, `auto`, or default—unless `update_policy: disabled` is set explicitly in `settings.yaml`. See [Daily Automatic Release Updates](/scion/hosted/single-node/hub-server/#daily-automatic-release-updates) for the daily window, eligibility, failure suppression, and audit events.

**Release selection.** An update that an operator starts from the Maintenance page or the API (an explicit target release, channel and pin) records that choice once the Hub has restarted on the new release and verified it. Automatic updates never record a selection, so they never change which channel the Hub follows. update-status reports where the **effective channel** came from in `channel.source`:

- `selection`: the recorded operator choice. It takes precedence over `release_channel`, so a later edit of `release_channel` has no effect until the operator picks a channel again on the Maintenance page.
- `config`: `release_channel` is set and no selection was recorded.
- `detected`: neither is set, so the channel is derived from the running version.

The pin (update-status `pin`) is `latest` when the operator picked the channel's latest release, or the release tag otherwise; without a selection it is `latest`. A Hub pinned to a release is not updated automatically; it only shows the update-available banner.

A verified **Rebuild from Git** (`rebuild-server`) records the update mode `git` (update-status `mode.effective`), with no channel or pin: scheduled release checks then skip the Hub, and `release_channel` applies again once an operator installs a release. Without a selection the mode follows `deployment_tier`. When a repository path is configured, the Maintenance page offers both modes; the selection changes only when a rebuild or a release update has been verified.

**How a release is installed.** At startup the Hub detects an installer strategy for its host, shown on the Maintenance page:

- `symlink`: the running binary lives under `<install_root>/releases/` and `<install_root>/current` is a symlink owned by the Hub's user (the single-node VM layout). The Hub verifies the release, places it in `releases/<tag>/`, takes a pre-update SQLite snapshot, switches `current` atomically (the old release becomes `previous`), then exits so that systemd restarts it on the new binary. **Restart Hub** also restarts this way. Restart Hub is refused (`409`) while an update or rebuild is running, and holds back new ones until the Hub is back.
- `sudo-install`: a repository path is configured and the Hub user (`User=scion`; the hub unit must never run as root) has the starter hub's exact sudoers rules. The verified binary is staged at `<repo>/scion.rebuild` and installed through the root-owned helper `/usr/local/libexec/scion/scion-install-rebuild.sh` (which verifies the source is a regular, non-symlink file owned by `scion`, with fallback to `sudo -n install` on hosts not yet re-provisioned), then the service is restarted with `sudo -n systemctl restart`. No other sudo rights are used.
- `unsupported`: anything else. The update and the automatic policy stop before anything is downloaded, and the Maintenance page shows the reason and how to fix it.

**Rebuild from Git** goes through the same installer. After the installer preflight it fetches and resets the repository checkout, builds the web assets and the binary with the commit and build time stamped in (`version --format json` reports them), checks that stamp, takes the same pre-update database snapshot as a release update (a failed snapshot installs nothing), and installs the build under the name `git-<first 12 hex digits of the commit>`: on the `symlink` layout into `releases/git-<sha12>/`, switched and retained like a release. The boot-failure guard covers a rebuild on top of a release (the Hub records a preview or stable release's publish date for `previous_safe`), but not one whose previous build is itself a Git build (Git to Git, or a release installed on top of a Git build): a commit's schema cannot be checked against the downgrade floor, so `previous_safe` is `false` and a crash loop leaves the Hub stopped for a manual restore (fail closed); with `sudo-install` through `<repo>/scion.rebuild` and the starter hub's sudoers rules, as before. Rebuilding the commit that is already active on the `symlink` layout is refused before building. The run ends `restarting` and is completed once the Hub restarts on that build. The systemd unit comparison with the starter-hub template runs for `sudo-install` only.

Every installed release is downloaded only from the configured repository's GitHub release, and checked against its `SHA256SUMS` and its own `version` output. When Runtime Broker plugins (`scion-plugin-<name>` regular executables in `~/.scion/plugins/broker`, skipping symlinks) are installed on the host, `update-binary` (and `auto` updates) also downloads each plugin's `scion-plugin-<name>-linux-<arch>.tar.gz` asset from the same release with the same URL pinning and `SHA256SUMS` verification, swaps the plugin binaries atomically alongside the `scion` binary, retains copies under `<install_root>/releases/<tag>/plugins/` on the `symlink` layout, and restores the previous plugin binaries if the swap or restart fails or if `scion-hub-rollback.service` rolls the Hub back at startup (a plugin installed under a non-standard filename is warned about and left untouched; before restarting, the update removes its download directory and marks its `.scion-update-` plugin staging directory `applied` once the new builds are installed, and a marked staging directory is removed at the next Hub start and by the next update, while one kept by a failed restore is moved aside under `.scion-plugins-kept-` for the operator). Both `update-binary` and `rebuild-server` also append a `==> Settings check` warning section to the operation output when `settings.yaml` has operator warnings (such as unset `server.trusted_proxies`), without failing the update. Before switching binaries, a SQLite Hub snapshots its database (`VACUUM INTO`, producing `hub-<from-version>-<timestamp>.db`, requiring at least 2× the database size in free disk space) and `settings.yaml` (`settings-<timestamp>.yaml`) into `<install_root>/snapshots/` (or `update-snapshots/` next to the database when `install_root` is unset) and keeps the five most recent snapshots. The Hub records the pending update in `<install_root>/update-state.json` before it restarts and marks `verified: true` on the next start only after the Hub API listener binds. On single-node VMs with the boot-failure rollback guard (`scion-hub-rollback.service`), a newly switched release that crashes repeatedly before reaching `verified: true` is rolled back to `previous`, written to `/opt/scion/rollback.marker`, and reported on `last_update` with status `rolled_back` (the guard swaps binaries only and leaves the Hub stopped if the new release already migrated the database past what `previous` supports). See [Binary layout and updates](https://github.com/GoogleCloudPlatform/scion/blob/main/docs/deploy/single-node-vm.md#binary-layout-and-updates) for the layout and for converting an existing VM.

**Confirmed downgrades.** Installing an older release than the running one (`update-binary` when the target release is classified as a downgrade) requires explicit confirmation:

- Pass `params.confirm_downgrade` equal to the resolved target release tag (`v…` or `nightly-YYYYMMDD`). Without it, `POST /api/v1/admin/maintenance/operations/update-binary/run` is refused before any run record is created with `409 downgrade_requires_confirmation`, returning the resolved `target_version`, `current_version`, `downgrade_floor`, and `risks` list in `error.details` (which also notes any installed Runtime Broker plugin that has no asset or `SHA256SUMS` line in the target release and would therefore stay at its current version).
- Targets older than the downgrade floor (`nightly-20261120`) are classified as `below-floor` in `GET /api/v1/admin/maintenance/releases` and refused before download with `below_downgrade_floor`.
- Downgrades are supported only on SQLite (where the Hub takes a pre-update snapshot); non-SQLite stores refuse a downgrade before download with `downgrade_unsupported_driver`.

:::caution[Behaviour change for single-node VMs]
Hubs with no repository path used to update through whatever `sudo` the `scion` user happened to have (for example a GCE `google-sudoers` grant). They now report `unsupported` until the VM is converted to the `/opt/scion` layout with `deploy.sh migrate-layout`.
:::

On the `preview` channel, a weekly workflow (Fridays at 7:00 AM Pacific: 15:00 UTC in winter, 14:00 UTC in summer) publishes the next `vX.Y.Z-preview.N` build. It fast-forwards the newest `release/vX.Y` branch to the newest `nightly-YYYYMMDD` tag that the branch does not yet contain and whose `Build & Test` check succeeded, tags it, and builds the release, which updates `LATEST.json` and the `preview` branch. A week with no such nightly publishes no preview. If the release branch has commits that are not on `main` (for example, fixes cherry-picked during a freeze before stable), the weekly run fails instead of force-pushing. Maintainers then tag previews by hand until the line is promoted to `vX.Y.Z` on `stable` or the branch is realigned.

The related admin endpoints are `GET /api/v1/admin/maintenance/update-status` (running version, update mode, effective channel with its `channel.source` (`selection`, `config` or `detected`, see Release selection above) and `pin`, `downgrade: {floor, snapshotsSupported}`, installer, `updatePolicy`, the `autoUpdate` block—reporting `enabled`, `source` (`setting`, `config`, `default`, or `config-locked`), `locked`, `lockedReason`, `active`, `inactiveReason` (`pinned`, `git_mode`, `installer_unsupported`, `maintenance_mode`, `no_channel`, or `config_locked`), `windowStartHourUtc`, `nextRunAt` (`null` when inactive), `lastCheckAt`, `lastRunId`, `lastTarget`, `lastOutcome`, and `suppressedTag`—and the pending and last update), `PUT /api/v1/admin/maintenance/auto-update` (accepts `{"enabled": true|false, "windowStartHourUtc": 0..23}` where `enabled` is required and `windowStartHourUtc` is optional, defaulting to the existing hour or `4`; returns the updated `autoUpdate` block; returns `400 invalid_request` for missing `enabled`, unknown fields, or an hour outside `0..23`, `409 auto_update_locked` when `server.maintenance.update_policy: disabled` is set explicitly, and `409 revision_conflict` on concurrent writes), `GET /api/v1/admin/maintenance/releases?refresh=0|1` (the release catalog per channel, each release classified against the running version including `downgrade` and `below-floor`; refresh is limited to one GitHub fetch a minute and the list is otherwise cached for 15 minutes), `POST /api/v1/admin/maintenance/check-updates` (manual check; `?mode=release` checks the release catalog and `?mode=git` lists the commits on `origin/<repo_branch>` that the running build lacks, comparing the checkout's `HEAD` instead (reported as `compared: "checkout"`) when the checkout does not contain the running commit; otherwise `deployment_tier` decides) and `GET` / `DELETE` on `/api/v1/admin/maintenance/update-available` (read or dismiss a pending update notification). All require the `hub.maintenance.execute` permission.

```yaml
server:
  maintenance:
    deployment_tier: "binary"
    release_channel: "stable"
    update_policy: "notify"
    check_interval_hours: 12
```

### OIDC Identity Provider (`server.oidc`)

Configuration for the Hub's built-in OIDC Identity Provider feature.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `enabled` | bool | `false` | Enable the OIDC Identity Provider endpoints. |
| `issuer_url` | string | | The public issuer URL of this Hub. If empty, the hub public URL is used. When `server.hub.public_ingress.url` is active, `/.well-known/openid-configuration` advertises `jwks_uri` on the public-ingress origin while keeping `issuer` on `public_url` by default; set `issuer_url` to `server.hub.public_ingress.url` when integrating strict OIDC relying parties (RFC 8414 / OIDC Discovery 1.0 §4.3) that require `issuer` to match the discovery origin. |
| `token_lifetime` | duration | `"15m"` | Validity duration for minted OIDC identity tokens (e.g. `"15m"`, `"1h"`). |
| `agent_identity_tokens` | bool | `false` | Issue the `agent:identity:token` scope to agents so they can call `POST /api/v1/agent/identity-token`. No effect unless `enabled` is `true`. The agent's delegation chain still decides per agent; see [Granting agents the identity token scope](/scion/hosted/single-node/auth/#granting-agents-the-identity-token-scope). Read at startup. |
| `user_token_audiences` | list | `[]` | Peer hub issuer URLs for which this hub issues user access credentials to its own users (`POST /api/v1/auth/federation-token`, `scion hub auth federation-token`). Empty means none are issued. Experimental: also needs the `federation.project_visitors` experiment. Read at startup; a change needs a restart. |
| `user_token_lifetime` | duration | `"15m"` | Validity of those user access credentials; a whole number of seconds, at most `"1h"`. Read at startup. |

### OIDC Federation (`server.federation`)

Configuration for inbound OIDC-based federation authentication.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `enabled` | bool | `false` | Enable OIDC federation authentication. |
| `trusted_issuers` | list of objects | `[]` | List of trusted OIDC issuers (see below). |
| `algorithms` | list of strings | `["RS256"]` | Supported cryptographic signing algorithms. |
| `cache.refresh_interval` | duration | `"1h"` | How often to refresh cached issuer public keys (JWKS). |
| `cache.debounce_interval` | duration | `"1s"` | Min interval between JWKS reload attempts to prevent DDOS. |

#### Trusted Issuer Settings (`server.federation.trusted_issuers[]`)

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `issuer_url` | string | | **MANDATORY.** The exact OIDC issuer URL (matching token `iss` claim). |
| `jwks_url` | string | | The URL to fetch signing public keys. Discovered via OIDC discovery if empty. |
| `expected_audience` | string | | The expected audience `aud` claim in tokens. Required (non-empty) for a `user`-type Google issuer to enable external bearer tokens. |
| `allowed_projects` | list of strings | | If set, restricts tokens to specific project UUIDs. |
| `allowed_root_users` | list of strings | | If set, restricts tokens to specific root user emails. |
| `default_scopes` | list of strings | | Default JWT scopes granted to federated agents. |
| `issuer_type` | string | `"hub"` | Type of issuer: `"hub"`, `"service_account"`, or `"user"`. For `"service_account"`, `sub` is required and `email` is optional so CI OIDC issuers (such as GitHub Actions) work without an `email` claim; see [Federated Workloads](/scion/hosted/single-node/federated-workloads/). |
| `default_role` | string | `"viewer"` | Deprecated. Accepted for compatibility and ignored; the Admin > Federation page no longer shows it. Project access for federated users comes from visitor grants (`allow_visitor_grants`). |
| `allowed_emails` | list of strings | | Restrict user and `service_account` tokens to specific email claims (supports wildcards e.g. `*@example.com`). When set on a `service_account` issuer, tokens without an `email` claim fail closed and are refused; leave empty for email-less CI OIDC issuers (such as GitHub Actions). On the Google issuer it also applies to service-account ID tokens on the external bearer path: when set, a service account must match it as well as `allowed_gcp_projects`. A leading `*` makes the entry a suffix match, so `*@<project>.iam.gserviceaccount.com` admits every service account in that project. |
| `allowed_domains` | list of strings | | `user` issuer: restrict **user** principals on both the OIDC federation token path and, for a Google issuer, the [external bearer token](/scion/hosted/single-node/auth/#external-bearer-tokens-google-credential-pass-through) path to these email domains (exact, case-insensitive, no wildcards or subdomain matching; the token's email must be verified). The Hub sign-in policy still applies on the external bearer path. Never consulted for service accounts. Hub issuer with `accept_user_tokens`: restrict that hub's user access credentials to these email domains, with the same matching. Not allowed on any other issuer. |
| `accept_user_tokens` | boolean | `false` | `issuer_type: hub` only. Accept user access credentials (`scion_token_kind: user`) issued by this peer Hub. Such a credential must carry `email` with `email_verified: true` and no agent claims (`project_id`, `agent_name`, `ancestry`, `root_user`), and must pass `allowed_emails` and `allowed_domains`. Read on every request: a change applies to the next request. Requires the `federation.project_visitors` experiment; while it is off, these credentials are refused. Agent identity tokens from the issuer are not affected. |
| `allowed_gcp_projects` | list of strings | | Google issuer only. Admit **service-account** principals whose GCP project ID (parsed from the service account email) is listed. Empty admits no service accounts. Every service account in a listed project is admitted unless `allowed_emails` is also set. Distinct from `allowed_projects`, which matches Scion project IDs. |
| `allow_visitor_grants` | bool | `false` | `issuer_type` `user` or `hub` only. Lets holders of `project.manage_visitors` (project owners and admins, hub admins) grant visitor access to users of this issuer, by email, while the `federation.project_visitors` experiment is on; granting also needs every permission of the `project-visitor` role on the project. The email must also pass `allowed_emails` and `allowed_domains`. A granted user's first request from this issuer with that email (present, and verified where the token carries `email_verified`) links the grant to the token's subject. When `false`, the Hub refuses visitor grants for the issuer, links no new visitor, and refuses the issuer's linked visitors on their next request (`403`). Their grants are kept, so setting it back to `true` restores access with no grant change. In the web UI it is the switch **Allow project owners to grant visitor access to users from this issuer** on **Admin > Federation**. |

### OIDC Login (`server.oidc_login`)

Configuration for an external OIDC provider used for Web UI user login.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `enabled` | bool | `false` | Enable the external OIDC login provider. |
| `display_name` | string | | The human-readable label shown on the login button (e.g. `"Corporate SSO"`). |
| `issuer_url` | string | | The exact OIDC issuer URL. Used to perform discovery via `{issuer_url}/.well-known/openid-configuration`. |
| `client_id` | string | | The OAuth2/OIDC Client ID. |
| `client_secret` | string | | The OAuth2/OIDC Client Secret (can be empty for public OIDC clients). |
| `scopes` | list of strings | `["openid", "email", "profile"]` | Overrides the default scopes requested during login. |

### Project Defaults (`project_defaults`)

Configuration for project-level default behaviors across the Hub. Unlike most other server configurations, `project_defaults` is declared as a **top-level section** in `settings.yaml` (outside of the `server:` block).

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `default_scratchpad` | bool | `true` | If enabled, automatically provisions a default `scratchpad` shared directory when a new project is created. |

**Example:**
```yaml
# Declared at the top level of settings.yaml
project_defaults:
  default_scratchpad: true
```

## Environment Variables

:::tip[Two-Layer Environment Variable Contract]
- **Layer-0 (process / infrastructure)** settings use the `SCION_SERVER_*` prefix and override `settings.yaml` on that node.
- **Layer-1 (Hub operational)** settings are database-authoritative (`hub_settings`) and use `SCION_SEED_*` for initial seeding only. Setting a Layer-1 key with `SCION_SERVER_*` on a Hub-enabled process fails startup (see [Settings Precedence — Hub server settings](/scion/reference/settings-precedence/#hub-server-settings-strict-two-layer-model) and [Admin Settings Model](/scion/reference/admin-settings/)).
:::

Layer-0 server settings can be overridden via environment variables using the `SCION_SERVER_` prefix, and seedable Layer-1 settings use the `SCION_SEED_` prefix (`SCION_SEED_SERVER_` for `server.*` keys). Write each path segment in upper case and drop the underscores inside a multi-word field name: `read_timeout` becomes `READTIMEOUT`, not `READ_TIMEOUT`. A name that the Hub does not recognise is ignored and logged as a warning at startup, with a suggested spelling where one exists. An exported but empty `SCION_SERVER_*` or `SCION_SEED_*` variable is treated as unset, so it never overrides a configured value. Each key's working variable is listed as `x-env-var` in the [settings schema](https://github.com/GoogleCloudPlatform/scion/blob/main/pkg/config/schemas/settings-v1.schema.json).

There are two exceptions to the pattern:

- Every setting under `server.broker` uses the `RUNTIMEBROKER` segment, for example `server.broker.port` -> `SCION_SERVER_RUNTIMEBROKER_PORT` and `server.broker.broker_id` -> `SCION_SERVER_RUNTIMEBROKER_BROKERID`.
- `server.hub.public_url` is seeded by `SCION_SEED_SERVER_HUB_ENDPOINT` (`SCION_SEED_SERVER_HUB_PUBLICURL` sets nothing). On broker-only processes, `SCION_SERVER_HUB_ENDPOINT` remains accepted as the Hub URL to connect to.

Other spellings of a key are accepted as aliases and set the same key: the spelling that keeps a field's underscores (`SCION_SEED_SERVER_HUB_ADMIN_EMAILS`, `SCION_SERVER_LOG_LEVEL`), the broker names under the `BROKER` segment (`SCION_SERVER_BROKER_PORT`, `SCION_SERVER_BROKER_BROKER_ID`) and the flattened CORS names (`SCION_SERVER_HUB_CORSENABLED`). Prefer the canonical names above. When a key's name and one of its aliases are both set, the canonical name wins; when only aliases are set, the alias that sorts first wins. At startup the server logs a warning for each alias that is set, naming the variable to use instead, and says so when another spelling of the same key overrides it. Aliases will be removed after the next release.

When it starts, the server checks every Layer-0 `SCION_SERVER_*` and every `SCION_SEED_*` variable it reads for a boolean, integer or number setting. It does not check a `SCION_SEED_*` variable of a setting that seeding does not seed, or an alias that another spelling of the same key overrides, since nothing reads those values. List values, such as the port list `SCION_SERVER_HUB_CONDUIT_TCPALLOWEDPORTS`, are not checked at this step. A boolean takes `true`/`false`, `1`/`0` or `t`/`f`, so `SCION_SEED_SERVER_HUB_AUTOSUSPENDSTALLED=false` turns the seeded setting off. A value that does not parse, for example `SCION_SEED_SERVER_HUB_AUTOSUSPENDSTALLED=maybe`, stops the server with an error that names the variable and its setting (never the value). An empty value is unset and is not checked.

:::caution[Upgrade note]
Many alias spellings, for example `SCION_SERVER_BROKER_PORT`, `SCION_SERVER_HUB_CORS_ENABLED` and `SCION_SERVER_LOG_LEVEL`, used to be ignored by the Hub and reported at startup as matching no setting. They now take effect. Before upgrading, remove any such variable that you do not want applied.

Seed variables also cover the Layer-1 settings that live at the top level of `settings.yaml` (`telemetry`, `default_timezone`, `default_gcp_identity_mode`, `default_gcp_identity_service_account_id`, `default_harness_config`, `quotas`, `agent_secrets`, `broker_policy`, `project_defaults`) via `SCION_SEED_*` (for example `SCION_SEED_DEFAULTTIMEZONE`), and `SCION_SERVER_*` covers Layer-0 `server.project_storage` (and the deprecated `server.workspace_storage`) and `server.native_chat`. A value that does not parse for one of these keys (for example `SCION_SEED_QUOTAS_ENFORCEBROKERQUOTAS=maybe`) makes the server fail to load its configuration at startup.
:::

`server.log_format` and `server.env` have no environment variable. Neither is read by the Hub: both are accepted so existing settings files still load. The log output format is chosen at startup; set `SCION_LOG_GCP=true` for Cloud Logging JSON. `server.log_level` (or `SCION_SERVER_LOGLEVEL`) is applied when the server starts, and again when a file-mode admin server-config save or reload re-reads the config; clearing it reverts to `info`. `--debug` and `SCION_LOG_LEVEL` take precedence over it (see [Precedence](/scion/hosted/single-node/observability/#precedence)). Upgrade note: a Hub whose settings still contain `server.log_level: debug` from an earlier change now starts at `debug`, because earlier releases ignored the setting at startup.

`server.keyring_file` (`--keyring-file`, `SCION_SERVER_KEYRING_FILE`) is an experimental signing-key pilot. It is the path of a version-1 JSON keyring file holding versioned signing and encryption keys. Mount the file through your secret delivery mechanism; only the path belongs in settings. The hub and web server process reads it once at startup, and `--role relay` never reads it. Startup is refused when:

- the `server.secret_rotation` experiment is off;
- `--session-secret`, `SCION_SERVER_SESSION_SECRET` or `SESSION_SECRET` is also set;
- the file is invalid (unknown fields, duplicate key IDs, more than three entries per ring, inconsistent deadlines or key lengths);
- the file is writable or executable by others, or readable by others without `server.keyring_file_allow_world_readable`;
- `signing.emit` is `legacy` and the active signing key is not listed in `signing.legacy_read_ids` (it would issue values without a key ID that no reader accepts);
- `encryption.write_format` is `v1` and the active encryption key is not listed in `encryption.legacy_v1_read_ids`;
- the local cipher cannot satisfy the database encryption policy (when a policy row is present in the database, the Hub must run with `server.keyring_file`, write `enc:v2:` under an allowed writer key ID, and hold every required reader key ID; legacy-mode startup without a keyring file is refused).

In this release web session cookies, signed skill file download URLs, artifact view URLs, list pagination cursors, attachment delivery URLs and port page links (the `hub.port_view` [experiment](/scion/reference/experiments/)) use the keyring's signing ring. The active generation signs new cookies, and cookies signed by any generation in the file are accepted until that generation's `verify_until`. Download URLs, view URLs, cursors, delivery URLs and page links are signed by the active generation. One that carries no key ID (the only form this release writes) is accepted when a generation listed in `signing.legacy_read_ids` signed it; one that carries a key ID is accepted only from that generation. Either way, acceptance ends at that generation's `verify_until`. An unknown key ID is refused. Once the active generation reaches its `sign_until`, the server stops issuing them: skill file URLs are handed out unsigned, so brokers cannot download local-storage skill files, new artifact views and share-link views answer `503`, a list page that needs a continuation cursor answers `500`, attachment deliveries get no download URL, and opening an exposed port from the hub serves it through the port's own link instead of a page link. `/readyz` also reports `signing_issuance_closed`. A cursor has no lifetime of its own: it stops working when its generation reaches `verify_until`, and the client must restart the listing from the first page. Conduit relay admission tokens, and relay-peer request signatures when `server.hub.conduit.peer_secret` is unset, also use the signing ring: the active generation issues them (including the key ID when `signing.emit` is `"versioned"`, as `ca3.<kid>.<sealed>` on admission tokens and `X-Conduit-Peer-Key-Id` with `X-Conduit-Peer-Signature-Version: 2` on relay-peer signatures, and omitting the key ID when `signing.emit` is `"legacy"`), a value carrying a key ID is accepted only from that generation (before its `verify_until`), and a value without a key ID is accepted only from a generation listed in `signing.legacy_read_ids` (before its `verify_until`), so list every generation any replica issues without a key ID there; issuance stops once the active generation reaches its `sign_until`. A dedicated `peer_secret` is unaffected by the keyring. The `local` secret backend, Hub-scoped secrets stored without an external secret backend (such as the GitHub App private key and webhook secret and chat integration tokens and signing secrets), and all Hub-stored infrastructure backups in the database (signing keys for agent and user tokens, skill downloads, artifact views, attachment delivery, list cursors, and port page links; the OIDC signing key and `oidc_signing_keyset`; and the Conduit grant key ring) share the Hub's versioned value cipher (`enc:v1:` or `enc:v2:<kid>:`), keyed from the keyring's `encryption` ring when `server.keyring_file` is set (or from the legacy key otherwise; the legacy key is derived from the session secret, so without a keyring file the default `local` secret backend still encrypts Hub-scoped integration secrets; values are stored as plaintext only when neither a keyring file nor a session secret is configured, or when no secret backend could be initialized, and plaintext rows are refused once a database encryption policy exists). At startup, before any key synchronization or backup write, a startup encryption audit scans and authenticates all locally stored secret payloads (skipping reference-only rows), classifies `audit.by_format` and `audit.by_kid` by the key that actually authenticated each payload, and validates the decrypted structure of Hub-scoped infrastructure backups. Unreadable records are preserved and never overwritten: in keyring mode, any unreadable infrastructure backup keeps the Hub not ready (`/readyz` returns `503` with `reason: "backup_unreadable"`), while in legacy mode the Hub logs an `UNHEALTHY` error naming the affected record IDs and continues serving without overwriting them. Inspect a Hub replica's active and accepted key IDs, encryption policy, startup audit counts, and readiness reasons with `GET /api/v1/admin/keys/status` (behind the `server.secret_rotation` [experiment](/scion/reference/experiments/)) or on the server host with `scion server keys status`, `scion server keys check`, and `scion server keys verify` (see [`GET /keys/status`](/scion/reference/api/#admin-apiv1admin) and [`scion server`](/scion/reference/cli/#scion-server)). The admin API never returns or accepts this setting.

The Hub's agent and user JWTs (access, refresh, CLI and test-login tokens) also use the keyring's signing ring. The active generation signs new JWTs (setting the JWT protected `kid` header to the active generation's key ID when `signing.emit` is `"versioned"` or `server.jwt.emit_version` is `"keyring"`, and omitting `kid` when `emit` is `"legacy"`). A JWT is accepted only by the generation its key ID names, or, for a JWT without a key ID, by a generation listed in `legacy_read_ids` (while `server.jwt.accept_legacy` is true), each until its `verify_until`. An unknown key ID never falls back to another key. Once the active generation reaches its `sign_until`, the server stops issuing JWTs. Setting `server.jwt.emit_version: "keyring"` refuses startup when `server.keyring_file` is not configured or no usable file keyring was loaded, when the signing ring has no active generation, or when an explicit agent or user JWT signing key is set. With a keyring file every signing purpose uses the signing ring's generations (`SharedSigningSecret` is left unset so no consumer reads a `legacy` signing entry outside the ring), and the Hub does not sign or verify JWTs with any stored `agent_signing_key` or `user_signing_key` record, and neither rewrites, republishes nor deletes those records. The startup encryption audit described above still decrypts and checks them, so an unreadable one keeps the Hub not ready (`backup_unreadable`) even though no JWT uses it. If the file is missing, unreadable or incomplete, startup is refused rather than falling back to those records. While a `legacy` entry is present in the signing ring and listed in `legacy_read_ids`, its JWT keys equal the keys earlier releases derived from the same session secret, so tokens issued before the keyring file keep validating; once `legacy` has been retired from the keyring file, the Hub starts and signs without a `legacy` entry.

Without `server.keyring_file` (legacy mode), the Hub holds one key, which is the keyring's `legacy` generation. It accepts the values it issues (which carry no key ID) and, so that a rollback from a keyring file whose active generation is `legacy` keeps working, the versioned values that carry the key ID `legacy`: `enc:v2:legacy:` stored secrets, `ad2.legacy.` attachment delivery URLs, `c2.legacy.` list cursors and `ca3.legacy.` Conduit relay admission tokens. A versioned value that carries any other key ID is refused, even when it was produced with the same key. Agent and user JWTs are accepted in legacy mode only when the protected `kid` header is absent or is `legacy`; a JWT with any other `kid` is refused, even when its signature verifies.

File permissions: mount the keyring file with mode 0400 (0440 when a group must read it), for example Kubernetes `defaultMode: 0400`. A world-readable keyring file (such as the Kubernetes Secret volume default 0644, or 0444) refuses startup unless the operator sets `server.keyring_file_allow_world_readable` (`--keyring-file-allow-world-readable`, `SCION_SERVER_KEYRING_FILE_ALLOW_WORLD_READABLE`; default false), which loads it with a warning. A file writable or executable by others is always refused, and a group-readable file loads with a warning. The override is operator-only: the admin API never returns or accepts it.

:::caution[Keep reader keys until secret-backend migration completes]
Keep every encryption reader key in the keyring until the Hub's stored-value backend migration (`secret-hub-id-migration`) is complete and verified. Dropping a reader key before every locally stored secret has been decoded, written, and verified in the external secret backend leaves remaining stored values undecryptable and prevents the migration from repairing or completing them. `scion server keys status` warns and `scion server keys check` refuses (exit `2`) when a candidate keyring would drop a needed reader key while `secret-hub-id-migration` is not marked complete.
:::

**Examples (Layer-0 `SCION_SERVER_*` and Layer-1 `SCION_SEED_*`):**
- `server.hub.port` (Layer-0) -> `SCION_SERVER_HUB_PORT`
- `server.hub.gcp_project_id` (Layer-0) -> `SCION_SERVER_HUB_GCPPROJECTID`
- `server.hub.gcp_ambient_identity` (Layer-0) -> `SCION_SERVER_HUB_GCPAMBIENTIDENTITY`
- `server.hub.gcp_iam_check_mode` (Layer-1 seed) -> `SCION_SEED_SERVER_HUB_GCPIAMCHECKMODE`
- `server.hub.gcp_iam_deny_unknown_policy` (Layer-1 seed) -> `SCION_SEED_SERVER_HUB_GCPIAMDENYUNKNOWNPOLICY`
- `server.hub.admin_emails` (Layer-1 seed) -> `SCION_SEED_SERVER_HUB_ADMINEMAILS`
- `server.hub.stalled_threshold` (Layer-1 seed) -> `SCION_SEED_SERVER_HUB_STALLEDTHRESHOLD`
- `server.hub.auto_suspend_idle` (Layer-1 seed) -> `SCION_SEED_SERVER_HUB_AUTOSUSPENDIDLE`
- `server.hub.idle_suspend_after` (Layer-1 seed) -> `SCION_SEED_SERVER_HUB_IDLESUSPENDAFTER`
- `server.hub.auto_shutoff_enabled` (Layer-1 seed) -> `SCION_SEED_SERVER_HUB_AUTOSHUTOFFENABLED`
- `server.hub.auto_shutoff_time` (Layer-1 seed) -> `SCION_SEED_SERVER_HUB_AUTOSHUTOFFTIME`
- `server.hub.auto_shutoff_timezone` (Layer-1 seed) -> `SCION_SEED_SERVER_HUB_AUTOSHUTOFFTIMEZONE`
- `server.hub.auto_shutoff_exempt_projects` (Layer-1 seed) -> `SCION_SEED_SERVER_HUB_AUTOSHUTOFFEXEMPTPROJECTS`
- `server.hub.background_liveness_cap_local` (Layer-1 seed) -> `SCION_SEED_SERVER_HUB_BACKGROUNDLIVENESSCAPLOCAL`
- `server.hub.background_liveness_cap_reserved` (Layer-1 seed) -> `SCION_SEED_SERVER_HUB_BACKGROUNDLIVENESSCAPRESERVED`
- `server.hub.content_url` (Layer-1 seed) -> `SCION_SEED_SERVER_HUB_CONTENTURL`
- `server.hub.content_url_allow_same_site` (Layer-1 seed) -> `SCION_SEED_SERVER_HUB_CONTENTURLALLOWSAMESITE`
- `server.hub.monitoring_dashboard_url` (Layer-1 seed) -> `SCION_SEED_SERVER_HUB_MONITORINGDASHBOARDURL`
- `server.hub.observability.metrics_enabled` (Layer-1 seed) -> `SCION_SEED_SERVER_HUB_OBSERVABILITY_METRICSENABLED`
- `server.hub.observability.tracing_enabled` (Layer-1 seed) -> `SCION_SEED_SERVER_HUB_OBSERVABILITY_TRACINGENABLED`
- `server.auth.user_access_mode` (Layer-1 seed) -> `SCION_SEED_SERVER_AUTH_USERACCESSMODE`
- `server.broker.enabled` (Layer-0) -> `SCION_SERVER_RUNTIMEBROKER_ENABLED`
- `server.broker.container_hub_endpoint` (Layer-0) -> `SCION_SERVER_RUNTIMEBROKER_CONTAINERHUBENDPOINT`
- `server.broker.state_dir` (Layer-0) -> `SCION_SERVER_RUNTIMEBROKER_STATEDIR`
- `server.broker.broker_id` (Layer-0) -> `SCION_SERVER_RUNTIMEBROKER_BROKERID`
- `server.database.url` (Layer-0) -> `SCION_SERVER_DATABASE_URL`
- `server.database.allow_shadowed_schema` (Layer-0) -> `SCION_SERVER_DATABASE_ALLOWSHADOWEDSCHEMA`
- `server.database.relay_role` (Layer-0) -> `SCION_SERVER_DATABASE_RELAYROLE`
- `server.auth.dev_mode` (Layer-0) -> `SCION_SERVER_AUTH_DEVMODE`
- `broker_policy.admin_managed_only` (Layer-1 seed) -> `SCION_SEED_BROKERPOLICY_ADMINMANAGEDONLY`
- `server.secrets.backend` (Layer-0) -> `SCION_SERVER_SECRETS_BACKEND`
- `server.secrets.gcp_project_id` (Layer-0) -> `SCION_SERVER_SECRETS_GCPPROJECTID`
- `server.secrets.gcp_credentials` (Layer-0) -> `SCION_SERVER_SECRETS_GCPCREDENTIALS`
- `server.secrets.gcp_replication_locations` (Layer-0) -> `SCION_SERVER_SECRETS_GCPREPLICATIONLOCATIONS`
- `server.scheduler.interval_seconds` (Layer-0) -> `SCION_SERVER_SCHEDULER_INTERVALSECONDS`
- `server.scheduler.max_concurrency` (Layer-0) -> `SCION_SERVER_SCHEDULER_MAXCONCURRENCY`

A value in `settings.yaml`, or in a `SCION_*` environment variable other than the `SCION_SERVER_*` and `SCION_SEED_*` variables the server checks at startup (see above), that does not parse for its key (for example a string where a number is expected) is ignored for that key only. The key falls back to its default, or stays unset, even when the bad value came from the environment and overrode a valid file value. A warning naming the key (never the value) is logged once. Every other key still applies, so one bad value no longer turns off unrelated Hub features. The server's own configuration is not covered: a value in the `server` section of `settings.yaml`, or a `SCION_SERVER_*` variable, that does not parse can make the server ignore the whole `server` section, at startup or when it reloads settings.

### Logging Environment Variables

These environment variables control server-side logging behavior. They are not part of the `settings.yaml` structure.

| Variable | Description | Default |
| :--- | :--- | :--- |
| `SCION_LOG_GCP` | Enable GCP Cloud Logging JSON format on stdout | `false` |
| `SCION_LOG_LEVEL` | Log level: `debug`, `info`, `warn` or `error`, optionally followed by per-component levels such as `info,hub.auth=debug`. See [Controlling the Log Level](/scion/hosted/single-node/observability/#controlling-the-log-level). | `info` |
| `SCION_DEBUG` | Deprecated alias for `SCION_LOG_LEVEL=debug`. Any non-empty value enables it, and a warning is printed to stderr once. `SCION_LOG_LEVEL` wins if both are set. Ignored (no warning) by `scion` commands in agent CLI mode; see [Debugging an agent](/scion/hosted/single-node/observability/#debugging-an-agent). | - |
| `SCION_CLOUD_LOGGING` | Send logs directly to Cloud Logging via client library | `false` |
| `SCION_CLOUD_LOGGING_LOG_ID` | Log name in Cloud Logging for application logs | `scion-server` |
| `SCION_GCP_PROJECT_ID` | GCP project ID for Cloud Logging (priority 1) | auto-detect |
| `GOOGLE_CLOUD_PROJECT` | GCP project ID for Cloud Logging (priority 2) | - |
| `SCION_SERVER_REQUEST_LOG_PATH` | Write HTTP request logs to a file at this path. Each line is a JSON object in `HttpRequest` format. When not set, request logs follow the default routing (stdout in background mode, suppressed in foreground mode, Cloud Logging when enabled). | (disabled) |

See the [Local Development Logging guide](/scion/contributing/logging/) for details on log formats, request log fields, and Cloud Logging integration.

### Shutdown and Signals

Once its startup has installed signal handling, `scion server start` (the Hub, Web and co-located broker process) shuts down gracefully on either `SIGINT` (Ctrl+C) or `SIGTERM` (`systemctl stop`, Kubernetes, Cloud Run, container stop): from the first signal, `/healthz` and `/readyz` return `503` (`status: unhealthy` / `status: not_ready`, `reason: shutting down`), new requests other than health checks and Runtime Brokers' own requests are refused with a retryable `503` (`Retry-After`), SSE streams end, the Conduit relay (or ingress proxy) drains, the co-located Runtime Broker instances drain their in-flight launches while the in-process Hub still accepts their launch reports, and the Hub holds its listeners open for the bounded lame-duck window (`shutdown_lame_duck`, when non-zero) so load balancers observe the unhealthy probes before the Hub closes its listener, drains in-flight HTTP requests, closes the audit writer, and flushes and closes its logs (see [`shutdown_grace`](#conduit-serverhubconduit), [`shutdown_lame_duck`](#conduit-serverhubconduit), and **Shutdown** under [Log delivery guarantees](#log-delivery-guarantees) for the full order and budgets). A second `SIGINT` or `SIGTERM` forces the shutdown: the server stops waiting for the drain, closes the audit writer, flushes its logs within a short bound and exits with status 1. An orchestrator that escalates to `SIGKILL` after its grace period also terminates the process immediately. To stop the server cleanly, send `SIGINT` or `SIGTERM`, or use `scion server stop`.

- **Early startup.** A `SIGINT` or `SIGTERM` that arrives during early startup, before signal handling is installed, normally ends the process without a drain, as before. If the server installs its signal handling while such a signal is still being handled, it may instead run the graceful shutdown.
- **Foreground runtime broker** (`scion broker start --foreground`). When the broker owns its port record (the normal case), it saves the record and then installs its own `SIGTERM` handler. Once that handler is installed, a `SIGTERM` removes the port record; the process then either ends (if the server has not installed its signal handling yet) or runs the single graceful shutdown. The record removal and the start of the graceful shutdown run concurrently, with no order between them. A `SIGTERM` that arrives after the record is saved but before the broker's handler is installed ends the process by default and can leave the record behind. On a normal exit the broker also removes its record.
- **Other signals.** Signals the server does not handle keep their default behavior. For other termination signals, for example `SIGHUP` or `SIGQUIT`, that ends the process without a drain.

If the Hub fails to start (for example, when operational settings cannot be loaded), the server logs `Hub server failed to start: <error>`, flushes its logs, and exits with status 1.

### Log delivery guarantees

Server logging is best effort. Losses in the modes below are counted, never retried, and there is no exactly-once delivery: a record can be lost, and on some platforms it can appear twice (see **Duplicates** below). This section describes what the code guarantees; nothing here is a measured ingestion rate.

**Local acceptance is not remote ingestion.** A record counts as written when the local handler accepts it: the stdout write returned, or the Cloud Logging client put the entry in its in-memory buffer (8 MiB for application logs). The client sends buffered entries to Cloud Logging later, in the background. Nothing in the Hub confirms that an entry reached Cloud Logging, so no metric reports a delivery ratio for the Cloud path.

**Paths.**

- **stdout** (plain JSON, or Cloud Logging JSON with `SCION_LOG_GCP=true`): written synchronously by the logging call. On Cloud Run and GKE the platform ships stdout to Cloud Logging; on other hosts that depends on the host's log agent (for example the Ops Agent on Compute Engine). That shipping is outside the Hub.
- **Direct Cloud Logging** (`SCION_CLOUD_LOGGING=true`): the client library buffers and sends entries asynchronously. A circuit breaker probes the client by flushing it every 30 seconds; after 3 consecutive failed flushes it opens and the Hub stops feeding the Cloud path (stdout logging continues where a stdout handler is configured; see the `circuit_open` row). It probes again at the first 30-second check at least 60 seconds after opening (about 90 seconds with the defaults, and about every 90 seconds while probes keep failing) and closes when a probe succeeds. The request log (`scion_request_log`), message log (`scion-messages`) and artifact decision log (`scion-artifacts`) share the same client and circuit.
- **Decision-log audit records** (`scion.audit`): queued on a bounded asynchronous writer (2,048 records, 2 MiB) with one worker, a 2-second write budget per record and a 5-second drain at shutdown. The worker writes to the same handler chain as other logs, so the stdout and Cloud rules above apply after it.

**Loss modes.** Each loss mode below increments `scion.logging.write.failures{writer, reason}`. Losses outside these modes are not counted, for example: a process ended by a termination signal it does not handle (for example `SIGINT` or `SIGTERM` before `scion server start` installs its signal handling, or `SIGHUP` or `SIGQUIT` at any time; see **Shutdown**), a process killed by `SIGKILL` or the OOM killer, an unrecovered panic, a failed stdout write outside the audit writer, an OTel log export failure, and a request-log file write failure.

| `writer` | `reason` | Meaning |
| :--- | :--- | :--- |
| `audit` | `queue_full` | The writer's queue was full (record count or bytes); the new record was dropped. |
| `audit` | `oversize` | The record exceeded the per-record limits; it was rejected, not truncated. |
| `audit` | `unsupported` | The record held a value kind the writer does not copy; it was rejected. |
| `audit` | `closed` | The record arrived after the writer closed (shutdown). |
| `audit` | `error` | The inner handler returned an error or panicked. |
| `audit` | `timeout` | The write exceeded its 2-second budget. The record may still be written later; it is counted once, as a timeout. |
| `audit` | `shutdown` | The record was still queued when the 5-second shutdown drain ended. |
| `cloud` | `error` | The Cloud Logging client reported an error (a failed batch send, an invalid or oversized entry). One count per reported error, not per record. Under an error storm the client skips some reports, so this undercounts. |
| `cloud` | `queue_full` | The client's buffer was full and it dropped the entry. |
| `cloud` | `circuit_open` | The record was dropped from the Cloud path because the circuit breaker was open or probing. Application and message logs still go to stdout, except on Cloud Run, where the Hub leaves out their stdout handler (see **Duplicates**). The request log has no stdout copy while Cloud Logging is on; it keeps a file copy only if `SCION_SERVER_REQUEST_LOG_PATH` is set. Otherwise the dropped record is lost from Cloud Logging and stdout (an OTel log copy, when OTel logging is enabled, is unaffected). |
| `cloud` | `flush_error` | A periodic, probe or shutdown flush failed, timed out, or was skipped because an earlier flush was still running. A failed flush usually reports errors the client already counted as `error`, so the two can count the same incident. |

`scion.logging.write.records{writer="audit"}` counts records the audit writer's handler accepted. There is no `records` series for `writer="cloud"`, because a client buffer accept is not ingestion. Cloud Logging client errors are counted in `scion.logging.write.failures{writer=cloud,reason=error|queue_full}` and printed once to stderr as `logging client: <error>`. They are deliberately not sent through the structured logger (stdout JSON, OTel or Cloud Logging), to avoid feeding errors back into a failing Cloud Logging pipeline. Under an error storm the client drops some errors before the hook, so the count may be low.

**State signals.**

- `scion.logging.writer.stalled{writer}` is 1 while an audit write has been in flight longer than its budget. Records keep queuing, then drop as `queue_full`.
- `scion.logging.writer.circuit_open{writer="cloud"}` is 1 while the circuit breaker is open or probing.
- `scion.logging.queue.depth{writer}` and `scion.logging.write.late_returns{writer}` (writes that finished after being counted as timeouts; not failures).
- `/healthz` key `audit_log_writer`: `healthy`, `degraded: recent write failures` (a failure in the last 5 minutes), `degraded: writer stalled` or `degraded: writer closed`.
- `/healthz` key `cloud_logging`, present only when direct Cloud Logging is configured: `healthy` or `degraded: <reason> (<counts>)`. The reason is `circuit open` (the circuit breaker is open or probing), `consecutive flush failures` (3 flushes in a row failed, the latest in about the last 5 minutes) or `write failure ratio above 1%` (`error` plus `queue_full` exceed 1% of the records handed to the client in about the last 5 minutes, once at least 500 records were handed over). A single failed write is counted but does not degrade the key. The counts cover about the last 5 minutes (ten 30-second slots, so 4.5 to 5 minutes) and hold only numbers. `error` counts client error reports, not records: one failed batch is one report. Example: `degraded: write failure ratio above 1% (window=5m0s writes=1200 error=9 queue_full=6 flush_error=0 circuit_open=0 ratio=1.25%)`. The ratio shown is rounded up to a whole 0.01%.

Both health keys are non-critical: they can make `/healthz` report `degraded`, never `unhealthy`, and they do not affect `/readyz`. The metrics are exported only when Hub metrics export is on ([`server.hub.observability.metrics_enabled`](#observability-export-serverhubobservability), or `server.hub.gcp_project_id` while that switch is unset; metric group `SCION_METRICS_LOGGING`); the counters and health keys work without it. `deploy/monitoring/alert-policies.yaml` defines WARNING policies for write failures, a stalled writer and an open circuit. They take effect only when applied to Cloud Monitoring.

**Shutdown.** On a graceful shutdown (which signals trigger it, and when, is described in [Shutdown and Signals](#shutdown-and-signals)) the Hub drains its servers, closes the audit writer (up to 5 seconds), flushes and shuts down metrics and traces, then flushes the message and request logs, stops the circuit breaker, and flushes and closes the Cloud Logging client. Because the metric exporter has already shut down, failures counted during these final log flushes are never exported; a failed final flush of the main Cloud log still prints `error flushing Cloud Logging: ...` to stderr. A process that ends without a graceful shutdown skips these steps, for example: a `SIGINT` or `SIGTERM` during early startup, another termination signal the server does not handle (for example `SIGHUP` or `SIGQUIT`), or `SIGKILL`. Queued audit records and buffered Cloud Logging entries are then lost and not counted. A Hub startup failure (`Hub server failed to start`) returns an error instead of exiting immediately, so the deferred log flush runs before the process exits with status 1. Known third-party hazard (pre-existing, not observed): in the Cloud Logging client (`cloud.google.com/go/logging` v1.13.2), a record logged after the client is closed whose send then fails reports the error on a closed channel, which panics; whether this can happen during Hub shutdown has not been determined.

**Duplicates.** When direct Cloud Logging is on and the `K_SERVICE` environment variable is set (Cloud Run), the Hub leaves out the stdout handler for application logs and the message log, so it sends each of those records on one path only (the direct client) and does not itself create a duplicate. Without `K_SERVICE` (GKE, Compute Engine, other hosts) both paths stay on. If that platform also ships stdout to Cloud Logging, each record can appear twice, once per path. This follows from the code; it has not been observed on a deployment. To avoid it there, turn off one of the two paths: direct Cloud Logging, or the platform's stdout collection.

### Boolean Environment Variable Parsing (`parseBoolEnv`)

The server reads the variables listed under [Tracked Boolean Variables](#tracked-boolean-variables) directly, with the `parseBoolEnv` parser. These rules apply only to them; a `SCION_SERVER_*` or `SCION_SEED_*` variable for a boolean setting takes only `true`/`false`, `1`/`0` or `t`/`f`, and a value that does not parse stops the server at startup (see [Environment Variables](#environment-variables)).

- **Supported Truthy Values:** `true`, `1`, `t`, `yes`, `y`, `on` (case-insensitive, whitespace-trimmed).
- **Supported Falsy Values:** `false`, `0`, `f`, `no`, `n`, `off` (case-insensitive, whitespace-trimmed).
- **Safety Warnings:** Unset or empty values are `false`. An **unrecognized non-empty value** (e.g., `SCION_LOG_GCP=trur`) triggers a **warning at startup** and is treated as `false`.

#### Tracked Boolean Variables:

| Variable | Description | Default |
| :--- | :--- | :--- |
| `SCION_TRACING_ENABLED` | Enables Hub trace export when `server.hub.gcp_project_id` is set and [`server.hub.observability.tracing_enabled`](#observability-export-serverhubobservability) is unset. Ignored when that switch is set. | `false` |
| `SCION_LOG_GCP` | Enables Google Cloud Logging JSON format on standard output. | `false` |
| `SCION_REQUIRE_STABLE_SIGNING_KEY` | Demands a persistent session/JWT signing key. When enabled, startup aborts (fail-closed) if no stable key/secret can be resolved in hosted mode, preventing JWT signature mismatches across replica restarts. | `false` |

### Hub Endpoint Resolution

The Hub's public URL is a Layer-1 operational setting (`endpoints.public_url`). At startup, a valid `endpoints.public_url` value in the database (`managed` or `seeded`, seeded from `settings.yaml` > `SCION_SEED_SERVER_HUB_ENDPOINT` > defaults) takes precedence; when no valid database value is present, the Hub falls back to the operator-configured endpoint (`--base-url`, `SCION_SERVER_BASE_URL`, `settings.yaml`, or the derived fallbacks below). See [`server.hub.public_url`](/scion/reference/admin-settings/#serverhubpublic_url-database-authoritative-public-url).

On a server that runs the Hub, the operator-configured fallback endpoint is resolved in this order:

1. The `--base-url` flag — the server's public base URL (also used for OAuth redirects).
2. `SCION_SERVER_BASE_URL` — the server's public base URL (also used for OAuth redirects).
3. `server.hub.public_url` in `settings.yaml`.
4. `hub.endpoint` (or `SCION_HUB_ENDPOINT`) — deprecated, see below.
5. **IAP Audience Derivation** (in Hosted HA mode with IAP authentication):
   - For **Cloud Run** IAP audiences (`/projects/<number>/locations/<region>/services/<service>`), Scion can auto-derive the Hub's URL using the legacy Cloud Run URL format (`https://<service>-<number>.<region>.run.app`). Newer Cloud Run services use a different URL format (`https://<service>-<hash>-<region>.a.run.app`) where the hash cannot be derived from the project number — for those services, set `SCION_SERVER_BASE_URL` explicitly instead of relying on auto-derivation.
     The derived URL is the IAP front end, which the Hub's own host does not serve. On a co-located broker (for example, the single-node VM deployment), agents dispatched to Docker therefore receive `http://scion-hub.internal:<hub listen port>` instead. That hostname is mapped to the Docker host gateway, so the agents reach the Hub directly while staying on bridge networking. Agents dispatched to Podman receive `http://host.containers.internal:<port>`, which Podman resolves itself. On rootless Podman 5.0 to 5.2 with pasta networking, that name can be missing or unreachable (fixed in Podman 5.3). A host-gateway mapping has the same gap there, so upgrade Podman if agents cannot reach the Hub. This applies whatever the broker's default runtime is, including Docker or Podman runtime profiles on a Kubernetes-default broker. Agents dispatched to Kubernetes runtime profiles, Cloud Run, or Apple container still receive the derived URL.
   - For **GKE/GCLB** backend-service IAP audiences (`/projects/<number>/global/backendServices/<id>`), a URL cannot be derived from the ID. If `SCION_SERVER_BASE_URL` (or other explicit URL settings) is not set, Scion will log a warning at startup and fall back to `localhost`, which is likely unreachable from dispatched agents.
6. Auto-computed `http://localhost:{port}` (last resort).

A server that runs only the Runtime Broker takes `server.broker.hub_endpoint` (`SCION_SERVER_RUNTIMEBROKER_HUBENDPOINT`), or `server.hub.public_url` (`SCION_SERVER_HUB_ENDPOINT`, which remains accepted on broker-only processes), then `hub.endpoint`; `--base-url` and `SCION_SERVER_BASE_URL` do not apply to it.

**Upgrade note:** `SCION_SERVER_BASE_URL` and `--base-url` no longer pin `endpoints.public_url` above a saved database value. After upgrading, any valid `endpoints.public_url` saved in the database takes effect on Hub startup. The values derived from the Hub endpoint follow it, including the OIDC issuer default and the `cloudrun_invoker` audience default. Check **Admin → Server Config → General** if you previously relied on `SCION_SERVER_BASE_URL` or `--base-url` to override a stale database value.

The server reads its startup settings from the global settings directory (`~/.scion`) only: `hub.endpoint`, `active_profile` and profiles, the co-located broker's default runtime, the `image_registry` check, the broker identity and `auto_provide`, the message broker and plugins, notification channels, cloud logging and maintenance settings. The Hub's system runtime endpoints (`/api/v1/system/runtime` and the image pull) resolve the active profile and runtime from the global settings directory too. Starting the server from inside a project directory does not merge that project's settings into these, and `--global` makes no difference to them. The settings reads made while the server runs (the profiles a Runtime Broker advertises and the Hub's reincarnate image settings) use the global settings directory as well.

Taking the server's endpoint from `hub.endpoint` (or `SCION_HUB_ENDPOINT`) is deprecated: the server logs a warning at startup, `scion doctor` reports it, and the fallback is removed in the next release. Set `server.hub.public_url` or `server.broker.hub_endpoint` instead. A workstation whose `hub.endpoint` is its own loopback URL is not affected.

For local development where the Hub runs on `localhost` but agents are in containers, set `server.broker.container_hub_endpoint` to a container-accessible address like `http://host.containers.internal:8080`.

`server.broker.container_hub_endpoint` is a per-broker setting, unlike `server.hub.agent_endpoint`, which applies to every broker. When it is set, that broker's Docker and Podman agents receive it in place of the agent Hub endpoint, including a public `https://` URL. Remote brokers that do not set it keep giving their agents the public URL. For example, a broker colocated with the Hub can set `http://scion-hub.internal:8080` so its Docker agents reach the Hub over the Docker bridge, and a broker in the Hub's private network can set an internal `https://` address. Agents dispatched to Kubernetes, Cloud Run or Apple container keep the agent Hub endpoint.

Agents refuse to start with a plaintext `http://` Hub URL unless its host is a loopback address or a host alias of the agent's runtime: `host.docker.internal` or `scion-hub.internal` on Docker (each mapped to the host gateway; a co-located broker maps `scion-hub.internal`), and `host.containers.internal` on Podman. An IP address or any other hostname, including an internal one, needs `https://`. On Podman, use `http://host.containers.internal:<port>` rather than `scion-hub.internal`.

When the setting is unset, the co-located broker computes a value itself (the public domain when this host serves it, or a host-gateway address). Apart from the IAP rewrite described above, that computed value only replaces a `localhost` endpoint.

The endpoint resolved above (or `server.hub.agent_endpoint`, if set — see below) is what the co-located broker then forwards to the container, applying its own bridging rules (host-gateway mapping for a hostname on co-located Docker, no rewrite for an already-reachable IP, and the `cloudrun-sandbox` runtime's own link-local logic).

#### The hub a Runtime Broker reports to

A Runtime Broker sends its heartbeat and control channel to `server.broker.hub_endpoint` (`SCION_SERVER_RUNTIMEBROKER_HUBENDPOINT`). On a combo server whose Runtime Broker runs next to the Hub, the Runtime Broker uses the Hub's localhost address when that setting is unset. A server that runs only a Runtime Broker falls back to the CLI's `hub.endpoint` (deprecated, see below). `scion runtime-broker register` and `join` save `server.broker.hub_endpoint` when it is unset, except on a host that runs a local workstation Hub, and never write `hub.endpoint`.

#### Deprecated fallback to the CLI's hub endpoint

`hub.endpoint` and `SCION_HUB_ENDPOINT` are CLI settings. The CLI now keeps its Hubs in a per-user hub list (see [Working with Several Hubs](/scion/hosted/user/multiple-hubs/)), and the server's own endpoints belong in `server.hub.public_url` and `server.broker.hub_endpoint`. The CLI takes its Hub from the root `--hub` flag, then `SCION_HUB_ENDPOINT` (then `SCION_HUB_URL`), then the Hub the current project directory is linked to, then the current Hub (`scion use`); it reads no `hub.endpoint` settings key. When the server's endpoint actually comes from the legacy fallback, the server logs this warning once at startup:

```text
deprecated: the server's hub endpoint came from hub.endpoint/SCION_HUB_ENDPOINT; set server.hub.public_url (SCION_SERVER_HUB_ENDPOINT) or server.broker.hub_endpoint (SCION_SERVER_RUNTIMEBROKER_HUBENDPOINT).
```

There is no warning when removing the fallback would not change the result, for example on a workstation whose `hub.endpoint` is its own loopback address. On a host configured as a server, `scion doctor` reports the same text as its `server-hub-endpoint` check; it cannot see the server's flags, so it warns only when every way the server could run would be affected. Selecting a Hub with `scion use` never changes the endpoint a server advertises.

#### Splitting the agent endpoint from the public URL

`server.hub.agent_endpoint` overrides the endpoint above for agents only — invite links, chat-bridge links, the OIDC issuer default, and the `cloudrun_invoker` audience default keep reading `public_url`. Use it when agents must reach the Hub on an address that would be wrong for a human clicking a link, such as an internal VPC IP in a topology where a proxy fronts the Hub for users. When unset, agents receive the Hub's regular endpoint — `public_url`, or the endpoint the Hub resolves above when `public_url` is itself unset.

The value must be `scheme://host[:port]` only: `http` or `https`, an IP literal or a hostname of letters, digits, `_`, `-`, and `.` (Docker Compose-style service names such as `scion_hub` are accepted), and an optional port — no path, query, fragment, or credentials (a trailing `/` is stripped from an otherwise-bare URL). The Hub rejects anything else at startup with an error naming `server.hub.agent_endpoint`.

**Scope: this value is injected into agents on every runtime broker attached to this Hub, including remote brokers.** Only set it if every broker's agents can reach the address and it is this Hub on each of those networks — otherwise agents dispatched from a remote broker will send their Hub credentials to whatever answers at that address on their own network.

**Security:** with an `http://` value, agent bearer tokens, and the secrets and tokens agents fetch from the Hub, travel **unencrypted** on the network between agents and the Hub. Use `https://` unless that network is trusted and isolated (for example, a private VPC subnet with no untrusted tenants).

#### Plugin API URL and public URL

Broker plugins receive two Hub URLs with their credentials:

- `public_url`: the Hub endpoint resolved above (`server.hub.public_url` from the database, or the operator fallback: `--base-url`, `SCION_SERVER_BASE_URL`, or `settings.yaml`). It is meant for links a person opens in a browser, such as registration links, but no plugin reads it yet (see the warning below).
- `hub_url`: the URL the plugin calls the Hub API on. It is `server.hub.internal_url` when set, and otherwise the same value as `public_url`.

Behind an auth proxy (IAP or a custom OAuth proxy), a VPN or a TLS-terminating load balancer, set `public_url` to the address users reach and `internal_url` to an address the plugins reach directly, such as `http://127.0.0.1:<port>` for plugins running on the Hub host. Self-managed bridges also receive this `hub_url` on reconfigure; the bundled chat-app and a2a-bridge ignore it.

:::caution[Registration links use `hub_url` today]
No plugin reads `public_url` yet. The current Slack, Teams, Telegram (default V2 broker) and Discord plugins build user-facing registration links from `hub_url`, so with `internal_url` set, those links point at the `internal_url` address (for example `http://127.0.0.1:8080/profile/slack?...`), which users usually cannot reach. Discord's `register_url` setting overrides the link address; Slack, Teams and the default Telegram broker have no override yet. Set `internal_url` only if you can accept that, or don't use registration links on those plugins. Plugin support for `public_url` is tracked in [ptone/scion#7978](https://github.com/ptone/scion/issues/7978).
:::

**Security:** plugin API calls are HMAC-signed, but with an `http://` value off loopback they travel unencrypted.

#### Plugin Subprocess Environment (`server.plugins.broker.<name>.env_allowlist`)

Hub-managed message-broker plugins (`server.plugins.broker.<name>`) do **not** inherit the Hub process's full host environment. Each plugin subprocess receives only a minimal base environment (`PATH`, `HOME`, `TMPDIR`, `TZ`, `LANG`, `LC_ALL`, `LC_CTYPE`, `SSL_CERT_FILE`, `SSL_CERT_DIR`) when set on the Hub. Credentials, tokens, Hub configuration, and proxy variables (`HTTP_PROXY`/`HTTPS_PROXY`) are excluded by default.

To forward additional Hub process environment variables to a specific plugin, list their names (POSIX identifiers matching `^[A-Za-z_][A-Za-z0-9_]*$`, never `KEY=VALUE`) under `server.plugins.broker.<name>.env_allowlist`:

```yaml
server:
  plugins:
    broker:
      slack:
        env_allowlist:
          - HTTPS_PROXY
          - NO_PROXY
```

Invalid entries are rejected by schema validation (and ignored with a warning if encountered at runtime). Layer-0 operator-only setting; restart required.

### Web Base URL

The web server's base URL is the base of the OAuth redirect URI (`<base URL>/auth/callback/<provider>`), decides whether the session cookie is marked `Secure`, and is sent to the browser client. It is resolved once at startup, from operator inputs only:

1. The `--base-url` flag.
2. `SCION_SERVER_BASE_URL`.
3. `server.hub.public_url` in the global `settings.yaml`.
4. In hosted mode with a Cloud Run IAP audience (`server.auth.proxy.iap.audience` in the global `settings.yaml`, or its `SCION_SERVER_AUTH_PROXY_IAP_AUDIENCE` environment override), the Cloud Run URL derived from it (see [IAP Audience Derivation](#hub-endpoint-resolution)). It is always `https`.
5. `http://localhost:{port}` (the default).

To give agents a different Hub URL than users, set `server.hub.agent_endpoint` (see [Splitting the agent endpoint from the public URL](#splitting-the-agent-endpoint-from-the-public-url)). On a server that runs the web frontend without the Hub, only `--base-url` and `SCION_SERVER_BASE_URL` apply.

A trailing `/` is removed and the scheme is lower-cased. The base URL is never taken from the settings database or from a `server.hub.public_url` saved through the admin settings API, and not from `hub.endpoint` (`SCION_HUB_ENDPOINT`). The IAP-derived URL is built from the audience in the global settings file or its `SCION_SERVER_AUTH_PROXY_IAP_AUDIENCE` environment override: operator configuration, never the database. Changing it needs access to the server's flags, environment or global settings file, and a restart, so a write through the admin API cannot redirect OAuth logins or downgrade the session cookie. The server logs the URL and its source at startup, for example `Web base URL: https://scion.example.com (from server.hub.public_url in /home/scion/.scion/settings.yaml)`.

The OAuth providers check the redirect URI against the one registered for the OAuth client. Google requires an exact match, and GitHub requires the same host and port as the registered callback URL (a path below it is accepted). If the base URL changes, logins fail until the registered redirect URI is updated to match. Neither provider accepts a different host.

**Listener check:** on every listener, loopback included, the base URL must parse, use `http` or `https`, and have a host; otherwise the server does not start, and the error names the URL and where it came from. In addition, the server refuses to start when the web server would listen on an address that is not loopback and its base URL is not `https` (including the default `http://localhost:{port}`), because OAuth callbacks and the session cookie would then cross the network unencrypted. The check runs early in startup, before the database and the Hub are set up, right after the dev-auth bind check. Loopback means the listen host is literally `localhost`, an address in `127.0.0.0/8`, or `::1`. Names are never resolved, so a hostname that resolves to `127.0.0.1` (for example through `/etc/hosts`) does not count as loopback. The error names the base URL, where it came from, and the listen address. To fix it, set an `https` base URL (`--base-url`, `SCION_SERVER_BASE_URL`, or `server.hub.public_url`) or listen on a loopback host (`--host 127.0.0.1`). A workstation server listens on `127.0.0.1` by default and is not affected.

:::caution[Upgrade note: a deliberate availability change]
Earlier releases started the web server with an `http` base URL on any listener, including the `http://localhost:{port}` default on `0.0.0.0`. This release refuses to start in that case, by design: a server whose web frontend listens on a non-loopback address must now have an `https` base URL. Check before upgrading:

- A hosted server that listens on `0.0.0.0` must set `--base-url`, `SCION_SERVER_BASE_URL`, or `server.hub.public_url` to its `https` URL. The Helm chart sets `SCION_SERVER_BASE_URL`, and the Cloud Run Terraform module sets `server.hub.public_url`.
- The starter-hub `gce-start-hub.sh --no-tls` (or `SKIP_TLS=true`) no longer deploys a Hub reached over `http://` on port 8080: it now requires `HUB_BASE_URL` to be the `https://` URL of an upstream TLS terminator and stops otherwise.
- The web base URL comes from `server.hub.public_url` in `settings.yaml` only when `SCION_SERVER_BASE_URL` and `--base-url` are both unset. A server in that position (for example a Cloud Run deployment that sets only `server.hub.public_url`) uses that URL for OAuth redirects and the session cookie instead of `http://localhost:{port}`, so its OAuth clients must list `<URL>/auth/callback/<provider>`.
- A Cloud Run IAP deployment (hosted mode, a Cloud Run `server.auth.proxy.iap.audience`) that sets none of those now starts with the `https` URL derived from the IAP audience as its web base URL, instead of `http://localhost:{port}`. Its OAuth clients must list `<derived URL>/auth/callback/<provider>`. A GKE/GCLB IAP audience gives no URL, so such a deployment must set its base URL explicitly.
- A malformed base URL (one that does not parse, is not `http` or `https`, or has no host) now refuses to start on every listener, a loopback listener included. Earlier releases started with it and produced broken redirect URIs.
- A base URL with a trailing `/` (for example `--base-url https://hub.example.com/`) used to produce a redirect URI with a double slash (`https://hub.example.com//auth/callback/<provider>`). The trailing slash is now removed, so an OAuth client registered with the double-slash URI must be updated.
:::

### Runtime Broker transport and trusted proxies

The Runtime Broker join and secret rotation responses carry the broker's HMAC secret, Runtime Broker registration and join-token re-mint (`POST /api/v1/brokers`, used by `scion runtime-broker register` and `scion hub brokers join-token create`) return a join token, and the control channel and the broker's conduit session carry the secrets of the agents it runs. The Hub answers these requests only when they reach it over TLS or from the Hub's own host:

- **Over TLS:** if TLS ends at a proxy in front of the Hub (a load balancer, an ingress, Caddy, nginx), the Hub cannot see the TLS connection. It trusts the proxy's forwarded protocol only when the request comes straight from an address listed in `server.trusted_proxies`: a single `X-Forwarded-Proto: https`, or a single RFC 7239 `Forwarded` element with `proto=https` (when both headers are present they must agree). When `server.trusted_proxies` is not set (the default), only a proxy on the Hub's own host (`127.0.0.1` and `::1`) is trusted; set it to `[]` to trust no proxy. Cloud Run's front end cannot be listed: its source addresses and its handling of `X-Forwarded-Proto` are not documented, so a Cloud Run-hosted Hub serves only its co-located Runtime Broker.
- **From the Hub's host:** a request from a loopback address with no forwarding headers, such as the co-located Runtime Broker or a CLI on the same machine.

Any other request gets `403` with the error code `transport_not_confidential`. A refused registration mints or replaces no join token. A refused join also invalidates the join token it presented, because the token has crossed the network unencrypted; mint a new one. **A Hub whose TLS ends at a proxy on another host must list the proxy's addresses in `server.trusted_proxies`**, or remote Runtime Brokers cannot register, join, rotate their secret or connect, and users cannot mint join tokens through it. The `403` body carries `details.reason` (`untrusted_local_proxy`, `local_proxy_not_trusted`, `proxy_proto_not_https` or `not_tls`) and `details.setting` (`server.trusted_proxies`). A refusal of a request from a proxy on the Hub's own host is logged at ERROR and reported as the non-critical health check `broker_transport_proxy` for 15 minutes (surfaced in the health summary and `scion doctor` as a warning attention item naming `server.trusted_proxies`), and the Runtime Broker logs the reason and marks its `control_channel` or `conduit` check unhealthy.

`server.trusted_proxies` (`SCION_SERVER_TRUSTEDPROXIES`, comma-separated) is a list of IP addresses (taken as single hosts) or CIDR ranges: the addresses the proxy connects to the Hub from. Whether the key is set decides the default:

- **Not set** (no key in the settings file, or a key with no value, and no environment variable): the Hub and the conduit relay trust a proxy on their own host only, `127.0.0.1/32` and `::1/128`, and log one warning at startup. This keeps a same-host proxy such as Caddy or nginx working. `scion server preflight`, and the `==> Settings check` section of the Admin -> Maintenance `update-binary` and `rebuild-server` operations, warn when the Hub's public URL is `https` and the key is not set, since a proxy on another host is not covered by the default. See the [upgrade checklist](/scion/reference/hub-upgrade-rollback/#upgrade-checklist-settings-to-check-first).
- **Set to a list:** exactly those addresses are trusted. Listing `127.0.0.1` and `::1` confirms the default and silences the warning.
- **Set to `[]`** (or `SCION_SERVER_TRUSTEDPROXIES` defined as empty): to opt out of the default, write `trusted_proxies: []`; a bare `trusted_proxies:` or `trusted_proxies: null` counts as not set. No proxy is trusted, and only TLS or a loopback request with no forwarding headers is accepted. The Hub keeps `trusted_proxies: []` when it rewrites `settings.yaml` (for example when the runtime or the image registry is changed in the web UI), and migrating a legacy `server.yaml` keeps `trustedProxies: []` as `trusted_proxies: []`.

The default covers a proxy that connects from loopback. A proxy container on the same host usually connects from a bridge network address (for example `172.17.0.1`), not loopback, so it is not covered: list that address. Until then its refusals are logged at WARN with reason `not_tls`, without the ERROR line and the health check of a loopback proxy, and the Runtime Broker log names the reason and `server.trusted_proxies`.

The proxy must overwrite `X-Forwarded-Proto` (and any `Forwarded` header), not append to it: a header with more than one value is not trusted. Only the immediate peer address is compared for transport checks; `X-Forwarded-For` is not used. An entry that is not an IP address or CIDR range, or that is wider than an IPv4 `/8` or an IPv6 `/16` (so `0.0.0.0/0` and `::/0` are refused), stops the server at startup. It is restart-bound and never returned or accepted by the admin API.

#### Client addresses behind a proxy

The same `server.trusted_proxies` list decides whose `X-Forwarded-For` header the Hub honours when recording client addresses for per-IP rate limits and audit records:

- `X-Forwarded-For` is read right to left across all header lines. The first address not in `server.trusted_proxies` is used as the client address. A malformed entry stops the walk and the immediate peer address is used instead.
- If `server.trusted_proxies` is unset or `[]`, no forwarded client address is used and the immediate peer address is recorded (unlike the Runtime Broker transport check above, which defaults to loopback when the key is unset).
- List **every** proxy hop, including any address your load balancer adds to the header itself (for example, some cloud load balancers append their own frontend address after the client's).
- Listing an address range that untrusted clients can connect from directly lets those clients choose their recorded address and their rate-limit bucket.
- `X-Real-IP` and `Forwarded` are not used for client addresses.
- `server.trusted_proxies` never enables header-based sign-in.
- Cloud Run's front-end source addresses are not documented, so client-address extraction cannot be configured for Cloud Run Hubs.

```yaml
server:
  trusted_proxies:
    - 10.20.0.0/16   # the ingress controller's pod range
```

The Runtime Broker applies the same rule from its side: `scion runtime-broker register` and `join`, and the Runtime Broker process, refuse a plain `http://` Hub URL whose host is not loopback (`localhost`, `127.0.0.0/8` or `::1`; names are never resolved). Use the Hub's `https://` URL, or a loopback address such as an SSH port forward (`http://127.0.0.1:<port>`). The Hub likewise never sends requests to a Runtime Broker's HTTP endpoint that is plain `http://` on a non-loopback address.

## Notification channels

Notification channels deliver agent messages to external systems. Configure them
under `server.hub.notification_channels` as a list of channel objects. Each object
has a `type`, a `params` map, and optional filters.

Sensitive channel parameters (such as webhook URLs, SMTP passwords, or tokens)
are stored in the Hub secret store as Hub-scoped internal secrets rather than kept
in plain text in `hub_settings`. On startup the Hub automatically migrates any
existing plain-text channel secrets into the secret store, and seeding from
`settings.yaml` extracts secrets the same way. Run `scion server preflight`
(check `settings.notification_secrets`) to inspect read-only whether any stored
channel still holds unmigrated plain-text parameters without printing secret
values.

```yaml
server:
  hub:
    notification_channels:
      - type: <channel-type>
        params:
          # channel-specific key/value pairs
        filter_urgent_only: false   # if true, only deliver urgent messages
        filter_types:               # if set, only deliver these message types
          - input-needed
          - state-change
```

### Slack channel

Delivers notifications via a Slack incoming webhook using Slack's `text` payload
format.

**Type:** `slack`

**Parameters:**

| Param              | Required | Description |
|--------------------|----------|-------------|
| `webhook_url`      | yes      | Slack incoming webhook URL (must use `https://`). |
| `channel`          | no       | Override the webhook's default channel. |
| `mention_on_urgent`| no       | Mention string added when `msg.Urgent == true` (e.g. `@here`, `@channel`). |

**Example:**

```yaml
notification_channels:
  - type: slack
    params:
      webhook_url: https://hooks.slack.com/services/T00000000/B00000000/XXXXXXXX
      mention_on_urgent: "@here"
```

### Webhook channel

Delivers notifications as a raw HTTP POST to an arbitrary URL. Use this when you
need the full structured payload without truncation or when integrating with a
custom receiver.

**Type:** `webhook`

**Parameters:**

| Param         | Required | Description |
|---------------|----------|-------------|
| `webhook_url` | yes      | Destination URL (must use `https://`). |

**Example:**

```yaml
notification_channels:
  - type: webhook
    params:
      webhook_url: https://example.com/scion-notifications
```

### Email channel

Delivers notifications by SMTP email. Each `From`, `To` (per recipient) and `Subject` header value is kept on a single line: any run of `\r` and `\n` characters is collapsed to a single space and trimmed at both ends.

**Type:** `email`

**Parameters:**

| Param      | Required | Description |
|------------|----------|-------------|
| `host`     | yes      | SMTP server host (e.g. `smtp.example.com`). |
| `port`     | no       | SMTP server port (defaults to `"587"`). |
| `from`     | yes      | Sender email address. |
| `to`       | yes      | Recipient email address(es), comma-separated. |
| `username` | no       | SMTP authentication username (authentication is skipped when empty). |
| `password` | no       | SMTP authentication password. |

**Example:**

```yaml
notification_channels:
  - type: email
    params:
      host: smtp.example.com
      from: scion@example.com
      to: oncall@example.com
```

### Teams channel

Delivers notifications to a Microsoft Teams conversation via the Bot Connector REST API.

**Type:** `teams`

**Parameters:**

| Param             | Required | Description |
|-------------------|----------|-------------|
| `app_id`          | yes      | Azure App Registration client ID. |
| `app_secret`      | yes      | Azure App Registration client secret. |
| `tenant_id`       | yes      | Azure AD tenant ID (must be a valid UUID). |
| `conversation_id` | yes      | Teams conversation ID to deliver notifications to. |
| `service_url`     | yes      | Bot Framework service URL. Must use `https://` and its host must be one of the recognised Bot Framework service hosts: `smba.trafficmanager.net`, `smba.infra.gcc.teams.microsoft.com`, `smba.infra.gov.teams.microsoft.us`, or `smba.infra.dod.teams.microsoft.us`. |

Parameter values are used exactly as written; settings files do not expand environment variables.

**Example:**

```yaml
notification_channels:
  - type: teams
    params:
      app_id: 00000000-0000-0000-0000-000000000000
      app_secret: <client-secret>
      tenant_id: 11111111-1111-1111-1111-111111111111
      conversation_id: 19:meeting_example@thread.v2
      service_url: https://smba.trafficmanager.net/amer
```

### Discord channel

Delivers notifications via a Discord incoming webhook using Discord's native
webhook format (rich embeds, colour-coded severity, allowed-mentions-controlled
role/user pings). Unlike the Slack channel, the Discord channel targets the
Discord-native endpoint — the `/slack`-compatibility suffix is explicitly
rejected because it dilutes what each channel type means and silently hides
the user's real intent.

**Type:** `discord`

**Parameters:**

| Param               | Required | Description |
|---------------------|----------|-------------|
| `webhook_url`       | yes      | Discord incoming webhook URL. Must use `https://` and one of the allowed Discord hosts: `discord.com`, `discordapp.com`, `ptb.discord.com`, `canary.discord.com`. Path must begin with `/api/webhooks/` and must not end with `/slack`. |
| `mention_on_urgent` | no       | Mention string applied when `msg.Urgent == true`. Use Discord mention syntax: `<@&ROLE_ID>` for a role, `<@USER_ID>` for a user. `@here` and `@everyone` are intentionally **not** supported — the channel sets `allowed_mentions.parse: []` so Discord will not resolve them even if present. |
| `username`          | no       | Override the webhook's default username for delivered messages. |
| `avatar_url`        | no       | Override the webhook's default avatar for delivered messages. |

**Embed colours by message type:**

| Type                  | Colour | Hex       |
|-----------------------|--------|-----------|
| `state-change`        | blue   | `#3498db` |
| `input-needed`        | yellow | `#f1c40f` |
| `instruction`         | grey   | `#95a5a6` |
| *(urgent — any type)* | red    | `#e74c3c` (overrides the type colour) |

**Truncation:** Discord caps embed descriptions at 2048 characters. Messages
longer than that are truncated with a `…(truncated)` marker — use the webhook
channel type if you need the full structured payload without truncation.

**Example:**

```yaml
notification_channels:
  - type: discord
    params:
      webhook_url: https://discord.com/api/webhooks/123456789012345678/abcDEFghiJKLmnoPQR_stu
      mention_on_urgent: "<@&987654321098765432>"
      username: Scion Hub
    filter_urgent_only: false
    filter_types:
      - input-needed
      - state-change
```

:::note[Migrating from a Slack-compat Discord webhook]
Earlier scion releases had no Discord channel type — operators could route
notifications to a Discord webhook by using `type: slack` with a webhook URL
ending in `/slack` (Discord's Slack-compatibility endpoint). That approach
produces plain-text messages with no embeds, colours, or mentions.

To migrate:

1. Remove the `/slack` suffix from the webhook URL.
2. Change `type: slack` to `type: discord`.
3. If you previously used `mention_on_urgent: "@here"`, replace it with a
   Discord role mention (`"<@&ROLE_ID>"`) — `@here` is not supported via the
   native Discord webhook format (the channel sets `allowed_mentions.parse: []`
   which prevents Discord from resolving `@here` and `@everyone`).
4. Reload the hub config. Validation will reject the old `/slack`-suffixed
   URL so a misconfiguration will surface on startup rather than silently
   falling back.
:::

## Two-Tier Settings Architecture (HA Deployments)

In HA deployments where multiple Hub replicas share a Postgres database, settings are split into two tiers to prevent node drift while keeping bootstrap settings file-managed.

### Layer 0 — Bootstrap (file + env only)

Settings required before the database connection exists, or that are restart-bound. Managed exclusively via `settings.yaml` and `SCION_SERVER_*` environment variables. **Cannot be written via the admin API** — `PUT /api/v1/admin/server-config` returns `422` if any Layer-0 key is present.

| Group | Keys (`server.` prefix unless noted) |
| :--- | :--- |
| Database | `database.*` |
| Listeners | `hub.port`, `hub.host`, `hub.read_timeout`, `hub.write_timeout`, `broker.*` |
| Auth stack | `auth.mode`, `auth.dev_mode`, `auth.dev_token`, `auth.dev_token_file`, `auth.proxy.*`, `auth.transport.*`, `oauth.*`, `oidc_login.*` |
| Secrets/storage | `secrets.*`, `storage.*`, `project_storage.*`, and the deprecated `workspace_storage.*`, `shared_dir_storage.*`, `home_storage.*` |
| Identity/mode | `mode`, `env`, `hub.hub_id`, `hub.gcp_project_id`, `hub.gcp_ambient_identity` |
| Logging | `log_level`, `log_format` (`log_format` is accepted but ignored) |
| Server keyring | `keyring_file`, `keyring_file_allow_world_readable` (experimental; never returned or accepted by the admin API) |
| Runtime Broker transport | `trusted_proxies` (never returned or accepted by the admin API) |
| Public ingress | `hub.public_ingress.*` (read once at startup; never returned or accepted by the admin API) |
| CORS | `hub.cors.*`, `broker.cors` |
| Messaging/plugins | `message_broker.*`, `plugins.*` |
| Async agent create | `hub.launch_timeout`, `hub.launch_keepalive_seconds` |
| Diagnostics | `hub.perf_trace` |
| Membership standing | `hub.membership_sweep_report_only` |
| Heartbeat reconcile | `hub.missing_agent_grace` |
| Conduit relay | `hub.conduit.*` |
| Separate relay | `relay.*` |
| Port proxy | `hub.port_proxy.*` |
| Long-lived requests | `hub.sse.*`, `hub.platform_request_timeout` |
| Chat search | `hub.chat.*` |

### Layer 1 — Operational (`hub_settings` table)

Settings that can be changed at runtime and are shared across all replicas. Stored as section-per-row in the `hub_settings` table of the Hub database on every driver, SQLite included. `settings.yaml` only seeds them and is the fallback for a section with no database row (see the [Admin Settings Model](/scion/reference/admin-settings/)). The `maintenance` section is runtime/API-only: it has no `settings.yaml` representation and starts from `admin_mode` until a row exists.

| Section | Contents |
| :--- | :--- |
| `access` | `admin_emails`, `user_access_mode`, `authorized_domains`, `default_user_role`, `allow_self_service_merge` |
| `lifecycle` | `auto_suspend_stalled`, `stalled_threshold`, `auto_suspend_idle`, `idle_suspend_after`, `auto_shutoff_enabled`, `auto_shutoff_time`, `auto_shutoff_timezone`, `auto_shutoff_exempt_projects`, `background_liveness_cap_local`, `background_liveness_cap_reserved`, `soft_delete_retention`, `soft_delete_retain_files`, `start_claim_lease_ttl`, `start_max_duration`, `start_unconfirmed_hold`, `start_create_unconfirmed_hold` |
| `maintenance` | `admin_mode`, `maintenance_message` (durable + cluster-wide) |
| `telemetry` | Full `telemetry.*` subtree (enabled, cloud, hub, local, filter, resource) |
| `agent_defaults` | `default_template`, `default_harness_config`, `default_max_turns`, `default_max_model_calls`, `default_max_duration`, `default_resources`, `default_model`, `default_thinking_level`, `default_max_agent_role`, `default_agent_role`, `default_runtime_broker`, `default_timezone`, `default_gcp_identity_mode`, `default_gcp_identity_service_account_id` |
| `federation` | `enabled`, `trusted_issuers[]`, `algorithms`, `refresh_interval`, `debounce_interval` |
| `endpoints` | `hub.public_url`, `hub.hub_name`, `hub.monitoring_dashboard_url`, `hub.content_url`, `hub.content_url_allow_same_site`, `image_registry` |
| `hub_observability` | `hub.observability.metrics_enabled`, `hub.observability.tracing_enabled` (restart required) |
| `branding` | `hub.branding.*` (`name`, `short_name`, `subtitle`, `attribution`, `corners`, `font_sans`, `agent_avatars`, `agent_avatar_motion`, `agent_harness_badge`, `agent_model_badge`, `logo`, `icons`, `harness_icons`, `accent_color`, `palette_mode`, `palette`; live-applied, refused to user access tokens; see [Appearance & Branding](/scion/hosted/single-node/branding/)) |
| `github_app` | `app_id`, `api_base_url`, `webhooks_enabled`, `installation_url`, `private_key_path`, `app_slug`, `command_mention_aliases` |
| `notifications` | `notification_channels[]` |
| `project_defaults` | `default_scratchpad` |
| `auto_expose_ports` | `enabled` |
| `quotas` | `enforce_broker_quotas` |
| `agent_secrets` | `user_scope_only` |
| `broker_policy` | `admin_managed_only` (gated by experiment `hub.admin_managed_brokers`; live-applied; refused to user access tokens; seed env: `SCION_SEED_BROKERPOLICY_ADMINMANAGEDONLY`; see [Admin-Managed Runtime Brokers](/scion/reference/security/#7-admin-managed-runtime-brokers)) |
| `agent_delegation_policy` | `remove` map per boundary kind (`project`, `hub`) listing permissions removed from what may be delegated to agents; it can only narrow (`hub.agent_delegation` experiment; runtime/DB-only; refused to user access tokens) |
| `uploads` | `hub.uploads.max_attachment_size`, `hub.uploads.max_workspace_file_size` (live-applied; see [Uploads](#uploads-serverhubuploads)) |
| `agent_limits` | `max_turns`, `max_model_calls`, `max_duration` Hub-level run-limit ceilings (gated by experiment `agent_policy.limit_ceilings`; DB-only, no `settings.yaml` key; see [Limits](/scion/reference/agent-config/#limits)) |
| `messaging` | `cross_project_messaging_enabled`, `offload_threshold_runes`, `attachment_delivery_max_bytes`, `attachment_inbox_retention_days`, `failed_message_retention_days` (managed via `/api/v1/admin/messaging`) |
| `runtimes` | The whole `runtimes` map |
| `profiles` | The whole `profiles` map |
| `harness_configs` | The whole `harness_configs` map |
| *(reserved)* `global_defaults` | Reserved for future hub-resource design — not implemented |

`agent_defaults.default_timezone` is the Hub default `TZ` for agent containers: an IANA zone name, used only when the agent has no pin and no `TZ` environment variable applies. Empty means no default (the image default, UTC). An invalid name or `Local` is rejected with `422`. In `settings.yaml`, and in the `PUT /api/v1/admin/server-config` request body, it is the top-level `default_timezone` field. It does not change how times are stored or displayed. See [Times and Timezones](/scion/reference/times-and-timezones/#hub-default-timezone).

A saved change to `agent_delegation_policy` can briefly not be in effect on the Hub that saved it: when that Hub cannot re-read the settings right after the write, it applies the change on its next settings refresh (the settings event or the 60-second poll), as the other replicas do.

### Precedence

On every driver, the effective value for any Layer-1 key is resolved in this order (highest priority first):

1. **`hub_settings` DB row (`managed`)** — cluster-shared, set via Admin UI / API / CLI. A row fully owns its section.
2. **`hub_settings` DB row (`seeded`) / seed bootstrap merge** — `settings.yaml`, then `SCION_SEED_*`, then compiled defaults (re-synced on each boot while the row is still `seeded`). `settings.yaml` is the global `~/.scion/settings.yaml`; see [`--config` and the bootstrap merge](/scion/reference/admin-settings/#configuration-precedence) for how a `--config` location takes part.

Setting a Layer-1 key via `SCION_SERVER_*` is rejected at startup on Hub-enabled processes.

### Seeding and Migration

- **Every start**: the replica that takes the seed advisory lock syncs `hub_settings` (Layer-1 sections only) from its seed bootstrap merge: `SCION_SEED_*` then `settings.yaml` (no `SCION_SERVER_*`). A missing section is created, a section no admin has edited (`seeded`) is re-synced when its content differs, and an edited (`managed`) section is not touched. A replica that finds the lock held skips the sync.
- **DB wins**: once a section is seeded/written to DB, the DB row fully owns that section. Omitted fields within the section fall to compiled defaults, not to the file.
- **Rollback safety**: older builds ignore the `hub_settings` table entirely and read files — rolling back reverts to pre-change behavior. This covers operational settings only: other stored data is rewritten one way, so a binary rollback after a newer build has started is unsupported. See [Hub Upgrade and Binary Rollback](/scion/reference/hub-upgrade-rollback/).

### Environment Override Warnings

- `GET /api/v1/admin/server-config` includes an `env_overrides` array listing every **Layer-0** key that a `SCION_SERVER_*` variable sets on the serving node. Keys that no settings write path accepts (for example the hub class, the test identity settings, the relay-peer secret and the server keyring file) are left out, so the response does not reveal whether they are set.
- The same response includes `env_values`, a map with exactly the `env_overrides` keys, each `{ "value": "********", "masked": true }` for a masked key, or `{ "value": ..., "in_effect": true|false, "saved_differs": true }` otherwise (`masked` and `saved_differs` are left out when false):
  - `value` is the environment value as the Hub parsed it (string, number, boolean or list).
  - `masked` is `true` when `value` is the placeholder `********` (a secret, or a value that cannot be shown safely).
  - `in_effect` is `true` when the Hub on the serving node runs with the environment value:
    - Layer-0 keys are read at startup with `SCION_SERVER_*` above `settings.yaml`, except for keys that `scion server start` sets after loading settings: on a workstation Hub the hub host, the broker switch, dev auth, the storage provider and the secrets backend; and in any mode the keys of `--port`, `--host`, `--db`, `--enable-runtime-broker`, `--runtime-broker-port`, `--dev-auth`, `--storage-bucket` and `--storage-dir`. For these keys `in_effect` compares the environment value with the value start-up resolved. The `--conduit-*` flags are not compared (a known limitation): for their keys `in_effect` follows the settings precedence.
  - `saved_differs` is `true` when a stored value exists in `settings.yaml` and differs from the environment value. A default or a stored value equal to the environment value is not reported.
  - A masked entry carries only `value` (`********`) and `masked`: neither `in_effect` nor `saved_differs` is computed or returned for it.
- The same response includes `running_values`, read-only, for the keys that `scion server start` sets after loading the settings (listed above; the `--conduit-*` keys are not included). An entry `{ "value": ..., "source": "startup" }` gives the value the serving node runs with, from a workstation default, a start flag or the coded default, when it differs from the value the response shows. It is left out when the environment sets the key to that value (`env_values` then reports it as in effect). A secret key never has an entry, masked or not: whether an entry exists compares the running value with the stored one, so for a secret it would confirm a guessed value. These keys are all restart-required, so the start-up value is the value in effect until the next start. Values that come from a `--config` file are not covered.
- On workstation Hubs, the admin UI renders a warning banner when Layer-0 env overrides are detected, and a badge on each affected Layer-0 field: "Overridden by environment on this node" with the value in effect, or "Environment value not in effect on this node" when a start-up default or flag wins.

### Admin API Behavior Notes

**PUT partitioning**: The request body is partitioned by the section registry. Layer-1 fields (including `runtimes`, `profiles`, and `harness_configs`) are written to DB sections in the `hub_settings` table as JSONB documents, while Layer-0 fields trigger a `422` rejection on hosted Hubs (on workstation Hubs they are edited in place in `settings.yaml`; see [Layer-0 edits by deployment mode](/scion/reference/admin-settings/#layer-0-edits-by-deployment-mode)). A key the Hub would not persist (an unknown key at any depth, a flat dotted key such as `"server.hub.auto_suspend_stalled"` at the top level, or a field with no storage) is also rejected: the response is `422` with `error: unpersisted_keys_rejected` and the offending paths in `keys`, and nothing is saved. Fields whose value equals what `GET` returns are treated as echoes and accepted, so sending the `GET` body back still succeeds. In both DB mode (every non-map section) and `settings.yaml` mode (`server`, `telemetry`, and `federation` sections), a partial `PUT` merges onto the current settings and keeps every omitted key, so the admin UI can send only the fields you changed. `runtimes` is merged per entry in both modes. The map you send decides which entries exist: an entry you leave out, or send as `null`, is deleted. Within an entry you send, a key you leave out keeps its stored value, a key sent as `null` (or as an empty value: `""`, `false`, `{}`, `[]`) is cleared, and any other key you send replaces the stored value. A stored key that is not a runtime setting, for example `runtimes.<name>.resources` written into `settings.yaml` by hand, is kept as stored and named in the response `warnings`; nothing reads it. A stored key that matches a runtime setting only when case is ignored (for example `Namespace`) is kept as stored and named in a warning that suggests the canonical spelling. A body that sends such a key is refused as an unknown key. `profiles` and `harness_configs` still replace the stored map whole. See [Resource quantities](#resource-quantities) for the checks on `default_resources` and profile resources. `default_thinking_level` must be between `1` and `100` (`0` or any other out-of-range integer is refused with `422 validation_error`; `null` clears it), and `{"federation": null}` is refused with `422 validation_error` (on a database-backed Hub, use `DELETE /api/v1/admin/server-config/sections/federation` to restore the bootstrap federation settings).

**Revision CAS**: The request body may include `expected_revisions` — a map of section name to expected revision number. On mismatch, the response is `409 Conflict` (`revision_conflict`); `error.details.conflicted` lists each conflicting section with its expected and current revision (see [Settings save errors](/scion/reference/api/#admin-apiv1admin)). In DB mode, a section the request sends uses the revision the Hub read while building it as an implicit CAS when `expected_revisions` omits it, so a concurrent change to that row between read and write returns `409` even without `expected_revisions`. This covers every merged section, the per-entry `runtimes` merge, and the whole-map `profiles` section, which replaces the stored map. Only `harness_configs` uses last-writer-wins semantics when omitted from `expected_revisions`. Sections are written in alphabetical order for deterministic partial-apply behavior, and live snapshot applies are ordered by a store-wide revision so an older snapshot never overwrites a newer one. An expected revision of `0` is create-only: it succeeds only while the section has no stored row. The admin UI (Server Configuration and Federation pages, database-backed and workstation Hubs) sends only the sections you changed, each whole, with the revision each had when the page loaded (`0` for a section with no stored row), so a section another admin saved in the meantime is refused with `409` instead of being overwritten.

**Presence-aware clearing**: The PUT handler distinguishes **omitted** fields, which keep the current stored value, from fields sent as an empty value (`""`, `[]`) or JSON `null`, which **clear** the stored key. In DB mode, a cleared key is unset; `settings.yaml` and environment bootstrap values are not re-applied, except for the keys listed under [Hot reload vs restart](/scion/reference/admin-settings/#hot-reload-vs-restart). This allows clearing `admin_emails`, `user_access_mode`, `authorized_domains`, `default_user_role`, `notification_channels`, `public_url`, `content_url`, `monitoring_dashboard_url`, and other operational settings without sending every field. In `PUT /api/v1/admin/integrations/{name}/config`, `settings` values are `string | null`, and a key sent as `null` is deleted so the plugin default applies again.

**Masked secrets**: `GET /api/v1/admin/server-config` masks secrets (OAuth client secrets, GitHub App keys, notification channel parameters, and other credentials). A PUT may send a masked placeholder back only inside a block that exactly matches the stored block once masked; the Hub then keeps the stored secret. The block is the structure the secret sits in (for example one OAuth provider, the GitHub App, or one notification channel). To change any field of such a block, send every secret in that block in clear. Any other placeholder is rejected with `400`, so it is never stored over a real value. The admin web UI leaves unedited masked blocks out of its saves.

**Maintenance durability**: `PUT /api/v1/admin/maintenance` (and **Admin → Maintenance**) writes to the `maintenance` section in the Hub database on every driver (SQLite and Postgres), making maintenance mode durable across restarts and propagated to all replicas. Environment variables for maintenance mode are rejected at Hub startup.

**Schema endpoint**: `GET /api/v1/admin/server-config/schema` returns JSON-schema fragments and koanf key paths per section for UI form generation and CLI validation.

#### Kubernetes placement and identity checks

A save checks the Kubernetes placement and identity fields of runtime entries and profiles with the rules `scion config validate` applies: `node_selector` keys and values, `tolerations` (an empty key needs operator `Exists`; `Exists` takes no value; the effect is empty, `NoSchedule`, `PreferNoSchedule` or `NoExecute`), `runtime_class_name`, `priority_class_name` (runtime entries), `kubernetes_service_account_mappings` (lowercase GCP service account email to Kubernetes ServiceAccount name) and `kubernetes_block_service_account`, and that runtime entries targeting the same cluster and namespace (the same context and namespace) agree on placement.

- A problem the save causes is refused (`422` in DB mode, `400` in `settings.yaml` mode), naming the field: an invalid value in a field the save sets or changes, an invalid value on a new entry, or a disagreement in a sibling group where the save adds an entry or changes a member's placement, context or namespace.
- A problem already stored that the save does not touch is accepted with a warning in `warnings`, so a stored problem never blocks an unrelated edit. Fixing a stored disagreement in the save is accepted.

#### Resource quantities

`default_resources`, `profiles.<name>.resources` and `profiles.<name>.harness_overrides.<harness>.resources` take Kubernetes quantities: `cpu` in cores or millicores (`2`, `500m`), `memory` and `disk` in bytes with a unit (`512Mi`, `16Gi`, `20Gi`; `Ki`, `Mi`, `Gi` and `Ti` are powers of 1024, `k`, `M`, `G` and `T` powers of 1000). A memory or disk value without a unit is a byte count, so `memory: "16"` is 16 bytes, not 16 GiB. A pod with such a limit starts but fails: its in-memory volumes are sized from the memory limit, so writes fail with `ENOSPC`.

A save (`PUT /api/v1/admin/server-config`, both modes) checks every value it sends:

| Value | Result |
| :--- | :--- |
| Not a Kubernetes quantity, zero or negative | Refused (`422`) |
| `memory` or `disk` below `1Mi`, with or without a unit (catches `"16"`) | Refused |
| A `cpu` or `memory` request above its limit | Refused |
| `memory` or `disk` of `1Mi` or more without a unit (`"2147483648"`) | Saved, with a warning that suggests a unit (`2Gi`) |
| `memory` below `64Mi` | Saved, with a warning |

A refusal names the field, for example `profiles.gke.resources.limits.memory: "16" has no unit, so it means 16 bytes, below the minimum of 1Mi; use a quantity with a unit, such as 16Gi or 512Mi`; `details.errors` lists every refused value. Warnings come back in `warnings` on the `200` response. The admin UI applies the same rules as you type: an error blocks **Save & Reload**, a warning is shown under the field. Settings already stored are not refused at startup; `scion config validate` reports these values as warnings. A save re-checks every profile it sends, and the page sends every profile on each save, so a stored invalid value has to be fixed before the next save of the profiles goes through.

:::caution[Go Zero-Value Limitations]
Due to Go's `omitempty` JSON behavior, boolean `false` is indistinguishable from an omitted field in some contexts. This affects:

- `auto_suspend_stalled` and `auto_suspend_idle` (Layer 1, lifecycle section) — `false` may be treated as omitted
- `github_app.webhooks_enabled` (Layer 1, github_app section) — `false` may be treated as omitted

When these fields are explicitly set to `false` in the DB, they are correctly applied via the snapshot. However, the raw JSON representation may omit them. The admin API handles this correctly via the presence-aware clearing mechanism.
:::

## GCP IAM Check Mode

The `gcp_iam_check_mode` setting controls whether the Hub verifies that a caller holds the `iam.serviceAccounts.actAs` IAM permission on a GCP service account before allowing it to be assigned to an agent. This uses the [GCP Policy Troubleshooter v3 API](https://cloud.google.com/policy-intelligence/docs/troubleshoot-access).

:::caution[Use enforce when agents receive GCP identities]
Set `gcp_iam_check_mode: enforce` on any Hub where agents receive GCP identities. In the default `"off"` mode, Scion roles and broker/project authority alone decide service account `assign` and `passthrough`: the `project-owner`, `project-admin` and `project-member` roles hold `gcp_service_account.assign` (allowing any verified project-scoped service account in that project to be assigned without an IAM `actAs` check), and GCP identity `passthrough` skips the host-SA `actAs` check across `owner`, `admin`, and owner-consented `provider_grant` paths (recording `mechanism=check-disabled` with `authPath`, which on an `auto_provide` non-Hub-host broker admits any agent-creating user in a linked project). In `"enforce"` mode the Hub also requires the caller's own `iam.serviceAccounts.actAs` grant on the target or host service account.
:::

### Values

| Value | Behaviour |
| :--- | :--- |
| `"off"` (default) | No GCP IAM check. Project owners, admins and members can assign any **verified project-scoped** service account in their project to an agent on Scion role authority alone, and `passthrough` skips the host-SA `actAs` check across `owner`, `admin`, and `provider_grant` (logging `mechanism=check-disabled` with `authPath`, while Check 1 broker/project authority still applies; see [Passthrough Mode Security & PATCH Parity](/scion/hosted/ha/permissions/#passthrough-mode-security--patch-parity)). Hub-scoped service accounts remain unassignable in `"off"`. See the caution above. |
| `"enforce"` | The Hub calls Policy Troubleshooter to verify the caller holds `iam.serviceAccounts.actAs` on assigned service accounts and passthrough host service accounts. Denials are enforced. |

### Configuration

```yaml
# settings.yaml
server:
  hub:
    gcp_iam_check_mode: "off"   # or "enforce"
```

Or via seed environment variable (for initial/unmanaged deployments):

```bash
export SCION_SEED_SERVER_HUB_GCPIAMCHECKMODE=enforce
```

An unset value takes the default shown above. A value that is set but not recognised (for example a typo) takes the stricter value instead: `"enforce"` for `gcp_iam_check_mode` and `"fail-closed"` for `gcp_iam_deny_unknown_policy`, with a warning in the Hub log.

### Changing the Settings from the Admin UI

On a Hub with database-backed settings (every driver), `gcp_iam_check_mode` and `gcp_iam_deny_unknown_policy` are the `gcp_iam` operational settings section. A hub admin edits them on the **GCP Identity** tab of **Admin > Access Settings** (or with `PUT /api/v1/admin/server-config`), and the change applies on every replica without a restart. The value in `settings.yaml` or the environment is the deploy-time value the Hub starts from; a saved value overrides it in either direction.

- Only a hub admin signed in with an interactive session can change these settings or reset the section. User access tokens, federated users, agents and brokers are refused with `403`.
- A saved value must be one of the values listed above; an empty or unrecognised value is rejected with `422` and nothing is saved.
- A change that moves either setting to its less strict value is refused with `409` while hub-scoped service account assignment is configured: the hub default GCP identity mode is **Assign**, or any hub-scoped service account is registered. Resetting the section to its deploy-time value follows the same rule.
- Every change is recorded in the mutation audit log (`hub_setting_update`) with the caller, time, old and new value, and the surface (`server-config` or `section-reset`) before it is written. If the record cannot be written, the change is not made.
- Each other replica applies the change on reload only if the stored values are valid and the change passes the same rule. A change that moves either setting to its less strict value must also be named by the latest audit record for each changed key, and that write must not be recorded as not made. The replica then records `hub_setting_apply` (surface `reload`, with the original caller, or the hub itself when no audited write names the change). Otherwise the replica keeps the values it applied, logs an error and records `hub_setting_apply_refused` once. This covers a stored value that cannot be used and a less strict value that no audited write names, including one left by a row that changes or disappears. If the settings store cannot be read, the Hub keeps the values it last applied.
- The page shows the values the Hub applies, and marks a key that an environment variable sets on this node.

### Enablement Checklist

Before setting `gcp_iam_check_mode: enforce`:

1. **Enable the Policy Troubleshooter API** on the Hub's GCP project:
   ```bash
   gcloud services enable policytroubleshooter.googleapis.com
   ```

2. **Grant the Hub SA `roles/iam.securityReviewer`**:
   - On the Hub's own GCP project (minimum; covers Hub-minted SAs).
   - On each org or project containing BYOSA service accounts, if applicable.

3. **(Recommended)** Grant `roles/iam.denyReviewer` and `roles/browser` at the org level for full deny-policy and resource hierarchy evaluation.

4. **(Optional)** Configure domain-wide delegation with Workspace `groups.read` for group-binding resolution. Without this, group-granted `serviceAccountUser` bindings produce an indeterminate result (denied by default).

5. **Test with a known-good SA assignment** before enabling in production.

### Group-Binding Limitation

When `roles/iam.serviceAccountUser` is granted to a Google Workspace **group**, the Hub SA must have domain-wide delegation with the `groups.read` privilege to resolve the membership. Without it, Policy Troubleshooter returns `MEMBERSHIP_UNKNOWN_INFO`, which under fail-closed rules is treated as a denial.

This denies legitimately authorized users whose `actAs` grant arrives via a group binding, even when the PT API is fully available and functioning correctly.

| Mitigation | Cost | Resolves groups? |
| :--- | :--- | :--- |
| Grant Hub SA domain-wide delegation + `groups.read` | High (org-admin consent per Workspace) | Yes |
| Grant `actAs` directly to users, not via groups | Low (per-SA IAM binding) | Avoided |
| Leave `gcp_iam_check_mode: "off"` | Zero | N/A (check disabled) |

### BYOSA Cross-Org Access

For BYOSA service accounts (accounts in a customer's org, not the Hub's), the Hub SA needs `roles/iam.securityReviewer` in the customer's organisation or at minimum on the project containing the SA. Some customers may refuse this grant. Their options are:

1. Leave `gcp_iam_check_mode: "off"` (the default).
2. Grant `securityReviewer` on the specific project (not org-wide).
3. Accept that BYOSA assignments will fail closed until the grant is made.

### Required IAM Permissions Summary

| Role / Permission | Scope | Purpose | Required? |
| :--- | :--- | :--- | :--- |
| `roles/iam.securityReviewer` | Org or project containing the target SA | Read allow policies, role bindings, and role definitions | **Yes** |
| `roles/iam.denyReviewer` | Org or folder | Read IAM Deny policies | Recommended |
| `roles/browser` | Org | Read project/folder hierarchy for policy inheritance | Recommended |
| Workspace Admin `groups.read` (via domain-wide delegation) | Google Workspace domain | Resolve group memberships in IAM bindings | Only if group-granted actAs must be resolved |
| PT API enabled on Hub's GCP project | Hub's GCP project | `policytroubleshooter.googleapis.com` | **Yes** |
