---
title: MCP Client Auth (Experimental)
description: Authorize a Claude Code agent against an eligible OAuth-protected streamable-HTTP MCP server through a private Hub review view and preserved loopback tunnel.
---

Scion's experimental **MCP Client Auth** workflow lets an agent's human creator sign in to an OAuth-protected Model Context Protocol (MCP) server outside the model conversation transcript. Native Claude Code owns OAuth discovery, PKCE, state validation, token exchange, and credential storage inside the agent container, while Scion runs a private login process, presents a creator-only review page, and verifies authenticated MCP access.

:::caution[Experimental & bounded v1 scope]
This feature is gated behind the default-off `hub.mcp_client_auth` [experiment](/scion/reference/experiments/). While it is off, all `/api/v1/agents/{id}/mcp-auth/*` endpoints answer `404` and the `/agents/<id>/mcp-auth` page is hidden.

The v1 slice supports only:

- **Dedicated human-created agents** where the signed-in human caller is the agent's creator (`CreatedBy`) and holds `agent.attach` permission. Shared multi-user agents, agent-created agents, and visitor sessions are unsupported.
- **Docker runtime** with **Claude Code `2.1.332 <= v < 3.0.0`**.
- **Any eligible `streamable-http` MCP server** configured on the agent (via template `scion-agent.yaml` or inline `mcp_servers`) that is enabled (`disabled` is `false` or omitted), with `global` scope (or omitted scope, which defaults to `global`), a valid `https://` URL (or loopback `http://`), and no static `Authorization` header. Disabled entries are excluded from OAuth discovery, and `stdio`, `sse`, and `project`-scoped servers are surfaced as ineligible.

**Explicitly excluded in v1:** user-profile credential reuse across agents, general template-time credential setup or storage, browser-only Hub HTTPS callbacks, clipboard/paste-back relays, automatic task continuation, automatic agent restarts, `project`-scoped MCP servers, and non-Docker or non-Claude harnesses.
:::

## Prerequisites

1. **Enable the experiment** on the Hub (requires `hub.experiments.update`):

   ```bash
   scion hub experiments enable hub.mcp_client_auth
   ```

   Or toggle **MCP client auth** (`hub.mcp_client_auth`) under **Admin → Operations Settings → Experiments**.

2. **Install the Scion CLI on the browser's workstation.** This compatibility route requires a local `scion tunnel` on the machine running your browser so `http://localhost:<N>/callback` reaches the agent container's loopback callback listener.

3. **Provision a dedicated Claude Code agent** on a Docker Runtime Broker with one or more eligible, enabled `streamable-http` MCP servers configured in the agent's template (`scion-agent.yaml`) or inline `mcp_servers` configuration (valid `https://` or loopback `http://` URL, `global` scope, no static `Authorization` header, and not `disabled: true`). Inline entries override same-named template entries (including disabling a template server with `disabled: true`).

## 1. Configure an Eligible MCP Server

Configure the OAuth-protected MCP server on your agent using either a template (`scion-agent.yaml`), inline agent configuration (`mcp_servers`), or the **MCP Servers** editor in the Web Dashboard (**Agent Create** / **Agent Edit** forms, and viewed in the **MCP Servers** card on the **Agent Detail** page). Servers that support RFC 7591 Dynamic Client Registration (DCR) or Client ID Metadata Documents (CIMD) — such as Scion's own Hub MCP server — work out of the box with Claude Code's OS-assigned ephemeral loopback callback port.

```yaml
mcp_servers:
  scion-hub:
    transport: streamable-http
    scope: global
    url: https://<hub-host>/mcp
```

- **Ephemeral callback ports (default):** When you click **Connect**, native Claude Code binds an OS-assigned ephemeral loopback port and advertises `http://localhost:<port>/callback`. Scion captures the live `callback_port` from the login session once the attempt enters `awaiting_authorization`.
- **Pre-registered fixed-port servers (optional):** If an authorization server requires a pre-registered client ID and fixed loopback callback port (for example, the `auth-probe` test fixture), register it inside the agent container with `claude mcp add --scope user --transport http --callback-port <port> --client-id <id> <name> https://<target-host>/mcp` and keep the URL aligned with the agent's Hub `mcp_servers` configuration. Claude Code still binds that port and reports it in `awaiting_authorization`.
- If the Hub configuration is ineligible (for example, `stdio`, `project` scope, invalid URL, or a static `Authorization` header), Connect fails with `configuration_mismatch`.
- Do not store OAuth client secrets or user credentials in templates or shared profiles; credentials remain inside the dedicated agent's native home directory.

## 2. Authorize and Verify in the Private Review View

Open the private review view from any of these entry points (all gated behind `hub.mcp_client_auth`):

- The **MCP Authorization** (`shield-lock`) button in the agent's chat header toolbar (DMs and threads with a default agent).
- The **MCP Authorization** item in an agent's chat context menu.
- The **MCP Auth** button in the agent detail page header.
- Directly at `/agents/<id>/mcp-auth`, or deep-linked to a specific configured server with `/agents/<id>/mcp-auth?server=<name>`.

Chat messages, thread metadata, and shared logs never contain the OAuth authorization URL, callback code, PKCE verifier, or access token.

1. **Select a configured server.** The review page discovers the agent's effective MCP servers (`GET /api/v1/agents/{id}/mcp-auth/servers`, merging template and inline config without exposing headers, env, command, or args) and displays a **Configured MCP servers** selector showing each server's source (`template` or `inline`), eligibility status, and latest attempt badge. Ineligible servers explain why they cannot be authorized here (for example, unsupported transport, `project` scope, or static `Authorization` header). Deep-linking with `?server=<name>` pre-selects that server; otherwise Scion automatically selects an active attempt or the sole eligible server.
2. **Review the summary** (configured server, server URL, requesting agent, authorization destination, and requested scope—unknown values display as `Unknown`, never invented).
3. Click **Connect** to start a private native login process (`claude mcp login <server> --no-browser`) outside the model transcript.
4. **Start the local loopback tunnel using the live callback port.** Once the attempt enters `awaiting_authorization`, native Claude Code reports its bound loopback `callback_port` and the review page displays the exact copyable command above **Open authorization**:

   ```bash
   scion tunnel <agent> --port <callback_port> --local-port <callback_port>
   ```

   Run this command on the workstation running your browser before clicking **Open authorization** (see [Port Forwarding & Auto-Expose](/scion/hosted/user/port-forwarding/#tunnels-from-your-machine-scion-tunnel)).

   :::note[Loopback resolution]
   `localhost` on the machine running your browser must resolve to and reach the local `scion tunnel` listener on `<callback_port>`, or the OAuth redirect callback will fail. Keep the tunnel open until authorization completes.
   :::

5. Click **Open authorization** to open the authorization server in a new tab (`noopener,noreferrer`). The URL is served transiently from Runtime Broker memory (`Cache-Control: no-store`, `Referrer-Policy: no-referrer`) and is never persisted.
6. Complete sign-in and consent at the authorization server. Your browser redirects to `http://localhost:<callback_port>/callback` through `scion tunnel`.
7. **Account connected (`authorized`) is not `ready`.** When native login exits, the page transitions to **Account connected** (`authorized`). Click **Check connection** to run a private authenticated native health check (`claude mcp get <server>`). Only a verified protected MCP initialization transitions the attempt to **Ready** (`ready`).
8. **Continue manually in chat.** Reaching **Ready** never sends a chat message or resumes a task automatically. Click **Continue in chat** to return to the chat composer with a generic non-secret suggested prompt ready for you to review and send. If an already-running conversational session does not pick up the new connection, restart the agent explicitly and run a fresh connection check.

### Reload, Cancel, and Retry

- **Page reload:** Reloading `/agents/<id>/mcp-auth` (with or without `?server=<name>` or `?attempt=<attempt_id>`) queries the Hub for your creator-owned configured servers and current attempt (`GET /api/v1/agents/{id}/mcp-auth/servers` and `GET /api/v1/agents/{id}/mcp-auth/attempts`) and restores state without silently starting a second login (or displays an explicit error state if listing fails).
- **Cancel / Cancel & retry:** Active attempts expose explicit **Cancel** and **Cancel & retry** actions backed by compare-and-swap (`expected_version`). Cancelling terminates the container-side login process and preserves attempt history rather than deleting rows.

## 3. Fresh Check of Previously Verified Sessions

A `ready` attempt is bounded by `expires_at` and is never an enduring credential grant:

- Once `expires_at` elapses, the review page displays **Previously verified; check again** instead of **Ready**.
- Click **Check connection again** (or **Check existing connection** when reopening the page) to create a `check`-mode attempt. This runs the native authenticated health check without starting an implicit OAuth consent flow.
- If the native session is still valid, the new attempt reaches **Ready**. If the token expired or was revoked, the attempt fails with `login_required` so you can explicitly click **Retry connection** to sign in again.

## 4. Test-Branch Run and Access Path

When validating on a test branch before opening a PR:

1. Build and deploy the exact test-branch SHA with embedded web assets (`web/dist/client`) and enable `hub.mcp_client_auth` on the test Hub.
2. Configure an eligible `streamable-http` OAuth MCP server on a dedicated human-created Claude Code (`2.1.332 <= v < 3.0.0`) Docker agent—either a DCR/CIMD server such as the Hub's own MCP server, or the optional self-hosted OAuth 2.1 + `auth-probe` test fixture from `hack/mcp-auth-fixture` behind an HTTPS endpoint reachable from both the browser and the agent container.
3. Sign in to the test Hub Web UI as the agent's creator, navigate to `/agents/<id>/mcp-auth` (or `/agents/<id>/mcp-auth?server=<name>`, or open it from the agent's chat/detail view), select the target server, and click **Connect**.
4. Once `awaiting_authorization` displays the live `callback_port`, run `scion tunnel <agent> --port <callback_port> --local-port <callback_port>` on the reviewer workstation.
5. Complete **Open authorization → Check connection**, and then manually send a tool request from chat to verify end-to-end authenticated MCP access.
