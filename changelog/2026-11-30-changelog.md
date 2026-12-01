# Release Notes (2026-11-30)

This day added conversation archiving and bulk cleanup, optional comments on decision answers, and template imports from GitLab, Bitbucket Cloud and Azure DevOps. It also finished the SQLite-to-Postgres migration tooling, capped Docker agent processes, and continued the Jira, message-policy, trajectory and MCP work.

## ⚠️ BREAKING CHANGES
* **Docker agents are capped at 4,096 processes** (#6017): Docker agent containers now run with `--pids-limit 4096`. Before, they inherited the host's limit, so a runaway process could exhaust the host. Very large parallel builds inside one agent may hit the cap. *(Contributor: miller79)*
* **Message policies are authored only as steps (experimental)** (#6101, #6146): Under `hub.message_policies`, policies must be written in the `steps[]` format. Older single-expression policies still apply but are read-only, flagged with `needs_reauthoring: true` until you rewrite them.

## 🚀 Features
* **Archive and clean up conversations (experimental)** (#5944, #6065, #6104, #6148): Under `hub.conversation_lifecycle`, conversations can be archived and unarchived, group conversations have lifecycle controls, and lists can filter by state. `scion conversation archive --inactive-days 90` archives or deletes in bulk, with `--dry-run`. The web UI has menus on DMs and threads, an archived view and a bulk cleanup dialog.
* **Comments on decision answers** (#5888, #6133, #6103, #6174): Single and set decision answers can include an optional comment, which shows in the decision log and the CLI and can be searched.
* **Templates from more Git hosts** (#6093, #6137, #6152): The Hub can import templates from private GitLab, Bitbucket Cloud and Azure DevOps repositories, as well as GitHub.
* **SQLite-to-Postgres migration finished** (#6059): `scion server migrate` checks its preconditions first, resets Postgres sequences, refuses a non-empty target, and offers `--json` output. Stop the source Hub and migrate into an empty database.
* **Substrate native suspend (experimental)** (#5887): Behind `hub.native_suspend`, suspending an agent on the `substrate` runtime checkpoints its memory, and resuming restores it. *(Contributor: aalzo)*
* **Sender time zone without pinning** (#6155): When your display time zone is Auto, messages to agents carry the time zone your browser detected, so agents can read the times you mention.
* **Jira integration (experimental)** (#6081, #6086): Behind `hub.jira_integration`, admins can configure a Jira site and webhook secret from the CLI, API or an Admin tab, and Jira webhooks are verified.
* **Safer settings edits** (#6084, #6098, #6163): Project defaults and project settings return a revision and accept `expected_revision`, so the web UI no longer overwrites someone else's change. Role bindings can be replaced atomically.
* **Other experimental work** (#6105, #6118, #6067, #6124, #6167, #6085, #6077, #6046, #6079, #6080, #6082, #6117, #6158, #6092, #6114, #6131): Triggers can be simulated as a dry run, with an Explain view. Message-policy chains can include System One judgment steps. MCP gains an inbox-wide message stream. Trajectory converters were added for the `gemini-cli`, `muse-code`, `codex`, `pi` and `antigravity` harnesses. Broker plugins can declare their conversation surface, and projects can allowlist System One instances.
* **Harness updates** (#6069, #6170, #6019, #6026): The `codex` harness maps MCP `${VAR}` headers to its bearer-token and header settings. The `gemini-cli` harness allows workspace environment variables and keeps the model name's case. The `claude` and `copilot` harnesses no longer start a D-Bus session. *(Contributor for #6019, #6026: miller79)*

## 🔒 Security
* **Panic and error hygiene** (#6183, #6096, #6048, #6049): Recovered panic values are redacted in logs. Authorization lookup errors are marked indeterminate instead of being treated as a decision. The access-constraint list cursor binds its sort settings.

## 🐛 Fixes
* **Restarts and shutdown** (#6165, #6149, #6054, #6113, #6061): A restart stops if the old run fails to stop, and stops only the previous run. During shutdown the Hub refuses new messages with 503 but drains those already accepted. Postgres connection pools are capped and kept alive.
* **Smaller fixes** (#6039, #6050, #6125, #6175, #6128, #6123, #6120, #6143, #6083, #6047, #6066, #6106, #6173): Google Chat threads relay correctly, and decision prompts arrive as DMs. Dropped attachments are reported. Tunnels report an unreachable target port and suggest `--local-port` when the port is taken. The quick switcher lists threads first. Answering a decision no longer marks the conversation unread for you. Template reimports report rate limiting.
