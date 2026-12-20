---
title: Workspaces & Sharing Modes
description: The workspace sharing modes — Shared-plain, Worktree-per-agent, Clone-per-agent and Empty-per-agent — that decide how a project's agents share (or isolate) their working directory.
---

Every Scion **agent** runs against a **workspace** — the working directory mounted into its container at `/workspace`, where it reads code, makes changes, and runs commands. When a project runs several agents at once, a key question follows: do they share one directory, or does each get its own?

Scion answers this with a project-level setting called the **workspace sharing mode**. There are three modes for git and shared workspaces, used by both local and Hub-managed projects, plus **Empty-per-agent** for Hub-managed projects without git. This page explains each mode and when to use it. The definitions follow the canonical [`GLOSSARY.md`](https://github.com/GoogleCloudPlatform/scion/blob/main/GLOSSARY.md).

:::note[Not "two strategies"]
Earlier documentation framed workspaces as "two strategies" (worktrees vs. a git-init clone). That framing is superseded. The current model is the sharing modes described below: **Shared-plain**, **Worktree-per-agent**, **Clone-per-agent** and **Empty-per-agent**.
:::

## The sharing modes

### Shared-plain

One workspace directory is mounted into **every agent, with no per-agent isolation**. All agents in the project see and modify the same files at the same time.

This is the default for **plain (non-git) projects**, where there is no git history to branch from. It suits data directories, document sets, and other non-source content that a group of agents collaborate on directly.

- **Isolation:** none — agents share one directory.
- **Requires git:** no.
- **Best for:** plain projects; tasks where agents are meant to work on a common, shared set of files.

When the shared directory holds the project's `.scion` directory (project settings, templates and harness-configs) or its `.scion` project marker file, agents get it **read-only**. The same applies to any workspace mounted at `/workspace` that has a `.scion` in place, and to a project kept in a subdirectory of a repository. Agents can read the project configuration but cannot change it in place. Change it from the host, through the Hub, or by committing it from an agent that works in its own worktree or clone. The project's agents directory (`.scion/agents`) stays hidden from agents: when `.scion` is at the workspace root, Docker and Podman create `.scion/agents` if missing and mask it with an empty tmpfs, failing at start if `.scion` cannot be inspected or `.scion/agents` is not a real directory (for example, a symlink). When a `.scion` directory is mounted read-only — in a registered outside-root checkout, a subdirectory of the workspace, or a nested `.scion` directory inside an agent's own workspace (config-only agents) — Docker and Podman do not create `.scion/agents` under the read-only mount and refuse the start if it is missing; create it once with `mkdir <path>/.scion/agents`. On Apple `container` an existing agents directory is masked. Agent homes are separate mounts and stay writable.

A `.scion` that is a symbolic link in such a workspace is refused at start, because the link itself could not be made read-only. On the Apple `container` runtime (which cannot bind-mount a single file), a `.scion` marker file in a shared workspace or an outside-root registered worktree is also refused at start; commit a `.scion/` directory to the repository or use a non-shared workspace. For a Hub-managed workspace, the Runtime Broker records the form of the workspace's `.scion` (absent, marker file or directory) and refuses to start an agent when it has changed since; when the workspace root has no `.scion` entry, the Runtime Broker skips the project settings and harness-config file tier rather than creating one. Restore `.scion`, or re-provision the project workspace.

When a `shared-plain` workspace is a git repository, Docker and Podman keep the `.git` root writable so agents can commit and switch branches, while mounting `.git` administrative paths (`hooks`, `info`, `worktrees`, `objects/info` and `config.worktree`) and a redacted per-agent copy of `.git/config` (with `credential.*`, `http.<url>.extraheader`, `http.<url>.cookiefile` and `sendemail.smtppass` removed and user names and passwords stripped from URLs) read-only. Before starting the agent, Scion checks `.git/config`, reachable `config.worktree` layers, and any reachable submodules against the repository git config allow-list. Settings that name a command or a hook location (such as `core.editor`, `core.hooksPath`, `core.fsmonitor`, `core.pager`, `core.sshCommand`, `alias.*` or `*.program`) are left out of the agent's copy of `.git/config`, and the agent's status message names them. Scion refuses the start if such a setting is in a raw layer (`config.worktree` or submodule config), or if any of these is present: another unallowed key, `include`/`includeIf`, a credential setting in a raw layer, a root-level `.git/commondir` or `.git/gitdir` file, or an unsafe submodule entry. Git-backed `shared-plain` workspaces are refused at start on the Apple `container` runtime (which cannot bind-mount single files) and on Kubernetes with NFS storage; see [Git that Scion runs on the host](/scion/local/workspace/#git-that-scion-runs-on-the-host).

### Worktree-per-agent

Each agent gets its own [git worktree](https://git-scm.com/docs/git-worktree) over a **shared checkout**, isolating working trees while sharing one clone's history.

Every agent operates on the same repository history but has an independent working directory on a dedicated branch. In both cases the agent starts in its worktree under `/repo-root`, not `/workspace`. For a repository linked to the local workstation Hub it is a worktree of your own checkout, at `/repo-root/.scion/agents/<name>/workspace` (merge the agent's branch locally); for a Hub-managed project it is a worktree of the Runtime Broker's shared base clone (push the agent's branch, then merge). Agents cannot step on each other's uncommitted changes.

The shared `.git` root is mounted **read-only**. Only `objects/`, `refs/`, `logs/`, `lfs/`, an existing `rr-cache/` and the agent's own `.git/worktrees/<agent>` directory are writable; `objects/info/` and the worktree's `gitdir`, `commondir` and `config.worktree` entries stay read-only. Before starting the agent, Scion checks `.git/config`, `.git/config.worktree`, `.git/worktrees/<agent>/config.worktree`, and every reachable submodule admin directory and index gitlink against the repository git config allow-list, refusing the start if an unallowed key, a root-level `.git/commondir` or `.git/gitdir`, or an unsafe submodule entry is present. On Docker and Podman, each agent gets a read-only redacted copy of `.git/config` with `credential.*`, `http.<url>.extraheader`, `http.<url>.cookiefile` and `sendemail.smtppass` removed and user names and passwords stripped from URLs (while credential settings in `config.worktree` or submodule configs refuse the start); on the Apple `container` runtime, `.git/config` is read directly from the read-only `.git` mount and start is refused if `.git/config` contains credential settings too. Because the `.git` root is read-only, git commands inside an agent that rewrite `packed-refs` or root files (such as deleting a branch or tag, `git fetch --prune`, `git gc`, or `git pack-refs`) fail cleanly; see [Git that Scion runs on the host](/scion/local/workspace/#git-that-scion-runs-on-the-host).

- **Isolation:** per-agent working tree; shared history.
- **Requires git:** yes.
- **Availability:** used automatically for **repositories linked to the local workstation Hub**, and for **Hub-managed git projects** created with workspace mode `worktree-per-agent` (requires git 2.48 or later on the Runtime Broker; see [Linked git projects](/scion/local/workspace/#linked-git-projects)). Not supported on Kubernetes, Cloud Run Instances, or shared (`nfs`) project storage with Docker, Podman, or Apple `container` (use `clone-per-agent` on Kubernetes or NFS, `clone-per-agent` or `shared-plain` on Cloud Run Instances, or run `worktree-per-agent` projects on a Docker, Podman, or Apple Runtime Broker using local `project_storage`; local `cloudrun-sandbox` is unaffected).
- **Best for:** local git projects where multiple agents work in parallel on the same repository.

### Clone-per-agent

Each agent gets its **own full git clone** of the repository — the strongest isolation of the three.

When a Hub manages a git-based project, agents are provisioned with an independent clone via a robust `git init` + `git fetch` strategy rather than a shared worktree. The broker injects `SCION_GIT_CLONE_URL`, `SCION_GIT_BRANCH`, and a `GITHUB_TOKEN`; `sciontool init` then initializes the workspace, fetches the repo over HTTPS, and checks out a `scion/<agent-name>` branch. This strategy is consistent across all broker machines, whether or not the repo already exists locally, and cleanly handles workspaces that already contain `.scion` metadata.

With shared (`nfs`) project storage (`server.project_storage.backend: nfs`), each agent's clone lives on the NFS export at `<subpath_root>/<project-id>/agents/<agent>/workspace` across Kubernetes, Cloud Run (`cloudrun`), and local container runtimes (Docker, rootful Podman, and Apple `container`; rootless Podman does not support NFS workspace storage). On that shared layout, a workspace path given at create (`--workspace`) is ignored so each agent always uses its own directory on the share. On Docker, Podman, and Apple `container`, the container bind check (`nfsBindScope`) admits only the starting agent's own existing workspace directory on the share as a clean absolute path with no symbolic links below the share mount point. An agent created before its project moved to the shared layout, whose broker-local workspace holds files other than `.scion` and `.scion-volumes`, is refused at start with `409` (if the broker-local workspace holds only `.scion` and `.scion-volumes`, start on the share proceeds).

- **Isolation:** full — each agent has its own clone.
- **Requires git:** yes (and a `GITHUB_TOKEN`; host SSH credentials are not used).
- **Best for:** Hub-managed git projects, and any case where agents need completely independent checkouts across machines.

### Empty-per-agent

Each agent in a **Hub-managed project without git** gets its **own private directory** that starts empty.

The directory is not a git repository, and no other agent can see it. It lives under the agent's directory on the Runtime Broker (`<project>/agents/<agent>/workspace`). With NFS workspace storage it lives on the NFS export instead, at `<subpath_root>/<project-id>/agents/<agent>/workspace`, on Kubernetes and, for a project on the shared layout, on Docker, rootful Podman and Apple `container` (rootless Podman does not support NFS workspace storage), where the container bind check admits only the starting agent's own existing workspace directory on the share with no symbolic links below the share mount point. On the shared layout a clone-per-agent agent always gets its own directory: a workspace path given at create (`--workspace`) is ignored. An agent created before its project moved to the shared layout, whose workspace is still on the Runtime Broker with files other than `.scion` and `.scion-volumes`, is not started there (`409`): the Runtime Broker log names that workspace, and deleting the agent removes it, so move any work out first, then recreate the agent (if the broker-local workspace holds only `.scion` and `.scion-volumes`, start on the share proceeds).

- It is kept across suspend/resume where storage allows, including on Kubernetes and local container runtimes with NFS workspace storage. On Kubernetes without NFS workspace storage (including `gke-shared-volume`), the contents are lost when the agent stops (see [Kubernetes](/scion/hosted/ha/kubernetes/)).
- It is deleted together with the agent. Use [shared directories](#2-the-shared-directories-invariant) for files that agents should share or that must outlive an agent.
- Files from your local project directory are **not** uploaded into it. When you start an agent from a local non-git directory, the CLI shows the Hub's warning that the files were ignored.
- `scion reincarnate` on the agent's current Runtime Broker is supported when that Runtime Broker is up to date and uses a local-disk runtime (Docker, Podman, or Apple `container`) or shared (`nfs`) workspace storage on Kubernetes: the new generation reuses this directory in place, with its content, and an in-place reincarnation never creates or recreates it. On a runtime without a persistent workspace directory, such as Kubernetes without NFS workspace storage or `cloudrun-sandbox`, it is refused (see [`scion reincarnate`](/scion/reference/cli/#scion-reincarnate)).
- Moving the agent to another Runtime Broker with `scion reincarnate --broker` works when its workspace is on a shared NFS export that both Runtime Brokers see (on Kubernetes or across Docker, rootful Podman, and Apple `container` with NFS workspace storage; or with `--force` to recreate an empty workspace on the target — see [Moving an agent to another Runtime Broker](/scion/hosted/ha/multi-broker/#moving-an-agent-to-another-runtime-broker)). Otherwise the move is refused.
- Runtime Brokers whose default runtime is Cloud Run or Substrate do not support this mode (the `cloudrun-sandbox` runtime does). Once such a broker has sent its first heartbeat it reports that it lacks the `emptyPerAgentWorkspace` capability, and creating such an agent there fails with `412 Precondition Failed`. Before that first heartbeat, the Hub may still dispatch the agent, and the Cloud Run or Substrate runtime then rejects it with an error. The capability reflects only the broker's default runtime: an agent that uses a Cloud Run or Substrate runtime profile on a broker whose default runtime is neither gets no `412`, and fails with an error when it starts.

Summary:

- **Isolation:** full — each agent has its own directory.
- **Requires git:** no (Hub-managed projects without a git remote only).
- **Best for:** independent tasks that each produce their own files, such as research or scratch work, where agents must not see each other's output.

## Choosing a sharing mode

| | Shared-plain | Worktree-per-agent | Clone-per-agent | Empty-per-agent |
|---|---|---|---|---|
| **Isolation** | None (shared dir) | Per-agent working tree | Full per-agent clone | Full per-agent directory |
| **Git required** | No | Yes | Yes | No (no git only) |
| **Starts with** | The shared files | A checkout of the branch | A checkout of the branch | An empty directory |
| **Shares history** | n/a | Yes (one clone) | No (independent clones) | n/a |
| **Typical setting** | Plain projects | Local git projects | Hub-managed git projects | Hub-managed projects without git |

A useful rule of thumb:

- **No git, collaborate on shared files** → **Shared-plain**.
- **No git, each agent works on its own** → **Empty-per-agent**.
- **Local git repo, parallel agents, one shared history** → **Worktree-per-agent**.
- **Hub-managed git project, or agents that need fully independent checkouts** → **Clone-per-agent**.

Note that the same git project used locally with worktrees may switch to clone-based provisioning once it is managed by a Hub, unless the Hub project is created with workspace mode `worktree-per-agent`. When linking a git checkout to the local workstation Hub creates the project, it is created in that mode.

## Setting the mode on a Hub project

For Hub projects, the mode is set **when the project is created** and cannot be changed afterwards. The API and CLI use three values; what `per-agent` means depends on whether the project has a git remote:

| Workspace mode value | Project with git remote | Project without git remote |
|---|---|---|
| *(not set)* | Clone-per-agent | Shared-plain |
| `shared` | Shared-plain | Shared-plain |
| `per-agent` | Clone-per-agent | Empty-per-agent |
| `worktree-per-agent` | Worktree-per-agent | Rejected (`400`): requires a git remote |

```bash
# Hub-managed project where each agent starts in an empty private directory
scion hub projects create --name scratch --workspace-mode per-agent

# Git project with one worktree per agent
scion hub projects create https://github.com/acme/widgets.git --workspace-mode worktree-per-agent
```

For a git project, only `shared` selects the shared checkout. A git project with no workspace-mode label, or with any other stored value (including a raw `shared-plain` label), resolves as Clone-per-agent and each agent gets its own clone on node-local storage.

:::caution[Unlabeled git projects on an NFS export]
Earlier releases treated an unlabeled git project as a shared checkout. After upgrading, an existing agent in such a project starts in a new clone on a Runtime Broker that does not have the NFS export mounted. Push any work in the shared checkout before you restart its agents.
:::

The Hub rejects unknown values with `400`. The mode is stored in the server-owned `scion.dev/workspace-mode` label: you cannot set or change that label directly, on create or later with an update. Creating or starting an Empty-per-agent agent on a Runtime Broker that does not support this mode fails with `412 Precondition Failed` (`unsupported_capability`). The error names the Runtime Broker and says which ones work: Docker, Podman, Apple, and Kubernetes Runtime Brokers. Upgrade an older Runtime Broker, or pick one of those; upgrading does not help a Cloud Run or Substrate Runtime Broker. Creating or starting a Worktree-per-agent agent on a Cloud Run Instances Runtime Broker (or Cloud Run Instances runtime profile; `cloudrun-sandbox` is unaffected) likewise fails with `412 Precondition Failed` (`unsupported_capability`) before any host worktree is created, naming the supported Cloud Run modes (`clone-per-agent` and `shared-plain`) and the local container Runtime Brokers (`Docker`, `Podman`, and `Apple`). See [`scion hub projects create`](/scion/reference/cli/#scion-hub) and the [Projects API](/scion/reference/api/#projects-apiv1projects).

## Runtime environment variables

Agents can discover their workspace provisioning at startup through two environment variables. The Runtime Broker sets them when it starts an agent, including on the workstation server.

### `SCION_WORKSPACE_MODE`

The canonical workspace sharing mode for the project. The Runtime Broker sets it on every agent it starts. When the project has no workspace mode, its value is `shared-plain`. That includes Hub git projects created without `--workspace-mode`, even though each of their agents gets its own clone; for those, `SCION_WORKSPACE_GIT=true` tells the agent the workspace is a git checkout. When a `worktree-per-agent` start gets a clone inside the container instead of a worktree (on Docker, Podman or Apple `container` when the worktree cannot be provisioned, and on Kubernetes without NFS workspace storage), the value is `clone-per-agent`, because that is the workspace the agent gets; that clone can be shallow (`SCION_GIT_DEPTH`).

| Value | Description |
|---|---|
| `shared-plain` | One workspace directory shared by all agents (no per-agent isolation). |
| `clone-per-agent` | Each agent has its own full git clone. |
| `worktree-per-agent` | Each agent has its own git worktree over a shared checkout. |
| `empty-per-agent` | Each agent has its own private directory that started empty (no git). |

**Example:** An agent in a Hub-managed git project created with workspace mode `per-agent` reads `SCION_WORKSPACE_MODE=clone-per-agent` to know it has a private checkout and can safely commit without affecting other agents.

### `SCION_WORKSPACE_GIT`

Present (value `"true"`) when the workspace is a git repository. Absent when the workspace is not git-backed, which is always the case for `empty-per-agent`.

`SCION_WORKSPACE_GIT` is separate from `SCION_WORKSPACE_MODE` because `shared-plain` can be either git-backed or a plain directory — the mode alone cannot disambiguate. Absent means false; there is no `"false"` string value.

**Compatibility note:** The legacy `SCION_SHARED_WORKSPACE` variable has been removed ([ptone/scion#575](https://github.com/ptone/scion/issues/575)). The broker no longer sets it, and `sciontool init` ignores it if it is present. Use `SCION_WORKSPACE_MODE=shared-plain` together with `SCION_WORKSPACE_GIT=true` to detect a shared git workspace. An agent started by an older broker that sets neither new variable is treated as not being in a shared git workspace. An agent image whose `sciontool` predates `SCION_WORKSPACE_MODE` ([ptone/scion#572](https://github.com/ptone/scion/issues/572)) reads only the legacy variable, so on a current broker it also skips the shared-workspace git setup.

### `SCION_GIT_DEPTH`

Present when the workspace is cloned per agent in the container (`clone-per-agent`, or a `worktree-per-agent` start that fell back to a clone). Records the initial git clone depth configured for the workspace: `"1"` by default (shallow clone), `"N"` when `clone_depth: N` is set on the template or profile, or `"0"` when `clone_depth: full` is set. Because an agent can deepen an existing workspace in place (`git fetch --deepen=<N>` or `git fetch --unshallow`), check `git rev-parse --is-shallow-repository` for the live checkout state.

### `SCION_GIT_SPARSE_PATHS`

Present when `sparse_paths` is configured for a `clone-per-agent` workspace. Contains a JSON array of validated repository-relative directory paths checked out in git cone mode (`--filter=blob:none` + `git sparse-checkout set --cone`). Sparse checkout is a working-tree, performance, and scope-focus feature, not an access-control boundary for agents with git remote access.

---

## Workspace Orientation & Invariants (Mandatory Boilerplate)

All Scion agents should run a **workspace orientation check** immediately upon startup. By reading `SCION_WORKSPACE_MODE`, `SCION_WORKSPACE_GIT`, and `SCION_GIT_DEPTH`, an agent can adapt its behavior to match its level of isolation.

### 1. Per-Mode Behavior Guidelines

Depending on the effective workspace sharing mode, agents must adhere to the following rules:

* **When `SCION_WORKSPACE_MODE` is `shared-plain`**:
  * **Concurrency Hazard**: You are sharing a single filesystem directory with other agents in real-time. Edits you make are immediately visible to others, and others may modify files while you are working.
  * **Non-Assumption**: Do *not* assume a file remains unchanged between the time you read it and the time you write it.
  * **Coordination**: Before making broad, structural, or disruptive filesystem changes (such as renaming directories or refactoring shared libraries), use `scion message` to coordinate with other agents or the project coordinator.
* **When `SCION_WORKSPACE_MODE` is `worktree-per-agent`**:
  * **Private Working Tree**: Your working tree `/workspace` is private and isolated. You can edit files freely without stepping on other agents' uncommitted changes.
  * **Shared Git Repo**: The underlying git repository history, local branches, and refs are shared, and the `.git` root is mounted read-only (only `objects/`, `refs/`, `logs/`, `lfs/` and your worktree's state directory are writable). Treat local branch names as a shared namespace to avoid collisions, and note that commands that rewrite `packed-refs` or root files (such as deleting a branch or tag or running `git gc`) fail cleanly inside the container.
* **When `SCION_WORKSPACE_MODE` is `clone-per-agent`**:
  * **Full Isolation**: Your clone is entirely your own. Nothing you do to the working tree, local refs, or local branches will affect any other agent's workspace.
* **Whenever `SCION_GIT_DEPTH` is set (or `git rev-parse --is-shallow-repository` is `true`)**:
  * **Shallow by Default**: Per-agent container clones (including `worktree-per-agent` starts that fell back to cloning) default to shallow depth 1 (`SCION_GIT_DEPTH=1`, `0` for full clone). Check `SCION_GIT_DEPTH` and `git rev-parse --is-shallow-repository` before running `git merge-base`, `...` diffs, two-dot ranges, `git log`/`blame`, or `git rebase`, and deepen first (`git fetch --deepen=<N>` or `git fetch --unshallow`) when history beyond the clone depth is needed.
* **When `SCION_WORKSPACE_MODE` is `empty-per-agent`**:
  * **Private, Initially Empty**: `/workspace` is your own directory. It started empty and is not a git repository.
  * **Lifetime**: It is kept across suspend/resume where storage allows, and deleted with the agent. Put anything that other agents need, or that must outlive you, in a shared directory.

### 2. The Shared-Directories Invariant

Scion allows mounting persistent **Shared Directories** (such as a shared cache or scratchpad) into agent containers. Each shared directory name must be a valid lowercase slug (`[a-z0-9][a-z0-9-]*`, at most 63 characters) and unique within the project. On the local storage layout, an invalid or duplicate shared-dir name in project settings or a start request is skipped at agent start with a warning log (`shared dirs: skipping an invalid shared-dir name; no directory is created for it`) while valid shared directories are still created and mounted; on a shared backend (`nfs`, `cloudrun-volume`, `gke-shared-volume`), an invalid shared-dir name refuses the start.

:::danger[Shared Directories are Always Shared]
**Shared directories are shared across all agents in every workspace mode — including the highly isolated `worktree-per-agent`, `clone-per-agent` and `empty-per-agent` modes.** They bypass working tree isolation. Treat shared directory paths as concurrent-access, zero-isolation storage.
:::

---

## Git Operations & Safety for Agents

When operating within a git-backed workspace (`SCION_WORKSPACE_GIT=true`), agents must follow strict safety procedures to avoid data loss and build breaks.

### 1. Working Tree Reset Safety (`-fd` vs `-fdx`)

If you need to clean or reset a working tree to get a clean slate, **always default to `git clean -fd`, never `git clean -fdx`**.

* **`git clean -fd` (Safe)**: Removes untracked files but **respects `.gitignore`**. Crucial agent-local state files, `.scion/` directory metadata, and local cached credentials survive the clean.
* **`git clean -fdx` (Dangerous)**: Deliberately ignores `.gitignore` and **deletes everything untracked**. This will wipe your `.scion/` metadata, agent state, and configurations, causing immediate container and agent dysfunction.

### 2. Rebase-After-Deletion Guidance

When a pull request or merge deletes a file, performing a `git rebase` introduces a hidden logical hazard:

* **Standard Conflicts**: If someone concurrently edits the deleted file, git will raise a `modify/delete` conflict and halt the rebase, which is easily detected.
* **Dangling References**: If a concurrent change in a *different* file adds a new reference or call to the deleted file, git sees these as disjoint changes. The rebase will complete with **no conflicts** and report a successful merge, leaving a dangling reference that breaks the build or runtime execution.

**Required Procedure**: After performing any rebase or pull that deletes a file, you must run a repository-wide `grep` search for the deleted file's name/imports to verify that no new dangling references were introduced in other files.

---

## Related workspace concepts

A few adjacent terms are worth distinguishing from the sharing mode itself:

- **Shared directory** — a persistent, mutable volume shared by the agents within one project, separate from each agent's `/workspace`.
- **Agent home** — the directory mounted as the container user's home folder, holding that agent's unique config and history.

Both are independent of which sharing mode a project uses.

## See also

- [About Workspaces](/scion/local/workspace/) — the operational guide to worktrees, mounts, and host-side backing.
- [Core Concepts](/scion/concepts/) — how workspaces fit alongside agents, projects, and the Hub.
- [Glossary](/scion/glossary/) — canonical definitions for every term used here.
