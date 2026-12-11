# Release Notes (2026-12-09)

This day moved the `opencode` harness to OpenCode 2.x, added named one-shot schedule events and a fuller `scion schedule` listing, and showed which agent scopes a delegation chain withholds. It also added a permission selector to artifact access management and tightened GCP service account rules.

## ⚠️ BREAKING CHANGES
* **The `opencode` harness uses OpenCode 2.x** (#7056, #7057, #7065): The `opencode` harness image now pins `@opencode/cli` 2.5.0 instead of OpenCode 1.x, with updated launch, provisioning, plugin bridge and auth handling. An `auth-file` secret is imported with `opencode auth import --standalone`, so capture it again with `opencode auth export --standalone` from OpenCode 2.x. With Vertex AI and no model set, the harness defaults to `google-vertex/gemini-2.5-pro`.

## 🚀 Features
* **Named schedule events and a better schedule list** (#7058, #7046): `scion schedule create --name` labels a one-shot event, and `scion schedule cancel` accepts that name when it's unique. `scion schedule list` shows target and message-excerpt columns, filters with `--agent` and suggests how to cancel. Inside an agent, `scion schedule create` defaults `--agent` to the calling agent.
* **See withheld agent scopes** (#7000): An agent's details, `scion whoami` and the web UI show which optional scopes its delegation chain withholds.
* **Artifact access permissions** (#6996): The Manage access dialog has a permission selector (Can view, Can review, Can edit and, for managers, Can manage) that searches users across the Hub.
* **Smaller additions** (#7027, #7061, #7010, #7015, #7044, #7028, #7068, #7011): `scion doctor` reports agents with repeated not-ready streaks. Brokers report their host OS. Admins can take over a stale welcome claim. Artifact review notices go to the steward when the owning agent is deleted, and ownership transfers emit their own event. Starred conversations highlight the star icon. Trajectory capture supports OpenCode 2.x, and pricing gains a new snapshot with current model aliases.
* **Trigger revisions (experimental)** (#7023, #7036): Pausing, resuming and deleting triggers use `If-Match` compare-and-set, and rule-proposal approval is bound to the trigger's revision.

## 🔒 Security
* **GCP service account rules** (#7003, #7026): Hub-scoped GCP service accounts require an explicit system parent, and service account capabilities match what the endpoints enforce.
* **Other hardening** (#7004, #6999, #7051): Remaining URL display and logging sites use shared URL redaction. `agent-info.json` and its lock file are owned by the target user when written as root. OpenCode 2.x credential storage is excluded from trajectory snapshots.

## 🐛 Fixes
* **Notifications** (#7006, #7022, #7029, #7034): Repeated auto-wake failures back off and are surfaced. Each new quota-exhausted or error period sends a notice. Deleted agents send only their deletion notice. Auto-suspend notices include the activity and status before suspension.
* **Smaller fixes** (#6994, #6993, #7020, #7025, #7019, #7031, #7045, #7037, #7043, #7032, #7030, #7047, #7060, #7067): Brokers can read user-scoped harness configs for their agents. Choice fallbacks and agent Markdown convert correctly for chat bridges. `scion hub projects create` and `scion hub experiments` work outside a project, and CLI web links use the Hub's public URL. A message body of mentions followed by `-` reads stdin. Message sender and recipient are resolved unambiguously. The Hub warns when settings configure an ignored `shell` harness config, and recognizes official harness URLs as built-in.
