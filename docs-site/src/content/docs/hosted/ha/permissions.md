---
title: Permissions & Policy
description: Designing access control for Scion projects and agents.
---

Scion implements a robust, principal-based access control system to manage resources across distributed projects and teams. The system is built on the **Permissions Foundation** architecture, providing deterministic authorization evaluation, declarative route guards, and comprehensive auditing.

For a detailed technical specification of the permissions model, role definitions, access constraints, and agent identity claims, see the [Permissions & Access Constraints Reference](/scion/reference/permissions-policy/).

## Core Concepts

### Unified Authorization
Scion uses a `UnifiedAuthMiddleware` to enforce declarative route guards across the Hub. Every request undergoes deterministic authorization evaluation via a Decide path before reaching the handler, ensuring no resource can be accessed without explicit permission. Engine internals, settings handlers, User Access Token (UAT) endpoints, user management, integrations, and operations have all been converted to explicit permission-based checks, deprecating the legacy `requireAdmin` fallback.

### Roles and Bindings
Access is granted through explicit role assignments:
- **RoleDefinition**: A named collection of permissions (e.g., `developer`, `viewer`, `admin`).
- **RoleBinding**: A grant of a `RoleDefinition` to a principal (user, group, or agent) within a specific scope (Hub or Project).
- **Project Membership**: Users gain access to project resources by being bound to a role within that project.
- **Multi-Role Membership**: A principal (user, group, or agent) can hold one built-in project role (`project-owner`, `project-admin`, `project-member`, or `project-viewer`) plus any number of custom project-scoped roles. The project **Members** editor in the web UI shows one row per principal with its full role set, and saves the whole set atomically (`PUT /api/v1/projects/{id}/members/principals/{type}/{id}`, see the [API reference](/scion/reference/api/#projects-apiv1projects)). The last usable owner (an in-effect owner binding of an existing, active user) cannot be removed or demoted, nor can the last owner binding of any kind, and built-in role changes follow the owner/admin governance rules. Custom roles are governed as described under **Role & Binding Management** in [Managing Access and Infrastructure](#managing-access-and-infrastructure) below; the editor offers only the roles the Hub reports as grantable to you (`GET /api/v1/projects/{id}/members/assignable-roles`).
- **Project Ownership Comes Only From Role Bindings**: A project's `ownerId` field is informational and grants no access. Authority over a project comes only from project-scoped role bindings, so a user whose only claim was `ownerId` (for example a creator who was later removed from the project) is denied. Reading a project does not re-grant `project-owner` to its creator. Transferring ownership (`POST /api/v1/projects/{id}/transfer-ownership`) grants the new owner `project-owner`, downgrades the previous owner to member, and moves `ownerId`. At startup the Hub logs a warning, and grants nothing, for each legacy project whose `ownerId` user has no `project-owner` binding; an admin must add an owner binding for those projects.
- **Leaving a Project**: While the `hub.project_self_leave` [experiment](/scion/reference/experiments/) is on, a user who holds a direct project role can leave the project. In the web UI, **Leave project** is in the project page's header menu (every member can reach it), in the **Danger Zone** of project settings above **Delete**, and on the user's own row in the **Members** editor, where it replaces **Remove**. The action shows only when the project's capabilities report `canLeave`. When a leave is blocked it is shown disabled with the reason: the last usable direct owner must transfer ownership or delete the project first, and a member only through a group must leave the group. The dialog first runs a dry run and lists what leaving changes: the roles removed, the user's agents in the project (up to 50, with a count of the rest) that will be stopped and put on hold, the access tokens limited to the project that will be revoked, and that shared secrets and artifact steward rights stop applying. When the user keeps access through a group or a hub role, the dialog says so and lists no agents. **Delete these agents before leaving** deletes the listed agents one at a time and waits until the Hub confirms each delete. If a delete fails or cannot be confirmed, the dialog names the agent, offers **Retry** or **Cancel**, and does not leave. The option is disabled when the list is too long to show in full. A last-owner refusal links to **Transfer ownership**. After leaving with no remaining access, the user goes to the projects list and the project leaves it; a project page that later answers `404` shows that the user no longer has access. The API is `POST /api/v1/projects/{id}/leave`, which accepts an interactive session only.
- **Project Members Groups Are System-Managed**: Each project's members group is created by the Hub without an owner, and a startup backfill clears the owner on existing members groups, so a former project creator keeps no group-level authority over it. Updating, deleting, or changing the membership of a members group through the group API (`/api/v1/groups`) is restricted to hub admins, and no one — not even a hub admin — can set an owner on it. Manage project membership through the project members endpoints (`/api/v1/projects/{id}/members/...`) or the project **Members** editor instead.

### Delegation and Revocation
- **CanDelegate Admission Gate**: Prevents lateral privilege escalation by ensuring a principal can only grant roles or permissions they themselves possess.
- **Delegation Ceiling**: An agent acts with authority delegated by whoever created it, and that authority can never exceed its delegators'. For lifecycle actions and agent creation, every link in the agent's delegation chain must name a live delegator that holds the permission on the target resource: an active user, or an agent that exists and is not deleted (a stopped agent still counts). A deleted or deactivated delegator supplies no authority. The chain walk is limited to 10 links, and a cycle, a chain that is too deep, or a failed lookup denies the request. Delegation edges are project-scoped, so a resource in another project is denied.
- **Frozen Delegation Ceilings and Provenance**: When an agent is created, the Hub records where its authority came from (the creating credential) and freezes that credential's permission ceiling on the delegation edge. The child's role is capped to what the creating credential covers — for example, an agent created with a narrowly scoped [user access token](/scion/hosted/user/personal-access-tokens/) gets the highest role the token's scopes cover, and an explicit `--role` above that is rejected with `403`. The delegation walk then applies each hop's frozen ceiling, and agent token mint and refresh only issue scopes inside the chain's ceiling. Edges created before provenance was recorded still work for ordinary actions, but are denied for permissions that issue, use or deliver sensitive material (GCP service account use and assignment, secret read/use/delivery, env-var and skill delivery, and agent identity tokens). Such edges are also denied `artifact.read` and `artifact.create` (and every permission still marked reserved, which today includes `artifact.update` and `artifact.delete`) of the experimental [artifact service](/scion/reference/artifacts/), as well as `skill.create` and `skill.update`, and agent tokens issued along such a chain leave out the `project:artifact:read`, `project:artifact:write`, and `project:skill:write` scopes. An agent with no delegation edge is denied the artifact permissions too, and once every agent has an edge recorded, an agent without one is limited to non-sensitive reads and cannot get a new agent token. Recreate such agents to restore those capabilities (or have a user reincarnate them, see below).
- **Delegation Edges Follow the Agent**: Creating an agent records the agent, its delegation edge, provenance and audit record together; if dispatch to the Runtime Broker fails, they are all rolled back. Deleting an agent deactivates its edges, and restoring it reactivates them. A restore fails with `409` if a delegator is no longer active or a reactivated edge conflicts with an active one (and `503` if the Hub cannot check the delegators), leaving the state unchanged. To reincarnate another principal's agent you must be able to delegate the agent's role in the target project. The agent keeps its existing delegator and frozen ceiling unless you change its role with `--role`; then you become its recorded delegator, and a requester that descends from the agent is refused with `403`, because the new edge would close a loop in the delegation chain. If you are an agent, the agent's authority then depends on your delegation chain, so deleting you later takes it away; prefer a user for role changes on long-lived agents. One exception repairs agents left without recorded provenance, for example after a hub upgrade: when a user reincarnates an agent without changing its role and the agent's own delegation edge is missing or has no recorded provenance, or an edge further up its chain has no recorded provenance and every edge between it and the agent is accepted on this hub, the user becomes its recorded delegator, with recorded provenance, which clears the `ceiling_unrecorded` denial. A reincarnation by the agent itself or by another agent keeps the edge, as does a user's reincarnation of an agent whose chain is fully recorded, or whose first problem walking up from the agent is an edge this hub does not accept (for example one recorded with local development credentials on a hub without dev auth); recreate such an agent. An agent whose chain has a missing ancestor edge or a loop is suspended, and a reincarnation of it is refused with `409`. An agent whose delegator was changed by an earlier reincarnation by another agent (for example, one that now gets `403` when creating agents) is not repaired by this rule, because its chain is recorded; recreate it. Two role changes by a signed-in user (for example to `baseline` and back) also re-point its edge to that user, but recreating is recommended.
- **Credential Revocation**: Agent credentials and User Access Tokens can be instantly revoked, terminating access system-wide.
- **Agent-Bound Delegation Grants (`hub.agent_delegation` experiment)**: With the `hub.agent_delegation` [experiment](/scion/reference/experiments/) on, a local interactive user session can issue a bounded delegation grant (`POST /api/v1/agents/:id/delegations`, permission `agent.delegation.create`) to an agent the user controls (owner or in `ancestry`), binding the grant to the agent's current project and generation, a `project` or `hub` boundary, and a frozen permission ceiling narrowed by `agent_delegation_policy` (up to 10 active grants per agent and 50 per issuer; default lifetime 7 days, maximum 30 days; credential TTL up to `maxCredentialTtlSeconds`, default 900s, maximum 3600s; no subdelegation).
  - **In-container proxy socket**: Inside the agent container, `sciontool init` listens on a Unix domain socket at `~/.scion/delegation.sock` (mode `0600`, owned by the agent user; on Linux `SO_PEERCRED` accepts only the agent UID or `sciontool`'s UID). Processes in the container send `/api/v1/...` HTTP requests over that socket with `X-Scion-Delegation-Grant: <grant-id>` (up to 4 MiB body; redirects are not followed). `sciontool` exchanges the grant (`POST /api/v1/agents/:id/delegations/:grantId/exchange`) using the agent's own token, holds the `scion_adt_...` delegated credential in memory only (at most 2 active credentials per grant before the oldest is superseded), and refreshes it before expiry and whenever the agent's own token refreshes or resets.
  - **Admitted routes and message attribution**: An agent delegated credential is admitted only on `GET /api/v1/agents` (`agent.list`, filtering to agents where both the grant and the issuer hold `agent.read`; `view`, `phase`, `projectId`, `limit`, `cursor`, `runtimeBrokerId`, and `label` are supported, while `sort` or `ids` answers `400 delegated_list_sort_unsupported` and `scope=mine`, `scope=shared`, and `mine=true` list nothing), `GET /api/v1/projects/:id/agents` (`agent.list` and `agent.read` on that project when named by project ID; a slug in the path answers `403 credential_not_admitted`, and `sort` or `ids` answers `400 delegated_list_sort_unsupported`), `GET /api/v1/skills` (`skill.list` and `skill.read` on project-scoped skills within the grant boundary and the issuer's live access; `scope=global` and `scope=user` list nothing, and the retired `scope=core` answers `400` as it does for every caller), `GET /api/v1/templates` (`template.list` and `template.read` on project-scoped templates within the grant boundary and the issuer's live access; `scope=global` and `scope=user` list nothing; on every delegated list, each returned item carries only the `read` capability and the response has no list-level capabilities — see [Delegated lists](/scion/reference/agent-delegation/#delegated-lists)), `GET /api/v1/agents/:id` (`agent.read`), `GET /api/v1/projects/:id` (`project.read`), `GET /api/v1/agents/:id/pty` (`agent.attach` on the WebSocket handshake and preflight; other `agent.attach` routes such as `exec`, `env`, `reset-auth`, and `keys` are not admitted), and `POST /api/v1/agents/:id/message` / `POST /api/v1/projects/:projectId/agents/:agentIdOrSlug/message` (`agent.message`). A delegated message send is limited to a direct text message (`instruction`, `chat`, or `reply`) to the route's own agent (no group recipient, thread, conversation, mention, notification subscription, or interrupt) and is charged to the actor agent's send budget. Both the grant (`agent.message` on the target) and the actor agent's own messaging evaluation (message modes, cross-project policy, and standing) must allow; the issuer's ownership or ancestry never pierces a message mode. The stored message records the actor agent as `sender` (`agent:<slug>`) and `senderId`, and stamps `authorizingUserId` (the grant issuer) and `delegationGrantId`.
  - **Inspection and lifecycle revocation**: Management routes (`GET /api/v1/agents/:id/delegations`, `GET` and `DELETE /api/v1/agents/:id/delegations/:grantId`, `DELETE /api/v1/agents/:id/delegations/:grantId/credentials/:credentialId`, `POST /api/v1/agents/:id/delegations/revoke-all` (`agent.delegation.revoke_all`, held by `super-admin` and `hub-admin`), `GET /api/v1/users/me/delegations`, and `POST /api/v1/users/me/delegations/revoke-all`) stay available even when `hub.agent_delegation` is off so operators, issuers, agent owners, and the bound agent itself can inspect and revoke or relinquish grants. Soft-deleting, hard-deleting, restoring, or claiming an agent for reincarnation revokes all unrevoked grants bound to it (and their exchanged credentials) in the same transaction (`agent_deleted`, `agent_restored`, `agent_reincarnated`); deleting a project revokes grants of all project agents in the cascade transaction (`project_deleted`); suspending the agent (`agent_suspended`) or suspending or deleting the issuing user (`issuer_suspended`, `issuer_deleted`) revokes grants after commit while exchange and use checks deny immediately.

### Observability
- **Decision & Mutation Audit**: All authorization decisions and role mutations are captured in a structured audit log.
- **Explain API**: Administrators can use the Explain API to query why a specific permission was granted or denied for a principal on a given resource.

### Principals
A **Principal** is an identity that can be granted permissions.
- **Users**: Identified by their email address.
- **Groups**: Collections of users or other groups, allowing for hierarchical team structures.

### Resources
Permissions are granted on specific resource types:
- `hub`: The global Scion Hub instance.
- `project`: A project-level workspace.
- `agent`: An individual agent instance.
- `template`: An agent configuration blueprint.
- `scheduled_event`: A time-based recurring schedule or scheduled event.

### Actions
Scion uses a standardized set of actions:
- **CRUD**: `create`, `read`, `update`, `delete`, `list`.
- **Administrative**: `manage`.
- **Resource-Specific**: `lifecycle` (start, stop, suspend, restart, restore), `attach` (terminal, exec, env, reset-auth, the `POST /:id/keys` literal-terminal-input operation), `port_access`, `message`.

## Access Control & Authorization

Scion enforces strict role-binding-based authorization for all agent operations:
- **Agent Creation**: Requires active membership in the target project.
- **Agent Interaction**: Interacting with an agent (e.g., via PTY/terminal or structured messaging) is restricted to the agent's owner (the creator), users in the agent's ancestry chain, or system administrators. The default project-member role does not grant the `agent:message` permission — messaging authorization is aligned with the terminal attach permission gate.
- **Lifecycle vs. Attach**: Lifecycle operations (start, stop, suspend, restart, restore, reincarnate) are gated by `agent.lifecycle`, separately from `agent.attach` (terminal, exec, env, reset-auth) and `agent.port_access`. Because an agent runs with its creator's user-scoped secrets, the built-in `project-owner` and `project-admin` roles grant `agent.lifecycle`, messaging and `agent.port_access` but **not** `agent.attach`. Owners and admins can start, stop, and message other members' agents and open their forwarded ports, but cannot open a terminal on them. `project-member` does not carry `agent.port_access`; grant it to members through a custom project role. Owners and admins keep full access to their own agents and descendants through the resource-owner and ancestry grants. Changing an agent's container image follows the attach rule: a `PATCH` that sets or clears `config.image` needs `agent.attach` in addition to `agent.update`, and `scion reincarnate --image` or `--harness` (which adopts the target harness-config's image) needs `agent.attach` in addition to `agent.lifecycle`, so an owner or admin without `agent.attach` cannot change the image of another member's agent.
- **Port Access vs. Port Exposure Management**: An agent's creator (via the owner/ancestor relationship) and `project-owner`/`project-admin` roles hold `agent.port_access` on the agent, which lets them **open** its exposed ports through the Hub proxy, the port page link, and `scion tunnel`. A creator can also expose ports from inside the agent using `scion expose` (which authenticates with the agent's own `agent:port:forward` scope). Registering, deleting, or clearing an agent's exposed ports through the Hub (CLI, web, or API as a user) additionally requires `agent.port_access` at hub level; see [Port Forwarding Authentication & Authorization](/scion/hosted/user/port-forwarding/#3-authentication--authorization).
- **Keys (`POST /:id/keys`)**: Sending literal terminal input through this dedicated Hub operation is authorized exactly like `agent.attach`, never through `agent.message` or a message-mode setting — a closed or `none` message mode does not block it, and message authority alone does not grant it. A human session or User Access Token needs to own the target agent or hold live `agent.attach` (`ActionAttach`) on it — no built-in project role grants `agent.attach`; an agent credential additionally needs `ScopeAgentLifecycle`, the same project as the target, **and** a live attach relationship on the target evaluated through the shared relationship pipeline — same-project membership alone is not sufficient for an agent caller. An authenticated agent crossing its own project boundary is refused (`422`) on the project-scoped route unconditionally — that comparison runs before any scope or target check — and on the top-level route provided it already holds the lifecycle scope above (an agent lacking that scope is refused with `403 keys_denied` first, regardless of project). The disclosure also differs by route: on the project-scoped route this is decided before any target lookup, so it discloses nothing about whether the target exists in the foreign project; on the top-level route the target is resolved first (as for every other action on that route), so a foreign *existing* agent and a *nonexistent* one get different outcomes — the same disclosure trade-off that route's other lifecycle actions already make today, not a new trade-off introduced by keys. A federated (cross-Hub) agent identity is never one of the two caller kinds above — it is always denied, the same as any other unrecognized principal kind. The `scion keys` CLI command calls this operation. Raw delivery through `POST /:id/message` has been removed: a request carrying `raw` is rejected with `422 raw_input_removed` — see [CLI Reference](/scion/reference/cli/#scion-keys) and [API Reference](/scion/reference/api/#agents-apiv1agents).
- **Agent Deletion**: Only the agent's owner, a system administrator, or authorized agent callers can delete an agent. For an agent caller to perform a deletion, it must have `project:agent:lifecycle` (associated with the `full` role) and must target an agent within its own project (which closes a cross-project agent deletion vulnerability).

### Membership-Based Project Access (Visibility Eradication)

The legacy, non-functional project `Visibility` field (e.g., `private`, `team`, or `public`) has been completely eradicated. Instead, access control is governed entirely by membership-based policies. The same applies to agents, templates, harness configs, and skills: their `visibility` field has been removed from the API (including the agent SSE payload), and access depends only on scope and grants. Skill create and update requests that still include `visibility` are rejected with `400 validation_error`. User- and project-scoped templates, harness configs, and skills are readable only by their owner, project members, and Hub admins; Hub-wide member and viewer grants cover only hub- and global-scoped records (see [Security](/scion/reference/security/#34-fail-closed-api-authorization-and-resource-isolation)).
- **Project Scope Governance**: Access to a project and its associated resources is restricted to its members. A principal is a member when it holds any active project-scoped role binding, built-in (`project-owner`, `project-admin`, `project-member`, `project-viewer`) or custom, directly or through a group. A `project-visitor` binding is not membership. Expired, not-yet-active and revoked bindings do not count, and a group never confers `project-owner`. A principal whose only project membership is `project-viewer` can read the project, its agents, and its chat threads, but is not admitted for actions that require membership beyond `project-viewer`: cross-project agent messaging under the `members` inbound policy (`cross_project_origin_not_member`), runtime secret and environment-variable delivery to agents, and project-scoped secret delivery to agents of test-admin identities.
- **System-Managed Members Group**: Each project has a members group (`project:<slug>:members`) that Scion manages. It cannot be the principal of a role binding on any scope, and it cannot be added as a child of another group: such requests fail with `400 principal_ineligible` (`details.reason: project_members_group`). Grant roles to the members individually or to a dedicated group instead. Deleting an existing binding or child-group edge is still allowed.
- **Fail-Closed Retrieval (404 Gate)**: Project read access is verified via a `CheckAccess` gate on retrieval. If a caller is not authorized to read the project, the API responds with a standard `404 Not Found` (rather than a `403 Forbidden`) to prevent callers from probing the existence of private projects.

### Scheduler Authorization & Owner-Based Access Control

Scheduled events and recurring schedules are strictly protected using an **Owner-Based Access Control** model, combined with dedicated permissions and dynamic RoleBindings:
- **Owner-Based Protection**: Only the creator (the owner) of a schedule/event, or a system-wide administrator, has the authority to view, update, delete, or otherwise manage a scheduled event or recurring schedule. This is enforced via creator/owner ID validation at the API handlers layer.
- **Project Member Permissions**: The built-in `project-member` role carries `scheduled_event.create`, `scheduled_event.list` and `scheduled_event.read`, so members can schedule events within their project; `project-admin` also carries `scheduled_event.update`.
- **Scheduler Permissions**: A set of 7 dedicated permissions are enforced across scheduler endpoints:
  - `scheduled_event.read`: Permission to read a scheduled event or recurring schedule.
  - `scheduled_event.list`: Permission to list scheduled events and recurring schedules.
  - `scheduled_event.create`: Permission to create a scheduled event or recurring schedule.
  - `scheduled_event.update`: Permission to update a recurring schedule (including pausing/resuming).
  - `scheduled_event.delete`: Permission to cancel a scheduled event or delete a schedule.
  - `hub.scheduler.read`: Permission to read hub-wide scheduler configurations.
  - `hub.scheduler.update`: Permission to update hub-wide scheduler configurations.

## Positive Authority & Monotonic Restrictions

Scion operates on a single positive-authority model using **RoleBindings** to grant permissions, supplemented by **AccessConstraints** to enforce maximum boundaries.

### Positive-Authority (RoleBindings)
All permissions in Scion are additive and must be explicitly granted via a RoleBinding.
- **RoleDefinition**: A named set of allowed permissions (e.g., `project:viewer`, `project:developer`, `hub-admin`).
- **RoleBinding**: Connects a principal (User, Agent, or Group) to a RoleDefinition.
- **Scope**: RoleBindings exist at either `system` scope (system-wide permissions across the entire Hub) or `project` scope (permissions restricted to a single project space).

### Monotonic Restrictions (AccessConstraints)
An **AccessConstraint** is a maximum-permissions boundary that can only *reduce* (never widen) a principal's granted authority. It acts as an absolute ceiling.

:::note[User-Facing Access Boundaries]
In the Scion Web Dashboard, monotonic restrictions (AccessConstraints) are exposed and managed end-to-end as **Access Boundaries** under the Admin Suite. They provide a guided authoring workflow and an interactive preview engine to visualize security policies before committing them.
:::

- **Ceiling Enforcement**: If a RoleBinding grants a principal 10 permissions, but an AccessConstraint limits that principal to a maximum of 3 specific permissions, the principal will only have those 3 permissions.
- **Targeting**: AccessConstraints can target specific principals, entire group closures (a group and all its subgroups), or all principals (`all_principals`).
- **Offline Recovery**: Under `disabled: true`, an AccessConstraint is deactivated. This is used in offline recovery to restore administrator access in the event of a lockout.

### Resolution & Evaluation Logic
On any authorization request (evaluated via the Hub's `Decide` endpoint):
1. **Load Bindings**: The engine loads all active RoleBindings for the principal (including group memberships and synthetic agent scopes).
2. **Resolve Allowed Set**: The union of all permissions from these RoleBindings is compiled into an "allowed permissions" set.
3. **Apply AccessConstraints**: The engine queries and loads all non-disabled AccessConstraints that apply to the principal (matching on direct principal ID, group memberships, or `all_principals`).
4. **Calculate Intersection**: The effective permission set is the intersection of the resolved allowed set and the AccessConstraints' `maximum_permissions` ceilings. If no positive RoleBinding grants the permission, or if an AccessConstraint excludes it, access is denied (**fail-closed**).

## Capability-Based Access Control

The Hub API and Web UI utilize a capability gating system. Resource responses from the API include `_capabilities` annotations. These annotations explicitly state the actions the authenticated user is permitted to perform on that specific resource. This ensures granular UI controls (e.g., disabling the "Delete" button if the user lacks permission) and provides a secondary layer of API-level enforcement.

The skills list (`GET /api/v1/skills`) also returns a list-level `_capabilities` object. It includes `create` when the caller can create a skill in at least one scope the request covers: any scope when no `scope` filter is given (every signed-in user can create in their own user scope), otherwise only the filtered scope and `scopeId`. Listing itself is not reported as a capability, because a successful response already means the caller may list.

## GCP Service Account Assignment Gates

To prevent lateral privilege escalation—where an agent with low privileges creates a child agent with high privileges, or a user assigns a highly privileged GCP service account they shouldn't have access to—Scion implements a secure, **two-layer gate** for binding a GCP service account to any agent:

1. **Layer 1: Scion Hub Authorization**: The Hub's built-in authorization engine verifies the caller has the `ActionAssign` permission on the GCP service account resource within Scion. For project-scoped service accounts, the `project-owner`, `project-admin` and `project-member` roles hold `gcp_service_account.assign`, so every owner, admin and member of a project passes this layer for any project-scoped service account in that project.
2. **Layer 2: GCP IAM Policy (`actAs`)**: This layer runs only when `gcp_iam_check_mode` is set to `enforce`; in the default `off` mode, Layer 1 alone decides project-scoped assignment. `enforce` is strongly recommended, see the caution under [GCP IAM Check Mode](/scion/reference/server-config/#gcp-iam-check-mode). Under `enforce`, the Hub evaluates Google Cloud's IAM delegation model via the **GCP Policy Troubleshooter v3 API**. It verifies that the caller's GCP principal possesses `iam.serviceAccounts.actAs` permission on the target service account.

### The `actAs` Validation Gate

The `actAs` (impersonation) check is critical because binding a service account to an agent grants that agent real cloud authority. 

| Layer | Checked Authority | Action | Checked Principal |
| :--- | :--- | :--- | :--- |
| **Hub Authorization** | Inside Scion | `ActionAssign` | Scion User/Agent |
| **GCP IAM** | Inside Google Cloud | `iam.serviceAccounts.actAs` | Caller's GCP Principal |

*Note: The Hub's own `roles/iam.serviceAccountTokenCreator` permission is used to perform impersonated credential probes. It is NOT the permission checked on the caller. The permission evaluated on the caller is `iam.serviceAccounts.actAs` (typically granted via `roles/iam.serviceAccountUser`).*

### Fail-Closed Resolution

If Policy Troubleshooter returns an indeterminate or unknown status (e.g., `ACCESS_STATE_UNKNOWN_CONDITIONAL` due to IAM conditions, or `ACCESS_STATE_UNKNOWN_INFO_DENIED` due to insufficient Hub reviewer permissions), Scion **fails closed** and denies the assignment immediately. There is no fallback to `getIamPolicy`, which can easily fail open or miss complex project-level, group-level, or org-level bindings.

### Asymmetric Cache TTLs

To maintain high API performance without violating security constraints, assignment decisions are cached using asymmetric TTLs:
- **Allow TTL**: **60 seconds**
- **Deny TTL**: **10 seconds**
- **Indeterminate / Error States**: **Never cached**. Transient failures are retried immediately on the next request to prevent short outages from becoming fixed-length service blocks.

The cache is automatically invalidated for a target service account when that service account is deleted, or when a Hub-initiated IAM mutation occurs.

### IAM Prerequisites for Enforcement

For Policy Troubleshooter to evaluate a caller's IAM permission across the organization, the Scion Hub's own GCP service account must be granted the **IAM Security Reviewer** role (`roles/iam.securityReviewer`) at either the Google Cloud project or organization level.

### Hub Identity Access for the Assignment Check

The Hub's identity needs access to run the Policy Troubleshooter check against the project or organization that holds each target service account. Until it has that access, service account assignment is denied.

When check mode is `enforce`, the Hub's service account needs `roles/iam.securityReviewer` in **every** GCP project that holds a service account you assign, not only in the Hub's own project. A grant at the organization level covers all projects in it. For a service account in another project, grant the role on that project:

```bash
gcloud projects add-iam-policy-binding <service-account-project> \
  --member="serviceAccount:<hub-service-account>" \
  --role="roles/iam.securityReviewer"
```

If the role is missing there, assignment is refused with `403` and a message that names the service account's GCP project, the Hub's service account and the IAM Security Reviewer role, and gives this command with both values filled in. If the Hub does not know its own service account email, or the project ID or that email does not have the shape of a GCP project ID or service account email, the refusal instead uses the generic message below; grant the role as shown above. Retrying does not help until the role is granted. Other check failures, such as the Policy Troubleshooter API being disabled or a transient error, keep the message "Could not verify your permission to use this GCP service account because the check did not complete; try again".

Registering or verifying a service account checks this ahead of time. When check mode is `enforce` and the account is in a GCP project other than the Hub's own, the Hub asks Policy Troubleshooter about that project. If the Hub's service account is refused there, or the project is not found, the response still succeeds and carries the same message, with the gcloud command, in its `warnings` list: registration returns it with `201`, and verification only with `200`, since a verification that fails returns its error without warnings. A project that does not exist and one the Hub may not read give the same response. The warning is advisory only: it does not block registration or change the account's verification status. Other outcomes of that call, including a disabled API or a transient error, add no warning. Accounts in the Hub's own project, and all accounts while check mode is `off`, are not checked this way.

If the check cannot run because of the Hub's identity, that Hub instance reports the check `sa_assign_check` as `degraded` in its health row, and the admin health summary (`GET /api/v1/admin/health/summary`) reports it in a `service_account_check` section that lists the instances reporting it. Every Hub replica returns the same section.

### Start-Time Admissibility Check

An assignment that was valid when it was made can stop being usable later. Before the Hub starts, restarts or resumes an agent with an assigned service account (from the Web Dashboard, the API, or `scion start` / `scion resume`), it checks that the account:

- still exists and is still reachable from the agent's project;
- is still verified, under the same email the agent was assigned;
- for a hub-scoped account, is still allowed by `gcp_iam_check_mode: enforce`.

If any check fails, the start is refused with `400` (`403 identity_assign_denied` for a hub-scoped account the check mode no longer allows) and a message that says what to fix (for example, re-verify the service account or assign another one), instead of the agent starting and failing later when it asks for a token. If the Hub cannot complete the check, the start fails with `500`. Stop and suspend are not checked. Every token request repeats the same check, so passing it at start does not exempt an agent later.

### Token-Request Authority

Each GCP token request from an agent (`POST /api/v1/agent/gcp-token` and `POST /api/v1/agent/gcp-identity-token`) is a new authorization decision for `gcp_service_account.use`. Besides the checks above, the principal recorded as the source of the agent's service account assignment must still hold `gcp_service_account.assign` on that exact account at the time of the request, within the permission ceiling recorded with the assignment. The source is whoever made the assignment: the agent's creator for an assignment made at creation (including one taken from a project or hub default), the caller of a `PATCH` or reincarnate that changed the account, or the schedule's principal for a scheduled dispatch. A default selects an account but grants no authority. When `gcp_iam_check_mode` is `enforce`, the source must also still pass the `actAs` check on the account; an indeterminate result denies. In `off` mode the Hub policy check alone applies, as at assignment. What each outcome writes to the Hub log is described in [Token-request logging](#token-request-logging).

If the source has lost `gcp_service_account.assign` on the account (for example, it was removed from the project, or from the hub's members for a hub-scoped account), has been suspended or deleted, or the assignment has no recorded source (`ceiling_provenance_missing`), the request is refused with `403` and the message `GCP service account use is not authorized`. On upgrade, a one-shot startup migration (`sa_assignment_legacy_backfill`) creates assignment rows (`assigned_via: legacy_backfill`) for live `assign`-mode agents that predate assignment provenance and have a single active recorded delegation edge, pointing at that edge's delegator and `delegator_type`. Agents skipped by the backfill (or whose recorded assigner later lost access) must be reincarnated with the same role by a signed-in user who holds `gcp_service_account.assign`, re-assigned from a principal that holds the permission, or recreated (see [Service-account assignment backfill](/scion/reference/delegation-provenance-adoption/#service-account-assignment-backfill)). A Cloud Run sandbox agent that runs as its Runtime Broker's host service account follows the same rule: the user who requested passthrough is the recorded source and must hold `gcp_service_account.assign` on the host account; the Hub's configured defaults and settings administrators are never substituted for it.

An agent whose own delegation chain has an unrecorded hop (an agent from before delegation provenance was recorded) is refused, even when its service account assignment has been recorded again since. Adopt its delegation (see [Delegation provenance adoption](/scion/reference/delegation-provenance-adoption/)) or recreate the agent. An agent with no delegation record of its own is admitted only before the Hub's delegation-edge backfill has completed; after it, or when a parent agent in its chain has no delegation record (for example, because the parent was deleted), the request is refused. Recreate the agent from a live principal.

An [access constraint](#monotonic-restrictions-accessconstraints) on the agent also applies: a constraint whose maximum permissions do not include `gcp_service_account.use` refuses the token request.

An agent that is not in good standing (suspended by a hold, below a suspended or deleted parent agent, or rooted at a user who is inactive or no longer admitted to the project) is refused before this decision.

The same rule, standing included, applies when the Hub fetches a `gs://` link from chat with the sending agent's service account (see [gs:// links in chat](/scion/hosted/single-node/hub-server/#gs-links-in-chat)). A refused fetch looks like any other unavailable object.

If the Hub cannot save the result of a service account verification (on registration, minting or an explicit verify), the request fails with `500` instead of reporting success. On registration the account record already exists, so re-run verification on it (`scion project service-accounts verify <id>`, or `POST .../gcp-service-accounts/<id>/verify`) rather than registering it again.

#### Token-request logging

Token requests are not logged on every request at the default log level. What the Hub writes depends on how the request ends:

- **Token minted.** The Hub logs a `GCP token audit event` on the `hub.audit` subsystem at DEBUG level, with `event_type` (`gcp_access_token` or `gcp_identity_token`), `success: true`, `agent_id`, `project_id`, `sa_email`, `sa_id`, and `audience` (for `gcp_identity_token`). At the default `info` level this record is not written. To keep it, raise that subsystem to DEBUG, for example `SCION_LOG_LEVEL=info,hub.audit=debug` (see [Controlling the Log Level](/scion/hosted/single-node/observability/#controlling-the-log-level)).
- **Token generation failed.** When the request passes every check but the call to GCP to generate the token fails, the Hub logs the same event at WARN level, with `success: false` and a `fail_reason`.
- **`gcp_service_account.use` refused.** The Hub logs `GCP token mint refused: service account use not authorized` at INFO level, with the agent, the service account and the deny cause.
- **`actAs` check.** In `enforce` mode, the `actAs` check writes its own `SA assignment audit event` on every request that reaches it, before the token is generated: at INFO level when it allows and at WARN level when it denies or is indeterminate. The record names the recorded source as the caller, the service account and the surface `agent-gcp-token-mint`, but not the agent.
- **Other refusals.** Other refused requests (for example a rate limit, an agent not in good standing, or a missing token scope) get an error response but no `GCP token audit event`.

Only the `GCP token audit event` is logged on the `hub.audit` subsystem. The `gcp_service_account.use` refusal line and the `actAs` `SA assignment audit event` are not, so filtering on `hub.audit` misses refusals.

The `gcp_service_account.use` decision is not written to the authorization decision log, which records decisions on projects and agents only.

Some agents get Google tokens without calling these endpoints, so no Hub log records those mints; they appear only in Google Cloud's audit logs:

- On the Kubernetes runtime in `assign` mode, the agent pod gets its tokens from the GKE metadata server through Workload Identity (see [GCP Identity Mode "assign"](/scion/hosted/ha/kubernetes/#gcp-identity-mode-assign-workload-identity-mapping)).
- A Cloud Run Instances agent with a native identity (a flat `cloudrun` Runtime Broker under `hub.flat_cloudrun_target`, or a legacy `cloudrun` profile under `hub.cloudrun_native_identity`) uses the instance's metadata server, and the Hub refuses its token requests (see **Cloud Run Instances** under [Hub-Default GCP Identity](#hub-default-gcp-identity)).

### Service Account Visibility

Any project member, agents included, may see the email of a service account the project can use. A caller outside the project may not. The list endpoints apply this rule:

- `GET /api/v1/projects/<project>/gcp-service-accounts` and `GET /api/v1/gcp-service-accounts?scope=project&scopeId=<project>` require read access to the project. Project members can list, and an agent can list only its own project's accounts. Anyone else gets `403`. With `includeHubScoped=true` the list also includes the hub-scoped accounts the project can use. An unknown project returns `404`.
- A user access token now needs the `project:read` scope to list a project's accounts on either route; without it the list returns `403`.
- `GET /api/v1/gcp-service-accounts?scope=hub` requires hub membership: the hub-member and hub-viewer roles carry `gcp_service_account.list`. Users who are not hub members, and agents, get `403`. An agent sees the hub-scoped accounts it can use through its own project's list with `includeHubScoped=true`.

Error messages follow the same rule. A message names an account only when the caller already has access in the account's project (for example while creating an agent there), or is a hub member and the account is hub-scoped. The "not available" message is the same for an account that does not exist and one the caller cannot see, so it never names an account.

### Identity Error Codes

GCP identity failures carry a stable `code`. The message names the step that failed, the scope (project, profile or hub) and who can fix it.

| Code | Status | When | Remedy in the message |
| :--- | :--- | :--- | :--- |
| `identity_not_verified` | 400 (422 when setting the hub default) | An agent is created, patched, reincarnated or started with an account the Hub cannot obtain tokens for. Also returned when a project default (400) or the hub default (422, like the hub settings' other validation errors) is set to an unverified account. | A project admin grants the Hub's service account `roles/iam.serviceAccountTokenCreator` on the account, then verifies it (`scion service-accounts verify <id>`). A hub admin does this for a hub-scoped account (`--global`). |
| `identity_default_invalid` | 400 | A configured default (project, per-broker, per-profile or hub) names an account that is not available in the project or not verified. | Names the default (`project default`, `project default for Runtime Broker "<broker>"`, `project default for profile "<profile>"` or `hub default`), the setting to change (`defaultGCPIdentityServiceAccountID`, the broker's entry in `defaultGCPIdentityServiceAccountIDByBroker` / `scion project identity default set\|unset --broker <brokerId>`, the profile's entry in `defaultGCPIdentityServiceAccountIDByProfile`, or `agent_defaults.default_gcp_identity_service_account_id`) and who changes it (a project admin, or a hub admin for the hub default). |
| `identity_assign_denied` | 403 | The caller may not assign the account. Also returned, still as 403, when an agent is started, restarted or reincarnated with a hub-scoped account that `gcp_iam_check_mode` no longer allows. | Names what is missing: `gcp_service_account.assign` (a project owner or admin grants it by adding the caller to the project; for a hub-scoped account, a hub admin adds the caller to the hub's members), `iam.serviceAccounts.actAs` on the account (an IAM admin of the account's GCP project grants it, for example with `roles/iam.serviceAccountUser`), or `gcp_iam_check_mode: enforce` for a hub-scoped account (a hub admin sets it). Delegation-chain denials for agents keep their own messages. |
| `identity_not_mapped`, `identity_ksa_mismatch`, `identity_ksa_conflict` | 400 | Kubernetes Workload Identity mapping and KSA conflict errors. | See [assign on Kubernetes](/scion/hosted/ha/kubernetes/#gcp-identity-mode-assign-workload-identity-mapping). |
| `identity_ambiguous` | 400 | A service account reference matches more than one account. | Retry with one of the listed ids. |
| `identity_reserved` | 400 | A service account email matches a reserved platform identity (such as the Hub's own GCP service account). | Use a dedicated GCP service account for agents instead of the Hub's own identity. |

An account that does not exist, or that the caller cannot see from the project, is still refused with `400 validation_error` and the same "not available" message as before.

### Hub-Scoped Service Accounts

Hub-scoped service accounts are defined globally at the Hub level rather than being restricted to a single project. This allows Platform Ops to make shared service accounts available for selection across multiple project-level workspaces.

Any current hub member may register an existing (bring-your-own) account at hub scope, with `scion service-accounts add <email> --gcp-project <gcp-project> --global` or the API. Registering does not make the account assignable on its own: assignment goes through the gates below.

To prevent unauthorized assignment of global resources, Scion applies specialized security logic:
- **Enforcement Mode Dependency**: Assignment of a hub-scoped service account is **unconditionally denied** if `gcp_iam_check_mode` is set to `off`. Because "off" mode disables the GCP IAM validation layer, letting users assign global service accounts without an `actAs` check would create a massive security risk. Hub-scoped service accounts require `gcp_iam_check_mode: enforce` to be assigned.
- **Dynamic Membership Checks**: Only current, active members of the Hub or project who possess `ActionAssign` on the resource and pass the Policy Troubleshooter `actAs` check can bind the service account.
- **Former-Member Denial**: If a user is removed from a project or leaves the organization, they immediately lose the ability to assign those service accounts—even if they were the user who originally created or registered the service account record in Scion. Ownership-based bypasses do not apply to hub-scoped service accounts.

### Project-Default Service Accounts

To streamline the agent creation workflow, project administrators can configure a project-default GCP service account that is automatically applied to newly created agents. However, to prevent privilege-escalation bypasses, this assignment is strictly gated:
- **Enforced at Creation and Selection**: The Policy Troubleshooter `actAs` evaluation is automatically triggered whenever an agent is created using the project's default service account, or when a user selects the default service account option.
- **Unauthorized Bypass Prevention**: If a user does not possess `iam.serviceAccounts.actAs` permission on the project's default service account, they are barred from creating agents under that project with the default identity, even if they have full project access.

:::note[GCP identity and harness authentication]
Assigning a GCP service account (`assign` or `passthrough`) is not a harness auth method choice — it only feeds the final auto-detection step. If a user has a provider API key in their profile, auto-detection picks that key before the assigned service account. To require Vertex AI for the project regardless of user keys, set the project's default harness auth (`scion.io/default-harness-auth`) to `vertex-ai`. See [How a Harness Auth Method Is Chosen](/scion/local/agent-credentials/#how-a-harness-auth-method-is-chosen).
:::

#### Per-Broker Default Service Accounts

A project can set a default service account per Runtime Broker in the project settings API field `defaultGCPIdentityServiceAccountIDByBroker` (a map of Runtime Broker ID to registered service account ID, stored as the project annotation `scion.io/default-gcp-identity-service-account-id-by-broker`). This rung lets a project assign a broker-specific service account—such as an account listed in a Cloud Run instance's `runtime_target.assignable_service_accounts` or mapped on a Kubernetes Runtime Broker—without changing the project-wide default used by other Runtime Brokers.

- **Which Runtime Broker counts**: the Runtime Broker the agent is placed on (resolved before the identity ladder runs, and pinned on the agent).
- **Keys and validation**: each added or changed key must be the ID of an existing Runtime Broker (`400` if the Runtime Broker does not exist), and the map holds at most 64 entries. Each added or changed value must name a verified service account reachable from the project. Unchanged entries are not re-validated on save, and removing an entry is always allowed (including `scion project identity default unset --broker <deleted-uuid>`), so a deleted Runtime Broker or stale account never blocks other edits; entries for deleted Runtime Brokers are ignored at ladder resolution.
- **Precedence and no-fallback**: when the create request carries no explicit GCP identity, a matching entry assigns its service account (mode **Assign**), winning over the project-wide default (including an explicit project **Block**) and the Hub default. Each agent create and scheduled dispatch runs the same creator `actAs` authorization and verification checks as the project default (`project-broker-default` origin) and fails closed without falling through if the configured account is unverified, missing, or unauthorized. When a Runtime Broker rejects an identity supplied by a default rung with HTTP `400` on create (for example, an account not in a Cloud Run instance's `assignable_service_accounts`), the Hub appends which default rung supplied it and how to change or clear that default.
- **CLI and Web UI**: from the CLI, run `scion project identity default set --broker <name|slug|id> <account>`, `scion project identity default unset --broker <name|slug|id>`, or `scion project identity default show` (`scion project settings set|unset defaultGCPIdentity --broker ...` delegates to the same path). `PUT /api/v1/projects/{id}/settings` keeps the stored map when `defaultGCPIdentityServiceAccountIDByBroker` is omitted or `null`, and clears it when sent as `{}`. In the web UI, edit **Project Settings > Configuration > Auth & Security > Per Runtime Broker default service accounts**: choose from the Runtime Brokers providing to the project and verified service accounts (stored entries whose Runtime Broker is no longer linked render with `(not linked to this project)` so an admin can remove them; untouched saves omit the field). On `/agents/new` (**Additional Options > Auth & Security > GCP Identity**), selecting a Runtime Broker previews the inherited per-broker default (`Assign <SA> (inherited from project default for Runtime Broker "<name>")` and `No mode chosen: inherits Assign <SA> from this project's default for Runtime Broker "<name>".`) while omitting explicit `gcp_identity` from the create payload when left untouched. Project clone remaps project-scoped accounts in `defaultGCPIdentityServiceAccountIDByBroker`, and `scion service-accounts remove` reports (and with `--force` clears) per-broker defaults referencing the account.

### Hub-Default GCP Identity

Hub administrators can set a hub-wide default GCP identity in **Admin > Server Config > Agent Defaults > General** (`agent_defaults.default_gcp_identity_mode` and `default_gcp_identity_service_account_id`). The Hub picks the identity for a new agent from the first of these that is set:

1. The GCP identity in the agent create request. Not applicable to an agent dispatched by a schedule, which carries no explicit identity.
2. The project's per-broker default service account for the target Runtime Broker (see [Per-Broker Default Service Accounts](#per-broker-default-service-accounts)).
3. The project's default GCP identity. An explicit project **Block** counts as set, so the hub default is not consulted. (Whenever an agent's resolved GCP identity mode is explicitly **Block** — from the request, project default, or hub default — harness credential resolution also ignores any project default service account rather than treating it as an assigned GCP identity.)
4. The hub default. An explicit hub default of **Block** counts as set too.
5. Nothing configured at any rung: the Hub leaves the agent's GCP identity unset and sends no mode, so the Runtime Broker applies its runtime default: **Block** on every runtime except Kubernetes (on Cloud Run instances, this runs the instance as `block_service_account` with `SCION_METADATA_MODE=block`), **Passthrough** on Kubernetes.

This ladder applies the same way whether the agent is created interactively/via the API or dispatched by a schedule: a scheduled dispatch starts at rung 2, and a hub default with no project-level override reaches it exactly as it would an interactive create.

**Kubernetes runtime note**: on the Kubernetes runtime, **Block** runs the agent pod as a zero-privilege identity rather than refusing it: the operator's block Kubernetes ServiceAccount (`kubernetes_block_service_account`), or the namespace's default ServiceAccount when none is configured, with no Kubernetes API token mounted and only on Workload Identity nodes. This applies whether **Block** comes from the create request, an explicit project default, an explicit hub default, or a project or hub default of **Assign** with no service account selected. Zero privilege depends on IAM preconditions the operator must keep true; see [block on Kubernetes](/scion/hosted/ha/kubernetes/#block). Rung 6 (nothing configured) and a denied hub-default **Passthrough** (below) are not **Block**: they get the Kubernetes runtime default, **Passthrough**.

This also applies to agents created by earlier versions that wrote an explicit **Block** into an agent's own stored GCP identity when the intent was "nothing configured". That stored value is not migrated: such an agent starts on Kubernetes as a **Block** pod. Edit the agent's own GCP identity mode to change it (a project or hub default only affects agents created after the change).

**Passthrough** on Kubernetes reaches the pod's ambient identity (the node's or the pod's own Kubernetes ServiceAccount, whatever Workload Identity or the cluster otherwise provides). An explicit per-agent passthrough request goes through the broker-owner and host-SA checks. Operators who want the Hub to control which service account an agent on Kubernetes gets should configure **Assign** — at the project or hub default level, or per agent.

A hub-default **Passthrough** denied by either gate below — not the embedded Runtime Broker, or resolved to a non-local runtime profile — is treated the same as rung 6 on every runtime: the Hub leaves the agent's GCP identity unset rather than writing an explicit **Block**, and the Runtime Broker applies its runtime default: **Block** on most runtimes, **Passthrough** on Kubernetes. An *explicit* per-agent passthrough request denied by its own equivalent check still fails with its own clear error — this only changes what the hub *default* ladder does when it can't honor its own choice.

**Assign** on the Kubernetes runtime uses Workload Identity instead of the metadata
emulator every other runtime uses for **Assign**: the pod runs as a Kubernetes
ServiceAccount (KSA) already bound to the resolved GSA, and no
`SCION_METADATA_MODE=assign`/`GCE_METADATA_HOST` override or in-pod emulator is used.
The `actAs` and hub-scoped-service-account gates above are unchanged and evaluated
exactly the same way regardless of runtime — they authorize *who may be assigned* a
GSA, independent of how the runtime later establishes that identity. What differs on
Kubernetes is a separate, broker-side requirement: the resolved GSA must resolve to a KSA
through one of: (1) an explicit entry in `kubernetes_service_account_mappings` (runtime or
profile level, in the broker's own global settings — never read from a project's settings),
pre-provisioned by the operator (Scion never creates or modifies KSAs listed in mappings);
(2) annotation discovery of the single KSA in the agent's namespace annotated
`iam.gke.io/gcp-service-account` with the GSA (needs read-only `list` access to
`serviceaccounts` in that namespace); or (3) opt-in creation of the conventional
`<account ID>` KSA on first start when both `create_service_accounts: true` on the broker
(`runtimes.<entry>.create_service_accounts` or flat
`server.broker.instances[].runtime_target.create_service_accounts`) and
`hub.k8s_workload_identity_setup` on the Hub are enabled and the GSA was minted by the Hub
(needs `get`, `list`, and `create` on `serviceaccounts` for legacy brokers, or `get` and
`create` on flat instances — in a namespace dedicated to Scion agents; existing KSAs are
never modified, flat instances reuse only Scion-labelled KSAs, and name collisions fail with
`400 identity_ksa_conflict`). A dispatch whose GSA matches none of these fails before any
pod is created. See
[Running Scion on Kubernetes](/scion/hosted/ha/kubernetes/#gcp-identity-mode-assign-workload-identity-mapping)
and [setup-gcp.md §2i](/scion/hosted/ha/setup-gcp/#2i-gke-workload-identity-for-gcp-identity-mode-assign).

**Cloud Run Instances (`cloudrun`) under `hub.cloudrun_native_identity`**: when the [`hub.cloudrun_native_identity`](/scion/reference/experiments/#server-experiments-with-notes) experiment is on (dispatched by the Hub in `HubAgentDefaults.Experiments` on create, start, and restart), the Hub decides native identity before calling the Runtime Broker:
- **Broker profile report and Hub precheck**: for each `runtimes.<name>.cloudrun` profile, the Runtime Broker's heartbeat report (`mappingsReportVersion` `3`, `mappingsComplete: true`) sets `cloudRunNativeIdentity: true`, lists the lower-cased accounts from global `runtimes.<name>.cloudrun.assignable_service_accounts` in `serviceAccountMappings` with `source: "cloudrun_allowlist"`, and reports whether global `runtimes.<name>.cloudrun.block_service_account` is set as the boolean `cloudRunBlockAccount` (the block account email itself is never reported; `cloudrun-instances` profiles report `cloudRunNativeIdentity: false` with no entries, and a broker with `force_runtime` reports `incompleteReason: "force_runtime"`). Before dispatching create, start, or restart to a Cloud Run profile, the Hub checks the stored profile report (which must be at version `3` or later, complete, and confirmed within the last 15 minutes) and refuses before contacting the broker with `422 identity_not_mapped` (`checkedBy: "hub_report"`) when:
  - `details.reason: "cloudrun_account_not_attachable"` — mode is `assign` and the service account is not in the profile's reported `cloudrun.assignable_service_accounts` (`details.serviceAccountEmail` names it);
  - `details.reason: "cloudrun_block_account_missing"` — mode is `block`, unset (rung 5), or a hub-default `passthrough` (`RequireLocalRuntime`), and the profile does not report `cloudRunBlockAccount: true`;
  - `details.reason: "cloudrun_passthrough_unavailable"` — mode is explicit or project-default `passthrough`;
  - `details.reason: "cloudrun_native_identity_unsupported"` — the profile does not report `cloudRunNativeIdentity: true` (for example a `cloudrun-instances` runtime entry);
  - `details.reason: "cloudrun_broker_upgrade_required"` (`mappingsReportVersion < 3`), `"cloudrun_profile_unknown"`, or `"cloudrun_report_not_current"` (missing, incomplete, or older than 15 minutes).
- **Hub native decision, recorded state, and token minting**: the `actAs` and hub-scoped-service-account gates above run on the Hub the same way as on other runtimes. When the precheck passes on a profile with `cloudRunNativeIdentity: true`, the Hub records `native_cloud_run: true` on the agent (`appliedConfig.native_cloud_run`) before calling the broker (if the Hub cannot read the broker row or record the decision, the dispatch fails before any broker call), and sends the broker the native marker (`gcp_identity.native_cloud_run: true` on create; `SCION_METADATA_NATIVE_CLOUDRUN=1` in resolved env on start and restart). `native_cloud_run` is cleared only after a confirmed stop or delete, so an agent started with a native Cloud Run identity keeps that record even if `hub.cloudrun_native_identity` is later turned off. While `native_cloud_run` is recorded on the agent (or the live decision is true), the Hub strips `gcp:token:*` scopes from the agent's Hub tokens and refuses GCP token mint requests (`POST /api/v1/agent/gcp-token` and `POST /api/v1/agent/gcp-id-token`) with `403 forbidden` (`"the hub does not issue GCP tokens for agents on Cloud Run Instances; use the instance's metadata server"`).
- **Runtime Broker enforcement**:
  - **Assign**: requires the Hub's native marker (`gcp_identity.native_cloud_run` on create, or `SCION_METADATA_NATIVE_CLOUDRUN=1` with `SCION_METADATA_MODE=assign`, `SCION_METADATA_MODE_SOURCE=hub`, and `SCION_METADATA_SA_EMAIL` on start and restart; a request without the marker is refused with `400` `"agent \"<name>\": the hub did not mark this dispatch for native Cloud Run identity"`). The lower-cased email must be listed in `runtimes.<name>.cloudrun.assignable_service_accounts` in the broker's global `settings.yaml` (empty or unset allows no account and fails with `400` `"agent \"<name>\": GCP identity mode \"assign\" on Cloud Run Instances: account not attachable on this broker"`; a project's `settings.yaml` value is ignored with a warning, and global entries that do not match a lowercase `*.gserviceaccount.com` email log a warning by index). `assign` is also refused with `400` when the init firewall (`SCION_INIT_FIREWALL`) is enabled or set to an invalid value (`"agent \"<name>\": the init firewall (SCION_INIT_FIREWALL) is an unsupported combination with Cloud Run native identity (hub.cloudrun_native_identity); remove one of the two"`). The broker runs the instance as the assigned service account and rewrites the container's `SCION_METADATA_MODE` to `passthrough` (keeping `SCION_METADATA_SA_EMAIL` and `SCION_METADATA_PROJECT_ID` as informational environment variables) so the instance's metadata server serves the assigned account directly without the in-container metadata emulator.
  - **Block, unset (rung 6), and hub-default Passthrough**: run the instance as `runtimes.<name>.cloudrun.block_service_account` from the broker's global `settings.yaml` (a project's `settings.yaml` value is ignored with a warning, and a global value that is not a lowercase `*.gserviceaccount.com` email logs a warning and is treated as unset), with `SCION_METADATA_MODE=block` inside the container and no `SCION_METADATA_SA_EMAIL`, `SCION_METADATA_PROJECT_ID`, or `SCION_METADATA_NATIVE_CLOUDRUN`. If `block_service_account` is unset, the broker refuses the dispatch with `400` (`"agent \"<name>\": GCP identity mode \"block\" on Cloud Run Instances needs a block service account; set runtimes.<entry>.cloudrun.block_service_account on the broker"`).
  - **Explicit or project-default Passthrough**: refused with `400` on legacy `cloudrun` profiles (`"agent \"<name>\": passthrough is not available on Cloud Run Instances; assign an account or use block"`).
  - **Instance lifecycle and other Cloud Run shapes**: the instance carries the `scion-identity` label (the first 16 hex characters of the SHA-256 of the lower-cased service account email), and on start or restart this run's existing instance is deleted and recreated rather than started in place (dropping any cached IAP SSH exec key; an existing instance with no `scion-run-id` label is refused with a run conflict and left untouched). Legacy `cloudrun-instances` runtime entries have neither `assignable_service_accounts` nor `block_service_account` and refuse `assign` and `block` with `400`, and a start or restart whose resolved runtime or profile/runtime-entry selection changes after identity resolution is refused with `409`. While `hub.cloudrun_native_identity` is off on a legacy profile, the instance runs as `cloudrun.service_account` and `assign` uses the metadata emulator.
- **Cloud Run Runtime Broker instances (`server.broker.instances[].runtime_target`, `type: cloudrun` under `hub.flat_cloudrun_target`)**: Cloud Run instances are **always native** regardless of `hub.cloudrun_native_identity`. They send no service-account capability report on heartbeats; the Hub determines native execution from the stored Runtime Broker's `runtimeTarget.type == "cloudrun"`, records `native_cloud_run: true`, stamps the native marker, withholds `gcp:token:*` scopes, and refuses `/api/v1/agent/gcp-token` and `/api/v1/agent/gcp-id-token` with `403`. On the Runtime Broker (decided before any ownership record or filesystem side effect): `unset`, `block` (native marker required), and confined default `passthrough` run the instance as the required zero-role `runtime_target.block_service_account` with `SCION_METADATA_MODE=block` (the Hub's auth preflight treats these modes as having no ambient GCP credentials, `agentGCPCredentialsAvailable = false`); `assign` (native marker required, init firewall refused) checks `runtime_target.assignable_service_accounts` and runs the instance natively as that account, or refuses with `400` naming `server.broker.instances[<key>].runtime_target.assignable_service_accounts`; explicit `passthrough` (gated by [Passthrough Mode Security & PATCH Parity](#passthrough-mode-security--patch-parity) against `runtime_target.service_account` stored as the broker row's private GCP host pair, which is redacted from broker read/list responses and user-facing `403` refusal messages unless the caller holds `update` on the broker) requires no native marker on dispatch and runs the instance natively as `runtime_target.service_account` with `SCION_METADATA_MODE=passthrough`. Identity changes across start or restart delete and recreate the Cloud Run instance via the `scion-identity` label. See [GCP identity on Cloud Run and per-broker defaults](/scion/hosted/ha/multi-broker/#gcp-identity-on-cloud-run-and-per-broker-defaults).

The hub default does not bypass the existing gates:
- **Assign**: the service account must be verified and hub-scoped, and `gcp_iam_check_mode` must be `enforce`. These are checked when the setting is saved. Each agent creation also runs the same creator `actAs` authorization as project-default assignment, recorded under the audit surface `hub-default`. For a scheduled dispatch, the "creator" is the schedule's immediate creator (the user or agent that created the schedule), the same principal the project-default rung already authorizes against on that path.
- **Passthrough**: applies only when the agent is dispatched to the Hub's embedded (co-located) Runtime Broker. The Hub identifies its embedded Runtime Broker by the ID it records when it starts it, not by the `scion.io/broker-role` label, because a Runtime Broker's owner can set its labels. During startup the Hub API can accept requests before the embedded Runtime Broker has registered; an agent created in that window waits up to 15 seconds for registration rather than being denied immediately. If registration fails, the Hub has no embedded Runtime Broker until it restarts, and the Hub log says so on each affected create. This covers the single-node deployment. Even on the embedded Runtime Broker, passthrough also requires the agent's resolved runtime profile to be a local container runtime (`docker` or `podman`) that shares the host's metadata server. The profile is the one named in the request or the project's active profile, falling back to the Runtime Broker's default profile. A `kubernetes` profile, any other type (including Apple `container`), or a profile the Hub cannot resolve is denied this grant, as is any agent on a Runtime Broker other than the embedded one. In both cases the Hub leaves the agent's GCP identity unset rather than writing **Block**, and logs why. The Runtime Broker re-checks the resolved runtime before it honors passthrough. When this rung leaves the identity unset, the agent gets the runtime default (**Block**, or **Passthrough** on Kubernetes). Without this limit, a hub-wide default would expose the host identity of every registered Runtime Broker to every agent creator. It would also skip the checks on the Runtime Broker's owner and host service account that explicit passthrough requests go through. A project-default **Passthrough** (`defaultGCPIdentityMode: "passthrough"`, rung 3) goes through this same embedded-broker local-container confinement check and also checks the caller's passthrough authority (below) at agent create and scheduled dispatch, leaving the agent's GCP identity unset when either check denies.

### Passthrough Mode Security & PATCH Parity

In **Passthrough Mode**, an agent bypasses explicit service account binding and runs as the broker's registered GCP host identity (the GKE/GCE broker host's service account, or `runtime_target.service_account` on a flat `cloudrun` instance). Every passthrough surface (`POST /api/v1/agents`, `PATCH /api/v1/agents/{id}`, project default `PUT` and apply, Cloud Run sandbox translation and translation review, and `scion reincarnate --broker` moves; existing-agent start and restart are not re-gated) runs three checks before dispatch:

1. **Broker or Project-Provider Authority (`authPath`: `owner > admin > provider_grant`)**: The caller must be the broker owner, a Hub admin, **or** a user acting in a project to which the broker has been provided with its owner's consent (`brokerProviderHasOwnerConsent`: an operator-provisioned broker with no owner, `linkedBy` equal to the broker owner, `auto_provide`, or an active super-admin linker) and on which the caller may dispatch for that project (`canUseBrokerForProject` — `auto_provide` or `broker.dispatch`). Brokers whose host pair represents the Hub process's own metadata identity — co-located non-Cloud-Run instances (`scion.io/broker-role=embedded`) — are excluded from `provider_grant` and remain admin-only (on single-node deployments where the embedded broker has no recorded owner, an unscoped local platform administrator signed in directly counts as admin). Failing Check 1 answers `403` (`"GCP identity passthrough requires broker ownership, Hub admin, or the broker being provided to this project by its owner."`).
2. **Registered Host Service Account & Flat Cloud Run Redaction**: The broker row must have `gcpHostServiceAccountEmail` registered (fail-closed if unset). On flat `cloudrun` instances, co-located activation automatically refreshes `runtime_target.service_account` (and its parsed project ID) as the row's detected GCP host pair on startup (preserving any admin-pinned API override with a warning, clearing any prior host observation, and never recording `HostIdentity` metadata observations on `cloudrun` rows), while remote `scion runtime-broker register --instance` (alias `scion broker register --instance`) sends the pair under the existing host-SA claim rule (`evaluateHostSAClaim`: fills only while unset and returns `KeptSetting` when a value is already stored). On flat `cloudrun` rows, `gcpHostServiceAccountEmail` and `gcpHostProjectId` are omitted from broker read, list, and project-provider responses and redacted from user-facing `403` passthrough refusals (`"iam.serviceAccounts.actAs is required on the broker's host service account"`) unless the caller holds `update` on the broker; server and audit logs retain the email, and legacy brokers are unchanged.
3. **Host SA `actAs` Check & [`gcp_iam_check_mode`](/scion/reference/server-config/#gcp-iam-check-mode)**:
   - Under **`gcp_iam_check_mode: enforce`**, Policy Troubleshooter verifies before dispatch that the caller's GCP principal holds `iam.serviceAccounts.actAs` on `gcpHostServiceAccountEmail` across every path (`owner`, `admin`, and `provider_grant`), logging `authPath` on allow and post-Check-1 denial. Initial remote `scion runtime-broker register --instance` for a `cloudrun` target also requires the registering caller to hold `iam.serviceAccounts.actAs` on `runtime_target.service_account`; if `runtime_target.service_account` is changed later on a remote instance, clear the stored host-SA pair (or update it through the API) and re-run `scion runtime-broker register --instance` before continuing to serve provider-granted projects.
   - Under **`gcp_iam_check_mode: "off"`**, Check 1 (`owner`, `admin`, or `provider_grant`) and Check 2 (registered host SA) still apply, while `actAs` enforcement is disabled uniformly across `owner`, `admin`, and `provider_grant` alike and logged with `mechanism=check-disabled` alongside `authPath` (on an `auto_provide` non-Hub-host broker in `"off"` mode, any user who can create agents in a linked project passes `provider_grant` without a GCP IAM `actAs` check).

To enforce this boundary reliably, Scion implements strict **PATCH Parity** (and multi-surface parity) across its API:
- Previously, the `actAs` check only ran on agent creation (`POST /api/v1/agents`).
- Now, the exact same `evaluatePassthroughIdentity` gate governs agent updates (`PATCH /api/v1/agents/{id}`), project default configuration and resolution, translation/review, and cross-broker moves (`reincarnate --broker`), preventing callers from bypassing passthrough delegation checks after creation.

### Service Account Minting Permissions

**Minting** is the process where Scion Hub automatically provisions a brand-new GCP service account in the Hub's own project and registers it to the database on behalf of the user. Because minting creates new GCP authority and IAM bindings on the new service account, it operates under a highly secure flow:

- **Scion Authorization, Regardless of Mode**: Minting is gated by Scion authorization, not by `gcp_iam_check_mode`, so `off` does not open it up. Project-scope minting (`POST /api/v1/projects/{id}/gcp-service-accounts/mint`) requires `manage` on the project (project owners and admins). Hub-scope minting (`POST /api/v1/gcp-service-accounts/mint?scope=hub`) requires the `gcp_service_account.create` permission on the hub, with no hub-member fallback. Project-scope minting is also limited by the per-project and global mint caps, and hub-scope minting by the per-hub and global mint caps.
- **No Requester-Side GCP Check**: The Hub does not check the requester's own GCP permissions. Every GCP call in the flow is made as the Hub's service account. The minted service account gets no project roles (for example, no Vertex AI access); grant any it needs separately.
- **Hub Service Account Requirement**: The Hub mints with its own service account, which needs `roles/iam.serviceAccountAdmin` on the Hub's GCP project (detected automatically from the metadata server when running on GCP, or set with `SCION_SERVER_HUB_GCPPROJECTID`). Service Account Creator is not enough: the flow also sets IAM policy on the new service account and deletes it if a later step fails. This grant is project-wide and can't be scoped to the minted accounts' names, so grant it only in a project dedicated to the Hub. On Terraform deployments it's opt-in (`hub_sa_minting = true`, default off). For manual setups, see [step 2j of the GCP setup guide](/scion/hosted/ha/setup-gcp/#2j-hub-runner-sa--service-account-admin-optional-for-minting). Without any create permission, the mint request returns 502 with GCP's 403 embedded and a hint naming `roles/iam.serviceAccountAdmin`. With only Service Account Creator, the account is created, the IAM policy step then fails, and the request returns 502 with a generic message that doesn't name the role. Creator can't delete either, so the new account is left in the project.
- **Fail-Closed Minting Flow**: A minted service account is recorded in Scion (as `Verified`) only if every required GCP IAM grant on it succeeds: the Hub SA gets `roles/iam.serviceAccountTokenCreator` on the minted SA, and, unless the request sets `allow_self_act_as: false` (it defaults to true), the minted SA gets `roles/iam.serviceAccountUser` on itself so it can serve as a project default for agents that create sub-agents. If a grant fails, the Hub tries to delete the new service account, stores no record, and returns 502.

### Web UI Integration & Identity Cards

To make the service account lifecycle transparent and auditable for users and administrators, the Web Dashboard includes the following enhancements:
- **Tiered Role Badges**: The agents list and agent detail pages display visible role badges (`none`, `readonly`, `baseline`, or `full`) highlighting the active execution role of each running container.
- **GCP Identity Card**: The agent detail view's Configuration tab includes a **GCP Identity Card**. It shows the metadata mode (`Assign`, `Passthrough`, or `Block`). For an assigned service account, it also shows the account's display name, with its email as secondary text, plus the GCP project ID and a verification status: `Verified`, `Not verified` (hover for the reason if the last verification failed), or `Unknown` when the page cannot load the registered account record. Verification status appears only for assigned accounts; passthrough and block agents have no registered account to verify. For agents running on a Kubernetes runtime, privileged viewers (project owners, project admins, hub admins, and super-admins — callers holding `project.update` on the agent's project) also see the broker-resolved pod identity for the current run (`effectiveConfig.kubernetesIdentity` on single-agent `GET /api/v1/agents/{id}`): the Kubernetes namespace, Kubernetes ServiceAccount name, and its `iam.gke.io/gcp-service-account` Workload Identity annotation (or `Not annotated`). Non-privileged viewers, non-user principals, and list/event/SSE endpoints never receive cluster internals (omitted server-side).
- **Service Account Status Manager**: Within project settings, owners can view registered service accounts, check their live Policy Troubleshooter verification status, and manually trigger verification probes.
- **Zero-Reload Service Account Dropdown Sync**: The UI dispatches custom events (`sa-list-changed`) across components upon SA registration, verification, minting, or deletion, instantly updating default service account selection dropdowns without a full-page reload, and automatically clears the default SA selection if the selected SA is deleted.

---

## Quotas and Limits

The Scion Hub enforces resource consumption through a strict **Quota System** (Permissions Phase 2). This system operates at both the project and agent creation layers:
- **Enforcement Mechanics**: Quotas are evaluated via advisory-lock-based enforcement with fail-closed semantics to ensure hard limits are respected and reservation leaks are prevented.
- **Data Model**: The quota system uses `LimitDefinition`, `EntitlementBinding`, and `UsageReservation` schemas backed by a dedicated `QuotaStore`.
- **System Limits**: Several seeded system limit definitions provide out-of-the-box safe bounds on resource usage.
- **Quota API**: A suite of 13 quota API endpoints is available for inspecting and managing quotas. These endpoints feature strict route guard read/write permission splits and built-in protection against arbitrary system limit modification.

## Roles

To simplify management, Scion separates roles into **User Roles** (for human operators) and **Agent Roles** (for running agents).

### User Roles

These built-in roles bundle common permissions for human users:

| Role | Description |
|------|-------------|
| `super-admin` | Full platform administrator with all permissions (System Role). |
| `hub-admin` | Hub administrator with scopeable admin permissions (System Role). Does not include `agent.list` or `agent.read` hub-wide; see [Hub-wide read-only agent visibility](#hub-wide-read-only-agent-visibility). |
| `hub-member` | Standard user; read access to directory resources, can create their own projects and register Runtime Brokers (`broker.create`) (System Role). |
| `hub-viewer` | Read-only access to directory resources (System Role). |
| `global-catalog-author` | Creates and maintains global catalog skills and templates. Grants exactly the six global catalog permissions (`skill.create_global`, `skill.update_global`, `skill.delete_global`, `template.create_global`, `template.update_global`, `template.delete_global`) and nothing on project- or user-scoped records. Seeded without a binding; an operator grants it deliberately (System Role). See [Global catalog authoring](#global-catalog-authoring). |
| `project-owner` | Full project permissions, including agent lifecycle, messaging and forwarded-port access. Does not include `agent.attach` on other members' agents. |
| `project-admin` | Like `project-owner`, but without `agent.delete` or `agent.set_message_mode`. |
| `project-member` | Basic project permissions, including posting in the project's chat threads (`project.chat_post`). |
| `project-viewer` | Read-only project membership (`agent.list`, `agent.read`, `project.list`, `project.read`, `project.read_message_policies`): can read the project, its agents, its chat threads, and its message policies, and delete their own chat messages (`delete_own`), but cannot post messages, create or change threads or thread groups, edit messages, or create agents. Assignable to users, groups, and agents by project owners and project admins. At Hub startup, any non-system custom role in `project` scope named `project-viewer` is renamed by appending `-custom-` and the first eight characters of its role ID (auditing `builtin_role_name_custom_role_renamed`) before the built-in system role is seeded; it keeps its permissions and bindings and stays a custom role. |
| `project-visitor` | Message, list and read the project's agents (`agent.message`, `agent.list`, `agent.read`). Held only by federated accounts through a visitor grant, which is part of the experimental `federation.project_visitors` feature. It is not project membership: a visitor is not listed as a member and does not count as one in any membership rule. It cannot be assigned through the members editor or the role binding API. |

:::caution[Breaking change: role revision 3; port access restored in revision 5]
The `project-owner` role is at revision 12, `project-admin` at revision 10, `project-member` at revision 7 and `project-viewer` at revision 2. On upgrade, existing Hubs reconcile these roles automatically. Revision 3 removed `agent.attach` and `agent.port_access` and added `agent.lifecycle`; revision 4 added `gcp_service_account.assign`; revision 5 restores `agent.port_access`, so owners and admins can open forwarded ports on any agent in their project; revision 6 adds `artifact.read` and `artifact.create`; `project-owner` revision 7 adds `project.set_messaging_policy`; `project-owner` revision 8 and `project-admin` revision 7 add `agent.delegation.revoke`, `agent.delegation.credential.revoke`, `agent.delegation.list` and `agent.delegation.read` for agent delegation grants bounded to the project; `project-owner` revision 9 and `project-admin` revision 8 add `project.manage_visitors` (grant, change and revoke visitor access through `/api/v1/projects/{id}/visitors`); `project-owner` revision 10 adds `artifact.steward`, which makes project owners [stewards](/scion/reference/artifacts/#stewards) of the artifacts agents own in the project (`project-admin` does not get it); `project-owner` revision 11, `project-admin` revision 9 and `project-member` revision 6 add `project.chat_post` (see [Chat posting](#chat-posting)); `project-owner` revision 12 and `project-admin` revision 10 add `project.manage_message_policies` and `project.read_message_policies`, and `project-member` revision 7 and `project-viewer` revision 2 add `project.read_message_policies` (see [Experimental Features](/scion/reference/experiments/)); later revisions add `project.test_message_policies` to `project-owner`, `project-admin`, `project-member`, `hub-admin`, and `super-admin` (not `project-viewer`). (`project-member` reached revision 5 by a different path: revision 4 added `gcp_service_account.assign` and revision 5 added `artifact.read` and `artifact.create`.) Owners and admins who previously attached to other members' agents can no longer do so. User access tokens minted before the split that hold `agent:attach` keep lifecycle authority so existing automation continues to work. See [Personal Access Tokens](/scion/hosted/user/personal-access-tokens/) for the current scope list.
:::

The `hub-admin` role is at revision 16 (and `super-admin` is at revision 17). Revision 16 on `hub-admin` (and revision 17 on `super-admin`) adds `broker.manage` (see [Admin-managed Runtime Brokers (`broker.manage`)](#admin-managed-runtime-brokers-brokermanage)). Revision 15 adds `project.manage_message_policies` and `project.read_message_policies` (see [Experimental Features](/scion/reference/experiments/)). Revision 14 adds `trigger.*` and `webhook_endpoint.*`. Revision 13 adds `system_one_instance.read`, `system_one_instance.create`, `system_one_instance.delete` and `system_one_instance.execute`. Revision 12 adds `template.create_global`, `template.update_global` and `template.delete_global`, so a hub admin can create, update and delete global templates; it does not add the plain `template.*` permissions, so a hub admin still cannot write templates in a project they are not a member of. Revision 11 adds `skill.update_global` and `skill.delete_global` (see [Global catalog authoring](#global-catalog-authoring)). Revision 10 adds `agent.delegation.revoke_all`, so a hub admin can revoke every agent delegation grant of an agent in one call; project owners and admins revoke project-bounded grants one at a time. Revision 9 adds `project.chat_post`, so a hub admin keeps posting in any project's chat threads. Revision 8 adds `project.manage_visitors`, so a hub admin can list, shorten and revoke visitor grants on any project. Granting visitor access or extending a grant's window also needs every permission of the `project-visitor` role on that project, which `hub-admin` alone does not give. Revision 7 adds `agent.delegation.revoke`, `agent.delegation.credential.revoke`, `agent.delegation.list`, and `agent.delegation.read`.

### Track 2 Raw Trajectory Read Access (`project.trajectory.read`)

`project.trajectory.read` gates listing and downloading unredacted Track 2 raw agent trajectory segments (`GET /api/v1/agents/{id}/trajectory/segments` and `GET /api/v1/agents/{id}/trajectory/segments/{segmentId}/download`) and converted ATIF sessions (`GET /api/v1/agents/{id}/trajectory/runs`, `GET /api/v1/agents/{id}/trajectory/runs/{runId}/sessions` and `GET /api/v1/agents/{id}/trajectory/runs/{runId}/sessions/{sessionId}/download`, used by [`scion trajectory`](/scion/reference/cli/#scion-trajectory)) when the `tokenomics.trajectory_capture` [experiment](/scion/reference/experiments/) is enabled.

- **Built-in roles:** granted to `project-owner` (revision 19), `project-admin` (revision 17), `hub-admin` (revision 21), and `super-admin` (revision 22). Never bundled into `agent.read`, `project-member`, `project-viewer`, or `project-visitor`.
- **Mandatory read audit:** every segment download issues a short-lived signed GET URL (5 minutes) and synchronously records a `trajectory_segment_read` audit row before the URL is returned. A converted ATIF session download does the same, recording a `trajectory_atif_read` audit row.
- **Credentials:** an interactive login session, or a user access token (UAT) that carries the `project_trajectory:read` scope. Agent tokens are refused (`403`).

### Track 2 Trajectory Custody-Hold Force Delete (`project.trajectory.force_delete`)

`project.trajectory.force_delete` gates overriding a deletion custody hold (`DELETE /api/v1/agents/{id}?force=true` or `scion delete --force`) when `tokenomics.trajectory_capture` is enabled with effective `capture_policy=full` or the agent is already in `deletion_state=held`.

- **Built-in roles:** granted to `project-owner` (revision 20), `project-admin` (revision 18), `hub-admin` (revision 22), and `super-admin` (revision 23). Not granted to `project-member`, `project-viewer`, `project-visitor`, or agents.
- **Refusal without permission:** `403` with code `capture_force_delete_forbidden`; no state changes.
- **Mandatory audit & gap row:** before dispatching the delete with `captureHold=false`, the Hub synchronously records a `MutationAudit` row (`agent_trajectory_force_delete`) and a terminal `trajectory_harvests` row (`trigger=force_delete`, `outcome=forced`, `trajectory=skipped`, `usage=skipped`, copying pending counts from the latest `pre_delete` row if present).
- **Rollout skew (older Runtime Brokers):** non-forced deletes under `capture_policy=full` require the target Runtime Broker to advertise the `captureHold` capability. If a Runtime Broker lacks `captureHold`, the Hub refuses the delete with `412` (`unsupported_capability`) rather than silently dropping the hold; upgrade the Runtime Broker, or override with `force=true` (requiring `project.trajectory.force_delete`, which records the audit and `capture_gap` rows above).

### Admin-managed Runtime Brokers (`broker.manage`)

`broker.manage` is a hub-only permission that gates registering a Runtime Broker as admin-managed (`POST /api/v1/brokers` with `adminManaged: true`, CLI `--admin-managed`) and approving or revoking an existing Runtime Broker's admin-managed status (`PATCH /api/v1/runtime-brokers/{id}` with `{"adminManaged": true|false}`, CLI `scion runtime-broker update <broker> --admin-managed=true|false`).

- **Built-in roles:** granted to `hub-admin` (revision 16) and `super-admin` (revision 17). Not granted to `hub-member`, `hub-viewer`, project roles, or agents.
- **No owner self-approval:** the Runtime Broker owner relationship policy does not grant `broker.manage`, and the `adminManaged` PATCH path checks `broker.manage` only (not `broker.update`), so a Runtime Broker's owner cannot approve their own Runtime Broker without holding `broker.manage`. Granting `broker.manage` to `hub-admin` does not grant `broker.update`, `broker.delete`, or secret-rotation / re-mint super-admin powers.
- **Sign-in only:** `broker.manage` has no user access token (UAT) selector. Both managed registration and approval/revocation require an interactive sign-in or dev credential (UATs are refused; test-admin identities are also refused on approval/revocation).
- **Experiment gate:** sending `adminManaged` on registration or `PATCH` requires the `hub.admin_managed_brokers` [experiment](/scion/reference/experiments/) (`412 experiment_disabled` while off). See [Admin-Managed Runtime Brokers](/scion/reference/security/#7-admin-managed-runtime-brokers).

### Global catalog authoring

Skills and templates in the global (hub) catalog have their own write permissions, separate from the plain `skill.*` and `template.*` permissions that cover project- and user-scoped records:

| Permission | Token scope | Allows |
|------------|-------------|--------|
| `skill.create_global` | `skill:create_global` | Create a global skill (for example `scion skills publish --scope global` for a new skill), and discover skills with no project. |
| `skill.update_global` | `skill:update_global` | Change a global skill: update its metadata, publish, upload and finalize a version, deprecate a version, and write its files. Also shows the skill's draft versions. |
| `skill.delete_global` | `skill:delete_global` | Delete (archive) a global skill. |
| `template.create_global` | `template:create_global` | Create a global template, clone a Hub template into the global scope, import templates into the global catalog, and refresh (reimport) a global template from its source. |
| `template.update_global` | `template:update_global` | Change a global template: update or patch it, upload and finalize its files, and write its files. |
| `template.delete_global` | `template:delete_global` | Delete a global template. |

- **A write on a global record checks only the global permission.** Updating, publishing to or deleting a global skill or template is decided on its `*_global` permission alone. The plain `skill.update`, `skill.delete`, `template.create`, `template.update` and `template.delete` permissions no longer authorize writes on global records, whichever role holds them; they keep covering project- and user-scoped records as before.
- **Ownership grants nothing on global records.** The user who created a global skill or template has no extra rights on it. A creator who does not hold the role (or loses it) cannot edit or delete the record. A global template records its creator for audit only.
- **The global permissions never reach project or user records.** They can be granted only at hub level and apply only to the global catalog, which is why `global-catalog-author` can be a system role without giving its holders any authority over projects or other users' records.
- **Built-in roles.** `global-catalog-author` holds all six. `hub-admin` holds all six (together with the plain `skill.*` permissions, but no plain `template.*`), and `super-admin` holds every permission. `hub-member` and `hub-viewer` only read and list the catalog.
- **Custom roles.** A custom role that holds plain `skill.update`, `skill.delete` or `template.*` permissions no longer writes global records. Add the matching `*_global` permissions to such a role if its holders should keep doing so.
- **Tokens.** The `*_global` scopes can be selected only on a [hub-bound token](/scion/hosted/user/personal-access-tokens/#hub-bound-tokens), and are not part of the `skill:manage` or `template:manage` aliases. For a CI token that publishes to the global catalog, see [Hub-boundary tokens for global catalog authoring](/scion/hosted/user/personal-access-tokens/#hub-boundary-tokens-for-global-catalog-authoring).

:::caution[Global skills on the hub-wide injected list]
A skill on the Hub's injected list is injected into every agent the Hub provisions. If that skill is a **global** skill, everyone who holds `skill.update_global` (every `global-catalog-author`, as well as hub admins) can change the content that reaches every agent, for example by publishing a new version. Put a global skill on the hub-wide injected list only if you trust every holder of that permission with that reach, or pin the reference to an exact version (`skill://scion/global/<name>@1.2.0`) or content hash (`@sha256:<hash>`; see [Version specifiers](/scion/local/skills/#version-specifiers)). A published version cannot be changed, so a pinned reference keeps its content; a holder of `skill.delete_global` can still delete the skill, after which the injection no longer resolves.
:::

### Chat posting

Chat access in a project space and its threads follows explicit capability rules evaluated per caller:

- **Reading a project space and its threads** (`read`): requires `project.read` on the project (held by `project-owner`, `project-admin`, `project-member`, `project-viewer`, and custom roles with `project.read`).
- **Deleting your own message in a project thread** (`delete_own`): requires `project.read` on the project (plus `inbox:write` when authenticating with a user access token), so a read-only member (`project-viewer`, or a custom role with `project.read` and without `project.chat_post`) can still delete messages they sent earlier.
- **Posting and mutating threads or thread groups** (`post`, `create_thread`, `create_group`, `rename`, `delete`, `set_default_agent`, `add_participant`, `edit_own`, `react`): requires `project.chat_post` on the project (evaluated on the caller's user account when using a user access token, while the token itself must carry `inbox:write`). The built-in `project-owner`, `project-admin`, and `project-member` roles and the `hub-admin` and `super-admin` system roles hold `project.chat_post`; `project-viewer` does not. Specifically, `project.chat_post` is required for:
  - Posting in a project thread, scheduling a message in a project thread, uploading chat attachments to a project space, promoting an agent DM into a project thread, or sending a message to an agent into a thread by thread key.
  - Creating a project thread (`create_thread`) or a project group conversation (`create_group`).
  - Renaming a thread (`rename`), changing its default agent (`set_default_agent`), deleting a thread (`delete`), or adding a participant to a project conversation (`add_participant`).
  - Editing your own message in a project thread (`edit_own`).
  - Adding or removing an [emoji reaction](/scion/hosted/user/messaging/#emoji-reactions) in a project thread (`react`, behind the `web.chat_reactions` experiment).
- **Setting a project space's emoji** (`set_emoji`): requires `project.update` on the project (and for a user access token, `inbox:write` for the project).
- **Agents in project threads**: an agent caller is never granted thread post or mutation authority through `project.read`; agent posts and reactions in threads are governed by the agent's message mode (`project` and `hub` modes allow; `owner`, `direct`, and `tree` allow only an existing participant; `none` denies).
- **Direct messages (DMs)**: do not use `project.chat_post`.

When an action gated by `project.chat_post` is denied, the API responds with `403` and error code `chat_post_denied` (`details.resource_type` set to `project`, `details.denied_action` set to `chat_post`, `details.reason` set to `read_only` when the account lacks `project.chat_post` or `token_scope` when a user access token lacks `inbox:write`, plus `details.chat_action` naming the attempted action on thread, space, or message mutations; messages: "You can read this thread but not post in it", "You can read this thread but not change it", or "You can read this project's chat but not create threads or groups in it").

Each space entry in `/api/v1/chat/topics` and each conversation in `/api/v1/chat/conversations/` message history includes `_capabilities` with `actions` and optional `reason` (`read_only` or `token_scope`; the message history response also keeps `canPost` for `post`). Space `actions` come from `read`, `create_thread`, `create_group`, and `set_emoji`; thread `actions` come from `read`, `post`, `rename`, `delete`, `set_default_agent`, `add_participant`, `edit_own`, `react`, and `delete_own`. When write actions are withheld, `reason` is `read_only` (the account lacks `project.chat_post`, so the web UI hides thread/group creation and thread-management controls, hides **Edit message** while keeping **Delete message** on the user's own messages, and shows "You can read this thread, but you don't have permission to post in it." in place of the composer) or `token_scope` (a user access token lacks `inbox:write`, which also withholds `delete_own`, and the composer shows "You can read this thread, but the access token you're using can't post in it.").

With a user access token, `project.chat_post` is checked on the token holder's account; the token itself needs `inbox:write` to post or mutate chat. The `project:chat_post` token scope does not post; it keeps `project.chat_post` on the token so that a token with `project:manage` can grant roles that include it, such as `project-member`. Scheduled chat messages are checked again when they are sent, and fail with `no_access` if the sender can no longer post.

:::caution[Upgrade: custom roles are not backfilled]
Upgrading adds `project.chat_post` to the built-in roles above only. Custom project roles are left as they are: a custom role that holds `project.read` but not `project.chat_post` cannot post in or mutate the project's chat threads or thread groups, and scheduled messages from its holders fail with `no_access`. If a custom role should keep posting, add `project.chat_post` to it.
:::

### Hub Roles

Every user has one **hub role**: `admin`, `member` or `viewer`. It is shown in **Admin > Users** and as a badge on the user's own profile page. The hub role decides what a user can do across the whole hub. The hub grants it through the system roles above:

| Hub role | Granted through | What it allows |
|----------|-----------------|----------------|
| `admin` | A system-scope `super-admin` binding | Full administrative access to the hub. |
| `member` | Membership of the `hub-members` group, which holds the `hub-member` role (or the configured custom `default_user_role`) | Read the hub directory and catalogs (users, groups, templates, harness configs, brokers, skills, and so on), **create projects** and **register Runtime Brokers**. |
| `viewer` | A system-scope `hub-viewer` binding | The same as `member`, but **cannot create projects** or **register Runtime Brokers**. This includes cloning a project. |

- **Project roles are independent of the hub role.** A viewer can still be added to a project, and then works in it according to their project role (`project-member`, `project-admin` or `project-owner`). The hub role only controls hub-level actions, such as creating a project.
- **New users** get the hub role set by [`server.auth.default_user_role`](/scion/reference/server-config/#authentication-serverauth) (`member` unless configured otherwise). It is applied when the account is first created or activated, which includes the first sign-in of an invited or allow-listed user. Invites and allow-list entries carry no role of their own. Users listed in `admin_emails` are always admins.
- **Hub-wide catalog scope containment:** System-scope grants for catalog resources (`skill`, `template`, `harness_config`) are contained to the `global` catalog for every non-admin system-scope role — built-in `hub-member`/`hub-viewer` and custom system roles bound to users or groups alike. Only built-in `hub-admin` and `super-admin` retain cross-user and cross-project catalog visibility at system scope. Bare `skill.{create,update,delete}` and `template.{create,update,delete}` permissions on a custom system-scope role do not apply to user- or project-scoped records and do not write `global` catalog records (use `skill.*_global`/`template.*_global` for global writes and project-scoped roles for project writes). Bare `harness_config.{create,update,delete}` permissions on a custom system-scope role have no `*_global` twins: they grant create, update, and delete on the **global** harness-config catalog for the whole hub, while applying to no user- or project-scoped harness configs.
- **Custom default user roles (`hub.custom_default_user_role` experiment):** When enabled, `server.auth.default_user_role` may name an eligible custom system-scope `RoleDefinition` (`system: false`, `scope_type: system`, and containing none of the 9 bare catalog write permissions `skill.{create,update,delete}`, `template.{create,update,delete}`, or `harness_config.{create,update,delete}`; global write permissions `skill.*_global` and `template.*_global` and catalog read/list permissions `skill.{read,list}`, `template.{read,list}`, and `harness_config.{read,list}` are allowed — including roles duplicated from `hub-member` or `hub-viewer`). Updating a role currently configured as `default_user_role` or bound to `hub-members` to add a disallowed permission is rejected (`400`), and saving `default_user_role` enforces `CanDelegate`. A custom `default_user_role` is unified with the `hub-members` group binding: saving it atomically replaces the `hub-members` group's single system-scope `RoleBinding` in the same transaction, taking effect immediately for all existing and future members and surviving hub restarts. Members remain in the `hub-members` group, while viewers (`hub-viewer`) are unaffected. Direct create, replace, or delete operations on the `hub-members` group's system-scope binding through **Admin > Role Bindings** (`POST /api/v1/admin/role-bindings`, `POST /api/v1/admin/role-bindings/replace`, `DELETE /api/v1/admin/role-bindings/{id}`) are refused with `409 managed_by_default_user_role` and routed to **Admin > Access Settings**. If a configured custom role is missing, ineligible, or the experiment is turned off, the `hub-members` binding falls back to `hub-member`, a warning is logged, and **Admin > Access Settings** displays a fallback warning banner.
- **Built-in `member` vs `viewer` default applies to new users and demoted admins; custom default roles update `hub-members` for all members.** Switching `server.auth.default_user_role` between `member` and `viewer` does not change existing users' hub roles — to change an individual user's role, use **Change role** in the actions menu on **Admin > Users**, or `PATCH /api/v1/users/{id}` with `{"role": "viewer"}` (`admin`, `member` or `viewer`). Switching `server.auth.default_user_role` to or from a custom role replaces the `hub-members` group binding immediately for all current and future members. A pending invite has no role yet, so its role cannot be changed until the user has signed in.
- **Role changes take effect immediately.** The hub updates the user's group membership and role bindings when the role changes, whether an admin changes it or it changes at sign-in. No hub restart is needed.
- The UI hides controls the user's hub role does not allow. For example, a viewer does not see **Create Project**.

`server.auth.default_user_role` is not the same setting as `server.federation.trusted_issuers[].default_role`, which sets the role for users who authenticate with federated OIDC tokens.

### Hub-wide read-only agent visibility

By design, the built-in `hub-admin` role holds `project.list` and `project.read` at `system` scope, but does **not** hold `agent.list` or `agent.read`. A hub admin who is not a member of a project cannot list or view agents in that project (`GET /api/v1/agents` omits them, `GET /api/v1/agents/{id}` returns `403`, and `GET /api/v1/projects/{id}/agents` returns `404`). Only `super-admin` has hub-wide agent visibility by default.

To grant hub-wide read-only agent visibility (for example, to hub admins who need routine inventory checks across projects without `super-admin` privileges), create a custom `system`-scoped role containing `agent.list` and `agent.read`, and bind it to the users or groups who need it. Both permissions are required: `agent.list` resolves hub-wide list scope on `GET /api/v1/agents` and gates `GET /api/v1/projects/{id}/agents`, and both list endpoints filter returned rows against `agent.read`.

:::note[Who can create and bind this role]
Creating a custom role and creating a role binding both enforce `CanDelegate`: the caller must already hold every permission in the role at `system` scope. Because `hub-admin` does not hold `agent.list` or `agent.read`, a `super-admin` must create and bind this role using an interactive sign-in (web session or CLI login). User Access Tokens are refused for `system`-scoped role definitions and `system`-scoped role bindings.
:::

#### Creating and assigning the role

There is no dedicated CLI subcommand for custom roles or role bindings; use the Web Dashboard or the Hub HTTP API:

- **Web Dashboard:**
  1. As a `super-admin`, open **Admin > Roles** (`/admin/roles`) and select **Create Role**. Set the scope to `system`, enter a name (for example, `hub-agent-viewer`), and select `agent.list` and `agent.read`.
  2. Open **Admin > Role Bindings** (`/admin/role-bindings`) and select **Assign Role** (or open the new role at `/admin/roles/{id}` and select **Add Binding**). Select `hub-agent-viewer`, set scope to `system`, and bind it to a user or a group.
- **Hub HTTP API:**
  1. Create the role with `POST /api/v1/admin/roles`:

     ```json
     {
       "name": "hub-agent-viewer",
       "description": "Read-only hub-wide agent list and status view",
       "scopeType": "system",
       "permissions": ["agent.list", "agent.read"]
     }
     ```

  2. Bind the returned role `id` to a user (by UUID or email) or a group (by UUID or slug) with `POST /api/v1/admin/role-bindings` (optional `notBefore` and `expiresAt` RFC 3339 timestamps can time-bound the grant):

     ```json
     {
       "roleDefinitionId": "<role-id>",
       "principalType": "user",
       "principalId": "admin@example.com",
       "scopeType": "system",
       "scopeId": ""
     }
     ```

     Agent principals and test identities cannot hold `system`-scoped role bindings.

#### What the holder can and cannot do

Holding a `system`-scoped binding with `agent.list` and `agent.read` grants read-only visibility across all projects on the Hub:

- **Allowed:**
  - List agents across all projects (`GET /api/v1/agents` and `GET /api/v1/projects/{id}/agents`) and view individual agent status and metadata (`GET /api/v1/agents/{id}` and `GET /api/v1/projects/{projectId}/agents/{id}`).
  - Read other `agent.read`-gated views: runtime logs and Cloud Logging entries/streams (`GET /api/v1/agents/{id}/logs`, `GET /api/v1/agents/{id}/cloud-logs`, `GET /api/v1/agents/{id}/cloud-logs/stream`), workspace sync status (`GET /api/v1/agents/{id}/workspace`), exposed port listings (`GET /api/v1/agents/{id}/ports`), session metrics (`GET /api/v1/agents/{id}/metrics/summary`, `GET /api/v1/metrics/session/{id}`), Track 1 usage summaries (`GET /api/v1/agents/{id}/usage`), and agent-scoped secret metadata when `hub.agent_secrets` is enabled (`GET /api/v1/secrets?scope=agent&scopeId=<agentID>`; secret values are never returned to humans).
  - Read agent message history endpoints (`GET /api/v1/agents/{id}/messages`, `GET /api/v1/agents/{id}/message-logs`) for messages the holder themselves sent or received.
  - Use a hub-bounded [User Access Token](/scion/hosted/user/personal-access-tokens/) carrying `agent:list` and `agent:read` to call those same read endpoints.
- **Not allowed (unless granted by another role):**
  - **No terminal, exec, or screen access:** cannot attach to a PTY, run `exec`, send keystrokes (`POST /api/v1/agents/{id}/keys`), submit environment values (`POST /api/v1/agents/{id}/env`), read saved suspend screens (`GET /api/v1/agents/{id}/screen`), reset harness auth (`POST /api/v1/agents/{id}/reset-auth`), or read full agent message history. All of these require `agent.attach`.
  - **No environment variable values or credentials:** persisted agent environment variables in `GET /api/v1/agents` and `GET /api/v1/agents/{id}` are redacted unless the caller holds `agent.attach`, and secret values are never readable.
  - **No workspace file access or mutations:** cannot sync workspace files (`POST /api/v1/agents/{id}/workspace/sync-from` or `POST /api/v1/agents/{id}/workspace/sync-to`, requires `agent.update`), update agent configuration or labels (`agent.update`), start/stop/suspend/restart/restore/reincarnate agents (`agent.lifecycle`), delete agents (`agent.delete`), send messages (`agent.message`), or open/tunnel forwarded ports (`agent.port_access`).
  - **No project metadata by itself:** this role grants only agent permissions. Users who are not already `hub-admin` do not gain `project.list` or `project.read` from it.

### Tiered Agent Authorization Roles

Scion implements a dedicated, tiered authorization model for **agents**. This ensures that running agents only possess the specific permissions they need to interact with the Hub API.

Agents are assigned one of four named roles, each mapping to a fixed set of JWT scopes:

| Agent Role | Granted Scopes | Description |
| :--- | :--- | :--- |
| `none` | *None* | No access to the Hub API (runs with no authorization claims). |
| `readonly` | `project:read`<br>`agent:status:update` | Can view and query project state and report its own status, but cannot report status for other agents, refresh its token, register port forwards, or manage other agents. A readonly agent already running when its Hub was upgraded to grant `agent:status:update` gets the scope on its next start or restart, or after `scion reset-auth <agent> --reissue-scopes`. |
| `baseline` | `project:read`<br>`agent:status:update`<br>`agent:token:refresh`<br>`project:agent:notify`<br>`agent:port:forward` | Standard execution permissions. Allows the agent to report progress, refresh its token, register reverse-proxied port forwards, send notifications, and manage its own notification subscriptions. |
| `full` | *All baseline scopes* +<br>`project:agent:create`<br>`project:agent:sa_assign`<br>`project:agent:lifecycle`<br>`project:secret:read` | Complete agent control. Allows spawning child (sub) agents, assigning GCP service accounts to agents, managing their lifecycles, and reading project-scoped secrets from the secret backend. |

`baseline` and `full` agent tokens also carry ceiling-optional artifact scopes when the creating credential's delegation ceiling covers them: `project:artifact:read`, `project:artifact:write`, `project:artifact:request_review`, and — for interactive artifact apps (`hub.artifacts_apps`) — `project:artifact:app:publish` (`artifact.app.publish`) and `project:artifact:app:respond` (`artifact.app.respond`). Publishing an interactive app version with `--app` checks `hub.artifacts_apps` and both app scopes up front, returning `403 missing_scope` with the exact missing scope names when absent (see [Artifacts Reference](/scion/reference/artifacts/#scion-artifact-publish-filefolderscionattachmentid)). For OAuth MCP clients accessing interactive artifact apps (`hub.mcp_oauth` + `hub.artifacts_apps`), `mcp:artifact:read` maps to `artifact.read` (for artifact previews) and `mcp:artifact:invoke` maps to `artifact.app.invoke` (must be paired with `mcp:artifact:read` for interactive app actions, and grants no general `agent:message` or `inbox:write` rights). Viewer eligibility is checked up front on app load and action admission, refusing ineligible viewers with `403 viewer_ineligible` (see [MCP server — Scopes, consent, and token lifecycle](/scion/hosted/user/mcp-server/#scopes-consent-and-token-lifecycle)).

#### Creating `full` Agents with a User Access Token

Creating or reincarnating a `full` agent from a [user access token](/scion/hosted/user/personal-access-tokens/) requires the opt-in `project:secret_read` selector (gated by the `hub.uat_secret_read_selector` server experiment, off by default):

| Selector | Permission ID | Allowed boundary | Mint eligibility | Notes |
| :--- | :--- | :--- | :--- | :--- |
| `project:secret_read` | `project.secret_read` | Project-only (`--boundary project`; hub-bounded requests return `boundary_not_allowed`) | Flat role only: `project-owner`, `project-admin`, or a custom project role holding `project.secret_read` | Excluded from all scope aliases; requires `hub.uat_secret_read_selector` enabled on the Hub |

The complete 16-selector set required on a project-bounded UAT for the `full` agent role is:
`agent:attach`, `agent:create`, `agent:delete`, `agent:lifecycle`, `agent:set_message_mode`, `gcp_service_account:assign`, `harness_config:list`, `harness_config:read`, `project:read`, `project:secret_read`, `skill:list`, `skill:read`, `template:create`, `template:list`, `template:read`, `template:update`.

#### Creation-Time Role Ceilings
The effective role granted to an agent at creation depends on the caller:

$$\text{user dispatch} = \min(\text{requestedRole}, \text{projectMax})$$

$$\text{sub-agent dispatch} = \min(\text{requestedRole}, \text{parentRole}, \text{projectMax})$$

1. **Requested Role**: The role requested during agent dispatch (e.g., using the `--role` flag in the CLI). For user dispatches, an omitted role defaults to the project-level or Hub-level `default_agent_role`. For sub-agent dispatches, it inherits the parent agent's role.
   - **Default Role Update**: For better usability, the default fallback role has been changed from `baseline` to `full`.
   - **Configuration Options**: You can specify `default_agent_role` globally under `agent_defaults` in the Hub settings (via settings/admin UI) or customize it per-project using the admin UI dropdown or the project setting `scion.io/default-agent-role`.
2. **Project Max**: Set by the project's `max_agent_role` setting, which defaults to the global Hub configuration (`default_max_agent_role` under `agent_defaults`).
3. **Parent Role**: For sub-agent dispatches, the child cannot exceed the parent agent's stored role. Explicit over-requests are rejected with `403 Forbidden`.

The live delegation check separately requires the caller to hold agent-creation authority in the target project.

#### Fallback and Fail-Closed Security
To guard against unauthorized escalations, the role fallback chain and parent lookup enforce fail-closed behavior:
- **Parent Agent Lookup Failure**: If parent agent lookup fails (e.g., due to transient database issues or invalid parent ID) when spawning a sub-agent, the sub-agent role ceiling defaults to `baseline` instead of failing open.
- **Corrupted Stored Roles**: If a parent agent's stored role is corrupted or invalid, it is treated as `baseline` for sub-agent creations to ensure robust security.

#### Sub-Agent No-Escalation Enforcement
To prevent security bypasses via sub-agent creation, Scion enforces strict no-escalation rules:
- When a parent agent spawns a child (sub-agent), the parent agent acts as the requester.
- A parent agent **cannot** grant a child agent a higher role than its own.
- Any attempt by an agent to spawn a child with elevated permissions will result in a loud, immediate `403 Forbidden` API rejection.

#### Token Refresh & Scope Re-derivation
To ensure security policies stay up-to-date and to support legacy agents created prior to the tiered role rollout, the Hub re-derives permissions from the agent's stored role during token refresh (`RefreshAgentToken`), rather than copying old JWT scopes verbatim.
- **Legacy Agent Compatibility**: Legacy agents that do not have a stored role default to the `full` role. This prevents production regressions where standing agents lose modern required scopes (such as `project:read`, `project:agent:lifecycle`, or secret access) after a token refresh.

#### Raw Template Scopes Removed
With the introduction of tiered agent roles, the raw template field `hubAccess.scopes` no longer has any effect: the Hub does not read it from templates or record it on agents, and the CLI warns when a local template file still sets it. Agent permissions are configured via the named roles.

## Implementation Status

The permissions system features:
- **Identity Resolution**: Core identity and domain-based authorization.
- **Capability Gating**: UI and API enforcement via `_capabilities`.
- **Policy Enforcement**: Strict authorization for agent creation, interaction, and deletion based on project membership and ownership.
- **Agent Identity & Ancestry**: Strict scoping of agent names, ancestry chains, and transitive access control.
- **Group & Policy Management**: Full support for group and policy schemas in the database, manageable via the Web Dashboard.

## Agent Ancestry & Transitive Access

Scion enforces a robust security model for agent-to-agent interactions (progeny) through **Ancestry Chains** and **Transitive Access Control**.

When an agent creates a child agent (for example, to delegate a sub-task), the system records an ancestry chain (`root` → `parent` → `child`). This chain is used to enforce strict identity scoping and transitive access permissions.

- **Transitive Access**: Any principal (human user or agent) that exists in an agent's creation chain automatically gains access to manage that agent. If a user owns the root agent, they inherently have access to all of its descendants.
- **Strict Scoping**: Agent identities are strictly scoped by their project using a specific naming convention (e.g., `project--agent`). This prevents name collisions across different workspaces and ensures that progeny agents cannot impersonate or interfere with agents in other projects.
- **Granular Secret Access**: Progeny agents inherit granular secret access controls from their parents, ensuring they only have the credentials necessary to perform their specific tasks.

## Managing Access and Infrastructure

The Scion Web Dashboard includes a centralized **Admin Management Suite** (accessible to users with appropriate administrative capabilities) that provides dedicated views for access control and infrastructure management:

- **Server Configuration & Access Settings Editors**: Full-featured settings editors at `/admin/server-config` and `/admin/access-settings`. These allow administrators to view and modify global settings through the Web UI with support for tabbed navigation, sensitive field masking, and hot-reloading of key settings like log levels, telemetry defaults, and admin emails.
- **Users List**: View all authenticated users, search for specific accounts, track "Last Seen" timestamps, and manage their system-wide roles (e.g., granting `hub-admin` access). Administrators can also **revoke all active sessions** for a user, forcing immediate re-authentication across all devices (see [Session Revocation](#per-user-session-revocation) below).
- **Groups Management**: Full-featured admin UI/UX for creating and managing custom membership groups. Administrators can easily define hierarchical collections of users and manage their membership using a human-friendly editor with user search autocomplete. Group creation is strictly authorized, and the `project:` prefix is a reserved slug. To prevent slug collisions, colliding group identifiers require a system marker combined with the `ProjectID`. Membership lookups rely on canonical identity resolution. This enables policy-based authorization where permissions can be granted to an entire team at once, while strictly enforcing group ownership and authorization rules.
- **Access Boundaries**: Full-featured administrative suite for defining and managing monotonic permission ceilings (AccessConstraints) via the Hub Admin UI. Gated behind the `hub.access_constraints` experiment (off by default; see [Experiments](/scion/reference/experiments/#server-experiments-with-notes)). While off, the management routes (`404`) and UI surfaces are unavailable, while any stored constraints remain unconditionally enforced and offline `scion server recover-authz` remains available.
  - **Inventory Page**: Provides a centralized view of all active and disabled access boundaries configured on the Hub.
  - **Guided Authoring Workflow**: A step-by-step UI workflow for creating and editing boundaries, including targeting individual principals, group closures, or all principals, and specifying allowed maximum permissions.
  - **Preview Engine**: An interactive evaluation sandbox enabling administrators to simulate, dry-run, and verify the impact of an access boundary on a principal's effective permissions prior to committing. Backed by the **Provenance/Explain API**, it details exactly which positive permissions are restricted and why.
  - **Transactional Governance**: Access boundary changes are transaction-bound, so a failed change leaves no partial write.
  - **Audit History**: Each boundary's detail page shows an audit timeline backed by `GET /api/v1/admin/access-constraints/{id}/audit` (newest first, cursor-paged). Creating or updating a boundary writes its history entry in the same transaction as the change, so no create or update commits without its entry. The history is readable while the boundary exists; the Hub keeps the most recent 1,000 entries per boundary, so the oldest entries, including the creation entry, are pruned beyond that. Deleting a boundary deletes its history: the delete emits only a best-effort structured log event and has no persisted audit record.
- **Role & Binding Management**: Full CRUD interfaces for Role Definitions and Role Bindings. Administrators can define custom roles, map permissions, and bind them to users, groups, or agents at the Hub or Project scope, while the system enforces `CanDelegate` checks to prevent privilege escalation. Project owners can also assign and remove existing custom project roles for users and groups on their own project from the project's Members editor, alongside the member's built-in role (owner, admin or member); each save is applied atomically and audited, and the same `CanDelegate` ceiling applies, so an owner can only grant permissions they hold themselves. Project admins see custom roles read-only. Custom roles can't be granted to agents from the Members editor; hub administrators can still bind them through the admin Role Bindings page. In the Members editor's add dialog, a role you can't assign is shown disabled with the reason. The **Source** column appears only when some access in the view comes from somewhere other than a direct binding, such as a group. On a project's members group, the group owner can't be changed.
- **Quota Management**: Dedicated admin view to manage the Quota System. Administrators can view, create, and update `LimitDefinition` thresholds and monitor `EntitlementBinding` status across projects.
- **Admin Security & Navigation**: The dashboard uses a **Per-Resource Permission-Gated Admin UI** to render and restrict access to the Admin Suite. Instead of a binary `role===admin` check:
  - Nav and route guards use granular, per-item permission checks.
  - The admin status API endpoint returns a per-resource permissions array that determines what elements are active and visible in the Admin UI.
  - Settings page tabs are gated by the caller's actual resource-level permissions. For example, a role with template-only permissions (like `template.*`) sees only the Templates tab, while other administrative tabs are hidden.
- **Broker Visibility**: Comprehensive broker detail pages provide a grouped view of all active agents by their respective projects, helping administrators understand resource distribution.
- **Maintenance Mode**: Administrators can toggle maintenance mode for the Hub and Web servers directly from the UI to facilitate safe infrastructure updates.

By leveraging these administrative views, Platform Ops can efficiently map their organization's structure directly into Scion's Principal and Policy hierarchy.
## Per-User Session Revocation

Administrators can force any user to re-authenticate by revoking all of their active sessions. This is useful when a user's credentials may be compromised, when an account needs to be immediately locked out, or after a security incident.

### How It Works

Each user record carries a `session_generation` counter. When an admin revokes a user's sessions, the counter is incremented:
- **Cookie-based web sessions**: on every subsequent web request, the Hub middleware compares the counter stored in the user's session cookie against the database value; if they differ, the session is invalidated immediately and the user is redirected to re-authenticate.
- **Hub-issued user JWTs (`access`, `refresh`, and `cli` tokens)**: carry the `sg` claim and are checked against the user's stored `session_generation` on token validation and refresh. Any token whose `sg` is absent or does not equal the user's current `session_generation` is rejected with `401` (`session_revoked` or `session_generation_ahead`).
- **Conduit sessions and user streams**: when a Conduit session or stream is authenticated with a Hub user token, the Hub records the token's `session_generation` and re-checks it on the session handshake and on the 15-second periodic stream re-check, closing the session or stream (`4401` on attach streams) as soon as the user's `session_generation` changes.

### Usage

- **Web Dashboard**: On the Admin Users page, open the actions menu for a user and select **Revoke Sessions**. A confirmation dialog appears; on confirmation the revocation takes effect immediately.
- **API**: `POST /api/v1/users/:id/revoke-sessions` (requires admin privileges).

User Access Tokens (`scion_pat_`), agent tokens, dev tokens, and trusted-proxy sessions are unaffected and are managed through their own revocation mechanisms.

## View as Member

When the `hub.view_as_member` [experiment](/scion/reference/experiments/) is enabled, a Hub administrator (a human, active, non-test, non-federated user holding `super-admin`, `hub-admin`, or unscoped local platform admin authority) can temporarily drop Hub-level admin grants for a single browser session to preview what an ordinary member sees.

:::note[Preview and safety rail, not a security boundary]
**View as member** is a server-enforced preview and a safety rail against accidental administrative actions. It is **not** a security boundary: the administrator can exit at any time and keeps full authority in other browser sessions, the CLI, and User Access Tokens.
:::

### Entering and Exiting

- **Where to toggle:** Open the **Profile** area and use the **View as member** switch in the left-hand Profile navigation sidebar. The toggle appears only in the Profile sidebar (never in the top header or user menu) and is visible only to Hub administrators while `hub.view_as_member` is enabled, or whenever the session is already in the mode.
- **Persistent banner:** While active, a non-closable banner (**Viewing as member — hub admin access is off in this browser session.**) with an **Exit** button appears across all authenticated web shells (Console, Chat, Profile, and Terminals).
- **Transitions and open tabs:** Toggling calls `POST /auth/view-as-member` (`{"enabled": true|false}`), updates the signed `scion_sess` cookie and web JWT pair, and reloads the page (navigating to `/` when entering from an admin route). Open SSE streams for the user receive a `session_mode` reconnect event so other tabs drop `admin.*` subscriptions and reload.
- **How the mode ends:** Click **Exit** in the banner or switch **View as member** off in the Profile sidebar. The mode also ends implicitly on sign-out, on a new sign-in, when sessions are revoked (`session_generation` bump), or when the session cookie expires.
- **Exiting is always allowed:** Turning `hub.view_as_member` off (or demoting the user) while a session is in the mode keeps the session clamped and keeps the banner and **Exit** button available until the user exits. While the experiment is off, entering the mode answers `404`.

### What Changes and What Does Not

- **Hub-level admin grants dropped:** For every Web UI, Hub API (via the cookie-to-bearer bridge), and SSE request in that browser session, the Hub drops all system-scoped role bindings other than `hub-member` and `hub-viewer` (removing `super-admin`, `hub-admin`, `global-catalog-author`, and custom system roles) and reports an effective role of `member` (or `viewer` if the stored role is `viewer`). Admin routes return `403` (or match real `hub-member` reads where `hub-member` holds the route's guard permission), `GET /api/v1/auth/admin-status` returns `isAdmin: false`, `isSuperAdmin: false`, and `viewAsMember: true`, and list endpoints show only the user's own projects.
- **Project memberships kept:** Project-scoped role bindings are untouched, so the administrator keeps their own project memberships and project roles.
- **Admins without a `hub-member` binding:** If `super-admin` was dropped and no `hub-member` or `hub-viewer` system binding remains, the Hub synthesizes an in-memory `hub-member` system binding for the session so the view matches an ordinary member without exceeding real authority. A `hub-admin`-only holder who is not in `hub-members` receives no synthesized binding and sees their real non-admin authority.
- **Maintenance-mode exception:** Maintenance-mode admission evaluates the user's real (stored) admin status, so an administrator viewing as a member stays admitted during maintenance and can always reach **Exit**. All other authorization in the request still runs at member level.
- **Unaffected credentials and sessions:** CLI tokens (`ClientTypeCLI`), existing [User Access Tokens (UATs)](/scion/hosted/user/personal-access-tokens/), dev tokens, external bearer tokens, agent credentials, and other browser sessions of the same user are unaffected. Web JWTs carrying the `vam` claim are rejected with `401` if presented on a non-web token type. Agents created while in the mode have their creation-time scopes minted from the clamped session context and carry no durable "view as member" marker afterwards.

### Auditing

- **Transitions:** Entering and exiting write synchronous mutation audit records (`session.view_as_member.enter` and `session.view_as_member.exit`, with exit `reason` `"user"` or `"sign_out"`) and structured `audit.view_as_member` log events.
- **Actions while active:** Requests executed in the mode are tagged with `session_mode=view_as_member` across mutation audit records (`mutation_audit.session_mode`, filterable by `SessionMode`), authorization decision audit records, the v1 audit envelope's `credential.session_mode` field, and Hub request logs.

### Known Limitations

- **Implicit endings emit no exit audit record:** Because `scion_sess` is a stateless signed cookie, session cookie expiry and `session_generation` revocations end the mode without writing a `session.view_as_member.exit` record.
- **Hub downgrade:** An older Hub binary that does not recognize the `vam` JWT claim ignores it, so an active view-as-member session regains its real admin authority after a downgrade.
- **User Access Tokens created in the mode:** A [User Access Token (UAT)](/scion/hosted/user/personal-access-tokens/) created in the Web UI while viewing as a member has its frozen permission ceiling computed from the clamped session context, so it remains frozen at member permissions for its lifetime (the token creation dialog displays a notice while the mode is active).

## Break-Glass Admin Recovery

If all admin users have been removed or an organization has lost administrative access to the Hub, the `scion admin promote` CLI command provides an emergency recovery path. This command connects directly to the database — bypassing the running Hub server — and promotes an existing user to the admin role.

```bash
scion admin promote --email user@example.com
```

The target user must already exist in the database. See the [CLI Reference](/scion/reference/cli/#scion-admin-promote) for the full command syntax and flags.

:::caution[Break-glass only]
This command modifies the database directly. Use it only when normal admin access through the Hub API or Web Dashboard is unavailable.
:::

### AdminEmails and UI-Promoted Admins

Users listed in the `admin_emails` server setting are always admins: they are promoted to admin when they sign in and at hub startup. When the list is non-empty, removing an email from it demotes that admin to the hub's [default role for new users](#hub-roles) (`server.auth.default_user_role`) at the next hub restart or their next sign-in, whichever comes first. Their permissions change at once (when `default_user_role` is a custom system role under `hub.custom_default_user_role`, `super-admin` is removed and the user keeps `hub-members` membership, inheriting the custom role bound to `hub-members`). At restart, startup reconciliation runs after operational settings are loaded, so both `admin_emails` and `default_user_role` use the effective settings from the database (`hub_settings`, managed or seeded from `settings.yaml` / `SCION_SEED_*`) — matching login-time behavior.

There are two exceptions:

- **UI-promoted admins keep admin.** A user promoted to admin through the Web Dashboard (the Users list) or the users API holds admin because of that explicit action, not because of `admin_emails`. Removing their email from `admin_emails` does not demote them. To remove their admin role, change it on **Admin > Users**.
- **The startup safety check must have passed.** When the hub starts, it checks that the effective `admin_emails` (from operational settings in the database, managed or seeded from `settings.yaml` / `SCION_SEED_*`) matches at least one existing user, or that at least one protected (`admin-api`) admin exists (promoted via the Admin UI/API or `scion admin promote`). If not, the hub refuses all demotions, both at startup and at sign-in, until the configuration is fixed **and the hub is restarted**. This stops a configuration mistake from removing every administrator.
