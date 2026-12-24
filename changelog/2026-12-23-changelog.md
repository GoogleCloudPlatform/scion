# Release Notes (2026-12-23)

This day's changes were dominated by voice mode. It gained personal memory, proactive updates, drafts with ask-for-an-update, grouped spoken catch-up, session continuity across Hub replicas, and a new reply renderer. Outside of voice mode, existing projects can now attach to a Scion Application, agents can hand artifacts to their children, and broken delegation chains are reported more precisely.

## 🚀 Features
* **Voice memory, proactive updates and drafts (experimental)** (#7766, #7819, #7840, #7816, #7791, #7799, #7837, #7796, #7820, #7828, #7832, #7805, #7818, #7788): Under the `hub.voice_mode` experiment, voice adds the following:
  - Personal memory (under `hub.voice_memory`), which you can manage in the web UI.
  - Proactive updates: first as cards, then spoken automatically.
  - Server-side drafts that you review before sending, with a **Check status** action on unconfirmed drafts.
  - An ask-for-an-update action that sends a guarded request to an agent.
* **Voice catch-up, continuity and replies (experimental)** (#7787, #7804, #7760, #7808, #7829, #7841, #7792, #7823, #7806, #7821, #7822, #7807, #7838, #7853, #7817, #7789, #7801, #7844, #7809, #7802, #7811): Missed replies are summarized as a grouped spoken catch-up, with source cards. Sessions keep their state and playback across reconnects and Hub replicas, and played state persists and syncs across tabs. A new reply renderer leads with summaries, with captions and controls. Direct answers are bounded and behave the same on Gemini and OpenAI, and exact reads are tied to the answer's authorized source.
* **Hands-free turn detection is part of voice mode** (#7836): The `hub.voice_auto_turn_detection` experiment is retired. Hands-free turn detection is now governed by `hub.voice_mode` alone.
* **Attach an existing project to a Scion Application** (#7768): `scion project app attach <source>` binds an existing, unbound project to a Scion Application source, with `--dry-run` and conflict resolution options. Project Detail offers the same for unbound projects.
* **Hand artifacts to child agents** (#7795): An agent that owns an artifact can transfer it to one of its direct children.
* **Clearer broken delegation chains** (#7793): Errors now distinguish a hard-deleted creator (`chain_agent_missing`), a soft-deleted creator (`chain_agent_deleted`) and a missing link (`chain_broken`). `scion doctor` flags running agents that have lost their authority.
* **iOS notification guidance** (#7812): On iOS, the web UI explains that adding Scion to the Home Screen is needed for notifications.

## 🐛 Fixes
* **Unread state after participant changes** (#7815): A conversation whose newest item is a participant added or removed marker no longer shows stale unread state.
* **Mobile artifact review toolbar** (#7813): The mobile artifact review toolbar is arranged in two consistent rows.
* **Voice test flake** (#7797): A flaky voice provider-override test now waits for the connection slot to be released between redials.
