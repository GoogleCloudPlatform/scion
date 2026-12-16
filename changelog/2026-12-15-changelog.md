# Release Notes (2026-12-15)

This day's changes tightened the Hub's storage and settings handling: hosted Hubs now fail closed on remote storage errors, and invalid settings are refused. The `antigravity` harness gained native telemetry and fuller hook support, triggers can match on typed agent facts, and the graphical artifact review editor became the only review UI. Branding moved to whole-palette themes, and a round of audit and log-privacy fixes landed.

## ⚠️ BREAKING CHANGES
* **Hosted Hubs fail closed on remote storage errors** (#7377, #7383): A hosted Hub with a storage bucket configured, or any hosted HA Hub, no longer falls back to local storage when its remote storage provider fails. A configured bucket with no provider, or provider `local`, now defaults to GCS. The provider is resolved once, and preflight and topology checks use that resolved provider. Non-hosted Hubs still fall back to local storage.
* **`domain_restricted` access needs authorized domains** (#7374): Saving `server.auth.user_access_mode: domain_restricted` with an empty `server.auth.authorized_domains` is refused with `422`. Saves that would lock out other active administrators return a warning, which gives a count but no names.
* **Invalid runtime entry keys are refused** (#7373): Settings writes that include unknown keys in a runtime entry are refused with an error naming the bad keys, instead of being written and silently ignored.

## 🚀 Features
* **Native telemetry and fuller hooks for the `antigravity` harness** (#7382, #7380, #7379, #7385, #7386, #7389, #7378, #7398): With the Antigravity CLI (`agy`) 1.5.31 or later, the `antigravity` harness exports native OpenTelemetry and derives usage from it. Its hooks now cover session start, carry richer event fields and detect when the agent is waiting on a question. Subagent events are kept separate, and a fully idle stop counts as having no background work. Hooks are now provisioned to `~/.gemini/config/hooks.json` instead of the workspace, and concurrent tool-call spans are correlated. `GOOGLE_CLOUD_QUOTA_PROJECT` is passed through, and the Hub logs GCP token refusals that happen early.
* **Typed agent facts in trigger rules** (#7366): Trigger rules for agent lifecycle events can match on typed `event.agent.*` facts in a dedicated `trigger_agent` rule environment, which System One can also use.
* **Graphical artifact review editor graduated** (#7372): The graphical review editor, with its Graphical and Source views, is now the only Markdown review UI. The `web.artifact_review_editor` experiment is retired.
* **Whole-palette branding** (#7395, #7402): Branding can derive an entire color palette from one choice (`palette_mode`). The web UI adds presets, a light and dark preview, and markers showing which colors are derived and which are overridden.
* **Active storage backend in health and doctor** (#7393, #7392): The unauthenticated `/healthz` reports only the storage provider. The admin health summary and `scion doctor` show the provider, bucket and prefix. S3-compatible storage now supports chunked chat attachments.
* **Larger default desktop UI** (#7397): On desktop screens with a mouse or trackpad, the web UI now renders at 110% scale by default.
* **Gemini Decision 2 for System One** (#7390): System One supports the `gemini-decision-2` model, including batches of up to 16 questions.
* **GitHub trigger readiness and agent read access** (#7360, #7388): GitHub trigger readiness lists missing optional events and permissions, and authoring shows non-blocking warnings for them. Agents can read a redacted `scion trigger github status`.
* **Hook-based readiness for the `pi` harness** (#7369): The `pi` harness signals readiness through a hook instead of a fixed delay.
* **Helm disruption budgets and Hub NetworkPolicy** (#7330): Hub and relay PodDisruptionBudgets now default to `auto`, which enables them when more than one replica runs. The `scion-hub` chart adds an opt-in Hub NetworkPolicy, standardizes `scion.dev` annotations and fixes its notes and environment docs. *(Contributor: moficodes)*

## 🔒 Security
* **Signed transfers don't follow redirects** (#7412, #7411): File transfers and the Runtime Broker's signed-URL client no longer follow HTTP redirects. A redirect now fails the transfer.
* **Personal emails removed from operational logs and more mutations audited** (#7401, #7404, #7409): Boundary operational logs use opaque IDs instead of personal emails. Mutations and invites that were missing audit records are now audited, and background agent deletion records its credential revocation under the system actor.
* **Workspace migration hardening** (#7405, #7394): Workspace migration responses redact error details and omit the lease owner. Default branch names are validated, and admin resolves are audited. Lease fencing, store compare-and-swap checks and reconciler bounds are tightened.

## 🐛 Fixes
* **Clear failure when the Hub hostname can't resolve** (#7370): `sciontool` init fails fast with a clear message when the Hub hostname doesn't exist. The check is skipped when traffic goes through a proxy.
* **GitHub CI trigger messages link the check suite** (#7367): `github.ci_completed` events now carry a check suite URL, so preset messages no longer show an empty link.
* **Web UI fixes** (#7391, #7381): The selected "Other" option in decisions is readable in dark mode. The admin user list sorts by displayed name, ignoring case.
