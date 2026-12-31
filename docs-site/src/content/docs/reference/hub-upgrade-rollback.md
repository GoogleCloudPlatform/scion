---
title: Hub Upgrade and Binary Rollback
description: The settings to check before upgrading a Hub, which stored data a newer Hub build rewrites one way on startup, why rolling the binary back afterwards is unsupported, and the startup warning an older build logs.
---

A Hub upgrade is one-way. When a newer Hub build starts on a database (and on
the settings files of its host) for the first time, it rewrites some stored
data to newer forms. Older builds do not write that data back. **Running an
older Hub binary after a newer build has started once (a binary rollback) is
unsupported.** To return to an older build, restore the database and settings
files from a copy taken before the newer build first started.

## Upgrade checklist: settings to check first

Some releases add a setting that a Hub needs for a given deployment. Check
these before you upgrade. The Admin -> Maintenance update operations
(`update-binary` and `rebuild-server`) print a `==> Settings check` section in
their log that lists the required settings this Hub leaves unset, and
`scion server preflight` reports the same as warnings. Both only warn: the
update goes ahead.

### `server.trusted_proxies` (Runtime Broker transport)

The Hub accepts Runtime Broker registration, joins, secret rotation, the
control channel and the conduit only over a confidential transport: TLS, a
loopback request, or a request from a TLS-terminating proxy it trusts. See
[Runtime Broker transport and trusted proxies](/scion/reference/server-config/#runtime-broker-transport-and-trusted-proxies).

1. **Find where TLS ends.** If the Hub's public URL is `https`, TLS ends at a
   proxy in front of the Hub (a load balancer, an ingress, Caddy, nginx).
2. **Pick the value of `server.trusted_proxies`:**
   - **Not set:** a proxy on the Hub's own host that connects from loopback
     (`127.0.0.1`, `::1`) is trusted. The Hub logs one warning at startup.
     This is enough for Caddy or nginx installed on the Hub's host.
   - **A list:** the addresses the proxy connects to the Hub from. **A proxy
     on another host must be listed.** **A proxy container on a bridge
     network must be listed too:** it connects from the bridge address (for
     example `172.17.0.1`), not from loopback.
   - **`[]`:** trust no proxy. Only TLS to the Hub itself, or a loopback
     request without forwarding headers, is accepted.
3. **After the upgrade, check the command path.** `scion doctor` counts
   Runtime Brokers that are "online but cannot receive commands", and
   `scion runtime-broker status` prints a `Commands:` line for each hub
   connection and, while the broker is online, for the broker as the Hub
   sees it. A Runtime Broker is
   online when its heartbeats arrive, which does not use the control channel;
   `Commands: yes` means the control channel is connected.
4. **Reading a refusal:**
   - The client gets `403` with the code `transport_not_confidential` and
     `details` `{"reason": ..., "setting": "server.trusted_proxies"}`. The
     reason is `untrusted_local_proxy` or `local_proxy_not_trusted` (a proxy
     on the Hub's host that is not trusted), `proxy_proto_not_https` (the
     proxy did not forward `https`) or `not_tls` (a plain request from another
     address, such as a bridge network proxy or a proxy on another host).
   - The Hub logs a refusal from a proxy on its own host at ERROR and reports
     the health check `broker_transport_proxy` for 15 minutes; other refusals
     are a WARN that names `server.trusted_proxies`.
   - The Runtime Broker logs an ERROR naming the reason and
     `server.trusted_proxies`, and reports its `control_channel` (and
     `conduit`) check unhealthy. The Hub's health summary then shows the
     broker as online but unable to receive commands.

### Asynchronous agent start (multi-node upgrade and downgrade)

Asynchronous agent start is always on (see [Asynchronous agent start](/scion/reference/server-config/#asynchronous-agent-start)). During a rolling upgrade between versions that write the `hub_instances` registry, starts stay synchronous automatically while any live Hub replica lacks `async_start_v1`.

- **Multi-node upgrade from a version before the `hub_instances` registry:** replicas on a version that does not register in `hub_instances` are not visible to that capability check. Upgrade all Hub replicas together (or upgrade first to an intermediate release that writes `hub_instances`) so mixed pre-registry and post-registry replicas do not serve starts simultaneously. Single-node Hubs need no extra step.
- **Before downgrading a Hub node:** wait `launch_timeout` (`server.hub.launch_timeout`, default `5m`) plus 15 seconds with no new asynchronous starts in flight before running a binary that lacks `async_start_v1`. Consistent with the one-way upgrade policy above, downgrading to a pre-`async_start_v1` binary is unsupported.

### `launch_commit_quota_v1` (multi-node upgrade and downgrade)

Launch-commit quota reservation omits create-time reservations for never-started `created` and `provisioning` agents (`ProvisionOnly`, workspace-bootstrap, and `GatherEnv` `202`) and reserves `max_agents_per_broker` and `max_agents_per_project` inside the launch claim instead. During a multi-replica rolling upgrade, newer Hub replicas keep create-time reservations and pre-dispatch capacity counting active automatically while any live Hub replica in `hub_instances` lacks `launch_commit_quota_v1`. Once every live replica advertises `launch_commit_quota_v1`, new never-started rows hold zero reservations and hourly reconciliation cleans up stale pre-dispatch reservations.

- **No direct rollback to a pre-`launch_commit_quota_v1` binary:** once all live replicas advertise `launch_commit_quota_v1` and unreserved `created` or `provisioning` rows have been created, rolling back directly to an older Hub binary that lacks `launch_commit_quota_v1` (and does not reserve inside `POST /api/v1/projects/:projectId/agents/:agentId/env` or `POST /:id/workspace/sync-to/finalize`) is unsupported. Consistent with the one-way upgrade policy above, restore a pre-upgrade database backup if returning to a pre-`launch_commit_quota_v1` build.

### `tokenomics.usage_ledger` (hourly rollups during rolling upgrade or rollback)

When a Hub build with `usage_rollups_hourly` ingests its first usage batch, it records a write-once UTC hour-aligned coverage marker (`system.usage_rollups_hourly_coverage`) set to the next complete UTC hour (`ceil_hour(DB now)`).

- **Rolling upgrade or rollback:** If an older Hub binary (without `usage_rollups_hourly`) ingests usage events concurrently with a newer replica during a multi-replica rolling upgrade, or after a binary rollback, those events land in `usage_rollups_daily` without corresponding `usage_rollups_hourly` rows. Before serving hourly granularity on the scoped usage APIs (`/api/v1/projects/:id/usage`, `/api/v1/users/:id/usage`, `/api/v1/me/usage`, `/api/v1/usage`), the Hub compares full-day `SUM(events)` between `usage_rollups_hourly` and `usage_rollups_daily` across every UTC day the requested window overlaps (including partial edge days and the coverage-marker day). On any mismatch, auto-granularity falls back to `day` (serving complete daily totals) and explicit `groupBy=hour` returns `400`.
- **Coverage-marker day:** Because the coverage-marker day's daily rollup includes pre-marker events that have no hourly rows, windows touching the coverage-marker day mismatch the full-day cross-check and are served at `day` granularity (explicit `groupBy=hour` returns `400`). Hourly granularity becomes available for windows starting on the first complete UTC day after the upgrade (or on the coverage day itself only if no pre-marker events were ingested on that day).
- **Redundant `runattribution_created_at` index on existing databases:** Newer Hub builds add the composite `runattribution_created_at_agent_id` index `(created_at, agent_id)` on `run_attribution`, which supersedes the earlier single-column `runattribution_created_at` index. Because schema auto-migration runs with `WithDropIndex(false)`, databases upgraded from earlier builds retain `runattribution_created_at` alongside `runattribution_created_at_agent_id`. The redundant index is harmless (minor write and storage overhead only) and can be left in place, or operators may drop it manually:
  - **SQLite:** `DROP INDEX IF EXISTS runattribution_created_at;`
  - **PostgreSQL:** `DROP INDEX CONCURRENTLY IF EXISTS runattribution_created_at;` (run outside a transaction block; dropping without `CONCURRENTLY` acquires an `ACCESS EXCLUSIVE` lock on `run_attribution` for the duration of the drop).

### `tokenomics.operational_quotas` (pre-P4 `stop_and_pause` downgrade note)

Operational quotas (`tokenomics.operational_quotas`) add additive tables (`quota_usage_daily`, `quota_agent_origins`, `quota_weight_revisions`, `quota_interventions`) and nullable `usage_events` columns, plus the `stop_and_pause` entitlement `tokenAction`. Pre-P4 Hub binaries do not recognize `stop_and_pause`: they treat stored `stop_and_pause` entitlements as non-blocking (fail-open on admission) and default their equal-cap tie-break rank to `pause_new`. Because `stop_and_pause` writes are strictly gated behind the default-off alpha experiment `tokenomics.operational_quotas`, no `DowngradeFloor` bump is required for standard deployments; however, operators who enabled `tokenomics.operational_quotas` **must** convert any `stop_and_pause` entitlements to `suspend_and_pause` or `pause_new` (or disable `tokenomics.operational_quotas`) before downgrading Hub binaries to a pre-P4 release. See [Operational Quotas Rollout and Observability](/scion/hosted/single-node/observability/#safe-disablement-and-rollback).

## What a newer build rewrites one way

| Stored data | What startup does | Effect on an older binary |
| :--- | :--- | :--- |
| Built-in role definitions and their revision markers (`hub_settings` keys `builtin_role.revision.<role>`) | The role reconciler sets each built-in role's permission list to the build's list and records the build's role revision. It never lowers a revision: a role whose stored revision is higher than the build's is left alone. | For each role whose revision the newer build raised, the older build keeps the newer build's permission list, because it will not lower the revision, and it logs the warning described below. A role whose revision the newer build did not raise, but whose computed permission list differs between the builds, is rewritten to the older build's list at startup, with no warning. |
| Project members group marker (group annotation) | A one-time migration rewrites the old key `scion.io/system-project-members-group` to `scion.io/project-members-group`, and records completion in the `hub_settings` key `migration_legacy_project_members_group_marker_v1`. | A build from before the marker change recognises only the old key, so it does not recognise the rewritten groups as project members groups. |
| Settings files (`settings.yaml`, global and per project) | When the file is loaded, a legacy `hub.grove_id` key is rewritten in place to `hub.project_id`. | A build that reads only `hub.grove_id` no longer finds the project link. |
| `.scion` project marker files | When a marker file is read, legacy `grove-id`, `grove-name` and `grove-slug` keys are rewritten in place to `project-id`, `project-name` and `project-slug`. | A build that reads only the `grove-*` keys no longer finds them. |
| Provisioning sentinel of shared workspaces (`<subpath_root>/<project-id>/workspace/.scion-provisioned`) | On a shared project storage backend, the Hub moves a workspace-root sentinel to the project's provisioning state directory (`provision/.scion-provisioned`) and removes the workspace-root file and its git exclude line, at every Hub start and right after a project storage migration run for the workspaces that run moved. See [Upgrading from releases that kept the sentinel in the workspace](/scion/hosted/ha/kubernetes/#upgrading-from-releases-that-kept-the-sentinel-in-the-workspace). | An older build, and an agent image from before the provisioning state directory, look for the sentinel in the workspace root only, so they provision the workspace again on every start. |
| `templates` table (`config` and `image` columns) | After schema migration, startup drops the retired `templates.config` and `templates.image` columns on SQLite and PostgreSQL (`templates.agent_config` is kept). | An older build that queries or writes `templates.config` or `templates.image` fails against the migrated schema. |
| Artifact grants (`artifact_grant` table, migration `0014_review_ladder`) | Startup converts legacy user `write` grants on live agent-owned artifacts that no grant event names (created by the retired review-only grant path before the `review` level existed) to `review` grants, recording a `grant_changed` event (`oldPermission: "write"`, `newPermission: "review"`, authority `migration`). That change raised the downgrade floor to `nightly-20261120`. | An older build from before the grant ladder did not treat `review` grants as conferring `read` access on their own, and the running Hub refuses `update-binary` downgrades to targets older than the downgrade floor with `below_downgrade_floor`. |
| `messages` table (`thread_id` column and its indexes) | After schema migration, startup drops the retired `messages.thread_id` column and its three indexes (`message_thread_id_channel_created_id`, `message_thread_id_created_id`, `idx_messages_thread_id`). That change raised the downgrade floor to `nightly-20261205`. | Older builds that define `thread_id` on the message schema and query `messages.thread_id` fail against the migrated schema, and the running Hub refuses `update-binary` downgrades to targets older than `nightly-20261205` with `below_downgrade_floor`. |
| Runtime Broker project layout (`<globalDir>/projects/<slug>/.scion` regular-file markers) | At agent launch time (while the default-on [`broker.layout_repair`](/scion/reference/experiments/#server-experiments-with-notes) experiment is enabled), Runtime Broker layout migration writes `<globalDir>/broker-workspaces/<slug>`, backs up the retired regular-file `<globalDir>/projects/<slug>/.scion` marker to `<globalDir>/project-configs/<slug>__<id8>/.scion/retired-workspace-marker`, and removes the retired marker file. That change raised the downgrade floor to `nightly-20261207`. | Older builds resolve Hub-managed projects solely via regular-file `.scion` markers, so a binary-only downgrade breaks project resolution unless each retired marker is manually restored from its backup (see `scion doctor --help`). The running Hub refuses `update-binary` downgrades to targets older than the downgrade floor with `below_downgrade_floor`. |
| Notification channel secrets (`hub_settings["notifications"]`) | Startup migrates notification channel secrets out of `hub_settings["notifications"]` into the Hub secret store (`notif_channel__<id>__<param>`), persisting stripped channel params plus `secret_versions` metadata. That change raised the downgrade floor to `nightly-20261214`. | Older builds read `hub_settings["notifications"]` directly without resolving `secret_versions` and fail validation on every migrated channel. |
| Chat trigger bindings (`chat_trigger_bindings` table) | Startup drops the retired `chat_trigger_bindings` table during schema migration, replaced by project-level `chat_trigger_project_sources`. That change raised the downgrade floor to `nightly-20261221`. | Older builds define `ChatTriggerBinding` and query `chat_trigger_bindings`, so downgrading below `nightly-20261221` would recreate an empty bindings table and break chat trigger source resolution. Projects that relied on per-conversation bindings must re-enable project-level chat trigger sources. |
| `agent_session_metrics` legacy token columns (`tokens_input`, `tokens_output`, `tokens_cached`, `tokens_reasoning`) | Startup drops the retired legacy token columns from `agent_session_metrics` during schema migration. That change raised the downgrade floor to `nightly-20261222`. | Older builds select and sum those dropped columns in Ent queries and fail against the migrated schema. The running Hub refuses `update-binary` downgrades to targets older than `nightly-20261222` with `below_downgrade_floor`. |
| Duplicate-user merge (`users.status = 'merged'`) | Committing a duplicate-user merge writes `users.status = 'merged'`. That change raised the current downgrade floor to `nightly-20261226`. | Older builds' Ent `User` enum scan fails on the unknown `'merged'` status value once any merge has been committed. The running Hub refuses `update-binary` downgrades to targets older than `nightly-20261226` with `below_downgrade_floor`. |

Other one-time data migrations record their completion in `hub_settings` keys
whose names start with `migration_`. They are not reverted either.

## The startup warning

At startup, the role reconciler checks each built-in role's stored revision
against the running build's. When one or more stored revisions are higher
(a newer build has started on this database), it leaves those roles
unchanged and logs one warning:

```text
level=WARN msg="Stored built-in role revisions are newer than this Hub build's. A newer Hub build has started on this database; this build does not lower the roles, so it runs with the newer build's permission lists. Running an older Hub binary after a newer build has started (a binary rollback) is unsupported." roles="hub-member (stored revision 5, this build's revision 4)" count=1
```

`roles` names each affected role with its stored revision and the running
build's revision. The Hub still starts. Nothing is logged when every stored
revision is equal to or lower than the build's. If you see this warning, run
the newer build again, or restore the database and settings files from
before the newer build first started.
