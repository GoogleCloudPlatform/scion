# Release Notes (2026-12-22)

This day's changes made deleting an agent with live descendants require `--force`, and let users repair broken delegation chains by reincarnating. Voice mode gained OpenAI Realtime as a second provider, verified recall of past replies and hands-free controls. Telegram can now create agents, and an experimental Docker Sandboxes runtime arrived.

## ⚠️ BREAKING CHANGES
* **Deleting an agent with live descendants requires `--force`** (#7777): The Hub refuses to delete an agent whose delegation chain still anchors live descendant agents, answering `409 agent_has_live_descendants` with a list of the affected agents. Deleting such an agent would break those descendants' delegation chains and their token refresh. `scion delete` shows the affected agents, and `--force` (`force=true` in the API) proceeds anyway. This applies to bulk and cleanup deletes too.

## 🚀 Features
* **OpenAI Realtime for voice mode (experimental)** (#7743, #7749, #7754, #7756, #7757, #7769, #7782): Under the `hub.voice_mode` experiment, voice can use OpenAI Realtime as well as Gemini Live. Admins configure each provider, with isolated credentials and a model catalog, in multi-provider Voice settings. Clients reconnect when the voice configuration changes.
* **Verified voice recall (experimental)** (#7751, #7769, #7770, #7782, #7785, #7752, #7746, #7745, #7744): Under the `hub.voice_recall` experiment, voice can recall earlier agent replies as well as a read-only summary of your projects, showing where each answer came from and when. Spoken transcripts are checked against the source before playback, with a strict check that rejects flipped outcomes or times.
* **Hands-free voice controls (experimental)** (#7735, #7748, #7771, #7783, #7773, #7786): You can choose manual or automatic turn detection in your profile. Automatic turn detection needs the `hub.voice_auto_turn_detection` experiment. Turn detection adapts to background noise. A single mic control shows "Listening for speech" while waiting, and the toolbar dot tells waiting apart from speaking.
* **Voice replies read naturally (experimental)** (#7737, #7738, #7733, #7742, #7772, #7778, #7780): Spoken replies open with the sender and the request they answer, are cleaned into plain speech, and fall back to a clear spoken receipt or a soft cue when speech isn't available. The `hub.voice_reply_renderer` experiment adds the first piece of a new reply renderer.
* **Create agents from Telegram** (#6672, #7676, #7677): `/new` creates an agent with your own permissions: `/new <name> [template=<t>] <task>` in a linked group, or with a project in a direct message. `/projects` lists projects. Templates can set the role and Runtime Broker that `/new` uses. *(Contributor: c0cs)*
* **Experimental Docker Sandboxes runtime** (#6950): Under the `broker.docker_sandbox_runtime` experiment, a new `docker-sandbox` runtime runs each agent in a Docker Sandboxes microVM through the local `sbx` CLI. *(Contributor: petry)*
* **Repair broken delegation chains by reincarnating** (#7761): A user with agent lifecycle and delegation rights can reincarnate an agent whose delegation chain is broken or whose creator was deleted. The broken link is replaced with one rooted at that user.
* **Interrupt an agent from chat** (#7764): The chat members rail context menu adds **Interrupt**, which interrupts an agent without sending a message. It is rate-limited and audited.
* **Reviewer identity on artifact review events** (#7765, #7763): Agent-facing `artifact.review` events now indicate who reviewed and include the artifact and comment context. When HTML reviews are enabled, the `scion-artifacts` skill makes inline HTML review the default.

## 🐛 Fixes
* **Fewer no-op status events** (#7729): The Hub skips agent status events that don't visibly change anything, and skips inbox hints for agents that aren't waiting.
* **Telegram plugin log levels** (#7675): The Telegram plugin logs in a format the Hub reads, so its warnings appear at the right level. *(Contributor: c0cs)*
* **Web UI fixes** (#7710, #7762): Agent detail pages show the project sidebar, and the project import preview validates the same way as the import and shows violation details.
