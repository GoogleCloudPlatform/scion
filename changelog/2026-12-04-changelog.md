# Release Notes (2026-12-04)

This day removed project broadcast, dropped the old message thread ID column (raising the downgrade floor), and queued messages for suspended agents instead of failing them. It also delivered Jira credentials and a Jira MCP server to agents, added pricing config export and import, and redesigned the project sidebar.

## ⚠️ BREAKING CHANGES
* **Project broadcast is removed** (#6527, #6535): `scion broadcast`, the project broadcast API route, its broker relay and its web controls are gone. Message agents directly or post in a project conversation instead.
* **Downgrade floor raised to `nightly-20261205`** (#6540): The `messages.thread_id` column and its indexes are dropped, so the Hub refuses update targets older than `nightly-20261205`.
* **Legacy workspace fallbacks are retired** (#6604): Workspace marker files, the old Hub shadow notice, the legacy non-git project directory check and sibling `.scion_worktrees` fallback paths are removed. In-container CLI context comes from `SCION_PROJECT_ID` and `~/.scion/context.yaml`.

## 🚀 Features
* **Messages to suspended agents wait for resume** (#6537, #6526, #6542): A message sent without `--wake` to an agent that a user, its creator or a budget suspended is now queued durably and delivered when the agent resumes, instead of failing. Wake payloads are stored durably while the agent gets ready.
* **Jira for agents (experimental)** (#6531, #6549, #6572, #6556): Under `hub.jira_integration`, dispatched agents receive Jira credentials and a `scion-jira` Rovo MCP server, can refresh their token with `sciontool jira token`, and get a Jira platform skill. Admins get a health sweep and operator docs.
* **Pricing config export and import (experimental)** (#6519, #6524, #6564): Pricing settings can be exported and imported in a portable v1 format from the API, CLI or the admin pricing page.
* **Redesigned navigation** (#6575, #6558): Inside a project, the sidebar shows project sections and the project header holds only actions. The Dashboard is now Home. Chat density is a drop-down, with a larger default on mobile.
* **Stuck-agent detection** (#6530, #6538): Blocked Claude agents are woken when a background process exits. Sessions that collapse into repeated tokens are detected and reported.
* **CLI improvements** (#6548, #6593, #6561, #6565): `scion start` never exits successfully without a running or accepted agent, along with fixes to `list`, `version` and `message`. Conversation commands accept unique ID prefixes and explain hidden conversations. `--command-request` works in a 1:1 DM without `--approver`, and `--attach` works with decision prompts.
* **Artifact review editing** (#6551, #6559): The review editor lets you edit outside marked changes, flags those edits and can revert them. Artifact pages link agent owners.
* **GitHub App documentation** (#6546, #6563): Admin, trigger and contributor guides cover the revamped GitHub App.

## 🐛 Fixes
* **Agent lifecycle** (#6539, #6543, #6541, #6584, #6597, #6237): Failed message flushes are held when a container stops, and stalled auto-suspend is coordinated. Reconcile-driven restarts apply inline config. Waiting-for-input notices are deduplicated per period. A stale Kubernetes pod in an old namespace is stopped on start. Agent homes on NFS Hubs are repaired on delete. *(Contributor for #6237: miller79)*
* **Smaller fixes** (#6525, #6533, #6591, #6595, #6573, #6576, #6436, #6566, #6567, #6557, #6602): Superseded event streams close promptly. GCP 403 errors are classified with safe hints. Minted GCP service accounts are cleaned up if saving them fails. Brokers can read user-scoped templates for their agents. Loopback OTLP intake is decoupled from cloud export. Resume notices mention suspension and the `/tmp` reset. *(Contributor for #6436: amenegola)*
