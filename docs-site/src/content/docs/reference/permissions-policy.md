---
title: Permissions & Access Constraints Reference
description: Technical reference for the Scion role-binding and access constraint authorization architecture.
---

## Overview

Scion employs a rigorous, positive-authority authorization architecture with monotonic restrictions to secure interactions between agents, users, and the Hub. 

The legacy YAML/JSON `Policy` and `PolicyBinding` resource paths have been fully removed. Instead, authorization is governed by two complementary constructs:
1. **Positive Authority (RoleBindings)**: Additive grants that map a principal (user, group, or agent) to a `RoleDefinition` within a specific scope.
2. **Monotonic Restrictions (AccessConstraints)**: Absolute maximum-permissions boundaries that can only reduce (never widen) the authority granted by positive RoleBindings.

This architecture ensures a deterministic, fail-closed evaluation model, and includes robust safety features such as delegation protection and an offline maintenance recovery path.

---

## Agent Identity

When an agent is provisioned by the Scion Hub, it is issued a cryptographically signed identity token (JWT). This token serves as the agent's passport for all interactions with the Hub API.

### Token Structure

The agent identity token contains standard JWT claims alongside Scion-specific metadata.

```json
{
  "iss": "https://hub.scion.dev",
  "sub": "agent:550e8400-e29b-41d4-a716-446655440000",
  "aud": "scion-hub",
  "iat": 1615985870,
  "exp": 1616072270,
  "scion_claims": {
    "project_id": "project:12345",
    "creator_user_id": "user:jane.doe@example.com",
    "template_id": "template:security-auditor:v2",
    "broker_id": "broker:aws-us-east-1",
    "mode": "hosted"
  }
}
```

### Provenance Claims

Crucially, the identity token includes **provenance claims** that attest to the agent's origin. These claims are signed by the Hub and cannot be forged by the agent or the user.

| Claim | Description | Usage in Evaluation |
| :--- | :--- | :--- |
| `creator_user_id` | The ID of the user who requested the agent's creation. | Restricts agent access to resources owned by the creator. |
| `template_id` | The ID and version of the template used. | Restricts capabilities (e.g. baseline vs. full) based on template roles. |
| `project_id` | The project workspace the agent belongs to. | Restricts agent operations to its specific project scope. |
| `broker_id` | The identity of the Runtime Broker executing the agent. | Validates that execution occurs in a trusted environment. |

---

## RoleBindings (Positive Authority)

Access to any resource or operation in Scion must be explicitly authorized by a **RoleBinding**. RoleBindings are strictly positive-only grants; there are no explicit "deny" bindings.

A `RoleBinding` contains the following fields:

* **Role Definition ID**: The UUID of the `RoleDefinition` being granted. Role definitions contain specific permission IDs (e.g., `agent.create`, `project.read`). The built-in project membership roles are `project-owner`, `project-admin`, `project-member`, and `project-viewer` (`agent.list`, `agent.read`, `project.list`, `project.read`). At startup, any non-system custom role in `project` scope named `project-viewer` is renamed by appending `-custom-` and the first eight characters of its role ID, recording a `builtin_role_name_custom_role_renamed` mutation audit event. See [User Roles](/scion/hosted/ha/permissions/#user-roles) and [Chat posting](/scion/hosted/ha/permissions/#chat-posting).
* **Principal Type**: The category of principal (`user`, `agent`, or `group`).
* **Principal ID**: The identifier of the specific principal.
* **Scope Type**: The scope bounds, either `system` (global permissions) or `project` (project-restricted permissions).
* **Scope ID**: Empty for `system` scope, or the specific project ID for `project` scope.
* **Activation Window (`not_before` / `expires_at`)**: Optional time bounds during which the binding is active. Outside its window a binding grants nothing, and membership checks (for example who counts as a project member for access and messaging) count only bindings inside their window. The project members list still shows bindings outside their window, so they can be managed. For a user principal, a binding (direct or via group membership) also grants authority only while the user's account is `active`; bindings held by an `invited` user take effect when the user signs in and the account becomes `active`, and bindings held by an `invited`, `suspended`, or removed user grant nothing.

### Agent Synthetic RoleBindings
At runtime, agents do not require static RoleBindings to be manually created. Instead, the authorization engine dynamically extracts the agent's JWT claims and scopes and constructs **synthetic project-scoped role bindings** so that agent actions can be evaluated through the unified authorization pipeline.

---

## AccessConstraints (Monotonic Restrictions)

:::note[Experimental Feature]
The Access Constraints management API (`/api/v1/admin/access-constraints*` and `/api/v1/admin/access-constraint-previews*`) and Web UI are gated behind the `hub.access_constraints` experiment (off by default; enable in **Admin → Operations Settings → Experiments** or with `scion hub experiments enable hub.access_constraints`). While the experiment is off, management routes return `404` and the Web UI hides Access Constraints surfaces, but **any constraints already stored in the database remain unconditionally enforced** (turning the flag off never widens access) and the Hub logs a startup warning if stored constraints exist. Offline recovery (`scion server recover-authz`) remains available regardless of the experiment state. See [Experiments](/scion/reference/experiments/#server-experiments-with-notes).
:::

An **AccessConstraint** is the underlying database and API representation of a user-facing **Access Boundary**. It acts as a monotonic restriction defining a **maximum-permissions boundary** (permission ceiling). It can only reduce (never widen) the authority granted by positive RoleBindings.

An `AccessConstraint` contains the following fields:

* **Name**: A unique name per scope.
* **Subject Kind**: Specifies who is constrained:
  - `principal`: A single user, agent, or group. Requires setting `subject_principal_type` and `subject_principal_id`.
  - `group_closure`: A group and all its nested subgroups. Requires setting `subject_group_id`.
  - `all_principals`: Constrains every principal across the targeted scope.
* **Scope Type / Scope ID**: Can be `system` (system-wide boundary) or `project` (restricting actions within a single project).
* **Maximum Permissions**: A JSON array of permission IDs that targeted principals are allowed to hold. If a permission is not listed in this array, targeted principals **cannot** exercise it, regardless of their positive RoleBindings.
* **Time Bounds (`not_before` / `expires_at`)**: Optional time window during which the constraint is active.
* **Disabled**: A boolean flag (`true`/`false`) used to deactivate the constraint. This is primarily used for **offline recovery** in lockout scenarios.

### Security Gates & Backend Subsystems

The AccessConstraint system relies on several backend subsystems to ensure secure, correct, and high-performance operations:

* **Canonical Evaluator**: Built into the core AK1 Kernel, the evaluator computes the intersection of active role permissions and monotonic ceilings at wire-speed on every request.
* **Typed Constraint Model**: A strictly typed and schema-validated structural model. It validates all inputs before persistence, ensuring permission lists only refer to valid, registered permission IDs.
* **Preview Engine & Provenance/Explain API**: An interactive dry-run service (`POST /api/v1/admin/access-constraint-previews`) that evaluates the effective permissions of a targeted principal. It provides high-fidelity **provenance/explain data** showcasing exactly which positive permissions are restricted by active boundaries, which rules caused the ceiling to apply, and what the final resolved permissions set is.
* **Transactional Governance & Audit History**: To prevent partial policy writes or split-brain configurations, all updates are fully transaction-bound. Creating or updating a boundary writes its history entry in the same transaction as the change; the history is readable at `GET /api/v1/admin/access-constraints/{id}/audit` while the boundary exists, and the newest 1,000 entries are kept. Deleting a boundary deletes its history: the delete emits only a best-effort structured log event and has no persisted audit record.
* **HTTP API and Error Contract**: Standardized REST endpoints govern AccessConstraints. The API features a strict error contract, validating payloads and returning detailed error diagnostics—such as `422 Unprocessable Entity` with a validation error matrix for invalid scopes or permissions, or `403 Forbidden` for delegation and access-denial scenarios.

---

## Authorization Evaluation Logic (AK1 Kernel)

Whenever an API request is made, the Hub's `Decide` endpoint processes the authorization request using the **AK1 Kernel** to resolve the effective permissions:

```
[Principal Identity] ─► [Active RoleBindings] ─► [Positive Permission Set]
                                                          │
                                                (Calculate Intersection) ◄─── [AccessConstraints (Ceilings)]
                                                          │
                                                          ▼
                                              [Effective Permissions]
```

1. **Authentication**: The caller is authenticated, establishing their principal type, principal ID, group memberships, and credentials (such as token type/scope).
2. **Retrieve Positive Grants**: The engine retrieves all active, time-valid RoleBindings that apply to the principal directly, or to any groups they belong to (for a user principal, only when the user's account is `active`; a federated user with no account record is decided by its bindings alone).
3. **Union Allowed Permissions**: The union of all permission IDs granted by these bindings forms the positive "allowed permissions" set.
4. **Load Applicable AccessConstraints**: The engine queries all active, non-disabled AccessConstraints that match the principal (by principal ID, group closure, or `all_principals`) within the targeted scope.
5. **Intersect Permissions**: The effective permission set is calculated as the intersection of the positive set and the maximum permitted ceilings.
6. **Verdict**: If the requested permission is present in the final intersection set, access is **Allowed**. If it is missing from the positive set, or excluded by an active AccessConstraint, access is **Denied** (fail-closed).

---

## Adding Permissions (Developer Conventions)

Permission IDs are defined in one registry, `pkg/hub/permissions/registry.go`. Follow these rules when you add a row or change an agent scope bundle:

* **Every row is enforced or reserved.** A row must either record where code checks it (`Enforcement` for a route or handler check, `NonRouteUse` for any other consumer) or set `Reserved` to the reason nothing checks it yet. It cannot do both. To wire up a reserved permission:
  1. Audit existing custom role definitions for the permission. The hub rejects reserved permissions when a custom role is created, updated, copied or imported, but roles created before the permission was reserved may still carry it. Once you un-reserve the row, those roles grant it.
  2. Decide whether agent chains with no recorded delegation ceiling may hold it. While a row is reserved, such chains are denied it. If they must stay denied after you un-reserve it, cover it with a ceiling-optional agent scope or add it to `legacyChainExcludedPermissions` explicitly.
  3. Add the check, clear `Reserved`, and record the check in `Enforcement`.

  Once `Reserved` is cleared, the permission goes back to super-admin automatically, because super-admin's role is built from every registry row that isn't reserved. Adding it to any other role, agent scope bundle or token scope list is a separate, deliberate change.
* **Nothing grants a reserved permission.** Don't put a reserved permission in any role, agent scope bundle or token scope list. The hub leaves reserved permissions out of manage aliases and out of the scopes it offers when you create a token. The token scope for a reserved permission is still accepted, so existing tokens that carry it keep working. `TestPermissionRegistryRowsEnforcedOrReserved` fails a row that is neither enforced nor reserved, and fails any role, agent scope bundle, manage alias or token scope picker that carries a reserved permission.
* **Point `Enforcement` at the real check.** If several permissions go through one shared function (for example, the artifact service's `Authorize`), that function alone doesn't show that a given permission is checked. Also name the call site that passes the permission. For artifact rows, `TestArtifactPermissionsConsumedUnlessReserved` requires each non-reserved row to be used in `pkg/artifacts` or `pkg/hub` (through its `pkg/artifacts` constant or its ID as a string), and each reserved row to be unused.
* **Every scope added to an existing agent role bundle is ceiling-optional.** If you add a new agent scope to an existing role bundle (`ScopesForRole` in `pkg/hub/agentrole.go`), list it in `ceilingOptionalRoleScopes` (`pkg/hub/authz_effect_ceiling.go`). There is no exception for permissions already held by user principals: running agents authenticate with JWTs minted before the deploy (which lack the new scope until refresh and would fail `canAgentDelegateToAgent` with `403`), and agent-created children carry frozen bounded ceilings (`EffectCeilingBounded`) that omit the new permission permanently until a Hub super-admin runs `scion reset-auth <agent> --reissue-scopes` top-down (see [Reset Auth and Scope Re-issue](/scion/reference/reset-auth/#scope-re-issue)). A ceiling-optional scope never decides whether a role fits a ceiling (`roleFitsCeiling`) or may be delegated (`canAgentDelegateToAgent`), and is dropped at mint time (`ceilingAllowsScope`) when the source ceiling does not allow its permissions. Non-demoted dropped scopes emit a `droppedScopesWarning` on create and start, while scopes listed in `debugOnlyDroppedScopes` (`pkg/hub/agent_token_mint.go`) are logged at Hub debug instead of emitting create/start warnings; all withheld ceiling-optional scopes are surfaced via the single-agent API (`withheldScopes`), `scion whoami --full`, and the web agent detail page. Endpoints gated on an optional scope should fail gracefully (for example `403` with code `missing_scope`) when an older chain's token lacks it. `TestScopesForRole_NonOptionalScopesAreFrozen` fails when a non-optional scope is added to a role bundle, and `TestCeilingOptionalRoleScopesAreReviewed` prompts security review of additions to `ceilingOptionalRoleScopes`.

### Last constraint admin protection

The Hub refuses to suspend or delete a user when that would leave a scope with no active user holding `access_constraint.admin`, now or once scheduled constraints activate. The refusal is `409` with code `constraint_admin_lockout`; grant the permission to another user first. Only active users count as constraint admins, so a suspended user never keeps a scope administrable. The same check refuses deleting or downgrading a role binding, and removing a project member or changing their role, when that would leave the scope with no active constraint admin (`409` `constraint_admin_lockout`).

---

## Offline Authorization Recovery

If an administrator misconfigures an AccessConstraint (e.g., applying an overly restrictive `all_principals` constraint at `system` scope), all administrators may become locked out of the Hub API.

To resolve this without performing risky database edits, Scion provides an **Offline Authorization Recovery** command.

### The `recover-authz` Utility

The `scion server recover-authz` command allows a platform operator to bypass the active HTTP server and de-escalate access constraints directly via the storage adapter.

#### Security Safeguards
* **Direct Database Connection**: The command bypasses the active HTTP authorization checks by communicating directly with the database.
* **Exclusive Maintenance Lock**: It acquires an exclusive lock and will fail to execute if an active Scion Hub server or another recovery process is running.
* **Nuclear Warning**: Disabling all constraints requires passing a specific confirmation phrase.
* **Audit Trail**: After disabling each constraint, the command makes a best-effort write of an `offline_recovery.disable_constraint` record to the `mutation_audits` database table (subject to [`server.hub.audit_retention_days`](/scion/reference/server-config/#hub-settings-serverhub), not the per-boundary `access_constraint_history` timeline). The audit write runs outside the disable operation; if it fails, the command prints a warning and still succeeds with the constraint disabled.
* **Grants Prevention**: The command **never** creates users, roles, or RoleBindings. It only removes restrictive boundaries so that pre-existing positive grants can function.

#### Usage Examples

**Deactivate a specific constraint by ID:**
```bash
scion server recover-authz --disable-constraint "36f9036a-2ea2-4a0b-936d-978118b518bc"
```

**Deactivate all access constraints (the nuclear recovery option):**
```bash
scion server recover-authz --disable-all-constraints \
  --confirm "I understand this disables all access constraints"
```

**Specify database URL and operator manually:**
```bash
scion server recover-authz --disable-constraint "36f9036a-2ea2-4a0b-936d-978118b518bc" \
  --db "postgres://localhost:5432/scion" \
  --operator "admin-recovery@example.com"
```
