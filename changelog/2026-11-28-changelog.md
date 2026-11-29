# Release Notes (2026-11-28)

This day added an experimental MCP server on the Hub, resumable chunked uploads up to 1 GiB, opt-in agent trajectory capture and token budgets, and a top-level `scion login`. It also upgraded the Substrate runtime to v1.0.0, isolated execution-container identities, and made chat load only Hub-served images.

## ⚠️ BREAKING CHANGES
* **Required skills fail closed without a skills directory** (#5840): Creating an agent that needs skills now fails with `install_failed` when its harness (other than `shell`) has no `skills_dir` configured, instead of starting without them. The error says how to fix the harness config.
* **Shell-form `generic` tasks need a task to resume** (#5857): `scion resume` without an explicit task is refused for a `generic` harness that runs a shell-form command, and a fresh start with neither a task nor a command string is refused too.
* **Chat shows only Hub-served images** (#5815): Images in chat Markdown load only when the Hub serves them. External image links no longer render inline.

## 🚀 Features
* **MCP server on the Hub (experimental)** (#5824): Behind `hub.mcp_server`, the Hub runs an embedded MCP listener that authenticates with user access tokens and offers `send_message` and `read_messages` tools.
* **Resumable chunked uploads** (#5811, #5841, #5884): Behind `hub.large_uploads`, workspace, shared-directory and chat attachment uploads are sent in resumable chunks, up to 1 GiB for chat attachments, and work across HA replicas. Workspace files default to a 50 MiB limit.
* **Agent trajectory capture (experimental)** (#5784, #5825, #5804, #5853): Behind `tokenomics.trajectory_capture`, harness trajectories can be captured. Admins control the capture policy and can lock project opt-outs, agents show a visible capture notice, and the Agent Trajectory tab lists and downloads segments. Reading them requires the new `project.trajectory.read` permission, which project owners and admins hold.
* **Token budgets (experimental)** (#5805, #5842, #5838, #5881, #5893): Behind `tokenomics.token_budgets`, raw-token budgets can cap use per project, billing user, user within a project and pooled user groups, with an admission check at agent start, a policy for unmeasured harnesses, override APIs and admin and user budget pages in the web UI.
* **`scion login`** (#5826): `scion login` is a top-level shortcut for `scion hub auth login`, and execution containers suggest it at first login.
* **Substrate runtime v1.0.0** (#5629): The `substrate` runtime is upgraded to Substrate v1.0.0, with dynamic TLS and mTLS to the router. *(Contributor: aalzo)*
* **Project GitHub settings** (#5875, #5883, #5898): `scion project github status`, `bind` and `unbind` manage a project's GitHub connection, and the project has a GitHub page with Connection and Agent access tabs.
* **Agent and artifact updates** (#5856, #5861, #5850): Agent pages show when an agent was last reincarnated, show labels in the header, and offer a reincarnate choice dialog. When a child agent is deleted, its artifacts pass to its nearest live ancestor. Admins can edit artifact settings in the server config UI.
* **Integrations** (#5769, #5770, #5738, #5803): The `gemini-cli` harness provisions universal `mcp_servers` entries, Slack account linking works end to end with a profile page, and the `copilot` harness installs its CLI from npm. *(Contributors: ernani, miller79)* The Teams and Google Chat plugins use the new conversation contract.
* **Other experimental work** (#5813, #5819, #5831, #5823, #5873, #5886, #5808, #5833, #5810, #5871, #5890, #5892, #5812, #5846, #5877): Triggers can notify on failure, author multiple actions in the web UI and derive untrusted variables on the Hub. Message policies gain ordered rule chains. System One instance discovery has read-only APIs and a model picker. Trajectory contract types and the unified GitHub fetcher progressed.

## 🔒 Security
* **Execution-container isolation** (#5818, #5830, #5835): Execution containers separate the agent identity in PID 1 from the user workload, keep the runtime token and Scion control variables away from the workload, and cap their token scopes.
* **Other hardening** (#5807, #5828, #5800, #5848, #5809, #5859, #5837): Agent-port routes apply the sandbox page policy to every Hub response. `gh://` skills download with a read-only token scoped to the resolving credential. JSON request bodies have a default size limit, and upload manifests, logout and broadcast bodies are capped. Group conversation messages from agents validate their thread ID.

## 🐛 Fixes
* **Messaging** (#5870, #5878, #5868, #5874): Direct messages are no longer dropped when waking the agent takes longer than the CLI timeout. Hub-to-broker message text is sent once, without HTML escaping. Conversation commands resolve `@agent` references. All download links force a download.
* **Smaller fixes** (#5816, #5817, #5839, #5879, #5855, #5834, #5872): Project-storage roots get a scoped git `safe.directory`. Project storage health warns about agent UID/GID mismatches. Resumed agents refresh their last activity, and stale agent messages clear when an agent starts running. The filter box applies only on Enter, blur or clear. Plugin discovery ignores backup files and invalid plugin names.
