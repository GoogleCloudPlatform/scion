---
title: Messaging Authorization
description: Message modes, cross-project messaging, piercing rules, and the authorization decision model.
---

This reference describes the message mode system that controls who can deliver
messages to an agent. It covers mode definitions, the decision table, piercing
rules, the API for changing modes, and the permissions that underpin the system.

For an overview of Scion's messaging features and day-to-day usage, see
[Messaging & Notifications](/scion/hosted/user/messaging/).

---

## Overview

Every agent has a **message mode** that governs its conversational reach — both who can deliver
messages to the agent and who the agent can deliver messages to. There are
six modes:

| Mode | Default | Description |
|------|---------|-------------|
| `project` | Yes | Bidirectional with all agents and users in the project. |
| `hub` | | Project cell + cross-project DM delivery to eligible recipients on the same Hub. |
| `tree` | | Origin owner + same-project agents in the same creation tree (`tree`, `project`, `hub`, or direct parent/child `direct`). |
| `direct` | | Origin owner + direct parent/child agents (in `direct` or `tree` mode). |
| `owner` | | Origin owner only. Zero agent-to-agent edges. |
| `none` | | Sealed. No message-plane delivery except from super-admin. |

The default mode is **`project`**, which preserves pre-mode behavior: any
project member with the `agent.message` permission can message any agent.
No tightening occurs until someone explicitly sets a non-default mode. A
Hub operator can change the default for new agents with
[`server.hub.default_message_mode`](/scion/reference/server-config/#hub-settings-serverhub)
(`none`, `owner`, `direct`, `tree` or `project`). It applies only when neither the
create request, the template nor the parent agent sets a mode, and it does not
change existing agents. A
soft-deleted agent (`deletedAt` set) cannot receive messages in any mode and
returns the same `404` as an unknown target. A suspended (held) agent also
refuses every message send in any mode (`409 agent_not_running`) before any wake,
store write, or Runtime Broker dispatch; see
[Agent Suspension](/scion/reference/agent-suspension/#seeing-suspended-agents).

### Key principles

1. **Not creator-private.** `owner`, `direct`, and `tree` modes are "private to
   the origin owner (`Ancestry[0]`) + project owners," not creator-private. The
   counterparty set grows silently when a user is promoted to project owner.
   True creator-privacy exists only in sole-owner projects.

2. **Owner role stays rare.** Basic project usage never requires the owner or
   admin role. The default `project` mode allows any project member with
   `agent.message` to send messages. The owner role is needed only for
   accessing `owner`-, `direct`-, or `tree`-restricted agents.

3. **Mode is orthogonal to agent role.** Role governs sender-side capabilities
   over Hub resources; mode governs conversational reach including inbound
   delivery. All role × mode combinations are coherent. See the
   [Permissions & Access Constraints Reference](/scion/reference/permissions-policy/)
   for details on agent roles.

---

## Cross-Project Agent Messaging

Cross-project agent messaging allows agents in different projects on the
same Hub to exchange direct messages. The feature is **off by default** and
governed by three independent controls, all of which must permit a message
for delivery to succeed.

### Three controls

| Control | Field | Default | Who changes it |
|---------|-------|---------|----------------|
| Hub availability | `cross_project_messaging_enabled` (boolean) in Hub messaging settings | `false` | Local, unscoped Hub administrator |
| Agent outbound reach | Agent `messageMode` set to `hub` | `project` | Existing managers, subject to the [grant guard](#message-mode-grant-guard) below |
| Receiving project | `crossProjectInbound` on the destination project | `none` | Active direct project owner or local, unscoped Hub administrator |

`cross_project_messaging_enabled` also decides whether artifacts can be shared with, or moved to, another project (see [Grants](/scion/reference/artifacts/#grants)). Turning it off stops new cross-project artifact grants and moves; it does not revoke grants that already exist, which have to be removed one by one.

The **receiving project's inbound policy** is directional:

| Policy | Meaning |
|--------|---------|
| `none` | Accept no agent messages from other projects. |
| `members` | Accept an external agent only when its Hub-attested originating human is currently an active member of this receiving project (any active project role binding, built-in or custom). |
| `any` | Accept an eligible agent from any project on this Hub. |

All policies require the external **sender** to use `hub` mode. The
recipient may use `project` or `hub` mode. A send can succeed while the
reverse reply is denied. Receiving a message never grants authority to reply.

A `project`-mode recipient can receive and read an authorized cross-project
DM but cannot reply across projects until an authorized actor grants it
`hub` mode.

### What cross-project messaging does not grant

- No general membership in the other project.
- No access to the other project's agents, files, settings, or resources.
- No cross-Hub communication (that remains on A2A/OIDC).
- No project group or plugin channel access across projects.
- The `any` policy does not open `none`, `owner`, `direct`, or `tree` recipients.

### Scope

The first release supports cross-project agent DMs, explicitly addressed
DM fan-out, and scheduled direct messages. Project-owned group
conversations, native topics, and plugin channels
retain their current project boundaries. Foreign project rooms are
unsupported in the first release; group support is an intended future
extension.

---

## Mode Decision Table

### User to Agent

| Target mode | Condition | Result |
|-------------|-----------|--------|
| `project` | User holds `agent.message` on the project | ALLOW |
| `project` | User lacks `agent.message` | DENY |
| `hub` | User holds `agent.message` on the project | ALLOW |
| `hub` | User lacks `agent.message` | DENY |
| `tree` | User is the origin owner (`Ancestry[0]`) with active project access | ALLOW |
| `tree` | User is a project owner | ALLOW |
| `tree` | Otherwise | DENY (`mode_owner_only`) |
| `direct` | User is the origin owner (`Ancestry[0]`) with active project access | ALLOW |
| `direct` | User is a project owner | ALLOW |
| `direct` | Otherwise | DENY (`mode_owner_only`) |
| `owner` | User is the origin owner (`Ancestry[0]`) with active project access | ALLOW |
| `owner` | User is a project owner | ALLOW |
| `owner` | Otherwise | DENY (`mode_owner_only`) |
| `none` | User is super-admin | ALLOW |
| `none` | Otherwise (including project owner) | DENY (`mode_none`) |

For human-to-agent delivery, `hub` behaves identically to `project`. The
`hub` mode grants no new right to message unrelated humans.

### Agent to Agent (same project)

| Sender mode | Target mode | Condition | Result |
|-------------|-------------|-----------|--------|
| `project` / `hub` | `project` / `hub` | Same project | ALLOW |
| `direct` | `direct` | Direct parent/child relationship | ALLOW |
| `direct` | `direct` | Not direct parent/child | DENY (`mode_direct_no_edge`) |
| `tree` | `tree` / `project` / `hub` | Same creation tree (same owner-created root) | ALLOW |
| `project` / `hub` | `tree` | Same creation tree (same owner-created root) | ALLOW |
| `tree` ↔ `tree`/`project`/`hub` | | Different creation trees or empty ancestry | DENY (`mode_tree_outside`) |
| `tree` ↔ `direct` | | Same creation tree AND direct parent/child | ALLOW |
| `tree` ↔ `direct` | | Different creation trees | DENY (`mode_tree_outside`) |
| `tree` ↔ `direct` | | Same creation tree, not direct parent/child | DENY (`mode_direct_no_edge`) |
| `owner` | any | _(owner agents have no agent-to-agent edges)_ | DENY (`mode_incompatible`) |
| any | `owner` | _(owner agents have no agent-to-agent edges)_ | DENY (`mode_incompatible`) |
| `none` | any | Sealed sender | DENY (`mode_none_sender`) |
| any | `none` | Sealed target | DENY (`mode_none`) |
| `direct` ↔ `project`/`hub` | | Mode mismatch | DENY (`mode_incompatible`) |

Within the same project, `hub` behaves identically to `project` — it joins
the same communication cell. The `hub` mode only gains additional
cross-project reach described in [Cross-Project Agent Messaging](#cross-project-agent-messaging).

**Creation tree membership (`tree` mode):** Every hub-created agent records an
immutable `Ancestry = [originUser, rootAgent, ..., directParent]`. The
owner-created root is `agent.ID` when `len(Ancestry) == 1`, and `Ancestry[1]`
when `len(Ancestry) >= 2`. Two agents are in the same creation tree iff both
have non-empty ancestry with the same `Ancestry[0]` and the same owner-created
root. Because `Ancestry` is an immutable snapshot, surviving descendants remain
in the same tree even if the root or an intermediate ancestor is soft- or
hard-deleted. Separate agents created directly by the same user start separate
trees. Agents with empty `Ancestry` fail closed.

### Agent to Agent (cross-project)

For agents in **different** projects, only `hub`-mode senders may attempt
delivery. All gates must pass:

| Gate | Check | Denial code |
|------|-------|-------------|
| Hub switch on | `cross_project_messaging_enabled` is `true` | `cross_project_disabled` |
| Sender mode | Sender must be `hub` | `cross_project_sender_mode` |
| Target mode | Target must be `project` or `hub` | `cross_project_target_mode` |
| Inbound policy | Destination project's `crossProjectInbound` permits sender | `cross_project_inbound_none` |
| Origin trust | Sender's Hub-attested ancestry is valid | `cross_project_untrusted_origin` |
| Membership (if `members`) | Origin human holds active membership in destination project beyond `project-viewer` | `cross_project_origin_not_member` |

A `project`-mode sender cannot send cross-project messages, even to reply
in an existing cross-project DM.

### Agents in Group Conversations

A group conversation has no single recipient, so the sender's mode alone
decides agent posts to it. `project` and `hub` agents may post to any group
conversation in their project, and posting to a conversation by ID adds them
as participants. `owner`, `direct`, and `tree` agents may post only to a group
conversation they already belong to, and only a human allowed to message
them (the origin owner, a project owner, or a super-admin) can add them; an
agent adder (even in the same creation tree) is always refused.
`none` agents never post to group conversations, and agents or other users
cannot add them. A refused post or add returns 403 `message_denied`.

### System to Agent

| Source | Target mode | Result |
|--------|-------------|--------|
| System plane | Any (including `none`) | ALLOW |

---

## System-Plane vs. Message-Plane Dividing Line

All messaging falls into one of two planes:

- **Message plane**: Anything relaying another principal's free text. This
  includes user messages, agent-to-agent messages, and mentions.
  Message-plane delivery obeys all mode checks.

- **System plane**: Hub-generated operational notices with fixed templates.
  This includes delivery failure notices, lifecycle notifications (child
  completion, state changes), and scheduled event fires. System-plane
  messages bypass all mode checks.

The system-plane flag is set exclusively by hub-internal code paths. It is
**never** derived from external request data — including JWT claims — and
is **never** settable from any external ingress. Without this exemption,
`none`/`owner`/`direct`/`tree` agents would break scheduling and sub-agent
workflows.

---

## Piercing Rules

Piercing allows certain users to reach agents in restricted modes. Piercing
is evaluated on the **human principal at delivery time**.

| Principal | Pierces `project` | Pierces `hub` | Pierces `tree` | Pierces `direct` | Pierces `owner` | Pierces `none` |
|-----------|:-:|:-:|:-:|:-:|:-:|:-:|
| Super-admin | Yes | Yes | Yes | Yes | Yes | Yes |
| Project owner | Yes | Yes | Yes | Yes | Yes | No |
| Origin owner (`Ancestry[0]`) | Yes | Yes | Yes | Yes | Yes | No |
| Project member (non-owner) | Yes | Yes | No | No | No | No |

`hub` mode follows the same piercing rules as `project` mode.

### Critical constraints

- **User-identity-only.** Piercing is never inherited by an owner's agents.
  If a project owner has a `project`-mode agent, that agent cannot deliver
  messages to an `owner`, `direct`, or outside-tree `tree` agent. This prevents
  relay exploits (U → owner's agent → restricted agent). Evaluated on the human
  principal, never on on-behalf-of markers.

- **Active project access for ancestry.** The ancestry allow requires the
  user's current access to the agent's project: a project role binding
  (direct or through a group) or system authority that covers the agent.
  A user whose last project binding was removed or has expired is not
  allowed through ancestry, for full sessions and User Access Tokens alike.

- **UAT caveat.** For User Access Tokens, piercing applies only when the
  token also carries the `agent:message` scope. A narrow-scoped token held
  by a project owner does not pierce.

- **`none` is sealed.** Only super-admin can reach `none`-mode agents on the
  message plane. The agent's creator, users in its ancestry chain, and
  anyone else holding `agent.attach` on it directly keep `attach`/PTY access
  and the keys operation (`POST /:id/keys`; mode governs only the message
  plane), but cannot deliver messages. **Project owners and admins do not
  get this through their role** — `agent.attach` is explicitly excluded
  from what those roles grant (see
  [Permissions & Policy](/scion/hosted/ha/permissions/#access-control--authorization)) —
  so a project owner who is not the agent's creator or in its ancestry
  chain is sealed out of `none`-mode agents the same as anyone else without
  a direct grant. The `scion keys` CLI uses the keys operation,
  so the `none`-mode seal does not apply to it. Raw delivery through the
  message API has been removed (see [Retired raw field](#retired-raw-field)).

---

## Mixed Modes in a Tree

Mixed message modes within a creation tree are allowed. Key behaviors:

- **Symmetric tree bond:** A `tree`-mode agent can exchange messages with
  same-project agents in its own creation tree that are in `tree`, `project`, or
  `hub` mode, or in `direct` mode when they are its direct parent or child. For
  example, a `project`-mode root can message its `tree`-mode descendants and
  they can reply without the root switching to `tree`.
- **`direct` keeps its direct-neighbour restriction:** A `direct`-mode child
  under a `project`-mode parent **cannot** message its parent in either
  direction, and a `direct`-mode agent can only message a `tree`-mode relative
  when they are direct parent and child.
- **`owner` and `none` are never overridden:** An `owner`-mode agent has no
  agent-to-agent edges in either direction, even inside the same creation tree.

---

## Quarantine (mode=none)

Setting an agent to `none` mode immediately blocks all message-plane delivery.
This is a quarantine kill-switch independent of the agent's role.

### Quarantine behavior

- The mode change takes effect on the **next message delivery**. There is no
  grandfathering of open conversations.
- Delivery to a newly-quarantined agent fails closed. The sender receives a
  system-plane notice about the delivery failure.
- **Super-admin** can still reach quarantined agents.
- An agent created in `none` mode still runs the task given at creation: the
  task is passed to the harness when the agent starts, not delivered on the
  message plane. A task sent afterwards as a message is refused like any
  other message unless a super-admin sends it.
- **Attach/PTY, and the keys operation (`POST /:id/keys`),** remain available
  to holders of `agent.attach`. Mode governs only the message plane. This
  includes the `scion keys` CLI, which uses the keys operation.
- **System-plane** messages (scheduled events, lifecycle notifications)
  continue to be delivered.

### Quarantining an entire branch

Use the cascade option to quarantine all descendants at once:

```json
{
    "mode": "none",
    "cascade": true
}
```

### Unquarantining

Only human owners (super-admin, project owner, or human lineage owner) may
unseal a `none`-mode agent by setting the mode back to `project` (or any
other non-`none` mode):

```json
{
    "mode": "project"
}
```

Agent callers receive `403 Forbidden` when attempting `none -> <non-none>`
(both direct and `?dryRun=true`). Setting `none -> none` remains a harmless
no-op, and agent-initiated cascades skip `none`-mode descendants without
unsealing them.

---

## Message Mode Grant Guard

Granting or widening an agent's message mode is subject to a monotonic
non-escalation ceiling across the canonical mode lattice:

```
none < owner < direct < tree < project < hub
```

### Agent callers

An agent caller may only grant a resolved mode that is less than or equal to
its own live stored `messageMode`:

1. The calling agent's current record is loaded live from the store; lookup
   failure denies the grant (fail-closed).
2. The calling agent's stored `messageMode` must be a valid mode (empty or
   unrecognized stored modes fail closed).
3. The target agent is in the **same project** as the caller.
4. `resolvedMode <= callerAgent.MessageMode` under the canonical ordering
   above (`none < owner < direct < tree < project < hub`).

**Additional `hub`-mode requirements:** When granting `hub` mode, an agent
caller must additionally satisfy:

- The calling agent's stored role is **full**.
- The calling agent holds the `project:agent:set_message_mode` scope.

A `owner`-mode agent cannot grant `direct`, `tree`, `project`, or `hub` to a
child or descendant; a `project`-mode agent cannot grant `hub`; and a
`hub`-mode agent without `full` role cannot grant `hub`. This ceiling applies
to all effective-mode mutation paths: explicit mode changes, template
resolution, parent inheritance, default resolution, cascades, and dry-run
previews.

### Create-time mode resolution for agent callers

When an agent creates a child agent (via HTTP or headless dispatch), effective
mode resolution follows these rules:

| Create input | Behavior for constrained agent caller |
|--------------|---------------------------------------|
| No explicit `--message-mode` and no template mode (hub default) | Clamps to the parent agent's mode |
| Template explicitly sets a mode higher than the parent's mode (no `--message-mode`) | Refused (`403 Forbidden` on HTTP; error on headless dispatch) |
| Explicit `--message-mode` higher than the parent's mode | Refused (`403 Forbidden`) |
| Explicit or template mode less than or equal to the parent's mode | Allowed with the resolved mode |

### Human callers

Human callers with existing authorization (super-admins, project owners,
lineage owners) retain their existing rules across all modes and can seed
higher modes (including `hub`) on agents. A user access token granting `hub`
mode additionally requires a hub boundary.

### Behavior when Hub is disabled

Mode values may be configured while the Hub feature is off. The API/UI
report that the stored mode is inactive for external messaging. With the
switch off, a `hub` agent retains its same-project `project` behavior.
Enabling the Hub switch activates the stored modes without requiring
reconfiguration.

---

## Cross-Project DM Read Access

Cross-project conversation history is accessible to both endpoints when:

1. Both agents have valid, non-deleted records.
2. The Hub feature is enabled.
3. Both endpoints are in `project` or `hub` mode, with at least one in `hub`.
4. At least one permitted sending direction exists for the pair.

This means a `project`-mode recipient can list and read its incoming
cross-project DM even though it cannot reply. A hub-to-project downgrade
alone does not close reads if the reverse hub-to-project edge still exists.

**Turning the Hub switch off** (`cross_project_messaging_enabled: false`) closes all cross-project agent history/list/resolve/stream
access. Stored messages and authorized human audit views are retained.

**Project policy changes** govern new incoming content. Previously accepted
history remains readable while the other direction is still allowed.

---

## Cross-Project Denial Codes

When a cross-project message is denied, the server returns a stable,
machine-readable denial code:

| Code | Meaning |
|------|---------|
| `cross_project_disabled` | Cross-project messaging is disabled by the Hub administrator. |
| `cross_project_sender_mode` | The sender must be in `hub` mode to send across projects. |
| `cross_project_target_mode` | The recipient must be in `project` or `hub` mode. |
| `cross_project_inbound_none` | The recipient's project does not accept external agent messages. |
| `cross_project_origin_not_member` | The sender's originating user is not an active member of the recipient's project. |
| `cross_project_untrusted_origin` | The sender's identity origin could not be verified (missing ancestry, non-human root, federated identity, deleted/disabled user). |
| `cross_project_surface_unsupported` | Cross-project messaging is not supported for this conversation type (e.g., group rooms). |

Denial codes are returned in the `MessageDecision.Code` field and in API
error responses. The UI maps these codes to user-visible explanations.

---

## Retired raw field

Raw delivery (the former `raw` flag on the message API, which sent literal
keystrokes to an agent's terminal) has been removed. Use `scion keys` or
`POST /:id/keys` instead; that operation is authorized like `agent.attach`,
not by message mode. The `scion message --raw` flag has also been removed: it
fails before sending anything, with guidance naming `scion keys`.

A request that still carries `raw` is rejected with `422 raw_input_removed`
before any side effect: no authorization-dependent delivery, persistence,
fan-out, wake, event, or sender resolution. Both spellings and every value
(`true`, `false`, `null`, a wrong type, or a malformed value) are rejected.

| Route | Field checked |
|------|---------|
| `POST /api/v1/agents/:id/message` and the project-scoped equivalent | `raw`, `structured_message.raw` |
| `POST /api/v1/broker/inbound`, `POST /api/v1/broker/inbound/routed` (Message Broker plugins) | `raw`, `message.raw` |
| Scheduled events and recurring schedules (advanced `payload` JSON) | `raw` |

The error message names `scion keys`; `details` carries `operation_id`,
`ingress`, and `replacement`. The former bridge codes
(`raw_combination_unsupported`) and `unsupported_capability` reasons
(`raw_plain_conflict`, `raw_broadcast_unsupported`,
`raw_scheduling_unsupported`, `raw_broker_ingress_unsupported`) are no longer
returned. See [API Reference](/scion/reference/api/#agents-apiv1agents) and
[Migrating from raw message delivery](/scion/reference/raw-message-removal/).

---

## API Reference: Project Messaging Policy

### Endpoints

```
GET  /api/v1/projects/{id}/messaging-policy
PUT  /api/v1/projects/{id}/messaging-policy
```

### GET Response

```json
{
    "crossProjectInbound": "none",
    "revision": 1,
    "effectiveCrossProjectInbound": "none",
    "hubCrossProjectEnabled": false,
    "capabilities": {
        "crossProjectConversationKinds": ["direct"]
    }
}
```

### PUT Request

```json
{
    "crossProjectInbound": "members",
    "expectedRevision": 1
}
```

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `crossProjectInbound` | string | Yes | One of: `none`, `members`, `any` |
| `expectedRevision` | int64 | Yes | CAS revision for optimistic concurrency; returns 409 on conflict |

### Authorization

| Caller | Result |
|--------|--------|
| Active direct project owner | ALLOWED |
| Local, unscoped Hub administrator | ALLOWED |
| Project admin (non-owner) | DENIED |
| All other callers | DENIED |

For related admin settings, see [Admin Settings](/scion/reference/admin-settings/).

---

## API Reference: Messaging Capabilities

### Endpoint

```
GET /api/v1/messaging/capabilities
```

Returns the Hub's current cross-project messaging capabilities without
exposing settings or topology.

### Response

```json
{
    "hubEnabled": true,
    "supportedModes": ["none", "owner", "direct", "tree", "project", "hub"],
    "crossProjectConversationKinds": ["direct"]
}
```

---

## API Reference: Target Resolution

### Endpoint

```
GET /api/v1/messaging/targets/resolve?project=<id-or-slug>&agent=<id-or-slug>
```

Read-only exact target lookup with privacy-preserving 404 responses.
Returns minimal identity and directional reachability without requiring
broad foreign project read access.

### Response

```json
{
    "agent": {
        "id": "<uuid>",
        "slug": "reviewer",
        "projectId": "<uuid>",
        "projectSlug": "tools"
    },
    "messageability": {
        "canMessage": true,
        "canReachViewer": false,
        "replyReason": "cross_project_inbound_none"
    }
}
```

Undisclosed and nonexistent targets return indistinguishable 404 responses.

---

## API Reference: set_message_mode

Changes the message mode of an agent and optionally cascades to all
descendants.

### Endpoints

```
POST /api/v1/agents/{id}/set_message_mode
POST /api/v1/projects/{pid}/agents/{aid}/action/set_message_mode
```

### Request

```json
{
    "mode": "none|owner|direct|tree|project|hub",
    "cascade": false
}
```

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `mode` | string | Yes | One of: `none`, `owner`, `direct`, `tree`, `project`, `hub` |
| `cascade` | bool | No | If true, apply the mode to all descendants of this agent |

### Response

```json
{
    "agent_id": "abc123",
    "mode": "none",
    "previous_mode": "project",
    "cascade": {
        "count": 3,
        "agent_ids": ["def456", "ghi789", "jkl012"]
    }
}
```

| Field | Type | Description |
|-------|------|-------------|
| `agent_id` | string | The target agent's ID |
| `mode` | string | The new message mode |
| `previous_mode` | string | The mode before this change |
| `cascade` | object | Present only when `cascade: true` was requested |
| `cascade.count` | int | Number of descendants whose mode was updated |
| `cascade.agent_ids` | string[] | IDs of the updated descendants |
| `cascade.skipped_count` | int | Number of descendants skipped (present when > 0) |
| `cascade.skipped_agent_ids` | string[] | IDs of skipped descendants (present when non-empty) |
| `cascade.details` | object[] | Per-agent transition details (`agent_id`, `agent_name`, `current_mode`, `new_mode`, plus `skipped` and `skip_reason` when skipped) |

### Authorization

| Caller | Result | Rationale |
|--------|--------|-----------|
| Super-admin | ALLOWED | May set any mode, including unsealing `none`-mode agents |
| Project owner | ALLOWED | May set any mode, including unsealing `none`-mode agents |
| Lineage owner (user in agent's ancestry) | ALLOWED | May set any mode, including unsealing `none`-mode agents |
| Full-role agent (same project, ancestor of target) | ALLOWED (cannot unseal `none`) | Full role includes `set_message_mode` scope; restricted to descendants (peers and self denied with `403`). Cannot unseal `none`-mode descendants (`403` on direct or `?dryRun=true` `none -> <non-none>`; cascades skip `none`-mode descendants) |
| Agent callers (non-full role) | DENIED | Insufficient role |
| Project admin (non-owner) | DENIED | Admin cannot unseal `none` agents |
| UATs (any scope) | DENIED | No UAT scope exists for this action |

**Quarantine seal guard.** Only human owners (super-admin, project owner, or
lineage owner) may transition a `none`-mode agent to a non-`none` mode. Agent
callers receive `403 Forbidden` on direct and `?dryRun=true` unseal attempts
(`none -> none` remains a no-op, and agent-initiated quarantine to `none`
remains allowed). When an agent caller cascades a non-`none` mode, `none`-mode
descendants are skipped and reported in `cascade.skipped_count`,
`cascade.skipped_agent_ids`, and `cascade.details[].skipped` /
`cascade.details[].skip_reason`.

**Message mode grant guard.** Whenever an agent caller widens a target's mode
(across any pair in `none < owner < direct < tree < project < hub`), the
requested mode must not exceed the caller's own live stored `messageMode`
(and granting `hub` additionally requires full role and
`project:agent:set_message_mode` scope). In cascades, descendants whose mode
would exceed the caller's ceiling are skipped and reported in
`cascade.skipped_count`, `cascade.skipped_agent_ids`, and
`cascade.details[].skipped` / `cascade.details[].skip_reason`. See
[Message Mode Grant Guard](#message-mode-grant-guard) for details.

### Semantics

- **Live effect.** Mode is read from the agent record at delivery time. A
  change applies to the next message; there is no grandfathering.
- **Transitions and quarantine seal.** Human owners may perform any transition
  with no preconditions, and mixed modes are allowed everywhere. Agent callers
  cannot unseal `none`-mode (quarantined) agents: direct and `?dryRun=true`
  `none -> <non-none>` requests return `403 Forbidden`, and agent cascades skip
  `none`-mode descendants without unsealing them.
- **Cascade is best-effort.** Each descendant is updated independently; a
  failure to update one descendant does not stop the rest. One audit event
  is emitted per affected agent.
- **Spawn defaults.** When a child agent is created with no explicit
  `--message-mode` and no template mode, its mode defaults (clamps) to the
  parent agent's mode. Templates or explicit flags requesting a mode above an
  agent creator's own mode are refused (`403` on HTTP; error on headless
  dispatch).
- **Audit.** Every mode change emits an audit record: actor, agent,
  from-mode, to-mode, timestamp.

---

## Permission Reference

### agent.message

| Field | Value |
|-------|-------|
| Permission ID | `agent.message` |
| Resource | `agent` |
| Action | `message` |
| Capability Kind | Scope (project-wide) |
| Description | Send messages to agents |
| UAT Scope | `agent:message` |
| Default Role | Project member |

This is the permission that gates user-to-agent messaging for `project`-mode
agents. It is project-scoped (not per-agent) because the relay rule makes
per-agent granularity dishonest: any agent could be asked to relay a message
across a per-agent boundary.

For more on the permission model, see the
[Permissions & Access Constraints Reference](/scion/reference/permissions-policy/).

### agent.set_message_mode

| Field | Value |
|-------|-------|
| Permission ID | `agent.set_message_mode` |
| Resource | `agent` |
| Action | `set_message_mode` |
| Capability Kind | Resource (per-agent) |
| Description | Change agent message mode |
| UAT Scope | `agent:set_message_mode` |
| Agent Scopes | `project:agent:set_message_mode` |
| Default Role | Project owner only (explicitly excluded from project admin) |

This permission is intentionally restricted:

- **Agent scope** (`project:agent:set_message_mode`) is granted to full-role
  agents only. Full-role agents can change message mode only for their own
  descendants within the same project (peers and self are denied with `403`).
  Agents with lesser roles cannot hold this scope.
- **UAT scope** (`agent:set_message_mode`): a user access token changes message
  mode only with this scope selected, only for an agent inside the token's
  boundary, and only when its holder may change the mode with a session: the
  project-admin exclusion and the lineage-owner rule apply to the token too.
  Granting `hub` mode with a token, whether by setting it, by a cascade to
  descendants, or when creating an agent, needs a hub-bound token. A
  project-bound token is refused when it sets or creates `hub` mode, and in a
  cascade a descendant that would newly receive `hub` keeps its mode. The
  scope is not part of `agent:manage`.
- **Excluded from project admin** because folding mode changes into the admin
  role would let admins unseal `none`-mode agents, breaking the quarantine
  boundary.
- **Distinct from `agent.update`** because project admins hold `agent.update`;
  if mode changes were folded into update, admins could unseal agents.

### project.chat_post

| Field | Value |
|-------|-------|
| Permission ID | `project.chat_post` |
| Resource | `project` |
| Action | `chat_post` |
| Capability Kind | Resource (per-project) |
| Description | Post messages into the project's chat threads |
| UAT Scope | `project:chat_post` |
| Default Role | Project member, project admin, project owner, hub admin, super-admin |

Posting in a project space's thread (`POST /api/v1/chat/conversations/{id}/messages` on a `space` conversation) and promoting an agent DM into a project space (`POST /api/v1/chat/conversations/{id}/promote`) require `project.chat_post` on the project, while reading project threads uses `project.read`:

- **Default project roles** (`member`, `admin`, `owner`) and hub administrators hold `project.chat_post`. Custom project roles are not backfilled on upgrade, so a read-only custom role keeps read access (`canPost: false` on `GET /api/v1/chat/conversations/{id}/messages`) until an administrator adds `project.chat_post` to that role.
- **Refused posts and promotions** return `403 chat_post_denied`.
- `project.chat_post` is checked on thread posts, scheduled thread sends and DM promotion only. Thread create; thread rename, default-agent change and delete; project attachment upload; message edit and delete; and thread posts sent through the agent message endpoint (`POST /api/v1/agents/{id}/message` with a thread key) keep their own checks and do not require `project.chat_post`.
- **User access tokens (UATs):** posting in a project thread with a UAT requires the `inbox:write` token scope, and the Hub checks `project.chat_post` on the token holder's account. The `project:chat_post` UAT scope keeps `project.chat_post` in the token's effective project permissions so a token with `project:manage` can grant roles that include it.
- **Scheduled chat sends:** a scheduled send in a project thread (`/api/v1/chat/conversations/{id}/scheduled`) needs `project.chat_post` when it is created and is checked again when it fires: if its sender can no longer post, it is marked `failed` with `no_access`.

See [Chat posting](/scion/hosted/ha/permissions/#chat-posting).

---

## Design Decisions Reference

The messaging authorization system is governed by a series of design decisions
ratified by the project sponsor. Key decisions:

| ID | Summary |
|----|---------|
| D1 | `message` is a first-class axis, split from lifecycle/attach |
| D2 | User-side messaging grant is project-coarse (relay rule) |
| D3 | Six-tier mode system: none, owner, direct, tree, project, hub |
| D4 | `owner` mode: strict user-to-agent only, no agent-to-agent edges |
| D5 | Mode is fully orthogonal to agent role |
| D6 | Piercing rules: super-admin pierces all; owner/ancestry pierce owner/direct/tree; user-identity-only |
| D7 | Mode changes restricted to human users and full-role agents; no UAT scope |
| D8 | System plane exempt from all mode checks |
| D9 | `direct` mode uses 1-degree parent/child edges; `tree` mode bonds agents in the same creation tree |
| D10 | Modes are mutable; mutation is foundational to the design |
| D11 | Hub mode: project cell + cross-project DMs; recipient may be project or hub mode |
| D12 | Message mode grant: monotonic non-escalation ceiling for agent callers (`resolvedMode <= caller.MessageMode` across `none < owner < direct < tree < project < hub`; `hub` additionally requires full role and `project:agent:set_message_mode` scope) |
| D13 | Cross-project DMs only in first release; group expansion must remain possible |
| D14 | Turning the Hub switch off blocks cross-project sends and agent history access; retains records |

---

## CLI Reference

For full CLI documentation, see the [CLI Reference](/scion/reference/cli/).

### `scion start --message-mode <mode>`

Sets the initial message mode when creating an agent. Overrides template
and parent inheritance. Valid modes: `none`, `owner`, `direct`, `tree`,
`project`, `hub`.

### `scion create --message-mode <mode>`

Sets the initial message mode for a provisioned agent. Same semantics as
`scion start --message-mode`.

### `scion set-message-mode <agent> <mode>`

Changes a running agent's messaging mode via the Hub API.

Flags:
- `--cascade` — apply the mode change to all descendant agents
- `--dry-run` — preview cascade effects without applying changes

Any mode widening by an agent caller is subject to the monotonic message mode
grant guard (see [Message Mode Grant Guard](#message-mode-grant-guard)).
Hub-only. Returns an error when Hub is not available.

### Cross-project messaging commands

```sh
# Send a message to an agent in another project
scion message --project <target-project> @<agent> "message"

# List conversations including cross-project DMs
scion conversation list --project <project>

# Get conversation with a cross-project agent
scion conversation get --project <target-project> @<agent>

# View cross-project conversation messages
scion conversation messages --project <target-project> @<agent> --limit 50

# Reply to a cross-project conversation by ID
scion message conv:<conversation-uuid> "message"

# Qualified fan-out to agents in multiple projects
scion message @<project-slug>/<agent-slug> @<other-project>/<other-agent> "message"
```

### Hub and project messaging administration

```sh
# View Hub messaging settings
scion hub messaging get

# Enable cross-project messaging on the Hub
scion hub messaging set --cross-project-enabled=true --revision <N>

# View a project's inbound policy
scion project messaging get --project <project>

# Set a project's inbound policy (uses CAS)
scion project messaging set --project <project> --policy members --revision <N>
```

These administration commands are human-only and unavailable in agent mode.

---

## Rollout and Rollback

### Rollout

1. Deploy schema migrations and compatible readers/writers with the Hub
   flag set to `false`. New endpoints may report unavailable until their
   enforcing phase lands.
2. Upgrade all Hub replicas before enabling the flag. Mixed-version
   enabled deployments are unsupported.
3. Use two designated test projects: set `members` on one, opt a
   designated sender into `hub` mode. Demonstrate DM delivery and denied
   reply, then grant the recipient `hub` mode and demonstrate the allowed
   reverse edge.
4. Verify membership removal and turning the Hub switch off against a queued message.
5. Keep default settings unchanged for all other projects/agents.

### Rollback

Turn the Hub flag off first. This stops subsequent cross-project decisions
and closes external agent conversation access. Retain message/audit records
and configured project policies for later recovery. Already-delivered
content remains outside recall.

Prefer rolling back application behavior while retaining additive schema.
Before downgrading to a binary predating the `hub` enum, export
configuration, disable the feature, and use an explicit migration to map
`hub` agents to `project` if required by the old reader.
