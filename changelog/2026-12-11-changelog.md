# Release Notes (2026-12-11)

This day saw `v0.5.0-preview.1` published, ten more experiments turned on by default, and three graduated to permanent behavior. It also added project-level per-template model and harness overrides, re-copyable artifact share links, and a run of Substrate runtime improvements.

## ⚠️ BREAKING CHANGES
* **Ten more experiments now on by default** (#7079, #7123, #7129): `lifecycle.idle_suspend`, `lifecycle.never_suspend`, `hub.conduit_deliver`, `hub.exec_schedules`, `hub.agent_secrets`, `hub.system_one`, `hub.runtime_orphan_reconcile`, `hub.chat_retention`, `hub.decision_retention` and `hub.artifact_archive` are on unless a Hub turns them off. Messages to agents now go over Conduit where the runtime supports it, idle-suspended agents wake automatically, and agent-scoped secrets, exec schedules and System One are available. The retention experiments delete nothing until an admin enables a retention window.
* **Async agent launch and start are permanent** (#7140, #7135): `hub.async_agent_launch` and `hub.async_agent_start` are no longer experiments and can't be turned off. `web.sse_hidden_tab_close` is permanent too.

## 🚀 Features
* **Per-template overrides for a project** (#7138): Project settings can override the model, harness config and thinking level for each template (`templateOverrides`), managed with `scion project settings get`, `set` and `unset`.
* **Artifact share links** (#7125, #7127): Markdown share links render with a view-source option and a copy button, links can be copied again later, and their expiry can be extended.
* **Substrate runtime improvements** (#7105, #7107, #7108, #7109, #7112, #7100): The `substrate` runtime serves agent logs, supports interactive terminal attach and Conduit egress again, authenticates actor bootstrap with a minted token, gives actors unique names, resolves image tags to digests, and returns clear errors for bad digests. The broker manifest's Secret permissions are fixed. *(Contributor: moficodes)*
* **GitHub CI triggers (experimental)** (#7118, #7132, #7121, #7128): GitHub `check_suite.completed` events are normalized, a `github.ci_completed` preset and `--pr` and `--message-self` options were added, exec and dispatch fires refuse events older than a maximum age, and chat triggers get a chat-scoped System One environment.
* **Model alias update** (no PR): The `codex` harness's `extra-large` alias now points at `gpt-6.3-astra`.

## 🐛 Fixes
* **Group reservations released on delete** (#7126): Deleting a user or agent releases their group member reservations. *(Contributor: stevenstank)*
