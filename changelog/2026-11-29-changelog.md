# Release Notes (2026-11-29)

This day expanded the experimental MCP server with messaging tools, events and a standalone mode, made `scion server migrate` copy a whole SQLite Hub into Postgres, and showed agents their real CPU and memory limits. It also hardened request handling across the Hub, let agents relabel the agents they created, and continued the GitHub App, message-policy and trajectory work.

## ⚠️ BREAKING CHANGES
* **The `hermes` harness can't take a starting prompt** (#5967, #5978): The `hermes` harness is pinned to `hermes-agent` 0.19.0, which has no interactive initial-prompt option, so starting it with a task or resuming it with a prompt is refused. Start it without a task and message it instead.
* **Downgrade floor raised to `nightly-20261201`** (#6022): The Hub refuses update targets older than `nightly-20261201`.

## 🚀 Features
* **MCP server grows up (experimental)** (#5903, #5948, #5990, #5949): Behind `hub.mcp_server`, the MCP server adds more messaging tools, resource templates, and events by poll or stream. It can run standalone against a remote Hub, and project visitors can use it. With MCP on, conversation watch also streams as Server-Sent Events.
* **Full SQLite-to-Postgres migration** (#5994, #6032, #6031, #5989): `scion server migrate` copies all Hub data from SQLite into Postgres, parents before children, with paging and guards. `scion-plugin-discord migrate` moves the Discord plugin's state the same way.
* **Agents see their real CPU and memory limits** (#5909): Docker and Podman agents get their effective CPU and memory limits in the environment and startup banner, since `nproc` and `free` report host totals inside a container.
* **Low-CPU background jobs count as live work** (#5921): A background job using a little CPU now keeps an agent from being marked stalled, within a runtime cap.
* **Agents can relabel their children** (#5885): An agent can update labels on agents it created directly, in the same project. It still can't change its own labels or anyone else's.
* **Clearer `scion resume`** (#5911): Resuming an agent that is already running returns success with a note, and agents in error or mid-transition get a specific explanation instead of a generic conflict.
* **Token budget enforcement (experimental)** (#5912, #5896): Under `tokenomics.token_budgets`, crossing 50%, 80% and 100% of a budget sends notifications, and a `suspend_and_pause` budget suspends agents when it runs out. `scion usage budgets` lists budgets and manages overrides.
* **Delete direct messages (experimental)** (#5900): Behind `hub.conversation_lifecycle`, `scion conversation delete` and the API soft-delete a native direct-message conversation for both people.
* **GitHub App updates** (#5916, #5941, #5958, #6020, #5998, #5959, #5983, #5985, #5975, #6006, #5906): Projects get a GitHub permissions editor in the web UI and CLI. Non-admins can connect the GitHub App. Agents can be given extra read-only repositories, including for `gh://` skills. GitHub automation (event cards, acknowledgement comments, commands, unmatched replies) is configurable in the web UI.
* **Message policy chains (experimental)** (#5937, #5920, #6022, #5988, #5980, #5923): Message policies can be ordered chains on every covered path, with per-step testing, shadow mode and a web chain editor. Messages to yourself are exempt.
* **Agent messaging preamble** (#6025): The first message delivered to an agent starts with a short scion-messaging preamble.
* **Other experimental work** (#5953, #5991, #5927, #5976, #5915, #5939, #5938, #5925, #5979, #5972, #5974, #5962, #5904, #5934, #5918): Triggers can use System One elements in match rules, and the Hub advertises which rule dialects it accepts. Trajectory capture gained a Claude converter, harvesting from brokers, snapshots and exports, and a slim converter image. Upload staging has a lifecycle rule.
* **Web UI** (#5919, #5730, #5984): Agent lists show how many agents match the filter, and agent pages put the status badges above the configuration. *(Contributor for #5730: miller79)*

## 🔒 Security
* **Authorize before reading request bodies** (#5913, #5926, #5943, #5832, #5970): URL-scoped handlers across decisions, delegation, OIDC and other routes check authorization before reading the body, and the last unbounded decoders are capped. Agent tokens need `project:read` on the remaining project read routes.
* **Dev sign-in links need a confirm step** (#5986): In dev auth mode, the browser sign-in link must be confirmed, so link previews can't use it up.
* **Other hardening** (#5947, #5981, #6042, #5935, #5969, #5982, #5954): Public-route and maintenance-mode checks normalize request paths. The per-IP rate limiter groups IPv6 addresses by /64. Clone credential setup scrubs its environment. CLI output from Hub-supplied GitHub values is sanitized. GitHub trigger refs and push subjects are escaped and hashed more strongly.

## 🐛 Fixes
* **Podman and brokers** (#5681, #6014, #5955): Single-UID rootless Podman and host loopback routing work. A joining broker drops local-only profiles and uses its global settings. A foreign-owned Agent home that fails to delete is repaired, and the cause is reported. *(Contributor for #5681: ernani)*
* **Smaller fixes** (#5928, #5902, #6002, #5996, #6005, #5995, #5952, #5956, #5940, #5924): Cross-replica message dispatch goes through the broker channel. The combined web server forwards GitHub App setup. The CLI respects each Hub's transport setting. `max_duration` is parsed the same way everywhere. Inline slash commands are escaped for the `antigravity` harness. SQLite lock upgrades in artifact cleanup are avoided.
