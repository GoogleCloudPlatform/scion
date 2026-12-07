# Release Notes (2026-12-05)

This day added a public ingress hostname for webhooks behind IAP or an auth proxy, remote URL imports for project bundles, and Jira and chat trigger sources. It also routed all `.scion` file access through a symlink-safe layer, retired the last Hub-less local project code, and changed project label edits to merge.

## ⚠️ BREAKING CHANGES
* **Project label edits merge instead of replacing** (#6616): `PATCH /api/v1/projects/{id}` now merges `labels` key by key (RFC 7396). Omitted keys keep their values, so to remove a label, send it with `null`. The default branch is editable in project settings.
* **Templates that would fail to start are refused on save** (#6641): Saving a template now runs the Runtime Broker's start preflight rules, so a template with fields that would break every start is refused when saved. Template sync and admin validation report the same findings.
* **Hub-less local project code is retired** (#6609, #6615): Local project discovery and orphan scanning, `state.yaml` sync tracking, container-writable `agent-info.json` fallbacks and non-git `.scion` file markers are removed.

## 🚀 Features
* **Public ingress for webhooks and OIDC** (#6632, #6637, #6638, #6647): `server.hub.public_ingress.url` serves a separate public hostname on the Hub's existing listener that allows only health, OIDC and webhook routes. This lets webhooks and OIDC discovery reach a Hub that otherwise sits behind IAP or an auth proxy. The Hub advertises this endpoint for webhooks and the OIDC `jwks_uri`. Helm, Terraform, Cloud Run public proxy mode and the starter hub support it.
* **Import project bundles from a URL (experimental)** (#6600): `scion project import` and the import API accept a remote URL (a GitHub bundle directory, other supported Git hosts, or an allowlisted archive) with an expected source commit.
* **Jira and chat triggers (experimental)** (#6592, #6629, #6605, #6650): Behind `hub.jira_triggers`, Jira webhooks can fire triggers, and the web UI has a Jira trigger editor with a field palette and issue links. Behind `hub.chat_triggers`, chat conversations can be a trigger source, using a typed v3 trigger environment. `scion trigger update` can edit GitHub comment rules.
* **Profile commands** (#6633): `scion resume`, `scion suspend` and `scion message` work under `--hub-profile`.
* **Web UI** (#6622, #6601, #6544, #6624): The chat rail's space menu has Mark all as read. Privileged viewers see a Kubernetes agent's GCP identity on its page. Agent message bubbles use more horizontal space, and mobile review toolbar buttons are larger touch targets.

## 🔒 Security
* **Symlink-safe `.scion` access** (#6606, #6631, #6634, #6598): All `.scion` file access in the Hub, Runtime Broker, agents, harnesses and `sciontool` goes through one symlink-safe file layer. `sciontool` writes environment files and hands off start commands more safely.

## 🐛 Fixes
* **Smaller fixes** (#6603, #6620, #6610, #6617, #6618, #6613, #6626, #6644, #6628, #6607): Agent logs honor the `tail` parameter and validate it. Projects can be fetched by UUID or slug. Idle notices no longer repeat a stale message. Conduit delivery avoids double redrives and duplicate message IDs. A missing harness binary fails clearly, and the shell environment is restored on a crash restart. Hub-proxied upload and download URLs honor the public URL's scheme. Template and harness-config lists filter by scope in the database.
