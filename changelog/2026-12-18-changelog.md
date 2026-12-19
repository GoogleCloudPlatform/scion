# Release Notes (2026-12-18)

This day's changes shipped `v0.5.0-preview.2`. They also added AWS Bedrock authentication for the `claude` harness, a live setting for where Agent homes are stored on Kubernetes, MCP server configuration in the web UI, a `react` action for chat triggers, and more Telegram features. Reincarnating an agent on a converted flat Runtime Broker no longer fails on a leftover runtime profile.

## 🚀 Features
* **`v0.5.0-preview.2` released** (#7477): The preview channel now points to `v0.5.0-preview.2`.
* **AWS Bedrock auth for the `claude` harness** (#7371): The `claude` harness supports the `bedrock` auth type, using `AWS_BEARER_TOKEN_BEDROCK` and `AWS_REGION` (or `AWS_DEFAULT_REGION`). It is available alongside `vertex-ai` in the CLI, the Hub, the runtimes and the web UI. *(Contributor: ernani)*
* **Live Agent home storage setting** (#7487, #7488, #7486): Hub admins can choose where Agent homes are stored on Kubernetes with the new `home_storage` operational setting, from the **Data & Storage** card in Admin Server Config. It takes effect on the next agent create, start or restart, and also applies when agents move to Kubernetes. NFS Agent homes still require the `hub.k8s_nfs_home` experiment. The Experiments page warns when that experiment is on but brokers report non-NFS Agent homes.
* **MCP servers in the web UI** (#7476, #7480, #7467, #7469): Agent create, edit and detail views can configure an agent's `mcp_servers`, and each entry can be disabled. Disabled servers are filtered out at runtime and aren't offered for OAuth sign-in. The `hub.mcp_client_auth` experiment now supports any eligible MCP server, not just the original auth probe, with server discovery and a multi-server picker. Admin Server Config exposes the `server.mcp` settings and static OAuth clients.
* **`react` action for chat triggers** (#7490): A chat trigger can add an emoji reaction on behalf of the addressed agents when a human message matches (`--action react --emoji <emoji>`). Rules can match on who a message is addressed to. Creating `react` triggers requires the `trigger.react_as_agent` permission, which project owners, project admins and Hub admins hold.
* **Telegram `/restart` and quoted replies** (#6673, #7375): `/restart <agent>` in a linked group, or `/restart <project> <agent>` in a direct message, restarts an agent with your own permissions and keeps its workspace. *(Contributor: c0cs)* Replies and quotes in Telegram now reach the agent with the quoted context. *(Contributor: ernani)*
* **Persistent HTML review feedback** (#7485): HTML artifact reviews keep feedback across sessions and offer an expanded layout.
* **Broker plugins in starter Hub deploys** (#7362): The starter Hub deploy script builds and installs the Telegram, Discord, Slack and Teams broker plugins. *(Contributor: ernani)*

## 🔒 Security
* **DNS egress limited to configured nameservers** (#7358): The agent container firewall allows IPv4 DNS only to the nameservers in its `resolv.conf`, so other UDP port-53 services can no longer bypass the egress allowlist. *(Contributor: ernani)*
* **Stricter Kubernetes namespace guard** (#7290): Namespace lookups across all namespaces now resolve project-scoped pods correctly and report errors such as RBAC refusals instead of silently falling back to the default namespace. *(Contributor: ernani)*
* **Security policy published** (#7355): The repository now has a security policy with a reporting channel and the list of supported versions. *(Contributor: ernani)*

## 🐛 Fixes
* **Reincarnation on converted flat brokers** (#7481): Reincarnating an agent in place on a Runtime Broker that was converted to a flat broker now drops the agent's stored legacy runtime profile with a warning, instead of failing with `422 runtime_profile_unsupported`.
* **Agent Cloud Logs viewer** (#7458): The log viewer shows an empty state when there are no entries instead of erroring, and it finds OpenTelemetry log entries labeled `scion.agent.id` and `scion.broker.id`. *(Contributor: carlosmscabral)*
* **Long text fields scroll** (#7364): Auto-resizing text fields in the web UI are capped in height and scroll vertically. *(Contributor: ernani)*
