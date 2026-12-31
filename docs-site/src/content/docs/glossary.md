---
title: Glossary
description: Standardized terminology for the Scion project.
---

This glossary defines key terms used throughout the Scion documentation and ecosystem. It is a projection of the project's canonical [`GLOSSARY.md`](https://github.com/GoogleCloudPlatform/scion/blob/main/GLOSSARY.md); when the two disagree, the root glossary wins.

:::note[Two naming rules run throughout]
- The concept formerly called *grove* is now **Project**. See [Migrating from grove names](/scion/reference/grove-removal/) for what changed.
- Bare **"broker"** is never used on its own — it is ambiguous across **Runtime Broker**, **Message Broker**, and the **Event Bus**, so it must always be qualified.
:::

## Orchestration

### Agent
An isolated worker: one LLM-plus-harness loop in its own container with its own identity, credentials, and workspace. The fundamental unit of execution in Scion.

### Sub-agent
An agent spawned by another agent; "sub" only from the orchestrating user's view, since it is a full agent in capability.

### Execution container
Any agent running the reserved built-in `shell` harness-config (no LLM harness). Users log into CLI tools inside it manually so credentials stay in the container's `$HOME` (never in `/workspace`) and are never exposed to LLM agents, and may register one in their user profile as their *default execution container* for approved commands.

### Reincarnation
Migrating an existing agent to a new *generation*: the Hub re-resolves its template, image, and harness-config, then starts it again with the same agent ID and slug and a handoff as its first task. Done with [`scion reincarnate`](/scion/reference/cli/#scion-reincarnate). Distinct from *restart* (same config) and *resume* (same harness session).

### Project
A namespace and collection of agents and configuration, represented by a `.scion` directory and usually one-to-one with a git repository. Not the same as a **Group**.

### Template
A harness-agnostic folder resource defining a generic agent — its system prompt, agent instructions, skills, services, and more — containing nothing specific to any one harness. Templates can live locally (project or global scope) or be managed as fully fledged Hub-level resources (user, project, and global scopes) with CRUD, CLI, SDK, and Web UI support. The harness-agnostic counterpart to a **Harness-config**.

### Project template bundle
A portable, versioned export artifact (`.scion-project.tgz` archive, or the same directory layout in a git folder) with a `scion-project.yaml` manifest, used to export a project or Hub project template and import it as a new project or Hub project template on any Hub. Called an *exported template* in the web UI. See [Exporting and Importing Project Templates](/scion/hosted/user/project-template-bundles/).

### Harness
The external, vendor-supplied agent software that Scion drives, such as Claude Code, Gemini CLI, Codex, or OpenCode. Provided outside Scion; Scion only configures and runs it. A harness is **not** a plugin.

### Harness-config
A named, reusable, harness-specific resource that configures a particular harness — which harness, plus its image, auth, secrets, model settings, and skills. The harness-specific counterpart to the (harness-agnostic) **Template**.

### Container-script provisioner
The script-based provisioning model (`provisioner.type: container-script`) by which a harness-config extends agent setup with a container-side `provision.py`, making harness provisioning extensible — as opposed to a compiled-in (built-in) provisioner.

### Skill
A reusable, harness-agnostic instruction snippet contributed by a template and mounted into the harness's skills directory at provisioning. Follows the open [Agent Skills](https://agentskills.io/home) convention.

### Skill Bank
The Hub-backed system for publishing, versioning, resolving, caching, and federating **Skills**. Encompasses the `scion skills` CLI, the Hub **Skill Registry**, semver + content-hash resolution, and the skills web UI — as distinct from a plain template-mounted skill file.

### Skill Registry
The Hub-side store and resolver for the **Skill Bank**: it holds published skills and their immutable versions, resolves **Skill Reference URIs**, and can federate resolution to external registries (including GitHub and GCP Vertex AI sources).

### Skill Reference URI
The addressing scheme for a **Skill**: a bare name or a `skill://<registry>/<scope>/<scopeId>/<name>@<version>` URI (with `gh://` and `gcp-skill://` variants for federated sources). Versions may be exact, a semver range, `latest`, or a `sha256:` content hash.

### Plugin
An out-of-process extension built on `hashicorp/go-plugin` (gRPC) that supplies a **Message Broker** implementation without modifying Scion core. **Harness implementations are *not* offered as plugins**; additional plugin types may be added in the future.

### Pre-Start Hook
A project-scoped or Hub-scoped shell script executed synchronously inside the agent container during initialization before the main harness starts up (via the `EventPreStart` hook point, staged at `.scion/hooks/pre-start.d/30-project-custom`). If the script exits non-zero, agent startup is aborted. This provides project owners and Hub administrators with a synchronous, blocking initialization mechanism.

### sciontool
The helper utility injected into every agent container for status reporting, metadata access, and task management.

## Runtime & Workspace

### Agent Port Forwarding
A feature that allows exposing local HTTP ports running inside an agent container through the Hub as authenticated, reverse-proxied URLs. Built on an outbound WebSocket connection from the container. Do not call it a tunnel: for raw TCP or SSH access through `scion tunnel`, see [Tunnel (Conduit user tunnel)](#tunnel-conduit-user-tunnel).

### Runtime
The container technology that executes an agent's container: Docker, Podman, Apple Container, Kubernetes, Cloud Run Instances, or Substrate (Agent Substrate actors on GKE).

### Workspace
The working directory mounted into a single agent's container at `/workspace`. How it is provisioned across a project's agents is set by the project's **workspace sharing mode**.

### Workspace sharing mode
How a project's workspace is provisioned across its agents. There are four canonical modes: **Shared-plain**, **Worktree-per-agent** and **Clone-per-agent**, plus **Empty-per-agent** for Hub-managed projects without git. The mode is chosen when the project is created and cannot be changed afterwards. "Workspace mode" is the name of the API field (`workspaceMode`) and CLI flag (`--workspace-mode`) whose values select the sharing mode. See [Workspaces & Sharing Modes](/scion/local/workspaces-and-sharing/).

### Shared-plain
A workspace sharing mode where one workspace directory is mounted into every agent with no per-agent isolation — the model used for plain (non-git) projects.

### Worktree-per-agent
A workspace sharing mode where each agent gets its own git worktree over a shared checkout, isolating working trees while sharing one clone's history (with the shared `.git` root mounted read-only into each container). Supported on repositories linked to the local workstation Hub (registered with this mode automatically; the worktrees are of your own checkout) and on Hub-managed git projects created with `worktree-per-agent` (see [Linked git projects](/scion/local/workspace/#linked-git-projects)); requires git 2.48 or later on the broker, and is not supported on Kubernetes or Cloud Run Instances (`cloudrun-sandbox` is unaffected).

### Clone-per-agent
A workspace sharing mode where each agent gets its own full git clone of the repository. It is also what a Hub git project resolves to when it has no workspace mode set: only `shared` selects the shared checkout.

### Empty-per-agent
A workspace sharing mode for Hub-managed projects without git, where each agent gets its own private directory that starts empty and is not a git repository. It is kept across suspend/resume where storage allows and deleted with the agent. Selected with workspace mode `per-agent` on a project without a git remote.

### Shared directory
A persistent, mutable volume shared by the agents within one project. Backed by host filesystem directories (local) or Kubernetes PersistentVolumeClaims (K8s). In hosted deployments, `server.project_storage` can place them (with the workspaces) on a shared NFS export or volume so they span Runtime Brokers.

### Agent home
The directory mounted as the container user's home folder, holding that agent's unique config and history.

## Hub & Hosted

### Hub
The control plane of Scion — it owns identity, auth, project registration, and state, exposes the APIs and notifications that agents and users interact with, and dispatches commands to runtime brokers. Present in both workstation and hosted mode, not only hosted.

### Runtime Broker
A service that manages the lifecycle of containerized agents on behalf of the Hub — provisioning workspaces, hydrating templates, and delegating container operations to a pluggable runtime. It is not itself a compute node. Brokers vary along two dimensions: whether they require host-level access to a container runtime (*node-bound* vs. *proxy*) and whether they run as a standalone process or are *embedded* in the Hub. See also *Managed Agent*, which bypasses the broker entirely via a direct cloud API integration.

### Node-Bound Broker
A Runtime Broker that runs on the same compute node as the containers it manages. Required for runtimes that need direct host access, such as Docker (via the daemon socket) or Apple Container (via the Virtualization framework). A node-bound broker is inherently stateful — its identity is tied to the machine it runs on, and it connects to the Hub via a persistent control channel and periodic heartbeats.

### Proxy Broker
A stateless Runtime Broker that delegates container operations to an API-mediated service such as Cloud Run or Kubernetes. Because it communicates over a network API rather than a local daemon, a proxy broker is not tied to any particular compute node and can be replicated for high availability.

### Embedded Broker
A Runtime Broker running inside the same process as the Hub server, eliminating control-channel overhead. Both node-bound and proxy brokers can be embedded. Contrast with a standalone broker, which runs as its own process and connects to the Hub remotely.

### Hosted Broker
An embedded proxy broker that serves as the platform's default compute backend. Because it is both stateless and co-located with the Hub, it can be replicated alongside Hub instances for high availability without broker-specific scheduling. Agents dispatched without an explicit broker target are routed to it automatically.

### Managed Agent
An agent whose lifecycle is managed directly by the Hub via a cloud provider API (e.g. Google Managed Agents), bypassing the Runtime Broker layer entirely. Managed agents share the same `Manager` interface and agent-label system as containerized agents, but have no container, no workspace mount, and no broker involvement. The choice between a managed agent and a brokered agent is a deployment-time decision controlled by a broker profile, not a property of the agent template.

### Profile
A named bundle of runtime broker settings selected as a unit — a runtime plus its execution settings (env, volumes, resources), default harness-config and template, image registry, secrets, and harness overrides. A runtime-broker-scoped concept; long form **Runtime Broker Profile**.

### Message Broker
The pluggable system that brokers messages between Scion actors (agents and users) and messaging surfaces — built-in brokers such as the web UI Messages view, and broker plugins to external systems like Telegram, Discord, Slack, Google Chat, and Microsoft Teams. Backs the `scion message` command. Distinct from the Runtime Broker despite the shared word.

### Broker plugin
A Message Broker implementation for a specific external messaging system (e.g. Telegram, Discord, Google Chat, Microsoft Teams), loaded through the broker plugin interface (`PluginTypeBroker`).

### Built-in broker
A Message Broker implementation shipped with Scion rather than loaded as a plugin — for example the broker that surfaces messages in the web UI's Messages view.

### Event Bus
The NATS-style pub/sub system (`pkg/broker`) that brokers and dispatches real-time change events to live web views via server-sent events, supporting the move to a more stateless Hub. Distinct from the Message Broker; currently a latent capability.

### Hub-managed project
A project whose workspace is created and managed by Scion in the hub-controlled part of the broker filesystem (`~/.scion/projects/<slug>/`), shared across the project's agents — as opposed to a Linked project that points at a pre-existing path. May be plain (no git) or git-backed.

### Linked project
A project whose workspace is a pre-existing path on a broker machine, linked to a Hub for cross-broker visibility — as opposed to a Hub-managed project. May be plain or git-backed.

### Hub list
The CLI's per-user list of Hubs, each under a nickname that `--hub` accepts, kept in `~/.scion/context.yaml` and managed with `scion hub add|list|rename|remove`. A background workstation `scion server start` (with the web server on) adds the local Hub as `local` (`--foreground` does not add it). Agent containers never read it.

### Hub nickname
A short name for a Hub in the user's **hub list** (`~/.scion/context.yaml`), such as `local` or `prod`, managed with `scion hub add|list|rename|remove`. It is accepted wherever a Hub URL is (`--hub prod`). The hub list is CLI configuration only: logins stay keyed by the Hub URL, and servers use their own `server.*` endpoint settings. See [Working with Several Hubs](/scion/hosted/user/multiple-hubs/).

### Current context
The Hub and project selected with `scion use` (alias of `scion project use`), stored per user in `~/.scion/context.yaml`. Commands use it only when flags, environment variables and the current project directory choose nothing more specific.

### Link entry
The record in the hub list that ties a local project directory to its Hub project, written by `scion hub link` (and when a command registers the project on the current Hub). It replaces pinning `hub.endpoint` in the project's settings, so a linked checkout keeps targeting its own Hub after the current context changes.

### Server
The `scion server` command group, and the single combined process it manages — one or more server components run together as a background daemon (or with `--foreground`) via `start`/`stop`/`restart`/`status`.

### Server component
One of the roles a server process can run — the Hub API, the Runtime Broker API, or the Web dashboard. A single server process may run any combination of these.

### Combo server
A server process running both the Hub and Runtime Broker components together (the default in workstation mode).

### Console (web UI mode)
The management view in the web UI's three-way header mode switcher (**Console**, **Chat**, **Terminals**), holding the left-hand navigation and the overview, project, agent, Runtime Broker, and admin pages. Distinct from **Dashboard**, which is the overview landing page (`/`) inside Console's left-hand navigation.
_Avoid_: Dashboard (when naming the mode-switcher option rather than the `/` overview page)

### Secret
A credential made available to an agent at runtime (e.g. API keys, tokens). A harness-config's `secrets` field *declares* which secrets an agent needs; the **Secret Backend** — a pluggable store (local SQLite for development, GCP Secret Manager in production, selected via `SCION_SERVER_SECRETS_BACKEND`) — *stores and resolves* them, scoped by user, project, runtime broker, or hub, and injects them into the container.

### Port Forwarding
The feature that allows users, developers, and external systems to access HTTP services running inside agent containers securely via the Hub's reverse proxy. Requests are routed over a persistent, authenticated outbound WebSocket connection from the container to the Hub. Do not call it a tunnel; that term is reserved for [Tunnel (Conduit user tunnel)](#tunnel-conduit-user-tunnel). The route `/ports/tunnel` and its error text keep their legacy names.

### Tunnel (Conduit user tunnel)
A raw TCP or SSH connection from a user's machine to a port or the SSH service inside an agent, opened with [`scion tunnel`](/scion/hosted/user/port-forwarding/#tunnels-from-your-machine-scion-tunnel) over a Conduit session with the Hub (behind the `hub.conduit` experiment). The local end is a `127.0.0.1` listener or stdin/stdout. Distinct from Port Forwarding, which serves HTTP through the Hub's proxy URLs.

### Auto-Expose
A sub-feature of port forwarding where `sciontool` periodically scans for listening TCP sockets inside the agent container (by reading `/proc/net/tcp` and `/proc/net/tcp6`), filters them by policy, and registers them with the Hub using the `auto-scan` label. Stale registrations are automatically cleaned up when the service stops listening.

### A2A Protocol
An open standard (developed by Google) for secure, structured communication between independent artificial agents. It defines a lightweight JSON-RPC 2.0 dialect over HTTP, alongside standard discovery mechanics ("Agent Cards") for advertising capabilities.

### A2A Protocol Bridge
A standalone, self-managed service that translates standard A2A JSON-RPC payloads into Scion Hub API calls and vice versa. It exposes Scion agents as standard A2A-compliant JSON-RPC endpoints, enabling multi-agent orchestration, third-party platform integrations, and desktop client federation.

### Join token
A short-lived, single-use token the Hub issues when a user creates or re-registers a Runtime Broker. The Runtime Broker host redeems it at `POST /api/v1/brokers/join` for its Runtime Broker credentials, and the token is consumed in the same step. Its lifetime defaults to 1 hour and can be set per request, from 5 minutes to 24 hours (`joinTokenTtlSeconds` on `POST /api/v1/brokers`, or `--ttl` on `scion hub brokers join-token create`). `scion runtime-broker register` creates and redeems one in a single step; `scion hub brokers join-token create` and `scion runtime-broker join` split the two across machines. See [Headless Registration with a Join Token](/scion/hosted/ha/runtime-broker/#headless-registration-with-a-join-token).

### Artifact
A published file or folder (a bundle) stored by the Hub, with numbered immutable versions and a stable reference `scion://artifact/<id>[@<seq>]` that works from any Runtime Broker and in the web UI. Owned by the publishing agent or user and homed in a project. Not a build output or a chat attachment. See [Artifacts](/scion/reference/artifacts/).

### Quota System
An advisory-lock-based enforcement system that governs resource consumption at agent and project creation. It uses fail-closed semantics and prevents reservation leaks, operating on schemas including LimitDefinition, EntitlementBinding, and UsageReservation.
_Avoid_: rate limits, usage caps

### LimitDefinition
A seeded system or custom limit configuration that defines a quota boundary within the Quota System.

### Operational Quota (`llm_units`)
A nonmonetary, weighted pacing ceiling managed by `tokenomics.operational_quotas` (independent of `tokenomics.pricing`). Seeded `llm_units` limit definitions (`llm_units_per_{agent,user,user_project,project,group}_{day,week,month}`) measure usage in `quota_millis` (thousandths of a quota unit) by applying the Hub's versioned **Quota Weight Schedule** (starter weights: `1.000` input, `5.000` output, `0.050` cache read, `1.250` cache write) to each accepted usage event at ingest. Evaluated independently across overlapping personal, project, team/group, and per-agent scopes with forward-only collection (`Collecting usage`) and four enforcement actions (`notify_only`, `pause_new`, `suspend_and_pause`, `stop_and_pause`). See [Operational Quotas & Budgets](/scion/hosted/user/operational-quotas/).

### Quota Weight Schedule
The Hub-wide, versioned decimal multiplier table (`GET`/`PUT /api/v1/admin/quota-weights`) that converts raw token buckets (`input`, `output`, `cache_read`, `cache_write`) into weighted `llm_units` (`quota_millis`). Edits increment the revision and apply prospectively without rewriting previously recorded usage.

### Runtime Broker Settings
A settings document on the Hub for one Runtime Broker (`/api/v1/runtime-brokers/{id}/settings`). Its first key, `maxAgents`, overrides the `max_agents_per_broker` limit for that Runtime Broker. The effective cap resolves from the Runtime Broker's setting, then an entitlement binding, then the hub default.
_Avoid_: Broker Settings (bare "broker"); an entitlement binding scoped to a Runtime Broker (the retired way to set a cap for one Runtime Broker)

### Runtime target ID
The opaque, stable identifier of a Runtime Broker's single runtime target, minted by the Runtime Broker instance and carried in the `runtimeTarget` registration descriptor (`{id, type, displayName}`), on Runtime Broker API objects, in `expectedRuntimeTargetId` and in an agent's pinned placement. It is not an inventory target key.
_Avoid_: target name, context, inventory target
_See also_: Inventory target key, Runtime Broker

### Inventory target key
The string (runtime name, plus context and namespace on Kubernetes) that heartbeats, start claims and recovery use to name the runtime an agent was observed on. It appears on an agent record as `appliedConfig.runtimeTarget` and `appliedConfig.runtimeTargetCandidate`. It is not a runtime target ID.
_See also_: Runtime target ID

## Users & Access

### Access Boundary
The user-facing term and UI representation of an underlying **AccessConstraint**. It defines a monotonic maximum-permissions boundary (permission ceiling) for users, group closures, or all principals. Admins can view, create, and manage access boundaries via a guided authoring workflow, previewing and dry-running changes using the built-in preview engine and effective-access integration before committing. It is not a User Access Token's boundary (the single project or the hub a UAT is bound to).
_Avoid_: access ceiling, permission boundary, role constraint
_See also_: AccessConstraint, Group, RoleBinding, User Access Token (UAT)

### Agent Authorization Role
A named authority tier (one of `none`, `readonly`, `baseline`, or `full`) assigned to an agent that governs the API scopes granted in its Hub-issued JWT. At creation, the requested or default role is capped by the project maximum and, for sub-agents, the parent agent's role. Live delegation checks separately verify the caller's authority.

### Group
A named collection of Hub users, agents and nested groups used by the Hub permissions system to assign access. This is the primary meaning of "group" in Scion. Distinct from a **Message Group** (a set of message recipients), from a **Thread Group** (a set of a project's chat threads) and from a **Project**.

### User Access Token (UAT)
A scoped, revocable bearer token (prefixed with `scion_pat_`) linked to a user account and used for non-interactive Hub authentication (e.g., CLI, CI/CD pipelines, desktop app integration). Every user access token has a boundary and carries a specific list of action permissions (scopes). Each request is allowed only when the token carries the scope and the user currently has that access. The token boundary is not an **Access Boundary**. Formerly known as a *Personal Access Token (PAT)*.
_Token boundary_: the reach of a user access token, chosen when it is created in the web UI, the CLI or the API: a single project (a project token), or the hub (a hub token), which works in every project the user can currently access and is the only boundary that can carry hub-level scopes.

### Owner-Based Access Control
An authorization model where certain resources (such as scheduled events, recurring schedules, and individual agents) are strictly restricted so they can only be viewed, updated, deleted, or managed by their respective creator (the "owner") or system-wide administrators. Enforced via owner-ID validation at the API layer.

## Messaging

### Conversation
A surface-agnostic container for a message thread, owned by the Hub. Every exchange — whether it originates in the web chat, CLI, Discord, Telegram, or another channel — is routed through a conversation. Conversations have a kind (`direct` for 1-on-1, `group` for multi-participant) and a surface that identifies where they were created. Managed via the `scion conversation` CLI command (alias `conv`) or the Web Dashboard.

### Creation tree
The set of same-project agents rooted at a single **Owner-created root** — the owner-created root agent itself plus all of its direct and transitive descendants, identified via their immutable `Ancestry` snapshot (`Ancestry[1]`, or the agent's own ID when created directly by a user). Two agents created directly by the same user start separate creation trees.

### Direct mode (message mode)
A message mode (`direct`; UI label: **Direct plus owner**) that permits messaging from the agent's origin owner plus its direct parent and direct child agents (when the counterpart is in `direct` or `tree` mode). Project owners can pierce direct mode.

### Owner (messaging)
The **origin user** recorded at `Ancestry[0]` when an agent is created. Written once by the Hub and immutable. Distinct from the mutable `agents.owner_id` column and from the **project-owner** role.

### Owner-created root
The top-level agent created directly by a human user at the root of a creation tree: `Ancestry[1]` for any descendant agent, or the agent itself when created directly by a user (`len(Ancestry) == 1`).

### Owner mode (message mode)
A message mode (`owner`) that restricts messaging to the agent's origin owner (`Ancestry[0]`). No agent-to-agent messaging is permitted in either direction. Project owners can pierce owner mode.

### Tree mode (message mode)
A message mode (`tree`; UI label: **Tree plus owner**) that permits messaging from the agent's origin owner plus same-project agents in the same creation tree that are in `tree`, `project`, or `hub` mode, or in `direct` mode when they are a direct parent or child. Project owners can pierce tree mode.

### Hub mode (message mode)
A message mode that behaves like Project mode within the agent's own project and additionally permits the agent to send direct messages across project boundaries (when cross-project messaging is enabled at the Hub and receiving-project level). A project-mode agent can receive a cross-project DM but cannot reply until granted Hub mode. Hub mode is subject to a non-escalation grant guard: an agent can only grant it to another agent if the granting agent is itself in Hub mode and has the `full` authorization role.

### Message Mode
A per-agent setting that controls which actors (users and agents) can send messages to that agent. One of six values: `none`, `owner`, `direct`, `tree`, `project` (the built-in default unless the operator sets `server.hub.default_message_mode`), or `hub`. Set by the agent's owner, a project owner, a super-admin, or a same-project full-role ancestor agent via the `set_message_mode` action; changeable at any time with immediate effect. Stored on the agent record as `message_mode`.

### Messageability
A server-computed assessment of whether a specific viewer can message a specific agent, considering the agent's message mode, the viewer's identity, ancestry relationship, and permissions. Exposed in API responses as `_messageability` with `canMessage` and `canReachViewer` booleans. Used by the UI to gate message buttons and show reachability indicators.

### Native Web Chat
The built-in interactive messaging interface in the Web Dashboard (enabled via the `web.native_chat` feature flag) that promotes chat to a top-level fourth ShellType (alongside standalone, profile, and app). It features a dedicated thread rail, unread indicators, three-state visibility filtering (Conversation/Verbose/Full), @-mention autocomplete, and cross-channel reply coherence.

### None mode (message mode)
A message mode that seals the agent from all messaging except system-plane notices and super-admin piercing. No users and no agents can message a none-mode agent through normal paths.

### Piercing (message authorization)
The ability of a privileged user to bypass an agent's message mode restrictions. Super-admins pierce all modes including none. Project owners pierce `owner`, `direct`, and `tree` modes. Piercing applies only to user identities — it is never inherited by an owner's agents.

### Project mode (message mode)
The built-in default message mode (unless the operator sets `server.hub.default_message_mode`). Any user with the `agent:message` permission in the project scope can message the agent, and any same-project agent in `project` or `hub` mode (or in `tree` mode within the same creation tree) can message it. Note that the default project-member role does not include `agent:message` — messaging requires an owner, admin, or ancestry relationship with the agent.

### Cross-project inbound policy
A project-level setting (`crossProjectInbound`) that controls whether the project accepts agent messages originating from other projects. One of three values: `none` (default — reject all), `members` (accept only when the sender's originating human is a member of this project), or `any` (accept from any project on the Hub). One of three independent controls required for cross-project messaging.

### Message Group
A set of recipients addressed by a single send, correlated by a shared `group_id`, as opposed to a direct message to one recipient. Distinct from **Group** (Hub users) and from a **Thread Group**.

### Thread Group
A named set of a project's group conversations (threads), owned by the project and shared by every project member, user or agent. A thread is in at most one thread group; adding it to another moves it. Membership is shared, while each user keeps their own sidebar order. Managed with [`scion conversation group`](/scion/reference/cli/#scion-conversation-group). Distinct from **Group** (Hub users) and from a **Message Group** (the recipients of one send).

### Notification
An event delivered when an agent reaches a tracked trigger activity (e.g. `completed`, `waiting_for_input`, `limits_exceeded`). Recipients register a **Subscription** — scoped to a single agent or to a whole project, naming which trigger activities fire it and whether an agent or a user receives it. Backs `scion notifications` and the `--notify` flag on `scion start`.

## Identity & State

### Project ID
A project's unique identifier — always a randomly generated UUID. A git remote is associated metadata, not identity, so multiple projects may share the same remote by design.

### Ancestry chain
The tracked `root → parent → child` relationship between agents that governs transitive access control.

### Phase
The infrastructure lifecycle stage of an agent container: `created`, `provisioning`, `cloning`, `starting`, `running`, `stopping`, `stopped`, `suspended`, or `error`. An agent provisioned with `scion create` and not yet started is shown as `created (not started)`.

### Activity
What a running agent is currently doing within the `running` phase, such as `initializing` (shown as "starting": the harness is not yet reading input), `thinking`, `executing`, `waiting_for_input`, `blocked`, `completed`, `limits_exceeded`, `stalled`, `offline`, or `harness_error`. Distinct from phase.

### Blocked
The activity an agent assigns to itself when intentionally waiting for an expected event (such as a child agent completing), so it is not mistaken for stalled.

### Suspend / Resume
**Suspend** tears down an agent's container while recording the intent to resume it later (phase `suspended`). **Resume** brings the agent back and *continues* its previous harness conversation (e.g. `--continue` for Claude Code, `--resume` for Gemini CLI) rather than starting fresh. Distinct from `stop`/`start`, which always begin a new session. Requires a harness that supports session resume.

### Error (crash)
The phase an agent enters when its process or container exits non-zero (a crash, OOM, or `SIGKILL`), carrying a message like `Agent crashed with exit code N`. The `error` phase is restartable: `scion start` clears it and runs a fresh session. A clean exit goes to `stopped` instead. The `error` phase also covers setup failures (e.g. a failed git clone) that happen before an agent reaches `running`.

### Harness error
The `harness_error` activity of a `running` agent whose harness process is alive at its prompt but reported that a model, API or auth error ended its turn. The reason is in the agent's message (for example `model API: APIError (status 400)`). Notifies the `HARNESS_ERROR` trigger; cleared by the harness's next prompt, model call or tool call, so a new message retries. Distinct from the `error` phase, where the harness process is dead.

### Stalled
A platform-set activity for a `running` agent whose heartbeat is still arriving (the process is alive) but that has produced no activity events within the stall threshold (`server.hub.stalled_threshold`, default 5 minutes; a value under 2 minutes falls back to the default). Indicates a hung agent. Agents whose activity is `blocked`, `idle`, `waiting_for_input`, `completed`, `limits_exceeded`, `harness_error` or `offline` are excluded, and so is an agent whose container reported live work (a process doing CPU work, such as a build or test run) within the threshold, or a tool call still in flight (for at most 60 minutes, and for only 10 when its processes make no progress). A stalled agent whose container then reports live work gets its previous activity back. An agent can be marked stalled while `initializing`, but auto-suspend never suspends it for that stall. Distinct from `offline`, which means no heartbeat for over 2 minutes.

### Auto-Suspend
A Hub behavior, off by default (`server.hub.auto_suspend_stalled`), that suspends an agent when it is marked `stalled`, reclaiming its container. Agents whose harness does not support session resume are skipped, and so are agents whose container reported live work in the last 90 seconds. When `lifecycle.idle_suspend` is enabled, an incoming message automatically wakes the agent; otherwise, a message sent with wake (`scion message --wake`, or accepting the web UI's wake prompt) resumes the agent and delivers it, and a message without wake is durably queued (`held: true`) until the agent resumes (up to 100 queued messages and 24 hours by default).

### Run intent
Whether the Hub has been asked to keep an agent running (`running`) or stopped (`stopped`). It is recorded when a lifecycle request (start, restart, wake, create-and-start, stop, suspend or delete) is accepted, before dispatch to the Runtime Broker, so it reflects the request even when the dispatch is queued or fails. Kept separately from phase and not shown in the agent's API record.

### Run ID
The identity of one run of an agent, minted by the Hub for each create, start or restart dispatch. It is applied to the runtime entry as the `scion.run_id` label and carried as the `run_id` claim in the agent's Hub token, so a delete that names a run only targets that run, not a later run of an agent with the same name.

### Start claim
A leased, per-agent claim the Hub takes for every start, restart, create-and-start, message wake, automatic recovery and reincarnation start, and while applying a queued stop, so only one of these runs at a time. A competing request gets `409 start_in_progress`, with the holder's kind and state (`live`, or `unconfirmed` when the outcome is not yet known) in `error.details`.

## Modes

The run modes form a spine of increasing infrastructure — **Workstation → Single-node hosted → HA hosted**. Two independent dimensions separate them: the **availability tier** of the control plane (whether the Hub runs as a single instance on an embedded database, or is replicated across an external one), and **Tenancy** (whether it serves one user or many). Tenancy is orthogonal and only opens up once hosted; the availability tier is fixed by the Hub's database driver (`SCION_SERVER_DATABASE_DRIVER`: `sqlite` vs. `postgres`).

| Mode | Control plane | State & durability | Tenancy | Canonical use |
|------|---------------|--------------------|---------|----------------|
| **Workstation mode** | Combo server (Hub + Runtime Broker + Web) on loopback | Embedded SQLite on that machine | Single-user | The hosted experience locally, on your own machine |
| **Single-node hosted** | One networked Hub instance on a single node | Embedded SQLite, single-volume; non-HA | Single- or multi-user | A cheap, simple networked Hub (single VM, or single Cloud Run instance + SQLite) |
| **HA hosted** | Hub replicated behind a load balancer | External managed DB (Postgres) + object storage; highly available | Single- or multi-user | A durable, always-on shared deployment (Cloud Run + Cloud SQL) |

### Workstation mode
Running a single-tenant Scion server (Hub + Runtime Broker + Web combined) on your own machine over loopback, started with `scion server start`. It is the hub that the `scion` CLI and the web dashboard on that machine run agents through; repositories link to it on their first command.

### Local mode (historical)
Running agents directly from the `scion` CLI with no Hub. Removed; Workstation mode replaces it. See the [migration page](/scion/reference/local-mode-removal/).

### Hosted mode
The umbrella term for running against a networked Hub — reachable beyond a single machine — that coordinates state across users, projects, and runtime brokers. Spans two **availability tiers**, **Single-node hosted** and **HA hosted**, distinguished by whether the control plane is a single Hub instance (on embedded SQLite or external PostgreSQL) or replicated across multiple instances (`server.hub.ha: true` / `SCION_SERVER_HUB_HA=true`, Cloud Run, or GCS with proxy auth). Orthogonal to the tier is **Tenancy** (single- vs. multi-user).

### Single-node hosted
A hosted deployment whose control plane — the Hub — runs as a single instance on one compute node, keeping state in an embedded SQLite database, with no external database. Non-HA: it accepts restart/redeploy downtime and single-volume durability in exchange for low cost and operational simplicity. Realized as a single VM (e.g. the Developer Hub or single-node-vm scripts) or a single Cloud Run instance backed by SQLite. "Single-node" scopes the control plane only — agents may run on other nodes.

### HA hosted
A hosted deployment whose control plane is replicated across multiple Hub instances behind a load balancer, backed by an external managed database (Cloud SQL Postgres) and object storage (GCS), with stateless proxy/hosted brokers. Highly available and durable — it survives node loss and redeploys without downtime — at the cost of running and paying for that external infrastructure. Realized by the Cloud Run deployment (Cloud Run with min-instances ≥ 2 plus Cloud SQL).

### Availability tier
Whether the Hub's control plane runs as a single instance (using embedded SQLite or external PostgreSQL) or is replicated across multiple instances on PostgreSQL and object storage. Multi-instance HA mode is enabled by `server.hub.ha: true` (`SCION_SERVER_HUB_HA=true`), Cloud Run (`K_SERVICE`), or `server.storage.provider: gcs` with `server.auth.mode: proxy` — selecting `SCION_SERVER_DATABASE_DRIVER=postgres` alone does not enable HA mode. One of the two dimensions that separate the hosted modes.

### Tenancy
Whether a deployment serves a single identity or many — orthogonal to the availability tier. **Single-user**: one principal, with simple auth (a workstation dev token, or one OAuth identity). **Multi-user**: many principals authenticated through an OAuth identity provider (Google or GitHub), with Hub **Groups** and access policies governing who can see and act on what. Local and Workstation modes are single-user by construction; either hosted tier can be single- or multi-user.

## Operations

### Attach
Connecting an interactive terminal to a running agent's tmux session for human-in-the-loop interaction; the agent keeps running once detached.

### Dispatch
The Hub handing an agent lifecycle command to the appropriate runtime broker for execution.

### Schedule
A time-based schedule that fires an **Action** — sending a message, dispatching (starting) an agent from a template, or running a command (`exec`) — either once (a one-shot *scheduled event*, via `--at <time>` or `--in <duration>`) or repeatedly (a recurring *schedule* on a 5-field cron expression). Backs `scion schedule`. Shares the Hub's fire core with **Trigger**.

## Triggers

Event-driven automation gated by the `hub.triggers` experiment (`scion trigger`). An external **Source** delivers an **Event** into the Hub's durable inbox; matching **Trigger** definitions evaluate rules and execute an **Action**, recording each attempt as a **Fire**.

:::note[Disambiguation]
"Trigger" is overloaded across three Scion concepts. Here, **Trigger** is the canonical project-scoped automation rule (`scion trigger`). In **Notifications**, qualify the activity that fires a subscription as a *trigger activity* (or *notification trigger*). In container/harness **Lifecycle Hooks** (such as **Pre-Start Hook**), say *hook point* or *lifecycle hook event*.
:::

### Source (triggers)
An origin that emits **Events** into a project's trigger inbox, identified by `(source_kind, source_id)` — in Stage 1, a project-owned webhook endpoint (`source_kind: "webhook"`, `scion trigger webhook`, receiving signed `POST /api/v1/hooks/{id}` requests).

### Event (triggers)
An immutable durable inbox record (`trigger_events`) captured when a **Source** delivers a payload, carrying `type`, `subject`, `dedup_key`, `attributes`, allow-listed `headers`, and a bounded JSON `payload`, processed asynchronously through the Hub's durable queue (`trigger.event`). Distinct from the internal **Event Bus** and from a one-shot *scheduled event*.

### Trigger
A project-scoped automation rule (`scion trigger`) attached to a **Source** that matches incoming **Events** and executes an **Action** under the authoring principal's recorded authority. May be paused by the Hub with a structured `status_reason` (`creator_deleted`, `target_deleted`, or `source_deleted`).

### Action (triggers / schedules)
The Hub-executed operation a **Trigger** or **Schedule** performs when it fires (`message`, `dispatch_agent`, or `exec`), sharing one fire core and recorded-authority check. Stage 1 triggers authorize `message` actions.

### Fire (triggers / schedules)
One execution attempt of a **Trigger** for a specific **Event** (unique per `(event_id, trigger_id, action_index)`), or one execution of a **Schedule**. Moves from `firing` (or `waiting` / `coalescing` / `deferred`) to a terminal status (`fired`, `skipped`, `failed`, `refused`, or `expired`), visible via `scion trigger history`.

### GitHub command (triggers)
An `@<app-slug> /<name> [args]` mention in an issue, pull request, or review comment (also accepting configured `command_mention_aliases`). The GitHub source parses it into `command` and `command_args` event attributes, and the **Project GitHub page**'s Commands table configures what each GitHub command does (including dispatching an [Installation agent](#installation-agent-triggers)). Avoid bare "command" (which collides with **Command request**) or "slash command".

### Installation agent (triggers)
An agent dispatched by a `dispatch_agent` trigger with `githubToken: installation` (the default for GitHub App sources) so it acts on GitHub as the App installation rather than a user PAT. When `agentRole` is omitted, its **Agent Authorization Role** defaults to `baseline` (configurable via project annotation `scion.io/default-installation-agent-role` or Hub `agent_defaults.default_installation_agent_role`, capped by `scion.io/max-agent-role`, Hub `default_max_agent_role`, and the rule author's delegation ceiling) and is stored on the rule with `agentRoleSource`. Avoid "bot agent" or "app agent".

### Primary project (GitHub)
The project a Hub admin pins (`PUT /api/v1/github-app/repo-routing/{owner}/{repo}`) to receive GitHub events for a repository when several projects share it. Without one, events fan out to every associated project. Avoid "main project" or "default project".

### Extra read-only repository
A repository in the same GitHub App installation account that a project lists (up to 20, behind `hub.github_extra_repos` and governed by `server.github_app.extra_repos_policy`) so its agents and Hub-side `gh://` skill resolution can read it with a separate read-only installation token. Avoid "sibling token" or "secondary repo".

### Project GitHub page
The per-project page (`/projects/{id}/github`) with **Automation**, **Agent access**, and **Connection** tabs. It is the only place GitHub automation is configured (GitHub rules on the project **Triggers** page are read-only and link back here). Avoid "GitHub settings card".

### App-shaped source (triggers)
A trigger **Source** backed by an installed provider app (GitHub today) that shares the `pkg/hub/trigger/source` seams: installation tenancy, a shared webhook route, and provider actions. Avoid "integration source".

## Observability

Scion produces two distinct families of metrics. They serve different audiences, use different prefixes, and flow through different pipelines — but both export to the same Cloud Monitoring backend.

### Infrastructure metrics
Operational health metrics for Scion as a system — the Hub process, its database connections, dispatch pipeline, broker authentication, and GCP token minting. They answer "is Scion itself healthy?" and are consumed by platform operators. Prefixes: `scion.hub.*`, `scion.db.*`, `scion.dispatch.*`.

### Agent metrics
Telemetry about what agents and their harnesses are doing — token usage, tool calls, model API latency, session counts, and cost signals. They answer "what are the agents doing and what do they cost?" and are consumed by users and project owners. Prefixes: `gen_ai.*`, `agent.*` (following OpenTelemetry Generative AI semantic conventions).

### Telemetry pipeline
The in-container OTLP receiver and forwarding pipeline (`pkg/sciontool/telemetry`) that collects traces, metrics, and logs from the harness and exports them to a cloud backend (GCP Cloud Monitoring, Cloud Trace, Cloud Logging). Requires the `scion-telemetry-gcp-credentials` secret for cloud export; without it, telemetry is collected in the container but not exported.

### Session metrics
Database-backed summaries and aggregations computed on agent session-end (aggregated by `sciontool` and delivered as a `MetricsPayload` in the StatusUpdate protocol) and stored in the Hub's `agent_session_metrics` SQL table. They provide an IDOR-safe structural view of token usage (input, output, cached, reasoning), tool execution counts, session duration, and model usage, queried via dedicated summary API endpoints and displayed in the Web Dashboard. Contrast with raw OpenTelemetry time-series metrics.
