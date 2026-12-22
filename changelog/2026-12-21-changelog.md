# Release Notes (2026-12-21)

This day's changes dropped legacy token columns from agent session metrics, which raises the downgrade floor. They also matured interactive artifact apps with state hydration and deterministic action routing, and pushed voice mode toward hands-free turns. Fixes for flat Runtime Brokers in HA and embedded deployments, separate harness and model badges, and quieter status updates round out the day.

## ⚠️ BREAKING CHANGES
* **Downgrade floor raised to `nightly-20261222`** (#7689): The legacy `tokens_input`, `tokens_output`, `tokens_cached` and `tokens_reasoning` columns are dropped from agent session metrics. A Hub running this release refuses to update to anything older than `nightly-20261222`.
* **Agent badges split into harness and model settings** (#7695): The single `server.hub.branding.agent_badges` Appearance setting, added the previous day, is replaced by `server.hub.branding.agent_harness_badge` and `server.hub.branding.agent_model_badge`, both off by default. Admins who turned badges on must enable them again under **Appearance → Agent Badges**.

## 🚀 Features
* **Interactive artifact apps mature (experimental)** (#7715, #7721, #7714, #7708, #7709, #7706, #7687): Under the `hub.artifacts_apps` experiment, apps can declare state that the Hub loads when the app opens. Deterministic actions are routed straight to a command without involving the model. Viewers can choose to skip action confirmations, with a persistent warning shown. Idle-suspended app owners wake automatically, and the app shows whether its owner is available. Failed app versions are discarded and `scion-app.json` is validated up front. The `scion-artifacts` skill bundles `scion-app-helper.js` and documents the `scion.app.v1` protocol.
* **Voice mode toward hands-free (experimental)** (#7731, #7732, #7724, #7718, #7697, #7667, #7670, and voice fixes #7668, #7690, #7692, #7701, #7702, #7705, #7713, #7728): Under the `hub.voice_mode` experiment, voice adds the core of hands-free turn detection and a unified interaction feed. Spoken receipts are checked and have a fallback, and queued replies resume after it. Each provider offers preset voices, the mic shows an input-level meter, and interaction cards come back after a page reload.
* **Delegate messages show who they're for** (#7730): Messages a personal delegate sends on a user's behalf carry `on_behalf_of` metadata, visible only to the addressed agent.
* **Agent type and default model size** (#7698, #7700, #7725, #7691, #7693): Agent views show a combined Type and the resolved default model size. Graph cards show an inline avatar row with larger avatars, and the agent list toolbar fits on one row.
* **Harness badge logos from packages** (#7684, #7712, #7688): Global harness configs can supply their own badge logos, which explicit Appearance overrides still take precedence over.
* **Chat participants** (#7707, #7722): The chat members rail has a **+ Add participant** action.
* **Trigger preset conveniences** (#7699, #7694, #7703, #7685): `scion trigger preset apply --enable-chat-source` turns on the project chat source in the same step. `react` trigger presets derive their default answer-to-emoji mapping from the preset, and the CLI gives clearer hints. Trigger-placed reactions show a subtle provenance marker.
* **Web assets commit in health** (#7672): `/healthz` reports the commit the embedded web assets were built from (`webAssetsCommit`).

## 🐛 Fixes
* **Flat Runtime Brokers in HA and embedded deployments** (#7726, #7723, #7719, #7711, #7717): HA replicas reuse the embedded flat broker's secret instead of overwriting it on takeover. Upgrading to the flat broker carries over existing project links. On GKE, the embedded Kubernetes broker gets its GCP host service account from the configured agent service account. Flat brokers no longer appear in projects through auto-provide without an explicit link. Co-located brokers send the right `Host` header when dialing the Hub over loopback.
* **Fewer status updates** (#7716): `sciontool` coalesces rapid changes in an agent's active status with a 500 ms debounce.
* **No STOPPED notification on idle suspension** (#7669): Idle auto-suspension of a completed or idle agent no longer sends a STOPPED notification.
* **Trigger preset project matching** (#7603): Trigger preset compilation compares canonical project IDs.
