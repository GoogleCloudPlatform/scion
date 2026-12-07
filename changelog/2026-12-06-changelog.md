# Release Notes (2026-12-06)

This day added broker layout checks with launch-time repair (raising the downgrade floor), began in-place migration of shared workspaces to per-agent clones, and introduced experimental Scion Applications and SCIM endpoints. It also stopped reading operational settings from `SCION_SERVER_*` environment variables and automated several maintenance tasks.

## ⚠️ BREAKING CHANGES
* **Downgrade floor raised to `nightly-20261207`** (#6688): The Hub refuses update targets older than `nightly-20261207`.
* **Operational settings no longer come from `SCION_SERVER_*`** (#6712): Settings stored in the Hub database (Layer 1) are no longer read from `SCION_SERVER_*` environment variables, and setting one logs an error at startup. Use `SCION_SEED_*` variables to seed them on a fresh Hub, as the bundled deploy scripts now do.
* **Broker layout is checked before launch** (#6688, #6723, #6686, #6724): Runtime Brokers scan their on-disk layout, repair what they safely can at launch, and fail fast with typed launch codes on what they can't. Legacy agents whose bind source is missing are held as unverified rather than started. Preflight, `scion doctor` and the update gate report layout findings (#6727).

## 🚀 Features
* **Migrate shared workspaces to per-agent clones (experimental)** (#6653, #6698, #6738, #6697): Behind `hub.workspace_migration`, a project's shared workspace can be migrated in place to clone-per-agent, including git workspaces, with leases, a reconciler and an admin resolve action. Running Docker and Podman agents keep their `.scion` mounts during the move.
* **Scion Applications (experimental)** (#6651, #6704, #6714): Behind `project.applications`, a project import can bind a pinned source as an application, with snapshots, a read-only cache on the agent's `PATH`, upgrade, rollback and detach, and hydration on remote brokers.
* **SCIM endpoints** (#6506): `/scim/v2` serves discovery, Users and Groups, with hardened offboarding and cache invalidation across HA replicas. *(Contributor: ernani)*
* **Encryption key safety** (#6645, #6679, #6652): `scion server keys status` and `check` inspect the keyring and encryption state, and dropping an encryption reader key before secret migration finishes is refused. Secret migration is serialized with live changes.
* **Decisions reach a supervisor when the asker is gone** (#6682): A decision response for a deleted agent goes to its nearest running or wakeable ancestor, with context about the deleted child.
* **CLI additions** (#6725, #6751, #6753, #6683): `scion conversation link` prints web permalinks for conversations and messages. `scion message --wait` prints a notice when it retries an unreachable Hub, and reports deferred and not-applicable delivery with exit code 5. Decision JSON is validated before sending.
* **Automated maintenance** (#6693, #6701, #6728, #6694, #6715, #6700): Several one-off maintenance tasks now run automatically at startup, and their manual cards are retired or hidden.
* **Other additions** (#6483, #6662, #6669, #6660, #6661, #6665, #6708, #6754, #6663, #6568, #6570): The Telegram plugin can filter notification statuses per project. *(Contributor for #6483: c0cs)* Terminal copy mode has Jump to live. Remote imports are limited hub-wide. Admins can backfill legacy chat attachments into the artifact service. Jira trigger presets and `scion trigger jira`, chat trigger delivery paths and a chat-content router preset were added. The `copilot` harness maps model sizes to current Claude models, and the agent edit page matches other detail pages. *(Contributor for #6568, #6570: miller79)*

## 🔒 Security
* **More `.scion` access through the safe layer** (#6640, #6724, #6705): Config, agent cache, plugin discovery, private state and `scion clean` use the symlink-safe `.scion` layer, and attachment root containment uses canonical paths.
* **Token refresh denials are audited** (#6691): A refused token refresh for a suspended agent records the cause and an audit entry.

## 🐛 Fixes
* **Smaller fixes** (#6658, #6748, #6749, #6648, #6684, #6681, #6687, #6718, #6745, #6667, #6736): All human mention handles are recognized, including in group sends, and hyphen-prefixed tokens aren't treated as mentions. Kubernetes resumes re-provision when local agent state is gone. Shared-directory migration waits while containers use the source. Agent quota is released only when the claim allows it. Interactive CLI feedback surveys are suppressed in harnesses. The MCP server drains waits cleanly on shutdown.
