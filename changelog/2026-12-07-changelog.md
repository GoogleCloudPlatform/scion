# Release Notes (2026-12-07)

This day saw `v0.4.0` published. The Hub now refuses to start with operational settings in `SCION_SERVER_*` environment variables, and shared-workspace migration gained a CLI, web UI and batch reincarnation. It also added SCIM administration, editable display names, initial participants in new conversations and an opt-in GitHub workflows permission for agents.

## ⚠️ BREAKING CHANGES
* **Operational settings in `SCION_SERVER_*` stop the Hub from starting** (#6752): A Hub process now fails at startup if any `SCION_SERVER_*` variable sets a setting stored in the database (Layer 1), where previously it only logged an error. Broker-only and relay processes start with a warning. Move such values to `SCION_SEED_*`, or set them in the database. Runtime overlays for these settings are removed, and `scion admin` gains a settings-reset break-glass command.
* **Helm `hub.adminMode` and `hub.maintenanceMessage` are removed** (#6752): The chart fails validation if either value is set.

## 🚀 Features
* **Workspace migration tools (experimental)** (#6769, #6771, #6758): Under `hub.workspace_migration`, `scion project migrate-workspace` and a menu item in the project's clone menu start and follow a shared-to-per-agent workspace migration, and agents can be reincarnated in a batch afterwards.
* **SCIM administration** (#6764): `scion hub scim` and an Admin > Integrations panel manage SCIM tokens, with setup guides for identity providers. *(Contributor: ernani)*
* **Editable display names** (#6818): With `web.profile_display_name` (on by default), you can change your display name in Profile & Settings, and mention autocomplete uses it.
* **Conversations with participants from the start** (#6770): `scion conversation create --participant` and the API add agents and users when the conversation is created, with the same checks as joining.
* **GitHub workflows permission for agents** (#6627): Projects can opt agent tokens in to GitHub's workflows permission, so agents whose task changes `.github/workflows/` can push. *(Contributor: petry)*
* **Launch-time quota reservation** (#6778, #6853): Broker and project agent-count limits are reserved when an agent actually launches, not when it is created, and created or provisioning agents no longer count.
* **Other additions** (#6757, #6798, #6812, #6777, #6819, #6855): Scion Applications support an editable mode with local sync on workstations. Chat search reuses or cancels an in-flight search per user. Granting review access offers to send a review request. Chat triggers get reply-to hints, an offline delivery fallback and a history window.

## 🔒 Security
* **Credential and URL redaction** (#6831, #6838, #6825, #6830): CLI error text goes through a shared sanitizer, git remote credentials are redacted in project lookup and status output, URL redaction handles JSON-escaped slashes, and audit records summarize public URLs.
* **Other hardening** (#6755, #6815, #6817, #6784, #6823): More file access moves onto the symlink-safe `.scion` layer, with a guard against raw I/O. The chat app refuses an empty Hub signing key, and telemetry TLS client certificates are validated as a pair. Terminal exposed-port links respect port access.

## 🐛 Fixes
* **Agents and brokers** (#6763, #6781, #6787, #6806, #6810, #6773, #6776, #6795, #6791): Stale idle notices are suppressed while a wake or delivery is pending, and message-driven wakes send a Resumed notice with the cause. Inline config's default harness config wins over the Hub default. Deletes track a runtime switched by a failed restart and can finish past a stale dispatch with force. The `claude` harness updates agent plugins crash-safely. `SCION_FORCE_HOST_NETWORK` is parsed as a boolean.
* **Smaller fixes** (#6789, #6775, #6785, #6833, #6836, #6729, #6848, #6809, #6796, #6794, #6834): API clients retry only idempotent requests by default. Postgres keyword/value DSNs are detected, and invalid `--db` values are rejected. SSH URLs keep or drop ports correctly. Plugin defaults aren't written at install time, and `rclone` no longer creates a config directory on CLI startup. Telegram registration links use the registration or public URL. *(Contributor for #6729: RenatoGregio)* The `opencode` harness has fixed model aliases and a pinned version.
