# Scion Glossary

Scion is a container-based orchestration platform for running multiple LLM "deep agents" concurrently, each isolated in its own container, workspace, and credentials. This document fixes the preferred term for each domain concept so that code, docs, UI, and prompts share one vocabulary.

> Two naming rules run throughout: the concept formerly called *grove* is now **project** (see `docs-site/src/content/docs/reference/grove-removal.md` for what changed), and bare **"broker"** is never used on its own — it is ambiguous across three distinct concepts (**Runtime Broker**, **Message Broker**, and the **Event Bus**), so it must always be qualified (see the disambiguation rule under [Hub & Hosted](#hub--hosted)). The codebase does not yet fully match either rule; the known gaps are tracked as GitHub issues.

## Orchestration

**Lead**:
An agent that carries continuity for a project or workstream from its initial request through closure, including non-code and non-repository work. The first agent, an agent coordinating that workstream, or a human-designated lead is protected regardless of its starting template. Only a human may authorize deletion of that lead. A bounded delegated supervisor is not automatically a lead; workflow-specific role mappings belong to that workflow.
_Avoid_: initiator (for the agent role; unrelated to the `initiatorPrincipal` provenance concept).

**Agent**:
An isolated worker: one LLM-plus-harness loop in its own container with its own identity, credentials, and workspace. The fundamental unit of execution in Scion.
_Avoid_: worker, bot, instance, process

**Sub-agent**:
An agent spawned by another agent; "sub" only from the orchestrating user's view, since it is a full agent in capability.
_Avoid_: helper, thread, worker thread

**Execution container**:
Any agent running the reserved built-in `shell` harness-config (no LLM harness). Users log into CLI tools inside it manually so credentials stay in the container's `$HOME` (never in `/workspace`) and are never exposed to LLM agents, and may register one in their user profile as their *default execution container* for approved commands.
_Avoid_: shell agent, execution environment, exec profile
_See also_: Agent, Harness-config, Agent home

**Reincarnation**:
Migrating an existing agent to a new *generation*: the Hub re-resolves its template, image, and harness-config, then starts it again with the same agent ID and slug and a handoff as its first task. Done with `scion reincarnate`. Distinct from *restart* (same config) and *resume* (same harness session).

**Project**:
A namespace and collection of agents and configuration, represented by a `.scion` directory and usually one-to-one with a git repository.
_Avoid_: grove, group, repo, workspace

**Template**:
A harness-agnostic folder resource defining a generic agent — its system prompt, agent instructions, skills, services, and more — containing nothing specific to any one harness. Templates can live locally (in project or global scopes) or be managed as fully fledged Hub-level resources (user, project, and global scopes) with CRUD, CLI, SDK, and Web UI support. A default harness-config may optionally be named, but is not required.
_Avoid_: role, blueprint, profile, config
_See also_: Harness-config (its harness-specific counterpart), Skill, Project template bundle

**Project template bundle** ("bundle"):
A portable, versioned export artifact (`.scion-project.tgz` archive, or the same directory layout in a git folder) with a `scion-project.yaml` manifest, used to export a project or Hub project template and import it as a new project or Hub project template on any Hub. Called an *exported template* in the web UI.
_Avoid_: app package, project archive, plugin
_See also_: Project, Template

**Harness**:
The external, vendor-supplied agent software that Scion drives, such as Claude Code, Gemini CLI, Codex, or OpenCode. Provided outside Scion; Scion only configures and runs it.
_Avoid_: model, backend, driver, tool
_See also_: Harness-config

**Harness-config**:
A named, reusable, harness-specific resource that configures a particular harness — which harness, plus its image, auth, secrets, model settings, and skills. The harness-specific counterpart to the (harness-agnostic) **Template**, and extensible the same way via a container-script provisioner rather than compiled-in logic.
_Avoid_: harness, harness adapter, integration, plugin
_See also_: Template, Harness, Container-script provisioner

**Container-script provisioner**:
The script-based provisioning model (`provisioner.type: container-script`) by which a harness-config extends agent setup with a container-side `provision.py`, making harness provisioning extensible — as opposed to a compiled-in (built-in) provisioner.
_Avoid_: built-in provisioner, plugin provisioner, install script, provision hook

**Skill**:
A reusable, harness-agnostic instruction snippet contributed by a template and mounted into the harness's skills directory at provisioning. Follows the open [Agent Skills](https://agentskills.io/home) convention.
_Avoid_: prompt snippet, macro, plugin
_See also_: Template, Plugin, Skill Bank

**Skill Bank**:
The Hub-backed system for publishing, versioning, resolving, caching, and federating Skills. Encompasses the `scion skills` CLI, the Hub Skill Registry, semver + content-hash resolution, and the skills web UI — as distinct from a plain template-mounted skill file.
_Avoid_: skill store, skill hub, skill catalog
_See also_: Skill, Skill Registry, Skill Reference URI

**Skill Registry**:
The Hub-side store and resolver for the Skill Bank: it holds published skills and their immutable versions, resolves Skill Reference URIs, and can federate resolution to external registries (including GitHub and GCP Vertex AI sources).
_Avoid_: skill repo, skill index
_See also_: Skill Bank, Skill Reference URI

**Skill Reference URI**:
The addressing scheme for a Skill: a bare name or a `skill://<registry>/<scope>/<scopeId>/<name>@<version>` URI (with `gh://` and `gcp-skill://` variants for federated sources). Versions may be exact, a semver range, `latest`, or a `sha256:` content hash.
_Avoid_: skill path, skill locator
_See also_: Skill Bank, Skill Registry

**Plugin**:
An out-of-process extension built on `hashicorp/go-plugin` (gRPC) that supplies a Message Broker implementation without modifying Scion core. Harness implementations are *not* offered as plugins; additional plugin types may be added in future.
_Avoid_: extension, addon, module, skill
_See also_: Broker plugin, Message Broker

**Pre-Start Hook**:
A project-scoped or Hub-scoped shell script executed synchronously inside the agent container during initialization before the main harness starts up (via the `EventPreStart` hook point, staged at `.scion/hooks/pre-start.d/30-project-custom`). If the script exits non-zero, agent startup is aborted. Provides a blocking initialization mechanism for project owners and Hub administrators.
_Avoid_: startup script, provision hook, lifecycle script

**sciontool**:
The helper utility injected into every agent container for status reporting, metadata access, and task management.
_Avoid_: agent tool, scion-tool

## Runtime & Workspace

**Agent Port Forwarding**:
A feature that allows exposing local HTTP ports running inside an agent container through the Hub as authenticated, reverse-proxied URLs. Built on an outbound WebSocket connection from the container.
_Avoid_: agent tunnel, port proxy, hub reverse tunnel, web access (for raw TCP or SSH access through `scion tunnel`, see **Tunnel (Conduit user tunnel)**)
_See also_: sciontool, Tunnel (Conduit user tunnel)

**Runtime**:
The container technology that executes an agent's container: Docker, Podman, Apple Container, Kubernetes, Cloud Run Instances, or Substrate (Agent Substrate actors on GKE).
_Avoid_: backend, engine, executor, environment
_See also_: Runtime Broker, Profile

**Workspace**:
The working directory mounted into a single agent's container at `/workspace`. How it is provisioned across a project's agents is set by the project's **workspace sharing mode**.
_Avoid_: project, repo, mount

**Workspace sharing mode**:
How a project's workspace is provisioned across its agents. There are four canonical modes: **Shared-plain**, **Worktree-per-agent** and **Clone-per-agent**, plus **Empty-per-agent** for Hub-managed projects without git. The mode is chosen when the project is created (API/CLI value `shared`, `per-agent` or `worktree-per-agent`; `per-agent` resolves to Clone-per-agent for git projects and to Empty-per-agent otherwise) and cannot be changed afterwards. "Workspace mode" is used only as the name of the API field (`workspaceMode`) and CLI flag (`--workspace-mode`) whose values select the sharing mode; in prose, say "workspace sharing mode".
_Avoid_: workspace mode, isolation mode

**Shared-plain**:
A workspace sharing mode where one workspace directory is mounted into every agent with no per-agent isolation — the model used for plain (non-git) projects.
_Avoid_: shared mount, plain workspace

**Worktree-per-agent**:
A workspace sharing mode where each agent gets its own git worktree over a shared checkout, isolating working trees while sharing one clone's history (with the shared `.git` root mounted read-only into each container). Supported on repositories linked to the local workstation Hub (registered with this mode automatically; the worktrees are of your own checkout) and on Hub-managed git projects created with `worktree-per-agent` (see "Linked git projects" in the docs); not supported on Kubernetes or Cloud Run Instances (`cloudrun-sandbox` is unaffected).
_Avoid_: worktree mode, shared checkout

**Clone-per-agent**:
A workspace sharing mode where each agent gets its own full git clone of the repository. It is also what a Hub git project resolves to when it has no workspace mode set: only `shared` selects the shared checkout.
_Avoid_: clone mode, per-agent clone

**Empty-per-agent**:
A workspace sharing mode for Hub-managed projects without git, where each agent gets its own private directory that starts empty and is not a git repository. It is kept across suspend/resume where storage allows and deleted with the agent. Selected with workspace mode `per-agent` on a project without a git remote.
_Avoid_: plain-per-agent, private workspace
_See also_: Shared directory

**Shared directory**:
A persistent, mutable volume shared by the agents within one project.
_Avoid_: shared mount, shared volume, common dir

**Agent home**:
The directory mounted as the container user's home folder, holding that agent's unique config and history.
_Avoid_: home mount, config dir

## Hub & Hosted

**Hub**:
The control plane of Scion — it owns identity, auth, project registration, and state, exposes the APIs and notifications that agents and users interact with, and dispatches commands to runtime brokers. Present in both workstation and hosted mode, not only hosted.
_Avoid_: server, master, coordinator

**Runtime Broker**:
A service that manages the lifecycle of containerized agents on behalf of the Hub — provisioning workspaces, hydrating templates, and delegating container operations to a pluggable runtime. Brokers vary along two dimensions: whether they require host-level access to a container runtime (*node-bound* vs. *proxy*) and whether they run as a standalone process or are *embedded* in the Hub. Always write in full; "broker" alone is forbidden because it collides with Message Broker. See also *Managed Agent*, which bypasses the broker entirely via a direct cloud API integration.
_Avoid_: broker, node, runner, worker
_See also_: Node-Bound Broker, Proxy Broker, Embedded Broker, Hosted Broker, Managed Agent, Runtime, Profile, Message Broker (distinct concept, same word)

**Node-Bound Broker**:
A Runtime Broker that runs on the same compute node as the containers it manages. Required for runtimes that need direct host access, such as Docker (via the daemon socket) or Apple Container (via the Virtualization framework). A node-bound broker is inherently stateful — its identity is tied to the machine it runs on, and it connects to the Hub via a persistent control channel and periodic heartbeats.
_Avoid_: local broker, host broker
_See also_: Runtime Broker, Proxy Broker, Embedded Broker

**Proxy Broker**:
A stateless Runtime Broker that delegates container operations to an API-mediated service such as Cloud Run or Kubernetes. Because it communicates over a network API rather than a local daemon, a proxy broker is not tied to any particular compute node and can be replicated for high availability.
_Avoid_: remote broker, API broker, cloud broker
_See also_: Runtime Broker, Node-Bound Broker, Hosted Broker

**Embedded Broker**:
A Runtime Broker running inside the same process as the Hub server, eliminating control-channel overhead. Both node-bound and proxy brokers can be embedded. Contrast with a standalone broker, which runs as its own process and connects to the Hub remotely.
_Avoid_: inline broker, in-process broker
_See also_: Runtime Broker, Combo server, Hosted Broker

**Hosted Broker**:
An embedded proxy broker that serves as the platform's default compute backend. Because it is both stateless and co-located with the Hub, it can be replicated alongside Hub instances for high availability without broker-specific scheduling. Agents dispatched without an explicit broker target are routed to it automatically.
_Avoid_: default broker, platform broker, cloud broker
_See also_: Runtime Broker, Proxy Broker, Embedded Broker

**Managed Agent**:
An agent whose lifecycle is managed directly by the Hub via a cloud provider API (e.g. Google Managed Agents), bypassing the Runtime Broker layer entirely. Managed agents share the same `Manager` interface and agent-label system as containerized agents, but have no container, no workspace mount, and no broker involvement. The choice between a managed agent and a brokered agent is a deployment-time decision controlled by a broker profile, not a property of the agent template.
_Avoid_: cloud agent, API agent, serverless agent
_See also_: Runtime Broker, Profile

**Profile**:
A named bundle of runtime broker settings selected as a unit — a runtime plus its execution settings (env, volumes, resources), default harness-config and template, image registry, secrets, and harness overrides. A runtime-broker-scoped concept; long form **Runtime Broker Profile**.
_Avoid_: environment, runtime config, preset, runtime profile
_See also_: Runtime Broker, Runtime

**Message Broker**:
The pluggable system that brokers messages between Scion actors (agents and users) and messaging surfaces — built-in brokers such as the web UI Messages view, and broker plugins to external systems like Telegram, Discord, Slack, Google Chat, and Microsoft Teams. Backs the `scion message` command. Always write in full; "broker" alone is forbidden because it collides with Runtime Broker.
_Avoid_: broker, message bus, queue, pub/sub
_See also_: Broker plugin, Built-in broker, Plugin, Event Bus (distinct), Runtime Broker (distinct, same word)

**Broker plugin**:
A Message Broker implementation for a specific external messaging system (e.g. Telegram, Discord, Google Chat, Microsoft Teams), loaded through the broker plugin interface (`PluginTypeBroker`).
_Avoid_: connector, bridge, adapter
_See also_: Message Broker, Built-in broker, Plugin

**Built-in broker**:
A Message Broker implementation shipped with Scion rather than loaded as a plugin — for example the broker that surfaces messages in the web UI's Messages view.
_Avoid_: native broker, internal broker, default broker
_See also_: Message Broker, Broker plugin

> **Disambiguation rule:** Never use bare "broker" in prose, comments, docs, or new identifiers — always qualify it as **Runtime Broker** or **Message Broker**. Note that `pkg/broker` (NATS-style pub/sub) is *not* the Message Broker; it underpins the **Event Bus**. Existing bare usages in code are tracked for cleanup as GitHub issues.

**Event Bus**:
The NATS-style pub/sub system (`pkg/broker`) that brokers and dispatches real-time change events to live web views via server-sent events, supporting the move to a more stateless Hub. Distinct from the Message Broker; currently a latent capability.
_Avoid_: message broker, broker, change feed, live sync, event stream
_See also_: Message Broker (distinct concept)

**Hub-managed project**:
A project whose workspace is created and managed by Scion in the hub-controlled part of the broker filesystem (`~/.scion/projects/<slug>/`), shared across the project's agents — as opposed to a Linked project that points at a pre-existing path. May be plain (no git) or git-backed; git-backed hub-managed projects may share a remote with other projects. The workspace itself is the **Hub-managed workspace**.
_Avoid_: hub-native, hub-native project, hub workspace, hub-project, hosted project, cloud project

**Linked project**:
A project whose workspace is a pre-existing path on a broker machine, linked to a Hub for cross-broker visibility — as opposed to a Hub-managed project. May be plain or git-backed.
_Avoid_: local project, imported project, registered project

**Hub list**:
The CLI's per-user list of Hubs, each under a nickname that `--hub` accepts, kept in `~/.scion/context.yaml` and managed with `scion hub add|list|rename|remove`. A background workstation `scion server start` (with the web server on) adds the local Hub as `local` (`--foreground` does not add it). Agent containers never read it.

**Hub nickname**:
A short name for a Hub in the user's **hub list** (`~/.scion/context.yaml`), such as `local` or `prod`, managed with `scion hub add|list|rename|remove`. It is accepted wherever a Hub URL is (`--hub prod`). Lowercase letters, digits and `-`, at most 63 characters; one nickname per Hub URL. The hub list is CLI configuration only: logins stay keyed by the Hub URL, and servers use their own `server.*` endpoint settings.
_Avoid_: hub profile, hub alias, hub name (for the nickname), hub connection (that is the Runtime Broker's registration with a Hub)
_See also_: Hub list, Current context, Hub

**Current context**:
The Hub and project selected with `scion use` (alias of `scion project use`), stored per user in `~/.scion/context.yaml`. Commands use it only when flags, environment variables and the current project directory choose nothing more specific.
_Avoid_: current project (alone, when the Hub is meant too), default hub, active profile, kube-style context
_See also_: Hub nickname, Hub list, Link entry

**Link entry**:
The record in the hub list that ties a local project directory to its Hub project, written by `scion hub link` (and when a command registers the project on the current Hub). It replaces pinning `hub.endpoint` in the project's settings, so a linked checkout keeps targeting its own Hub after the current context changes.

**Shadowed project**:
A local directory associated with a Hub project purely for CLI routing, with no workspace content, no provider registration, and no broker involvement — as opposed to a *Linked project*, whose workspace is a real pre-existing path on a broker machine. Created by the removed `scion hub shadow`; existing ones still resolve and print a cleanup notice. Use `scion use <project>` instead.
_Avoid_: linked, mounted, cloned
_See also_: Hub-managed project

**Server**:
The `scion server` command group, and the single combined process it manages — one or more server components run together as a background daemon (or with `--foreground`) via `start`/`stop`/`restart`/`status`.
_Avoid_: daemon, service, backend

**Server component**:
One of the roles a server process can run — the Hub API, the Runtime Broker API, or the Web dashboard. A single server process may run any combination of these.
_Avoid_: service, module, role

**Combo server**:
A server process running both the Hub and Runtime Broker components together (the default in workstation mode).
_Avoid_: hub-broker, all-in-one, standalone, monolith

**Console** (web UI mode):
The management view in the web UI's three-way header mode switcher (**Console**, **Chat**, **Terminals**), holding the left-hand navigation and the overview, project, agent, Runtime Broker, and admin pages. Distinct from **Dashboard**, which is the overview landing page (`/`) inside Console's left-hand navigation.
_Avoid_: Dashboard (when naming the mode-switcher option rather than the `/` overview page)
_See also_: Native Web Chat

**Secret**:
A credential made available to an agent at runtime (e.g. API keys, tokens). A harness-config's `secrets` field *declares* which secrets an agent needs; the **Secret Backend** — a pluggable store (local SQLite for development, GCP Secret Manager in production, selected via `SCION_SERVER_SECRETS_BACKEND`) — *stores and resolves* them, scoped by runtime broker, hub, project, user, or (with `hub.agent_secrets`) agent, and injects deliverable types (`environment` and `file`) into the container (while `on_demand` secrets are fetched explicitly by agents via CLI). Also holds the Hub's signing keys and `internal` integration credentials.
_Avoid_: credential, vault, secret store, env secret
_See also_: On-demand secret, Agent Scope, Secret Request, Harness-config, Profile

**On-demand secret**:
A secret of type `on_demand`, allowed only at **project** and **agent** scope, that is never delivered to an agent container at start, restart, or during harness credential gathering (and has no `target` or `always` injection mode). Agents discover available keys with `scion secret list` and read values explicitly via `scion secret get --value KEY` (or `POST /api/v1/agent/secrets`). An on-demand secret shadows lower-scope secrets with the same name or effective environment target (plain environment variables are not shadowed). Hub- and Runtime Broker-side consumers (System One, the Hub's own project clone token, and `gh://` skill provision credentials) remain exempt. Replaces the retired `variable` secret type.
_Avoid_: variable secret, secrets.json, lazy secret
_See also_: Secret, Agent Scope, Secret Request

**Agent Scope** (agent-scoped secret):
A secret scope (`scope=agent`, keyed by the agent's stable UUID) that binds a secret to one agent. No API returns an agent-scope value to anyone but the bound agent's token; for humans, agent-scoped secrets are write-only (managed with `agent.read` for metadata and `agent.update` for writes, with no reveal), while the bound agent manages its own with `scion secret list|get|set --scope agent` (and `sciontool secret delete --scope agent`). Agent scope sits at the top of the secret precedence ladder (`runtime_broker < hub < project < user < agent`), applies to secrets only (not plain environment variables), never propagates to progeny (`allowProgeny` is rejected), persists across stop, suspend, restart, reincarnation, and soft delete, and is deleted when the agent is hard-deleted or purged. Gated by the `hub.agent_secrets` experiment.
_Avoid_: private agent env, per-agent profile, agent-only credential
_See also_: Secret, On-demand secret, Secret Request

**Port Forwarding**:
The feature that allows users, developers, and external systems to access HTTP services running inside agent containers securely via the Hub's reverse proxy. Requests are routed over a persistent, authenticated outbound WebSocket connection from the container to the Hub.
_Avoid_: tunnel (that term is reserved for **Tunnel (Conduit user tunnel)**; the route `/ports/tunnel` and its error text keep their legacy names), docker proxy, ingress
_See also_: Auto-Expose, Hub, Tunnel (Conduit user tunnel)

**Tunnel (Conduit user tunnel)**:
A raw TCP or SSH connection from a user's machine to a port or the SSH service inside an agent, opened with `scion tunnel` over a Conduit session with the Hub (behind the `hub.conduit` experiment). The local end is a `127.0.0.1` listener or stdin/stdout. Distinct from **Port Forwarding**, which serves HTTP through the Hub's proxy URLs.
_Avoid_: port forward (for this feature), SSH proxy
_See also_: Port Forwarding, sciontool

**Auto-Expose**:
A sub-feature of port forwarding where `sciontool` periodically scans for listening TCP sockets inside the agent container (by reading `/proc/net/tcp` and `/proc/net/tcp6`), filters them by policy, and registers them with the Hub using the `auto-scan` label. Stale registrations are automatically cleaned up when the service stops listening.
_Avoid_: auto-port, automatic scan, port exposure
_See also_: Port Forwarding, sciontool

**A2A Protocol**:
An open standard (developed by Google) for secure, structured communication between independent artificial agents. It defines a lightweight JSON-RPC 2.0 dialect over HTTP, alongside standard discovery mechanics ("Agent Cards") for advertising capabilities.
_See also_: A2A Protocol Bridge

**A2A Protocol Bridge**:
A standalone, self-managed service that translates standard A2A JSON-RPC payloads into Scion Hub API calls and vice versa. It exposes Scion agents as standard A2A-compliant JSON-RPC endpoints, enabling multi-agent orchestration, third-party platform integrations, and desktop client federation.
_Avoid_: A2A bridge, A2A adapter, A2A proxy
_See also_: A2A Protocol, Hub

**Join token**:
A short-lived, single-use token the Hub issues when a user creates or re-registers a Runtime Broker. The Runtime Broker host redeems it at `POST /api/v1/brokers/join` for its Runtime Broker credentials, and the token is consumed in the same step. Its lifetime defaults to 1 hour and can be set per request, from 5 minutes to 24 hours (`joinTokenTtlSeconds` on `POST /api/v1/brokers`, or `--ttl` on `scion hub brokers join-token create`). `scion runtime-broker register` creates and redeems one in a single step; `scion hub brokers join-token create` and `scion runtime-broker join` split the two across machines.
_Avoid_: registration token, bootstrap secret
_See also_: Runtime Broker, User Access Token (UAT) (a different credential)

**Deliverable**:
A general work product, such as a code change, design, report or document. Use **File / Document** for concrete content and **Artifact** for a resource published through Scion's artifact system. Not every deliverable needs artifact-system publication.
_See also_: File / Document, Artifact, Durability

**File / Document**:
Concrete content, including a file in a scratchpad. A file remains a file whether or not it is published as a Scion artifact. Its existence alone does not make it durable.
_See also_: Deliverable, Artifact, Durability

**Durability**:
The property of a deliverable being reachable by someone else after its producing agent's container has been deleted. A verified shared-volume document or pushed remote ref can be durable without artifact-system publication. Publication alone does not guarantee retention: published content may expire or be deleted.
_See also_: Deliverable, File / Document, Artifact

**Artifact**:
A published file or folder (a bundle) stored by the Hub, with numbered immutable versions and a stable reference `scion://artifact/<id>[@<seq>]` that works from any Runtime Broker and in the web UI. Owned by the publishing agent or user and homed in a project. Gated by the `hub.artifacts` experiment. Not a build output or a chat attachment.
_Avoid_: attachment, upload, build artifact
_See also_: Project, Deliverable, File / Document, Durability

**Quota System**:
An advisory-lock-based enforcement system that governs resource consumption at agent and project creation. It uses fail-closed semantics and prevents reservation leaks, operating on schemas including LimitDefinition, EntitlementBinding, and UsageReservation.
_Avoid_: rate limits, usage caps

**LimitDefinition**:
A seeded system or custom limit configuration that defines a quota boundary within the Quota System.

**Runtime Broker Settings**:
A settings document on the Hub for one Runtime Broker (`/api/v1/runtime-brokers/{id}/settings`). Its first key, `maxAgents`, overrides the `max_agents_per_broker` limit for that Runtime Broker. The effective cap resolves from the Runtime Broker's setting, then an entitlement binding, then the hub default.
_Avoid_: Broker Settings (bare "broker"); an entitlement binding scoped to a Runtime Broker (the retired way to set a cap for one Runtime Broker)

**Flat Runtime Broker**:
A Runtime Broker identity that serves exactly one runtime target, recorded as its runtime target ID; placement selects the Runtime Broker, not a profile, and agents placed on it stay pinned to that target. Gated by the `hub.flat_runtime_brokers` experiment (see `.design/flat-runtime-brokers-contract.md`).
_See also_: Runtime target ID, Runtime Broker, Profile

**Runtime target ID**:
The opaque, stable identifier of a flat Runtime Broker's single runtime target, minted by the Runtime Broker instance and carried in the `runtimeTarget` registration descriptor (`{id, type, displayName}`), on Runtime Broker API objects, in `expectedRuntimeTargetId` and in an agent's pinned placement. It is not an inventory target key.
_Avoid_: target name, context, inventory target
_See also_: Inventory target key, Flat Runtime Broker

**Inventory target key**:
The `auxiliaryRuntimeIdentity` string (runtime name, plus context and namespace on Kubernetes) that heartbeats, start claims and recovery use to name the runtime an agent was observed on. It appears as `appliedConfig.runtimeTarget`/`runtimeTargetCandidate`, `hubclient.AgentHeartbeat.RuntimeTarget` and the Hub-side heartbeat agent type. It is not a runtime target ID.
_See also_: Runtime target ID

## Users & Access

**Access Boundary**:
The user-facing term and UI representation of an underlying **AccessConstraint**. It defines a monotonic maximum-permissions boundary (permission ceiling) for users, group closures, or all principals. Admins can view, create, and manage access boundaries via a guided authoring workflow, previewing and dry-running changes using the built-in preview engine and effective-access integration before committing. It is not a User Access Token's boundary (the single project or the hub a UAT is bound to).
_Avoid_: access ceiling, permission boundary, role constraint
_See also_: AccessConstraint, Group, RoleBinding, User Access Token (UAT)

**Agent Authorization Role**:
A named authority tier (one of `none`, `readonly`, `baseline`, or `full`) assigned to an agent that governs the API scopes granted in its Hub-issued JWT. At creation, the requested or default role is capped by the project maximum and, for sub-agents, the parent agent's role. Live delegation checks separately verify the caller's authority.
_Avoid_: raw template scopes, agent scopes
_See also_: User Access Token (UAT)

**Directory** (sidebar section):
The flat sidebar section shown to non-admin users (such as hub members, viewers, and admins in "View as member" mode) when all of their visible Hub-level items are directory items (**Users**, **Groups**, **Roles**, **Quotas**), replacing the **Admin** section title; distinct from a filesystem directory such as a workspace or shared directory.

**Group**:
A named collection of Hub users, agents and nested groups used by the Hub permissions system to assign access. This is the primary meaning of "group" in Scion.
_Avoid_: team, org, role
_See also_: Message Group (different concept — message recipients, not users), Thread Group (different concept — a project's threads, not users)

**User Access Token (UAT)**:
A scoped, revocable bearer token (prefixed with `scion_pat_`) linked to a user account and used for non-interactive Hub authentication (e.g., CLI, CI/CD pipelines, desktop app integration). Every user access token has a boundary and carries a specific list of action permissions (scopes). Each request is allowed only when the token carries the scope and the user currently has that access. The token boundary is not an **Access Boundary**.
_Token boundary_: the reach of a user access token, chosen when it is created in the web UI, the CLI or the API: a single project (a project token), or the hub (a hub token), which works in every project the user can currently access and is the only boundary that can carry hub-level scopes.
_Avoid_: personal access token (PAT), API key, secret token
_See also_: Hub

## Messaging

**Creation tree**:
The set of same-project agents rooted at a single **Owner-created root** — the owner-created root agent itself plus all of its direct and transitive descendants, identified in O(1) via their immutable `Ancestry` snapshot (`Ancestry[1]`, or the agent's own ID when `len(Ancestry) == 1`). Two agents created directly by the same user are roots of separate creation trees.
_See also_: Owner-created root, Tree mode

**Direct mode** (message mode; UI label: **Direct plus owner**):
A message mode (`direct`) that permits messaging from the agent's origin owner plus its direct parent and direct child agents (when the counterpart is in `direct` or `tree` mode). Siblings, grandparents, and grandchildren are denied. Project owners can pierce direct mode.
_Avoid_: branch mode (retired), parent-child mode
_See also_: Message Mode, Tree mode, Owner (messaging)

**Owner (messaging)**:
The **origin user** recorded at `Ancestry[0]` when an agent is created. Written once by the Hub and immutable. Distinct from the mutable `agents.owner_id` column and from the **project-owner** role.
_See also_: Ancestry chain, Owner mode, Owner-created root

**Owner-created root**:
The top-level agent created directly by a human user at the root of a creation tree: `Ancestry[1]` for any descendant agent, or the agent itself when created directly by a user (`len(Ancestry) == 1`).
_See also_: Creation tree, Tree mode

**Owner mode** (message mode):
A message mode (`owner`) that restricts messaging to the agent's origin owner (`Ancestry[0]`). No agent-to-agent messaging is permitted in either direction. Project owners can pierce owner mode.
_Avoid_: lineage mode (retired), ancestry mode, parent-only mode
_See also_: Message Mode, Owner (messaging)

**Tree mode** (message mode; UI label: **Tree plus owner**):
A message mode (`tree`) that permits messaging from the agent's origin owner plus same-project agents in the same **creation tree** that are in `tree`, `project`, or `hub` mode, or in `direct` mode when they are a direct parent or child. Symmetric so replies work in both directions. Project owners can pierce tree mode.
_See also_: Creation tree, Owner-created root, Message Mode

**Message Group**:
A set of recipients addressed by a single send, correlated by a shared `group_id`, as opposed to a direct message to one recipient.
_Avoid_: group, set, group chat, room, thread
_See also_: Group (different concept — hub users, not recipients), Thread Group (different concept — a project's threads, not recipients)

**Message Mode**:
A per-agent setting that controls which actors (users and agents) can send messages to that agent. One of six values: **none**, **owner**, **direct**, **tree**, **project** (the built-in default unless the operator sets `server.hub.default_message_mode`), or **hub**. Set by the agent's owner, a project owner, a super-admin, or a same-project full-role agent via the `set_message_mode` action; changeable at any time with immediate effect. Stored on the agent record as `message_mode`.
_Avoid_: messaging mode, communication mode, access mode
_See also_: Ancestry chain, Piercing, Owner mode, Direct mode, Tree mode, Hub mode

**Hub mode** (message mode):
A message mode that behaves like Project mode within the agent's own project and additionally permits the agent to send direct messages across project boundaries (when cross-project messaging is enabled at the Hub and receiving-project level). A project-mode agent can receive a cross-project DM but cannot reply until granted Hub mode. Hub mode is subject to a non-escalation grant guard: an agent can only grant it to another agent if the granting agent is itself in Hub mode and has the `full` authorization role.
_Avoid_: global mode, cross-project mode
_See also_: Message Mode, Cross-project inbound policy

**Cross-project inbound policy**:
A project-level setting (`crossProjectInbound`) that controls whether the project accepts agent messages originating from other projects. One of three values: `none` (default — reject all), `members` (accept only when the sender's originating human is a member of this project), or `any` (accept from any project on the Hub). One of three independent controls required for cross-project messaging (alongside the Hub-level `cross_project_messaging_enabled` flag and the sender agent's Hub message mode).
_Avoid_: cross-project policy, inbound policy
_See also_: Hub mode, Message Mode

**Messageability**:
A server-computed assessment of whether a specific viewer can message a specific agent, considering the agent's message mode, the viewer's identity, ancestry relationship, and permissions. Exposed in API responses as `_messageability` with `canMessage` and `canReachViewer` booleans. Used by the UI to gate message buttons and show reachability indicators.
_Avoid_: reachability (acceptable in UI context but not as the canonical term)

**Native Web Chat**:
The built-in interactive messaging interface in the Web Dashboard (enabled via the `web.native_chat` feature flag) that promotes chat to a top-level fourth ShellType (alongside standalone, profile, and app). It features a dedicated thread rail, unread indicators, three-state visibility filtering (Conversation/Verbose/Full), @-mention autocomplete, and cross-channel reply coherence.
_Avoid_: chat plugin, external chat, messages tab (only for the old tab)

**None mode** (message mode):
A message mode that seals the agent from all messaging except system-plane notices and super-admin piercing. No users and no agents can message a none-mode agent through normal paths.
_Avoid_: sealed, quarantined (informal usage acceptable in UI confirmation dialogs, not in technical docs)

**Notification**:
An event delivered when an agent reaches a tracked trigger activity (e.g. `completed`, `waiting_for_input`, `limits_exceeded`). Recipients register a **Subscription** — scoped to a single agent or to a whole project, naming which trigger activities fire it and whether an agent or a user receives it. Backs `scion notifications` and the `--notify` flag on `scion message`. Note that a notification's *trigger activity* is distinct from an event **Trigger** (under [Triggers](#triggers)).
_Avoid_: alert, event (for the notification), watch (for the subscription), trigger (bare, when referring to a notification's trigger activity — write *trigger activity* or *notification trigger*)
_See also_: Activity (notifications fire on activity values), Trigger (distinct concept, same word)

**Piercing** (message authorization):
The ability of a privileged user to bypass an agent's message mode restrictions. Super-admins pierce all modes including none. Project owners pierce owner, direct, and tree modes. Piercing applies only to user identities — it is never inherited by an owner's agents.
_Avoid_: override, bypass (too generic)

**Project mode** (message mode):
The built-in default message mode (unless the operator sets `server.hub.default_message_mode`). Any user with the `agent:message` permission in the project scope can message the agent, and any same-project agent in `project` or `hub` mode (or in `tree` mode within the same creation tree) can message it.
_Avoid_: open mode, public mode

**Thread Group**:
A named set of a project's group conversations (threads), owned by the project and shared by every project member, user or agent. A thread is in at most one thread group; adding it to another moves it. Membership is shared, while each user keeps their own sidebar order. Served at `/api/v1/thread-groups` and managed with `scion conversation group` (ptone/scion#4424). It is not a permissions **Group** and not a **Message Group**. The older per-user groups in a user's chat preferences are *personal groups*.
_Avoid_: group (bare), folder, channel, conversation group, thread folder
_See also_: Group (hub users, not threads), Message Group (recipients of one send, not threads), Native Web Chat

**Decision** (decisions):
One thing an agent needs a human to decide, posted in a decision prompt. It has a per-agent **key** (one the agent picks, such as `D234`, which has at least one non-digit, or a number the Hub assigns from a per-agent counter, such as `17`), **versions** (reposting the key with `--update` adds one), and a **status**: `pending`, `decided` or `replaced`. It is named across versions by `<asker-agent-uuid>/<key>`, and one version by `<asker-agent-uuid>/<key>@<version>`. The feature as a whole is called **Decisions** (the `web.decisions` experiment).
_Avoid_: prompt (for the decision), poll, ticket, request
_See also_: Question, Choice, Answer, Decision prompt

**Question** (decisions):
The text of a decision: a markdown field the agent writes.
_Avoid_: prompt, title
_See also_: Decision

**Choice** (decisions):
One of the options offered for a decision: an id (agent-supplied or `1..N` by position), a plain-text label, and an optional description.
_Avoid_: option, button (for the data; acceptable for the UI control)
_See also_: Decision, Answer

**Answer** (decisions):
The choice recorded for a decision. It is **direct** (a user's click) or **interpreted** (recorded by the asking agent from a user's free-text reply), and a direct answer may **confirm** or **override** an interpreted one. The answer comes back to the agent as a `decision-response` message.
_Avoid_: decision (for the answer), vote, selection, response (for the record)
_See also_: Decision, Decision log

**Decision prompt**:
The message (type `decision-prompt`) that carries one or more decisions. Its text also holds a markdown copy of them, so surfaces that cannot show the cards still show the decisions.
_Avoid_: choice prompt, choices message, poll, question message
_See also_: Decision, Answer

**Decision log**:
The list of answers, append-only and kept forever, each with the question and label snapshots, who answered, the surface and the provenance (direct or interpreted).
_Avoid_: answer history, audit log (the audit log is a different record)
_See also_: Answer, Decision

**Secret Request**:
A structured agent-to-human message (`secret-request`) asking a human to supply one to ten **agent-scoped** secrets for the asking agent without pasting values into chat. Each requested key is versioned per agent (`--update` replaces a pending version), expires after 7 days, can be withdrawn by the agent (`scion secret request withdraw`) or dismissed by an eligible responder, and transitions through `pending`, `fulfilling` (shown as `submitting`), `fulfilled`, `replaced`, `withdrawn`, `dismissed`, or `expired`. In native web chat it renders as an interactive masked form; non-native surfaces receive a Markdown fallback with a link to the standalone Hub form at `/secret-requests/<messageId>`. Only a signed-in human recipient with `agent.attach` on the asking agent can fulfill or dismiss a request (user access tokens are refused). Secret request rows never store secret values. Gated by the `hub.agent_secrets` experiment.
_Avoid_: secret prompt, credential ask, secret form message
_See also_: Agent Scope, Secret, Decision prompt

**Command request**:
An agent's proposal, sent as a versioned message-action row (kind `command_request`), asking a named human **Approver** to run one shell script in that human's **Execution container**. Pending requests expire after 24 hours, are capped at 10 per agent, and can be updated (`--update`), withdrawn by the asking agent (`scion command request withdraw`), or approved/dismissed by the approver (`scion command request approve|dismiss`). Gated by the `hub.command_requests` experiment.
_Avoid_: exec request, command prompt, run request
_See also_: Command run, Approver, Execution container

**Command run**:
The single execution attempt of an approved **Command request** version (`command_runs` table). Its Conduit `run_id` equals its row ID, enforced at most once per approved version via `UNIQUE(request_id)`, and terminates as `succeeded`, `failed`, `not_started`, or `unknown`.
_Avoid_: command execution, exec job
_See also_: Command request, Approver, Execution container

**Approver**:
The single named human allowed to approve or dismiss a given **Command request** (the DM recipient in a direct message, or the human conversation participant named by `--approver` in a conversation or thread). The approved command runs in this person's **Execution container** under their interactive session authority.
_Avoid_: responder (when specifically naming the single authorized approver of a command request), executor
_See also_: Command request, Command run, Execution container

## Identity & State

**Project ID**:
A project's unique identifier — always a randomly generated UUID. A git remote is associated metadata, not identity, so multiple projects may share the same remote by design.
_Avoid_: grove ID, project key, repo ID, slug

**Ancestry chain**:
The tracked `root → parent → child` relationship between agents that governs transitive access control.
_Avoid_: lineage, hierarchy, agent tree, family

**Phase**:
The infrastructure lifecycle stage of an agent container, from `created` through `running` to `stopped` or `error`.
_Avoid_: status, stage, lifecycle state
_See also_: Activity (what the agent is *doing*, vs. its container stage)

**Activity**:
What a running agent is currently doing, such as `thinking`, `executing`, `waiting_for_input`, `blocked`, or `harness_error`. Distinct from phase.
_Avoid_: status, state, mode
_See also_: Phase (the container stage), Blocked and Harness error (specific activity values)

**Blocked**:
The activity an agent assigns to itself when intentionally waiting for an expected event, so it is not mistaken for stalled.
_Avoid_: stalled, stuck, idle, waiting
_See also_: Activity (Blocked is one of its values)

**Stalled**:
A platform-set activity for a `running` agent whose heartbeat is still arriving (the process is alive) but that has produced no activity events within the stall threshold (`server.hub.stalled_threshold`, default 5 minutes; a value under 2 minutes falls back to the default). Indicates a hung agent. Agents whose activity is `blocked`, `idle`, `waiting_for_input`, `completed`, `limits_exceeded`, `harness_error`, `quota_exhausted`, `degenerate_output` or `offline` are excluded, and so is an agent whose container reported live work within the threshold. A stalled agent whose container then reports live work gets its previous activity back. A tool call stops holding off the stall after 60 minutes, or after 10 minutes without progress, but its agent is still never auto-suspended. A stalled notification says how long the agent has had no activity. Distinct from `offline`, which means no heartbeat for over 2 minutes.
_Avoid_: stuck, hung (as a state name), offline
_See also_: Activity, Blocked, Harness error, Quota exhausted, Degenerate output, Auto-Suspend, Live work

**Harness error**:
The `harness_error` activity of a `running` agent whose harness process is alive at its prompt but reported that a model, API or auth error ended its turn (for example a 400 from the model provider). The reason is in the agent's message, as `<source>: <text>` (for example `model API: APIError (status 400)`), redacted and at most 300 characters. Shown as `harness error` in `scion list` and the web UI; notifies the `HARNESS_ERROR` trigger, which is in the default triggers. Cleared by the harness's next turn-progress event (a new prompt, model call or tool call), so a new message to the agent retries. Excluded from stall detection; still marked `offline` when heartbeats stop. Distinct from the `error` phase, which means the harness process is dead, and from the `ERROR` trigger, which matches only that phase.
_Avoid_: error (for a live agent), crashed, failed
_See also_: Activity, Phase, Stalled, Quota exhausted, Degenerate output

**Quota exhausted**:
The `quota_exhausted` activity of a `running` agent whose harness process is alive at its prompt but whose model API calls failed with HTTP 429 / `RESOURCE_EXHAUSTED` quota or rate-limit exhaustion. The reason is in the agent's message (redacted and at most 300 characters), including a normalized `(retry after <duration>)` hint when the provider supplied one. Shown as `quota exhausted` in `scion list` and the web UI; notifies the `QUOTA_EXHAUSTED` trigger (in the default triggers, suggesting `scion reincarnate <agent> --harness <other>`). Shares `harness_error`'s sticky, suspend-eligible, stall-excluded, and turn-progress clearing semantics. Distinct from the Hub **Quota System** (agent/project creation limits) and `limits_exceeded` (turn/call/duration caps).
_Avoid_: rate limit (for the activity name), limits exceeded, harness error
_See also_: Activity, Harness error, Stalled, Quota System

**Degenerate output**:
The `degenerate_output` activity of a `running` agent whose harness process is alive but emitting degenerate repeated-token output (for example repeated `<end_of_image>` sentinel tokens or a sustained repetition loop). Detected by `sciontool init`'s pane-capture watchdog across consecutive ticks while the agent has no live subprocess work. Shown as `degenerate output` in `scion list` and the web UI; notifies the `DEGENERATE_OUTPUT` trigger (in default triggers) so the creator or lead can stop or reincarnate the agent (sending `"continue"` rarely recovers a poisoned session). Sticky until a turn-progress event arrives, eligible for idle auto-suspend (retained on suspend), and excluded from stall detection.
_Avoid_: loop (as a state name), broken, hung
_See also_: Activity, Harness error, Stalled

**Live work**:
Work in an agent's container that emits no activity events, such as a build, a test run or a background job the agent is waiting on. `sciontool init` samples `/proc` on each 30-second Hub heartbeat. It reports a tool call in flight: while the activity is `executing`, a process the harness started after the tool call began, whatever its CPU use. It also reports a process doing CPU work (at least 1% of one core since the previous sample). The tmux server, the pane shells, the harness's own process, sciontool and its services don't count. The Hub records it as `lastLiveWorkAt` and `lastLiveProcessAt`. An agent with live work is not marked `stalled` and is not auto-suspended. A tool call holds off the stall for at most 60 minutes, and for only 10 minutes when its processes make no progress (no change in their set, CPU time or I/O). Detection never sets an activity, except to restore the one a stall replaced. While live work runs, `sciontool init`'s API-error watchdog also holds off reporting a swallowed model API error as `harness_error`: the turn is not over.
_Avoid_: busy (as a state name)
_See also_: Stalled, Auto-Suspend

**Auto-Suspend**:
A Hub behavior, off by default (`server.hub.auto_suspend_stalled`), that suspends an agent when it is marked `stalled`, reclaiming its container. Agents whose harness does not support session resume are skipped, and so are agents whose container reported live work in the last 90 seconds. When `lifecycle.idle_suspend` is enabled, an incoming message automatically wakes the agent; otherwise, a message sent with wake (`scion message --wake`, or accepting the web UI's wake prompt) resumes the agent and delivers it, and a message without wake is durably queued (`held: true`) until the agent resumes (up to 100 queued messages and 24 hours by default).
_Avoid_: idle timeout, auto-stop
_See also_: Stalled, Phase, Never suspend

**Never suspend**:
A per-agent suspend policy (`suspend_policy`, values `auto` | `never`, API field `suspendPolicy`, gated by `lifecycle.never_suspend`) that exempts an agent from automatic idle and stalled suspension so standing leads, listeners, and service agents stay running. Distinct from stopping or deleting an agent (`stop`, `delete`, `limits_exceeded`, and membership-loss holds still apply).
_Avoid_: pinned (taken by `pinned_runtime_broker_id`), never stop, keepalive
_See also_: Auto-Suspend, Stalled, Phase

**Run intent**:
Whether the Hub has been asked to keep an agent running (`running`) or stopped (`stopped`). It is recorded when a lifecycle request (start, restart, wake, create-and-start, stop, suspend or delete) is accepted, before dispatch to the Runtime Broker, so it reflects the request even when the dispatch is queued or fails. Kept separately from phase and not shown in the agent's API record.
_Avoid_: desired state, target phase
_See also_: Phase, Run ID, Start claim

**Run ID**:
The identity of one run of an agent, minted by the Hub for each create, start or restart dispatch. It is applied to the runtime entry as the `scion.run_id` label and carried as the `run_id` claim in the agent's Hub token, so a delete that names a run only targets that run, not a later run of an agent with the same name.
_Avoid_: session ID, instance ID; not the `runId` of an admin maintenance operation
_See also_: Run intent, Reincarnation

**Start claim**:
A leased, per-agent claim the Hub takes for every start, restart, create-and-start, message wake, automatic recovery and reincarnation start, and while applying a queued stop, so only one of these runs at a time. A competing request gets `409 start_in_progress`, with the holder's kind and state (`live`, or `unconfirmed` when the outcome is not yet known) in `error.details`.
_Avoid_: start lock, launch lock
_See also_: Run intent, Run ID

## Modes

The run modes form a spine of increasing infrastructure — **Workstation → Single-node hosted → HA hosted**. Two independent dimensions separate them: the **availability tier** of the control plane (whether the Hub runs as a single instance on an embedded database, or is replicated across an external one), and **Tenancy** (whether it serves one user or many). Tenancy is orthogonal and only opens up once hosted; the availability tier is fixed by the Hub's database driver (`SCION_SERVER_DATABASE_DRIVER`: `sqlite` vs. `postgres`).

| Mode | Control plane | State & durability | Tenancy | Canonical use |
|------|---------------|--------------------|---------|----------------|
| **Workstation mode** | Combo server (Hub + Runtime Broker + Web) on loopback | Embedded SQLite on that machine | Single-user | The hosted experience locally, on your own machine |
| **Single-node hosted** | One networked Hub instance on a single node | Embedded SQLite, local/single-volume; non-HA | Single- or multi-user | A cheap, simple networked Hub — a single VM, or a single Cloud Run instance + SQLite |
| **HA hosted** | Hub replicated behind a load balancer | External managed DB (Postgres) + object storage; highly available | Single- or multi-user | A durable, always-on shared deployment — Cloud Run + Cloud SQL |

**Workstation mode**:
Running a single-tenant Scion server (Hub + Runtime Broker + Web combined) on your own machine over loopback, started with `scion server start`. It is the hub that the `scion` CLI and the web dashboard on that machine run agents through; repositories link to it on their first command.
_Avoid_: local mode, local server, dev mode, single-user mode

**Local mode** (historical):
Running agents directly from the `scion` CLI with no Hub. Removed; Workstation mode replaces it. Use only when describing that history, for example in migration notes. See `docs-site/src/content/docs/reference/local-mode-removal.md`.
_Avoid_: as a current mode; solo mode, standalone mode
_See also_: Workstation mode

**Hosted mode**:
The umbrella term for running against a networked Hub — reachable beyond a single machine — that coordinates state across users, projects, and runtime brokers. Spans two **availability tiers**, **Single-node hosted** and **HA hosted**, distinguished by control-plane durability and cost; the tier is fixed by the Hub's database driver (embedded `sqlite` vs. external `postgres`). Orthogonal to the tier is **Tenancy** (single- vs. multi-user).
_Avoid_: hub mode, cloud mode, distributed mode, production mode
_See also_: Single-node hosted, HA hosted, Tenancy, Workstation mode

**Single-node hosted**:
A hosted deployment whose control plane — the Hub — runs as a single instance on one compute node, keeping state in an embedded SQLite database on local or single-volume storage, with no external database. Non-HA: it accepts restart/redeploy downtime and single-volume durability in exchange for low cost and operational simplicity — there is no separate database to provision, secure, back up, or pay for. Realized as a single VM (e.g. the starter-hub scripts, `scripts/starter-hub/`) or a single Cloud Run instance backed by SQLite. "Single-node" scopes the control plane only — agents may run on other nodes. The `sqlite` driver pins the Hub to one instance (a single DB connection and in-memory lifecycle-hook deduplication).
_Avoid_: single-instance hosted, standalone hosted, lite hub, sqlite mode
_See also_: HA hosted, Hosted mode, Tenancy, Node-Bound Broker (broker-to-node binding — a different subject, same word "node")

**HA hosted**:
A hosted deployment whose control plane is replicated across multiple Hub instances behind a load balancer, backed by an external managed database (Cloud SQL Postgres) and object storage (GCS), with stateless proxy/hosted brokers. Highly available and durable — it survives node loss and redeploys without downtime — at the cost of running and paying for that external infrastructure. Realized by the Cloud Run deployment (`scripts/cloudrun/`: Cloud Run with min-instances ≥ 2 plus Cloud SQL). The `postgres` driver is what enables replication — durable cross-instance compare-and-set for lifecycle-hook deduplication, versus SQLite's single-instance in-memory approach.
_Avoid_: clustered hosted, distributed hosted, ha mode, production mode
_See also_: Single-node hosted, Hosted mode, Tenancy, Proxy Broker, Hosted Broker

**Tenancy**:
Whether a deployment serves a single identity or many — orthogonal to the availability tier. **Single-user**: one principal, with simple auth (a workstation dev token, or one OAuth identity). **Multi-user**: many principals authenticated through an OAuth identity provider (Google or GitHub), with Hub **Groups** and access policies governing who can see and act on what. Local and Workstation modes are single-user by construction; either hosted tier can be single- or multi-user.
_Avoid_: multi-tenancy (for org isolation), single-tenant / multi-tenant (prefer single-/multi-user)
_See also_: Group, Hosted mode, Single-node hosted, HA hosted

## Operations

**Attach**:
Connecting an interactive terminal to a running agent's tmux session for human-in-the-loop interaction; the agent keeps running once detached.
_Avoid_: connect, join, ssh in

**Dispatch**:
The Hub handing an agent lifecycle command to the appropriate runtime broker for execution.
_Avoid_: schedule, route, assign, delegate

**Schedule**:
A time-based schedule that fires an **Action** — sending a message, dispatching (starting) an agent from a template, or running a command (`exec`) — either once (a one-shot *scheduled event*, via `--at <time>` or `--in <duration>`) or repeatedly (a recurring *schedule* on a 5-field cron expression). Backs `scion schedule` and the `--at`/`--in` flags on `scion message`. Shares the Hub's fire core with **Trigger**.
_Avoid_: cron job (recurring only), scheduled message (too narrow), reminder, timer
_See also_: Dispatch, Trigger, Action, Fire

## Triggers

Event-driven automation gated by the `hub.triggers` experiment (`scion trigger`). An external **Source** delivers an **Event** into the Hub's durable inbox; matching **Trigger** definitions evaluate rules and execute an **Action**, recording each attempt as a **Fire**.

> **Disambiguation rule:** "Trigger" is overloaded across three Scion concepts. In the event-automation system below, **Trigger** is the canonical project-scoped rule resource (`triggers` table, `scion trigger`). In **Notifications**, always qualify the activity that fires a subscription as a *trigger activity* (or *notification trigger*). In container/harness **Lifecycle Hooks** (such as **Pre-Start Hook** or harness hook events), say *hook point* or *lifecycle hook event*, never bare "trigger".

**Source** (triggers):
An origin that emits **Events** into a project's trigger inbox, identified by `(source_kind, source_id)`. General webhook sources are project-owned **Webhook endpoints** (`source_kind: "webhook"`, managed with `scion trigger webhook`, receiving `POST /api/v1/hooks/{id}` requests authenticated by HMAC in `scion_v1`, `github_v1`, or `stripe_v1` mode, or by `hub_token`); GitHub App repository sources use `source_kind: "github"` (gated on `hub.github_triggers`). Deleting a webhook endpoint automatically pauses dependent triggers with `status_reason: "source_deleted"`.
_Avoid_: producer, provider, webhook (when naming the abstract source concept rather than the `webhook` source kind)
_See also_: Bound endpoint, Event, Trigger

**Bound endpoint** (triggers):
A project-owned **Webhook endpoint** linked to a specific agent (`bound_agent_id`) with a **lifetime** (`bound_lifetime`: `agent` or `persistent`). An `agent`-lifetime endpoint (the default for `scion trigger webhook create --to-self`) is deleted along with its secret and the agent's own triggers when that agent is deleted (including soft delete); a `persistent` endpoint survives deletion and becomes unbound. Binding grants the bound agent read access to the endpoint and its events, but grants no additional authoring authority.
_Avoid_: agent-owned endpoint (endpoints are always project-owned), agent webhook
_See also_: Source, Trigger

**Event** (triggers):
An immutable durable inbox record (`trigger_events`) captured when a **Source** delivers a payload (for example, an HMAC-verified or `hub_token`-authenticated `POST /api/v1/hooks/{id}`). Carries a canonical `type` (such as `webhook.received` or `webhook.<name>`), a `subject`, a `dedup_key` for idempotent delivery, structured `attributes`, allow-listed `headers`, and a JSON `payload` (stored inline up to 64 KiB, or out of line in Hub-private object storage up to 1 MiB via `payload_ref`), and is processed asynchronously through the Hub's durable queue (`trigger.event`). Distinct from the internal **Event Bus** (live SSE change feed) and from a one-shot *scheduled event*.
_Avoid_: message (for the inbound event), payload (when referring to the whole envelope/record), webhook call
_See also_: Source, Trigger, Fire, Event Bus (distinct concept)

**Trigger**:
A project-scoped automation rule (`triggers`, managed with `scion trigger`) attached to a **Source** that matches incoming **Events** (by `match_types` and an optional ordered list of **Rule elements**) and executes 1–8 ordered **Actions** under the authoring principal's recorded authority. A trigger has a status (`active` or `paused`) and may be paused by the Hub with a structured `status_reason` (`creator_deleted`, `target_deleted`, or `source_deleted`). Distinct from a **Notification** *trigger activity* and from a **Pre-Start Hook** / lifecycle hook point.
_Avoid_: webhook rule, automation, hook, listener
_See also_: Source, Event, Rule element, Action, Fire, Subject claim, Schedule, Notification (distinct — "trigger activity"), Pre-Start Hook (distinct — lifecycle hook point)

**Rule element** (triggers):
One `{dialect, expr}` entry in a **Trigger**'s ordered `match.rules` (`--where`) list (1–8 elements, evaluated strictly in author order and logically AND'd with short-circuit). A plain `false` is a silent non-match; `Uncertain`, `Failed`, or budget exhaustion records a `skipped` **Fire** with `matched_through` (`n/N`) and `decided_dialect`.
_Avoid_: filter clause, predicate row
_See also_: Trigger, Fire

**Action** (triggers / schedules):
The Hub-executed operation a **Trigger** or **Schedule** performs when it fires, sharing one fire core and recorded-authority check. Built-in action types are `message` (deliver an event envelope to an agent, optionally waking, interrupting, or queuing offline), `dispatch_agent` (headless agent creation from a template with event-context injection), `exec` (run a command over Conduit with `SCION_TRIGGER_CONTEXT`), and `github.comment` (for GitHub App sources). Triggers execute 1–8 ordered actions per matched event with failure isolation; schedules execute one action.
_Avoid_: handler, job, step, task
_See also_: Trigger, Fire, Schedule

**Fire** (triggers / schedules):
One execution attempt of one **Action** of a **Trigger** for a specific **Event** (stored as a `trigger_fires` row, unique per `(event_id, trigger_id, action_index)` for idempotency), or one execution of a **Schedule**. Moves from `firing` (with a leased horizon reaped on Hub restart) or `waiting` (**Waiting fire**) to a terminal status: `fired`, `skipped` (with a bounded reason such as rule evaluation failure, limit breach, or subject busy), `failed`, `refused` (standing, template, or authority check failed), or `expired` (**Expired fire**). Visible via `scion trigger history`.
_Avoid_: run (for triggers; "run" is used for schedules and agent Run IDs), execution, invocation, delivery
_See also_: Trigger, Event, Action, Waiting fire, Expired fire, Run ID (distinct concept)

**Waiting fire** (triggers):
A non-terminal **Fire** outcome (`status: "waiting"`) produced by a `message` action configured with `offline: "queue"` when its target agent is temporarily undeliverable (`suspended`, `stopped`, `provisioning`, `starting`, `created`, or `stopping`). Retried via the `trigger.fire_retry` durable queue with exponential backoff and nudged when the target transitions into `running`, re-checking recorded authority and trigger revision on every attempt until `wait_until` (`queueTtlSeconds`, default 24 h, max 48 h).
_Avoid_: queued event, pending fire
_See also_: Fire, Expired fire

**Expired fire** (triggers):
A terminal **Fire** outcome (`status: "expired"`) recorded when a **Waiting fire** reaches its `wait_until` deadline (`offline queue expired`) or is dropped by queue limits (`dropped by queue limits`) before delivery. Counts as a trigger error and triggers failure notifications.
_Avoid_: timed-out fire, dropped fire
_See also_: Fire, Waiting fire

**Subject claim** (triggers):
A durable, atomic per-`(trigger_id, action_index, subject)` lease (`trigger_subject_claims`) acquired by a `dispatch_agent` (or `exec`) trigger with `subject.mode` set to `skip` or `reuse`. Binds to the live dispatched agent (or active exec run) so concurrent events for the same subject are skipped (`subject busy`) or routed to the live agent until that agent is deleted or enters a terminal phase (`stopped`, `error`, or `halted`). Unbound claims abandoned before creation commits become reclaimable after 5 minutes.
_Avoid_: subject lock, dedup lock
_See also_: Trigger, Fire

**GitHub command** (triggers):
An `@<app-slug> /<name> [args]` mention in an issue, pull request, or review comment (also accepting configured `command_mention_aliases`). The GitHub source parses it into `command` and `command_args` event attributes, and the **Project GitHub page**'s Commands table configures what each GitHub command does (including dispatching an **Installation agent**).
_Avoid_: bare "command" (collides with **Command request**), slash command
_See also_: Installation agent, Project GitHub page, Trigger, Source

**Installation agent** (triggers):
An agent dispatched by a `dispatch_agent` trigger with `githubToken: installation` (the default for GitHub App sources) so it acts on GitHub as the App installation rather than a user PAT. When `agentRole` is omitted, its **Agent Authorization Role** defaults to `baseline` (configurable via project annotation `scion.io/default-installation-agent-role` or Hub `agent_defaults.default_installation_agent_role`, capped by `scion.io/max-agent-role`, Hub `default_max_agent_role`, and the rule author's delegation ceiling) and is stored on the rule with `agentRoleSource`.
_Avoid_: bot agent, app agent
_See also_: Agent Authorization Role, GitHub command, Trigger

**Primary project** (GitHub):
The project a Hub admin pins (`PUT /api/v1/github-app/repo-routing/{owner}/{repo}`) to receive GitHub events for a repository when several projects share it. Without one, events fan out to every associated project.
_Avoid_: main project, default project
_See also_: Project, Source, Project GitHub page

**Extra read-only repository**:
A repository in the same GitHub App installation account that a project lists (up to 20, behind `hub.github_extra_repos` and governed by `server.github_app.extra_repos_policy`) so its agents and Hub-side `gh://` skill resolution can read it with a separate read-only installation token.
_Avoid_: sibling token, secondary repo
_See also_: Project GitHub page, Project

**Project GitHub page**:
The per-project page (`/projects/{id}/github`) with **Automation**, **Agent access**, and **Connection** tabs. It is the only place GitHub automation is configured (GitHub rules on the project **Triggers** page are read-only and link back here).
_Avoid_: GitHub settings card
_See also_: GitHub command, Extra read-only repository, Primary project

**App-shaped source** (triggers):
A trigger **Source** backed by an installed provider app (GitHub today) that shares the `pkg/hub/trigger/source` seams: installation tenancy, a shared webhook route, and provider actions.
_Avoid_: integration source
_See also_: Source, Trigger, Action

## Observability

Scion produces two distinct families of metrics. They serve different audiences, use different prefixes, and flow through different pipelines — but both export to the same Cloud Monitoring backend.

**Infrastructure metrics**:
Operational health metrics for Scion as a system — the Hub process, its database connections, dispatch pipeline, broker authentication, and GCP token minting. These answer "is Scion itself healthy?" and are consumed by platform operators. Prefixes: `scion.hub.*`, `scion.db.*`, `scion.dispatch.*`. Produced by the Hub process; exported directly to Cloud Monitoring via an OTel MeterProvider with a GCP exporter.
_Avoid_: system metrics, platform metrics, server metrics
_See also_: Agent metrics (the other family)

**Agent metrics**:
Telemetry about what agents and their harnesses are doing — token usage, tool calls, model API latency, session counts, and cost signals. These answer "what are the agents doing and what do they cost?" and are consumed by users and project owners. Prefixes: `gen_ai.*`, `agent.*` (following OpenTelemetry Generative AI semantic conventions). Produced inside agent containers by the harness and sciontool; exported to Cloud Monitoring via the telemetry pipeline (`pkg/sciontool/telemetry`).
_Avoid_: harness metrics, user metrics, LLM metrics
_See also_: Infrastructure metrics (the other family), Telemetry pipeline

**Telemetry pipeline**:
The in-container OTLP receiver and forwarding pipeline (`pkg/sciontool/telemetry`) that collects traces, metrics, and logs from the harness and exports them to a cloud backend (GCP Cloud Monitoring, Cloud Trace, Cloud Logging). Requires the `scion-telemetry-gcp-credentials` secret for cloud export; without it, telemetry is collected in the container but not exported.
_Avoid_: metrics pipeline, collector, OTel collector
_See also_: Agent metrics

**Session Metrics**:
Database-backed summaries and aggregations computed on agent session-end (aggregated by `sciontool` and delivered as a `MetricsPayload` in the StatusUpdate protocol) and stored in the Hub's `agent_session_metrics` SQL table. They provide an IDOR-safe structural view of token usage (input, output, cached, reasoning), tool execution counts, session duration, and model usage, queried via dedicated summary API endpoints and displayed in the Web Dashboard. Contrast with raw OpenTelemetry time-series metrics.
_Avoid_: OTel metrics (for these DB summaries), raw telemetry

## Potential Future Additions

Terms that recur in the codebase and may warrant canonical entries, but are **not yet defined** here. Listed so they aren't lost; promote to full entries (verified against the code) as the glossary matures.

- **Task** — the unit tracked by sciontool's task management; referenced operationally but not yet given a canonical definition.
- **Capability** — a declarative harness feature flag (e.g. `max_turns`, `session_resume`, `api_key`, `stdio`) describing what a harness supports.
- **Resource Spec** — per-agent CPU/memory/disk request and limit (Kubernetes-style), applied per agent or via a Profile.
- **Label** — `scion.*` key/value metadata attached to agents and containers for identification and filtering.
- **Access Policy / scope** — the Hub authorization model: allow/deny rules at `hub`, `project`, or `resource` scope (the mechanism that grants a Group its access).
- **Image registry** — the container image registry agents pull from (a Profile field).
- **Session / tmux session** — the per-agent tmux session an Attach connects to.
- **Service** — a background/sidecar process declared by a Template alongside the agent (currently referenced in the Template entry but undefined).
- **Content Hash / Manifest** — SHA-based identity for template and harness-config content, used for cache validation and transfer between Hub and runtime brokers.
- **Transfer** — the signed-URL mechanism that moves templates and harness-configs between the Hub and runtime brokers.
- **Service Account** — a GCP identity an agent can assume for Google Cloud auth, registered with the Hub.
- **OAuth provider** — a configurable identity provider (Google, GitHub) for CLI and web authentication.
