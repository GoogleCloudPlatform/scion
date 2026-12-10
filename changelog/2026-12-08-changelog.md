# Release Notes (2026-12-08)

This was mostly a hardening day: credentials are bound to their token subject, user access tokens work only for human accounts, and many path, delete and quota checks were tightened. It also retired profile time zones, added readiness diagnostics for agent panes, and made project names editable.

## ⚠️ BREAKING CHANGES
* **The profile `timezone` field is removed** (#6960): Sending `profiles.<name>.timezone` to `PUT /api/v1/admin/server-config`, even empty, is rejected with 422, and legacy values are now retired on SQLite Hubs too.
* **User access tokens are for human accounts only** (#6930): Validating a user access token now requires a human account, matching web sessions.
* **`sciontool init` fails if it can't match host IDs** (#6954): When `sciontool init` runs as root under a rootful runtime with `SCION_HOST_UID` and `SCION_HOST_GID` set, a failed uid/gid realignment now stops init instead of only warning.

## 🚀 Features
* **Agent pane readiness diagnostics** (#6969, #6985, #6967, #6959, #6980, #6987): Harnesses can declare diagnostics for their terminal pane, such as extra lines in the `antigravity` composer. Whitespace-only composer input is cleared automatically. Readiness diagnostics and per-agent readiness streaks appear in expiry and failure notices, including over Conduit and on exec failures.
* **Project settings** (#6939, #6941, #6921): Project names can be edited in Project Settings. In workstation mode, new projects default to a linked local directory. The profile Settings entry moves to the top with a gear icon.
* **Experimental additions** (#6992, #6986, #6908): Behind `hub.uat_secret_read_selector`, user access tokens can carry an opt-in `project:secret_read` selector, which is then required when creating a `full` agent from a token. Triggers carry a revision for compare-and-set updates. CSP report budgets are shared fairly across clients.
* **NFS homes on Helm and Terraform** (#6998): NFS-backed Agent homes no longer need the incomplete-phases gate, and Helm and Terraform support `homes: nfs`.

## 🔒 Security
* **Token and credential binding** (#6924, #6953, #6917): A recorded agent credential must match the token's subject on verification and refresh, including over Conduit. System-initiated starts enforce GCP service account rules. Attachment downloads check that the attachment belongs to the conversation.
* **Path and containment checks** (#6895, #6901, #6919, #6925, #6968, #6973, #6974, #6988): Shared-directory paths reject empty, `.` and `..` components. Workspace paths must be local. Broker deletes check trust and containment, and hosted workspace roots are validated per project. The harness provisioner resolves links, and the analytics outbox and workspace copies use no-follow file access.
* **Safer navigation and fetches** (#6907, #6911, #6997, #6979, #6944): CLI branding fetches and logos are limited to the Hub's origin. Web navigation from query parameters is limited to same-origin paths. Unauthenticated Microsoft Graph avatar URLs are filtered. Brokers return user-safe error messages.

## 🐛 Fixes
* **Quota and lifecycle** (#6918, #6927, #6938, #6983, #6940, #6933, #6897, #6937, #6949, #6942, #6956, #6976): Broker and project quota reconcile from the written phase. Cloning a project reserves the per-user project quota. Quota release on delete and rollback is atomic and conditional. Heartbeats can't overwrite a terminal phase. Empty provisioning runs are retired after a failed start. Default notifications include Stopped. Expired held-message notices name the recipient.
* **Smaller fixes** (#6958, #6962, #6965, #6928, #6906, #6909, #6922, #6952, #6989, #6991, #6975, #6881, #6910, #6829): `scion hub link` keeps the project ID in sync, and project ID markers are read and written strictly. Template and harness-config slugs are normalized. Server subcommands accept `--config`. The startup listener port 18381 is reserved. The Hub warns about invisible shared storage. The shell harness handles unauthenticated private clones. The `copilot` harness maps its tool-failure hook. Kubernetes waits for terminating pods. The default template no longer seeds a placeholder system prompt. Slack renders choice buttons. *(Contributor for #6829: carlosmscabral)*
