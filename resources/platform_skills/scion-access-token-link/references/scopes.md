# Scion Access Token Scope Reference

Use this curated reference when recommending least-privilege scopes for
`/profile/tokens?...` links. Agents cannot query `GET /api/v1/auth/scopes`
directly, and the Hub still checks the creating human's live eligibility when
the link is opened and on submission.

Always prefer the narrowest individual scopes that cover the user's workflow.

## Manage Aliases (Use Only When Full Management Is Needed)

| Alias | Expands To | Notes |
|---|---|---|
| `agent:manage` | `agent:create`, `agent:delete`, `agent:lifecycle`, `agent:list`, `agent:message`, `agent:read` | Excludes `agent:update`, `agent:attach`, `agent:port_access`, `agent:stop_all`, `agent:set_message_mode`. |
| `skill:manage` | `skill:create`, `skill:delete`, `skill:list`, `skill:read`, `skill:register`, `skill:update` | Excludes global catalog scopes (`skill:create_global`, `skill:update_global`, `skill:delete_global`). |
| `template:manage` | `template:create`, `template:delete`, `template:list`, `template:read`, `template:update` | Excludes global catalog scopes (`template:create_global`, `template:update_global`, `template:delete_global`). |
| `harness_config:manage` | `harness_config:create`, `harness_config:delete`, `harness_config:list`, `harness_config:read`, `harness_config:update` | Full harness config lifecycle. |
| `group:manage` | `group:addMember`, `group:create`, `group:delete`, `group:list`, `group:read`, `group:removeMember`, `group:update` | Full group and membership management. |

## Common Project & Hub Scopes (Prefer Narrow Individual Scopes)

### Agents
- `agent:list` — List agents in the project.
- `agent:read` — Read agent status and metadata.
- `agent:create` — Create agents.
- `agent:lifecycle` — Start, stop, suspend, restart, restore, reincarnate, snapshot-tag, and revert agents.
- `agent:message` — Send messages to agents.
- `agent:update` — Update agent metadata, configuration, status, and workspace sync.
- `agent:delete` — Delete agents.
- `agent:stop_all` — Stop all agents in the project.
- `agent:set_message_mode` — Change agent message mode.
- `agent:port_access` — Access agent forwarded ports (checked per agent).
- `agent:attach` — Attach to agent sessions (checked per agent; only suggest if explicitly requested).

### Projects
- `project:read` — Read project metadata.
- `project:list` — List projects.
- `project:update` — Update project settings.
- `project:create` — Create or register projects (hub boundary).
- `project:clone` — Clone projects.
- `project:export` — Export project template bundles.
- `project:import` — Import project template bundles.
- `project:manage` — Project administration (membership operations; does not include `project:read` or `project:list`).

### Artifacts
- `artifact:read` — Read artifacts.
- `artifact:create` — Publish artifacts.
- `artifact:request_review` — Request reviews on artifacts.
- `artifact:steward` — Share and delete agent-owned artifacts within the project.
- `artifact:manage` — Manage artifact grants and share links.

### Skills, Templates & Harness Configs
- `skill:list`, `skill:read`, `skill:create`, `skill:update`, `skill:delete`, `skill:register`
- `template:list`, `template:read`, `template:create`, `template:update`, `template:delete`
- `harness_config:list`, `harness_config:read`, `harness_config:create`, `harness_config:update`, `harness_config:delete`

### Triggers, Webhooks & Schedules
- `trigger:list`, `trigger:read`, `trigger:create`, `trigger:update`, `trigger:delete`
- `webhook_endpoint:list`, `webhook_endpoint:read`, `webhook_endpoint:create`, `webhook_endpoint:update`, `webhook_endpoint:send`, `webhook_endpoint:delete`
- `scheduled_event:list`, `scheduled_event:read`, `scheduled_event:create`, `scheduled_event:update`, `scheduled_event:delete`

### Self-Scoped Inbox
- `inbox:read` — Read the user's own inbox, notifications, and direct messages.
- `inbox:write` — Send, change, and remove the user's own inbox items and direct messages.

### Hub-Only / Administrative Scopes (Require `boundary=hub` & Explicit Justification)
- `broker:list`, `broker:read`, `broker:create`
- `user:list`, `user:read`, `user:update`, `user:invite`, `user:suspend`, `user:promote`, `user:delete`
- `role:read`, `role:create`, `role:update`, `role:delete`
- `role_binding:read`, `role_binding:create`, `role_binding:delete`
- `hub_health:read`, `hub_diagnostics:read`, `hub_metrics:read`, `hub_config:read`, `hub_config:update`
