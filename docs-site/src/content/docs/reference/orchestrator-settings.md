---
title: Orchestrator Settings (settings.yaml)
description: Configuration reference for the Scion CLI and orchestrator.
---

This document describes the configuration for the Scion orchestrator, managed through `settings.yaml` files. These settings control the behavior of the CLI, local agent execution, and connections to the Scion Hub.

## File Locations

Scion loads settings from the following locations, merging them in order (later sources override earlier ones):

1.  **Global Settings**: `~/.scion/settings.yaml` (User-wide defaults)
2.  **Project Settings**: `.scion/settings.yaml` (Project-specific overrides)
3.  **Environment Variables**: `SCION_*` overrides.

### Keys read from project settings

A project's settings (`.scion/settings.*`, or the project's external settings directory) are read through a deny-by-default allow-list of top-level keys. Only these top-level keys are read from them:

- Project identity and format: `schema_version`, `project_type`, `project_id`, and `hub` (the project's Hub link; `hub.token`, `hub.apiKey` and `hub.lastSyncedAt` are never read from files).
- Agent defaults: `active_profile`, `default_template`, `default_harness_config`, `default_model`, `default_thinking_level`, `default_max_turns`, `default_max_model_calls`, `default_max_duration` and `default_resources`.
- Runtimes, profiles and harness configs: `runtimes`, `runtime`, `profiles` and `harness_configs`.
- Images, telemetry, CLI and workspace: `image_registry`, `image_tag`, `telemetry`, `cli`, `workspace_path`, `shared_dirs` and `local_experiments`.

Every other top-level key in a project's settings is ignored, including `server`, `hub_connections`, `use_host_credentials`, `auto_inject_gcloud_adc`, `managed_agents`, `agent_policy`, `quotas`, `agent_secrets`, `broker_policy`, `project_defaults`, `auto_expose_ports`, the Hub-level defaults (`default_runtime_broker`, `default_timezone`, `default_gcp_identity_mode`, `default_gcp_identity_service_account_id`, `default_max_agent_role`, `default_agent_role`) and any key Scion does not recognize. Legacy aliases that resolve under an ignored key, such as `hub.brokerId`, `hub.brokerToken` and `hub.brokerNickname` (now `server.broker.*`), are ignored too. The value from the global settings and the defaults applies instead, and Scion logs one warning, `project settings set keys that are not read from project settings (project settings are moving to the Hub); ignored`, naming the ignored key paths and files (never their values). [`scion config set`](/scion/reference/cli/#scion-config) refuses to write these keys to a project's settings; use `--global` to write a known key to the global settings file.

## Versioned Format

Settings files use a versioned format identified by the `schema_version` field. The current version is `1`.

```yaml
schema_version: "1"
active_profile: local
default_template: gemini
```

:::note[Legacy Format]
Files without `schema_version` are treated as legacy format. Run `scion config migrate` to automatically convert legacy files to the versioned format.
:::

## Top-Level Fields

| Field | Type | Description |
| :--- | :--- | :--- |
| `schema_version` | string | **Required**. Must be `"1"`. |
| `active_profile` | string | The name of the profile to use by default (e.g., `local`, `remote`). A new project's `.scion/settings.yaml` does not set it, so the project uses the global value; set it in the project file to pin a different profile for that project. In a project linked to a Hub, the project's Hub settings ([`scion project settings`](/scion/reference/cli/#scion-project)) decide the defaults (`defaultTemplate`, `activeProfile`, `defaultHarnessConfig`, `defaultHarnessAuth`, `defaultMaxTurns`, `defaultMaxModelCalls`, `defaultMaxDuration`, `defaultResources`, `defaultGCPIdentity`) for agents created through the Hub; the local `default_template` and `active_profile` keys apply only as a Runtime Broker fallback when neither the create request nor the Hub provides a value. On a Runtime Broker co-located with a database-backed Hub that stores at least one profile, profiles come from the Hub's stored profiles; with none stored, the settings file's profiles apply. The default profile is then `active_profile` if it is a stored profile. Otherwise, if the Hub stores exactly one profile, that profile is used (the Runtime Broker logs which one and why). Built-in profiles that agents or projects still reference, and the built-in runtimes they need, keep resolving beside the stored profiles (a stored profile of the same name wins). With several stored profiles, a built-in profile that `active_profile` names is kept as well and used as the default. Otherwise a dispatch that needs the default profile is refused with an error that names the available profiles, listing kept built-ins after `retained built-in:`. The Hub's own reads of the default profile follow the same rule. The runtime selector (`GET`/`PUT /api/v1/system/runtime`, used during onboarding) does not: it always reads and writes the profile that `active_profile` names. |
| `default_template` | string | The default template to use when creating agents (e.g., `gemini`, `antigravity`). |
| `default_harness_config` | string | Default harness config to use. |
| `default_harness_auth` | string | Default authentication type for new agents (e.g., `api-key`, `vertex-ai`, `none`). |
| `image_registry` | string | Registry prefix for all standard harness images. Rewrites the registry portion of `scion-*` images (e.g., `ghcr.io/myorg`). See [Building Custom Images](/scion/local/custom-images/). |
| `image_tag` | string | Experimental (`hub.image_tag_setting`). Tag of the standard `scion-*` images whose tag is `latest` or absent: `version` for the Hub binary's release version (`vX.Y.Z`, `vX.Y.Z-preview.N`, `vX.Y.Z-rc.N`, or `nightly-YYYYMMDD`), or a literal tag (e.g., `v0.3.0-preview.5`; `latest` opts out of the version default). A set value is applied only while `hub.image_tag_setting` is on, but any set `image_tag` (`image_tag: latest` included) suppresses `hub.image_tag_version_default` even while `hub.image_tag_setting` is off. Unset: a release build (`vX.Y.Z`, `vX.Y.Z-preview.N`, `vX.Y.Z-rc.N`, or `nightly-YYYYMMDD`) of the Hub uses its own version (`hub.image_tag_version_default`, on by default); other builds and disabled `hub.image_tag_version_default` leave images unchanged. See [Image tag](/scion/reference/settings-precedence/#image-tag-experimental). |
| `default_max_turns` | int | Default maximum number of turns an agent can take before termination. |
| `default_max_model_calls` | int | Default maximum number of LLM model calls an agent can make. |
| `default_max_duration` | string | Default maximum execution time (e.g., `"2h"`, `"45m"`) for an agent. |
| `default_resources` | object | Default resource requests and limits (`requests`, `limits`, `disk`). See [Resource Specification](#resource-specification-resources) below. |
| `default_gcp_identity_mode` | string | Hub server only. Hub-wide fallback GCP metadata mode for new agents: `block`, `passthrough`, or `assign`. Applied when neither the create request nor the project's default GCP identity names one. See [Hub-Default GCP Identity](/scion/hosted/ha/permissions/#hub-default-gcp-identity). |
| `default_gcp_identity_service_account_id` | string | Hub server only. ID of the verified, hub-scoped service account assigned when `default_gcp_identity_mode` is `assign`. |

## CLI Configuration (`cli`)

General behavior settings for the command-line interface.

```yaml
cli:
  autohelp: true
  interactive_disabled: false
```

| Field | Type | Description |
| :--- | :--- | :--- |
| `autohelp` | bool | Whether to print the usage block after an argument or flag error. Default: `true`. |
| `interactive_disabled` | bool | If `true`, disables all interactive prompts (useful for scripts). |

## Hub Client Configuration (`hub`)

Settings for connecting the CLI to a Scion Hub.

```yaml
hub:
  endpoint: "https://hub.example.com"
  project_id: "uuid-or-slug"
```

| Field | Type | Description |
| :--- | :--- | :--- |
| `endpoint` | string | **Deprecated and ignored by the CLI**, which takes its Hub only from the hub list ([Working with Several Hubs](/scion/hosted/user/multiple-hubs/)); accepted so existing settings files still load, and nothing in the CLI writes it. The value in the global settings is imported once into the hub list as a named hub (`local` for the workstation hub), and becomes the current hub when none is current; for a linked project, its own value (or the inherited global one) is imported once as that directory's link entry. To add a hub, use `scion hub add <name> <url>`. When an agent is provisioned, a `hub.endpoint` in the agent's `scion-agent.yaml` still sets the Hub endpoint that agent is given; when neither it nor the Runtime Broker supplies one, the project's settings `hub.endpoint` is used if those settings still mark the Hub as enabled (the deprecated `hub.enabled: true`, or an endpoint with a token or API key). Servers use `server.hub.public_url` and `server.broker.hub_endpoint` instead, and fall back to this value only as a deprecated legacy source (see [Server Configuration](/scion/reference/server-config/)). |
| `project_id` | string | The unique identifier for this project on the Hub. |
| `linked` | bool | Written by the CLI: `true` once the project is linked, `false` after `scion hub unlink` (agent commands then refuse until `scion hub link`). Unset means never linked; the project links on its first command. |
| `enabled`, `local_only` | bool | **Deprecated and ignored.** Accepted so existing settings files still validate. `scion hub status` notes it when they are set; see the [migration page](/scion/reference/local-mode-removal/). |

:::caution[Moved Fields]
Legacy fields like `token`, `apiKey`, and broker identity fields (`brokerId`) have been removed. 
- **Dev Auth** is now handled via `server.auth.dev_token` (or `SCION_DEV_TOKEN`).
- **Broker Identity** is now configured in the `server.broker` section (see [Server Configuration](/scion/reference/server-config/)).
- **Runtime Broker Hub Connections** live in `~/.scion/hub-credentials/<name>.json` (managed by `scion runtime-broker register`, `join`, and `deregister`), not in settings files; `scion config set` refuses `hub_connections` and `hub_connections.<name>.<field>` as not writable.
:::

## Runtimes (`runtimes`)

Defines the execution backends available to Scion.

```yaml
runtimes:
  docker:
    type: docker
    host: "unix:///var/run/docker.sock"

  podman:
    type: podman
    host: "unix:///run/user/1000/podman/podman.sock"
  
  remote-k8s:
    type: kubernetes
    context: "my-cluster"
    namespace: "scion-agents"
```

| Field | Type | Description |
| :--- | :--- | :--- |
| `type` | string | The runtime type: `docker`, `podman`, `container` (Apple), `kubernetes`, or `cloudrun` (Cloud Run Instances). |
| `host` | string | (Docker/Podman) The daemon socket or TCP address. Optional for Podman (defaults to CLI). |
| `hardened` | bool | (Docker, local workstation mode) Default: `false`. Opt-in hardened Docker mode: starts agent containers with `--security-opt no-new-privileges`, `--cap-drop ALL` adding back only the minimal capabilities `sciontool init` needs before dropping privileges (`SETUID`, `SETGID`, `CHOWN`, `FOWNER`, `DAC_OVERRIDE`, `KILL`; never `NET_ADMIN`, `NET_RAW`, or `SYS_ADMIN`; metadata interception and optional `init-firewall.sh` run in the short-lived `netns-setup` sidecar, and GCS FUSE mounts are refused), removes `/etc/sudoers.d` grants (`scion`, `scion-firewall`) and strips `sudo`'s setuid bit at container init, and fails closed if a root container cannot drop to a non-zero UID/GID. Operator-only: read from global settings only; ignored with a warning in a project's `.scion/settings.yaml`, and project-defined Docker runtime entries cannot weaken an operator-enabled hardened Docker runtime. For hosted Runtime Brokers, configure [`server.broker.instances[].runtime_target.hardened`](/scion/reference/server-config/#runtime-target-serverbrokerinstancesruntime_target) instead. |
| `context` | string | (Kubernetes) The kubectl context name. |
| `namespace` | string | (Kubernetes) The target namespace. |
| `sync` | string | File sync strategy (e.g., `tar`). |
| `gke` | bool | (Kubernetes) Enable GKE-specific features (e.g., Workload Identity, Autopilot scheduling). Default: `false`. |
| `priority_class_name` | string | (Kubernetes) Default `priorityClassName` applied to agent pods using this runtime entry. Must name a `PriorityClass` that already exists on the cluster — Scion does not create one. An agent's inline config `kubernetes.priorityClassName` overrides this (a template's `kubernetes` block is ignored). Unset means no priority class (pods schedule at priority 0). |
| `list_all_namespaces` | bool | (Kubernetes) List agents across all namespaces. Default: `false`. |
| `shared_dir_storage_class` | string | (Kubernetes) Default StorageClass for shared-dir PVCs. Must support `ReadWriteMany`. A profile's value wins over this, and an agent's inline config `kubernetes.shared_dir_storage_class` wins over both (a template's value is ignored). No default: on the local backend, a start that needs a new shared-dir claim fails until a class is set (see [Kubernetes: starts that need a new claim](/scion/hosted/ha/kubernetes/#starts-that-need-a-new-claim)). |
| `shared_dir_size` | string | (Kubernetes) Default size for each shared-dir PVC, as a positive Kubernetes quantity (e.g. `10Gi`, `1Ti`). Same precedence as `shared_dir_storage_class`. Default: `10Gi`. |
| `safe_to_evict` | bool | (Kubernetes) Set to `false` to add the `cluster-autoscaler.kubernetes.io/safe-to-evict: "false"` annotation to agent pods. Only `false` has an effect; unset or `true` adds nothing. A profile's value wins over this, and an agent's inline config `kubernetes.safeToEvict` wins over both (a template's value is ignored). Ignored, with a validation warning, on other runtime types. |
| `kubernetes_service_account_mappings` | map | (Kubernetes) Map of lowercase GCP service account email to Kubernetes ServiceAccount name, used by GCP identity mode `assign`: the agent pod runs as the mapped ServiceAccount through GKE Workload Identity. Each mapped ServiceAccount must already exist in this entry's namespace and be bound to the service account; Scion does not create or bind mapped ServiceAccounts (for opt-in creation of the conventional ServiceAccount for Hub-minted accounts, see `create_service_accounts`). A profile's entry for the same email wins over this. Without an entry, the broker uses the one ServiceAccount in the namespace annotated `iam.gke.io/gcp-service-account` with the email, if there is exactly one; that discovery needs `list` on `serviceaccounts` in the namespace. Read from global settings only; a project's `settings.yaml` value is ignored. See [GCP identity mode "assign"](/scion/hosted/ha/kubernetes/#gcp-identity-mode-assign-workload-identity-mapping). |
| `kubernetes_block_service_account` | string | (Kubernetes) Kubernetes ServiceAccount the agent pod runs as when its GCP identity mode is `block`. Use a dedicated ServiceAccount with no Workload Identity annotation and no IAM grants; Scion does not create or check the block ServiceAccount. Unset or empty: the pod runs as the namespace's default ServiceAccount. A profile's value wins over this. Read from global settings only. See [block](/scion/hosted/ha/kubernetes/#block). |
| `workload_identity_pool` | string | (Kubernetes) The GKE Workload Identity pool of the entry's cluster, `<cluster-project-id>.svc.id.goog`. The Runtime Broker reports it, with the namespace, for each profile on the entry (heartbeat `workloadIdentityTargets`), and while [`hub.k8s_workload_identity_setup`](/scion/reference/experiments/#server-experiments-with-notes) is on, a GCP service account the Hub mints is bound to the Kubernetes ServiceAccount named after its account ID in that namespace. Runtime entries only (no profile override). Read from global settings only (or the Hub database for a Runtime Broker in the same process as a database-backed Hub); a project's `settings.yaml` value is ignored with a warning. See [Workload Identity binding at mint](/scion/hosted/ha/kubernetes/#workload-identity-binding-at-mint). |
| `create_service_accounts` | bool | (Kubernetes) Default: `false`. When `true` and [`hub.k8s_workload_identity_setup`](/scion/reference/experiments/#server-experiments-with-notes) is on, the Runtime Broker creates the conventional Kubernetes ServiceAccount (`<account ID>`) in this entry's namespace on first GCP identity mode `assign` start of a Hub-minted GCP service account when neither `kubernetes_service_account_mappings` nor annotation discovery matched, reported as `ksaCreation: true` on `workloadIdentityTargets` so the Hub marks Hub-minted accounts `creatable` (`KSA created at start`). Existing ServiceAccounts are never modified (`400 identity_ksa_conflict` on collision). Requires `get`, `list`, and `create` on `serviceaccounts` in the agent namespace (`scion doctor` checks all three when enabled). Runtime entries only; read from global settings only (or the Hub database on a co-located server); a project's `settings.yaml` value is ignored with a warning. See [GCP identity mode "assign"](/scion/hosted/ha/kubernetes/#gcp-identity-mode-assign-workload-identity-mapping). |
| `node_selector` | map | (Kubernetes) Operator-owned `nodeSelector` (`map[string]string`) applied to agent pods using this runtime entry. All Kubernetes runtime entries targeting the same `context` and `namespace` must agree on their placement fields. A profile's `node_selector` merges per key over this (except `scion.dev/pool`, which a profile cannot change). An agent's `kubernetes.nodeSelector` may add keys not set by the operator policy, but cannot change any operator-set key. See [Runtime Broker instance placement](/scion/reference/server-config/#runtime-broker-instance-placement). |
| `tolerations` | list | (Kubernetes) Operator-owned pod tolerations (`key`, `operator`, `value`, `effect`). A profile's `tolerations` merge with this list. Each of an agent's `kubernetes.tolerations` must match an operator toleration (and an empty-key `Exists` toleration on an agent is always refused). |
| `runtime_class_name` | string | (Kubernetes) Operator-owned `runtimeClassName` (DNS-1123 subdomain) for agent pods. A profile's non-empty `runtime_class_name` wins over this. An agent's `kubernetes.runtimeClassName` must be empty or match the resolved operator value. |
| `cloudrun` | object | (Cloud Run Instances) Settings when `type` is `cloudrun`: `project_id`, `location`, `service_account`, `network`, `subnetwork`, `nfs_server`, `nfs_export`, `assignable_service_accounts` (global settings only: list of lowercase `*.gserviceaccount.com` GCP service account emails this Runtime Broker may attach to an instance for GCP identity mode `assign` while [`hub.cloudrun_native_identity`](/scion/reference/experiments/#server-experiments-with-notes) is on; reported on heartbeats in `serviceAccountMappings` with `source: "cloudrun_allowlist"`; empty or unset refuses `assign`, and a project's `settings.yaml` value is ignored with a warning), and `block_service_account` (global settings only: lowercase `*.gserviceaccount.com` GCP service account email the instance runs as when the agent's GCP identity mode is `block`, unset, or a hub-default `passthrough` while `hub.cloudrun_native_identity` is on; reported on heartbeats only as the boolean `cloudRunBlockAccount`, never by email; unset refuses `block` with `400`, and a project's `settings.yaml` value is ignored with a warning). |
| `env` | map | Environment variables to set for the runtime. |

**Strict runtime entry validation:** On settings writes (`PUT /api/v1/admin/server-config`), unknown keys inside a runtime entry (for example `runtimes.<name>.resources` or a misspelt field name) are refused with `422 validation_error` naming the unrecognized keys (`additionalProperties: false` in the `runtimes` section schema). If a pre-existing stored runtime entry already carries a stray unknown key from an older or hand-edited config, send `null` for that specific key to remove it; sending `null` for an unknown key that is not already stored is rejected.

Storage placement is not a per-runtime or per-profile setting. The former `shared_dir_storage_backend`, `shared_dir_storage_backends`, `home_storage_backend` and `home_storage_leaf` keys are removed: settings validation, the Hub admin settings API (`PUT /api/v1/admin/server-config`) and Runtime Broker instance loading reject them with an error that names [`server.project_storage`](/scion/reference/server-config/#project-storage-serverproject_storage), which places every agent's workspace, shared directories and home. If an existing settings file or stored runtime/profile still carries one of these keys, startup reports `storage_overrides` as degraded (`storage_override_errors` on `GET /api/v1/admin/server-config`) and starting an agent on that runtime (or an agent whose legacy `shared-dir-storage.json` pins `nfs` while the project storage layout is not shared) is refused before anything is created with `422 storage_migration_required`. For a node-local directory, such as a build cache, use an ordinary `volumes:` entry instead.

The `cloudrun` runtime needs an NFS (Filestore) workspace share: set [`server.project_storage.backend`](/scion/reference/server-config/#project-storage-serverproject_storage) to `nfs` with the share in `nfs.shares[0]`. In `clone-per-agent` mode on `cloudrun`, each agent mounts its own workspace directory on the share (`<subpath_root>/<project id>/agents/<slug>/workspace`, cloned inside the container on first start by `sciontool init`) instead of the shared `<subpath_root>/<project id>/workspace` checkout. At every start, the Runtime Broker provisions the Agent home onto `<subpath_root>/<project id>/agents/<slug>/home-<agent id>` on the share (bounded at `4096` entries, `64 MiB`, and `32` directory levels, without following symbolic links), while harness credentials and harness outputs stay on a `16Mi` in-memory volume (`scion-mem`) and the agent's Hub credential arrives via staged secrets (`SCION_HUB_TOKEN_STAGED`). A start acts only on its own run's Cloud Run instance: if an existing instance belongs to another run (`scion.run_id`), the start refuses with a run conflict (`ErrRunConflict`) without replacing that instance or touching its directories, and if instance creation is refused before an instance exists, start cleanup removes only the NFS directories (`home-<agent id>`, `workspace`, `agents/<slug>`) that this start created. When the [`hub.cloudrun_native_identity`](/scion/reference/experiments/#server-experiments-with-notes) experiment is on, the Hub checks the broker's stored profile report (`mappingsReportVersion` `3`, `cloudRunNativeIdentity: true`, `cloudRunBlockAccount`, and `serviceAccountMappings` with `source: "cloudrun_allowlist"`) before dispatch and refuses an unmapped or unsupported identity with `422 identity_not_mapped`, records `native_cloud_run: true` on `appliedConfig` (cleared only after a confirmed stop or delete), sends the native marker (`gcp_identity.native_cloud_run` on create, `SCION_METADATA_NATIVE_CLOUDRUN=1` in resolved env on start and restart), strips `gcp:token:*` scopes from the agent's Hub tokens, and refuses `POST /api/v1/agent/gcp-token` and `POST /api/v1/agent/gcp-id-token` with `403 forbidden`. On the Runtime Broker, GCP identity mode `assign` runs the instance as the Hub-assigned service account (requiring the Hub's native marker and an entry in global `cloudrun.assignable_service_accounts`, and refusing when `SCION_INIT_FIREWALL` is enabled or invalid) with `SCION_METADATA_MODE=passthrough` inside the container, while `block`, an unset mode, or a hub-default `passthrough` runs the instance as global `cloudrun.block_service_account` with `SCION_METADATA_MODE=block` inside the container (`400` if `block_service_account` is unset), explicit or project-default `passthrough` is refused with `400`, and this run's existing instance is deleted and recreated on start or restart rather than started in place (see [Hub-Default GCP Identity](/scion/hosted/ha/permissions/#hub-default-gcp-identity)). Each IAP SSH exec (`IAPExecConnector`) looks up the target instance via the Cloud Run Instances API and names its `service_account` in the OS Login `signSshPublicKey` request, fails (dropping any cached key) when the instance's service account cannot be determined, reuses a signed key only for the same instance (name and UID) and service account while at least 60 seconds of validity remain, and drops the cached key on `Stop`, `Delete`, and launch cleanup (`DeleteResource`). `scion doctor` checks `iam.serviceAccounts.actAs` across every configured Cloud Run agent service account (`service_account`, `block_service_account`, and `assignable_service_accounts`; `roles/iam.serviceAccountUser` is required even when an account is the Hub's own service account) and warns when `project_storage.homes` is set on a host with no flat `cloudrun` instance. Agent start on `cloudrun` with any other workspace backend is refused before an instance is created.

:::note
The `tmux` field is now deprecated. All agent sessions are wrapped in tmux by default.
:::

## Harness Configs (`harness_configs`)

Named configurations for agent harnesses. This replaces the legacy `harnesses` map.

```yaml
harness_configs:
  gemini:
    harness: gemini-cli
    image: "us-central1-docker.pkg.dev/.../scion-gemini-cli:latest"
    user: scion
    model: "gemini-1.5-pro"
  
  claude-beta:
    harness: claude
    image: "custom-claude:beta"
    env:
      ANTHROPIC_BETA: "true"
```

| Field | Type | Description |
| :--- | :--- | :--- |
| `harness` | string | **Required**. The harness type (e.g., `gemini-cli`, `claude`, `opencode`). |
| `image` | string | Container image to use. |
| `user` | string | Unix username inside the container. |
| `model` | string | Default model identifier. |
| `task_flag` | string | CLI flag name for passing the task (e.g., `--input`). When set, the task is delivered as a flag value instead of a positional argument. |
| `args` | list | Additional CLI arguments for the harness. Honoured only by the `generic` harness; ignored with a warning for all other harnesses (use the harness-config directory's `config.yaml` or template `command_args` for other harnesses). |
| `env` | map | Environment variables injected into the container. |
| `volumes` | list | Volume mounts. |
| `auth_selected_type` | string | Authentication method selection (harness-specific). |
| `secrets` | list | Required secrets for this harness configuration (see below). |

### Resource Specification (`resources`)

Defines the compute and disk constraints for an agent's container. The same shape is used by `default_resources`, `profiles.<name>.resources`, `profiles.<name>.harness_overrides.<harness-config>.resources`, and an agent's inline-config `resources` field (a template's is ignored). Harness configs themselves (`harness_configs.<name>`) have no `resources` field.

```yaml
resources:
  requests:
    cpu: "500m"
    memory: "1Gi"
  limits:
    cpu: "2"
    memory: "8Gi"
  disk: "40Gi"
```

| Field | Type | Description |
| :--- | :--- | :--- |
| `requests.cpu` | string | CPU request (for example `"500m"` or `"1"`). Kubernetes: CPU request. Cloud Run (`cloudrun`): used when `limits.cpu` is unset. |
| `requests.memory` | string | Memory request (for example `"1Gi"`). Docker/Podman: `--memory-reservation`. Kubernetes: memory request. Cloud Run (`cloudrun`): used when `limits.memory` is unset. |
| `limits.cpu` | string | CPU limit. Docker/Podman: `--cpus`. Kubernetes: CPU limit. Cloud Run (`cloudrun`): instance CPU (`"1"`, `"2"`, `"4"`, `"6"`, or `"8"` whole vCPU). |
| `limits.memory` | string | Memory limit. Docker/Podman: `--memory`. Kubernetes: memory limit. Cloud Run (`cloudrun`): instance memory (`512Mi` to `32768Mi` (`32Gi`) in whole `Mi` or `M`, within the vCPU band below). Exceeding it OOM-kills a process in the container. |
| `disk` | string | Kubernetes only. Sets the pod's `ephemeral-storage` request **and** limit to this value. Ignored by Docker/Podman; not mapped on Cloud Run (`cloudrun`, logged as `disk_not_applied`). |

Tiers merge field by field: a field set at a higher tier wins, and fields it leaves empty come from lower tiers. See [Settings Precedence](/scion/reference/settings-precedence/).

**Defaults.**

- All runtimes: `limits.cpu: "2"` is applied when no tier sets a CPU limit, unless `runtime.enforce_resource_defaults` is `false` (default `true`). There is no default memory limit.
- Docker only: every agent container starts with `--pids-limit 4096`, capping the processes and threads it can hold at 4,096 so a runaway agent cannot exhaust the host's process table. The cap is fixed (no `resources` field or setting changes it) and applies regardless of `runtime.enforce_resource_defaults`. Busy agents use a few hundred threads, but a very wide parallel build or test run inside one agent can reach the cap, and new processes or threads then fail to start (for example `fork: Resource temporarily unavailable`). Podman, Kubernetes and Cloud Run agents get no process cap from Scion.
- Cloud Run (`cloudrun`): each resource uses `resources.limits.cpu` / `resources.limits.memory`, falling back to `resources.requests.cpu` / `resources.requests.memory` when no limit is set (unless `runtime.enforce_resource_defaults` is `false`, `limits.cpu` is already set to the built-in `"2"`, raised to `requests.cpu` when `requests.cpu` is above `2`), and a resource left unset is checked at its platform default (`2` vCPU, `2048Mi` (`2Gi`)). Values are validated before any workspace or home directory is provisioned on the NFS share: CPU must be `1`, `2`, `4`, `6` or `8` whole vCPU (`"a Cloud Run instance takes 1, 2, 4, 6 or 8 vCPU"`), and memory must be a whole number of `Mi` or `M` (`"memory must be a whole number of Mi or M on Cloud Run"`) from `512Mi` to `32768Mi` (`32Gi`) within the vCPU's allowed memory range (`1` vCPU: `512Mi` to `4096Mi`; `2` vCPU: `512Mi` to `8192Mi`; `4` vCPU: `2048Mi` to `16384Mi`; `6` vCPU: `4096Mi` to `24576Mi`; `8` vCPU: `4096Mi` to `32768Mi`). A value outside these limits (`ResourceLimitsError`) answers HTTP `400` (`validation_error`) on synchronous create, start, and restart, and ends an asynchronous launch with launch error code `container_config`. `resources.disk` is not mapped (logged as `disk_not_applied` when set).
- Kubernetes only: `cpu`, `memory` and `ephemeral-storage` each get a default **request** (`250m`, `512Mi` and `10Gi`) only when neither a request nor a limit is set for that resource, in `resources` or in `kubernetes.resources`. When a limit is set without a request, the request is left unset and Kubernetes sets it equal to the limit. So with the built-in CPU limit a pod requests and is limited to 2 CPU, and a profile that sets only `limits.memory` is scheduled at that limit.
- Kubernetes never adds a default memory or ephemeral-storage limit. Those limits apply only when you set `limits.memory` or `disk` (or the same key in `kubernetes.resources.limits`). With `runtime.enforce_resource_defaults: false` and no resources set, a Kubernetes pod gets the three default requests and no limits.
- The built-in CPU limit never ends up below a larger CPU request. If `requests.cpu` is above `2` and no tier sets `limits.cpu`, the built-in limit is raised to the request, on every runtime. If `kubernetes.resources.requests.cpu` is above the resulting limit and `kubernetes.resources.limits.cpu` is unset, `kubernetes.resources.limits.cpu` is set to that request; Docker and Podman keep `--cpus 2`. A CPU limit you set yourself is never changed, so keep it at or above your CPU request.

**Effective limits visibility (Go runtime env and startup banner).**

Inside a container, tools such as `nproc` and `free` report host totals rather than cgroup quotas. To help agents and build tools size parallel work accurately:

- **Go runtime environment (`GOMAXPROCS`, `GOMEMLIMIT`):** Docker, Podman, and Kubernetes derive `GOMAXPROCS` (the CPU limit rounded up to whole cores, at least `1`) and `GOMEMLIMIT` (90% of the memory limit, rounded down to whole `MiB`) from `resources.limits`. Inside Linux containers, `sciontool init` also reads effective cgroup limits (cgroup v2 `cpu.max` / `memory.max`, with cgroup v1 fallback) and exports any unset `GOMAXPROCS` or `GOMEMLIMIT`. Explicit values in agent `env` (for example `GOMEMLIMIT: "off"` or a custom `GOMAXPROCS`) always win.
- **Startup banner and init log:** At container startup, `sciontool init` logs the effective cgroup limits and prints a single-line banner at the top of the tmux `agent` window (for inline tmux starts such as Docker and Podman):
  - When limits are set: `Resources: CPU 2 (host: 32 CPUs) | Memory 8 GiB`
  - When a limit is unset: `Resources: CPU 2 (host: 32 CPUs) | Memory unlimited (host: 64 GiB, 10 GiB avail)` (showing host CPU count and host memory total/available headroom from `/proc/meminfo`).

### Required Secrets

Define secrets that must be provided to the agent. During agent creation, Scion utilizes an interactive `secrets-gather` pipeline to prompt for missing values if they are not already securely stored on the backend, ensuring sensitive credentials are never written to plain text configuration files.

```yaml
secrets:
  - key: GEMINI_API_KEY
    description: "Gemini API key"
    type: environment
  - key: service_account
    description: "Service account JSON"
    type: file
    target: /run/secrets/sa.json
```

| Field | Type | Description |
| :--- | :--- | :--- |
| `key` | string | **Required**. The secret key name. |
| `description` | string | Human-readable description. |
| `type` | string | Projection type: `environment` (default) or `file`. |
| `target` | string | For `file` type, the path where the secret is mounted. |

## Profiles (`profiles`)

Profiles bind a Runtime to a set of Harness Configs and overrides. They allow you to switch between environments (e.g., "Local Docker" vs "Remote Kubernetes") easily.

```yaml
profiles:
  local:
    runtime: docker
    default_template: gemini
    default_harness_config: gemini
    harness_overrides:
      gemini:
        image: "gemini:dev"
```

| Field | Type | Description |
| :--- | :--- | :--- |
| `runtime` | string | **Required**. Name of a runtime defined in `runtimes`. |
| `default_template` | string | Default template for agents created under this profile. |
| `default_harness_config` | string | Default harness config name for agents created under this profile. |
| `image_registry` | string | Profile-level registry. Beats the top-level `image_registry` of the same source; a saved Hub top-level value and a node's `SCION_IMAGE_REGISTRY` beat a settings-file profile value. See [Image registry order](/scion/reference/settings-precedence/#image-registry-order). |
| `image_tag` | string | Experimental (`hub.image_tag_setting`). Profile-level image tag (`version`, `latest`, or a literal tag). Beats the top-level `image_tag` of the same source; any set `image_tag` suppresses the `hub.image_tag_version_default` release version default even while `hub.image_tag_setting` is off, and a set value is applied only while `hub.image_tag_setting` is on. See [Image tag](/scion/reference/settings-precedence/#image-tag-experimental). |
| `volumes` | list | Volume mounts for agents created under this profile, appended after the harness config's `volumes`. Each entry has `target` (required), `source`, `read_only`, `type`, `bucket` (GCS bucket name), `prefix` (GCS object prefix), `mode` (mount options), `server` (NFS server host or IP), `volume_name` (Cloud Run or GKE volume name) and `pull_policy` (OCI image volumes only). `type` is matched case-insensitively and may be `local` (default; host bind mount, requires `source`), `gcs` (GCS FUSE mount, requires `bucket` — including mixed-case spellings such as `GCS`), `nfs` (NFS mount, requires `server` and `source`), `cloudrun-volume` (Cloud Run managed volume, requires `volume_name`), `gke-shared-volume` (GKE-provided shared volume such as a Filestore CSI PVC, requires `volume_name`) or [`image`](/scion/hosted/ha/kubernetes/#image-volumes) (experimental OCI volume, requires `source`, defaults to `read_only: true` and rejects `false`). Non-Kubernetes runtimes refuse `type: image` (`unsupported_volume_type`). On bind runtimes (`docker`, `podman`, `container` / `apple-container`), `cloudrun-volume` and `gke-shared-volume` are refused at configuration and launch time (`unsupported_volume_type`) instead of falling back to host bind mounts. |
| `harness_overrides` | map | Per-harness-config overrides. Keys match `harness_configs` names. |
| `secrets` | list | Required secrets for agents created under this profile. |
| `resources` | object | Resource requests and limits for agents created under this profile. See [Resource Specification](#resource-specification-resources). |
| `shared_dir_storage_class` | string | (Kubernetes) StorageClass for shared-dir PVCs created under this profile. Wins over the runtime entry's value; an agent's inline config `kubernetes.shared_dir_storage_class` wins over this (a template's value is ignored). |
| `shared_dir_size` | string | (Kubernetes) Size for each shared-dir PVC created under this profile. Same precedence as `shared_dir_storage_class`. |
| `safe_to_evict` | bool | (Kubernetes) Safe-to-evict setting for agent pods created under this profile. Wins over the runtime entry's value; an agent's inline config `kubernetes.safeToEvict` wins over this (a template's value is ignored). |
| `clone_depth` | string or int | Git clone depth for clone-per-agent workspaces of agents under this profile: `full` for a full (non-shallow) clone, or an integer N from 1 to 999999999 for a clone of depth N. A template or agent `clone_depth` wins over this. Unset (absent, null or empty) keeps the default shallow (depth 1) clone. Applies only when the workspace is cloned (a new agent, or a recreated workspace). |
| `sparse_paths` | list of strings | Cone-mode sparse-checkout directory paths for `clone-per-agent` workspaces of agents under this profile (repository-relative directory paths). A template or agent `sparse_paths` wins over this. Unset (absent, null or empty) checks out the full working tree. Applies only when the workspace is cloned. Sparse-checkout is a working-tree/performance/scope-focus feature, not an access-control boundary for agents with git remote access. |
| `kubernetes_service_account_mappings` | map | (Kubernetes) Per-profile override of the runtime entry's `kubernetes_service_account_mappings`: for each service account email listed here, this ServiceAccount name wins over the runtime entry's. Other emails fall through to the runtime entry. Read from global settings only. |
| `kubernetes_block_service_account` | string | (Kubernetes) Per-profile override of the runtime entry's `kubernetes_block_service_account`. Read from global settings only. |
| `node_selector` | map | (Kubernetes) Operator-owned `nodeSelector` (`map[string]string`) layered over the runtime entry's `node_selector` per key (a profile may repeat `scion.dev/pool` with the same value or omit it, but cannot change it). Set at the profile level, not under `resources`. See [Runtime Broker instance placement](/scion/reference/server-config/#runtime-broker-instance-placement). |
| `tolerations` | list | (Kubernetes) Operator-owned pod tolerations merged with the runtime entry's `tolerations` by exact tuple (`key`, `operator` with empty normalized to `Equal`, `value`, `effect`). Set at the profile level, not under `resources`. |
| `runtime_class_name` | string | (Kubernetes) Operator-owned `runtimeClassName` (DNS-1123 subdomain) that wins over the runtime entry's `runtime_class_name` when non-empty. Set at the profile level, not under `resources`. |

A profile cannot choose where its agents' storage lives: the removed `shared_dir_storage_backend`, `shared_dir_storage_backends`, `home_storage_backend` and `home_storage_leaf` keys are rejected by validation, reported as `storage_overrides` at startup, and refused at agent start with `422 storage_migration_required` (see the note under the runtime entry table above). Use `volumes` for a node-local directory.

**Shared-dir PVC class and size (Kubernetes).** Each key is resolved separately, and the first source that sets it wins: the agent's inline config `kubernetes:` block (a template's is ignored), then the profile, then the profile's runtime entry, then the built-in default (the cluster's default class and `10Gi`). On GKE Autopilot, set an RWX class such as `standard-rwx`. See [Shared Directory PVCs](/scion/hosted/ha/kubernetes/#shared-directory-pvcs).

**Safe-to-evict (Kubernetes).** The first source that sets `safe_to_evict` wins: the agent's inline config `kubernetes.safeToEvict` (a template's is ignored), then the agent's profile (`--profile`, or the profile the agent was created with, falling back to the active profile), then that profile's runtime entry. An explicit `true` at a higher level turns the annotation off even when a lower level sets `false`. On GKE Autopilot the annotation makes the pod an extended run time pod, which has its own limits and cost. See [Safe-to-Evict](/scion/hosted/ha/kubernetes/#safe-to-evict).

**Clone depth.** The first source that sets `clone_depth` wins: the agent's or template's `clone_depth`, then the agent's profile (`--profile`, or the profile the agent was created with, falling back to the active profile). When neither sets it, a clone-per-agent workspace is a shallow clone of depth 1. `full` clones the whole history, so `git rev-parse --is-shallow-repository` prints `false` and rebase, merge-base, `git log` and blame work without `git fetch --unshallow`. `0`, values above 999999999 and other values are rejected; use `full` for a full clone. The setting applies only when the broker clones the repository per agent (clone-per-agent); on the Kubernetes runtime it reaches both the NFS provisioning init container and the in-container clone, and on the Cloud Run (`cloudrun`) runtime it reaches the in-container clone. It takes effect only when the workspace is cloned: a new agent, or an agent whose workspace is recreated. Restarting an agent whose workspace is already a shallow clone keeps it shallow; to deepen it in place, run `git fetch --unshallow` in the workspace. For example:

```yaml
profiles:
  gke:
    runtime: gke-autopilot
    clone_depth: full
    sparse_paths:
      - services/api
      - pkg/shared
```

**Sparse paths.** The first source that sets a non-empty `sparse_paths` list wins: the agent's or template's `sparse_paths`, then the agent's profile (or flat Runtime Broker instance `agent_defaults.sparse_paths`). When non-empty in `clone-per-agent` mode, the container fetches with `--filter=blob:none` and runs `git sparse-checkout set --cone -- <paths...>` before checking out the agent's branch (`scion/<agent-name>`), so only root files and the listed directory subtrees are materialized while commits and pushes work unchanged. Sparse-checkout is a working-tree, performance, and scope-focus feature, not an access-control boundary for agents with git remote access.

**Agent timezone.** Profiles do not set the `TZ` of a Hub-dispatched agent: a `TZ` in a profile's `harness_overrides` env is not used (profiles have no `env` key). The Hub-level default is `agent_defaults.default_timezone` (in `settings.yaml`, the top-level `default_timezone` key). For the full order and pins, see [Times and Timezones](/scion/reference/times-and-timezones/#agent-tz-hub-dispatched-agents).

#### Removed: profile `timezone`

The profile `timezone` field was removed. A request to `PUT /api/v1/admin/server-config` that still sends `profiles.<name>.timezone`, even as an empty string, is rejected with `422`. At startup, a Hub with operational settings runs a one-time retirement step that strips stored `profiles.<name>.timezone` keys from its `profiles` settings; if exactly one valid IANA zone was set and no Hub default existed, it copies that zone into the Hub default timezone. On Postgres (or when `agent_defaults` is already admin-managed), it writes `agent_defaults.default_timezone` in the database and marks `agent_defaults` as admin-managed, so `settings.yaml` no longer seeds it on that Hub. On SQLite while `settings.yaml` owns `agent_defaults`, it writes top-level `default_timezone` into `settings.yaml` in place (preserving comments), logs the edit, and keeps `agent_defaults` seeded so `settings.yaml` retains ownership; any `profiles.<name>.timezone` keys in `settings.yaml` itself are not removed and are logged as ignored. When operational settings are unavailable (file-only mode), `settings.yaml` is not rewritten; the Hub logs each leftover key and the `default_timezone: <zone>` line to add when one zone would have been copied.

## Volume Source Restrictions

A Runtime Broker refuses any agent mount whose host source reaches the Runtime Broker host's own control files or a host container-engine socket. This applies to every `volumes:` entry, whatever sets it (settings, harness configs, templates, Runtime Broker instance `agent_defaults`, or a create or start request from the Hub). It applies equally to read-only and read-write mounts. It also applies to shared directories, workspaces, agent homes and harness auth files.

The protected paths are, in the Scion global directory (`~/.scion`):

| Class | Paths |
| :--- | :--- |
| Credentials | `broker-credentials.json`, `hub-credentials/`, `dev-token`, `hub-profiles/`, `transport-token`, `scion-token` |
| Local settings | `settings.yaml`, `settings.yml`, `settings.json`, `.settings.lock`, `server.yaml` |
| Host identity and state | `runtime-brokers/`, `runtime-broker-state/`, `runtime-state/` (docker-sandbox records), `broker-workspaces/`, `hub-workspaces/`, `workspace-config-records/`, `server.pid`, `.scion` (the global project marker) |
| Host plugins | `plugins/` |
| Hub state | `hub-id`, and `hub.db` with its `-wal`, `-shm` and `-journal` files |

The Runtime Broker's configured state directory (`server.broker.state_dir`) and a co-located Hub's SQLite database file are protected wherever they are configured.

Container-engine sockets on the host are also protected (class `container-engine socket`):

- Standard rootful Docker and Podman sockets: `/var/run/docker.sock`, `/run/docker.sock`, `/run/podman/podman.sock`, `/var/run/podman/podman.sock`
- Rootless Docker and Podman sockets under `$XDG_RUNTIME_DIR` and `/run/user/<uid>` (`docker.sock`, `podman/podman.sock`)
- `~/.docker/run/docker.sock` (as a result, mounting `~/.docker` as a whole is refused, while mounting `~/.docker/config.json` directly as a file remains allowed)
- Any local `unix://` socket path configured in `DOCKER_HOST` or `CONTAINER_HOST`

Because parent directories of protected paths are refused, mounting `/run`, `/var/run`, `/run/podman`, `$XDG_RUNTIME_DIR`, or `~/.docker` is also refused. Non-existent socket paths and symlinks pointing to a socket are refused as well.

A mount source is refused when:

- it equals one of these paths, contains one, or lies inside a protected directory;
- it is the Scion global directory itself, or contains it (for example `~` or `/`);
- it lies inside the Scion global directory but outside the agent-data subtrees below. For `volumes:` and shared directories, only these are allowed:
  - `~/.scion/workspace/...`
  - `~/.scion/projects/<project>/workspace/...`
  - `~/.scion/projects/<project>/worktrees/<name>/...`
  - `~/.scion/projects/<project>/.scion/agents/<agent>/workspace/...`
  - `~/.scion/project-configs/<dir>/.scion/agents/<agent>/workspace/...`
  - `~/.scion/project-configs/<dir>/shared-dirs/<name>/...`

  Harness auth files and `SCION_DEV_BINARIES` may not come from the Scion global directory at all.
- it cannot be resolved: a relative path (other than a named volume), a dangling symbolic link, or a path the Runtime Broker cannot read.

Symbolic links are resolved on both sides before the comparison, and the resolved path is what gets mounted. The error a requester sees has the code `control_path_mount`. It names the source as configured and the class of path it reaches, never the resolved host path. The Runtime Broker log adds the resolved paths.

The check runs at each of these points:

1. **Runtime Broker start.** The Runtime Broker does not start when its worktree base or its NFS mount root (`nfs.mount_root` of the workspace storage settings) equals or contains a protected path. A Runtime Broker host does not start when an instance's `agent_defaults` or harness override volumes reach one.
2. **Agent create and start.** A Hub request whose volumes reach a protected path is refused with `400`, before anything is saved. The agent's merged volumes are checked again before its configuration is written.
3. **Container creation.** Every bind is checked just before the container is created, and the Runtime Broker records the binds it requested on the container (the `scion.bind_sources` label). Right after creation, the binds the runtime reports must match that record exactly and are checked again. A refused or mismatching bind stops the container and fails the start.
4. **Running agents.** The Runtime Broker re-checks the binds of running agents on its default runtime and on every non-default Docker, Podman or Apple container runtime it has registered. At startup it registers the runtime profiles of Hub-managed projects, of shared-storage projects that have agents on this Runtime Broker, and of the project it was started from. It registers other projects' runtime profiles once it has used them since it started. It does this at startup, every 60 seconds, and sooner when the protected paths resolve somewhere else. An agent with a refused or mismatching bind is stopped and marked `error`. An agent whose mounts cannot be verified twice in a row is stopped too. A Docker or Podman agent created before this check existed has no bind record. It keeps running only if its container runtime is reached over a local unix socket and every bind source the runtime reports exists on the host and passes the check. Otherwise it is stopped and must be started again. That covers a remote daemon, whether selected with `DOCKER_HOST`, a Docker context, `CONTAINER_HOST` or a Podman connection, and a locality that cannot be determined. Apple container agents created before this check existed are always stopped once. If a protected path cannot be resolved at all (for example a dangling symbolic link at `~/.scion/settings.yaml`), nothing can be verified, so every running agent on the host is stopped until it is fixed.

**Limitations.**

- **Remote Docker daemon.** These checks protect a Runtime Broker whose container runtime runs on the same host. With a remote Docker daemon (`DOCKER_HOST` pointing at another machine), bind sources name paths on the daemon's host, which the Runtime Broker cannot verify. The operator must keep the Runtime Broker's control files off that host and out of every bind source.
- **Apple container runtime.** The re-checks after creation and for running agents read only the binds the Runtime Broker recorded on the container when it created it, not the runtime's own view of what it mounted.
- **Non-default runtimes of other projects after a restart.** Take an agent created before this check existed, on a non-default runtime (for example Podman on a Runtime Broker whose default is Docker), in a linked project the Runtime Broker has not used since it started. That agent is not re-checked until the Runtime Broker uses its project again. Every new agent is still checked when it is created.
- **Agents created before this check existed.** For these agents only, the re-check trusts the bind sources the runtime reports, since there is no record to compare them with. A Docker Desktop path of the form `/host_mnt/<host path>` is judged as `<host path>`. Locality is judged by the daemon endpoint alone. A local unix socket that forwards to a daemon on another host or filesystem (for example an SSH-forwarded socket) is therefore treated as local.
- **Runtime listing.** If the Runtime Broker cannot list a runtime's containers, it cannot tell which agents to check, so it stops none and tries again at the next check.
- **Hard links.** Directories are not walked. A hard link to a protected file, placed inside an allowed directory by a process on the host, is not detected. An agent cannot create such a link itself.

### Volumes in agent config on a hosted server

On a hosted server (one not running in workstation mode), volumes written by project members are restricted further. This covers:

- the `config` of an agent create request, the agent's stored inline config (sent again with each start), and config changes saved later through an agent update, including held edits;
- the `config.yaml` of a project-scope harness config stored in the Hub;
- a harness config bundled in a project-scope template stored in the Hub (`harness-configs/<name>/config.yaml`);
- on a Runtime Broker, a harness config in the project's own `harness-configs` directory, or one bundled in a template.

A refused volume gets `400` with the code `hosted_config_refused`:

| Volume `type` | On a hosted server |
| :--- | :--- |
| `local` or unset (a host file or directory) | Refused |
| `nfs` | Refused |
| `cloudrun-volume`, `gke-shared-volume` | Refused |
| [`image`](/scion/hosted/ha/kubernetes/#image-volumes) | Refused (operator-configured volumes only, even with the experiment enabled) |
| `gcs` (spelled exactly so, in lower case) | Allowed only for agents that run on Kubernetes |
| Any other type | Refused |

- **Where it is checked.** A hosted Hub checks agent create and update requests, and checks again before it sends each create, provision, start or restart to a Runtime Broker, whatever mode that Runtime Broker runs in. It checks a project-scope harness config whenever its files change (file writes and uploads, finalize, clone into project scope, and import or reimport, which is refused as a whole before anything is stored), and again at dispatch for the harness config the agent uses. A `config.yaml` too large for the Hub to read is refused, because it cannot be checked. Before a dispatch, and when an agent's config is updated, the Hub judges a `gcs` volume by the runtime type the target Runtime Broker reports for the agent's profile: it is refused unless that type is Kubernetes. When the Hub does not know the profile or its type, and when a harness config is stored, it leaves the `gcs` decision in agent config to the Runtime Broker. A hosted Runtime Broker checks the config and inline config of each create and start request before anything is saved. It also checks a project-level or template-bundled harness config when it provisions and when it starts an agent. It does not check a harness config the Hub sends with the dispatch, because the Hub checks it. So at dispatch the Hub refuses a `gcs` volume in a project-scope Hub harness config unless the runtime type is known to be Kubernetes: when the Hub cannot determine the agent's runtime type (the profile is not reported, has no type, or the Runtime Broker reports several profiles and none is named), the dispatch is refused.
- **Harness configs bundled in Hub templates.** A hosted Hub checks every bundled `harness-configs/<name>/config.yaml` of a project-scope or user-scope template (any member can write templates in their own user scope) whenever the template's files change (file writes and uploads, finalize, clone, and import or reimport, which is refused as a whole before anything is stored), and again before each dispatch of an agent that uses the template. A file path that a Runtime Broker's filesystem could read under another name is refused: the path's top-level name, and under `harness-configs/` the harness config's name and the names in its top directory, must be plain ASCII, must not end with a dot or a space, must not contain `~`, and must spell `harness-configs` and `config.yaml` in lower case. Global templates are not checked by the Hub.
- **Agents and harness configs created earlier.** An agent whose stored config, or whose project harness config, already holds a refused volume is refused at its next start or restart, with the same error. A running agent keeps its mounts until it stops. Remove the volume from the agent's config or the harness config's `config.yaml`, or create the agent again without it.
- **Operator-configured volumes.** Volumes configured by the server operator are not affected: Runtime Broker instance `agent_defaults`, `harness_configs` in global settings, global harness-config directories and the Hub's global harness configs. A harness config bundled in a template is checked even when the template is global; move such volumes into one of the operator places above. To give agents a host directory on a hosted server, use a project shared directory, or ask the operator to configure the volume in one of those places.
- **Workstation mode.** The hosted restrictions do not apply. Runtime requirements, experiments, control-path rules and agent policy still apply.

The error names the volume by its target and says where it came from (for example `agent config` or `harness config "name"`). It never includes the volume's source, server or bucket.

### Environment and Hub settings in agent config on a hosted server

On a hosted server, the same member-written config is also checked for environment variables and for a `hub` block. It is checked in the same places and at the same times as volumes (see above), with the same `400 hosted_config_refused` error:

- **Host environment references.** An `env` name or value that the Runtime Broker would expand against its own environment (`$NAME`, `${NAME}`) is refused. Use a literal value, or store the value as a secret.
- **Empty values.** An `env` entry with an empty value is refused, because an empty value takes the variable of the same name from the Runtime Broker's environment. The reserved names listed below that may be set may also be left empty.
- **Reserved names.** An `env` name starting with `SCION_` or `GCE_METADATA_` is refused: these names are reserved for Scion's own variables. A few names may still be set, each only where it is needed: `SCION_AUTO_EXPOSE_PORTS`, `SCION_AUTO_EXPOSE_MODE`, `SCION_AUTO_EXPOSE_PORTS_LIST` and `SCION_AUTO_EXPOSE_INTERVAL` (port auto-expose) in agent config at create, in agent config updates and in harness configs; `SCION_LOG_LEVEL` and `SCION_TELEMETRY_ENABLED` (set by the CLI's `--agent-log-level`, `--enable-telemetry` and `--disable-telemetry`) in agent config at create only; and `SCION_LIVENESS_HARNESS_ROOT_DEPTH` (set by the bundled Codex harness config) and `SCION_AGENT_NAME` (set in `env_template` by bundled harness configs) in harness configs only. Any other reserved name is refused, including ones added in later releases.
- **Hub endpoint.** A `hub` block with an endpoint in agent config is refused. The server sets the agent's Hub connection.

Harness configs are checked for `env`, and for reserved names in `env_template` (its values are filled from the agent's own fields, never from the Runtime Broker's environment); they have no `hub` block. On a Runtime Broker, the `env` list in the `config` of a create request is not checked: its values are used as written, never expanded or taken from the Runtime Broker's environment, and the Runtime Broker drops the reserved names it reads from it: the in-container clone URL and depth, the git token remote, `SCION_AUTH_TOKEN` and the Cloud Run native identity marker. A template's `env` is not checked: its values are used literally, without expansion or passthrough, and its `SCION_*` names and `hub` block are already ignored. Env from operator sources (profiles, settings `harness_configs`, global harness-config directories, the Hub's global harness configs and environment variables and secrets the Hub resolves) is not affected. In workstation mode, nothing changes.

The error names the env variable (or `hub "endpoint"`) and where it came from. It never includes the value.

## Agent Policy (`agent_policy`)

The agent policy is the operator's limit on what any agent on this Runtime Broker host may run with. It is enforced on the agent's final, fully resolved configuration, immediately before the container is created, on every runtime (and image prefixes are also checked before the image is pulled). Whatever set a value (settings, profiles, flat instance `agent_defaults`, harness configs, templates, the agent's stored config, inline config such as `scion create --config`, or a Hub request) makes no difference, so requesters, project members, project owners, harness configs, and templates cannot bypass it.

The policy is read only from the **global** settings file (`~/.scion/settings.yaml` of the user running the Runtime Broker). A project's `settings.yaml`, the Hub settings overlay, and `SCION_*` environment variables never set or loosen it. It is reloaded on every agent start, so changes apply to the next start without a restart. Absent or empty means no policy.

```yaml
schema_version: "1"
agent_policy:
  # The final image must start with one of these (compared fully qualified:
  # "postgres" is docker.io/library/postgres). A prefix ending in "/" matches
  # anything under it; any other prefix matches only at a reference boundary,
  # so registry.example.com/agents/claude does not match .../claude-evil.
  allowed_image_prefixes:
    - registry.example.com/agents/
  max_resources:
    cpu: "8"
    memory: 8Gi
```

| Field | Effect |
| :--- | :--- |
| `allowed_image_prefixes` | When this list is non-empty, Scion checks the agent image and the `source` of every `type: image` volume after the [registry rewrite](/scion/reference/settings-precedence/#image-registry-order) and before pulling. It refuses the launch if any reference fails to match an allowed prefix. Scion expands short names as Docker does (`docker.io/library/...` or `docker.io/<org>/...`) and uses the same fully qualified references for the check, the container and its mounts. **Podman local images:** because short names are normalized to `docker.io`, list locally built Podman images with their `localhost/` prefix (for example `localhost/scion-agent` or `localhost/`), not as `scion-agent`. |
| `max_resources.cpu`, `max_resources.memory` | Every CPU or memory request and limit, in both `resources` and `kubernetes.resources`, above the maximum is refused, and so is a limit that any runtime would read as zero (Docker treats `0` as unlimited) or a negative value. Each value is compared at its largest reading by any runtime's parser (`512m` memory is 512 MB to Docker and 0.512 bytes to Kubernetes, so it is judged at 512 MB). Values in `max_resources` itself must be unambiguous Kubernetes quantities (for example `"8"`, `"500m"`, `"8Gi"`). On runtimes where omitting a limit means unlimited or where only limits are read (`docker`, `podman`, `kubernetes`, `substrate`), the policy fills a missing limit with the maximum; on Docker, Podman, and Substrate, `kubernetes.resources` is still validated against the maximum but never suppresses filling `resources.limits`, and on Kubernetes filling a missing limit also fills a missing request with the default request (`250m` CPU, `512Mi` memory, capped at the maximum) so Kubernetes does not default the request to the limit. **Cloud Run (`cloudrun`) and Apple container (`container`):** missing limits are **not** filled with `max_resources` because those runtimes fall back from limit to request (leaving missing limits unset avoids silently upsizing request-only agents and preserves Cloud Run CPU/memory band compatibility). When **both** limit and request are unset for a capped resource, the policy checks the runtime's default against `max_resources` and refuses the start fail-closed if the default exceeds the ceiling (Cloud Run defaults: `2` vCPU / `2Gi` memory; Apple container: `2G` memory, and unset CPU is refused whenever `max_resources.cpu` is set because the CLI default is host-controlled) — set explicit resources within the ceiling in that case. Any other runtime with unset capped resources is also refused fail-closed. |

**Fail-closed loading:** an unknown key under `agent_policy`, an invalid policy value, or a global settings file that mentions `agent_policy` but cannot be loaded refuses every agent start until the operator fixes the global settings file. Refusals return `agent_policy_refused` (HTTP `400` on synchronous broker start paths, or launch code `agent_policy_refused` on async launches) with a bounded message naming only the refused field and policy setting — never allowlist entries or broker host paths.

## Telemetry Configuration (`telemetry`)

Controls agent telemetry collection, forwarding, privacy filtering, and debug output. Telemetry settings can be defined at global or project scope and are merged across the hierarchy (last write wins). A template's `telemetry` block is ignored; the Hub telemetry configuration and project telemetry policy also apply, and an agent's own config can only turn telemetry on or off. See the [telemetry ladder](/scion/reference/settings-precedence/#the-telemetry-ladder).

See the [Metrics & OpenTelemetry guide](/scion/hosted/single-node/metrics/) for operational details.

### Basic Example

For Google Cloud (Cloud Monitoring, Cloud Trace, and Cloud Logging), set `provider: gcp` and `gcp_project_id` so `sciontool` uses the GCP-native SDKs. Do not point `endpoint` at `monitoring.googleapis.com:443` — that host does not accept OTLP and fails with `Unimplemented`.

```yaml
telemetry:
  enabled: true
  cloud:
    enabled: true
    provider: gcp
    gcp_project_id: "my-gcp-project"
  filter:
    events:
      exclude:
        - "agent.user.prompt"
```

For a generic OTLP collector (such as a local host OpenTelemetry Collector), omit `provider: gcp` and set `endpoint` and `protocol`:

```yaml
telemetry:
  enabled: true
  cloud:
    enabled: true
    endpoint: "host.docker.internal:4317"
    protocol: grpc
    tls:
      enabled: false
  filter:
    events:
      exclude:
        - "agent.user.prompt"
```

### Cloud Forwarding (`telemetry.cloud`)

Settings for forwarding telemetry to Google Cloud or a generic OTLP backend.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `enabled` | bool | `true` | Enable cloud forwarding. |
| `provider` | string | — | Cloud provider name. Set `gcp` to export via GCP-native SDKs (Cloud Monitoring, Cloud Trace, Cloud Logging); leave unset for generic OTLP export. |
| `gcp_project_id` | string | — | GCP project ID for GCP-native export and the Hub metrics dashboard. |
| `endpoint` | string | — | Generic OTLP gRPC collector address (for example `host.docker.internal:4317`). Ignored when `provider` is `gcp`. |
| `protocol` | string | `grpc` | Transport protocol for generic OTLP export (`grpc` or `http`). |
| `cloud_logging` | bool | `false` | Send the Scion server's (Hub's) own logs directly to Google Cloud Logging. Read once at server startup; `SCION_CLOUD_LOGGING`, when set (even to `false`), takes precedence over the file. Agents do not use it: the value is carried into the agent's resolved telemetry config (`telemetry.cloud.cloud_logging`) but is not passed to the agent as an environment variable. On a database-backed Hub it cannot be changed through `PUT /api/v1/admin/server-config` (`422 startup_only_key_rejected`). |
| `headers` | map | — | Additional headers for OTLP export (e.g., `Authorization`). |
| `tls.enabled` | bool | `true` | Enable TLS for the connection. |
| `tls.insecure_skip_verify` | bool | `false` | Skip TLS certificate verification (development only). |
| `batch.max_size` | int | `512` | Maximum spans per batch export. |
| `batch.timeout` | string | `5s` | Maximum wait time before flushing a partial batch. |
| `logs.endpoint` | string | — | Log-only OTLP destination for the agent's logs, for example `http://loki:3100/otlp`. When set, the agent's logs go here instead of to the destination above, which keeps the traces and metrics. See [Sending Agent Logs](/scion/hosted/single-node/observability/#sending-agent-logs). |
| `logs.protocol` | string | `grpc` | Transport for `logs.endpoint`: `grpc` (a `host:port` address) or `http` (OTLP/HTTP; `/v1/logs` is appended to the URL path). |
| `logs.headers` | map | — | Headers for `logs.endpoint`, for example `X-Scope-OrgID` for a multi-tenant receiver. The `headers` above are not sent to it. |
| `logs.insecure` | bool | `false` | Plaintext to a `host:port` `logs.endpoint`; `http://` and `https://` URLs follow their scheme. |

### Hub Reporting (`telemetry.hub`)

Settings for reporting telemetry summaries to the Scion Hub.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `enabled` | bool | `true` | Enable Hub telemetry reporting. Auto-enabled in hosted mode. |
| `report_interval` | string | `30s` | Interval between Hub reports. |

### Local Debug Output (`telemetry.local`)

Settings for local debug telemetry output. These keys are accepted so existing settings files still load, but no component reads them today, so they have no effect.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `enabled` | bool | `false` | Accepted but ignored. |
| `file` | string | — | Accepted but ignored. |
| `console` | bool | `false` | Accepted but ignored. |

### Filtering (`telemetry.filter`)

Controls event filtering, attribute redaction, and sampling.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `enabled` | bool | `true` | Enable event filtering. |
| `respect_debug_mode` | bool | `true` | Accepted but ignored: no component reads this key today. |
| `events.include` | list | `[]` | Event types to include (empty = all). |
| `events.exclude` | list | `["agent.user.prompt"]` | Event types to exclude. |
| `attributes.redact` | list | See below | Attribute names to replace with `[REDACTED]`. |
| `attributes.hash` | list | `["session_id"]` | Attribute names to SHA256 hash. |
| `sampling.default` | float | `1.0` | Default sampling rate (0.0–1.0). |
| `sampling.rates` | map | `{}` | Per-event-type sampling rate overrides. |

Default redacted attributes: `prompt`, `user.email`, `tool_output`, `tool_input`.

### Usage Ledger Retention (`telemetry.retention`)

Hub-only bounded retention settings for the Track 1 usage ledger (`tokenomics.usage_ledger`). These keys are consumed only by the Hub's single-leader retention sweeper and usage read APIs; they are not forwarded to brokers or agent containers.

Every `*_days` field accepts an explicit `0` to opt into unlimited retention (no automatic deletion for that table). Non-zero values below each table's minimum are rejected on validation.

| Key | Type | Default | Minimum (`0` = unlimited) | Description |
| :--- | :--- | :--- | :--- | :--- |
| `usage_events_days` | int | `45` | `35` | Retention window in days for `usage_events`. |
| `hourly_rollups_days` | int | `14` | `1` | Retention window in days for `usage_rollups_hourly`. Also bounds the hourly granularity horizon on scoped usage read APIs. |
| `daily_rollups_days` | int | `365` | `90` | Retention window in days for `usage_rollups_daily`. Also derives `run_attribution` retention (`max(365, daily_rollups_days)`, or unlimited when `0`). |
| `scope_counters_days` | int | `90` | `65` | Retention window in days for `usage_scope_counters_daily` (always preserves the current and previous UTC calendar months). |
| `meter_health_days` | int | `30` | `1` | Retention window in days for closed or abandoned `meter_health` rows (never deletes the current run of a live agent). |
| `sweep_interval` | string | `"24h"` | `"1m"` | Minimum Go duration between completed retention passes across replicas. |
| `batch_size` | int | `5000` | `1` (max `50000`) | Maximum rows deleted per transaction batch. |

**Operational quota tables (`tokenomics.operational_quotas`):** The same single-leader retention sweeper also maintains the operational quota tables with fixed safety floors so open quota windows (including UTC weeks that cross calendar month boundaries) are never truncated:

- **`quota_usage_daily`:** Retains closed daily weighted usage rows for at least `max(usage_events_days, 35)` days (minimum **35 days**).
- **`quota_interventions`:** Sweeps terminal running-agent intervention rows (`succeeded`, `skipped`, `cancelled`, `failed`) after **35 days**; active/pending interventions are never swept.

```yaml
telemetry:
  retention:
    usage_events_days: 45
    hourly_rollups_days: 14
    daily_rollups_days: 365
    scope_counters_days: 90
    meter_health_days: 30
    sweep_interval: "24h"
    batch_size: 5000
```

### Resource Attributes (`telemetry.resource`)

Static key-value pairs added to all telemetry events. Useful for tagging deployments.

```yaml
telemetry:
  resource:
    service.name: "scion-agent"
    deployment.env: "staging"
```

## Server Configuration (`server`)

When running the `scion server` (Hub or Broker), configuration is read from the `server` section of `settings.yaml`.

See the [Server Configuration Reference](/scion/reference/server-config/) for details.

## Environment Variable Overrides

Settings can be overridden using environment variables with the `SCION_` prefix.

| Setting | Environment Variable |
| :--- | :--- |
| `active_profile` | `SCION_ACTIVE_PROFILE` |
| `default_template` | `SCION_DEFAULT_TEMPLATE` |
| `hub.project_id` | `SCION_HUB_PROJECT_ID` |
| `cli.autohelp` | `SCION_CLI_AUTOHELP` |
| `telemetry.enabled` | `SCION_TELEMETRY_ENABLED` |
| `telemetry.cloud.enabled` | `SCION_TELEMETRY_CLOUD_ENABLED` |
| `telemetry.cloud.cloud_logging` (server process only) | `SCION_CLOUD_LOGGING` |
| `telemetry.cloud.endpoint` | `SCION_OTEL_ENDPOINT` |
| `telemetry.cloud.protocol` | `SCION_OTEL_PROTOCOL` |
| `telemetry.cloud.tls.enabled` (inverted) | `SCION_OTEL_INSECURE` |
| `telemetry.cloud.tls.insecure_skip_verify` | `SCION_OTEL_SKIP_TLS_VERIFY` |
| `telemetry.cloud.tls.ca_file` | `SCION_OTEL_CA_FILE` |
| `telemetry.cloud.tls.cert_file` | `SCION_OTEL_CERT_FILE` |
| `telemetry.cloud.tls.key_file` | `SCION_OTEL_KEY_FILE` |
| `telemetry.cloud.logs.endpoint` | `SCION_OTEL_LOG_ENDPOINT` |
| `telemetry.cloud.logs.protocol` | `SCION_OTEL_LOG_PROTOCOL` |
| `telemetry.cloud.logs.headers` | `SCION_OTEL_LOG_HEADERS` |
| `telemetry.cloud.logs.insecure` | `SCION_OTEL_LOG_INSECURE` |
| `telemetry.hub.enabled` | `SCION_TELEMETRY_HUB_ENABLED` |

See [Local Governance](/scion/local/local-governance/) for more on variable substitution.
