---
title: Running Scion on Kubernetes
---

Scion supports running agents as Pods in a Kubernetes cluster. This enables remote execution, resource management, and scaling beyond a single machine.

## Prerequisites

- A running Kubernetes cluster (GKE, EKS, AKS, or self-managed).
- Kubeconfig file configured with access to the target cluster (or running within the cluster using In-Cluster Authentication).
- Scion agent images available to the cluster (pushed to a container registry accessible by the cluster).
- The [Runtime Broker permissions](#runtime-broker-permissions) for pod creation, execution, and secret management, granted to the identity the Runtime Broker runs as.

:::note
Scion utilizes the native Kubernetes Go client API for operations like `exec` and `attach`. The `kubectl` binary is **not** required on the host machine.
:::

Use `scion doctor` to verify prerequisites before starting agents.

## Configuration

Configure the Kubernetes runtime in your global `~/.scion/settings.yaml`:

```yaml
runtimes:
  k8s:
    type: kubernetes
    context: my-cluster-context    # kubectl context (optional, defaults to current)
    namespace: scion-agents        # target namespace (default: "default")
    gke: false                     # enable GKE-specific features
    list_all_namespaces: false     # list agents across all namespaces
    # allowed_namespaces:          # operator-only opt-in extra namespaces for per-agent overrides (optional)
    #   - team-a
    #   - team-b
    priority_class_name: scion-agent-priority  # default PriorityClass for agent pods (optional)
    # node_selector:               # operator-owned pod nodeSelector (optional)
    #   scion.dev/pool: agents
    # tolerations:                 # operator-owned pod tolerations (optional)
    #   - key: scion.dev/pool
    #     operator: Equal
    #     value: agents
    #     effect: NoSchedule
    # runtime_class_name: gvisor   # operator-owned RuntimeClass (optional)
    # shared_dir_storage_class: standard-rwx  # RWX class for shared-dir PVCs (see below)
    # shared_dir_size: 10Gi                    # size per shared-dir PVC
    kubernetes_service_account_mappings:  # GCP identity mode "assign" — see below
      agent-worker@my-project.iam.gserviceaccount.com: agent-worker-ksa

profiles:
  default:
    runtime: k8s
    # node_selector, tolerations, and runtime_class_name can also be set per
    # profile (at the profile level, not under resources) to layer over the
    # runtime entry's placement.
    # kubernetes_service_account_mappings can also be set per profile, to
    # override the runtime-level mapping above for a given GSA email.
```

### Brokers with More Than One Runtime

A Runtime Broker can serve several runtimes through its profiles, for example a Docker default plus one or more Kubernetes profiles. Besides its default runtime, the broker tracks each distinct auxiliary runtime separately: Kubernetes runtimes are told apart by context and namespace, so two profiles that target different clusters or namespaces are never merged. Every per-agent path follows the runtime the agent was dispatched to, not the broker default: the Hub endpoint rewrite, extra hosts and the worktree check at dispatch, the runtime reported in the create response (and recorded by the Hub), and start and restart, which look the agent up on the default runtime and then on each auxiliary runtime. For example, an agent on a Kubernetes profile of a Docker-default broker gets the Kubernetes defaults, such as its GCP identity mode, rather than the Docker ones.

Operations on an existing agent (stop, restart, delete, exec, logs, messages, keys, reset-auth, and similar) also go to the agent's recorded runtime: the Hub sends the runtime type the agent was recorded with, and the Runtime Broker looks for the agent only in runtimes of that type, or in whichever registered runtime lists it. If no runtime holds the agent and the recorded runtime type is not registered on the Runtime Broker (for example after a profile was removed), the Runtime Broker answers `503 runtime_unavailable` with `Retry-After` instead of falling back to its default runtime, so an operation can no longer report success while the agent keeps running elsewhere. A delete that hits this case fails with code `runtime_unavailable` and can be retried.

The Runtime Broker's heartbeat lists agents on each runtime with its own deadline. If one runtime is slow to list, the heartbeat still goes out, the Runtime Broker stays online, and only that runtime's agent states are left unchanged until a later listing succeeds.

### Agent-Level Kubernetes Configuration

Per-agent Kubernetes settings, in the `kubernetes:` block of an agent's inline config (`--config` or the create request). A template's `kubernetes:` block is ignored with a warning: Kubernetes settings are part of the agent's environment, which comes from settings and profiles.

```yaml
kubernetes:
  namespace: custom-namespace          # override runtime namespace (must match the
                                        # runtime default or be listed in
                                        # runtimes.<name>.allowed_namespaces)
  context: alternate-context           # override runtime context
  serviceAccountName: agent-sa         # Workload Identity / IRSA — see the
                                        # GCP Identity Mode "assign" section
                                        # below if this agent also uses GCP
                                        # identity mode "assign": a value set
                                        # here directly on the create/start
                                        # request is rejected if it names a
                                        # different KSA than the mapping.
  runtimeClassName: gvisor             # sandboxed runtime (gVisor, Kata, etc.)
  priorityClassName: scion-agent-priority  # overrides the runtime-level default, if any
  safeToEvict: false                   # ask the autoscaler not to evict the pod (see below)
  imagePullPolicy: IfNotPresent        # Always, IfNotPresent, or Never
  nodeSelector:
    pool: agents
    accelerator: gpu
  tolerations:
    - key: dedicated
      operator: Equal
      value: agents
      effect: NoSchedule
  resources:
    requests:
      nvidia.com/gpu: "1"
    limits:
      nvidia.com/gpu: "1"
```

Pod placement (`node_selector`, `tolerations`, and `runtime_class_name`) is owned by the operator rather than the agent—both on a flat Kubernetes Runtime Broker instance (`server.broker.instances[].runtime_target`) and on a regular Kubernetes Runtime Broker (`runtimes.<name>` and `profiles.<name>`, where `profiles.<name>` layers over `runtimes.<name>` and all Kubernetes runtime entries targeting the same cluster and namespace must agree). Even when the operator leaves placement unset, the empty policy is still operator-owned:

- An agent's `kubernetes.nodeSelector` may add keys the operator policy does not set, but cannot change the value of any key the operator sets (including `scion.dev/pool`).
- Each of an agent's `kubernetes.tolerations` must match one of the operator policy's tolerations (`key`, `operator` with empty treated as `Equal`, `value`, `effect`), and an empty-key `Exists` toleration on an agent is always refused while placement is enforced. When the operator policy sets no tolerations, any agent toleration is refused.
- An agent's `kubernetes.runtimeClassName` must be empty or equal to the operator policy's `runtime_class_name`.

Any mismatch is refused with HTTP `400 validation_error` before any pod, volume, or running workload is touched; running pods keep their current placement until their next start or restart. On a regular Kubernetes Runtime Broker, a restart that arrives without a project path (so project settings cannot be checked) is also refused before stopping the pod. Before upgrading, run [`scion doctor`](/scion/reference/cli/#scion-doctor) (`legacy-placement-preflight` on a regular Runtime Broker host, `flat-placement-preflight` on a flat instance host) and check `placement_preflight` on `GET /api/v1/admin/server-config`. See [Runtime Broker instance placement](/scion/reference/server-config/#runtime-broker-instance-placement) and [Legacy host placement check](/scion/reference/server-config/#legacy-host-placement-check).

### Shared Directory PVCs

Each project [shared directory](/scion/local/workspace/#5-project-shared-directories) gets its own `ReadWriteMany` PersistentVolumeClaim, created on first use and reused by later agents in the same project. Two keys control these claims:

| Key | Default | Description |
|---|---|---|
| `shared_dir_storage_class` | none (required to create a claim) | StorageClass for new shared-dir PVCs. It must support `ReadWriteMany`. |
| `shared_dir_size` | `10Gi` | Requested size for each new shared-dir PVC. |

You can set them in three places. Each key is resolved separately, and the first source that sets it wins:

1. The agent's `kubernetes:` block (a template's `kubernetes:` block is ignored with a warning).
2. The profile entry in `settings.yaml`.
3. The profile's runtime entry in `settings.yaml`.

If none of them sets `shared_dir_size`, `10Gi` is used. If none of them sets `shared_dir_storage_class`, Scion does not create shared-dir claims (see [Starts that need a new claim](#starts-that-need-a-new-claim)).

An empty value means "not set", so it does not override a lower source. Once a runtime entry or profile sets a class, an agent cannot reset it to the cluster default; name the class explicitly instead.

`shared_dir_size` must be a positive Kubernetes quantity such as `10Gi` or `1Ti`. Settings validation and the admin settings API reject other values, and an agent start fails with an error naming the key that holds the bad value. In the Web Dashboard under **Admin → Server Config → Runtimes & Profiles**, **Shared dir storage class** (`shared_dir_storage_class`) and **Shared dir size** (`shared_dir_size`) are editable on `kubernetes` entries under `runtimes` and on entries under `profiles` whose runtime is not `docker`, `podman`, `container`, or `cloudrun`, with inline validation ("shared_dir_size must be a positive Kubernetes quantity, such as 10Gi or 1Ti.") that blocks **Save & Reload** until corrected.

The settings values are read every time an agent starts. They apply only on the Kubernetes runtime.

On GKE Autopilot the default class (`standard-rwo`) cannot provision `ReadWriteMany` volumes, so set an RWX class such as `standard-rwx` (Filestore CSI) on the runtime or the profile:

```yaml
runtimes:
  gke-autopilot:
    type: kubernetes
    context: my-autopilot-cluster
    namespace: scion-agents
    shared_dir_storage_class: standard-rwx
    shared_dir_size: 1Ti

profiles:
  gke:
    runtime: gke-autopilot
    # Optional per-profile override; wins over the runtime entry.
    # shared_dir_storage_class: premium-rwx
```

An agent can still override this for itself:

```yaml
kubernetes:
  shared_dir_storage_class: standard-rwx
  shared_dir_size: 10Gi
```

#### Starts that need a new claim

When a shared directory's claim does not exist yet and no `shared_dir_storage_class` is set, the agent start fails before its pod is created (returning HTTP `422`), and no claim is created. On Kubernetes without NFS project storage or `shared_dir_storage_class`, the Hub automatically switches `project_defaults.default_scratchpad` off for new projects unless you set it explicitly (for example via `scion hub project-defaults set default_scratchpad true`). The cluster's default class usually cannot provide `ReadWriteMany` volumes, so such a claim would stay `Pending`, and the agent pod with it. The error names the shared directory and the claim, and the fixes:

- configure [`server.project_storage`](/scion/reference/server-config/#project-storage-serverproject_storage) with `backend: nfs` (one share for all projects; recommended), or
- set `shared_dir_storage_class` to a `ReadWriteMany` class, in any of the places listed above.

This applies only when a claim must be created. Existing claims, including claims you made by hand, are reused as they are, with no class needed.

#### Claims of another project

A shared-dir claim is named `scion-shared-<project>-<dir>`, so two projects with the same name can collide in one namespace. If an existing claim's `scion.project_id` label names a different project, the start fails with an error naming both projects, and the claim is left unchanged. Delete or rename that claim if the other project no longer uses it. A claim without a `scion.project_id` label (for example one you made by hand) is reused, and Scion logs a warning.

#### Upgrading

Earlier versions created shared-dir claims in the cluster's default class when no class was set. If your cluster's default class already supports `ReadWriteMany`, starts that need a new claim now fail until you set `shared_dir_storage_class` to that class, or configure `server.project_storage` backend `nfs`. Existing claims keep working unchanged.

:::note
Existing PVCs are reused as they are and never changed. A new class or size only applies to claims created after the change. To move an existing shared directory to a new class, delete its PVC (`scion-shared-…`, labelled `scion.shared-dir=<name>`) after copying out its data. When an agent reuses a claim whose class differs from the requested one, Scion logs a warning naming the claim and both classes.
:::

:::caution[Cost with many projects]
Each dynamically provisioned RWX PVC can be its own backing volume. On GKE, every `standard-rwx` claim is a separate Filestore instance, with that tier's minimum capacity. With many projects or shared directories this adds up quickly. For larger fleets, use the NFS backend instead: one pre-provisioned RWX export, mounted by every pod with a `subPath` per project and directory, and no per-directory PVCs. See [`server.project_storage`](/scion/reference/server-config/#project-storage-serverproject_storage) (`backend: nfs`), which serves shared directories from the workspace export.
:::

### Claim Check Before the Pod

Before it creates an agent pod, the Kubernetes runtime checks every PersistentVolumeClaim the pod mounts: the shared-dir claims, the claim of the NFS share (`server.project_storage` `nfs.shares[0].pv_name`), and any other claim in the pod spec. The check only reads.

| Claim state | Result |
|---|---|
| Does not exist | The start fails at once. The error names the claim and, where known, the setting that names it. |
| `Bound` | The start continues. |
| Newest event is `ProvisioningFailed` | The start fails at once. The error quotes the event. A newer event after a `ProvisioningFailed` one means the provisioner is retrying, and the claim is treated as `Pending`. |
| A `WaitForFirstConsumer` event | The start continues: the claim is bound once the pod is scheduled. |
| Other (`Pending`, `Lost`) | The runtime re-reads the claim every 2 seconds, for up to 30 seconds in total across all the pod's claims. If it is still not bound, the runtime logs a warning and creates the pod anyway. |

The events need `list` on `events` in the agent namespace. Without them, the check uses the claim phase only and logs that once: a provisioning failure is then not detected early, and the first start that uses a new claim of a `WaitForFirstConsumer` class waits the full 30 seconds before its pod is created. Without `get` on `persistentvolumeclaims`, the check is skipped, and that is logged once too.

### Resource Configuration

Standard compute resources use the common `resources` field:

```yaml
resources:
  requests:
    cpu: "500m"
    memory: "1Gi"
  limits:
    cpu: "2"
    memory: "4Gi"
  disk: "20Gi"    # maps to ephemeral-storage (both requests and limits)
```

Fields merge one by one across tiers. Scion then adds a default **request** for `cpu` (`250m`), `memory` (`512Mi`) and `ephemeral-storage` (`10Gi`), but only for a resource that has neither a request nor a limit set, in `resources` or in `kubernetes.resources`. If a resource has a limit but no request, Kubernetes sets the request equal to the limit. The defaults are requests only: Scion never adds a default memory or ephemeral-storage limit. A memory limit applies only when you set `limits.memory`, and an ephemeral-storage limit only when you set `disk` (or the same key in `kubernetes.resources.limits`).

The CPU limit comes from your settings, or from the built-in `limits.cpu: "2"` when nothing sets one, unless `runtime.enforce_resource_defaults` is `false`. With the built-in limit and no CPU request, a pod requests 2 CPU. With the flag set to `false` and no resources set, a pod gets only the three default requests and no limits. If you set a CPU request above `2` but no CPU limit, the built-in limit is raised to match, so the pod is not rejected for a request above its limit: a larger `requests.cpu` raises `limits.cpu` (on every runtime), and a larger `kubernetes.resources.requests.cpu` sets `kubernetes.resources.limits.cpu` when that is unset (Kubernetes only). A CPU limit you set yourself is never changed, so keep it at or above your CPU request.

To give every agent on a Kubernetes profile a fixed disk and memory budget, set them in the profile:

```yaml
profiles:
  k8s:
    runtime: k8s
    resources:
      requests:
        memory: "2Gi"
      limits:
        memory: "12Gi"
      disk: "40Gi"   # ephemeral-storage request and limit
```

:::note[What counts against ephemeral storage]
Where the agent's files live depends on the storage backends:

- `/workspace`: with the default local [`server.project_storage`](/scion/reference/server-config/#project-storage-serverproject_storage) backend it is an `emptyDir` volume, which counts against the pod's ephemeral storage. With the `nfs` backend it is on the NFS export and does not.
- `HOME`, including build caches under it (for example the Go module and build caches in `~/go/pkg/mod` and `~/.cache/go-build`): without NFS homes ([`server.project_storage.homes`](/scion/reference/server-config/#project-storage-serverproject_storage)) it is in the container's writable layer, which counts against ephemeral storage. With `homes: nfs` it is on the NFS export and does not.

With a `disk` limit set, a pod whose ephemeral storage use goes over that limit is evicted. Size `disk` for the repository, its dependencies, caches and build output, not just the source tree.
:::

Extended resources (GPUs, custom devices) use `kubernetes.resources`. Keys set there (including `memory` or `ephemeral-storage`) override the common `resources` field and the defaults.

#### Go runtime settings from limits

Inside a pod, `nproc` and `free` report the node, not the pod's limits. To keep Go programs sized to the pod, Scion sets two variables in the agent container's environment from the container's limits:

- `GOMAXPROCS`: the CPU limit rounded up to whole cores (at least `1`). For example, `limits.cpu: "1500m"` gives `2`.
- `GOMEMLIMIT`: 90% of the memory limit, rounded down to whole MiB. For example, `limits.memory: "8Gi"` gives `7372MiB`.

A variable is set only when its limit is set, either in `resources.limits` or in `kubernetes.resources.limits`. Requests alone set nothing, and neither does a limit that a namespace LimitRange adds when the pod is admitted.

`GOMEMLIMIT` is a soft limit that applies to each Go process separately. Every Go process in the container, for example each compile process under `go build`, gets the full value, so it does not cap the container's total memory and does not prevent OOM kills. It only makes the garbage collector work harder as a process gets close to the value.

Setting `GOMAXPROCS` turns off the Go 1.25+ default, which reads the cgroup CPU limit and follows changes to it (for example after an in-place pod resize). In return, images with older Go toolchains also get a value that matches the pod.

A value set in the agent's `env` (or any env source other than the template) always wins, and each variable is checked separately. A template's `env` is applied only when nothing else sets the variable, so it does not replace the derived value. A value set with `ENV` in the container image does not: pod env overrides image `ENV`, so the value derived from the limit replaces it. Set `GOMEMLIMIT: "off"` to turn the soft limit off, or any `GOMAXPROCS` value to replace the one derived from the CPU limit:

```yaml
env:
  GOMEMLIMIT: "off"
  GOMAXPROCS: "8"
```

### GKE Workload Identity

When running in Google Kubernetes Engine (GKE), Scion natively supports Workload Identity for secure access to GCP APIs (like Vertex AI or Cloud Storage) without passing long-lived service account keys.

1. Enable the `gke: true` flag in your runtime configuration.
2. Ensure your cluster is configured with Workload Identity.
3. Bind a Kubernetes Service Account to a Google Service Account.
4. Set the `serviceAccountName` in the agent's Kubernetes configuration to match the bound KSA.

This provides the agent container with an ambient identity, which the underlying harness (e.g., Gemini or Claude via Vertex) can automatically resolve using Application Default Credentials (ADC).

This is the out-of-band setup that GCP identity mode `passthrough` relies on. To have the Hub choose the GSA for each agent, use [GCP identity mode `assign`](#gcp-identity-mode-assign-workload-identity-mapping) instead.

:::tip[GOOGLE_CLOUD_PROJECT / GOOGLE_CLOUD_LOCATION]
Vertex AI auth also needs a project key (usually `GOOGLE_CLOUD_PROJECT`) and, for harnesses that require one, a region key — `GOOGLE_CLOUD_LOCATION` for most of those, though some (e.g. Claude, Gemini) also accept `CLOUD_ML_REGION` or `GOOGLE_CLOUD_REGION` (if several are set, `GOOGLE_CLOUD_LOCATION` wins, then `GOOGLE_CLOUD_REGION`). Rather than setting these per project, set them once at hub scope:

```bash
scion hub env set --scope hub --always GOOGLE_CLOUD_PROJECT=<project>
scion hub env set --scope hub --always GOOGLE_CLOUD_LOCATION=<region>
```

or declare them in broker `settings.yaml`, under `harness_configs.<name>.env` (or `profiles.<profile>.harness_overrides.<name>.env`), or in the harness-config directory's own `config.yaml` `env:` block. Any of these sources satisfies the broker's env preflight, so a Kubernetes Hub does not need a per-project step just for these two variables.
:::

:::note[Broker Workload Identity]
Runtime Brokers use the same Workload Identity mechanism for OIDC transport tokens when connecting to an IAP-protected Hub. The broker's GSA needs `roles/iap.httpsResourceAccessor` on the Hub backend service (or `roles/run.invoker` for Cloud Run invoker mode) — this is separate from the agent dispatch transport SA. See [Brokers behind IAP](/scion/hosted/ha/auth-proxy-iap/#brokers-behind-iap) for the full setup.
:::

### Stopping, Starting and Restarting Agents

Stopping an agent deletes its Pod. What survives depends on the workspace volume:

| Agent workspace volume | After `scion stop` and a later start or restart |
|---|---|
| `emptyDir` (the default local [`server.project_storage`](/scion/reference/server-config/#project-storage-serverproject_storage) backend, and today also `gke-shared-volume`; see the note below) | The workspace is discarded with the Pod. **Changes that were not committed and pushed are lost.** For a git-backed workspace, the new Pod clones the repository again from the agent's git clone settings and branch. |
| Persistent (`project_storage.backend: nfs`) | The workspace is kept on the volume and mounted again as it was. It is not cloned again. |

With an `emptyDir` workspace, push work you want to keep before stopping or restarting the agent, or use a persistent backend. The same distinction decides the phase an agent gets when its Pod is preempted or evicted; see [Preempted and evicted status](#preempted-and-evicted-status).

:::caution[`gke-shared-volume` is not mounted into agent pods]
With `project_storage.backend: gke-shared-volume` (or the deprecated `workspace_storage.backend: gke-shared-volume`), the Hub keeps project files on the shared volume, but the Kubernetes runtime does not mount that volume into agent pods yet. In every workspace mode the agent's workspace is an `emptyDir` and is lost when the Pod is deleted. The agent runtime logs a warning the first time an agent starts this way in each of its processes. Use `backend: nfs` for agent workspaces that persist. See [ptone/scion#1075](https://github.com/ptone/scion/issues/1075).
:::

A start or restart sends the agent's git clone settings, branch, workspace mode and template. If the broker no longer has the agent's own state (for example after the broker itself was replaced), it provisions the agent again; an agent created from a Hub template gets that template again rather than the default one.

### Pod Priority and Preemption

By default, agent pods have no `priorityClassName`, which puts them at priority 0 — the first choice when the scheduler needs to evict something to make room for a higher-priority pod (for example a `system-cluster-critical` pod like `kube-dns` being rescheduled during a node scale-down). On GKE Autopilot and Standard this is a real, observed failure mode: an agent pod can be preempted mid-run with no indication beyond a plain stop.

Set a priority class so agent pods are not the default eviction target compared to other ordinary (priority-0) workloads. Scion does not create the `PriorityClass` object itself — create one on the cluster first:

```yaml
apiVersion: scheduling.k8s.io/v1
kind: PriorityClass
metadata:
  name: scion-agent-priority
value: 1000           # above the default (0), below cluster-critical classes
preemptionPolicy: Never # don't let this class preempt other pods to schedule
globalDefault: false
description: "Priority class for Scion agent pods"
```

Then reference it by name, either as a runtime-level default or per agent (the per-agent value wins if both are set):

```yaml
runtimes:
  k8s:
    type: kubernetes
    priority_class_name: scion-agent-priority
```

```yaml
kubernetes:
  priorityClassName: scion-agent-priority
```

The name must be a valid DNS-1123 subdomain and must already exist on the cluster; an unset value (the default) leaves pods at priority 0, today's behaviour.

A user `PriorityClass` like the one above cannot protect agent pods against `system-cluster-critical` or `system-node-critical` pods (priority values around 2×10⁹) — those can still preempt a lower-priority agent pod regardless of this setting. It only changes the outcome among ordinary workloads, making a ready-to-preempt-anything priority-0 pod no longer the first choice. Avoiding the kube-dns case specifically is a matter of cluster capacity headroom (for example Autopilot's balloon pods, or keeping spare node capacity), not pod priority.

#### Preempted and evicted status

Scion also distinguishes a Kubernetes-initiated disruption from a plain stop or a crash. When the runtime observes a pod that was removed by the scheduler or the kubelet rather than exiting normally, the agent's exit reason reflects it instead of reading as a generic crash:

| Signal observed on the pod | Exit reason |
|---|---|
| Pod status reason `Evicted` (kubelet node-pressure eviction) | `evicted` |
| `DisruptionTarget` condition, reason `PreemptionByScheduler` | `preempted` |
| `DisruptionTarget` condition, reason `TerminationByKubelet` or `EvictionByEvictionAPI` | `evicted` |
| `DisruptionTarget` condition, any other reason (for example a taint-manager or pod-GC removal) | `evicted` |

This is reported as soon as either signal is observed: a pod still `Running` but already committed to termination (it has a `deletionTimestamp` and a live `DisruptionTarget` condition — most of what preemption and the Eviction API delete this way), or a pod that has actually reached a terminal state (`Failed`/`Succeeded`) while still carrying the signal. A `DisruptionTarget` condition with no `deletionTimestamp` yet is not reported — that pod is still finishing its grace period. Docker and other non-Kubernetes runtimes are unaffected.

When either signal is observed, the agent leaves `running` at once, and its status message reads `Agent pod was preempted` or `Agent pod was evicted`. The phase depends on whether a later `scion resume` can resume the work:

| Agent workspace volume | Phase |
|---|---|
| Persistent (NFS workspace storage, a PersistentVolumeClaim) | `stopped` — the work survives; resume the agent (`scion resume`) to continue |
| `emptyDir` (the default local workspace) | `error` — the workspace was lost with the pod |

The home backend does not change this: with a pod-local home the harness session is not kept across any Kubernetes restart. A `scion stop` that races a preemption stays `stopped`.

**Resume without a saved session or broker-local state.** When you resume or wake an agent whose home is pod-local (no `nfs` home backend), the broker starts the harness fresh without passing the harness resume flag and, for `task_flag` harnesses (non-`task_flag` harnesses such as Claude and Codex start promptless), delivers a wake notice stating that `$HOME` (and `/workspace`, when pod-local) was reset. If a harness is still launched with resume on a pod-local home and exits with an error status (1 to 127; a harness stopped by a signal does not count) within 30 seconds, the agent prints `scion: no resumable session; starting fresh` and retries fresh. With the `nfs` home backend the session survives, so the harness resumes normally and a failed resume is reported as an error rather than retried fresh.

When the Runtime Broker's local agent state directory is also gone on Kubernetes (for example after a broker pod restarts on ephemeral storage or another replica handles the resume):

- **`clone-per-agent` and `empty-per-agent`** re-provision broker state from the agent's Hub template and continue. With a mountable NFS workspace share, both modes preserve `/workspace` on NFS (the wake notice and start warning reflect that `/workspace` was preserved). Without NFS workspace storage, `clone-per-agent` performs a **fresh git clone** (unpushed local work in the previous workspace is not preserved) and `empty-per-agent` starts with a fresh empty `/workspace` (unpersisted workspace files are not preserved), emitting an explicit warning in the wake notice (for `task_flag` harnesses) and in the broker/Hub start warnings and logs. If the Hub template can no longer be hydrated (for example, it was deleted), resume fails clearly without starting a pod.
- **`shared` and `worktree-per-agent`** fail closed with `409 Conflict` when broker state is missing and no mountable NFS workspace share is configured, preventing an agent from silently resuming into a different tree or an ephemeral `emptyDir`. When a mountable NFS workspace share is configured, broker metadata re-provisions cleanly against the surviving NFS workspace or worktree.

If the pod disappears between polls before either signal is observed, the Runtime Broker reads the pod's Kubernetes Events and classifies a preemption or eviction recorded there the same way. Only when the Events show neither does the agent fall back to the missing-container reconcile: after `missing_agent_grace` it moves to `error` with exit reason `container_missing` (see [server configuration](/scion/reference/server-config/)). On a Runtime Broker, the Hub records the broker's sole runtime target as pending (`runtimeTargetPending`) when it accepts a create, start, or restart, and the missing-container reconcile checks the agent against that pending target whenever the heartbeat lists its sole runtime target completely, so an agent preempted immediately after start is covered before the first heartbeat confirms it.

#### Out-of-memory kills

A container that Kubernetes kills for exceeding its memory limit (termination reason `OOMKilled`) is reported as a crash, not a disruption: the agent moves to `error` with exit reason `oom_killed` and the status message `Agent container was killed for exceeding its memory limit`. A preemption or eviction signal on the same pod takes precedence. To give the agent more room, raise `limits.memory` (see [Resource Configuration](#resource-configuration) above).

### Safe-to-Evict

Cluster autoscalers remove underused nodes by evicting the pods on them. Agent pods are bare pods with no controller to recreate them, so an eviction ends the agent's run. To ask the autoscaler to leave agent pods alone, set `safe_to_evict: false`. Scion then adds this annotation to the pod:

```yaml
metadata:
  annotations:
    cluster-autoscaler.kubernetes.io/safe-to-evict: "false"
```

The setting is opt-in, and only `false` has an effect. Leaving it unset, or setting it to `true`, adds no annotation; that is the default behaviour.

You can set it on a runtime, on a profile, or on an agent:

```yaml
# settings.yaml — runtime default
runtimes:
  k8s:
    type: kubernetes
    safe_to_evict: false
```

```yaml
# settings.yaml — profile value, overrides the runtime
profiles:
  long-running:
    runtime: k8s
    safe_to_evict: false
```

```yaml
# agent scion-agent.yaml — overrides profile and runtime (ignored in a template)
kubernetes:
  safeToEvict: false
```

Scion uses the first value it finds, in this order:

1. The agent's `kubernetes.safeToEvict`
2. The agent's profile's `safe_to_evict`: the `--profile` flag, or the profile the agent was created with, falling back to the active profile
3. The `safe_to_evict` on that profile's runtime entry

An explicit `true` at a higher level wins over a `false` lower down. For example, `safeToEvict: true` on an agent turns the annotation off for that agent, even when the runtime sets `false`.

Other runtimes (Docker, Podman, Apple, Cloud Run) accept the setting and ignore it. `scion config validate` warns when it is set on a non-Kubernetes runtime, or on a profile that uses one, and Scion logs a warning at agent start when it is ignored.

#### GKE Autopilot

On GKE Autopilot, the annotation makes the pod an [extended run time pod](https://cloud.google.com/kubernetes-engine/docs/how-to/extended-duration-pods). GKE then doesn't evict the pod for scale-down or node auto-upgrades for up to seven days. After that, the node can be scaled down or upgraded as usual. Before you enable it, note these points from the GKE documentation:

- **Disruptions it doesn't prevent:** priority-based preemption, system Pod evictions, kubelet out-of-memory eviction, Compute Engine VM maintenance, node auto-repair, and anything an operator starts, such as a manual upgrade or a node drain. The [Pod Priority and Preemption](#pod-priority-and-preemption) settings above still matter.
- **Resources and cost:** extended run time pods have higher minimum resource requests than ordinary Autopilot pods. You're billed for the requests at standard rates, and GKE places each pod on its own node where it can.
- **Workloads it can't be combined with:** Spot Pods, custom compute classes, and inter-Pod affinity.
- **Limits:** at most 50 extended run time workloads with different CPU requests per cluster.
- **Image pull time:** the time spent pulling the image counts toward the run time.

Check the current GKE page before you rely on these values, because they can change.

#### GKE Standard and other clusters

With the open source cluster autoscaler, including GKE Standard, the annotation stops scale-down from evicting the pod for as long as it runs. The node the pod runs on isn't removed for being underused, which can keep idle nodes running. The annotation doesn't protect against node auto-upgrades, preemption, node failure, or a manual drain.

### PodDisruptionBudgets

Scion doesn't create PodDisruptionBudgets. Operators who want voluntary disruptions, such as node drains and GKE surge upgrades, to wait for agent pods can create one themselves.

Agent pods are bare pods with no owning workload. For bare pods, Kubernetes supports only an integer `minAvailable`; it doesn't support `maxUnavailable` or percentages. A budget per agent works well. Each agent pod has the label `scion.name=<agent-name>`:

```yaml
apiVersion: policy/v1
kind: PodDisruptionBudget
metadata:
  name: scion-agent-my-agent
  namespace: scion-agents
spec:
  minAvailable: 1
  selector:
    matchLabels:
      scion.name: my-agent
```

Before you use one, consider the following:

- **Drains wait:** while a budget blocks eviction, `kubectl drain` keeps retrying until it times out. Bare pods also need `kubectl drain --force`. When a drain does evict an agent pod, nothing recreates it, so the budget only delays the end of the run.
- **GKE upgrades:** during surge upgrades, GKE respects budgets and the termination grace period for up to one hour. After that, it evicts the remaining pods.
- **Not covered:** a budget only applies to evictions through the Eviction API. It doesn't cover preemption, kubelet node-pressure eviction, node failure, or VM maintenance.
- **Overlapping budgets:** the Eviction API refuses to evict a pod that more than one budget selects. Don't let selectors overlap.
- **Cleanup:** a budget whose agent is gone matches nothing and has no effect. Delete it when you delete the agent.

A budget complements `safe_to_evict: false`. The annotation covers autoscaler scale-down, including Autopilot's extended run time. A budget makes drains and upgrades wait.

### Maintenance Windows and Exclusions

On GKE, [maintenance windows and exclusions](https://cloud.google.com/kubernetes-engine/docs/concepts/maintenance-windows-and-exclusions) control when automatic upgrades run. That makes them the main way to keep upgrades away from long agent runs:

- **Maintenance window:** limits automatic upgrades to times you choose, for example off-hours, when fewer agents are running.
- **"No upgrades" exclusion:** blocks upgrades for up to 90 days, but GKE recommends 30 or fewer. A cluster can have at most three, and they must leave at least 48 hours of maintenance availability in any rolling 92-day period.
- **"No minor upgrades" and "no minor or node upgrades" exclusions:** these can last until the end of support for the cluster's minor version, but GKE recommends keeping them under six months. "No minor or node upgrades" also blocks node upgrades.

Windows and exclusions don't stop Compute Engine maintenance, and most control plane repairs ignore them. GKE can also override them to apply critical security patches. They reduce disruptions, but agent runs still need to survive an occasional node loss.

### GCP Identity Modes on Kubernetes

An agent's GCP identity mode decides which Google identity, if any, GCP client libraries in the agent pod use. The mode is resolved by the Hub (the create request, then the project's per-profile default service account, then the project default, then the hub default; see [Hub-Default GCP Identity](/scion/hosted/ha/permissions/#hub-default-gcp-identity)) and applied by the Runtime Broker for the runtime the agent is dispatched to. On the Kubernetes runtime, every agent pod is created with `automountServiceAccountToken: false`, in all three modes (see [Agent pod identity](#agent-pod-identity)). The three modes behave as follows:

| Mode | On the Kubernetes runtime |
| :--- | :--- |
| `block` | The pod runs as a zero-privilege identity: the operator's block KSA, or the namespace's `default` KSA when none is configured, with no Kubernetes API token mounted and only on Workload Identity nodes. See **block** below. |
| `passthrough` | The pod uses whatever identity the cluster gives it, configured outside Scion. No Kubernetes API token is mounted. The default when no identity is configured (see **No identity configured** below). |
| `assign` | Uses GKE Workload Identity: the pod runs as a Kubernetes ServiceAccount (KSA) that the operator has bound to the assigned Google service account (GSA). No Kubernetes API token is mounted. Requires a GSA-to-KSA mapping in the broker's settings. |

GCP identity mode (`assign` or `passthrough`) only supplies the pod's Google identity and does not force `vertex-ai` harness auth when a user-scope API key is present; see [How a Harness Auth Method Is Chosen](/scion/local/agent-credentials/#how-a-harness-auth-method-is-chosen).

#### Setup checklist: give agents a GCP identity

An agent on the Kubernetes runtime gets a GSA only when all of the links below are in place. They are held in different places and set by different people, and a missing one usually shows up only at dispatch or inside the pod. Do them in this order for each GSA:

1. **Register the GSA with the Hub** (a project owner or admin, or any hub member for a hub-scoped account). Use `scion project service-accounts add <email> --gcp-project <gcp-project>` to register it to one project, or `scion service-accounts add <email> --gcp-project <gcp-project> --global` to register it at hub scope, assignable from every project. A hub-scoped account can be assigned only while `gcp_iam_check_mode` is `enforce`. See [Hub-Scoped Service Accounts](/scion/hosted/ha/permissions/#hub-scoped-service-accounts) and the [CLI reference](/scion/reference/cli/#scion-service-accounts). `scion project service-accounts mint` creates and registers a new GSA instead, and also does step 2 for you.
2. **Grant the Hub token-creator on the GSA, then verify.** The Hub's own identity needs `roles/iam.serviceAccountTokenCreator` on the GSA:

   ```bash
   gcloud iam service-accounts add-iam-policy-binding <email> \
     --member="serviceAccount:<hub-identity>" \
     --role="roles/iam.serviceAccountTokenCreator"
   ```

   Registration checks this once. If you grant the role afterwards, re-run the check with `scion project service-accounts verify <id>` (or `scion service-accounts verify <id> --global`). See [GCP Identity & Hub-Minted Service Accounts](/scion/hosted/single-node/hub-server/#gcp-identity--hub-minted-service-accounts).
3. **Map the GSA to a KSA on the broker** (broker operator). Add `<email>: <ksa>` to `kubernetes_service_account_mappings` on a `kubernetes`-type runtime entry (its key can be any name) or on a profile, in the broker's global settings. For a broker in the same process as a database-backed Hub, a hub admin sets it through the server config (`PUT /api/v1/admin/server-config`, or the Hub's Settings admin page) instead. The mapping can be skipped when exactly one KSA in the namespace carries the GSA's Workload Identity annotation and the broker may list ServiceAccounts there. See [the mapping setting](#gcp-identity-mode-assign-workload-identity-mapping) and [GKE Workload Identity for GCP Identity Mode Assign](/scion/hosted/ha/setup-gcp/#2i-gke-workload-identity-for-gcp-identity-mode-assign).
4. **Create the Workload Identity binding for the KSA** (cluster and GCP project admin). Create the KSA in the namespace the runtime entry resolves to, annotate it with `iam.gke.io/gcp-service-account: <email>`, and grant `roles/iam.workloadIdentityUser` on the GSA to that namespace and KSA. Scion does not check the IAM binding; the broker reads the annotation to find the KSA when there is no mapping. For a GSA the Hub mints while [`hub.k8s_workload_identity_setup`](#workload-identity-binding-at-mint) is on, the Hub can make the IAM grant at mint (`workload_identity_pool` on the runtime entry or flat `runtime_target`) and the broker can create and annotate the conventional `<account ID>` KSA on first `assign` start when `create_service_accounts: true` is set on the runtime entry or flat `runtime_target` (see **Opt-in broker KSA creation** below); for bring-your-own GSAs, or when `create_service_accounts` is off, create and annotate the KSA yourself. See the [`gcloud` and `kubectl` steps](/scion/hosted/ha/setup-gcp/#2i-gke-workload-identity-for-gcp-identity-mode-assign).
5. **Optional: set a default** (project admin, or hub admin for the hub default). Without a default, assign the GSA per agent with `--service-account <id|email|name>`. A project can set a project default or, for projects that use multiple Runtime Brokers, a default per Runtime Broker; a hub admin can set a hub default, which must name a hub-scoped account. See [Per-Broker Default Service Accounts](/scion/hosted/ha/permissions/#per-broker-default-service-accounts) and [Hub-Default GCP Identity](/scion/hosted/ha/permissions/#hub-default-gcp-identity).

To check step 2, run `scion service-accounts show <id>` (add `--global` for a hub-scoped account). It shows whether the Hub's token-creator check passed and, if not, why. For step 3 on a project-scoped account, the `add`, `mint`, `verify` and `list` subcommands of `scion project service-accounts`, and the `gcp-sa-mappings` check of `scion doctor`, warn when no Kubernetes profile of the project maps it (see **Early warning for unmapped service accounts** below); hub-scoped accounts get no such warning. While [`hub.k8s_workload_identity_setup`](#workload-identity-binding-at-mint) is on, `scion project service-accounts show <id>` (and the web account status view) also checks the `roles/iam.workloadIdentityUser` IAM policy binding for accounts minted by this Hub; it still cannot see the KSA annotation on the cluster, and bring-your-own accounts are not checked.

For agents whose identity resolves to `block`, none of the steps above apply. Instead, the broker operator names a block KSA with `kubernetes_block_service_account`; without one, the pod runs as the namespace's `default` KSA. Either way, the KSA is zero-privilege only while the IAM preconditions under [block](#block) hold.

#### block

GKE cannot give a single pod no Google identity: on a node pool with Workload Identity, every Kubernetes ServiceAccount (KSA) receives a federated token, with or without a Google service account annotation. On Kubernetes, `block` therefore means a zero-privilege identity. When the mode resolved for a Kubernetes dispatch is `block`, from the request, a project default, a hub default, or an agent's own stored identity, the broker starts the pod with:

- `spec.serviceAccountName` set to the **block KSA** named by `kubernetes_block_service_account`, or, when none is configured, left unset so the pod runs as the namespace's `default` KSA. Either way this replaces any `serviceAccountName` from the agent's saved config.
- `automountServiceAccountToken: false`, so no Kubernetes API token is mounted. This does not remove the federated Google token. Agent pods in the other modes get the same setting.
- The node selector `iam.gke.io/gke-metadata-server-enabled: "true"`, merged into any existing node selector, so the pod only schedules on Workload Identity nodes. On a node pool without Workload Identity a pod can use the node's own service account. If no node carries the label, the pod stays `Pending`.

`block` is never replaced by `passthrough`. The agent environment is the same as `block` on other runtimes (`SCION_METADATA_MODE=block`), and no service account email or project ID is set.

**The block KSA setting.** Set `kubernetes_block_service_account` to a KSA name (a DNS-1123 subdomain):

- `runtimes.<entry>.kubernetes_block_service_account` on a `kubernetes` runtime entry, and
- `profiles.<profile>.kubernetes_block_service_account` on a profile, which wins over its runtime entry.

Like the `assign` mapping, it is read only from the broker's global settings (or the Hub database for a broker in the same process as a database-backed Hub), never from a project's `settings.yaml`, and it is resolved again on every dispatch. On a broker started with a forced runtime, it is read from the runtime entry whose key is the forced runtime's type name.

```yaml
runtimes:
  kubernetes:
    type: kubernetes
    namespace: scion-agents
    kubernetes_block_service_account: scion-block
profiles:
  team:
    runtime: kubernetes
    kubernetes_block_service_account: team-block
```

`scion doctor` lists, as information, the Kubernetes profiles in the local broker settings (`~/.scion/settings.yaml` on the host where it runs; a Hub database overlay is not read) that have no block KSA configured. Leaving it unset is supported: the namespace admin then decides what the namespace's `default` KSA may do.

**IAM preconditions for zero privilege.** Scion does not create, annotate, or check the block KSA or the namespace's `default` KSA, and cannot verify these conditions. The operator, or the namespace admin when no block KSA is configured, must keep them true:

1. The KSA exists in the namespace the agent pods run in, and has no `iam.gke.io/gcp-service-account` annotation.
2. No IAM policy grants a role to the KSA's principal (`principal://iam.googleapis.com/projects/<PROJECT_NUMBER>/locations/global/workloadIdentityPools/<PROJECT_ID>.svc.id.goog/subject/ns/<NAMESPACE>/sa/<KSA>`), or to the legacy member `serviceAccount:<PROJECT_ID>.svc.id.goog[<NAMESPACE>/<KSA>]`.
3. No IAM policy grants a role to a principal set that includes the KSA: all KSAs in its namespace, in its cluster, or in the whole Workload Identity pool.
4. No Google service account grants `roles/iam.workloadIdentityUser` (or `roles/iam.serviceAccountTokenCreator`) to the KSA or to any of those principal sets.
5. No other cluster in the same project has a namespace and KSA of the same names that receive grants: the principal is shared across clusters in a project's pool.

Restricting the pod's outbound access with an egress `NetworkPolicy` blocks the pod's direct access to the metadata server at the network layer. Scion does not create `NetworkPolicy` objects automatically, but the Runtime Broker labels each agent pod with `scion.metadata-mode` (`block` or `passthrough`, where `passthrough` includes Workload Identity `assign` pods) so operators on clusters with an enforcing CNI (such as GKE Dataplane V2 or Calico) can apply an egress policy to `block`-mode pods only. Pods created by older Runtime Brokers carry no `scion.metadata-mode` label, so such a policy does not select them until they are recreated. See [Metadata Host Hardening — Kubernetes egress NetworkPolicy](/scion/hosted/single-node/metadata-host-hardening/#kubernetes-egress-networkpolicy) for an example manifest.

- **No identity configured.** When neither the request, a project per-profile default service account for the agent's profile, the project default, nor the hub default names a mode, the Hub sends no mode and the broker applies its runtime default, which is `passthrough` on Kubernetes (and `block` on every other runtime). A hub-default `passthrough` is denied for Kubernetes profiles and is treated the same way, so the agent also gets `passthrough`. Hubs older than this behaviour still send `block` in this case, so the agent runs as a `block` pod until the Hub is upgraded.
- **Explicit `block` defaults.** A project default or hub default that is explicitly `block` is stored on each new agent as an explicit `block`, and those agents run as `block` pods on Kubernetes. A project or hub default of `assign` with no service account selected is also stored as `block`. A project whose brokers are all Kubernetes can set `block` as its project default, like any other project. Before setting a `block` default, upgrade every broker with Kubernetes profiles that serves the project to a version that supports `block` on Kubernetes. The Hub does not check broker versions, and an older broker refuses `block` on its Kubernetes profiles, so creating agents there under that default fails. Docker and other non-Kubernetes profiles accept `block` on any broker version.
- **Stored `block` on existing agents.** An agent whose own stored identity is `block`, including agents created by earlier versions that wrote `block` when nothing was chosen, starts, restarts, and resumes as a `block` pod. Edit that agent's own GCP identity mode to change it.

**Dispatch errors.** Each of these fails the dispatch before any pod is created:

| Condition | Status | Message begins with |
| :--- | :--- | :--- |
| `kubernetes_block_service_account` is malformed | 400 | `kubernetes_block_service_account: ...` |
| The request names a `kubernetes.serviceAccountName` other than the block KSA | 400 | `explicit Kubernetes ServiceAccount "<name>" conflicts with GCP identity mode "block"` |
| On start or restart, the agent now resolves to another runtime, profile, or runtime entry than its `block` identity was resolved for | 409 | `GCP identity mode "block" was resolved for ...` |

#### Workload Identity binding at mint

This is experimental: it needs the [`hub.k8s_workload_identity_setup`](/scion/reference/experiments/#server-experiments-with-notes) experiment, which is off by default. With the experiment off, minting is unchanged.

When a GSA is minted — either for a project (`scion project service-accounts mint` or `POST /api/v1/projects/{id}/gcp-service-accounts/mint`) or at Hub scope (`POST /api/v1/gcp-service-accounts/mint?scope=hub`, or **Mint Service Account** in the web UI) — the Hub also grants `roles/iam.workloadIdentityUser` on the new GSA to the Workload Identity member of the conventional KSA, for every serving Kubernetes runtime target that reports a Workload Identity pool (the project's Runtime Brokers for a project-scoped mint, and every Runtime Broker on the Hub for a Hub-scoped mint, since any project can assign a Hub-scoped GSA):

```text
serviceAccount:<pool>[<namespace>/<account ID>]
```

**KSA naming convention.** The conventional KSA name is the GSA's **account ID**: the part of its email before `@`. A minted GSA's account ID is `scion-<slug>` or a generated `scion-xxxxxxxx`, always a valid KSA name. This is a stable contract: the binding names this KSA, so a KSA with any other name does not get the grant. The binding alone is not enough: a KSA with that name must exist in the namespace, annotated `iam.gke.io/gcp-service-account: <GSA email>`, either pre-provisioned (mapped or [discovered by annotation](#gcp-identity-mode-assign-workload-identity-mapping)) or created on first start when `create_service_accounts: true` is enabled on the broker (`runtimes.<entry>.create_service_accounts` or flat `server.broker.instances[].runtime_target.create_service_accounts`). Do not create KSAs named `scion-*` in agent namespaces for any other purpose: Scion never modifies an existing KSA, and a colliding KSA with a different or missing annotation (or lacking `app.kubernetes.io/managed-by: scion` on a flat instance) fails the start with `identity_ksa_conflict`.

**The pool setting.** Set `workload_identity_pool` on a Runtime Broker instance's `runtime_target` in the broker's global settings:

```yaml
# Legacy (profile-resolving) Runtime Broker:
runtimes:
  gke-prod:
    type: kubernetes
    namespace: agents
    workload_identity_pool: my-cluster-project.svc.id.goog

# Runtime Broker instance:
server:
  broker:
    instances:
      - key: gke-prod
        name: gke-prod
        runtime_target:
          type: kubernetes
          namespace: agents
          workload_identity_pool: my-cluster-project.svc.id.goog
```

- The value is the pool of the cluster's GCP project, `<cluster-project-id>.svc.id.goog`. It is validated in that form. The cluster's project need not be the Hub's project.
- On a legacy broker it is read only from the broker's global settings, or from the Hub database for a Runtime Broker in the same process as a database-backed Hub (the same source as the namespace); on a flat instance it is read from the global `settings.yaml` startup snapshot (`server.broker.instances[].runtime_target`). It is never read from a project's `settings.yaml`; a value there is ignored, and an `assign` dispatch logs a warning.
- On a legacy broker it applies to every profile on that runtime entry, using the namespace an `assign` dispatch on the profile resolves (the entry's `namespace`, else the runtime default); a Runtime Broker started with a forced runtime reports no targets. On a flat instance it uses the instance's activated namespace (`profile` empty).
- Both broker kinds report their targets on every heartbeat (`workloadIdentityTargets`, with the capability `wiTargetsV1`), whether the experiment is on or off. The Hub stores only entries whose pool has the form above and whose namespace is a valid Kubernetes namespace name (at most 64 per broker), and drops the rest with a warning. On Runtime Broker API read responses, `workloadIdentityTargets` is redacted unless the viewer holds `hub.config.read` (or is the broker reading its own record).

**What the mint does.** After the grants the mint needs (token creator for the Hub, and the optional self `serviceAccountUser`), the Hub adds every member to `roles/iam.workloadIdentityUser` on the new GSA in one update of the GSA's IAM policy. Equal pool and namespace pairs are granted once. The Hub only changes the minted GSA's own policy: it never edits a project IAM policy and never calls Kubernetes. Its existing `roles/iam.serviceAccountAdmin` on the Hub project covers the change.

The grant is best effort. **A failed grant never fails the mint**: the GSA is stored as verified either way. The mint response lists each target in `workloadIdentityBindings`, and both the CLI and the web mint dialog show one line per entry:

| `state` | `reason` | Meaning |
| :--- | :--- | :--- |
| `bound` | | The member was added. |
| `skipped` | `permission_denied` | The Hub may not change the GSA's IAM policy. |
| `skipped` | `pool_not_found` | IAM does not know the pool: Workload Identity is not enabled in that project, or `workload_identity_pool` is misspelt. The other targets are still granted. |
| `skipped` | `no_workload_identity_pool` | A serving Kubernetes profile or flat instance reports no pool: none is configured, or the broker is too old to report one (`detail` says which). |
| `failed` | `iam_error` | Any other IAM error. |

Each entry that is not `bound` carries a `manualStep`, the command that makes the grant by hand, with its arguments in single quotes. For a `no_workload_identity_pool` entry, fill in the cluster project and namespace:

```bash
gcloud iam service-accounts add-iam-policy-binding '<GSA email>' \
  --role roles/iam.workloadIdentityUser \
  --member 'serviceAccount:<CLUSTER_PROJECT>.svc.id.goog[<NAMESPACE>/<account ID>]'
```

A new binding can take a few minutes to take effect, so the first token request of an agent started right after the mint can fail. Runtime Brokers added after the mint, and GSAs minted before the experiment was on, get no binding: use the manual command.

**Checking the binding in the status view.** While `hub.k8s_workload_identity_setup` is on, `scion project service-accounts show <id|email|name>` (`GET /api/v1/projects/{id}/gcp-service-accounts/{ref}/status`) and the web service-account status page read the GSA's resource-level IAM policy for GSAs minted by this Hub and report `bound` or `not_bound` per dispatch target (checking a profile's mapped or discovered KSA when mapped and the conventional `<account ID>` otherwise, in both the target list, the summary/next step, and the **Binding** column per Kubernetes broker profile in the web view). The policy read uses `iam.serviceAccounts.getIamPolicy` (already included in `roles/iam.serviceAccountAdmin`), is cached on the Hub for 60 seconds per email, and runs only on the per-account status view — never on list endpoints. Bring-your-own GSAs stay `unknown` (`not minted by this hub`). Because targets come from each Runtime Broker's last stored heartbeat report (`workloadIdentityTargets`), a target from a broker downgraded below `wiTargetsV1` or with a stale heartbeat is marked stale rather than presented as current.

**Who can act as the GSA.** Workload Identity authorises by member, not by annotation: anyone who can create a KSA with the conventional name in that namespace, or run a pod as it, can act as the GSA. For a Hub-scoped mint, every Runtime Broker on the Hub that reports a Workload Identity pool receives a binding on the minted GSA. This is the same as a binding made by hand. Use a namespace dedicated to Scion agents, where only the broker's identity can create ServiceAccounts and pods.

#### GCP Identity Mode "assign" (Workload Identity mapping)

On every other runtime, `assign` runs the sciontool metadata server emulator inside the agent. On Kubernetes it does not: the broker sets the pod's `spec.serviceAccountName` to the KSA mapped to (or discovered for) the assigned GSA, and GCP client libraries in the container reach the GKE metadata server directly. The emulator environment is not set for these pods: `SCION_METADATA_MODE` is `passthrough`, and `GCE_METADATA_HOST`, `GCE_METADATA_ROOT`, and `SCION_METADATA_PORT` are absent. `SCION_METADATA_SA_EMAIL` and `SCION_METADATA_PROJECT_ID` are still set. Some harnesses read them (for example the project ID for Vertex AI), but they do not change the pod's identity.

The Hub-side checks on who may assign a GSA (`actAs` and hub-scoped service accounts) are the same on every runtime.

**Operator prerequisites.** By default, Scion does not create or annotate KSAs: the operator pre-provisions each KSA and its IAM binding out of band. When [`hub.k8s_workload_identity_setup`](#workload-identity-binding-at-mint) is on, the Hub can grant `roles/iam.workloadIdentityUser` at mint for Hub-minted GSAs (step 4), and a broker whose runtime entry or flat `runtime_target` sets `create_service_accounts: true` creates and annotates the conventional `<account ID>` KSA on first `assign` start of a Hub-minted GSA (steps 2 and 3; see **Opt-in broker KSA creation** below). Bring-your-own GSAs are never created or bound by Scion. For each GSA you assign to agents on a cluster:

1. Workload Identity Federation is enabled on the cluster, and every node pool that runs agent pods uses the `GKE_METADATA` metadata server. GKE Autopilot clusters have both by default.
2. A KSA exists in the namespace the agent pods run in (see **Namespace** below).
3. The KSA is annotated with `iam.gke.io/gcp-service-account: <GSA email>`.
4. The GSA grants `roles/iam.workloadIdentityUser` to the member `serviceAccount:<PROJECT_ID>.svc.id.goog[<NAMESPACE>/<KSA>]`.

The [`gcloud` and `kubectl` steps](/scion/hosted/ha/setup-gcp/#2i-gke-workload-identity-for-gcp-identity-mode-assign) are in the GCP setup guide, including the extra roles the GSA needs when the agent also uses `gke: true` volumes.

**The mapping setting.** Tell the broker which KSA belongs to which GSA with `kubernetes_service_account_mappings`, a map from GSA email to KSA name:

- `runtimes.<entry>.kubernetes_service_account_mappings` on a `kubernetes` runtime entry, and
- `profiles.<profile>.kubernetes_service_account_mappings` on a profile.

Keys must be lowercase GSA emails (`name@project.iam.gserviceaccount.com`, and the other `*.gserviceaccount.com` forms). Values must be valid KSA names (a DNS-1123 subdomain of at most 253 characters). The assigned GSA's email is lowercased before the lookup.

The mapping is optional when the KSA carries the Workload Identity annotation: see **Discovery by annotation** below.

The broker resolves the KSA for the GSA in this order:

1. The effective profile's own mapping. The effective profile is the profile named in the request, or else the active profile.
2. The mapping on the runtime entry that profile selects.
3. If neither maps the GSA, discovery by annotation in the namespace the pod runs in.
4. If discovery finds no annotated KSA, and both `runtimes.<entry>.create_service_accounts: true` on the broker and the Hub's per-dispatch `CreateKSA` flag (set only for Hub-minted GSAs while `hub.k8s_workload_identity_setup` is on) are true, opt-in creation of the conventional `<account ID>` KSA in that namespace.

A profile entry for a GSA overrides the runtime entry for that GSA only; other GSAs still fall through to the runtime entry. On a broker started with a forced runtime, no profile is consulted, and the mapping is read from the runtime entry whose key is the forced runtime's type name (for example `runtimes.kubernetes`).

The mapping is read only from the broker's global settings: `~/.scion/settings.yaml` on the broker host. A broker that runs in the same process as a database-backed Hub uses the `runtimes` and `profiles` stored in the Hub database instead of the file's; change the mapping there, as [described in the setup guide](/scion/hosted/ha/setup-gcp/#2i-gke-workload-identity-for-gcp-identity-mode-assign). A standalone broker reads only its own `settings.yaml`. A mapping in a project's own `settings.yaml` is never used, and the broker logs a warning when it finds one. The mapping is resolved again on every dispatch, so a change takes effect at the agent's next start.

**Discovery by annotation.** When no mapping names the GSA, the broker lists the ServiceAccounts in the namespace the agent pod will run in (see **Namespace** below) and looks for one whose `iam.gke.io/gcp-service-account` annotation equals the GSA email (compared without regard to case). It lists through the Kubernetes client of the runtime the dispatch resolves to, on every dispatch, so a new or changed annotation takes effect at the agent's next start.

- An explicit mapping always wins. Discovery runs only when there is none, so a mapping is how you pick a KSA other than the annotated one.
- Exactly one match: the pod runs as that KSA. It gets the same checks as a mapped KSA, including the conflict check against a request-level `serviceAccountName`.
- More than one match: the dispatch fails, naming the matching KSAs. Add a mapping for the GSA to choose one.
- No match: the dispatch fails with the usual "no Kubernetes ServiceAccount mapped" error, which adds that discovery found no annotated KSA in that namespace.
- The list fails, for example because it is forbidden: the dispatch fails with the same error, which adds the reason.

KSAs in other namespaces are never considered. Discovery is read-only. It uses the Kubernetes client of the runtime entry the dispatch selects, so the identity that needs `list` on `serviceaccounts` (core API group) is that client's: the user or credentials of the entry's kubeconfig `context`, or the broker pod's own ServiceAccount when the broker runs in the cluster without a kubeconfig. The official `scion-hub` Helm chart and Terraform `agent-runtime-k8s` module grant read-only `get` and `list` on `serviceaccounts` by default (covering annotation discovery as well as resolved-identity and `scion doctor` lookups; opt-in `create` is controlled separately by `rbac.createServiceAccounts` / `allow_service_account_create`); if you manage RBAC by hand, grant `list` in each namespace agents run in, for example through a Role bound with a RoleBinding in that namespace. Without it, `assign` still works for every GSA that has a mapping.

**Namespace.** The Workload Identity member is the (namespace, KSA) pair, so the namespace is also taken only from the broker's global settings: the selected runtime entry's `namespace`, or else the Kubernetes runtime's default namespace. Profiles have no namespace setting. A profile that needs another namespace selects its own runtime entry, with its own mapping if the KSA differs. Provision each KSA in the namespace its entry resolves to.

**Granting discovery access.** A Role and RoleBinding like these, in each namespace agents run in, give the broker's Kubernetes identity the read-only access discovery needs. The names are examples. Replace the subject with the identity the runtime entry uses (here, a broker that runs in the cluster as the `scion-broker` ServiceAccount in the `scion-system` namespace):

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: scion-serviceaccount-reader
  namespace: agents
rules:
  - apiGroups: [""]
    resources: ["serviceaccounts"]
    verbs: ["list"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: scion-serviceaccount-reader
  namespace: agents
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: scion-serviceaccount-reader
subjects:
  - kind: ServiceAccount
    name: scion-broker
    namespace: scion-system
```

**Opt-in broker KSA creation.** When [`hub.k8s_workload_identity_setup`](#workload-identity-binding-at-mint) is enabled on the Hub and `server.broker.instances[].runtime_target.create_service_accounts: true` (default `false`) is set on a Runtime Broker instance, the broker can create the conventional KSA on first `assign` start:

```yaml
# Legacy (profile-resolving) Runtime Broker:
runtimes:
  gke-prod:
    type: kubernetes
    namespace: agents
    workload_identity_pool: my-cluster-project.svc.id.goog
    create_service_accounts: true

# Runtime Broker instance:
server:
  broker:
    instances:
      - key: gke-prod
        name: gke-prod
        runtime_target:
          type: kubernetes
          namespace: agents
          workload_identity_pool: my-cluster-project.svc.id.goog
          create_service_accounts: true
```

- **Hub-minted GSAs only:** the Hub sets `HubAgentDefaults.CreateKSA = true` on create, start, and restart dispatches only when `hub.k8s_workload_identity_setup` is on and the assigned GSA was minted by the Hub (`managed: true`). Bring-your-own GSAs never receive `CreateKSA`.
- **Precedence and created object:** on a legacy broker, explicit mappings and annotation discovery run first, and only when discovery succeeds with zero matches does the broker create a KSA named `<account ID>` in the resolved namespace. On a flat instance (which never runs annotation discovery or lists `serviceaccounts`), `runtime_target.kubernetes_service_account_mappings` runs first, and on a miss the instance performs a single `get` by `<account ID>` in its activated namespace and creates the KSA on `NotFound`. In both modes, the created KSA carries `iam.gke.io/gcp-service-account: <GSA email>`, `scion.dev/created-for-gsa: <GSA email>`, `app.kubernetes.io/managed-by: scion`, and `automountServiceAccountToken: false`.
- **Existing KSAs are never modified or deleted:** on a legacy broker, if `Create` returns `AlreadyExists`, the broker reads the KSA via `Get` and reuses it if it carries `iam.gke.io/gcp-service-account: <GSA email>`; on a flat instance, an existing `<account ID>` KSA is reused **only** when it carries both `app.kubernetes.io/managed-by: scion` and `iam.gke.io/gcp-service-account: <GSA email>` (an operator-annotated KSA without the Scion label is never adopted without an explicit mapping). Any other existing KSA fails the start with HTTP 400 and code `identity_ksa_conflict`, naming the KSA and namespace. KSAs are left in place when a minted GSA is later deleted.
- **RBAC:** grant `get`, `list`, and `create` on `serviceaccounts` (core API group) in the agent namespace to a legacy broker's Kubernetes identity (replace `verbs: ["list"]` in the Role above with `verbs: ["get", "list", "create"]`; `scion doctor` verifies all three verbs when `create_service_accounts` is enabled on the active runtime entry in file-based global settings `~/.scion/settings.yaml`, though it cannot see a value set only through the Hub database overlay), or `get` and `create` (no `list`) to a flat instance's Kubernetes identity. If `create` or `get` returns `403 Forbidden`, the dispatch fails with `400 identity_not_mapped` and `details.missingPermission` (`"create serviceaccounts"` or `"get serviceaccounts"`).
- **Propagation delay and namespace control:** a newly created KSA works only where the GSA's IAM policy grants `roles/iam.workloadIdentityUser` to `serviceAccount:<pool>[<namespace>/<account ID>]`. IAM bindings added at mint can take up to a few minutes to propagate in GKE Workload Identity, so the first token fetch of a pod started immediately after mint can fail transiently. Because Workload Identity authorizes by `(pool, namespace, KSA)` member rather than by annotation, use a namespace dedicated to Scion agents where only the broker identity can create ServiceAccounts and pods, and do not create `scion-*` ServiceAccounts for non-Scion workloads.

**Report to the Hub (mapped, not ready).** For each Kubernetes profile, the broker reports to the Hub the GSAs the profile can serve. Each entry names the GSA, the KSA the pod would run as, the namespace, and whether the KSA comes from a mapping (`mapped`) or from an annotation (`discovered`). The Hub stores the report on the broker's profile (`serviceAccountMappings`) with the time it was last reported or confirmed (`mappingsReportedAt`).

- An entry means the GSA is mapped on that profile, not that it is ready. The broker cannot see whether the Workload Identity IAM binding exists, so a mapped GSA can still fail to get credentials.
- The report is complete (`mappingsComplete`) only when the broker read its mappings and listed the namespace's ServiceAccounts. Otherwise `mappingsIncompleteReason` says why: `pending` (the first lookup has not finished), `list_failed` (for example, the list is forbidden), `unavailable` (no Kubernetes client for the profile) or `force_runtime` (the broker runs with a forced runtime, so dispatch ignores the profile and runs no discovery for it). An incomplete report still lists the mapped GSAs.
- GSAs with no mapping that more than one KSA is annotated with are listed in `ambiguousGSAs`, not as entries, because a dispatch for them fails.
- The broker refreshes the report's discovery in the background every 5 minutes, with a 15-second timeout for each namespace, so heartbeats never wait on the API server. It is separate from the lookup a dispatch does for a GSA with no mapping, described above. Discovery uses the Kubernetes client of the profile's runtime entry in the broker's global settings. A failed list is logged at warning level at most every 30 minutes for each profile and namespace, or sooner when the failure changes.
- Every heartbeat carries a hash of each profile's report. The full report is sent only when it changes, or when the Hub asks for it because its stored copy does not match. A Hub that predates hashes gets the report on change and every 10 minutes, as before.
- A broker that predates both reports sends none, and the Hub treats its profiles as unknown. A broker that sends only the earlier list of mapped GSAs (no KSA, namespace or completeness) is stored as an incomplete report with no reason.
- An explicit mapping with a malformed KSA name is left out of the report, because dispatch refuses it.

**Hub check before dispatch.** When an agent with GCP identity mode `assign` is created, provisioned, started or restarted on a Kubernetes profile the Hub has recorded for the agent, the Hub checks the profile's stored report before it contacts the broker. It refuses the dispatch with HTTP 400 and code `identity_not_mapped` (details include `checkedBy: hub_report`) only when all of these hold:

- the profile's runtime type is Kubernetes (a profile switched to another runtime is never checked, even if an old report is still stored);
- the report is complete and was reported or confirmed in the last 15 minutes (three times the 5-minute interval at which the Hub records confirmations);
- the report carries the current report version (`mappingsReportVersion`), which a broker sets once it also reports `force_runtime`. A complete report from an older broker is treated as unknown;
- the GSA is in no entry and is not in `ambiguousGSAs`;
- the GSA is not `creatable` on the profile (that is, it is not the case that `hub.k8s_workload_identity_setup` is on, the GSA is Hub-minted, and the broker's stored `workloadIdentityTargets` entry for the profile reports `ksaCreation: true`).

The message names the GSA, the profile and the broker, and gives the two fixes: add the GSA to `kubernetes_service_account_mappings` in that broker's settings, or annotate a KSA in the profile's namespace with `iam.gke.io/gcp-service-account`. In every other case the Hub dispatches and the broker decides: an agent whose profile the Hub has not recorded, a missing, stale or incomplete report, an ambiguous GSA, a broker with no report, a non-Kubernetes runtime, or no GSA. Discovery runs every 5 minutes, so a KSA annotated in the last few minutes can still be refused by the Hub until the broker reports it.

**Mapping status in the service account picker.** The project service account lists can show, for each account, whether it is mapped on one broker profile. The Hub uses the same rules as the dispatch check above, so the picker and the dispatch give the same answer. In the API, add `profile=<name>` and optionally `broker=<id, name or slug>` to `GET /api/v1/projects/<id>/gcp-service-accounts` or to `GET /api/v1/gcp-service-accounts?scope=project&scopeId=<id>`. A profile is needed: without one, every account reads `unknown` with reason `no_profile`. Each item then carries `assignStatus` with a `state`, a `reason`, a `message`, and the `brokerId`, `brokerName`, `profile` and `namespace` it describes. Asking for it needs the same project read access as the per-account status view. On the CLI, pass `--profile` and optionally `--broker` to `scion service-accounts list --assignable` or `scion project service-accounts list` to add an ASSIGN column. Without a broker, the Hub uses the broker agent creation would pick, not counting whether it is online: the project's default broker, else the hub's default broker if it serves the project, else the project's only provider. A project default that is not one of its providers gives `unknown` with reason `no_broker`. The state is one of:

- `mapped`: a recent, complete report lists a KSA for the GSA. This does not mean the account is ready, because the Workload Identity IAM binding is not checked.
- `creatable`: a recent, complete report does not list a KSA yet, `hub.k8s_workload_identity_setup` is on, the GSA is Hub-minted, and the profile's runtime entry reports `ksaCreation: true` (`create_service_accounts: true`). Shown as `KSA created at start` in the CLI and web UI; the dispatch check lets it proceed so the broker creates the conventional KSA on start.
- `not_mapped`: a recent, complete report does not list it (and it is not `creatable`). The dispatch check refuses this case.
- `not_required`: the profile's runtime is `docker`, `podman` or `container`, so no mapping is needed.
- `unknown`: the Hub cannot tell. The `reason` is one of `no_broker`, `no_profile`, `no_account`, `profile_not_on_broker`, `runtime_unrecognized` (a runtime key the Hub does not recognise as Kubernetes or local, such as a custom entry key), `report_missing`, `report_incomplete`, `report_old_version`, `report_stale` or `ambiguous_mapping`.

Nothing is filtered out: accounts with an `unknown` state are still listed, with their reason.

The check uses the report, which the broker builds from its global settings. A project whose own settings point a profile at a different runtime entry or runtime type should also map the GSA explicitly on that profile (the profile's `kubernetes_service_account_mappings` in the broker's global settings), so the report lists it.

**Request-level values.** A `kubernetes.serviceAccountName` set on the create or start request must equal the mapped KSA, and a `kubernetes.namespace` on the request must equal the resolved namespace; otherwise the dispatch fails. A template's `kubernetes:` block, `serviceAccountName` included, is ignored.

**Dispatch errors.** Each of these fails the dispatch before any pod is created:

| Condition | Status | Code | Message begins with |
| :--- | :--- | :--- | :--- |
| No GSA was resolved for the agent | 400 | `validation_error` | `GCP identity mode "assign" requires a service account email` |
| The GSA has no mapping, and discovery found no annotated KSA or could not list (or opt-in KSA creation lacked RBAC permission) | 400 | `identity_not_mapped` | `GCP identity mode "assign" on the Kubernetes runtime has no Kubernetes ServiceAccount mapped for "<gsa>"...` or `... could not provision the conventional ServiceAccount ...` (`details.missingPermission` names `create serviceaccounts` or `get serviceaccounts`) |
| Opt-in KSA creation found an existing KSA at `<account ID>` whose annotation does not match the GSA | 400 | `identity_ksa_conflict` | `Kubernetes ServiceAccount "<ksa>" in namespace "<ns>" already exists and is not annotated with iam.gke.io/gcp-service-account: <gsa>` |
| The GSA has no mapping, and more than one KSA in the namespace carries its annotation | 400 | `validation_error` | `GCP identity mode "assign" on the Kubernetes runtime: more than one Kubernetes ServiceAccount in namespace "<ns>" is annotated with iam.gke.io/gcp-service-account: <gsa> (<ksa>, <ksa>)` |
| The mapping entry is malformed | 400 | `validation_error` | `kubernetes_service_account_mappings: ...` or `kubernetes_service_account_mappings[<gsa>]: ...` |
| The request names a different KSA | 400 | `identity_ksa_mismatch` | `explicit Kubernetes ServiceAccount "<name>" does not match the ServiceAccount "<ksa>" mapped to "<gsa>"`, `... discovered for "<gsa>" ...`, or `... conventional ServiceAccount "<ksa>" ...` |
| The request names a different namespace | 400 | `validation_error` | `explicit Kubernetes namespace "<ns>" does not match the namespace "<ns>" from the broker's runtime settings` |
| The project's `settings.yaml` overrides the entry's `namespace` or `context` | 400 | `validation_error` | `GCP identity mode "assign": runtime entry "<entry>" resolves namespace ...` or `... sets context ...` |
| A forced runtime places pods in a different namespace than the entry resolves | 400 | `validation_error` | `GCP identity mode "assign": the broker's runtime "<name>" places pods in namespace ...` |
| On start or restart, the agent now resolves to another runtime, profile, or runtime entry than its identity was resolved for | 409 | `validation_error` | `GCP identity mode "assign" was resolved for ...` |

The messages above are the broker's own text, written for its operator log. For `identity_not_mapped`, `identity_ksa_conflict`, and `identity_ksa_mismatch` the Hub does not pass that text on. It answers 400 with the same code and its own message, which names the GSA, the profile (or runtime entry) and the broker, says who can fix it, and links this section:

- `identity_not_mapped`: `GCP service account "<gsa>" has no Kubernetes service account mapping on profile "<profile>" of broker "<broker>". A broker operator must add it to kubernetes_service_account_mappings in that broker's settings; see ...`. When the broker looked for an annotated KSA or attempted opt-in creation, fixed sentences come before `A broker operator`:
  - no match: `No Kubernetes service account in namespace "<ns>" carries the iam.gke.io/gcp-service-account annotation for it.`
  - the list failed: `The broker could not list Kubernetes service accounts in namespace "<ns>" to find an annotated one; it needs read-only list access to serviceaccounts there.`
  - the lookup could not run: `The broker could not look for a Kubernetes service account by its iam.gke.io/gcp-service-account annotation.`
  - missing KSA creation permission (`details.missingPermission`): `Opt-in ServiceAccount creation could not proceed because the broker lacks create serviceaccounts (or get serviceaccounts) permission in namespace "<ns>".`

  The Hub never passes on the API server's error text. The broker logs it at warning level, with the agent, GSA and namespace.
- `identity_ksa_conflict`: `Kubernetes service account "<ksa>" in namespace "<ns>" already exists and is not annotated for GCP service account "<gsa>" on profile "<profile>" of broker "<broker>"; Scion never modifies an existing ServiceAccount. A broker operator must annotate it with iam.gke.io/gcp-service-account, map GCP service account "<gsa>" to another ServiceAccount in kubernetes_service_account_mappings, or remove the conflicting ServiceAccount; see ...`.
- `identity_ksa_mismatch`: `The requested Kubernetes service account "<name>" does not match "<ksa>", the one mapped to GCP service account "<gsa>" on profile "<profile>" of broker "<broker>". Remove the explicit Kubernetes service account from the request, or ask a broker operator to change kubernetes_service_account_mappings in that broker's settings; see ...`. When the KSA was found by annotation (or would be created at the conventional name), the message reads `"<ksa>", the one found by its iam.gke.io/gcp-service-account annotation` (or `the conventional one that would be created`) `for GCP service account "<gsa>"` and asks the operator to `add an entry to kubernetes_service_account_mappings`.

The error details carry the same values as separate fields: `serviceAccount`, `profile`, `runtimeEntry` and `broker`, plus `requestedKubernetesServiceAccount` and `mappedKubernetesServiceAccount` for a mismatch (and `kubernetesServiceAccountSource: discovered` when the KSA was found by annotation), `kubernetesServiceAccountDiscovery` (`no_match`, `list_failed` or `unavailable`) and `namespace` for a missing mapping after an annotation lookup, and `docs`. This applies to create, start, restart, and to resuming an existing agent. A provision-only create, which stays successful when provisioning fails, carries the same message in its warning, and a reincarnation that fails for either reason records it. Through the Hub, the other 400 `validation_error` rows are relayed as 400 `validation_error` with the broker's text. The 409 row still surfaces as a failed dispatch (502 `runtime_error`) that includes the broker's text.

There is no fallback: a failed mapping or discovery never runs the pod with the emulator or with the pod's default identity.

**Per-broker default service accounts.** A project that runs agents on both Kubernetes and other Runtime Brokers can set a default service account for each Runtime Broker (**Project Settings > Configuration > Auth & Security > Per Runtime Broker default service accounts**, or `defaultGCPIdentityServiceAccountIDByBroker` in the project settings API). Pick a GSA that has a mapping on that Runtime Broker. Agents created on that Runtime Broker with no explicit identity then default to it, instead of a broader project default that has no Workload Identity binding. See [Per-Broker Default Service Accounts](/scion/hosted/ha/permissions/#per-broker-default-service-accounts).

**Early warning for unmapped service accounts.** The Hub warns, before any dispatch, about a GSA a project's agents can be assigned that no Kubernetes broker profile of the project maps. That covers the project's own service accounts and the hub-scoped ones. The warning appears on:

- registering, minting, or verifying a project service account (the response's `warnings` field, printed to stderr by `scion project service-accounts add`, `mint`, and `verify`),
- listing the project's service accounts (`warnings` in the list response, printed by `scion project service-accounts list`); with `includeHubScoped=true` the hub-scoped accounts in the list are checked against the project's profiles too,
- the `gcp-sa-mappings` check of `scion doctor`.

Hub-scoped service accounts are also checked on the hub-scope routes, which have no project: registering or minting one, verifying it through `POST /api/v1/gcp-service-accounts/<id>/verify`, and listing with `scope=hub`. There the warning says the GSA is not mapped on any Kubernetes broker profile of the hub, checking every broker on the hub. The Hub reuses that hub-wide check for up to 30 seconds, so a mapping change can take that long to show on these routes.

It is only a warning: it never fails a request, and an unmapped GSA is fine if it is never assigned on a Kubernetes profile. The warning uses the same rule as the per-account status view and the Hub's pre-dispatch `identity_not_mapped` refusal: a profile counts as not mapping the GSA only when its runtime type is Kubernetes (`kubernetes`, `k8s` or `remote`) and its stored report is complete, at the current report version, recent (stored or confirmed within the last 15 minutes), and does not list the GSA as ambiguous. A profile that does not meet all of these is unknown. The warning is shown only when at least one profile is known not to map the GSA and no profile maps it. It is not shown when the brokers checked have no Kubernetes profile, or when every profile is unknown. For the other identity error codes (`identity_not_verified`, `identity_default_invalid`, `identity_assign_denied`) see [Identity Error Codes](/scion/hosted/ha/permissions/#identity-error-codes).

Where the Hub gets the mappings from:

- **A broker in the same process as the Hub** (the embedded broker): the Hub reads its explicit mappings live, from the same global settings and database overlay the broker reads at dispatch, so a new or removed explicit mapping shows up right away. Discovered mappings and whether the report is current and complete come from the broker's stored report, as for a standalone broker. The pre-dispatch refusal reads only that stored report, so until the broker's next heartbeat refreshes it, the two can differ: a mapping just added to the settings is shown as mapped while the Hub can still refuse a dispatch for it, and a mapping just removed is shown as not mapped while the Hub leaves the dispatch to the broker, which refuses it.
- **A standalone broker**: it reports, for each Kubernetes profile, the GSAs that profile maps (its own `kubernetes_service_account_mappings` plus those of the runtime entry it selects, with the runtime type taken from the entry's `type`, so a custom entry key with `type: kubernetes` counts). It sends them when it joins and on its heartbeat: on the first heartbeat after the broker starts, whenever the mappings change, and every 10 minutes even when unchanged. A mapping edit therefore shows up within a heartbeat or two without restarting or re-registering the broker. This also covers brokers registered before this report existed. If a broker's last Kubernetes profile changes to another runtime, its heartbeat no longer carries a report, so run `scion broker register --force` on that broker to clear the old one. A broker version that predates the report counts as unknown. A broker that cannot read its settings keeps its last report, or counts as unknown if it never reported. A profile counted as unknown produces no warning on its own; when other profiles are known not to map the GSA, the warning says how many profiles could not be checked.

The warning says a profile maps the GSA, not that the Workload Identity binding works: the Hub cannot see the KSA annotation or the IAM binding.

#### passthrough

`passthrough` is unchanged on Kubernetes. Scion sets no metadata override, and the pod uses whatever identity the cluster provides: the node's service account, or a KSA bound through Workload Identity that you set up yourself (for example with `serviceAccountName`, as in [GKE Workload Identity](#gke-workload-identity)). Identity is assigned out of band, so Scion does not check which GSA the pod ends up with. An explicit per-agent `passthrough` request goes through the Hub's [passthrough authorization checks](/scion/hosted/ha/permissions/#hub-default-gcp-identity). Use `assign` when you want the Hub to control which GSA an agent gets.

The pod is created with `automountServiceAccountToken: false`, so no Kubernetes API token is mounted. GCP identity through Workload Identity does not depend on that token. See [Agent pod identity](#agent-pod-identity).

#### Example: assign on GKE

Broker global settings (`~/.scion/settings.yaml` on the broker host, or, for a broker in the same process as a database-backed Hub, the equivalent `runtimes` and `profiles` in the Hub database):

```yaml
runtimes:
  k8s:
    type: kubernetes
    namespace: scion-agents
    gke: true
    kubernetes_service_account_mappings:
      agent-worker@my-project.iam.gserviceaccount.com: agent-worker-ksa
      agent-reader@my-project.iam.gserviceaccount.com: agent-reader-ksa
  k8s-team:
    type: kubernetes
    namespace: team-agents
    gke: true
    kubernetes_service_account_mappings:
      agent-worker@my-project.iam.gserviceaccount.com: team-worker-ksa

profiles:
  default:
    runtime: k8s
  restricted:
    runtime: k8s
    kubernetes_service_account_mappings:
      # Overrides the runtime entry for this GSA only.
      agent-worker@my-project.iam.gserviceaccount.com: agent-worker-restricted-ksa
  team:
    runtime: k8s-team
```

With this file:

- An agent on profile `default` assigned `agent-worker@my-project.iam.gserviceaccount.com` runs in namespace `scion-agents` as KSA `agent-worker-ksa`.
- On profile `restricted`, the same GSA runs as `agent-worker-restricted-ksa` in `scion-agents`, and `agent-reader@...` still runs as `agent-reader-ksa` from the runtime entry.
- On profile `team`, the same GSA runs as `team-worker-ksa` in `team-agents`. `agent-reader@...` has no mapping there, so the broker looks in `team-agents` for a KSA annotated with that GSA. If there is exactly one, the pod runs as it; otherwise the dispatch fails with the "no Kubernetes ServiceAccount mapped" error.

Each KSA must exist in its namespace, carry the `iam.gke.io/gcp-service-account` annotation for its GSA, and hold the `roles/iam.workloadIdentityUser` binding for that namespace and name. The GSA itself is chosen on the Hub as usual: register it with the Hub, either to a project (`scion project service-accounts add`) or at hub scope (`scion service-accounts add --global`), then assign it per agent with `scion start <agent> --service-account <id>`, or as a project or hub default with mode `assign`.

#### Troubleshooting

- **A `block` agent's pod stays `Pending`.** No node carries `iam.gke.io/gke-metadata-server-enabled: "true"`. Enable Workload Identity on a node pool that can run agent pods.
- **A `block` agent can still call Google APIs.** Something grants its KSA a role: check the IAM preconditions under **block** above, including namespace-, cluster- and pool-wide principal sets.
- **`no Kubernetes ServiceAccount mapped for "<gsa>"`.** Check the result of the annotation lookup: the text in parentheses in the broker's error and log, or the extra sentence (and the `kubernetesServiceAccountDiscovery` detail) in the Hub's error. No match (`found no ServiceAccount`) means no KSA in that namespace carries the annotation: annotate the KSA, or add a mapping. A failed list means the runtime entry's Kubernetes identity cannot list ServiceAccounts: grant it `list` on `serviceaccounts` in that namespace, or add a mapping. The broker log has the API server's error. To add a mapping, add the GSA, in lowercase, to `kubernetes_service_account_mappings` on the runtime entry or profile the dispatch selects, in the broker's global settings. For a broker in the same process as a database-backed Hub, editing only `settings.yaml` after first boot has no effect. Check the broker log for a warning that the mapping was found in a project's `settings.yaml` instead.
- **`more than one Kubernetes ServiceAccount ... is annotated`.** Several KSAs in the namespace carry the GSA's annotation. Add a mapping for the GSA to choose one, or remove the extra annotations.
- **The pod is not created, and the error names the ServiceAccount.** The mapped KSA does not exist in the namespace the runtime entry resolves to. Create it there.
- **The pod runs, but GCP calls fail with authentication or permission errors.** Check the KSA annotation, the `roles/iam.workloadIdentityUser` binding (the member must name the same namespace and KSA), that the node pool uses `GKE_METADATA`, and that the GSA itself holds the roles the agent needs.
- **`resolves namespace ... in the project's settings` or `sets context ...`.** A project's `settings.yaml` overrides `runtimes.<entry>.namespace` or `.context` for the selected entry. Remove the override, or select another runtime entry.
- **409 `was resolved for ...` on start or restart.** The Runtime Broker instance or runtime target changed after the agent's identity was resolved: start the agent on that instance and target, or recreate it.
- **The agent shows the emulator variables (`GCE_METADATA_HOST`).** The agent did not run on the Kubernetes runtime. Check which profile the dispatch resolved to.

#### Bucket access and diagnosing 403 errors

Three different identities can access Google Cloud Storage (GCS) in a Kubernetes deployment. Grant permissions only to the specific identity that makes the failing call—never grant agent IAM roles to the Hub or Runtime Broker identity, or vice versa:

| Operation | Identity that calls GCS | How to check its identity |
| :--- | :--- | :--- |
| Hub template, artifact, and workspace-exchange storage | The **Hub pod's** GCP identity (its Kubernetes ServiceAccount + Workload Identity binding) | Inspect the Hub deployment's `serviceAccountName` and its `iam.gke.io/gcp-service-account` annotation; check Hub logs for `403` hints. |
| Runtime Broker workspace bootstrap or sync (`downloadWorkspaceFromGCS`, `SyncFromGCS`/`SyncToGCS`) | The **Runtime Broker pod's** GCP identity | Inspect the Runtime Broker pod's `serviceAccountName` and its `iam.gke.io/gcp-service-account` annotation, or run `scion doctor` inside the Runtime Broker pod (`gcp-identity` check reports the doctor pod's own identity). |
| Agent pod reads or writes GCS (GCS FUSE CSI volumes, `gsutil`, `gcloud`, or GCP SDK calls inside the pod) | The **agent pod's** GCP identity (its mapped/discovered KSA in `assign` mode, or its configured/`default` KSA in `passthrough` mode) | Privileged viewers (project owners, project admins, hub admins, and super-admins) can inspect the resolved namespace, Kubernetes ServiceAccount, and `iam.gke.io/gcp-service-account` annotation on the agent's **Agent Detail → Configuration → GCP Identity** card (from `effectiveConfig.kubernetesIdentity` on `GET /api/v1/agents/{id}`; omitted server-side for non-privileged viewers and list/event endpoints). You can also run `sciontool doctor` inside the agent pod (in `passthrough` mode, including GKE Workload Identity `assign` pods, it probes the link-local metadata server for the pod's own identity without requesting tokens), or inspect the pod's `spec.serviceAccountName` and that ServiceAccount's `iam.gke.io/gcp-service-account` annotation. |

When a GCS or GCP call fails with HTTP `403 Permission Denied`:

1. **Identify which process failed.** If agent creation fails with a Hub `runtime_error` whose `details.cause` is `gcp_permission_denied`, the Runtime Broker's GCS call failed (check the Runtime Broker logs for `gcp_403_hint`; raw bucket, object, and service account details are kept out of client responses). If a command or harness inside a running agent pod gets `403`, the agent pod's own identity lacked access.
2. **Verify the exact identity that pod runs as.** On GKE with Workload Identity, an unannotated Kubernetes ServiceAccount presents the Workload Identity Federation pool name (`<PROJECT_ID>.svc.id.goog`) on the metadata server's `.../email` endpoint rather than a Google service account email; in IAM policies, that KSA is identified by `serviceAccount:<PROJECT_ID>.svc.id.goog[<NAMESPACE>/<KSA>]` (or `principal://iam.googleapis.com/projects/<PROJECT_NUMBER>/locations/global/workloadIdentityPools/<PROJECT_ID>.svc.id.goog/subject/ns/<NAMESPACE>/sa/<KSA>`).
3. **Verify all three Workload Identity links for that identity:**
   - The Kubernetes ServiceAccount exists in the pod's namespace and carries `iam.gke.io/gcp-service-account: <GSA email>` (when using GSA impersonation).
   - The GSA's IAM policy grants `roles/iam.workloadIdentityUser` to `serviceAccount:<CLUSTER_PROJECT>.svc.id.goog[<NAMESPACE>/<KSA>]`.
   - The GSA (or Workload Identity Federation principal) holds the required IAM role on the target bucket (for example `roles/storage.objectViewer` for read-only bucket access, or `roles/storage.objectUser` for read/write).

   > **Warning (`block`-mode namespaces):** Never add an `iam.gke.io/gcp-service-account` annotation, grant bucket or other IAM roles, or bind `roles/iam.workloadIdentityUser` (or `roles/iam.serviceAccountTokenCreator`) to the namespace's `default` KSA or to `kubernetes_block_service_account` when `block`-mode pods share the namespace. As documented in **IAM preconditions for zero privilege** under [`block`](#block), `block`-mode pods rely on that KSA having no `iam.gke.io/gcp-service-account` annotation, no IAM role grants (directly or via namespace-, cluster-, or pool-wide principal sets), and no GSA impersonation bindings. Use a dedicated KSA or `assign` mode for pods that need bucket access.

### Slow Pod Starts and Asynchronous Create

Starting an agent pod can take several minutes when the cluster has to add a node first, for example a GKE Autopilot cold start followed by a multi-minute image pull. A synchronous Hub create is bounded by the CLI's 30-second HTTP timeout and the Hub's `write_timeout`, so it is not suited to these starts.

Asynchronous agent create is always on. Raise the launch budget above your slowest expected start:

```yaml
server:
  hub:
    launch_timeout: "15m"   # default 5m
```

`launch_timeout` is read only at Hub startup, so restart the Hub after changing it. It also bounds asynchronous starts of existing agents (see [Asynchronous agent start](/scion/reference/server-config/#asynchronous-agent-start)). The Hub, the Runtime Broker, and the CLI must all run a version that includes asynchronous create. With an older broker the Hub falls back to the synchronous create. `scion start` waits for the agent by default; if the wait ends first, the agent still comes up unless the launch reaches `launch_timeout`. While the agent's Pod is `Pending` (waiting for a node, pulling its image or running init containers), the Runtime Broker reports the agent as `starting`, not `running`, so the launch stays active until the container starts and `launch_timeout` still applies. A container image pull failure (`ErrImagePull` or `ImagePullBackOff`) ends the launch at once with `image_pull_failed`. A pull failure for an [image volume](#image-volumes) uses `volume_mount_failed` instead. An NFS volume that cannot be mounted ends it with `volume_mount_failed` (see [NFS volume mount failures](#nfs-volume-mount-failures)). An NFS volume that is mounted but not usable from the agent container ends it with `volume_unhealthy` (see [NFS volume health check](#nfs-volume-health-check)). See [Asynchronous agent create](/scion/reference/server-config/#asynchronous-agent-create) for the details.

A broker pod that stops during a launch reports it failed with `broker_restarted`. The [Hub chart](/scion/hosted/ha/helm/) sets `terminationGracePeriodSeconds: 45` on its combined Hub and broker pod so that report fits in the shutdown; set the same on broker pods you deploy another way. The chart keeps the broker home on an `emptyDir`, so after a crash or a pod replacement the Hub ends the launches in progress as `broker_lost` (or `launch_timeout`), and `scion delete` removes what they left behind. To recover those launches instead, point `server.broker.state_dir` at a persistent local volume. See [Broker restarts during a launch](/scion/reference/server-config/#asynchronous-agent-create).

## Architecture & Security

### Native Client & In-Cluster Authentication
Scion communicates directly with the Kubernetes API using the native Go client, providing high-performance `exec` and `attach` streams without relying on external binaries. If Scion is running inside a Kubernetes cluster (e.g., as a Scion Hub deployment), it automatically detects and uses the in-cluster service account tokens for authentication.

### Pod Security Hardening
To ensure secure execution, Scion enforces the following pod security policies automatically:
- **Non-Root Execution**: Agent pods run as the unprivileged `scion` user (UID `1000`). `project_storage.nfs.uid` is ignored on Kubernetes; when it is set to a value other than `1000`, the broker logs a warning.
- **Environment Injection**: Standard environmental variables like `HOME` (`/home/scion`), `USER` (`scion`), and `LOGNAME` (`scion`) are explicitly injected to prevent sandbox escapes and ensure consistent toolchain behavior.
- **No Kubernetes API Token**: Agent pods are created with `automountServiceAccountToken: false` in every GCP identity mode. See [Agent pod identity](#agent-pod-identity).

### Agent pod identity

Agent pods are created with `automountServiceAccountToken: false` in every GCP identity mode, so no Kubernetes API token is mounted in the pod. Nothing in Scion uses that token from inside the pod. The pod keeps its ServiceAccount, and GCP identity through Workload Identity does not depend on the token.

The agent's Google service account should hold no `container.*` IAM roles. Agent pods in GCP identity mode `passthrough` should run on Workload Identity node pools.

Pods are immutable, so the setting applies from each agent's next start. An agent that was already running when the Runtime Broker was upgraded keeps its current pod until it is restarted. Restart running agents to apply the setting to them.

To list agent pods that do not have `automountServiceAccountToken: false` across all namespaces, run this with your own cluster credentials:

```bash
kubectl get pods -A -o jsonpath='{range .items[*]}{.metadata.namespace}/{.metadata.name}{"\t"}{.spec.automountServiceAccountToken}{"\t"}{.spec.containers[*].name}{"\n"}{end}' \
  | awk -F'\t' '$3 ~ /(^| )agent( |$)/ && $2 != "false"'
```

It selects pods by their container name, `agent`, not by label. An empty second column means the field is unset. It can also list pods outside Scion that have a container named `agent`, so check each one by name.

## Reliability & Auto-Recovery

### Terminal Pod State Reconciliation
Scion's Kubernetes runtime actively monitors pod phases and reconciles terminal states (e.g., `Failed`, `Evicted`, or unexpectedly `Succeeded`). This active reconciliation improves auto-recovery, ensuring that failed agents are properly cleaned up and rescheduled if necessary.

### GKE Autopilot Auto-Detection
When running on GKE Autopilot, Scion automatically detects the environment and applies the correct scheduling tolerations required by Autopilot to seamlessly provision workloads without manual node selector configuration.

### Exec Readiness on New Nodes
On a node that has just scaled up from zero, such as on GKE Autopilot, the API server's exec tunnel to the kubelet can take tens of seconds to come up after the container starts. Before its first exec into a new pod, the runtime probes the tunnel and retries transient failures (for example, `error dialing backend: No agent available`) with exponential backoff for up to about 90 seconds. If the tunnel still is not ready, the start fails with `pod exec tunnel not ready`.

## Support Matrix

### Volume Types

| Volume Type | Status | Notes |
|---|---|---|
| EmptyDir (workspace) | Supported | Default workspace volume, always created. Contents are lost when the Pod stops (see [Empty-per-agent workspaces](#empty-per-agent-workspaces)) |
| GCS FUSE CSI | Supported | Requires `gcsfuse.csi.storage.gke.io` CSI driver; GKE only |
| OCI image (`type: image`) | Experimental, off by default | Scion generates a read-only `image` volume in the PodSpec. [Check admission and node support](#image-volumes) before use. |
| Local/bind-mount | Not supported | Logged as warning, skipped. Use tar sync instead |
| PersistentVolumeClaim | Supported | Used for the NFS-backed shared `project_storage` backend when `nfs.shares[0].pv_name` names a pre-provisioned PV/PVC (for example, Filestore-backed). See [NFS workspace export requirements](#nfs-workspace-export-requirements) |
| NFS (inline) | Supported | Used for the NFS-backed shared `project_storage` backend when the share has no `pv_name`: one inline `nfs` volume per directory, with no NFS mount options. See [Inline NFS volumes](#inline-nfs-volumes-no-pv_name) |

### Image volumes

Use `type: image` to mount your own OCI bundle in the `agent` container without rebuilding the agent image. Scion does not run the bundle's entrypoint, change `PATH` or verify signatures.

- **Cluster and nodes:** [Kubernetes image volumes](https://kubernetes.io/docs/concepts/storage/volumes/#image) are beta and enabled by default in 1.35, and stable in 1.36. The node's container runtime must also support image volumes.
- **Admission:** [GKE Autopilot](https://docs.cloud.google.com/kubernetes-engine/docs/concepts/autopilot-security) allows `image` volumes starting at `1.37.2-gke.1042000`. This minimum does not apply to GKE Standard. The documented [Restricted volume allowlist](https://kubernetes.io/docs/concepts/security/pod-security-standards/#restricted) omits `image`. Check the policies enforced in the target namespace.

Have a Hub admin enable [the server experiment](/scion/reference/experiments/#server-experiments-with-notes) with `scion hub experiments enable broker.k8s_oci_image_volumes`. The Runtime Broker refuses starts and restarts that request an image volume unless the Hub enables it for that dispatch. On hosted servers, only [operator-controlled sources](/scion/reference/orchestrator-settings/#volumes-in-agent-config-on-a-hosted-server) can declare image volumes, even with the experiment enabled.

This example in global `settings.yaml` puts the mounted CLI directly on the workload's `PATH`. Substitute your own images. If your agent image provides a wrapper, keep the wrapper first on `PATH` instead and have it run the mounted executable by absolute path.

```yaml
harness_configs:
  claude-enterprise:
    harness: claude
    image: us-docker.pkg.dev/my-org/stacks/go-python-base:2026.12
    volumes:
      - type: image
        source: us-docker.pkg.dev/my-org/cli-bundles/claude-cli:v2.1.x
        target: /opt/scion-harness
        read_only: true
        # Optional: Always | IfNotPresent | Never (defaults to K8s/harness pull policy)
        pull_policy: IfNotPresent
    env:
      PATH: "/opt/scion-harness/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
```

- **Mount:** Set `source` to an image reference and `target` to a unique absolute path. Scion rejects `..` segments, `/`, `/workspace`, runtime control paths (`/run/scion`, `/scion-volumes`, `/tmp`, and agent `$HOME`), and parent paths of other pod mounts. `read_only` defaults to `true`; explicit `false` is rejected.
- **Pull policy:** Only `type: image` accepts `pull_policy`. If omitted, it inherits the [agent container's resolved pull policy](/scion/reference/settings-precedence/#container-image-and-kubernetes-image-pull-policy--a-separate-chain-from-b1), including the harness's `image_pull_policy`. Scion defaults to `IfNotPresent` if neither is set.
- **Registry:** `source` follows the agent image's digest and tag rules and the operator's [`image_registry`](/scion/reference/settings-precedence/#image-registry-order) rewrite for short names. For a short name without a registry hostname (no `.` or `:` in the first segment, such as `my-org/cli-bundle:v2.1`), `image_registry` rewrites using only the basename (`cli-bundle:v2.1`), matching `container.Image`; use a fully qualified reference to preserve intermediate path segments. Scion preserves pinned digests and checks both resolved references against [`agent_policy.allowed_image_prefixes`](/scion/reference/orchestrator-settings/#agent-policy-agent_policy) when set. For reproducibility, pin the bundle with `@sha256:` and 64 lowercase hex digits. Verify signatures separately.
- **Private bundles:** Kubernetes uses the Pod's `imagePullSecrets` for both the container and the bundle, including secrets inherited from its ServiceAccount. Scion adds no per-volume credential setting.

#### Verify a harness bundle

Test each harness on each agent image you plan to use. A Pod can be ready even if the harness fails during provisioning.

1. Start an agent through the Hub with the intended authentication method. Check the admitted Pod's image volume reference and read-only mount. Confirm the [pre-start version check](/scion/reference/harness-settings/#cli-discovery-in-pre-start-hooks) succeeds if the harness runs one.
2. As the non-root agent, read a bundled file and confirm a write fails. A readable mount may be `noexec`. For the example above, compare `command -v claude`, `claude --version` and `/opt/scion-harness/bin/claude --version`. If you use a wrapper, the first command should locate the wrapper and both version commands should agree.
3. Run a small task through Scion and check its result. For native executables, check the agent image's architecture and shared libraries. For package-based CLIs such as Codex or Gemini CLI, check the interpreter, dependencies and launcher links from the workspace. Keep caches and session files outside the mount.
4. Keep the first agent running. Change only the bundle digest and start a second agent. Check that the agent image digest is unchanged and each agent reports its expected CLI version. To test rollback, restore the original bundle digest and start a third agent.

**Troubleshooting:** Check the launch code and reason. For kubelet failures, also inspect the Pod's Events.

| Code | Reason | What to check |
|---|---|---|
| `unsupported_volume_type` | — | Select Kubernetes or remove the volume. |
| `container_config` | `ImageVolumeRejected` | The API rejected the volume. Check the cluster version and admission policy. |
| `volume_mount_failed` | `ImageVolumeMountFailed` | Check node runtime support and the mount target. |
| `volume_mount_failed` | `ImageVolumePullFailed` | Check the resolved reference, pull policy and registry credentials. |

If mounting or execution is prohibited, use an approved agent image containing the tool instead. Do not relax policy.

### NFS Workspace Export Requirements

With `project_storage.backend: nfs` (or the deprecated `workspace_storage.backend: nfs`) and a `pv_name` on the share, each project's workspace is mounted into the agent Pod from the shared volume at the subPath `<subpath_root>/<project-id>/workspace` (`subpath_root` defaults to `projects`). The project's shared directories are mounted from the same volume at `<subpath_root>/<project-id>/shared-dirs/<name>`. In shared-plain and worktree-per-agent modes, the workspace provisioning init container (and only that container) also mounts the project's provisioning state directory, `<subpath_root>/<project-id>/provision`, at `/scion-provision`. It holds the provisioning sentinel (`.scion-provisioned`) and the per-project provisioning lock, so neither is visible in the workspace. These directories have to exist before the Pod starts. How they get created depends on whether the Runtime Broker that creates the Pod has the export mounted at `project_storage.nfs.mount_root/<share id>`:

- **Runtime Broker has the export mounted (recommended).** Before it creates the Pod, the Runtime Broker creates the workspace directory, the provisioning state directory and each of those shared directories itself, the same way it creates shared-directory leaves: missing parent directories get mode `2755`, and each new leaf directory gets mode `2775` (setgid) with a default ACL that gives the group write access. When the Hub or Runtime Broker runs as root and creates a new workspace or shared-directory leaf on the shared export, it `fchown`s that newly created leaf to `project_storage.nfs.uid` and `project_storage.nfs.gid` before applying `2775` and the default ACL (intermediate directories, `<subpath_root>/<project-id>/.scion`, and `<subpath_root>/<project-id>/provision` remain owned by the creator). Existing directories and their contents are left as they are. For this to help on exports that map root or all users to an anonymous user, the Runtime Broker's writes must not be mapped to an anonymous user that cannot write in `<subpath_root>/<project-id>`. If the Runtime Broker is not allowed to create a directory (permission denied or a read-only mount, for example a Runtime Broker that does not run as root where `<subpath_root>/<project-id>` is owned by root), it logs a warning and leaves that directory to the kubelet, as described in the next item. If the path cannot be used at all (a symlink or a regular file where a directory should be, or an export mount path that is not a directory), agent create fails straight away with an error that names the export requirement, rather than timing out while the Pod waits.
- **Runtime Broker does not have the export mounted.** The kubelet creates the directories when the Pod starts. This only works on exports that let root create directories (`no_root_squash`, the Filestore default). On exports that map root to an anonymous user (`root_squash` or `all_squash`), the kubelet's mkdir is denied and the Pod stays in `CreateContainerConfigError` ("failed to create subPath directory for volumeMount workspace"). Mount the export on the Runtime Broker host, or use `no_root_squash`.

When the kubelet created the provisioning state directory, the provisioning init container gives it to the agent runtime uid and `project_storage.nfs.gid` with mode `2775`. It does the same to a directory the Runtime Broker created whenever any other directory of the Pod was left to the kubelet. A Runtime Broker outside that group can still see whether the sentinel exists. A Runtime Broker that cannot write there cannot take the provisioning lock, so it leaves a deleted agent's worktree in place and logs why.

**Root-squashed exports.** The provisioning init container runs as root and chowns what it creates or clones to uid `1000` (the agent runtime uid) and `project_storage.nfs.gid`. On an export that maps root to an anonymous user (`root_squash` or `all_squash`), the server refuses these chowns with `EPERM`. A refused chown is not an error when the entry already has that owner, so such an export works when it maps root to `anonuid=1000` and `anongid=<project_storage.nfs.gid>`. Leave `project_storage.nfs.uid` unset or set it to `1000`: a Hub or Runtime Broker that runs as root gives each new leaf it creates to `project_storage.nfs.uid`, and on such an export the init container cannot change that owner. With the default `anonuid=65534`, new entries are owned by `65534`, the chown check fails and the agent does not start. The Runtime Broker still has to mount the export, as described above. See [Shared Project Storage](/scion/hosted/ha/shared-project-storage/) for worked examples of canonical-writer exports and per-host UID/GID alignment.

The provisioning state directory is the only place the sentinel and the provisioning lock are kept. Nothing reads, writes or locks `.scion-provisioned` or `.scion-provision.lock` in the workspace root. Every open of the state directory removes old lock entries left there (never the live lock).

#### Upgrading from releases that kept the sentinel in the workspace

Releases before the provisioning state directory kept `.scion-provisioned` and the provisioning lock in the workspace root. When you upgrade:

- **Existing workspaces are promoted at Hub start.** The Hub mounts the share, so on every start it checks each project tree. For a workspace whose only sentinel is `.scion-provisioned` in the workspace root, it creates the sentinel in the state directory under the project's provisioning lock, removes the workspace-root file and its `/.scion-provisioned` line from `.git/info/exclude`, and removes workspace-root lock entries older than twice the lock's stale threshold. A live workspace-root lock is never removed. Each project it changes gets one log line (`provisioning state promotion`). The step does nothing for a project with nothing to promote, so it is safe on every start. After it, the next agent start of a promoted project does no clone and no recursive chown, including worktree-per-agent projects whose agents already have worktrees.
  - A workspace brought in by the project storage migration is promoted right after the migration run, for every project whose workspace the run moved or copied, so no Hub restart is needed before its agents start. The run's log shows one `provisioning state promotion` line per such project.
  - The promotion runs at every Hub start, not only at the first one after the upgrade. A regular `.scion-provisioned` file in a workspace root whose state directory has no sentinel is promoted whenever it is found, including one created after the upgrade.
  - The lock-entry cleanup removes only entries whose names start with `.scion-provision.lock.`, never the live `.scion-provision.lock` and nothing else in the workspace. Each such entry is removed as a whole (a directory together with its contents), and a symbolic link is removed itself, never its target.
- **Agent images from before the provisioning state directory must be rebuilt.** The provisioning init container runs the agent's own image. An older `sciontool` looks for the sentinel and takes its lock in the workspace root only, so it treats every workspace as unprovisioned: it provisions again on every Pod start (an existing clone is reused, but the whole workspace is chowned recursively each time), writes `.scion-provisioned` back into the workspace root, and does not wait for a newer Pod's provisioning. Make sure every agent of the project runs an image from a release that includes the provisioning state directory.
- **Pods built by an older Runtime Broker fail provisioning until the broker is upgraded.** Such a Pod has no provisioning state directory mount (`SCION_PROVISION_STATE_DIR` is not set). In shared-plain and worktree-per-agent modes, a current `sciontool` then fails the init container with "this pod has no provisioning state directory; the runtime broker must be upgraded" and creates nothing. Upgrade the Runtime Broker. Clone-per-agent and empty-per-agent keep their sentinel in the agent directory and are not affected.
- **Workspace-root entries the promotion does not remove** (a live lock, or entries a still-running older image writes again) count as workspace content. A workspace that is not yet cloned and holds one of them is refused at its first provisioning, with the entries named. Remove them, and start the agent again.

`mount_root/<share id>` must be the mounted export itself, not a parent of the mount point or an ordinary directory. The Runtime Broker treats it as the export once it exists: if the export is not actually mounted there, the directories are created on the Runtime Broker host's local disk, and the Pod still depends on the kubelet creating them on the export. On a verify-only Runtime Broker (whose default runtime is Kubernetes or Cloud Run, so the platform mounts the export into agent pods), an exact `/proc/mounts` `server:export` string match is advisory (logged as a warning and reported in health when the container's mount source differs in form, such as hostname vs IP or a trailing slash), and Kubernetes and Cloud Run agent dispatches are not gated on host `nosuid,nodev` flags (unlike local-container runtimes such as Docker, Podman and Apple `container`, which require `nosuid,nodev` on the host NFS mount and any submounts before create, start and restart and return `503 nfs_unavailable` when either flag is missing; see [NFS mounts on the Runtime Broker](/scion/reference/server-config/#nfs-mounts-on-the-runtime-broker)). On a verify-only Runtime Broker, shared-storage dispatches are admitted when `<mount_root>/<share id>/<subpath_root>` is a visible directory (`503 project_storage_unavailable` when absent) and `<subpath_root>/<project-id>/.scion/project-id` matches the dispatched project (`409` on mismatch).

#### Inline NFS volumes (no pv_name)

When `nfs.shares[0].pv_name` is not set, agent Pods mount the share inline instead of through a PersistentVolumeClaim. Each directory the Pod uses (the workspace or the agent's own directory, the provisioning state directory, each shared directory, and in worktree-per-agent mode the `.git` directory and the worktree) is its own `nfs` volume of that directory's server path, `<export>/<subpath_root>/<project-id>/...`, mounted with no subPath. The workspace's `.scion` entry is mounted read-only from the workspace volume by the subPath `.scion`, so the node resolves it within that volume. No container gets the whole export or the project directory. The containers see the same paths as with a claim. The agent runtime logs `k8s NFS volumes: inline, by server path; no mount options` at startup.

Inline volumes carry **no NFS mount options**: there is no `nconnect`, and the NFS version is negotiated between the node and the server. `project_storage.nfs.mount_options` applies only to host mounts. Inline volumes take no NFS mount options at all (for example `sec=krb5`, `sec=krb5i` or `sec=krb5p`, `xprtsec=tls`, `nosuid` or `nodev`); to get mount options in agent Pods, create a PersistentVolume with the options you need in its `mountOptions`, create a corresponding PersistentVolumeClaim, and set `pv_name` to the claim's name.

**Requirement: the Runtime Broker mounts the export, writable.** An inline volume names a directory that must exist before the Pod starts, and the kubelet does not create it. The Runtime Broker creates every one of these directories itself, so:

- Mount the share's export (`<server>:<export>`) on the Runtime Broker at `project_storage.nfs.mount_root/<share id>`, the path the storage layout uses. In the Helm chart, the hub Pod (which runs the Runtime Broker) already mounts it there.
- The Runtime Broker's writes must not be mapped to an anonymous user that cannot write in `<subpath_root>/<project-id>` (check the export's `root_squash`/`all_squash` settings against the user the Runtime Broker runs as).
- Directory modes are as described above: missing parents get `2755`, and new directories get `2775` (setgid) with a default ACL that gives the group write access.
- The export holds only regular files and directories (no device files); to specify mount options, use `pv_name` with a PersistentVolume.

If the export is not mounted on the Runtime Broker, or the Runtime Broker is not allowed to create a directory, the agent start is refused before the Pod is created. A missing export mount is refused as a project storage share the Runtime Broker cannot see: the client gets a fixed text that says to make the share available, writable, in the Runtime Broker's container at its configured mount point, and the Runtime Broker log names the path. For a directory the Runtime Broker may not create, the Runtime Broker log names the directory and says to mount the export writably. With a `pv_name`, a directory the Runtime Broker is not allowed to create is still left to the kubelet, as described above. `scion doctor` reports a missing export mount as a failure when the default runtime is Kubernetes and the share has no `pv_name`.

Also refused in inline mode, with a message that says what to change:

- agents with NFS homes (`project_storage.homes: nfs`). Set `pv_name` to use them.
- shared directories on the deprecated split `shared_dir_storage` export, which still need that share's `pv_name`.

On exports that map root or all users to an anonymous user, the workspace provisioning init container cannot change file ownership, because the NFS server decides ownership changes. When the Runtime Broker created all of these directories, or found them already in place with setgid and group write (for example `2775`), the provisioning step tries to set ownership to the agent runtime uid (`1000`) and `project_storage.nfs.gid`, logs a warning if that is not allowed, and continues. If any of them already exists without setgid and group write (for example a root-owned `0755` directory left by an earlier kubelet mkdir), or was left to the kubelet, a failed ownership change still stops the Pod; fix that directory's group and mode on the export. Agents get access through the directories' group: set `project_storage.nfs.gid` to the group that owns `<subpath_root>/<project-id>` on the export (the agent Pod uses it as its `fsGroup`), so files created under the setgid directories stay writable by the agent.

#### NFS volume mount failures

If an NFS volume of the agent Pod cannot be mounted (a wrong or unreachable server, an export the nodes may not mount, or a path that does not exist), the start fails with `volume_mount_failed` in the `container_create` step instead of waiting for `launch_timeout`. While the Pod waits for its volumes, the Runtime Broker reads the Pod's Kubernetes Events (`FailedMount`, `FailedAttachVolume`) at most every 10 seconds. It fails the start once a failure on an inline NFS volume, or a configured NFS share claim (workspace, home or shared directory), has been seen for 60 seconds and has recurred. A failure that clears within that time does not fail the start. An inline volume is usually reported after about a minute; a claim-backed volume is reported when the kubelet gives up waiting for the Pod's volumes, after about two to four minutes. The Runtime Broker log names the volume, the share's server and path (or the claim) and a short cause; clients see only the code and the reason, for example `an agent volume could not be mounted (FailedMount)`. Without `list` on `events`, the start waits for `launch_timeout` as before, and that is logged once.

#### NFS volume health check

After the agent Pod is running, and before the agent starts, the Runtime Broker checks each NFS volume of the agent container from inside the container: the same volumes the mount failure check watches (inline NFS volumes and the configured NFS share claims). For each mount of such a volume it reads the container's mount table and checks that the volume is mounted, and that it is not mounted read-only where the Pod mounts it read-write. Then it opens the mount directory and checks that the agent's user can read it and, for a read-write mount, write to it, with each step answering within 10 seconds. The check runs `cd`, `test -r` and `test -w`; it reads no file contents and writes nothing to the share.

A volume mounted read-only by configuration (a `readOnly` volume mount, or a read-only NFS volume or claim source, such as a read-only shared directory) is checked only for being mounted and readable, never for writing.

A volume that fails three consecutive checks, 5 seconds apart, fails the start with `volume_unhealthy` in the `container_start` step, whatever the fault on each check; the reason reported is the one from the last check. A volume that passes any check is accepted. The Runtime Broker log names the volume, the share's server and path (or the claim) and a short remedy; clients see only the code and the reason, for example `an agent volume is mounted but not usable (ShareNotWritable)`. The reasons are `ShareNotMounted`, `ShareReadOnly`, `ShareNotVisible`, `ShareNotReadable`, `ShareNotWritable` and `ShareUnresponsive`. If the check itself cannot run (for example an exec error), the Runtime Broker logs a warning and the start continues. Starts, restarts, resumes and wakes all run the check.

The write check uses the NFS server's answer to an access check, so it does not catch:

- a server that answers the access check optimistically and refuses the write itself;
- a refusal that happens only when data is written, such as a full export or an exceeded quota;
- a stale file handle that appears only on a write.

#### Sharing Modes on the NFS Workspace

:::caution[Git projects sharing one repository are refused on Kubernetes]
The Kubernetes runtime refuses to start agents for git projects that share one repository across agents (`worktree-per-agent` or git-backed `shared-plain` on NFS) before creating a Pod, because it cannot give each agent a private, redacted `.git/config` on the shared export. Use `clone-per-agent` on Kubernetes (where each agent gets its own clone under `agents/<agent-name>/workspace`), or run `worktree-per-agent` and git-backed `shared-plain` projects on a local or Docker, Podman, or Apple Runtime Broker — noting that `worktree-per-agent` on Docker, Podman, or Apple `container` requires local `project_storage` (not `nfs`; those runtimes refuse `worktree-per-agent` on NFS with `412 unsupported_capability`); see [Git that Scion runs on the host](/scion/local/workspace/#git-that-scion-runs-on-the-host). Non-git `shared-plain` projects and `empty-per-agent` projects on NFS continue to work on Kubernetes. The Runtime Broker marks a `shared-plain` workspace non-git at each start only when the Hub records no git remote for the project and the workspace directory on the share is there and is not a git repository; otherwise the start is refused. The Runtime Broker computes `SCION_WORKSPACE_GIT` itself; a value set in settings, harness-config or project env is no longer honoured. Running `git init` in a non-git project's shared workspace therefore makes later Kubernetes starts of its agents refuse.
:::

How agents of a git-backed project use `<subpath_root>/<project-id>/workspace` depends on the project's sharing mode:

- **Worktree-per-agent.** Refused at start on Kubernetes today (see the caution above); the layout below is kept for reference. The workspace directory holds the project's shared checkout, and each agent gets its own git worktree at `<subpath_root>/<project-id>/workspace/worktrees/<agent-name>`, on the agent's branch: the branch given at create, used exactly as given (for example `feature/login`), otherwise the agent name. The provisioning init container clones the shared checkout on the project's first start, detaches its HEAD so that no branch is held by the shared checkout, and adds the agent's worktree with relative paths. It also sets `gc.auto 0` in the shared checkout and adds `worktrees/` to its `.git/info/exclude`. A shared checkout provisioned earlier in another mode keeps its files and current branch. The agent container mounts the shared `.git` at `/repo-root/.git` and its worktree at `/repo-root/worktrees/<agent-name>`, and starts in the worktree, the same layout as worktree-per-agent on Docker. When the shared checkout has already been provisioned, the broker creates the agent's empty worktree directory before the Pod starts, as described above for the workspace directory. Every agent Pod in this mode runs the provisioning init container; a per-project file lock in the provisioning state directory runs them one at a time, and a Pod waits up to the init container's provisioning timeout (5 minutes) for it, as long as a Pod that waits for the first clone to finish.
- **Shared-plain.** Refused at start on Kubernetes today (see the caution above); the layout below is kept for reference. Every agent mounts the workspace directory at `/workspace`. For a git-backed project, the provisioning init container clones the repository into it on the project's first start, so agents no longer start in an empty workspace; later agents reuse that checkout.
- **Clone-per-agent.** Each agent gets its own directory next to the workspace directory, `<subpath_root>/<project-id>/agents/<agent-name>`, and its own clone of the repository in `agents/<agent-name>/workspace`, described below. The project's workspace directory is not used.

Hub-managed projects without git that use **Empty-per-agent** (each agent gets its own private directory that starts empty) use the same agent directory as clone-per-agent, `<subpath_root>/<project-id>/agents/<agent-name>/workspace`, described below, but nothing is cloned into it. The project's workspace directory is not used. Without NFS workspace storage (including `gke-shared-volume`), see [Empty-per-agent workspaces](#empty-per-agent-workspaces) below.

Worktree-per-agent needs git 2.48 or later in the provisioning init container, in the agent images and on the broker. Worktrees with relative paths, which this mode adds, set a repository extension that older git versions cannot read, so once a project has one, older git can no longer use its shared checkout. With an older git in the init container, the agent's worktree directory is left empty instead, as described below for older images.

The provisioning init container runs as root, while the shared checkout and the worktrees belong to the agents' user (uid 1000, the Pod's user) or another broker's service account on shared storage. In both `shared-plain` and `worktree-per-agent` modes, its git commands trust the mounted workspace root and every directory under it (`<workspace>` and `<workspace>/*`, never `*`) in git's `safe.directory` setting for that run only, so git works in them regardless of tree owner. On startup, the agent container's `sciontool init` adds the same scoped `safe.directory` entries to the agent's global `~/.gitconfig` for its mounted workspace root (`/workspace`, `SCION_WORKSPACE_PATH`, or `/repo-root` when mounted) — never `*` and never writing to repository `.git/config`. Afterwards the provisioning init container sets the ownership of what it added or changed in this step (the agent's new worktree, its entry and branch under `.git`, `.git/config` and the agent's entry in the sharing registry) to that user and the group the provisioning step chowns to. A worktree that already exists is left as it is.

In shared-plain and worktree-per-agent modes, the provisioning init container clones private repositories with the project's git credential (`GITHUB_TOKEN`), the same one the agent container uses. It reads the credential from the agent's per-agent Secret (`scion-agent-<agent>`), and only the init container that clones gets it; a container that only waits for another Pod's clone does not. The credential is given to the clone command alone through a credential helper. It is not written to the clone URL, the remote in `.git/config`, the workspace or the provisioning state directory. For every Kubernetes agent, not only NFS ones, the agent container's `GITHUB_TOKEN` comes from that Secret; see [Git Credential](#git-credential). Without a configured git credential, the init container clones without one, as before.

Starting an agent in worktree-per-agent mode stops with an error that says what to do when:

- the branch name is not a valid git branch name.
- the agent's branch is checked out in the shared checkout. Switch the shared checkout to another branch or detach it (`git switch --detach`, run in the shared checkout), or start the agent with a different branch.
- the agent's branch is checked out in another agent's worktree. Start the agent with a different branch, or delete the agent that uses that worktree together with its files, on a broker that mounts the export (which removes the worktree). If no agent uses it any more, remove it (`git worktree remove worktrees/<agent-name>`, run in the shared checkout) and start the agent again.
- the agent's kept worktree is on a branch other than the one requested, for example when a new agent is created with the same name as an earlier one whose files were kept, and with another branch. Create the agent with the branch the kept worktree is on, or delete the agent together with its files and create it again with the new branch. This does not apply to a restart of the same agent: an agent that switched branches inside its own worktree is restarted with the branch it was created with, and its worktree is reused as it is.
- git's entry for the agent's existing worktree points to another directory. Move the directory out of the way, or delete the agent with its files, and start the agent again.

These errors name paths relative to the shared checkout, `<subpath_root>/<project-id>/workspace` on the export. If git has no entry for the agent's existing worktree any more (for example after a `git worktree prune` while the directory was missing), the directory is moved aside to `worktrees/.stale-<agent-name>-<suffix>`, with its files, and a new worktree is added. The moved directory's `.git` file is renamed to `.git.moved`, so the directory holds plain files and is no longer a worktree. Remove it once you no longer need its files.

Deleting an agent together with its files removes its worktree through the broker's mount of the export: under the same per-project lock as the provisioning init container, the worktree directory is renamed to `worktrees/.removing-<agent-name>-<suffix>` (its `.git` file renamed to `.git.moved`, as above) and git's entry for that worktree, and no other, is removed. Its files are then deleted in the background, without the lock. The broker waits up to 30 seconds for the lock; the steps under it are not cut short, and removing the worktree's git entry gets up to 2 minutes. A removal that stops partway leaves at most a `.removing-` directory, which does not stop an agent created again with the same name and is deleted by the next removal in that project. The broker must be able to delete files owned by the agents' user (uid 1000) on the export; otherwise each background delete fails with a warning, `.removing-` directories collect in `worktrees/`, and an operator has to remove them. The agent's branch is always kept, whatever the delete's branch option says, so an agent created again with the same name gets a fresh worktree on that branch. If the delete removed nothing, because the agent's files were kept or the export is not mounted on the broker, an agent created again with the same name reuses the existing worktree when the requested branch is the one the worktree is on, or the one it was created with; with another branch it stops with the error above. A failed removal is logged as a warning with the worktree's path and does not fail the delete.

Provisioning and removal change only git's entry for the agent's own worktree: before adding the worktree, provisioning removes a stale entry left at that path, and removal removes the entry of the worktree it moved aside. Neither runs `git worktree prune` in the shared checkout, so git's entries for other worktrees, including one an agent adds under `/tmp`, are left as they are. To add more worktrees from inside an agent, create them inside the agent's own worktree directory with `git worktree add --relative-paths`.

With an agent image whose provisioning init container only clones the shared checkout, the agent's worktree directory stays empty, and the agent container clones the repository into it on start. The agent still gets its own checkout, but as a separate clone rather than a worktree of the shared checkout. A later start with a newer image keeps that checkout as it is, and deleting the agent leaves it in place.

In clone-per-agent mode the agent container mounts `agents/<agent-name>/workspace` at `/workspace`, starts there, and clones the repository into it on its first start, with the agent's own credentials, the same way clone-per-agent works on Docker. The agent name must be an agent slug (lower-case letters, digits and dashes); otherwise starting the agent stops with an error. The broker creates `agents/<agent-name>` and the empty `workspace` directory in it before the Pod starts, both with the modes described above for the workspace directory (`2775` with a default ACL that gives the group write access), because the provisioning init container writes in `agents/<agent-name>` too. Every agent Pod in this mode runs the provisioning init container, which mounts `agents/<agent-name>` and does not clone: under a file lock in that directory it creates `workspace` if it is missing, sets the ownership of the `workspace` directory itself while it is empty, records the agent's branch in `agents/<agent-name>/.scion-agent-branch`, prepares the shared directories, and writes its sentinel in `agents/<agent-name>`. The lock, the branch record and the sentinel stay outside `workspace`, so the agent container finds it empty and clones into it. The agent's branch is the branch given at create, otherwise `scion/<agent-name>`, the same default as on Docker.

A restart reuses the agent's workspace as it is. Starting an agent whose kept workspace holds files and was created for another branch, for example a new agent created with the same name as an earlier one whose files were kept, stops with an error that names both branches: create the agent with the branch the kept workspace was created for, or delete the agent together with its files and create it again. A workspace that is still empty, for example after a failed clone, takes the requested branch. As for the clone step, a workspace that holds only `.scion`, `.scion-volumes` or `.agents` entries, such as the mount points of shared directories, counts as empty. A failed clone removes what it wrote inside `/workspace` and leaves the directory itself, so the next start clones again. As on Docker, two Pods started for the same agent at the same time (for example during a broker failover) are not kept from cloning into the same workspace at once.

Deleting an agent together with its files, on a broker that mounts the export, removes its workspace: under the same file lock as the provisioning init container, `agents/<agent-name>/workspace` is renamed to `agents/<agent-name>/.removing-workspace-<suffix>` and the branch record is removed; the files are then deleted in the background. The broker waits up to 30 seconds for the lock. As for worktrees, the broker must be able to delete files owned by the agents' user, a failed removal is logged as a warning and does not fail the delete, and an agent created again with the same name starts from an empty workspace on any branch. The broker removes both the agent's worktree and its agent directory when they exist, whatever mode the project is in at delete time, so an agent created before the project's mode changed is still removed; nothing outside `worktrees/<agent-name>` and `agents/<agent-name>` is touched.

Older agent images behave in one of two ways. With an image whose `sciontool` predates `SCION_WORKSPACE_MODE`, the provisioning init container prepares `agents/<agent-name>` as a workspace without a repository, and the agent container still clones into the empty `workspace` directory the broker created. When the export is not mounted on the broker, the kubelet creates that directory instead, as described above. An image whose `sciontool` knows worktree-per-agent but not clone-per-agent stops the provisioning init container with an error that clone-per-agent mode must not use the NFS backend, and the agent does not start; use an agent image with this version of `sciontool` for clone-per-agent projects.

In Empty-per-agent mode the agent's directory works the same way as in clone-per-agent mode, without the branch and the clone. The broker creates `agents/<agent-name>` and the empty `workspace` directory in it before the Pod starts, with the same modes, and creates nothing else in `agents/<agent-name>`. The agent container mounts `agents/<agent-name>/workspace` at `/workspace`. No container in the Pod mounts the project's workspace directory. The provisioning init container mounts `agents/<agent-name>`, creates `workspace` if it is missing, sets the ownership of the `workspace` directory while it is empty, prepares the shared directories and writes its sentinel. It records no branch and runs no git. The workspace's files are kept across restarts and suspend/resume, and deleting the agent together with its files removes its workspace as described above for clone-per-agent. Starting such an agent stops with an error, so it never falls back to the project's workspace directory, when:

- the agent name is not an agent slug (lower-case letters, digits and dashes).
- the NFS share has neither a `pv_name` nor a server and export, so the Pod cannot mount the agent's directory.
- the agent runs on a runtime other than Kubernetes on a broker with `project_storage.backend: nfs`. Use a broker with local workspace storage for those runtimes.

An agent image whose `sciontool` predates `SCION_WORKSPACE_MODE` prepares `agents/<agent-name>` as a plain workspace, and the agent still gets the empty `workspace` directory the broker created. An image whose `sciontool` knows Empty-per-agent but not this NFS support stops the provisioning init container with an error; use an agent image with this version of `sciontool`.

### Empty-per-agent Workspaces

With NFS workspace storage, an Empty-per-agent agent's workspace is on the export and is kept when the agent stops; see [Sharing Modes on the NFS Workspace](#sharing-modes-on-the-nfs-workspace).

On clusters without NFS workspace storage (including `gke-shared-volume`), an agent in an Empty-per-agent project (a Hub-managed project without git created with workspace mode `per-agent`; see [Workspaces & Sharing Modes](/scion/local/workspaces-and-sharing/)) gets its own EmptyDir workspace volume. It starts empty, as intended, but **its contents are lost when the agent stops or its Pod is replaced**, so suspend/resume does not keep them either. Git clone-per-agent workspaces on EmptyDir behave the same way. Have agents write anything that must survive to a [shared directory](#shared-directory-pvcs).

#### Unpushed work warning

A git clone-per-agent workspace on EmptyDir is cloned again from the remote when the agent next starts, so commits that were not pushed and uncommitted or untracked files are lost on stop, suspend and restart. The Hub warns about this but does not block the operation:

- **Before a single-agent stop, suspend or restart**, the Hub runs a short git check inside the running agent container (as the agent user; the check and recording its result take at most 6 seconds). It counts the commits not on the branch's upstream (or, without an upstream, not on any remote branch) and the changed and untracked files. If it finds any, the stop or suspend response carries a warning, which `scion stop` and `scion suspend` print:

  ```
  Warning: Workspace is ephemeral and will be re-cloned on next start; 2 unpushed commits and 3 changed files will be lost. Push first to keep them.
  ```

  If the check cannot run (for example the container has already exited, or it times out), there is no warning and the stop goes ahead as usual. The Hub's stop-all action (for example **Stop All** in the Web Dashboard) does not run the check, to keep it fast; `scion stop --all` stops each agent on its own and does run it.
- **When the agent next starts** (`scion resume`, a restart, or the web Start button), the response repeats the result recorded at the stop, for example `Workspace is ephemeral and was re-cloned; 2 unpushed commits and 3 changed files from the previous run were lost.` When there is no record (the Pod went away without a single-agent stop, or the check did not complete), it says `Workspace is ephemeral and is re-cloned on start; local changes from the previous run are not kept.` A clean workspace gives no warning.

To keep the work, push it before stopping the agent, or use [NFS workspace storage](#sharing-modes-on-the-nfs-workspace). Agents on NFS workspace storage and agents on other runtimes, such as Docker, are not checked and get no warning.

### Persistent Agent Home (NFS)

With [`server.project_storage.homes: nfs`](/scion/reference/server-config/#project-storage-serverproject_storage) and the `hub.k8s_nfs_home` experiment (on by default), a Kubernetes agent keeps its Agent home on the NFS export of `server.project_storage` (which needs `backend: nfs` and a bound PVC via `nfs.shares[0].pv_name`; inline NFS mode without `pv_name` is refused when `homes: nfs` is set). Files, harness sessions and credentials the harness writes into the Agent home then survive stops, restarts and pod replacements. Agent homes are placed for the whole deployment; the former per-profile and per-runtime `home_storage_backend`, `home_storage_leaf`, `shared_dir_storage_backend` and `shared_dir_storage_backends` keys are removed, flagged as `storage_overrides` at startup (`storage_override_errors` on `GET /api/v1/admin/server-config`), and refused at agent start with `422 storage_migration_required`.

- **Layout**: each agent's home is `<subpath_root>/<project id>/agents/<agent slug>/home-<agent id>` on the export (the same unified path shape used on Cloud Run), mounted by `subPath` at the agent's home directory. It is named after the hub agent ID, so a new agent with the same name gets a new, empty home.
- **Export requirements**: the export's group must be the pod group, gid 1000. The home directory is mode 2771 and owned by that group, and the agent writes through the group. A start whose home is not writable by uid 1000 fails with `home_storage_unavailable` and names the requirement.
- **Creating the home directory** (`homes_options.leaf`):
  - `pod` (default): a `home-leaf` init container in the agent's pod creates it. The container runs as root with only the `CHOWN`, `FOWNER` and `DAC_OVERRIDE` capabilities and mounts only the agent's directory. This needs an export without root squashing; on a squashed export the start fails with `home_leaf_failed`. The Runtime Broker does nothing on its host.
  - `broker`: the Runtime Broker creates it through its own mount of the export at `nfs.mount_root` (for example an fstab entry with `nosuid,nodev,nofail`). This works on root-squashed and all-squashed exports. The mount is checked only when an agent using it starts; a missing mount fails that start with `home_storage_unavailable` and never affects Runtime Broker startup or agents on other runtimes.
- **Each start**: a `home-prepare` init container (uid 1000) checks the home and its sentinel file `.scion-home-seed.json`. A new home is seeded once: the image's own home directory is copied if it is smaller than `skeleton_max_bytes`, then the Runtime Broker's copy of the agent home is transferred. Later starts transfer the Runtime Broker's copy over the existing home and clear `.scion/hooks` first. A home with content but no sentinel, or one belonging to another agent, fails the start without changes.
- **Secrets**: staged secret and auth files stay in memory or read-only volumes under `/run/scion`. In the home they appear as symbolic links, so their content is never written to the export. A file, link or directory the user put at a link target that scion never linked, or a symbolic link in its parent path, is kept and the link is skipped with a warning. If `.scion` or `.scion/hooks` in the home is a symbolic link, the start fails rather than transferring through it. The harness's own staged secrets are copied into memory only (`SCION_HARNESS_SECRETS_DIR`), never into the home, and its generated outputs are written to memory too.
- **Images**: the image's sciontool must support NFS homes (`sciontool version --features` lists `home-v1`); older images fail with a message saying so.
- **One pod at a time**: pods with an NFS home are never force-deleted. Stop and delete use the pod's grace period (`stop_grace_seconds`, default 30) and return at once. A start waits for the previous pod to stop, for at most the grace period plus `termination_wait_seconds` (default 15). It is refused with the retryable `previous_pod_unconfirmed` when the previous pod cannot be read, its node is unreachable, or the bound runs out. The previous pod's secrets are removed only once it has stopped. The pod name is unique per agent and a start waits for the previous pod's confirmed termination, so two pods do not write to the same home; a per-agent advisory lock is also taken when the Runtime Broker is given a store locker. Keep `stop_grace_seconds` plus `termination_wait_seconds` below the hub's 90 second start window; the server warns at startup when it is not.
- **Sync**: `scion sync to|from <agent>` copies the agent workspace only; the home stays on the export.
- **Delete**: deleting an agent removes its `home-<agent-id>` and `secrets-<agent-id>` from the export (and `agents/<slug>` once empty) when the delete removes the agent's files or when a soft-deleted agent's retained files are purged; see [Cleanup on project delete](/scion/reference/server-config/#cleanup-on-project-delete).
- **Credentials at rest**: the agent's hub token and environment files (`.scion/scion-token`, `.scion/scion-env`), credentials that harness scripts copy into native home files (for example API-key auth files), and harness OAuth tokens are stored on the export while the home exists.
- **Helm and Terraform**: in the [`scion-hub` Helm chart](/scion/hosted/ha/helm/), enable NFS homes with `workspaceStorage.nfs.homes: nfs` (requires `workspaceStorage.nfs.enabled: true` and a non-empty `workspaceStorage.nfs.pvName`) and optional `workspaceStorage.nfs.homesOptions` (`leaf`, `stopGraceSeconds`, `terminationWaitSeconds`, `skeletonMaxBytes`). In the [Terraform HA modules](/scion/hosted/ha/terraform/) (`hub-gke` and `hub-cloudrun`), set `nfs_homes = "nfs"` (requires `nfs.pv_name` on `hub-gke` or `pv_name` on `hub-cloudrun`) and optional `nfs_homes_options` (`leaf`, `stop_grace_seconds`, `termination_wait_seconds`, `skeleton_max_bytes`).
- **Live Admin UI override (no restart)**: on DB-backed Hubs whose startup `server.project_storage` has `backend: nfs` and a bound claim (`shares[0].pv_name`), Hub administrators can also switch newly created Kubernetes agents between `local`, `nfs`, and broker-inherited settings (plus `homes_options`) live from **Admin → Server Config → Data & Storage** (the DB-only `home_storage` operational setting, gated on `hub.k8s_nfs_home`). The override is pushed per dispatch to connected Runtime Brokers; existing agents keep their recorded `home-storage.json` (no migration), so switching with running agents is safe.

### Secret Modes

| Mode | Status | Prerequisites |
|---|---|---|
| Native K8s Secret | Supported (default) | Secret create/delete RBAC |
| GKE Secret Store CSI | Supported | `gke: true`, Secrets Store CSI Driver + GCP provider, SecretProviderClass CRD |
| File-based secret decoding | Supported | Injected via K8s Secret volumes for file-based decoding |
| ResolvedAuth files | Supported | Injected via K8s Secret volumes (not hostPath) |

Secrets are composable: `ResolvedAuth` and `ResolvedSecrets` are applied independently (not mutually exclusive).

**Object names.** A start from the Hub carries a run ID, and the runtime names the agent's Secrets and SecretProviderClass after that run: `scion-run-secret-<pod>-<token>` for the env/file Secret and the SecretProviderClass, and `scion-run-auth-<pod>-<token>` for the `ResolvedAuth` Secret, where `<token>` is derived from the run ID (and a very long pod name is truncated and hashed to fit Kubernetes limits). Two runs of the same agent therefore never share object names, and a new run's start does not delete an earlier run's objects; those are removed by that run's own cleanup or delete, or once stale during a later cleanup of the same agent (there is no background timer sweep). A start without a run ID keeps the fixed names `scion-agent-<pod>` and `scion-auth-<pod>`.

:::caution[Upgrade Runtime Brokers with the Hub]
Runtime Brokers older than the Hub ignore per-run objects. Upgrade your Kubernetes Runtime Brokers together with the Hub.
:::

File-type secrets and harness auth files whose targets are inside the agent home are not mounted there directly. Their volumes are mounted under `/run/scion/` (`secrets-store`, `agent-secrets`, `auth-files`), and after the home sync each file is copied to its target in the home as the Pod user, with mode `0600`. This keeps the home writable for non-root Pods: a direct `subPath` mount would make the container runtime create missing parent directories owned by root, and the home sync would then fail with "Permission denied". Targets outside the agent home keep their direct `subPath` mounts.

### Hub Transport Credential

When the Hub uses transport auth (see [Auth Proxy (IAP)](/scion/hosted/ha/auth-proxy-iap/)), it sends the initial transport credential as `SCION_TRANSPORT_TOKEN` with each start, resume, and restart. On Kubernetes, the runtime does not write this value into the Pod spec as a plain environment value. Instead it:

- stores it in the agent's per-agent Secret (`scion-run-secret-…` for a Hub start, see [Secret Modes](#secret-modes); `scion-agent-<agent>` otherwise) under the key `scion-transport-credential`, and
- sets `SCION_TRANSPORT_TOKEN` in the container with `valueFrom.secretKeyRef` pointing at that key.

The per-agent Secret is created even when the agent has no other secrets. It is rebuilt on every start, resume, and restart, so the new Pod always reads the value the Hub sent for that dispatch. In GKE mode the value is stored in this Kubernetes Secret, not in the SecretProviderClass. If a user or project secret also targets `SCION_TRANSPORT_TOKEN`, the value from the Hub is used and the other secret is skipped, with a warning in the broker log. A secret named `scion-transport-credential` is also skipped, because that key is reserved. `SCION_TRANSPORT_TOKEN_EXPIRY` and `SCION_TRANSPORT_AUDIENCE` stay plain environment values. Docker and the other runtimes are unchanged.

No extra RBAC is needed: this uses the same `secrets` create, list, and delete permissions the runtime already needs for agent Secrets (see [Runtime Broker permissions](#runtime-broker-permissions)).

### Git Credential

On every Kubernetes agent, not only those with NFS workspace storage, the agent container reads `GITHUB_TOKEN` from the agent's per-agent Secret (`scion-agent-<agent>`) through `valueFrom.secretKeyRef`. A token from a project or user secret is stored under its secret name. A token the Hub sends as a plain value, such as a GitHub App token minted at dispatch, is stored under the key `scion-git-credential`, and a project or user secret that also targets `GITHUB_TOKEN` is then skipped, as before. In GKE mode the value is stored in this Kubernetes Secret, not in the SecretProviderClass. Without a configured git token nothing changes. Docker and the other runtimes are unchanged. With NFS workspace storage, the provisioning init container that clones reads the same Secret key (see [Sharing Modes on the NFS Workspace](#sharing-modes-on-the-nfs-workspace)).

### Sync Modes

| Mode | Status | Notes |
|---|---|---|
| Tar snapshot | Supported | Default. Full workspace snapshot via `pods/exec` streaming |
| GCS volume sync | Supported | For GCS-mounted volumes via `gcloud storage rsync` |

Tar sync includes retry with exponential backoff (1s, 2s, 4s — up to 3 retries) for transient errors (connection resets, broken pipes, timeouts).

### Pod Spec Features

| Feature | Status |
|---|---|
| Resource requests/limits | Supported |
| Extended resources (GPUs) | Supported |
| Ephemeral storage (disk) | Supported (requests + limits) |
| RuntimeClassName | Supported |
| ServiceAccountName | Supported |
| PriorityClassName | Supported (runtime default and per-agent override; the class must already exist on the cluster) |
| Safe-to-evict annotation | Supported (opt-in `safe_to_evict: false` on a runtime or profile, or `safeToEvict: false` on an agent) |
| NodeSelector | Supported |
| Tolerations | Supported |
| ImagePullPolicy | Supported (Always, IfNotPresent, Never) |
| FSGroup security context | Supported (auto-set from host GID) |

### Namespace Management

| Feature | Status |
|---|---|
| Default namespace | Supported |
| Per-agent namespace | Supported (via `kubernetes.namespace` or `scion.namespace`/`namespace` labels; cross-namespace overrides require `runtimes.<name>.allowed_namespaces`) |
| Multi-namespace listing | Supported (`list_all_namespaces: true` across all namespaces, or scoped to `namespace` + `allowed_namespaces`) |
| Namespace/pod ID format | Supported (`namespace/podname` for all operations) |
| Namespace annotation | Supported (`scion.namespace` persisted on pod) |

## Runtime Broker permissions

The Runtime Broker creates and manages agent pods with its own Kubernetes identity. Bind the permissions below to that identity, in each namespace agents run in, with a namespaced `Role` and `RoleBinding`:

- **Runtime Broker running in the cluster without a kubeconfig:** the broker pod's own ServiceAccount. To find it, run `kubectl get pod <broker-pod> -n <broker-namespace> -o jsonpath='{.spec.serviceAccountName}'`.
- **Runtime Broker using a kubeconfig:** the user of the runtime entry's `context` (or of the current context). `kubectl config view --minify -o jsonpath='{.contexts[0].context.user}'` shows the user. With the same credentials, `kubectl auth whoami` shows the name the cluster sees.

When Scion runs on GCE or GKE and the kubeconfig's exec credential plugin fails (for example, `gke-gcloud-auth-plugin` is not on the process `PATH`), it falls back to Application Default Credentials and requests the `cloud-platform` and `userinfo.email` scopes. The `userinfo.email` scope makes GKE see the caller as its service account email rather than its numeric ID, so RBAC bindings whose subject is the email match. On a plain GCE VM, the instance's access scopes must already include `userinfo.email` for this to work.

| API group | Resource | Verbs | Used for |
|---|---|---|---|
| `""` | pods | create, get, list, delete | Creating agent pods, reading their status, listing agents, stopping and deleting them |
| `""` | pods/exec | create | Attach, exec, home and workspace sync, readiness checks |
| `""` | pods/log | get | Agent logs |
| `""` | secrets | create, get, list, delete | Per-agent Secrets and their cleanup |
| `""` | persistentvolumeclaims | create, get, list, delete | The [claim check before the pod](#claim-check-before-the-pod), creating shared-dir claims on the local backend, and releasing a deleted project's shared-dir claims (list and delete; `scion doctor`'s claim check also uses list) |
| `""` | events | list | The reason shown for a claim that is not ready, for a pod that disappeared, and for an NFS volume that cannot be mounted |
| `""` | serviceaccounts | get, list (default in Helm/Terraform: annotation discovery uses `list`, resolved-identity/`scion doctor` lookups use `get`); get, list, create (legacy `create_service_accounts: true`); get, create (flat `runtime_target.create_service_accounts: true`) | [Workload Identity annotation discovery, resolved-identity reporting, and opt-in conventional KSA creation](#gcp-identity-mode-assign-workload-identity-mapping) |
| `secrets-store.csi.x-k8s.io` | secretproviderclasses | create, get, list, delete | GKE mode only: Secret Manager mounts |

Without `get` on persistentvolumeclaims or `list` on events, agents still start: the claim check is skipped or uses the claim phase only, a vanished pod gets a generic reason, and an NFS volume that cannot be mounted ends the start at `launch_timeout`. `create` on persistentvolumeclaims is needed only to create shared-dir claims. Without `list` and `delete` on persistentvolumeclaims, a deleted project's shared-dir claims are not released: the failure is logged, and the project delete still succeeds.

The names below are examples. Replace the namespace and the subject:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: scion-runtime-broker
  namespace: scion-agents          # a namespace agents run in
rules:
- apiGroups: [""]
  resources: ["pods"]
  verbs: ["create", "get", "list", "delete"]
- apiGroups: [""]
  resources: ["pods/exec"]
  verbs: ["create"]
- apiGroups: [""]
  resources: ["pods/log"]
  verbs: ["get"]
- apiGroups: [""]
  resources: ["secrets"]
  verbs: ["create", "get", "list", "delete"]
- apiGroups: [""]
  resources: ["persistentvolumeclaims"]
  verbs: ["create", "get", "list", "delete"]
- apiGroups: [""]
  resources: ["events"]
  verbs: ["list"]
# Optional — annotation discovery ("list") and create_service_accounts ("get", "list", "create"):
# - apiGroups: [""]
#   resources: ["serviceaccounts"]
#   verbs: ["get", "list", "create"]
# GKE mode only:
- apiGroups: ["secrets-store.csi.x-k8s.io"]
  resources: ["secretproviderclasses"]
  verbs: ["create", "get", "list", "delete"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: scion-runtime-broker
  namespace: scion-agents
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: scion-runtime-broker
subjects:
# A Runtime Broker running in the cluster: its own ServiceAccount.
- kind: ServiceAccount
  name: scion-broker
  namespace: scion-system
# A Runtime Broker using a kubeconfig: that user instead, for example
# - kind: User
#   name: broker@example.com
#   apiGroup: rbac.authorization.k8s.io
```

GCP identity mode `assign` can also list ServiceAccounts to discover mappings; see [Granting discovery access](#gcp-identity-mode-assign-workload-identity-mapping). `scion doctor` checks the pod, pods/exec and secret permissions in the runtime's namespace, and its remediation points to this section. Its namespace check works with this namespaced Role: when the Namespace object itself is not readable, it verifies access within the namespace instead.

### Additional for Multi-Namespace

Per-agent `kubernetes.namespace` overrides (from the agent's inline config or create request; a template's `kubernetes:` block is ignored with a warning) and `scion.namespace` / `namespace` labels resolve in precedence order: `scion.namespace` label, `namespace` label, `kubernetes.namespace`, then the runtime's default `namespace`. Non-empty namespace values must be valid DNS-1123 labels.

To prevent cross-namespace privilege or Workload Identity escalation on a shared Runtime Broker, any override that differs from the runtime's default namespace is **refused by default** unless the target namespace is explicitly listed in `runtimes.<name>.allowed_namespaces` in the broker's operator/global settings (`allowed_namespaces` in a project's `.scion/settings.yaml` is ignored). `list_all_namespaces: true` controls read visibility only and does not grant cross-namespace placement permission. In both GCP identity mode `assign` and GCP identity mode `block`, pods stay pinned to the operator's runtime entry namespace and cross-namespace `kubernetes.namespace` overrides are refused so neither the mapped Workload Identity binding nor the zero-privilege block ServiceAccount can be redirected to another namespace.

When `allowed_namespaces` is configured (even with `list_all_namespaces: false`), the Runtime Broker lists pods, resolves bare pod names for lifecycle operations (`stop`, `delete`, `logs`, `exec`, `attach`), runs `scion doctor` namespace and RBAC checks, and cleans up per-agent Secrets across both its default namespace and each listed namespace. If a bare pod name matches pods in more than one managed namespace, lifecycle lookup fails closed until the caller specifies `namespace/pod`. Bind the namespaced `Role` above in every namespace listed in `allowed_namespaces` — no cluster-wide `ClusterRole` is required unless `list_all_namespaces: true` is also enabled. Note that project-delete shared-directory PVC cleanup only releases per-directory claims in the runtime's default namespace; remove claims created in `allowed_namespaces` manually or use the shared NFS backend.

With `list_all_namespaces: true`, the Runtime Broker lists agent pods and Secrets (and, in GKE mode, SecretProviderClasses) in all namespaces, so it needs `list` on them across the cluster, in addition to the permissions above in each namespace agents run in. The [Helm chart](/scion/hosted/ha/helm/) grants this when `runtime.listAllNamespaces` is `true`.

### Additional for Flat Kubernetes Runtime Broker Instances

A Runtime Broker instance of type `kubernetes` (configured under `server.broker.instances`) identifies its cluster before it activates, at first start and at every restart. It reads the UID of the Namespace object named `kube-system`, using the instance's own credentials. Those credentials therefore also need `get` on the Namespace object named `kube-system`, in addition to the workload permissions above. Profile-based (legacy) Runtime Brokers don't need this permission, and their behavior is unchanged.

| Resource | Verbs | Scope |
|---|---|---|
| namespaces, `resourceNames: ["kube-system"]` | get | cluster (Namespace objects are cluster-scoped) |

Scion doesn't create this grant. The cluster operator can grant only this read, separately from the workload role, for example:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: scion-flat-runtime-broker-cluster-identity
rules:
- apiGroups: [""]
  resources: ["namespaces"]
  resourceNames: ["kube-system"]
  verbs: ["get"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: scion-flat-runtime-broker-cluster-identity
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: scion-flat-runtime-broker-cluster-identity
subjects:
- kind: ServiceAccount
  name: scion-broker        # the identity the instance's kubeconfig uses
  namespace: scion-agents
```

Don't use a broad role such as `cluster-admin` for this. See the [Kubernetes RBAC documentation](https://kubernetes.io/docs/reference/access-authn-authz/rbac/) for `resourceNames`.

Without this permission the instance is not activated, and startup reports:

```
Cannot identify Kubernetes execution scope: access denied reading Namespace kube-system; this Runtime Broker instance requires get permission on namespaces/kube-system. Ask the cluster operator to grant this read permission; the instance was not activated.
```

Other instances in the same process are not affected. If the Namespace object is missing, the request fails, or the UID is empty, the instance is also not activated, with a message that names the cause. Losing the permission after activation does not change the running instance; the next restart refuses to activate it.

## Execution Flow

1. **Start**: `scion start` creates a Pod with the configured image, resources, and secrets. Pods don't keep a workspace across a stop, so when the Hub starts or restarts an existing agent it sends the same git clone config, branch, workspace mode and template identity that it sends on create (see [Stopping, Starting and Restarting Agents](#stopping-starting-and-restarting-agents)). This lets the agent's workspace be recreated on the new Pod. Because the Runtime Broker copies the agent home into the Pod after creation, it writes the agent's local phase in `agent-info.json` as `starting` before `Run` and advances it to `running` (via compare-and-set so a concurrent phase change is not overwritten) only after `Run` returns.
2. **Sync**: Workspace and agent home are transferred to the Pod via tar streaming over `pods/exec`. When placing individual files in the container, the placement script re-verifies each path component immediately after `mkdir` and aborts before writing any file if a component is a symlink or not a directory.
3. **Ready**: Pod readiness is polled with detailed error classification (image pull, scheduling, config errors). If the Pod is preempted or evicted while waiting to become ready, the start error names whether it was preempted or evicted along with the Kubernetes disruption reason (`: it was preempted (<reason>)` or `: it was evicted (<reason>)`).
4. **Attach**: `scion attach` connects to the tmux session inside the Pod via `pods/exec`.
5. **Sync back**: the Kubernetes runtime copies files only to the Pod, never back from it. With the default (emptyDir) workspace, an agent's changes reach the host only when the agent commits and pushes them to the remote. The CLI's `scion sync from <agent>` does not read the Pod: it goes through the Hub, which returns the broker's copy of the workspace.
6. **Delete**: `scion rm <agent>` deletes the Pod and associated Secrets/SecretProviderClasses. `scion stop` uses the same deletion path, so the per-agent Secret and, in GKE mode, the SecretProviderClass are deleted when the agent is stopped or deleted. If the Pod is removed outside scion, the objects are removed on the next stop/delete or start of that agent.
7. **Incomplete start**: if a start ends before the Pod is running because it was cancelled (for example, the agent was deleted while its Pod was still `Pending`) or its request timed out, the runtime removes the Pod, the per-agent Secrets and, in GKE mode, the SecretProviderClass created by that start. This includes a Pod that the API server created as the start was cancelled. Each start labels its objects with `scion.start_id`, and cleanup only removes objects that carry that start's value. A newer agent created with the same name keeps its objects. If a start fails for another reason after its Pod exists, the Pod is kept so its status and logs can be inspected, and it is removed by the next stop or delete.

Deleting an agent that is still in the `created` phase also sends the delete to its broker when the broker is reachable. This covers an agent that was provisioned on its broker but not started (a provision-only create), whose worktree is removed, along with its branch unless the delete keeps it, and an agent whose start is still in flight because the creating request timed out. A broker error does not block removing the agent's Hub record.

**What remains after a delete**: shared-directory PersistentVolumeClaims (`scion-shared-<project>-<dir>`) are project-scoped. They are kept when an agent is deleted, so other agents in the project can keep using them. The NFS workspace volume is also left in place. The Pod, the `scion-agent-<name>` and `scion-auth-<name>` Secrets, and the SecretProviderClass are removed.

### What remains after a project delete

When a project is deleted, the Hub tells the project's providers to remove their project directories, and each standalone provider releases the project's per-directory shared-directory claims in its runtimes' default namespaces: only claims with the deleted project's project-ID label that no existing pod references (see [cleanup on project delete](/scion/reference/server-config/#cleanup-on-project-delete), with its known limitations). A claim without that label, or still in use, is kept and named in the Runtime Broker's log. A standalone Runtime Broker (not the embedded broker of the Hub) that still holds a non-NFS project directory for the project (under `~/.scion/projects/` on that host) but is not a provider, for example after it was [withdrawn](/scion/hosted/ha/runtime-broker/#sharing-a-broker-with-a-project), keeps that directory, and an operator can remove it by hand.

## Diagnostics

Run `scion doctor` to verify your Kubernetes runtime configuration:

```bash
scion doctor
```

This checks:
- Cluster connectivity and authentication
- Namespace existence and access
- Pod CRUD and exec permissions
- Secret management permissions
- That the StorageClass named by `shared_dir_storage_class` in the settings exists. When the Runtime Broker cannot read StorageClasses, which are cluster-scoped, this is only a warning. Whether the class supports `ReadWriteMany` is not checked. With no class set, an information line says that starts needing a new claim are refused.
- Existing shared-dir claims in the namespace whose storage class differs from `shared_dir_storage_class`, as a warning (existing claims are never changed). Without `list` on persistentvolumeclaims in the namespace, this check is a warning that it could not list the claims.
- Doctor pod GCP identity (`gcp-identity`): when `scion doctor` runs in-cluster, probes the GCE metadata server (bounded, no-proxy, no-redirect) to report the **doctor pod's own** default service account email (or Workload Identity Federation `<project-id>.svc.id.goog` pool principal when no GSA is impersonated, or an informational unrecognised-format note) and GCP project ID (not an agent pod's identity); when run outside the cluster (for example via kubeconfig), skips the metadata probe and reports that agent pod GCP identity cannot be observed from outside the cluster. Also reports whether the namespace's `default` Kubernetes ServiceAccount carries a valid `iam.gke.io/gcp-service-account` Workload Identity binding (used by `passthrough` and `block` pods without a configured KSA; `assign`-mode pods use mapped or discovered KSAs, which this check cannot determine) and cautions when present that `block`-mode pods without `kubernetes_block_service_account` run as the `default` KSA and receive that GSA (`block` mode's zero-privilege precondition requires the `default` KSA to have no `iam.gke.io/gcp-service-account` annotation). It never requests or prints tokens or key material, warns on metadata server HTTP errors, timeouts, oversized responses, or malformed responses, and fails soft as an informational line when not running on GCP. Do not grant agent IAM roles to the doctor process's identity; to check an agent pod's effective GCP identity, inspect the pod's `spec.serviceAccountName` (or `kubernetes_service_account_mappings` in broker settings for `assign`-mode pods) and that ServiceAccount's `iam.gke.io/gcp-service-account` annotation.
- (GKE mode) SecretProviderClass CRD availability
- (GKE mode) Secrets Store CSI driver installation
- (GKE mode) GCS FUSE CSI driver installation

In its Hub checks, `scion doctor` also reports `gcp-sa-mappings`: a warning for each GSA registered in the linked project that no Kubernetes broker profile maps (see [early warning for unmapped service accounts](#gcp-identity-mode-assign-workload-identity-mapping)). This check never fails. Outside a project linked to a Hub (no `hub.project_id` in the project's settings), or without a reachable Hub, it is skipped.

Use `scion doctor --format json` for machine-readable output.

To find out where agent start time goes, check the structured logs from the Kubernetes runtime, the agent manager, the Hub dispatcher, and `sciontool init`. Start-phase records carry millisecond timings (fields ending in `_ms`, such as `wait_ready_ms`, `scheduled_ms`, `sync_ms`, and `chown_ms`) and byte counts where data is copied.

## Error Handling

The Kubernetes runtime provides structured error messages with remediation hints:

| Error | Remediation |
|---|---|
| ImagePullBackOff / ErrImagePull | Verify image name and registry access; check `imagePullPolicy` |
| InvalidImageName | Check image name format |
| CreateContainerConfigError | Check secret references and volume mounts. For "failed to create subPath directory" on the NFS workspace, see [NFS workspace export requirements](#nfs-workspace-export-requirements) |
| CrashLoopBackOff | Check container logs with `scion logs` |
| Unschedulable | Check node selectors, tolerations, and resource availability |
| Invalid resource values | Error includes the field name and invalid value |
| Shared dir claim does not exist and no `shared_dir_storage_class` is set | Configure `server.project_storage` backend `nfs`, or set `shared_dir_storage_class` to a `ReadWriteMany` class. See [Starts that need a new claim](#starts-that-need-a-new-claim) |
| Claim is labelled for another project | Delete or rename that claim if the other project no longer uses it |
| Claim does not exist (before the pod) | Create the claim in the agent namespace, or correct the setting the error names |
| Claim cannot be provisioned (`ProvisioningFailed`) | Fix the cause the event names, for example the claim's StorageClass |

When an agent create fails on Kubernetes, the Runtime Broker's answer stays generic (`500 runtime_error`), but it keeps the cause: when the Kubernetes API refused the Runtime Broker's own credentials, `error.details.cause` is `runtime_forbidden` (its credentials may not perform the operation) or `runtime_unauthorized` (its credentials were rejected). The Hub relays it as `502 runtime_error` with the same `error.details.cause`. The Runtime Broker's server log records the full cause, with `k8s_reason` (the Kubernetes status reason) and `cause_code` fields. Namespace, ServiceAccount and object names appear only in the log, never in the answer.

## Limitations

- Workspace sync uses tar snapshots (not live filesystem). Changes require explicit `scion sync to|from <agent>`.
- Local/bind-mount volumes are not supported on remote clusters.
- Pod networking depends on cluster CNI configuration.
- Authentication credentials must be propagated via Secrets or Workload Identity.
