# Release Notes (2026-12-19)

This day's changes tightened several Hub inputs: unknown agent-create fields, unusable default harness configs, and agent attachment uploads without write access are now refused. They also added agent avatars, retries and failure notices for scheduled wakes that hit capacity limits, ATIF v2.0 trajectory support, a built-in `scion-tutor` template and new `scion config hub` commands, along with groundwork for an experimental voice mode.

## ⚠️ BREAKING CHANGES
* **Unknown agent-create fields are rejected** (#7533): `POST /api/v1/agents` and the project agent-create endpoint now reject unknown top-level JSON fields with `400`, naming the offending field. The unused `Annotations` field is removed from the Go client's `CreateAgentRequest`.
* **Unusable default harness configs are refused** (#7525): Saving project settings, Hub server config or imported project bundle settings with a `defaultHarnessConfig` that isn't usable now fails with `422`. Leaving the field out, or clearing it, still works.
* **Agent chat attachments need artifact write access** (#7524): Agents can upload chat attachments only when they hold `project:artifact:write` through a live delegation chain.
* **Agent tokens see less of their peers** (#7523): In agent lists requested with an agent token, rows for agents outside the caller's own line of descendants omit details such as status messages. Project members still see full rows.
* **Antigravity model aliases now use `gemini-helium`** (#7507): The `antigravity` harness's `small` and `medium` model aliases now resolve to `gemini-helium` instead of `gemini-4-hydrogen`. Usage recorded under the old model name is still priced.

## 🚀 Features
* **Agent avatars** (#7510, #7518, #7544, #7536, #7553, #7506): Admins can turn on agent avatars, including the Pocket Bots family and optional motion, under **Appearance** settings (renamed from Branding). They are off by default. Each agent keeps a stable avatar, which shows across detail, chat, list and graph views (graph cards are redesigned), and can be picked when creating or editing an agent. User avatar URLs are sanitized and served live.
* **Scheduled wakes retry on capacity limits** (#7520, #7534, #7528): A scheduled message wake blocked by a broker's agent limit now waits and retries with backoff instead of failing. If it finally fails, the schedule's creator and the agent's owner are notified. The CLI and web UI show waiting and missed wakes, retry details and a summary of recurring errors.
* **ATIF v2.0 trajectories** (#7504, #7505, #7522, #7529, #7530, #7531, #7532): Trajectories can be converted and exported in ATIF v2.0 (streaming NDJSON) as well as v1.8. Converters cover the `claude`, `codex`, `gemini-cli`, `pi`, `antigravity`, `opencode` and `muse-code` harnesses. The Hub, CLI and Audit UI read the new format.
* **Built-in `scion-tutor` template** (#7550): A new agent template answers questions about using, configuring and operating Scion, grounded in the matching Scion source.
* **`scion config hub` maintenance and skills commands** (#7517): `scion config hub maintenance get|set|on|off` manages Hub maintenance mode, and `scion config hub skills list|add|remove|set` manages Hub-wide injected skills.
* **`react` triggers map answers to emoji** (#7508, #7495): `react` chat triggers can classify a message against choices and pick an emoji for each answer (`--by-answer`), and a new `chat.auto_react` preset does this out of the box.
* **Access token links** (#7554): The access token creation page can be prefilled from URL parameters and shows a review summary. A new `scion-access-token-link` skill builds those links.
* **Voice mode groundwork (experimental)** (#7539, #7543, #7546, #7549, #7548): The Hub adds a voice session protocol, a shared voice WebSocket endpoint, a Gemini Live adapter and a delegate principal that can reply in direct messages on a user's behalf, all under the `hub.voice_mode` experiment (off by default).
* **Agents list columns** (#7545): The column picker on agent lists is always available, as the `web.agents_column_picker` experiment is retired. Broker and Task columns are hidden by default.
* **HTML review threads** (#7535, #7516): Commenters can close their own threads, replying to a closed thread reopens it, and threads open in a scoped rail. The mobile review drawer is easier to use.
* **Web UI improvements** (#7542, #7541, #7540, #7511, #7509, #7501, #7538, #7515): Artifact lists use page controls with a page-size selector. The agent form shows the selected template's description. Chat members can be filtered to conversation participants, and that choice is remembered. The conversation header uses a single More menu, agent actions are simpler, and the web terminal hints that Shift+drag selects text.
* **Recovery hint after a failed reincarnation** (#7498): When a failed reincarnation restores the previous generation, the agent's message says what was restored and suggests `scion resume --force` or retrying once the cause is fixed.
* **Project bundle source validation** (#7500): `scion project bundle validate --source` validates a bundle source directory.

## 🐛 Fixes
* **Agent profile in `scion list`** (#7492): `scion list` now reports the agent's profile the same way `scion show` does.
* **Artifact view fixes** (#7503, #7537): The standalone artifact view fills the page, and artifact expiry checks use a consistent clock.
* **Terminals mode** (#7526): The narrow mode switcher no longer shows the open-terminals section in Terminals mode.
