---
title: About Workspaces
---

Every Scion agent has a dedicated **Workspace**, mounted at `/workspace` inside the agent's container. In worktree-per-agent mode the agent instead works in its worktree under `/repo-root` (for a repository linked to the local workstation Hub, `/repo-root/.scion/agents/<name>/workspace`; see [Linked git projects](#linked-git-projects)); scripts should use `$PWD` or `git rev-parse --show-toplevel`. This is where the agent reads code, makes changes, and runs commands.

Scion provides flexible options for how this workspace is backed on your host machine, ranging from isolated git worktrees to direct directory mounts.

## Workspace Resolution

When you start an agent, Scion determines its workspace based on the following precedence:

1.  **Explicit Workspace** (`--workspace` flag):
    If you provide a path via `--workspace`, Scion mounts that directory directly. This works in both Git and non-Git environments.

2.  **Git Worktree** (Git repositories):
    A repository you use with Scion is linked to a Hub on its first command. On the local workstation Hub, each new agent gets a [git worktree](https://git-scm.com/docs/git-worktree) of your checkout and its own branch (section 2). On a remote Hub, and for projects linked before local worktrees existed, each agent clones the repository's remote instead. See [Linked git projects](#linked-git-projects).

3.  **Project Root / CWD** (Non-Git environments):
    If you are not in a Git repository, Scion mounts the project root (or current directory for global agents) directly.

---

## 1. Explicit Workspaces (`--workspace`)

You can tell Scion exactly which directory to use as the workspace. This is useful for:
- Working on a specific subfolder.
- Using a shared directory across multiple agents.
- Working on a registered git worktree outside the repository root, or a directory outside a non-git project.

### Absolute vs. Relative Paths

The `--workspace` (or `-w`) flag accepts both **absolute host paths** and **project-relative paths**, distinguished automatically by `filepath.IsAbs()`:

#### Absolute Paths

If you specify an absolute host path, Scion mounts that exact directory directly.

```bash
# Mount a specific absolute host path
scion start my-agent "run analysis" --workspace /home/user/my-service
```

- **Behavior**: The specified directory is mounted directly to `/workspace`. The Runtime Broker resolves symlinks and checks the path against its [Volume Source Restrictions](/scion/reference/orchestrator-settings/#volume-source-restrictions), refusing `/`, system directories, your home directory, and `~/.scion` outside the project's own workspaces and shared directories (`~/.scion/projects/<slug>/workspaces/` and `~/.scion/projects/<slug>/shared/`).
- **Isolation**: **None**. Changes made by the agent are immediately visible on the host and to any other agents sharing this directory.
- **Git**: No new worktree or branch is created automatically. In a git project, a workspace in a subdirectory of the repository or outside the repository root must already be a registered git worktree of that repository; a plain subdirectory or an unregistered path outside the repository root is refused at start (see [Git that Scion runs on the host](#git-that-scion-runs-on-the-host)).

#### Relative Paths (Contained Subdirectory Mounts)

If you specify a relative path, it is interpreted as a subdirectory scoped to your project's **logical root** (or current working directory). This allows you to confine an agent to a specific subdirectory, such as a package in a monorepo:

```bash
# Scope the agent to a project subdirectory
scion start my-agent "fix web bugs" --workspace packages/web
```

- **Behavior**: Scion resolves the subdirectory path against the project root, performs strict containment checks (preventing directory traversal and escaping via symlinks), and mounts only that subtree to `/workspace`.
- **Isolation**: The agent has **full containment** — it cannot see or access any files or folders outside of that specific subdirectory.
- **Support**: Supported for directory (non-git) projects — both linked and hub-managed. In a git repository, a subdirectory workspace must be a registered git worktree of that repository; plain subdirectories are refused at start.
- **Git-Clone Projects Limitation**: Relative `--workspace` paths are **not supported** for per-agent git (clone-based) projects and will be rejected with an error. For those projects, use an absolute path or omit the `--workspace` flag.

---

## 2. Git Worktrees

In a repository linked to the local workstation Hub, each new agent gets a git worktree of your checkout at `.scion/agents/<name>/workspace` (see [Linked git projects](#linked-git-projects) for the requirements and the checks). Agents imported from a release that ran them without a Hub keep their worktrees at the same place. Each agent has its own isolated working directory and branch, so agents can work on different branches at the same time without touching your own working directory. The rules below describe how those worktrees are set up.

### Prerequisites
- Git **2.48.0** or newer is required (for relative path support).

### Branch Resolution
Scion determines which branch to check out in the worktree:

1.  **Explicit Branch** (`--branch`, `-b`):
    ```bash
    scion start my-agent -b feature/login "add logging"
    ```
    - If the branch exists and has a worktree, Scion **reuses the existing worktree** (see below).
    - If the branch exists but has no worktree, Scion creates a new worktree for it.
    - If the branch doesn't exist, Scion creates it (based on current HEAD) and a worktree.

2.  **Agent Name Matching**:
    If you don't specify a branch, Scion checks if a branch named after the agent exists (e.g., `my-agent`).
    - **Match Found**: It behaves exactly as if you passed `-b my-agent`.
    - **No Match**: Scion creates a new branch named `my-agent` and a corresponding worktree.

### Reusing Existing Worktrees
If you request a branch that is already checked out in another worktree (e.g., by another agent or manually created), Scion detects this.
- Instead of failing or creating a conflict, Scion **mounts the existing worktree path**.
- A warning is logged: `Relying on existing worktree for branch '...'`. With the workstation server it appears in `~/.scion/server.log`, not in the CLI.
- If that worktree is your own checkout (the agent is named after the branch you have checked out), the agent edits your working tree directly.
- This allows multiple agents to collaborate on the same branch/worktree if desired.
- An existing worktree is reused only while its directory is still in place. If git still lists the branch in a worktree that no longer exists, the start fails with an error that names that path; run `git worktree remove "<path>"` in the repository and start again. Scion removes only the agent's own worktree entry, when provisioning and when cleaning up, and does not prune other worktrees (except when a Runtime Broker cannot remove a partly created worktree; it then prunes stale entries so the start can be retried).

---

## 3. Non-Git Environments

In non-git projects (where no `.git` directory is found):
- Scion defaults to mounting the **project root** (the directory containing `.scion`).
- An explicit project path on a Runtime Broker (for example from `scion hub link` or `POST /api/v1/projects/:id/providers`) must contain its own `.scion` directory or `.scion` marker file (and `.scion` cannot be a symlink pointing outside the project path); otherwise agent create, start, and restart refuse the path with `409 project_path_not_initialized` instead of mounting its parent directory. Initialize the directory with `scion init` first, or create `mkdir <path>/.scion`.
- For global agents, it defaults to the **current working directory**.
- All agents share the same files. There is no isolation or branching.

---

## 4. Hub-Managed Workspaces

When a Scion Hub is enabled, workspace strategy changes depending on the project type. The Hub supports three types of remote workspaces:

### Hub-Managed Projects (no git repository)
Hub-Managed projects allow you to create project workspaces directly through the Hub API and Web Dashboard **without an external Git repository**.
- The Hub automatically initializes a seeded `.scion` structure (`projects/<uuid>/.scion` on shared workspace storage).
- Workspace files live in `projects/<uuid>/workspace` on shared workspace storage (`nfs`, `cloudrun-volume`, `gke-shared-volume`) or `~/.scion/projects/<slug>` on local storage, and are reached by Runtime Brokers through the same shared workspace storage backend or a co-located Runtime Broker.
- You can directly download individual workspace files or generate ZIP archives of entire projects using the Hub API or Web Dashboard, making it easy to export your data.

### Git Projects (clone-based, Hub-managed)
Projects created from a remote git repository URL use **clone-based provisioning**: the agent's workspace is initialized from the repository at startup.

```bash
# Create a git project from a URL (Hub-managed)
scion hub project create https://github.com/org/repo.git
```

#### How Git Projects Work

1. The Hub stores the git remote URL and default branch as project metadata.
2. When an agent starts, the Runtime Broker injects `SCION_GIT_CLONE_URL`, `SCION_GIT_BRANCH`, and `SCION_GIT_DEPTH` as environment variables.
3. The `sciontool init` process inside the container uses a `git init` + `git fetch` strategy to provision the workspace into `/workspace`. This approach handles workspaces that may already contain `.scion` metadata or `.scion-volumes` directories, and properly clears stale artifacts before initialization.
4. A feature branch `scion/<agent-name>` is created and checked out automatically.

#### Project ID Format

Project IDs are always randomly generated UUIDs (v4). A git remote is associated metadata, not identity, so the same repository can back multiple projects, and re-creating a project from the same URL produces a new ID.

#### Agent Branch Strategy

Each agent gets its own branch named `scion/<agent-name>`. This prevents conflicts when multiple agents work on the same repository concurrently.

#### Shallow Clones & Full Clones

By default, git projects use a shallow clone with `depth=1` for fast startup. 

- **Full or Deeper Clones on Startup:** If an agent needs git history for operations like `git diff main...HEAD`, `git merge-base`, `git log`, or `git blame` from the start, set `clone_depth: full` (or an integer `N`) on the agent's template or [profile](/scion/reference/orchestrator-settings/#profiles-profiles) (see [Agent Configuration](/scion/reference/agent-config/)). At the API/env level, `GitCloneConfig` (`depth: 0`) and `SCION_GIT_DEPTH=0` represent a full, non-shallow clone.
- **Deepening Later:** Every per-agent clone container receives `SCION_GIT_DEPTH` (`1` by default, `N` for depth `N`, or `0` for full) and is oriented at startup that per-agent clones default to shallow depth 1. An agent with a shallow clone can deepen on demand inside its session:
  ```bash
  git fetch --deepen=50 origin main   # reach a merge base incrementally
  git fetch --unshallow               # fetch complete history
  ```

#### Sparse (Partial) Checkouts

For large monorepos in `clone-per-agent` mode, set `sparse_paths` (a list of repository-relative directory paths) on the agent's template, inline config, or [profile](/scion/reference/orchestrator-settings/#profiles-profiles) (see [Agent Configuration](/scion/reference/agent-config/)). When `sparse_paths` is non-empty, `sciontool init` configures cone-mode sparse checkout (`git sparse-checkout set --cone -- <paths...>`) and fetches with `--filter=blob:none`, checking out only root-level files and the listed directory subtrees. The agent's branch (`scion/<agent-name>`) and pushes work unchanged.

:::note[Not an Access-Control Boundary]
`sparse_paths` is a working-tree, performance, and scope-focus feature, **not** a security or access-control boundary. Any agent with git remote access can expand its sparse checkout or fetch other paths from the repository.
:::

#### Environment Variables

| Variable | Description | Default |
|----------|-------------|---------|
| `SCION_GIT_CLONE_URL` | URL of the repository to clone. Set by the broker from the project's clone settings only; a value in agent, settings or harness-config env is ignored | *(set by the broker)* |
| `SCION_GIT_BRANCH` | Branch to clone | `main` |
| `SCION_GIT_DEPTH` | Clone depth (set to `0` for full clone, omission defaults to shallow depth `1`) | `1` |
| `SCION_GIT_SPARSE_PATHS` | JSON array of validated cone-mode sparse-checkout directory paths for `clone-per-agent` workspaces. Set by the broker from `sparse_paths` / `GitCloneConfig.sparsePaths` only; a value in agent, settings or harness-config env is ignored | *(unset — full tree)* |
| `SCION_GIT_CHECKOUT_WORKERS` | Parallel worker count passed to `git -c checkout.workers=<N>` by commands that write a work tree. The `sciontool init` workspace checkout reads it from the agent environment. The broker's host-side shared-workspace clone and `git worktree add` read it from the broker process's own environment. The Kubernetes NFS provisioning init container is not passed it and always uses the default `16`. Values: `0` uses the CPU count `git` detects, which in containers may be the host's rather than the container's limit; `1` forces sequential checkout; `2`–`64` sets an explicit worker count | `16` |
| `SCION_GIT_TOKEN_REMOTE` | The project's git remote, as the Hub recorded it. Set by the broker only | *(none)* |

Authentication is handled via the `GITHUB_TOKEN` environment variable, injected from the project's secrets, a GitHub App installation, or your personal environment through the env-gather flow. The clone uses the token only when the clone URL is HTTPS and names the project's git remote (the same host and owner/repository as `SCION_GIT_TOKEN_REMOTE`). A personal token (a user-scoped `GITHUB_TOKEN`, an agent or storage environment variable, a token collected through env-gather, or a broker/hub-scoped secret) is offered only when the project's recorded remote is on the GitHub host (`github.com`, or the host of `github_app.api_base_url` for GitHub Enterprise), whereas a project-bound credential (the project's GitHub App installation token or a project-scoped `GITHUB_TOKEN` secret) applies to the project's recorded remote on any host. A clone URL that names another host or repository, for example through a `scion.dev/clone-url` label, is cloned without the token, and no credential helper is configured for it. On every start of an existing clone-per-agent workspace, `sciontool init` reconciles `~/.gitconfig` to remove any unscoped `credential.helper` and any stale host-scoped helper when no token is offered, and agent-start clones run without host credential helpers, extra HTTP headers, or askpass. The same rule applies to the Kubernetes workspace-provisioning init container.

The clone URL must use `https`, `ssh` (including the `git@host:path` form) or `git`. Every project repository clone path (on the Runtime Broker host, in `sciontool init` inside the container, in the Cloud Run runtime, and in the Kubernetes workspace-provisioning init container, including `worktree-per-agent` starts) checks the URL before any clone or filesystem work and refuses a local path, a `file://` or `http://` URL, a `<transport>::<address>` remote-helper form, or a URL starting with `-` (`the repository URL must use https, ssh or git; local paths and other URL schemes are not cloned`): the agent is not started. A create request answers HTTP 422, and a start fails with the same fixed message; neither repeats the URL. Clones run with `GIT_ALLOW_PROTOCOL=https:ssh:git`, `protocol.file.allow=never`, and `http.followRedirects=false`.

### Linked git projects

This section is the reference for how agents in a git repository on your machine get their
workspace; other pages link here.

A repository on your machine becomes a **linked project** when it links to a Hub: on its first
command against the local workstation Hub (no prompt), or with `scion hub link`. Run `scion init`
in the repository first. In a git repository without its own `.scion`, where the project would
otherwise fall back to the global project (no `--global` or `--project` given), `scion hub link`
and the automatic link refuse with:

```
this git repository is not a scion project yet; run 'scion init' here first (or pass --global to link the global project)
```

A `.scion`-less repository inside another scion project is not refused: it links that parent
project, so run `scion init` in the repository itself.

`scion init` adds an untracked `.scion/` to your checkout and, unless it is already ignored, appends `.scion/agents/` to your `.gitignore`. When a remote Hub is selected, `scion init` skips local container-runtime detection and does not require `scion init --machine` first.

#### On the local workstation Hub: a worktree of your checkout

A repository that links to the local workstation Hub is registered with the `worktree-per-agent`
mode. Each new agent then gets a git worktree of **your checkout** at
`.scion/agents/<name>/workspace`, on its own branch (see [Branch resolution](#branch-resolution)).
The CLI says so when the agent starts:

```
Using hub, git worktree per agent for repo <remote>
  (for a checkout linked on this machine, each agent gets a worktree of it under .scion/agents/<name>/workspace; otherwise the runtime broker makes per-agent worktrees of its own clone)
```

- **No clone and no token.** Nothing is fetched from the remote.
- **What the agent sees.** The worktree starts from your checkout's current commit, so commits you
  have not pushed are visible to the agent; uncommitted changes are not.
- **Branches land in your repository.** The agent's branch shows up in `git branch`; merge it
  directly.
- **The working directory is the worktree, not `/workspace`.** Your repository is mounted in the
  container at `/repo-root`, and the agent starts in `/repo-root/.scion/agents/<name>/workspace`.
  `/workspace` is not mounted for these agents. Scripts and instructions should use `$PWD` or
  `git rev-parse --show-toplevel` instead of a hard-coded `/workspace`.
- **Deleting an agent deletes its branch**, including commits you have not merged, unless you pass
  `--preserve-branch` to `scion delete`.
- **Git 2.48 or newer.** The first agent worktree sets `repositoryformatversion=1` and
  `extensions.relativeWorktrees` in your repository's git config. From then on, git older than 2.48
  cannot read that checkout (it reports an unknown repository extension).
- **No reincarnate** for these agents yet; to rebuild an agent's home, delete it and start it again.
- This applies to the Runtime Broker inside the workstation server. Kubernetes runtimes are not
  routed this way.

:::caution[An agent named after your checked-out branch works in your checkout]
If an agent's name matches the branch you have checked out, the agent attaches to your own
checkout, as it did before the Hub was required, and edits your working tree directly, uncommitted changes included.
The warning ("Relying on existing worktree") appears only in `~/.scion/server.log`, not in the
CLI. Give agents names that are not your current branch.
:::

Before each start, the broker checks the checkout. If a check fails, the start stops; it never
falls back to a clone. The CLI shows:

```
Error: failed to start agent via Hub: runtime broker failure: <reason> (broker code: local_worktree_refused, broker status: 409, request: <id>)
```

where `<reason>` starts with `cannot create a local worktree for this agent:` and names the cause
and the fix:

| Cause | Reason (after the prefix) |
| --- | --- |
| git too old | `git >= 2.48.0 required for worktree-per-agent mode (--relative-paths), found <version>; upgrade git on this machine` |
| not a git checkout | `the project's local path <path> is not in a git checkout; restore the checkout there, or run 'scion hub link' from the project's git checkout` |
| repository root unreadable | `git could not determine the repository root of the project's checkout at <path>; check that git can read that repository (for example, its ownership and safe.directory setting)` |
| no origin | `the project's checkout at <repo> has no origin remote, but the hub project's repository is <url>; add it with 'git remote add origin <url>'` |
| different origin | `the project's checkout at <repo> has origin <url>, but the hub project's repository is <url>; point origin at the hub project's repository, or link this checkout as its own project` |

If the repository's remote URL itself changed (for example after a rename, organization transfer, or provider migration), update the Hub project's remote and local `origin` together with `scion project set-remote <new-remote-url> --update-local`, or use **Project → Settings → General → Change Remote…** in the Web Dashboard (see [Updating a project's git remote](#updating-a-projects-git-remote)).

Agents that already have a workspace keep it: agents imported from a release that ran them without
a Hub keep their worktrees at `.scion/agents/<name>/workspace`, and agents that already have a
clone keep their clone.

#### Projects linked earlier: still cloning

The workspace mode is set when a hub project is created and cannot be changed. A repository that
was linked to the local workstation Hub by hand before local worktrees existed keeps cloning (see
the next section) until you re-link it to a new hub project. Running `scion hub unlink` and then
`scion hub link` is not enough: it re-attaches the old project. To re-link:

1. Finish the project's agents, or delete them with `scion delete <name>`.
2. Delete the hub project: `scion hub projects delete <name>`. This removes the project's agent
   records on the Hub for every broker.
3. In the repository, run `scion hub link` (or any agent command, which links automatically). The
   new project is registered with the `worktree-per-agent` mode; check with
   `scion hub projects info <name> --format json` (the text output does not show labels). When a
   git checkout that already has a local project directory (`~/.scion/project-configs/<slug>__<short-id>`)
   is linked to a new Hub project, agent commands such as `scion list`, `start`, `stop`, `resume` and
   `delete` resolve the Hub project from the link (`hub.project_id` in the project's `settings.yaml`)
   rather than the earlier local project ID in `.scion/project-id`.

#### On a remote Hub: a clone per agent

A repository linked to a remote Hub, or one of the projects above that still clones, gets
clone-based provisioning: each new agent clones the repository's remote over HTTPS inside its
container, on branch `scion/<agent-name>`. The Hub enforces one workspace strategy for the
project, whichever broker an agent lands on.

**What this means in practice:**

- **SSH credentials are not used** for workspace provisioning. Agents clone via HTTPS using `GITHUB_TOKEN`.
- **A `GITHUB_TOKEN` is required** for private repositories. Set it as a project or user secret on the Hub, or ensure it is present in your local environment (the env-gather flow will collect it; a non-interactive `scion start` or `scion resume` sends it only with `--send-env`, and fails without it naming the missing keys and the `--send-env` flag):
  ```bash
  scion hub secret set --project=my-project GITHUB_TOKEN ghp_xxxxxxxxxxxx
  ```
- **The CLI will tell you** when this mode is in effect:
  ```
  Using hub, cloning repo https://github.com/org/repo.git
  ```
- **The agent works from the remote's state**, not from your checkout, and its branch reaches you only after it pushes. Merge agent work via git push and pull request.
- **Clones are shallow (`depth=1`) by default.** The Runtime Broker sets `SCION_GIT_DEPTH` (`1` by default, `N`, or `0` for full) in the container. Agents whose work needs history from the start (such as reviewers or investigators) can either deepen on demand (`git fetch --deepen=<N>` or `git fetch --unshallow`) or use `clone_depth: full` (or `N`) on their template or [profile](/scion/reference/orchestrator-settings/#profiles-profiles).

To give agents on a remote Hub git worktrees instead of separate clones, create the project with the
`worktree-per-agent` [workspace sharing mode](/scion/local/workspaces-and-sharing/): the broker then
makes a worktree per agent of its own shared clone. The mode is set when the project is created on
the Hub and cannot be changed later. `worktree-per-agent` is not supported on shared (`nfs`) project
storage for Docker, Podman, or Apple `container` runtimes (agent create, start, and restart are
refused with `412 unsupported_capability`): use `clone-per-agent` on NFS, or run the project on a
Runtime Broker using local `project_storage`.

#### Git that Scion runs on the host

The Runtime Broker and the Hub run git on the host during provisioning clones and in repositories that
agent containers can also write: your linked checkout (when it creates, lists, or removes an agent's
worktree or checks whether a branch exists), the shared clone of a `worktree-per-agent` project, and the clone of a shared-workspace
project (including the shared-workspace clone's local branch-creation fallback when the requested branch is not on the remote, and every step of a shared-workspace pull: reading the current branch, remote URL, and `HEAD`/`FETCH_HEAD` commits, fetching, fast-forwarding, and reading the pulled commit list). Before each of these commands in an existing repository,
Scion reads the repository's config (`.git/config`, and a worktree's `config.worktree`) as data and
**refuses the command, naming the key**, if the config contains an `include`/`includeIf` directive
or any key outside an allow-list, and verifies after the command that the repository config did not change during the run. This is deny-by-default: a key that is not known to be safe stops
the agent start or workspace pull rather than being ignored.

- **A repository Scion manages** (the shared checkout of a `worktree-per-agent` project, the clone
  of a shared-workspace project) allows only the keys git and Scion write for it: the core
  repository format settings, `extensions.*`, a remote's `url`/`fetch`, `branch.<name>` tracking,
  identity, `gc.auto`, `branch.autoSetupMerge`.
- **Your own linked checkout** allows those plus a wider set of keys that cannot run a command or
  redirect network traffic: `core.autocrlf`/`eol` and similar, `pull.*`/`push.*` defaults, a
  remote's `pushurl`/`tagopt`/`prune`, `branch.<name>` metadata, `color.*`, `advice.*`, `rerere.*`,
  `status.*`, `maintenance.*`, sparse-checkout toggles, `init.defaultBranch`, inert git-lfs data
  keys, `gpg.format` and `user.signingKey` (signing data only), and `submodule.<name>.update` **only**
  as `none`/`checkout`/`rebase`/`merge`, `submodule.<name>.url` **only** for an `https`/`ssh` remote.
  Four more keys are allowed only with a strictly valid value: `grep.threads` (a non-negative
  integer), `branch.<name>.vscode-merge-base` (a valid ref name), `remote.<name>.promisor` (a
  boolean) and `remote.<name>.partialclonefilter` (`blob:none`, `blob:limit=<n>`, `tree:<depth>`,
  `object:type=<type>`, `sparse:oid=<object id>`, or a `combine:` of those; `sparse:path` is refused).
  A few keys that would run a command are allowed here only because a fixed command-line setting
  overrides them on every call (`core.hooksPath`, `core.fsmonitor`, `core.pager`,
  `submodule.recurse`), so such a repository value never runs a command.
- **Refused on both** (so an agent cannot make the broker's or your own git run a command): any
  `credential.*`, `url.*.insteadOf`, `http.*`, `gpg.*` program/signing-file keys, any `*.program`,
  `alias.*`, `core.sshCommand`/`editor`, a remote's `uploadpack`/`receivepack`/`proxy`, diff/merge
  command or textconv drivers, non-standard `filter.*` drivers, and any key not on the list.
  Host-side git (including `git worktree add` and branch lookups during agent creation on a linked
  checkout) always refuses command keys outside the four pinned keys above (`core.hooksPath`,
  `core.fsmonitor`, `core.pager`, `submodule.recurse`). If a command is refused, the error names
  the offending key; remove it from the repository's `.git/config` (or `config.worktree`), and
  instead set personal git preferences in your global git config (`~/.gitconfig` /
  `git config --global`) or pass them per command with `git -c <key>=<val>` (for example,
  `git -c core.editor=vim ...`).
- **Partial clones:** a partial clone made by current git (`git clone --filter=...`, which records
  `remote.<name>.promisor` and `remote.<name>.partialclonefilter`) is allowed; git then fetches
  missing objects from that remote's own URL. `extensions.partialClone` (written by older git) and
  `index.sparse` (sparse-index checkouts) are not on the allow-list, so host-side git in such a
  repository is refused and an agent cannot start there.
- As defence in depth these commands also run with `LC_ALL=C` (dropping any inherited `LC_ALL`), with hooks, the file-system monitor and the pager
  off, signing off (`commit.gpgsign`/`tag.gpgsign`/`merge.verifySignatures` false), the `ext::`
  transport disabled and the `file://` transport allowed only for a top-level operation the user
  drives directly (`protocol.file.allow=user`; git's own indirect uses such as submodule fetches are
  blocked), submodule recursion off, and the `GIT_*` environment scrubbed (except the host operator's own
  config-file, transport and `GIT_ALLOW_PROTOCOL` settings). **Note:** a `GIT_ALLOW_PROTOCOL` set by
  the host operator overrides the `protocol.*.allow` pins.
- **Subcommand-first arguments and discovery mode:** host git (`HostGitCommand`) refuses argument lists
  that are empty or start with an option (`-`), so the first argument is always the git subcommand.
  When run in a directory with no `.git` entry and no `GIT_DIR` in the environment (discovery mode,
  including the Runtime Broker's workspace git probe), host git runs only `rev-parse` in the
  symlink-resolved directory (with `GIT_CEILING_DIRECTORIES` set to its parent when ceiling is on) and
  verifies after the command that the directory still resolves to the same path and gained no `.git`
  or `HEAD` entry.
- **git-lfs:** host-side checkouts take the LFS endpoint from the configured remote, never from a
  tracked `.lfsconfig` (which an agent could point at an arbitrary server).
  - A repository Scion manages (the shared checkout and the shared-workspace clone) and every
    provisioning clone skip the LFS smudge on the host (`GIT_LFS_SKIP_SMUDGE=1`); agents fetch LFS
    objects in-container.
  - Your linked checkout pins the endpoint derived from the `origin` remote URL, with its auth mode
    pinned to `basic` (`lfs.<endpoint>.access`), when the origin is `http(s)` **and** the committed
    `.lfsconfig` neither names its own endpoint (`lfs.url`/`pushurl`, `remote.*.lfsurl`) nor sets any
    `lfs.<url>.access`. If it does either (its objects may legitimately live on a separate server, or
    it selects an auth mode such as `negotiate`), or the origin is `ssh`/scp or absent, the smudge is
    skipped and a warning names the pointer files and says to run `git lfs pull` in the checkout.
    Scion never contacts the `.lfsconfig` endpoint.
  - The git-lfs **post-checkout hook** does not run; it only marks LFS-lockable files read-only.
  - git-lfs's own config writes are tolerated: `lfs.repositoryformatversion`, and `lfs.<url>.access`
    (only `basic`/`none`) and `lfs.<url>.locksverify` with an http(s) URL subsection.
- **Clone URL validation and token binding:** when a project is created or updated (`POST /api/v1/projects`,
  `PATCH /api/v1/projects/:id`), its `gitRepo` URL is validated before it is stored: only `https://`,
  `http://` (only when `SCION_ALLOW_INSECURE_CLONE_HTTP=1` is set on the server), `ssh://`, and
  `git@host:path` SCP-like URLs with a valid hostname and repository path are accepted (`file://`,
  `ext::`, other transport helpers, bare filesystem paths, embedded credentials, query strings,
  fragments, and control characters are rejected with `400`). Credentials are never embedded in a
  clone URL and never left in a workspace's `.git/config`. A git token is supplied only through a
  credential helper scoped to the clone URL's host (so it is offered to that host and no other, in
  particular not to an LFS endpoint), and only for an `http(s)` URL; for any other URL the token is
  ignored. On project workspace clones and shared-workspace pulls, a personal token is offered only
  when `gitRepo` is on the GitHub host (`github.com`, or the host of `github_app.api_base_url` for
  GitHub Enterprise), while a project-bound credential (the project's GitHub App installation token or
  project-scoped `GITHUB_TOKEN` secret) is offered for the project's recorded HTTPS remote on any host.
  The scoped helper also disables any other configured credential helper for the command, so nothing
  persists the token. On a shared storage layout (`server.project_storage`), the Hub provisions
  `shared-plain` git workspaces; if a Runtime Broker reaches its backstop clone path because the Hub's
  provisioning sentinel is missing, it offers the agent's git token only when the clone URL is HTTPS
  and names the project's recorded remote (`SCION_GIT_TOKEN_REMOTE`), and otherwise runs with no token
  and no host git credentials.
- **Host credentials:** a host-side command that talks to a remote (a clone, a shared-workspace
  fetch, a template import) offers no credential of the host's own. It runs without the host user's
  global and system git config, `~/.netrc`, TLS client certificates (`http.sslCert`/`http.sslKey`), Kerberos tickets, and ssh agent, keys and ssh config, and
  with credential helpers, extra HTTP headers and askpass cleared. Without a project git token it runs
  anonymously; with one, the token is the only credential. Over ssh it offers no host identity and
  checks the server's host key strictly against the host user's and the system's `known_hosts`, without
  writing them; a project token never authenticates ssh. To trust a private CA, set
  `GIT_SSL_CAINFO` (or use the system trust store); for a proxy, set `https_proxy`/`no_proxy` in the
  Hub or Runtime Broker environment.
- **ssh repository URLs on the Hub:** a clone or fetch the Hub runs itself (provisioning a
  shared-workspace project at project create or project clone, and a shared-workspace pull) refuses a
  project clone URL (its `scion.dev/clone-url` label, else `gitRepo`) that uses ssh (`ssh://`,
  `git+ssh://`, `ssh+git://` or `git@host:path`). The refusal comes before any git or filesystem work,
  as HTTP 422 with a fixed message that names no URL. With a git credential for the project (a
  project git secret, the GitHub App, or the creator's GitHub token) the message is `a project git
  secret authenticates https only; use an https repository URL`; without one it is `an ssh repository
  URL is not supported for hub-side git; use an https repository URL`. Use the repository's
  `https://` URL. Clones that a Runtime Broker or an agent runs are not affected.
- **Updating a shared workspace** (pull) re-validates the project's stored `gitRepo` URL, verifies
  that the checkout's `origin` remote URL matches `gitRepo` (`origin remote mismatch` otherwise), and
  fetches from `gitRepo` (with the project's git credential for HTTPS remotes; an SSH URL is refused,
  as above), then fast-forwards the current branch.

Your own git commands in your checkout are not affected. Scion also mounts the repository's git
metadata into agents so that an agent cannot change what git does for you or for other agents, and
**checks the repository's git config before starting the agent**:

- **Agent-start repository git config check:** Before starting an agent in a git repository
  (`worktree-per-agent`, `shared-plain`, or an explicit worktree) on Docker, Podman, or the Apple
  `container` runtime, Scion checks `.git/config`, the worktree config layers the agent can reach
  (`.git/config.worktree` and `.git/worktrees/<name>/config.worktree`), and every reachable submodule
  admin directory (`.git/modules/` and `.git/worktrees/<name>/modules/`) and index gitlink against the
  linked-checkout allow-list above. The agent's git inside the container reads these layers without
  the host-side `-c` command-line pins, so settings that name a command or a hook location
  (`core.editor`, `core.hooksPath`, `core.fsmonitor`, `core.pager`, `core.sshCommand`, `core.askpass`,
  `core.gitProxy`, `sequence.editor`, `*.program`, `alias.*`, `pager.*`, diff and merge driver
  commands, non-standard `filter.*` drivers, a remote's `uploadpack`/`receivepack`/`vcs`, and
  `uploadpack.packObjectsHook`) are **never given to agents**:
  - On Docker and Podman, the agent reads a private copy of `.git/config`. Such settings in
    `.git/config` are **left out of that copy**, the agent starts, and its status message names the
    keys left out (`agent git config: left out core.editor, ... from the agent's copy of .git/config`).
  - The same settings in a `config.worktree` layer or a submodule config, which the agent reads as
    they are, **refuse the start**, as they do on the Apple `container` runtime, where the agent reads
    `.git/config` directly.
  - Every other key outside the allow-list (`credential.*` in a raw layer, `url.*.insteadOf`,
    `http.*`, `gpg.*` signing-file keys, and so on), and `include`/`includeIf`, refuse the start
    everywhere. A refusal names every refused key in one message, with the file to edit for each.
  A root-level `.git/commondir` or
  `.git/gitdir` file in any git layout, or an unsafe submodule directory or gitlink (a symlinked
  module directory, a `.git` directory inside a submodule work tree, or a gitfile pointing outside
  `modules/`), also refuses the start. The refusal (`agent git config refused: ...`, with error code `git_config_refused`, HTTP `422` on synchronous create, start, and restart and on the asynchronous launch phase message) names every refused key (never its value or host path) and the config file to edit (`.git/config`, `config.worktree`,
  `the worktree's config.worktree`, or `modules/<name>/config` / `config.worktree`), or tells you to
  remove `.git/commondir` / `.git/gitdir` or remove/repair the submodule directory or git link. Put
  personal git preferences (`core.editor`, hooks, pager, SSH command, aliases) and credential helpers
  in your global `~/.gitconfig` or pass `-c` / `GIT_EDITOR` per command (`GIT_EDITOR=true git ...` or
  `git -c core.editor=true ...`), never in the repository config.

In the worktree layouts, the whole `.git` root is mounted **read-only**, so an agent cannot create a
root-level file git honours (such as a `commondir` that would redirect where git reads config, hooks
and refs from). Only the paths an in-container git must write are re-opened read-write: `objects/`,
`refs/`, `logs/`, the git-lfs object store (`.git/lfs`), and the agent's own worktree admin directory.
The rerere cache (`.git/rr-cache`) is re-opened read-write only if it already exists — Scion never
creates it, because creating it would turn on rerere in your own checkout. On docker and podman,
`.git/config` is served from each agent's own **private, read-only copy** in place of the shared one;
the private copy has credential-bearing settings stripped (`credential.*`, `http.extraheader`,
`http.cookiefile`, client TLS key and certificate paths `http.sslKey` and `http.sslCert` with or
without a URL subsection while keeping `http.sslCAInfo` and `http.sslCAPath`, and plaintext password
keys `sendemail.smtppass`, `imap.pass`, `git-p4.password`, and `gitcvs.dbpass`; embedded userinfo is
also scrubbed from URL-valued keys `remote.*.url`/`pushurl`/`lfsurl`/`lfspushurl`,
`lfs.url`/`pushurl`, `url.*.insteadof`/`pushinsteadof`, `http.proxy`, `remote.*.proxy`,
`submodule.*.url`, `bundle.*.uri`, `fetch.bundleuri`, `imap.host`,
`svn-remote.*.url`/`pushurl`/`commiturl`/`rewriteroot`, and `svn.commiturl`, as well as from
`branch.*.remote`, `branch.*.pushremote`, and `remote.pushdefault` when their value is a URL or
remote-helper form rather than a remote name) and is pre-seeded (the agent's branch
upstream plus `push.autoSetupRemote`) so that a bare `git push` exits 0 — without the pre-seed a bare
push fails with "no upstream branch". (In raw layers that are mounted read-only without redaction —
`config.worktree` and submodule configs — any of those credential-bearing settings refuses the agent
start.) `git push -u origin <branch>` exits 0 and reaches the remote
either way; git cannot persist the upstream (the private `.git/config` is read-only) and prints an
`error:`, but the push still succeeds.
That copy also disables automatic housekeeping (`gc.auto=0`, `maintenance.auto=false`) so routine
commands do not try to write lock files in the read-only root. Personal git preferences inside the
agent go in the agent's own global git config, which is writable, not in the repository config. On
startup, `sciontool init` adds scoped `safe.directory` entries (`<root>` and `<root>/*`) to the
agent's global `~/.gitconfig` for its mounted workspace root (`/workspace`, `SCION_WORKSPACE_PATH`,
or `/repo-root` when mounted) — never `*` and never in repository `.git/config` — so git commands
work in project-storage trees and worktrees owned by another UID. On the
Apple runtime agents read the repository's git config directly (the runtime cannot bind a single
private file), so the private-copy settings above (credential stripping, the push pre-seed, the
housekeeping defaults) do not apply there; keep credentials out of repository git config (use a
credential helper in your global git config). An Apple agent whose repository `.git/config` holds
any of the credential-bearing settings above is refused at start, naming the key that must be cleared; use a
credential helper in your global git config, or run the project on a runtime that provides the private
config copy.

A shared-workspace git project (agents sharing one checkout) is refused outright on the Apple runtime,
which cannot bind the per-agent private `.git/config`; use a worktree-per-agent project or a non-Apple
runtime.

Commit, branch creation, fetch, pull, push and rebase work normally. Because the `.git` root is
read-only, a few operations that write a lock or state file directly in it do not work inside an agent:
deleting a branch or a tag and `git fetch --prune` (all need `packed-refs.lock`), `git gc` /
`git pack-refs`, and fetching into a shallow clone. These fail cleanly, without corrupting the
repository. `git stash` still round-trips (the stash ref lives in the writable `refs/` overlay), though
it may print a cosmetic `packed-refs.lock` warning.

This applies to the worktree-per-agent and outside-root layouts, where each agent has its own
worktree. In the shared-workspace layout agents share one working tree and the `.git` root stays
writable; both the agent-start check and the host-side git controls refuse to run if a root-level
`commondir` or `gitdir` is present in the repository.

A workspace in a subdirectory of a repository, or outside the repository root, must be a registered git worktree of that repository (for an outside-root worktree, only `/repo-root/.git` and `/workspace` are mounted into the container, not the full repository root). Plain subdirectory workspaces and unregistered workspaces outside the repository root are refused at start, because the per-agent git metadata cannot be mounted for them.

On Docker and Podman, a project `.scion` that is mounted read-only — one in a registered outside-root
checkout, one in a subdirectory of the workspace, or a nested `.scion` directory inside the agent's
own workspace (config-only agents) — must already contain an `agents` directory.
The runtime masks `.scion/agents` in the container but does not create it under a read-only mount, so
when it is missing the start is refused; create it once with `mkdir <path>/.scion/agents` (`scion
init` lists `.scion/agents/` in `.gitignore`) and start the agent again.

On Kubernetes, git projects that share one repository across agents (worktree-per-agent or
shared-workspace on NFS) are not supported: use a clone-per-agent workspace, where each agent gets
its own clone of the repository, or run the project on a local or Docker, Podman, or Apple Runtime
Broker. On shared (`nfs`) project storage, Docker, Podman, and Apple `container` also refuse
`worktree-per-agent` at create, start, and restart (`412 unsupported_capability`); use
`clone-per-agent` on NFS, or run `worktree-per-agent` on a Runtime Broker using local
`project_storage`.

---

### Updating a project's git remote

Any existing **git-backed project** (whether Hub-managed or workstation-linked) can update its git remote URL—and optionally its default branch—in place without deleting and recreating the project. This covers repository renames, organization transfers, cross-provider migrations (such as GitHub to GitLab, Bitbucket, or Azure DevOps), and transport-only switches (HTTPS ↔ SSH on the same repository).

Converting a non-git project to git or clearing an existing git remote is not supported (`422`), and remote updates are refused with `409` while a workspace migration is in progress.

#### Web Dashboard

1. Open your project and go to **Settings → General**.
2. In the **Git Remote** field (above **Default Branch**), click **Change Remote…**. You can also open the same flow via the **Change remote →** link on **Integrations → GitHub** and **Integrations → Git & SCM**.
3. **Step 1 — Edit Remote**: enter the new HTTPS or SSH git remote URL (and optionally update **Default Branch**). The form checks for embedded credentials, detects the SCM provider and transport, and shows an informational notice if another project on the Hub already uses that remote. Click **Review Changes**.
4. **Step 2 — Review Impact & Confirm**: review the server dry-run impact summary (remote/transport diff, GitHub App unbind or re-bind impact, multi-provider HTTPS secret matches, SSH key and host-key pin status, affected agents, and workspace warnings). Hub admins can optionally bind a matching GitHub App installation atomically on save. Click **Update Git Remote** to apply.
5. After saving, a **Next Steps** banner links directly to any follow-up actions that apply (**Open GitHub Integration →**, **Configure SSH Key / Host Pin →**, **Manage Project Secrets →**, or the copyable `git remote set-url origin <new-clone-url>` command for workstation-linked checkouts). If the remote moved off the configured GitHub host, **Integrations → GitHub** is hidden immediately.

#### CLI (`scion project set-remote`)

```bash
# Preview the impact without applying changes
scion project set-remote https://gitlab.com/acme/widgets.git --dry-run

# Interactive update (previews impact first, then prompts to confirm)
scion project set-remote https://gitlab.com/acme/widgets.git

# Non-interactive update targeting a named project and updating the default branch
scion project set-remote my-project git@gitlab.com:acme/widgets.git --default-branch main --yes

# Update a workstation-linked project and its local checkout's 'origin' remote together
scion project set-remote https://gitlab.com/acme/widgets.git --update-local --yes
```

Key flags (see the [CLI Reference](/scion/reference/cli/#scion-project) for the full list):

- `--dry-run`: compute and print the server impact preview without mutating the Hub or local git config.
- `--default-branch <branch>`: update `scion.dev/default-branch` in the same request (pass `""` to reset to implicit `main`).
- `--no-reconcile-agents`: leave existing agents' stored clone URLs unchanged instead of reconciling them.
- `--github-installation-id <id>`: Hub-admin-only flag to atomically bind an active GitHub App installation for the new remote.
- `--update-local`: after the Hub update succeeds, verify that the current working directory (or `--project <path>`) is a git checkout whose local `.scion` project matches the updated project, then run `git remote set-url origin <new-clone-url>`. If the directory is not a git repo or belongs to a different project, the CLI refuses to mutate it and prints the manual `git remote set-url origin` command.
- `-y, --yes`: skip the interactive confirmation prompt (required when stdin is not a terminal).
- `--format json`: emit the structured `UpdateProjectGitRemoteResponse` JSON.

#### Security and integration behavior

- **Atomic metadata sync and `PATCH` drift guard**: `PUT /api/v1/projects/{id}/git-remote` atomically updates `Project.GitRemote`, `scion.dev/clone-url`, `scion.dev/source-url`, and (when supplied) `scion.dev/default-branch` so credential binding stays synchronized. `PATCH /api/v1/projects/{id}` refuses modifying `scion.dev/clone-url` to a URL whose normalized remote differs from `Project.GitRemote`.
- **GitHub App (fail-closed)**:
  - **Transport-only switches** (HTTPS ↔ SSH on the same normalized repository) preserve the existing `GitHubInstallationID`, admin binding annotation, and `GitHubExtraRepos`.
  - **Repository changes** unconditionally delete `scion.dev/github-installation-binding`, clear `GitHubInstallationID` and `GitHubExtraRepos`, and invalidate the association cache so an admin binding for one repository can never pivot to another. Existing GitHub trigger definitions are preserved but safely pause while unbound. If the new remote is on the configured GitHub host, the Hub either applies an explicit Hub-admin `--github-installation-id` re-bind or runs post-commit auto-association using creator proof (`authorizeGitHubAppAssociation`).
- **Multi-provider HTTPS secrets (`scm.multi_provider`)**: existing project secrets are never auto-deleted. The preview and response inspect secret key metadata only (never values) to report which existing project secrets match the new remote and which convention or default key names to add if none match.
- **Project Git SSH key (`git.project_ssh_key`)**: existing `SCION_GIT_SSH_KEY` secrets are preserved. Switching to an SSH remote on a new host never auto-pins `known_hosts` (no TOFU); the preview flags unpinned `host:port` targets so you can explicitly scan and pin fingerprints in **Integrations → Git & SCM** or with `scion project git-key pin-host`.
- **Workspaces and existing agents**:
  - **Existing `clone-per-agent` agents**: by default (`reconcileAgents: true`), the Hub updates `AppliedConfig.GitClone.URL` (and `Branch` if changed) in the database for existing agents whose stored clone URL matched the old remote so future restarts and reincarnations remain credential-bound. Already-running containers keep their in-container `.git/config` `origin` until updated inside the container or reincarnated. Pass `--no-reconcile-agents` to opt out.
  - **Workstation-linked `worktree-per-agent` checkouts**: the Hub never mutates your workstation filesystem. New agent starts are refused by the local checkout check until your checkout's `origin` matches the new remote; run `git remote set-url origin <new-clone-url>` in the checkout or pass `--update-local` to `scion project set-remote`.
  - **Shared workspaces (`shared-plain`) and broker-managed `worktree-per-agent` base clones**: already-provisioned checkouts on disk are not automatically deleted or re-cloned; the preview and response emit a warning explaining that existing on-disk checkouts keep their previous `origin` and history.

---

## Migrating a shared project to clone per agent

A Hub-managed project created in the `shared-plain` workspace sharing mode (either non-git or git-backed) can be migrated in place to `clone-per-agent`. This feature is gated by the [`hub.workspace_migration`](/scion/reference/experiments/#server-experiments-with-notes) experiment (alpha, off by default) and requires `project.update` permission on the project (project owner or project admin; user identities only).

### What migration does

- **Preserves your existing workspace unchanged:** the Hub moves the existing shared workspace directory into a read-write [shared directory](#5-project-shared-directories) named `orig-workspace` by default (mounted inside every agent container at `/scion-volumes/orig-workspace`). All files, including `.git`, uncommitted edits, and unpushed branches, remain intact.
- **Switches the project to `clone-per-agent`:** sets (or keeps) the project's Git remote and default branch, and updates every non-deleted agent's stored workspace configuration so its next start, restart, resume, or reincarnation clones the remote onto `scion/<agent-name>` with `/scion-volumes/orig-workspace` mounted.
- **Keeps project state:** agents, agent homes, history, settings, secrets, and templates stay in place.

### Prerequisites

- **Remote must already have the default branch:** migration never creates branches or pushes your existing workspace content to the remote. Create the repository and push its default branch before migrating.
- **Configure Git credentials beforehand:** credential setup is not part of the migration flow. Configure your project's GitHub App installation, project-scoped `GITHUB_TOKEN` secret, or project Git SSH key through the project's settings pages before starting. If the only available credential is a user-scoped secret resolved at agent dispatch time, the Hub cannot verify remote reachability during preflight and reports a `credentials_unverified` warning instead of blocking.

### Migrating from the Web Dashboard

1. Open the project in the Web Dashboard. In the project header, open the **Clone** dropdown menu (labelled **Migrate** if you hold `project.update` without Hub `project.create`) and choose **Migrate to Git (clone per agent)…**.
2. Enter the **Git remote URL** (shown read-only if the project already has one) and an optional **Default branch** (if omitted, the Hub resolves the remote's `HEAD` branch, falling back to the project's `default-branch` label or `main`). If a shared directory named `orig-workspace` already exists, a **Preserve workspace as** field appears prefilled with `orig-workspace-2`.
3. Review the live preflight checks. Blocking checks appear in red with fix links (such as the project's credentials pages, a rename field, or a retry prompt); warnings appear in amber.
4. Under **After migrating, reincarnate:**, choose whether to batch-reincarnate running agents, all agents, or none (the dialog defaults to **running** when any agent is running, and **none** otherwise).
5. Check the confirmation box and click **Migrate**. A progress stepper tracks checking, moving workspace, updating project, and (if chosen) reincarnating agents, then reloads the project once complete. While a migration is running, the project page also shows a **Workspace migration in progress** banner with a **View progress** button.

### Migrating from the CLI

Use `scion project migrate-workspace` (not available in agent mode; available on Windows):

```bash
# Preview preflight checks without making changes
scion project migrate-workspace --to clone-per-agent \
  --git-remote https://github.com/org/repo --dry-run

# Migrate and switch agents on their next restart (CLI defaults to --reincarnate none)
scion project migrate-workspace --to clone-per-agent \
  --git-remote https://github.com/org/repo --yes

# Migrate and immediately batch-reincarnate running agents
scion project migrate-workspace --to clone-per-agent \
  --git-remote https://github.com/org/repo --reincarnate running --yes

# Later, batch-reincarnate any running agents still on the old workspace
scion project migrate-workspace --reincarnate-stale --yes
```

Key flags:

| Flag | Description |
| --- | --- |
| `--to clone-per-agent` | Target workspace sharing mode (required unless `--reincarnate-stale` is set). |
| `--git-remote <url>` | Git remote URL (`https://`, `ssh://`, `git@host:path`, or `git://`; no embedded credentials). Required for non-git projects; must match the existing remote for git shared projects. |
| `--branch <name>` | Optional default branch. Resolved from the remote's `HEAD` when omitted. |
| `--preserve-as <name>` | Shared directory name for the preserved workspace (default: `orig-workspace`). |
| `--reincarnate <scope>` | Post-commit batch reincarnation scope: `none` (CLI default), `running`, or `all`. With `--reincarnate-stale`, accepts `running` (default) or `all`. |
| `--reincarnate-stale` | Batch-reincarnate running agents still on the old workspace from the latest completed migration. Cannot be combined with `--dry-run`, `--to`, `--git-remote`, `--branch`, or `--preserve-as`. |
| `--dry-run` | Run preflight checks and print the preflight table without migrating. |
| `-y`, `--yes` | Skip the interactive confirmation prompt (required when non-interactive or with `--json` / `--format json`). |
| `--no-wait` | Return as soon as the Hub accepts the migration instead of polling to completion. |
| `--json`, `--format json` | Emit structured JSON output. |

Exit codes:

| Code | Meaning |
| --- | --- |
| `0` | Migration completed, accepted with `--no-wait`, or `--dry-run` passed with no blocking checks. |
| `1` | General error (invalid flags, authentication or network failure, or `hub.workspace_migration` disabled). |
| `2` | Preflight blocked (HTTP `409`, or a blocking check during `--dry-run`). |
| `3` | Migration completed with warnings (`completed_with_warnings`). Prints `Error Code`, `Error Detail`, and any per-agent reincarnation table; when `Error Code` is `reincarnate_requires_user`, prints a `Next Step` hint to run `scion project migrate-workspace --reincarnate-stale`. |
| `4` | Migration failed and rolled back (`failed`). |
| `5` | Migration requires administrator attention (`needs_attention`). |

### How agents are affected

- **Stopped and suspended agents:** their stored workspace configuration is rewritten when the migration commits. On their next start, resume, or reincarnation, each agent receives a fresh clone on `scion/<agent-name>` with `/scion-volumes/orig-workspace` mounted while keeping its agent home and history.
- **Transitioning agents:** any agent currently starting, stopping, suspending, deleting, or reincarnating blocks preflight with `agents_transitioning` (and aborts the migration if detected after the claim is taken). Wait a few seconds for transitions to settle and retry. While a migration claim is active, new agent creates, starts, restarts, and reincarnations are rejected with HTTP `409 workspace_migration_in_progress`.
- **Running agents:** on supported runtime and storage combinations, running agents stay running on their existing `/workspace` mount (which becomes `orig-workspace` on disk, so their reads and writes continue there) until their next restart or reincarnation, reporting a `running_agents` warning in preflight. On the `local` backend, the Hub copies `.scion` back to the project's local path while leaving `.scion` (and an empty `.scion/agents`) inside `orig-workspace` so running container mounts stay attached. Migrating with agents running is supported only for:
  - **Docker and Podman** on the `local` storage backend (without legacy split storage flags) or on a shared `nfs` backend positively identified as **NFSv3** (empty `server.project_storage.nfs.mount_options`, which uses Scion's built-in `vers=3` default, or custom `mount_options` explicitly setting `vers=3` / `nfsvers=3` with no other NFS version, and a non-empty `mount_root`), **only when the agent's Runtime Broker host OS is known to be Linux** (currently reported only for the Hub's co-located embedded Runtime Broker; macOS/darwin, unknown, and remote Runtime Brokers fail closed).
  - **Kubernetes** on a shared `nfs` backend positively identified as **NFSv3** where every declared share specifies a `pv_name` (claim-backed PVC `subPath` mount).
  - Every other runtime or storage configuration (Cloud Run, Apple Container, `cloudrun-volume`, `gke-shared-volume` / Filestore CSI, NFSv4.x, custom NFS `mount_options` omitting `vers=3`/`nfsvers=3`, legacy split storage flags, or non-Linux / unknown-OS Runtime Brokers) fails closed and blocks preflight with `running_unsupported_runtime`, so stop those running agents before migrating.

### Batch reincarnation and "still on the old workspace"

When you opt into batch reincarnation (`running` or `all`), the Hub runs a post-commit step (up to 4 agents concurrently) that stops each target agent, re-resolves its configuration, and starts a new generation with the same agent ID and slug. Each reincarnated agent receives a handoff note pointing to `/scion-volumes/<preserveAs>` for its previous workspace and noting that `/workspace` is now a fresh clone on `scion/<agent-name>`.

- Agents you do not have lifecycle permission to reincarnate are skipped and reported rather than failing the batch.
- A failed reincarnation never rolls back a committed migration. The migration finishes in state `completed_with_warnings`, lists the affected agents, and offers a **Retry** button in the dialog. On the project page, a `completed_with_warnings` migration shows a **Workspace migration completed with warnings** banner (with **View details** and **Retry** buttons) when no stale running agents remain, or a **Workspace migration completed; batch reincarnation needs your confirmation** banner (with a **Reincarnate** button) if background recovery committed the migration without a user context (`reincarnate_requires_user`).
- Any running agent whose container started before the migration's `completed_at` timestamp is tracked as **still on the old workspace**. While any such agents remain, the project page shows a **Reincarnate N agents still on the old workspace** banner with a **Reincarnate** button, and the CLI offers `scion project migrate-workspace --reincarnate-stale`.

### Preflight checks and fixes

#### Blocking checks

| Check | Cause | Fix |
| --- | --- | --- |
| `linked_project` | The project is a Linked project rather than a Hub-managed project. | Linked projects cannot be migrated in place. Create a Hub-managed git project if you want clone-per-agent provisioning. |
| `not_shared_workspace` | The project is not in `shared-plain` workspace sharing mode. | No migration needed (or the project is already `clone-per-agent`, `worktree-per-agent`, or `empty-per-agent`). |
| `remote_invalid` | Missing or invalid Git remote URL, or the URL does not match an existing git shared project's remote. | Supply a valid `https://`, `ssh://`, `git@host:path`, or `git://` URL with no embedded credentials, matching the existing remote if one is set. |
| `remote_unreachable` | The Hub could not reach the remote via `git ls-remote` with the project's credentials. | Verify the remote URL and configure project credentials (GitHub App, project `GITHUB_TOKEN` secret, or project Git SSH key). |
| `branch_missing` | The requested or resolved default branch does not exist on the remote. | Push the default branch to the remote or specify an existing branch with `--branch`. |
| `migration_active` | Another workspace migration is already active on this project. | Wait for the active migration to finish, or resolve it if it is in `needs_attention`. |
| `storage_migration_running` | A Hub project storage migration is currently running. | Retry after the storage migration completes. |
| `agents_transitioning` | One or more agents are starting, stopping, suspending, deleting, or reincarnating (or have a failed deletion). | Wait for transitions to finish (or clear failed deletions) and retry. |
| `running_unsupported_runtime` | One or more agents are running on a runtime or storage configuration that does not support in-place migration while running (only Linux co-located Docker/Podman on `local` or NFSv3-identified `nfs` with `mount_root`, and Kubernetes on NFSv3 with claim-backed `pv_name` shares, are supported). | Stop the listed running agents before migrating. |
| `preserve_dir_conflict` | A shared directory named `orig-workspace` (or your `--preserve-as` value) is already declared on the project or exists on disk. | Choose a different name with **Preserve workspace as** / `--preserve-as` (for example `orig-workspace-2`). |
| `source_missing` | The project's shared workspace directory does not exist on disk. | Verify the project's storage layout before retrying. |
| `cross_filesystem` | The project workspace and `shared-dirs/` directory sit on different filesystems. | Cross-filesystem migration is not supported in v1; ensure both paths reside on the same filesystem. |

#### Warning checks

| Check | Meaning |
| --- | --- |
| `uncommitted_changes` | The git shared workspace has uncommitted files. All files are preserved in `orig-workspace`; nothing is pushed. |
| `unpushed_commits` | The git shared workspace has commits not pushed to its upstream branch. Local git history is preserved in `orig-workspace`; nothing is pushed. |
| `workspace_git_inspect_skipped` | Read-only git inspection of the workspace was skipped or could not run, so uncommitted changes and unpushed commits could not be verified. Emitted for non-git projects (which never run hub-side `git status`), for git projects while any agent is running, transitioning, or has a failed/held deletion, or when inspection cannot run. |
| `credentials_unverified` | Only a user-scoped git secret is configured (resolved at agent dispatch), so the Hub could not verify remote reachability ahead of time. |
| `running_agents` | Lists running agents that will keep using the old workspace mount (now `orig-workspace`) until they restart or are reincarnated. |
| `local_backend_single_broker` | On the `local` storage backend, `orig-workspace` exists only on the Hub host and its co-located Runtime Broker (see caveat below). |
| `permissions_irregular` | Some files or directories in the workspace may not be writable by the agent group after moving. |

### Failure, rollback, and `needs_attention`

- **Automatic rollback before commit:** if an error occurs before the database commit succeeds, the Hub renames `<preserveAs>` back to the original workspace path (and cleans up the copied `.scion` on the `local` backend) and marks the migration `failed` with no lasting changes.
- **Leases and crash recovery:** active migration workers hold a renewable lease (30-second default TTL, renewed every 10 seconds); another Hub replica never touches a row with a live lease. If a Hub restarts or crashes mid-migration, the startup and periodic reconciler acquires expired leases and inspects on-disk state to deterministically roll forward (finalizing the move and committing if the rename already completed), roll back (if the rename did not start or failed during rollback), or escalate to `needs_attention` (`resume_ambiguous_state`) if the on-disk state is ambiguous. When background recovery rolls forward a migration that requested batch reincarnation (`running` or `all`), it has no caller identity for per-agent authorization and settles directly to `completed_with_warnings` with error code `reincarnate_requires_user` so an authorized user can trigger reincarnation via the UI banner or `scion project migrate-workspace --reincarnate-stale`.
- **No automatic rollback after commit:** once the database commit succeeds, the project is in `clone-per-agent` mode.
- **`needs_attention`:** if rollback itself fails, the migration enters `needs_attention` and **keeps the project's migration claim held** so no agent can start and no project mutation can run against a half-migrated layout. The project page displays a **Workspace migration needs administrator attention** banner showing both paths.
- **Resolving `needs_attention`:** an operator with an interactive user session and the `hub.maintenance.execute` permission can resolve the migration via the banner's **Retry** / **Abandon** buttons or `POST /api/v1/projects/{id}/workspace-migrations/{mid}/resolve` (`{"action":"retry"}` to re-attempt rollback, or `{"action":"abandon"}` to release the claim and mark the migration `failed` after manual recovery). Note that the `hub-admin` role does **not** hold `hub.maintenance.execute`; resolving requires a role that grants `hub.maintenance.execute` (such as super-admin).

:::caution[Local-backend multi-broker caveat]
On shared project storage backends (`nfs`, `cloudrun-volume`, `gke-shared-volume`), every Runtime Broker sees the preserved `orig-workspace` directory on the next agent start. On the `local` storage backend, however, `orig-workspace` exists **only on the Hub host and its co-located Runtime Broker**. After migrating to `clone-per-agent`, remote Runtime Brokers are allowed to run the project's agents, and an agent scheduled on a remote Runtime Broker will see an **empty** `/scion-volumes/orig-workspace` directory (consistent with all shared directories on the `local` backend).
:::

### Non-goals

- **Linked projects** are not supported (blocked with `linked_project`).
- **Nothing is pushed** to the remote repository; uncommitted changes and unpushed commits stay in `orig-workspace`.
- **Cross-filesystem moves** are not supported in v1.

---

## 5. Project Shared Directories

Project Shared Directories provide a persistent, mutable storage layer that can be shared between multiple agents within a single project. This is ideal for sharing build artifacts, shared caches, or state files without relying on version control or the Hub database.

### Default Scratchpad Auto-Provisioning

To ensure that newly created projects have an immediate space for agent file transfers, message attachments, and logs, the Hub can automatically provision a default shared directory named `scratchpad` upon project creation.

- **Auto-Provisioning Toggle**: This behavior is controlled by the `project_defaults.default_scratchpad` setting in the Hub's operational settings (default is **`ON` / `true`**).
- **Inbound Message Attachments**: With the `hub.attachment_artifacts` [experiment](/scion/reference/experiments/) on (on by default wherever the artifact service is ready, including the workstation server's local artifact store), chat attachments and `scion message --attach` files are delivered directly to each recipient agent's `~/.scion/inbox/<message-id>/`, and a copy is placed in the project's `scratchpad` shared directory only for project-wide space threads (see [Messaging — Attachments for agents](/scion/hosted/user/messaging/#attachments-for-agents)). When `hub.attachment_artifacts` is turned off, Scion routes message attachments (including direct messages on the local backend) through the `scratchpad` shared volume.
- **Attachment copies expire**: Copies of attachments under the scratchpad's `.attachments/` directory and in `~/.scion/inbox/` are removed after `messaging.attachment_inbox_retention_days` (default 7 days). This covers chat attachments, `scion message --attach` files, chat plugin downloads and terminal drag-and-drop uploads. Downloading an attachment from chat history is not affected.

### Managing Shared Directories

You can manage shared directories using the `scion shared-dir` CLI commands:

```bash
# Create a new shared directory
scion shared-dir create <name>

# List shared directories (and, inside an agent container, all mounted shared volumes with their kind)
scion shared-dir list

# View details about a specific shared directory or mounted shared volume
scion shared-dir info <name>

# Remove a shared directory (permanently deletes contents)
scion shared-dir remove <name>
```

Inside an agent container, `scion shared-dir list` and `scion shared-dir info` query the Hub for project shared directories and also inspect `/scion-volumes/` and `<workspace>/.scion-volumes/`, labelling each entry's `KIND` as `project` (declared project shared directory), `application` (bound Scion Application snapshot mounted at `SCION_APP_DIR`), or `volume` (other mounted shared volume such as a template or Runtime Broker `volumes:` bind mount).

### Removing a Shared Directory

Removing a shared directory deletes its data:

- **On a shared backend** (`server.project_storage.backend` `nfs`, `cloudrun-volume` or `gke-shared-volume`): removing the declaration through the Hub (Web UI or API) deletes the directory and everything in it from the shared export or volume, which every agent of the project mounts.
- **On the local backend**: unchanged. The directory on the Hub host or the co-located Runtime Broker is deleted, as before.
- **The `scratchpad` directory** cannot be removed while the Hub's project default `default_scratchpad` is on. The request is refused with `409`.

### When the Backing Directory Is Created

Creating a shared directory and creating its backing directory on disk are separate steps:

- **Local CLI (`scion shared-dir create`)** creates the backing directory immediately.
- **Hub (Web UI or API)** creates the backing directory when the shared directory is declared, if the Hub can reach the storage it belongs in: the shared export or volume (`server.project_storage.backend` `nfs`, `cloudrun-volume` or `gke-shared-volume`), a hub-managed project's storage on the Hub host, or the project's directory on a Runtime Broker running in the same server as the Hub. Otherwise it is created on first use:
  - when an agent in the project starts on a Runtime Broker. Each Runtime Broker creates the directory locally, or on the shared export or volume.
  - when a file is first written or uploaded to it through the Hub.

Until the directory exists, listing the shared directory's files through the Hub returns an empty list, and reading a file returns not found. Listing or reading never creates the directory.

A write through the Hub only creates the directory in storage the Hub itself can reach: the NFS export, a hub-managed project's storage on the Hub host, or the project's directory on a Runtime Broker running in the same server as the Hub. It never creates the directory on a remote Runtime Broker; that copy appears only when an agent of the project starts on that Runtime Broker. For a git project with no co-located Runtime Broker and no NFS storage, a write through the Hub is rejected and creates nothing.

### Mounting Shared Directories

When an agent is created in a project that has shared directories, they are automatically mounted into the agent's container.

Each shared directory's mount location depends on its `in_workspace` setting:
- **`in_workspace: false` (default):** `/scion-volumes/<name>` — mounted at the standard volume path, outside the workspace.
- **`in_workspace: true`:** `/workspace/.scion-volumes/<name>` — mounted inside the workspace tree.

A shared directory is mounted at one of these locations, not both.

By default, shared directories live on the host that runs the agent. In hosted deployments, an operator can set [`server.project_storage.backend`](/scion/reference/server-config/#project-storage-serverproject_storage) to `nfs`. Every Runtime Broker then resolves a project's shared directories (and workspaces) to the same NFS export, so agents on different Runtime Brokers share the same files. A directory that should stay on each node, such as a build cache, is a `volumes:` entry, not a shared directory; the Runtime Broker checks every `volumes:` source against its [Volume Source Restrictions](/scion/reference/orchestrator-settings/#volume-source-restrictions) and refuses paths that resolve into its control files under `~/.scion`.

### Common Patterns

Shared directories are most useful when several agents in a project need to exchange data outside of version control. The patterns below show typical setups.

#### Shared Build Caches

Agents working on the same project can reuse a compilation cache instead of rebuilding from scratch, dramatically speeding up warm builds.

```bash
# Create a shared cache, mounted outside the workspace (default)
scion shared-dir create build-cache
```

Point the toolchain's cache at the mount. For a Go project, set `GOCACHE` to the shared path in each agent (for example, in the agent's shell profile or start command):

```bash
export GOCACHE=/scion-volumes/build-cache
```

The same approach works for other caches — for example a Bazel `--output_base=/scion-volumes/build-cache`, or a `node_modules/.cache` symlinked into the mount. All agents read from and write to the same cache, so the first agent to compile a target populates it for the rest.

#### Shared Artifacts (Producer/Consumer)

One agent produces build artifacts or data files that another consumes — a build/test or build/deploy split.

```bash
scion shared-dir create artifacts
```

The **producer** agent writes its output to the mount:

```bash
go build -o /scion-volumes/artifacts/myservice ./cmd/myservice
```

The **consumer** agent picks the artifact up from the same path for testing or deployment:

```bash
/scion-volumes/artifacts/myservice --run-tests
```

Because the mount is a plain directory, no Hub round-trip or git commit is needed to hand data between agents.

#### Shared Context / Knowledge Base

A directory of reference material — design docs, research findings, or generated context — that every agent can read, and selected agents can write to.

```bash
# Read/write for agents that curate the knowledge base
scion shared-dir create knowledge --in-workspace
```

With `--in-workspace`, the directory mounts at `/workspace/.scion-volumes/knowledge`, keeping reference material alongside the code an agent is editing. A research agent writes its findings:

```bash
echo "## API rate limits: 100 req/s per token" >> /workspace/.scion-volumes/knowledge/notes.md
```

A developer agent reads them while working. To make a knowledge base read-only for consumers so they cannot accidentally overwrite curated content, create it with `--read-only`:

```bash
scion shared-dir create knowledge --read-only
```

#### Coordination Files

Lightweight, file-based signalling between agents — status markers, lock files, or simple message passing — without a message broker.

```bash
scion shared-dir create coordination
```

For example, a build agent signals that a phase is complete by writing a marker file:

```bash
# Producer signals completion
touch /scion-volumes/coordination/build.done
```

A downstream agent waits for the marker before starting its work:

```bash
# Consumer waits for the signal
until [ -f /scion-volumes/coordination/build.done ]; do sleep 5; done
```

The same pattern supports simple lock files (create a file to claim a resource, remove it to release) or drop-box message passing (write a request file, poll for a response file). Keep coordination files small and treat them as ephemeral signals rather than durable state.

### Web Dashboard File Viewer

You can browse the contents of Shared Directories and view file previews directly from the Hub's Web Dashboard. In the project view, navigate to the Shared Directories tab to inspect files, view sizes, and review content previews without needing to attach to an agent.

### Storage Backends
- **Local Workstations:** Backed by directories on the host filesystem.
- **Kubernetes:** Backed by PersistentVolumeClaims (PVCs) with project-scoped lifecycle management, ensuring data persists across pod restarts and can be accessed by any agent in the project.

---

## The `cdw` Command

Scion provides a helper command, `cdw` (Change Directory to Worktree), to quickly navigate to an agent's workspace on your host.

```bash
scion cdw <agent-name>
```

- Spawns a new shell inside the agent's workspace directory.
- Works for both managed worktrees and manual mounts (if resolvable).

Will also take a branch/worktree name outside of scion agents, most useful for getting back to main.

```bash
scion cdw <agent-name>
```

## Cleanup

When you delete an agent:
```bash
scion delete <agent-name>
```
- **Worktrees**: The worktree directory and git's entry for that one worktree are removed. Scion does not run a repository-wide `git worktree prune`, so other worktrees' entries are left alone.
- **Branches**: By default, the branch is deleted. Use `--preserve-branch` (or `-b`) to keep it.
- **Explicit Workspaces**: Directories mounted via `--workspace` are **NOT** deleted. Scion only cleans up resources it created.

:::caution[Committed is not Pushed]
Committing changes within your agent's workspace is **not** an automatic guarantee of safety.
- **`--preserve-branch` does not push:** The `--preserve-branch` (or `-b`) flag only keeps the agent's branch inside the *local* repository clone on the host/broker. It does **not** push the branch to a remote origin repository.
- **Avoid losing work:** If you are operating on an ephemeral or remote broker container (where the local clone is discarded when the agent is deleted), any unpushed commits on the agent's branch will be **permanently lost**. Always ensure your agents run `git push` (or you push manually from the workspace) to save your commits upstream before deleting the agent.
:::

---

## Git Commit Identity

Agent containers default to a neutral git identity — `Scion Agent <agent@scion.dev>` — without embedding the internal agent name, across all workspace modes (`clone-per-agent`, `shared-plain`, `worktree-per-agent`, and `empty-per-agent`).

### Precedence (Highest to Lowest)

1. **Explicit environment variables:** `GIT_AUTHOR_NAME`, `GIT_AUTHOR_EMAIL`, `GIT_COMMITTER_NAME`, and `GIT_COMMITTER_EMAIL` present in Hub-dispatched `resolvedEnv` (set via agent env, template `env`, or Hub stored env). These are preserved in `~/.scion/scion-env` for filtered-environment harnesses and are never overwritten by structured `git_identity` resolution. (Profile or broker-local env vars apply when Hub `resolvedEnv` does not already set those keys.)
2. **Template or inline `git_identity`:** `git_identity` in `scion-agent.yaml` (or inline agent create config).
3. **Project `git_identity`:** Configured on the Hub via `GET`/`PUT`/`DELETE /api/v1/projects/{id}/git-identity`. Updates take effect automatically on an agent's next start or restart.
4. **Existing git configuration:** Pre-existing `[user]` entries in `$HOME/.gitconfig` (for example from a template's `home/.gitconfig` or persistent home) when the effective structured mode is `default`.
5. **Neutral fallback default:** `Scion Agent <agent@scion.dev>`, written to `$HOME/.gitconfig` by container init only when unset.

### Structured `git_identity` Modes

| Mode | Author | Committer | Notes |
| --- | --- | --- | --- |
| `default` | Fallback (`Scion Agent <agent@scion.dev>`) or existing `.gitconfig` | Fallback or existing `.gitconfig` | Injects no `GIT_AUTHOR_*`/`GIT_COMMITTER_*` env vars. |
| `custom` | Configured `name` and `email` | Configured `name` and `email` | Both `name` and `email` are required (no control characters or newlines). |
| `delegator` | Delegating human (root human for sub-agents; prefers federated email when present) | `Scion Agent <agent@scion.dev>` | Headless agents or unresolved humans fall back to `default` with a warning log. |

Example template configuration (`scion-agent.yaml`):

```yaml
git_identity:
  mode: custom
  name: "Release Bot"
  email: "release-bot@example.com"
```

Commit trailers (such as `Co-Authored-By:` or `Signed-off-by:`) are intentionally left to templates, harnesses, and repository rules rather than enforced by Scion.
