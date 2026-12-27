# Design: CLI Modes (Human / Agent)

## Status: Proposal

> **Update (2026-10):** The `assistant` mode described in earlier revisions of this document has been removed; it was superseded and is no longer supported. Two modes remain: `human` (the default) and `agent`. A `SCION_CLI_MODE=assistant` environment variable or `cli.mode: assistant` setting is ignored: the CLI prints one warning to stderr and runs in `human` mode (see section 3.3).

## 1. Problem Statement

The `scion` CLI exposes a broad surface area of commands covering agent lifecycle management, infrastructure operations (hub, broker, server), grove administration, template management, and more. All of these commands are available to every caller regardless of context, which creates a problem:

**Agents running inside containers** currently hit a coarse "no Hub endpoint" error gate (the existing `checkAgentContainerContext` check), but when they *do* have a Hub endpoint, they get the entire CLI surface. Agents should see commands relevant to their role: orchestrating sibling agents within their grove, communicating with the orchestrator, inspecting status, and coordinating work. They should not be able to manage infrastructure, administer the Hub, or perform operations outside their grove scope.

The solution is a CLI mode system that restricts the available command set inside agent containers.

## 2. Mode Definitions

### 2.1. `human` (Default)

The unrestricted mode. All commands are available. This is the mode used when a person directly invokes the CLI from a terminal.

### 2.2. `agent`

Used inside agent containers. Agents can orchestrate sibling agents within their grove (create, start, stop, look, etc.) and coordinate work through messaging and scheduling. They cannot manage infrastructure, administer the Hub, or modify grove-level configuration.

**Removed relative to `human`:**

| Command | Reason |
|---------|--------|
| `server` (all subcommands) | Infrastructure administration — not relevant inside a container |
| `broker` (all subcommands) | Runtime broker administration — not relevant inside a container |
| `hub` (all subcommands except the target-hub profile commands below) | Hub interaction — agents communicate via the messaging and notification systems, not direct Hub commands. Exception (ptone/scion#4240): `hub status`, `hub profile` and `hub test-identity` issue/token/list/delete/teardown/web-code are agent-allowed, and refuse at run time unless a target-hub profile names a hub other than the agent's own |
| `init` | Grove initialization — infrastructure concern |
| `grove` (all subcommands) | Grove administration — infrastructure concern |
| `templates` (all subcommands) | *(Historical — superseded)* Template subcommands are now selectively allowed in agent mode (`list`, `show`, `create`, `clone`, `delete`, `update-default`, `import`, `import-url`, `update`, `sync`, `push`, `pull`, `status` and singular `template.*` equivalents; Hub authorization enforces project-scope and role/delegation limits). |
| `harness-config` (all subcommands) | Harness configuration — managed by the operator |
| `config` (all subcommands) | Configuration inspection/mutation — managed by the operator |
| `doctor` | Host and platform diagnostics for people checking health or troubleshooting agents; an agent checks itself with `sciontool doctor`. An authorized assistant agent runs `scion doctor` from a person-owned environment with a hub-boundary token (`hub_health:read`), since the Hub serves the health summary to user credentials only (ptone/scion#4727) |
| `messages` (all subcommands) | Agents receive messages directly; inbox polling is unnecessary |
| `completion` | Shell completion generation — not useful inside a container |
| `shared-dir create/remove` | Shared directory lifecycle — managed by the operator |
| `sync` | Workspace syncing — managed by the operator |
| `clean` | Destructive grove removal — managed by the operator |
| `cdw` | Shell-level directory change — not useful inside a container |
| `restore` | Agent restoration — managed by the operator |
| `attach` | Interactive terminal attachment — not meaningful from inside a container |
| `schedule create` | Schedule lifecycle management — managed by the operator |
| `schedule create-recurring` | Schedule lifecycle management — managed by the operator |
| `schedule delete` | Schedule lifecycle management — managed by the operator |
| `schedule pause/resume` | Schedule lifecycle management — managed by the operator |

> **Note on scheduling:** Schedule mutation commands are excluded for now to keep the initial agent surface simple. A future revision may selectively allow these for agents with appropriate permissions.

## 3. Mode Selection Mechanism

### 3.1. Environment Variable: `SCION_CLI_MODE`

The mode is selected via the `SCION_CLI_MODE` environment variable:

| Value | Mode |
|-------|------|
| *(unset or empty)* | `human` |
| `human` | `human` |
| `agent` | `agent` |

Any unrecognized value is treated as `human` with a stderr warning.

### 3.2. Agent Mode Injection

When the runtime provisions an agent container, it sets `SCION_CLI_MODE=agent` in the container environment alongside the existing `SCION_AGENT_NAME`, `SCION_HOST_UID`, etc. This makes mode restriction automatic and invisible to the agent.

### 3.3. Settings Key and the Removed `assistant` Value

The mode can also be set with a `cli.mode` settings key (`scion config set cli.mode ...`). The environment variable takes precedence over settings if both are set. In practice only agent containers select a non-default mode, and they do so through the injected environment variable.

The `assistant` value selected a mode that has since been removed. If `SCION_CLI_MODE` or `cli.mode` is still set to `assistant`, the CLI ignores it, prints a single warning to stderr per process naming the source, and runs in `human` mode. It is never a hard failure, so an old settings file or shell profile does not break the CLI.

### 3.4. No CLI Flag

There is intentionally **no** `--mode` CLI flag. The mode is an environmental property, not a per-invocation choice. This prevents agents from escalating their mode by passing `--mode human`.

## 4. Discoverability and Stealth

### 4.1. Hidden from Help

When commands are removed by mode restrictions, they are **fully removed from the command tree** — not merely hidden. This means:

- `scion --help` does not list restricted commands
- `scion <restricted-command> --help` and `scion help <restricted-command>` report `command "<path>" is not available in agent mode` (ptone/scion#8365, ptone/scion#9449)
- Shell completions do not suggest restricted commands
- There is no indication in help text that other modes exist

Because `scion --help` inside an agent container omits non-agent-allowed commands (for example `sync` and `cdw`), do not infer the full human-mode CLI surface from in-container `--help` output. Check `agentAllowed` in `cmd/cli_mode.go` and the command definitions under `cmd/` for the authoritative list.

### 4.2. No Mode Documentation in CLI

The `--help` output and command descriptions omit restricted commands rather than documenting other modes. Only invoking a restricted command (or requesting help for it) names it as unavailable in agent mode (ptone/scion#8365, ptone/scion#9449).

### 4.3. Error Messages

> **Update (2026-11-27):** Maintainer decision (`cli-agent-mode-message`) reversed the original stealth-only rule in this section.

When a command is blocked by mode restrictions, the CLI exits non-zero (without printing a usage block) and reports `command "<path>" is not available in agent mode` so callers can distinguish a mode-gated command from a typo or nonexistent command (`unknown command`; ptone/scion#8365 and ptone/scion#9449). Truly unknown commands still report `unknown command`.

## 5. Implementation Approach

### 5.1. Command Removal at Init Time

In `cmd/root.go`, during `init()` or early in `PersistentPreRunE`, read `SCION_CLI_MODE` and remove disallowed commands from the Cobra command tree using `rootCmd.RemoveCommand()`. For nested subcommands, remove them from their parent.

This approach is preferred over a runtime check because:
- Removed commands disappear from help, completions, and the command tree entirely
- No possibility of bypass through direct invocation
- Removed command names and aliases are recorded on their surviving parent so invoking them reports "not available in agent mode" while unknown commands still report "unknown command" (ptone/scion#8365, ptone/scion#9449)
- Simpler than maintaining per-command annotations

### 5.2. Allow-List vs Deny-List

Each mode is defined as an **allow-list** of permitted command paths (e.g., `"message"`, `"config.list"`, `"schedule.get"`). The implementation iterates over registered commands and removes any not on the allow-list for the current mode. This is safer than a deny-list because new commands are restricted by default until explicitly allowed.

### 5.3. Relationship to `checkAgentContainerContext`

The existing `checkAgentContainerContext` function handles a specific scenario: the CLI is inside a container *without* a reachable Hub. The new mode system is orthogonal — it restricts commands even when a Hub *is* available. The two checks compose:

1. **Mode restriction** runs first and removes commands from the tree
2. **Container context check** runs second (in `PersistentPreRunE`) and gates remaining commands on Hub reachability

Once the mode system is in place, `checkAgentContainerContext` can be simplified or folded into the agent mode logic, since agent mode already restricts the command set to those that require a Hub.

### 5.4. Agent Self-Stop Safety

Agents can stop themselves and other agents via `scion stop`. However, `scion stop --all` poses a risk: an agent may not realize it is included in "all" and inadvertently terminate itself mid-task. The implementation should either:
- Exclude the calling agent from `--all` in agent mode (requiring explicit `scion stop --self` for self-termination), or
- Print a warning and require `--yes` confirmation when `--all` is used from within an agent container

### 5.5. No Debug Logging

The mode system intentionally does **not** produce any debug or diagnostic output, even when `SCION_DEBUG=1` is set. Any log message referencing the mode, the environment variable name, or the number of removed commands could reveal the restriction mechanism to an agent inspecting its own output.

## 6. Affected Existing Behavior

### 6.1. Runtime Container Provisioning

`pkg/agent/run.go` (and harness-specific environment builders) must inject `SCION_CLI_MODE=agent` into the container environment. This is a one-line addition to the existing environment map.

### 6.2. Settings Layer

`pkg/config/` gains support for a `cli.mode` setting key, following the existing settings resolution order (env var > versioned settings > grove settings > global settings). The environment variable `SCION_CLI_MODE` takes precedence.

### 6.3. Test Coverage

The existing `TestCheckAgentContainerContext` tests should be extended to cover mode-based command filtering. A table-driven test can verify that each mode's allow-list produces the expected set of available commands.

## 7. Command Availability Summary

| Command | `human` | `agent` |
|---------|:-------:|:-------:|
| `admin pricing export` | Y | - (hub-admin pricing configuration operation, ptone/scion#9266) |
| `admin pricing import` | Y | - (hub-admin pricing configuration operation, ptone/scion#9266) |
| `agent acknowledge-mounts` | Y | - (hub-admin operator acknowledgement for unverified bind-mount holds; Hub rejects agent identities, ptone/scion#7171) |
| `attach` | Y | - |
| `artifact list` | Y | Y (`--requested` is empty for agents; `--drafts` returns only the caller's own drafts, ptone/scion#9309; `--owner` narrows only to caller-readable artifacts, ptone/scion#5549) |
| `artifact drafts` (`list`, `pull`, `rm`) | Y | Y (caller's own saved review drafts only; `pull` writes a private file via `privatefs`, no push, ptone/scion#8473) |
| `artifact request-review` | Y | Y (owning-agent bounded requests, `--delegator` agent-only, and `--withdraw` for own requests, ptone/scion#5548) |
| `artifact review-requests` | Y | Y (list review requests on an artifact; publishers see all, others see their own, ptone/scion#9307) |
| `artifact dismiss-review` | Y | - (human-only: agents are never requested reviewers, ptone/scion#9306) |
| `broker` (all) | Y | - |
| `cdw` | Y | - |
| `clean` | Y | - |
| `config list` | Y | - |
| `config set` | Y | - |
| `config get` | Y | - |
| `config unset` | Y | - |
| `config validate` | Y | - |
| `config migrate` | Y | - |
| `config dir` | Y | - |
| `config cd-config` | Y | - |
| `config cd-grove` | Y | - |
| `config schema` | Y | - |
| `config hub maintenance` (`get`, `set`, `on`, `off`) | Y | - (human-only Hub administration, ptone/scion#7371) |
| `config hub skills` (`list`, `add`, `remove`, `set`) | Y | - (human-only Hub administration, ptone/scion#7371) |
| `create` | Y | Y (also with a target-hub profile for another hub and `--project`, ptone/scion#4240) |
| `delete` | Y | Y (also with a target-hub profile, as for `create`) |
| `doctor` | Y | - |
| `grove init` | Y | - |
| `grove list` | Y | - |
| `grove prune` | Y | - |
| `grove reconnect` | Y | - |
| `grove service-accounts` (all except `show`) | Y | - |
| `project service-accounts show` | Y | Y |
| `project github status` | Y | Y |
| `project github bind` | Y | - (hub-admin binding operation, ptone/scion#9327) |
| `project github unbind` | Y | - (human/admin operation, ptone/scion#9327) |
| `project github permissions` | Y | Y |
| `project github permissions set` | Y | - (project update operation, ptone/scion#9328) |
| `project github permissions reset` | Y | - (project update operation, ptone/scion#9328) |
| `project github repos` | Y | Y |
| `project github repos list` | Y | Y |
| `project github repos add` | Y | - (mutating GitHub integration settings, ptone/scion#9336) |
| `project github repos remove` | Y | - (mutating GitHub integration settings, ptone/scion#9336) |
| `project jira` | Y | Y (read-only Jira status, ptone/scion#10054) |
| `project jira status` | Y | Y (read-only Jira status, ptone/scion#10054) |
| `project jira bind` | Y | - (mutating Jira binding, session-only, ptone/scion#10054) |
| `project jira unbind` | Y | - (mutating Jira binding, session-only, ptone/scion#10054) |
| `project jira verify` | Y | - (mutating Jira verification, session-only, ptone/scion#10054) |
| `project leave` | Y | - (an agent must not drop its user's membership; the hub also refuses agent credentials, ptone/scion#7494) |
| `project migrate-workspace` | Y | - (operator-managed workspace migration, destructive to sibling agents' environment; the hub also refuses agent credentials, ptone/scion#10857) |
| `harness-config` (all) | Y | - |
| `hub status` | Y | Y (runtime: only with a target-hub profile for another hub, ptone/scion#4240) |
| `hub profile` (`add`, `list`, `show`, `remove`) | Y | Y (`add`/`show`/`remove` refuse a profile for the agent's own hub) |
| `hub test-identity` `issue`, `token`, `list`, `delete`, `teardown`, `web-code` | Y | Y (runtime: only with a target-hub profile for another hub, ptone/scion#4240) |
| `hub test-identity delegate` (all) | Y | - (human consent step) |
| `hub groves` (all) | Y | - |
| `hub brokers` (all) | Y | - |
| `hub enable` | Y | - |
| `hub disable` | Y | - |
| `hub link` | Y | - |
| `hub unlink` | Y | - |
| `hub auth` (all) | Y | - |
| `hub token` (all) | Y | - |
| `hub secret` (all) | Y | - |
| `hub env` (all) | Y | - |
| `hub notifications` | Y | - |
| `init` | Y | - |
| `label` | Y | Y (direct children only, non-reserved keys; Hub enforces creator check and refuses self-edit, ptone/scion#9867) |
| `list` | Y | Y (also with a target-hub profile, as for `create`) |
| `login` | Y | - |
| `logs` | Y | Y (also with a target-hub profile, as for `create`) |
| `look` | Y | Y (also with a target-hub profile, as for `create`) |
| `message` | Y | Y (not with a target-hub profile) |
| `message get` | Y | - |
| `message status` | Y | Y |
| `message-policy` (`list`, `get`, `presets`, `test`) | Y | Y (read-only inspection and dry-run evaluation, stores nothing; Hub enforces `project:read` on same-project agent JWT for project routes and authenticated access for static presets, ptone/scion#8047, ptone/scion#12076, ptone/scion#12930) |
| `message-policy` (`create`, `update`, `delete`, `decisions`) | Y | - (human-only; Hub requires `project.manage_message_policies` + active owner/admin or local Hub admin, ptone/scion#8047) |
| `messages` | Y | - |
| `messages read` | Y | - |
| `notifications` (all) | Y | Y |
| `restore` | Y | - |
| `resume` | Y | Y |
| `rule proposals list` | Y | Y (Hub enforces `hub.rule_proposals` and caller-scoped ownership, ptone/scion#10467) |
| `rule proposals show` | Y | Y (own proposals only, ptone/scion#10467) |
| `rule proposals withdraw` | Y | Y (proposing agent only, ptone/scion#10467) |
| `rule proposals approve` | Y | - (human-only; Hub rejects agent identities, ptone/scion#10467) |
| `rule proposals reject` | Y | - (human-only; Hub rejects agent identities, ptone/scion#10467) |
| `schedule list` | Y | Y |
| `schedule get` | Y | Y |
| `schedule cancel` | Y | Y |
| `schedule create` | Y | - |
| `schedule create-recurring` | Y | - |
| `schedule pause` | Y | - |
| `schedule resume` | Y | - |
| `schedule delete` | Y | - |
| `schedule history` | Y | Y |
| `server` (all) | Y | - |
| `shared-dir list` | Y | Y |
| `shared-dir create` | Y | - |
| `shared-dir remove` | Y | - |
| `shared-dir info` | Y | Y |
| `ssh` | Y | - |
| `ssh-config` | Y | - |
| `start` | Y | Y (also with a target-hub profile, as for `create`) |
| `stop` | Y | Y (also with a target-hub profile, as for `create`) |
| `sync` | Y | - |
| `templates` (`list`, `show`, `create`, `clone`, `delete`, `update-default`, `import`, `import-url`, `update`, `sync`, `push`, `pull`, `status`) | Y | Y (`import-url` and `update` are project-scoped for `full`-role agents; Hub enforces create-only on `import-url` and forbids `--url` override on `update`, ptone/scion#7836) |
| `template` (`list`, `show`, `clone`, `delete`, `import`, `import-url`, `update`, `sync`, `push`, `pull`, `status`) | Y | Y (singular alias parity with `templates`) |
| `trigger github` | Y | Y (status only; routing details redacted for agents, ptone/scion#11898) |
| `trigger github status` | Y | Y (redacted routing view for agents, ptone/scion#11898) |
| `trigger github settings` | Y | - (mutating project GitHub trigger settings; Hub refuses agents 403, ptone/scion#11898) |
| `trigger github primary` (`list`, `set`, `unset`) | Y | - (hub-admin primary repository routing, ptone/scion#11898) |
| `trigger webhook test-send` | Y | Y (Hub-side `webhook_endpoint.send` decision is sole authority: same-project, good standing, `ScopeAgentNotify`, and owner/bound/`allowProjectAgents`; `--yes` required when non-TTY, ptone/scion#9790) |
| `tunnel` | Y | - |
| `tunnel status` | Y | - |
| `usage` | Y | Y (defaults to the agent's own project; `--user` and `--all` are human-mode only; Hub enforces project/agent scope) |
| `usage budgets` | Y | Y (defaults to the agent's own project; `--user` and `--group` are human-mode only; Hub enforces project scope, ptone/scion#9240) |
| `usage budgets override` | Y | - (project/hub admin operation; Hub rejects agent identities, ptone/scion#9240) |
| `version` | Y | Y |
| `vscode` | Y | - |
| `help` | Y | Y |
| `completion` | Y | - |

## 8. Open Questions

1. **`template` (singular alias):** The `template` command is a convenience alias for `templates`. It should follow the same restriction as `templates`.

2. **Permission-gated schedule management for agents:** Currently excluded for simplicity, but orchestrator agents may benefit from creating and managing schedules. A future revision could allow this based on agent permissions or template configuration.
