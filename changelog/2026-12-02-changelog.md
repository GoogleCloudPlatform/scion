# Release Notes (2026-12-02)

This day added emoji reactions in chat, reorganized the admin UI into Monitoring, Access Settings and grouped navigation, and added support for GitLab, Azure DevOps and Bitbucket skill URIs. It also added pricing data for usage, an opt-in for agent identity tokens, federated workloads from CI, and a long run of reliability fixes across the Runtime Broker, scheduler, triggers and web live updates.

## ⚠️ BREAKING CHANGES
* **Helm refuses unverifiable Hub images when relay TLS is on** (#6375): With Conduit internal TLS enabled, a Hub image tag that isn't a version, such as `latest`, fails the Helm render unless you set `conduit.internalTls.allowUnverifiedImage`.

## 🚀 Features
* **Emoji reactions in chat** (#6273, #6323, #6325, #6352, #6365, #6392): People and agents can react to chat messages with emoji, with live updates, rate limits and accessibility support. `scion conversation react` and `scion conversation reactions` work from the CLI, and the person who wrote a message is notified about reactions.
* **Reorganized admin UI** (#6284, #6385, #6380, #6395): Health, Metrics and Diagnostics are combined into a Monitoring page. Access settings have their own page. The admin sidebar is grouped, with a new Directory view, and Server Config is regrouped into five tabs.
* **Skills from GitLab, Azure DevOps and Bitbucket (experimental)** (#6349, #6391): Under `scm.multi_provider`, skills can be referenced as `gl://`, `ado://` and `bb://`, resolved by the broker with the right credentials. The web UI lists providers and manages Git access tokens.
* **Agent identity tokens opt-in** (#6339): `server.oidc.agent_identity_tokens: true` gives agents above the `none` role the scope to request OIDC identity tokens. No agent role included it before. *(Contributor: amenegola)*
* **Federated workloads from CI (experimental)** (#6359, #6319, #6387): CI systems can link workloads with OIDC tokens, including service-account tokens without an email. Peer-Hub agents can be federated workloads, and admins can list federated workloads.
* **Pricing and usage export (experimental)** (#6309, #6432, #6327, #6361, #6386, #6321, #6337, #6345, #6358): Behind `tokenomics.pricing`, the Hub has model pricing derived from LiteLLM, with admin overrides and aliases. Usage and lifecycle events can be exported to GCS and loaded into BigQuery, with priced usage views, and usage can optionally be forwarded to Cloud Logging.
* **Model size aliases set thinking levels** (#6412): When a harness tells its size aliases apart by thinking level rather than by model, as the `antigravity` harness does for `large` and `extra-large`, the alias now sets the agent's thinking level on create, edit and reincarnate.
* **Message details include attachments** (#6379, #6367): `scion message get` and `GET /api/v1/messages/{id}` include attachments, and attachment-only messages are copied to mentioned agents.
* **Project template bundles (experimental)** (#6304, #6383, #6425): Bundle export and import let you choose templates, handle conflicts and acknowledgements, and validate a bundle offline from the CLI.
* **Smaller additions** (#6376, #6369, #6333, #6347, #6315, #6330, #6331, #6423, #6292): The Reincarnate dialog accepts custom instructions. `GET /api/v1/auth/me` reports the credential kind and scope. Pre-update database snapshots run alongside the download. Health flags chat plugins whose minimum Scion version isn't met. Local skills record their content hash and provenance. Expired HTML artifact previews offer a reload. The Triggers page lists every source's entry points.
* **Other experimental work** (#6230, #6398, #6311, #6312, #6366, #6381): Jira gains an Atlassian service-account pool. Agents can propose trigger rules for approval. Usage attribution and trajectory custody holds were extended.

## 🔒 Security
* **More panic redaction and bounded logs** (#6287, #6305, #6326, #6363): Recovered panic values are redacted in the CLI, durable queue, messaging, sciontool and broker logs. Message content and metadata in structured logs are length-bounded.

## 🐛 Fixes
* **Runtime Broker and connections** (#6303, #6306, #6301, #6324, #6406, #6411, #6322): Launch draining, keepalive stops, control-channel close and disconnect handling no longer hang or leak. Broker subscriptions survive a transient error, and terminal clients close cleanly.
* **Scheduler, triggers and state** (#6314, #6318, #6317, #6334, #6340, #6390, #6399, #6354, #6389): Scheduler cancellations, stops and recurring runs are handled correctly across context cancellation. Trigger fires no longer double-count, hot-loop or strand. Several stores close compare-and-set gaps. Held agents are excluded from heartbeat reconciliation and release their quota. Plain resumes keep gathered environment keys.
* **Web live updates** (#6401, #6402, #6422, #6378, #6397): Event-stream reconnects, reload timers and resyncs are fixed, colliding attachment names are deduplicated, and chunked uploads back off properly.
* **Smaller fixes** (#6372, #6373, #6332, #6355, #6350, #6393, #6414, #6416, #6419, #6424): The `antigravity` harness strips the effort suffix with `--effort` and drops a stale provider when leaving API-key auth. `scion message --wait` takes its duration with `=`. Trajectory-capturing deletes require brokers that support the capture hold. Decision retention keeps replacement chains. Auto-update and migration claims are more robust.
