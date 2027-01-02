# Release Notes (2027-01-01)

This day's changes shipped v0.6.0-preview.2, added Jira trigger simulation, and made the refusal of service-account principals in `admin_emails` explicit. Fixes covered migration to a flat co-located broker, `antigravity` harness startup and auth detection, agent status glyphs across the web UI and Telegram, and single-node VM teardown.

## ⚠️ BREAKING CHANGES
* **Service accounts rejected in `admin_emails`** (#8330): Service-account principals (`*.gserviceaccount.com`) listed in `admin_emails` never received the admin role. Saving or resetting `admin_emails` with one now fails with a 422 validation error instead of being accepted silently, and the Hub logs a startup warning when existing settings contain any. Remove service-account entries from `admin_emails`. Who can sign in is unchanged.

## 🚀 Features
* **v0.6.0-preview.2** (#8329): v0.6.0-preview.2 is published as the latest preview.
* **Jira trigger simulation** (#8320, #8339, #8325): Under `hub.jira_triggers`, `POST /api/v1/projects/{projectId}/triggers/simulate` can synthesize Jira events from built-in sample payloads, with no side effects. `scion trigger jira status` reports real readiness (for example `not ready (no Jira project bindings)` or `partial (N/M bindings ok)`) instead of always saying ready. Disconnecting Jira removes its webhook secrets from the secret store.
* **Artifacts in the chat quick switcher** (#8324): The chat quick switcher's Documents section includes artifacts you can read, ranked together with recent files.
* **Live diagnostics to Cloud Logging** (#8345): Setting `SCION_LIVE_DIAGNOSTICS=true` on the Hub sends content-free Live diagnostic counters (no identifiers or transcripts) to a dedicated `scion-live-diagnostics` Cloud Logging log, summed per minute.
* **Project Desktops guest groundwork (experimental)** (#8315, #8337): Guest-side capture supervision and session handling for Project Desktops, not yet wired in.

## 🐛 Fixes
* **Migrating to a flat co-located broker** (#8333): Converting a single-node legacy install to a flat co-located Runtime Broker no longer fails with an ownership error, and the retired embedded broker no longer breaks default agent creation. The single-node VM guide shows the correct `convert plan` command.
* **`antigravity` harness startup and auth** (#8343, #8323): With `lifecycle.session_start_stall_detection` on, the `antigravity` harness keeps its delay-based readiness, because it doesn't report session start on a promptless boot. Vertex AI auto-detection again takes precedence over the `antigravity` OAuth token file.
* **Consistent agent status glyphs** (#8321, #8327, #8332, #8334): Each agent state has a unique glyph, shared by the web UI and the Telegram plugin: initializing is 🔌, stopping is 🛑 and quota exhausted is 🪫. Telegram labels every mapped state.
* **Single-node VM teardown** (#8318, #8331): `--delete` also removes the IAP proxy Artifact Registry package, and `--yes` skips confirmation. The runbook and GCE setup docs were corrected.
* **Inbox hint after leaving a waiting state** (#8313): Remaining cases where the "left waiting" inbox hint was dropped are fixed.
* **Web fixes** (#8326, #8314, #8338): The chat DM header shows the avatar, agent name and then the activity badge. Closed terminal workspaces release their subscriptions, and `scion artifact transfer` help text is correct in agent mode.
