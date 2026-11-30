---
title: MCP Client Auth (Experimental)
description: Authorize a Claude Code agent against a preregistered OAuth-protected MCP server through a private Hub review view and preserved loopback tunnel.
---

Scion's experimental **MCP Client Auth** workflow lets an agent's human creator sign in to an OAuth-protected Model Context Protocol (MCP) server outside the model conversation transcript. Native Claude Code owns OAuth discovery, PKCE, state validation, token exchange, and credential storage inside the agent container, while Scion runs a private login process, presents a creator-only review page, and verifies authenticated MCP access.

:::caution[Experimental & bounded v1 scope]
This feature is gated behind the default-off `hub.mcp_client_auth` [experiment](/scion/reference/experiments/). While it is off, all `/api/v1/agents/{id}/mcp-auth/*` endpoints answer `404` and the `/agents/<id>/mcp-auth` page is hidden.

The v1 slice supports only:

- **Dedicated human-created agents** where the signed-in human caller is the agent's creator (`CreatedBy`) and holds `agent.attach` permission. Shared multi-user agents, agent-created agents, and visitor sessions are unsupported.
- **Docker runtime** with the pinned **Claude Code 2.1.332** client image.
- **One approved streamable-HTTP server** (`auth-probe`) configured with no static `Authorization` header.

**Explicitly excluded in v1:** user-profile credential reuse across agents, general template-time credential setup or storage, browser-only Hub HTTPS callbacks, clipboard/paste-back relays, automatic task continuation, automatic agent restarts, and non-Docker or non-Claude harnesses.
:::

## Prerequisites

1. **Enable the experiment** on the Hub (requires `hub.experiments.update`):

   ```bash
   scion hub experiments enable hub.mcp_client_auth
   ```

   Or toggle **MCP client auth** (`hub.mcp_client_auth`) under **Admin → Server Config → Experiments**.

2. **Install the Scion CLI on the browser's workstation.** This compatibility route requires a local `scion tunnel` on the machine running your browser so `http://localhost:<N>/callback` reaches the agent container's loopback callback listener.

3. **Provision a dedicated Claude Code test agent** on a Docker Runtime Broker with the `auth-probe` streamable-HTTP MCP server configured in the agent's Hub configuration (matching URL, streamable-HTTP transport, and no static `Authorization` header).

## 1. Configure the Native Preregistered MCP Server

Inside the dedicated agent container, register the preregistered OAuth MCP server in Claude Code's **native user scope** with an explicit loopback callback port (for example `18541`) and preregistered client ID:

```bash
claude mcp add \
  --scope user \
  --transport http \
  --callback-port 18541 \
  --client-id scion-mcp-auth-test \
  auth-probe \
  https://<target-host>/mcp
```

- Set `--callback-port` on `claude mcp add`; Claude Code's `claude mcp login` subcommand does not accept `--callback-port`.
- Keep the server URL aligned with the agent's Hub `auth-probe` MCP server configuration. If the Hub configuration and native definition disagree, or if a static `Authorization` header is present, Connect fails with `configuration_mismatch`.
- Do not store OAuth client secrets or user credentials in templates or shared profiles; credentials remain inside the dedicated agent's native home directory.

## 2. Expose the Callback Port and Start the Preserved Loopback Tunnel

Native Claude Code binds a loopback listener on the configured callback port and advertises `http://localhost:<N>/callback` to the authorization server.

1. **Expose the callback port** from inside the agent container (see [Port Forwarding & Auto-Expose](/scion/hosted/user/port-forwarding/#tunnels-from-your-machine-scion-tunnel)):

   ```bash
   scion expose 18541
   ```

2. **Start the loopback tunnel** on the workstation running your browser before clicking **Connect**:

   ```bash
   scion tunnel <agent> --port 18541 --local-port 18541
   ```

:::note[Loopback resolution]
`localhost` on the machine running your browser must resolve to and reach the local `scion tunnel` listener on port `<N>`, or the OAuth redirect callback will fail. Keep the tunnel open until authorization completes.
:::

## 3. Authorize and Verify in the Private Review View

Open the private review view from any of these entry points (all gated behind `hub.mcp_client_auth`):

- The **MCP Authorization** (`shield-lock`) button in the agent's chat header toolbar (DMs and threads with a default agent).
- The **MCP Authorization** item in an agent's chat context menu.
- The **MCP Auth** button in the agent detail page header.
- Directly at `/agents/<id>/mcp-auth`.

Chat messages, thread metadata, and shared logs never contain the OAuth authorization URL, callback code, PKCE verifier, or access token.

1. **Review the summary** (configured server, server URL, requesting agent, authorization destination, and requested scope—unknown values display as `Unknown`, never invented) and verify your local tunnel command is running.
2. Click **Connect** to start a private native login process (`claude mcp login auth-probe --no-browser`) outside the model transcript.
3. Click **Open authorization** to open the authorization server in a new tab (`noopener,noreferrer`). The URL is served transiently from Runtime Broker memory (`Cache-Control: no-store`, `Referrer-Policy: no-referrer`) and is never persisted.
4. Complete sign-in and consent at the authorization server. Your browser redirects to `http://localhost:18541/callback` through `scion tunnel`.
5. **Account connected (`authorized`) is not `ready`.** When native login exits, the page transitions to **Account connected** (`authorized`). Click **Check connection** to run a private authenticated native health check (`claude mcp get auth-probe`). Only a verified protected MCP initialization transitions the attempt to **Ready** (`ready`).
6. **Continue manually in chat.** Reaching **Ready** never sends a chat message or resumes a task automatically. Click **Continue in chat** to return to the chat composer with a non-secret suggested prompt ready for you to review and send. If an already-running conversational session does not pick up the new connection, restart the agent explicitly and run a fresh connection check.

### Reload, Cancel, and Retry

- **Page reload:** Reloading `/agents/<id>/mcp-auth` queries the Hub for your creator-owned current attempt (`GET /api/v1/agents/{id}/mcp-auth/attempts`) and restores it without silently starting a second login (or displays an explicit error state if attempt listing fails).
- **Cancel / Cancel & retry:** Active attempts expose explicit **Cancel** and **Cancel & retry** actions backed by compare-and-swap (`expected_version`). Cancelling terminates the container-side login process and preserves attempt history rather than deleting rows.

## 4. Fresh Check of Previously Verified Sessions

A `ready` attempt is bounded by `expires_at` and is never an enduring credential grant:

- Once `expires_at` elapses, the review page displays **Previously verified; check again** instead of **Ready**.
- Click **Check connection again** (or **Check existing connection** when reopening the page) to create a `check`-mode attempt. This runs the native authenticated health check without starting an implicit OAuth consent flow.
- If the native session is still valid, the new attempt reaches **Ready**. If the token expired or was revoked, the attempt fails with `login_required` so you can explicitly click **Retry connection** to sign in again.

## 5. Test-Branch Run and Access Path

When validating on a test branch before opening a PR:

1. Build and deploy the exact test-branch SHA with embedded web assets (`web/dist/client`) and enable `hub.mcp_client_auth` on the test Hub.
2. Start the self-hosted OAuth 2.1 + `auth_probe` test fixture from `hack/mcp-auth-fixture` behind an HTTPS endpoint reachable from both the browser and the agent container.
3. Provision a dedicated human-created Claude Code 2.1.332 Docker agent configured with the `auth-probe` streamable-HTTP server and native `--scope user` definition (`--client-id scion-mcp-auth-test --callback-port <N>`).
4. Expose `<N>` with `scion expose <N>` inside the agent and run `scion tunnel <agent> --port <N> --local-port <N>` on the reviewer workstation.
5. Sign in to the test Hub Web UI as the agent's creator, navigate to `/agents/<id>/mcp-auth` (or open it from the agent's chat/detail view), complete **Connect → Open authorization → Check connection**, and then manually send an `auth_probe` request from chat to verify end-to-end tool access.
