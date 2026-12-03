---
title: Shared Project Storage
description: Deployment patterns for shared NFS project storage across a Hub and multiple Runtime Brokers — canonical-writer exports, per-host UID/GID alignment, scoped git trust, and ownership health checks.
---

When a Hub and one or more Runtime Brokers share project workspaces, shared directories, and optionally Agent homes over NFS (`server.project_storage.backend: nfs`), multiple hosts and container runtimes read and write the same directory tree. If those hosts write files under different numeric UIDs or GIDs, agents can hit write failures or git ownership errors.

This guide covers the two deployment patterns that keep shared project storage consistently owned and writable across hosts:

1. **Canonical-writer export pattern** — squash all client writes on the NFS server to a single canonical service UID/GID and enforce group ownership with setgid directory permissions.
2. **Per-host service UID/GID alignment** — align the numeric service UID/GID and `server.project_storage.nfs.{uid,gid}` across every Hub and Runtime Broker host sharing the export.

For the full schema, validation rules, and migration steps for `server.project_storage`, see [Project Storage (`server.project_storage`)](/scion/reference/server-config/#project-storage-serverproject_storage).

## How Ownership Works Across Runtimes

On a shared NFS backend, each Runtime Broker computes an effective agent UID and GID for the containers it runs:

| Runtime | Effective agent UID | Effective agent GID |
| :--- | :--- | :--- |
| **Kubernetes** | Fixed `1000` | `server.project_storage.nfs.gid` (default `1000`, applied via pod `fsGroup`) |
| **Docker, rootful Podman, Apple `container`, Cloud Run (`cloudrun`)** | `server.project_storage.nfs.uid` (default `1000`) | `server.project_storage.nfs.gid` (default `1000`) |
| **Host processes (Hub and Runtime Broker daemons)** | The daemon's Unix user (for example `scion`) | The daemon's primary Unix group |

A few details matter when planning ownership:

- When `server.project_storage.nfs.uid` or `gid` is unset (`0`), Scion defaults both to `1000`.
- On Docker, rootful Podman, Apple `container`, and Cloud Run, the Runtime Broker advertises `SCION_HOST_UID` and `SCION_HOST_GID` from `server.project_storage.nfs.{uid,gid}`, and `sciontool init` realigns the container's `scion` user to those IDs.
- When the Hub or a Runtime Broker runs as `root` and creates a new workspace or shared-directory leaf on the share, it `fchown`s that leaf to `nfs.uid:nfs.gid` and applies mode `2775` (setgid) with a default group-write ACL (missing parent directories get `2755`). When the Hub or Runtime Broker runs as a non-root service user (recommended), it cannot `chown` to another UID, so its writes take the service user's UID/GID unless the NFS server squashes them.

---

## Pattern 1: Canonical-Writer Export Pattern

In the canonical-writer pattern, the NFS server itself enforces uniform ownership: every client write is squashed to one canonical service UID/GID, and the export root uses group ownership with the setgid bit (`2775`) so every newly created subdirectory inherits that group.

Use this pattern when you control the NFS server (such as a self-hosted Linux NFS server or NAS) and want consistent on-disk ownership even if Hub and Runtime Broker hosts have different local `/etc/passwd` UIDs.

### How it works

1. **Squash all writes to canonical service IDs.** Export the share with `all_squash`, `anonuid=<uid>`, and `anongid=<gid>`. Choosing `1000:1000` matches Kubernetes's fixed container UID (`1000`) and Scion's default `server.project_storage.nfs.{uid,gid}`.
2. **Use group ownership and setgid permissions.** Own the project-storage root by `<uid>:<gid>`, set mode `2775` so new subdirectories inherit the group, and set a default POSIX ACL so new files and directories remain group-writable regardless of client umask.
3. **Mount the export on every Runtime Broker host.** On squashed exports (`root_squash` or `all_squash`), the kubelet cannot `mkdir` subPath directories as `root`, so every Runtime Broker must have the export mounted at `server.project_storage.nfs.mount_root/<share-id>` to create workspace, provisioning, and shared directories itself. See [NFS Workspace Export Requirements](/scion/hosted/ha/kubernetes/#nfs-workspace-export-requirements).

### Worked example

#### 1. Initialize the export directory on the NFS server

Pick the canonical service UID and GID (here `1000:1000`) and prepare the export directory and `subpath_root` (`projects` by default):

```bash
# On the NFS server
sudo mkdir -p /srv/nfs/scion-projects/projects
sudo chown -R 1000:1000 /srv/nfs/scion-projects
sudo chmod 2775 /srv/nfs/scion-projects /srv/nfs/scion-projects/projects

# Ensure newly created files and directories stay group-writable
sudo setfacl -d -m u::rwx,g::rwx,o::rx /srv/nfs/scion-projects/projects
```

#### 2. Configure `/etc/exports` with `all_squash`

Restrict the export to your Hub, Runtime Broker, and cluster subnet (replace `10.0.0.0/24` with your private network CIDR):

```text
# /etc/exports on the NFS server
/srv/nfs/scion-projects 10.0.0.0/24(rw,sync,no_subtree_check,all_squash,anonuid=1000,anongid=1000)
```

Reload the export table:

```bash
sudo exportfs -ra
sudo exportfs -v
```

#### 3. Configure `server.project_storage` on the Hub and every Runtime Broker

Use the same `server.project_storage` block in each host's global `settings.yaml`. For Kubernetes Runtime Brokers on a squashed export, leave `nfs.uid` unset or set it to `1000` so the provisioning init container's ownership check matches `anonuid=1000`:

```yaml
schema_version: "1"
server:
  project_storage:
    backend: nfs
    homes: local   # or nfs (requires pv_name on Kubernetes)
    nfs:
      mount_root: /mnt/scion-nfs
      subpath_root: projects
      uid: 1000
      gid: 1000
      shares:
        - id: shared
          server: 10.0.0.10
          export: /srv/nfs/scion-projects
          pv_name: scion-projects-pvc   # required for Kubernetes PVC mode
```

On local-container Runtime Broker hosts (Docker, rootful Podman, Apple `container`), mount the export with `nosuid,nodev` (required by the Runtime Broker before admitting NFS dispatches):

```bash
sudo mkdir -p /mnt/scion-nfs/shared
sudo mount -t nfs -o vers=3,hard,nconnect=4,nosuid,nodev,_netdev \
  10.0.0.10:/srv/nfs/scion-projects /mnt/scion-nfs/shared
```

### Scoped git trust (`safe.directory`)

Git refuses to operate in a repository whose files are owned by a different numeric UID than the current process (`fatal: detected dubious ownership in repository`). In a canonical-writer setup — or whenever a host account and an agent container use different UIDs — this would otherwise break git commands inside agents and during workspace provisioning.

Scion handles this automatically through scoped `safe.directory` configuration in `sciontool`:

- **Provisioning init container:** `sciontool` injects scoped `safe.directory` entries (`<workspace>` and `<workspace>/*`, using Git 2.46+ prefix matching) via `GIT_CONFIG_*` environment variables and a temporary gitconfig for the provisioning run.
- **Agent runtime container:** `sciontool init` adds scoped `safe.directory` entries (`<root>` and `<root>/*`) to the agent's global `~/.gitconfig` for its mounted workspace root (`/workspace` or `SCION_WORKSPACE_PATH`) and `/repo-root` when present.
- **Strictly scoped:** Scion never modifies any repository's `.git/config` and never configures a global wildcard (`safe.directory = *`).

---

## Pattern 2: Per-Host Service UID/GID Alignment

When your NFS server does not squash writes to a single service ID — for example, Google Cloud Filestore with `no_root_squash` or an enterprise filer that preserves client UIDs — align the numeric service UID and GID across every Hub and Runtime Broker host that shares the export.

### How it works

1. **Choose one numeric UID and GID for the deployment.** If any Runtime Broker uses Kubernetes, choose UID `1000` (matching Kubernetes's fixed agent container UID `1000`) and a shared GID (commonly `1000`, or a dedicated group such as `2000` configured in `server.project_storage.nfs.gid`).
2. **Create the `scion` service account with those exact numeric IDs on every host.** Both the Hub host(s) and every Runtime Broker host use the same UID/GID so files created by host processes (project seeding, shared-directory creation, hub-side git operations) and agent containers match on disk.
3. **Set matching `server.project_storage.nfs.{uid,gid}` on every host.** Configure the identical `server.project_storage` block on the Hub and all Runtime Brokers (see [Layout identity check](/scion/reference/server-config/#layout-identity-check)).

### Worked example

#### 1. Align the `scion` user and group on each Hub and Runtime Broker host

On each Linux host before starting the Hub or Runtime Broker (using UID `1000` and GID `1000` here; substitute your chosen GID if using a dedicated group):

```bash
# On a fresh host where uid/gid 1000 is free:
sudo groupadd -g 1000 scion
sudo useradd -u 1000 -g 1000 -m -s /bin/bash scion

# Verify identical numeric IDs on every host:
id scion
# Expected: uid=1000(scion) gid=1000(scion) groups=1000(scion)
```

If `scion` already exists on a host with a different UID or GID (for example `1001:1001` from a distro package install), stop the service first, update its IDs, and fix local ownership:

```bash
sudo systemctl stop scion-hub || true
sudo groupmod -g 1000 scion
sudo usermod -u 1000 -g 1000 scion
sudo chown -R 1000:1000 /home/scion
```

:::caution[Never use `scion` as an SSH or OS Login username on GCE]
On GCE VMs, keep `scion` as a non-login service account (`User=scion` in systemd) and connect via SSH as a different user. See [Hub Setup on GCE](/scion/hosted/single-node/hub-setup-gce/#prerequisites).
:::

#### 2. Initialize the shared export root with setgid group permissions

From one host with the share mounted:

```bash
sudo mkdir -p /mnt/scion-nfs/shared/projects
sudo chown 1000:1000 /mnt/scion-nfs/shared/projects
sudo chmod 2775 /mnt/scion-nfs/shared/projects
sudo setfacl -d -m u::rwx,g::rwx,o::rx /mnt/scion-nfs/shared/projects
```

#### 3. Configure identical `server.project_storage` across all hosts

```yaml
schema_version: "1"
server:
  project_storage:
    backend: nfs
    homes: local
    nfs:
      mount_root: /mnt/scion-nfs
      subpath_root: projects
      uid: 1000
      gid: 1000
      shares:
        - id: shared
          server: 10.0.0.2
          export: /scion_projects
          pv_name: scion-projects-pvc
```

Persist the mount in `/etc/fstab` on each host (include `nosuid,nodev` on local-container Runtime Broker hosts):

```text
10.0.0.2:/scion_projects /mnt/scion-nfs/shared nfs vers=3,hard,nconnect=4,nosuid,nodev,_netdev 0 0
```

### What happens when UIDs/GIDs differ: the ownership health warning

To catch misaligned Runtime Brokers before mismatched writes cause failures inside agents, Scion records and checks the canonical project-storage owner on the share:

1. **Canonical owner marker (`.scion-export-owner`).** On its first share health check, a Runtime Broker reads `<mount_root>/<share-id>/<subpath_root>/.scion-export-owner` (placed beside `.scion-export-id`). If the file does not exist yet, the first Runtime Broker creates it atomically (via a temporary file and hard link, mode `0644`) containing `<uid>:<gid>` from its effective agent owner IDs. A malformed marker is logged as a warning and is never overwritten.
2. **Continuous alignment check.** On every share health check pass, each Runtime Broker compares its effective agent UID:GID against the recorded `<uid>:<gid>` in `.scion-export-owner`.
3. **Warning, not a hard block.** When a Runtime Broker's effective agent UID or GID differs from the recorded owner:
   - Its `GET /healthz` endpoint reports a `project_storage` warning naming both pairs:

     ```json
     {
       "project_storage": "warning: owner_mismatch (agent uid:gid 1001:1001 differs from recorded project storage owner 1000:1000; align server.project_storage.nfs.uid/gid across brokers sharing this store, or if the recorded owner is wrong, correct or remove .scion-export-owner in the project storage sub-path root)"
     }
     ```

   - The Runtime Broker logs a `WARN` with `agent_uid`, `agent_gid`, `recorded_uid`, and `recorded_gid`, and reports `project_storage: warning` in its Hub heartbeat.
   - **Agent starts are not blocked.** Existing and new agents can still start, but writes from mismatched Runtime Brokers may fail with permission errors unless group write and setgid permissions allow them.

#### Remediating an `owner_mismatch` warning

- **If the warning Runtime Broker is misconfigured:** update `server.project_storage.nfs.uid` and `server.project_storage.nfs.gid` in that Runtime Broker's global `settings.yaml` (and align its host service user if applicable), then restart the Runtime Broker.
- **If `.scion-export-owner` recorded the wrong IDs** (for example, a misconfigured Runtime Broker was the first to touch the share): edit `<mount_root>/<share-id>/<subpath_root>/.scion-export-owner` to contain `<uid>:<gid>\n` for the intended canonical owner, or remove the file so an aligned Runtime Broker recreates it on its next health check.

---

## Choosing Between the Two Patterns

| Factor | Canonical-writer export (`all_squash` + setgid) | Per-host service UID/GID alignment |
| :--- | :--- | :--- |
| **NFS server requirement** | Must support `all_squash`, `anonuid`, and `anongid` | Works on any NFSv3/v4 server, including Filestore `no_root_squash` |
| **Host account coupling** | Local `/etc/passwd` UIDs on Runtime Broker hosts can differ | Every Hub and Runtime Broker host must assign the same numeric UID/GID to `scion` |
| **Kubernetes compatibility** | Set `anonuid=1000`, `anongid=<nfs.gid>`, leave `nfs.uid` unset or `1000`, and mount the export on the Runtime Broker | Use UID `1000` (matches Kubernetes pod UID) and matching `nfs.gid` across all hosts |
| **Git inside agents** | Handled automatically by `sciontool` scoped `safe.directory` | Handled automatically by matching UIDs and `sciontool` scoped `safe.directory` |
| **Drift detection** | Runtime Broker `/healthz` `.scion-export-owner` check | Runtime Broker `/healthz` `.scion-export-owner` check |
