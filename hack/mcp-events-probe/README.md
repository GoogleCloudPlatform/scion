# `mcp-events-probe`

On-demand Go probe for live verification of Scion's MCP Events (`io.modelcontextprotocol/events`) push delivery over a real ingress (design §9 B scenarios **B2**, **B3**, and **B7**).

## Scenarios

- **`b2`** — `events/stream` receives `notifications/events/active`, then a correlated `notifications/events/event` matching the trigger nonce (or `-expect-substring`) with delivery latency reported, then `notifications/events/heartbeat`.
- **`b3`** — Kills the client mid-stream after `-resume-kill-after` unique events, reconnects with the last cursor, and verifies subsequent events arrive without loss (deduplicating by `eventId`). When driving a responder (`SCION_MCP_PROJECT`+`SCION_MCP_AGENT`, or `-send-triggers` with `SCION_MCP_CONVERSATION`), B3 sends a post-kill ping while disconnected and waits for its correlated reply after reconnect, tolerating responders that emit multiple replies per ping or coalesce pings.
- **`b7`** — Opens `events/stream`, waits for `notifications/events/active`, triggers revocation, and asserts `notifications/events/terminated` with reason `unauthorized` or `forbidden`.
- **`all`** — Runs `b2`, `b3`, and `b7` in sequence. When `-timeout` is omitted, the overall timeout is computed from the selected scenarios' timeout budgets plus connection headroom.

## Environment variables

| Variable | Required | Description |
| :--- | :--- | :--- |
| `SCION_MCP_URL` | Yes | MCP Streamable HTTP endpoint URL (e.g. `https://mcp.example.com/mcp`). Non-loopback `http://` is refused unless `-allow-insecure-http` is passed. |
| `SCION_MCP_TOKEN` | One of token/fed | Scion UAT or user bearer token (`Authorization: Bearer ...`) |
| `SCION_MCP_FEDERATION_TOKEN` | One of token/fed | Visitor OIDC JWT (`X-Scion-Federation-Token: ...`) |
| `SCION_MCP_PROJECT` | With `SCION_MCP_AGENT` | Project UUID (or slug with `project:list`) when sending triggers to an echo responder |
| `SCION_MCP_AGENT` | With `SCION_MCP_PROJECT` | Responder agent slug or ID (e.g. `echo-t`) |
| `SCION_MCP_CONVERSATION` | Alternative to project/agent | Existing conversation ID to stream directly. Without `-send-triggers`, B2 and B3 listen passively for an external poster; pass `-send-triggers` to post pings directly into this conversation via `send_message`. |
| `SCION_MCP_CURSOR` | No | Optional starting watch cursor |
| `SCION_MCP_FILTER` | No | Watch filter: `others` (default), `addressed`, or `all` |
| `SCION_HUB_URL` | For B7 auto-revoke | Hub base URL (e.g. `https://hub.example.com`) |
| `SCION_HUB_SESSION_TOKEN` | For B7 auto-revoke | **Owner session credential** (not a UAT `scion_pat_*`) for `POST /api/v1/auth/tokens/{id}/revoke` (`SCION_HUB_TOKEN` is accepted as an alias) |
| `SCION_MCP_TOKEN_ID` | For B7 auto-revoke | UAT token ID to revoke during B7 |

## How B7 revocation works

The Hub's revoke endpoint (`POST /api/v1/auth/tokens/{id}/revoke`) accepts **only a session credential belonging to the token's owner** — UATs (`scion_pat_*`) and unrelated admin sessions are refused. You have two ways to run B7:

1. **Operator / external revoke (recommended for live E2E):** omit `SCION_HUB_URL`, `SCION_HUB_SESSION_TOKEN`, and `SCION_MCP_TOKEN_ID`. Once the probe prints `stream active on conversation ...`, run `scion hub token revoke <token-id>` as the token owner (or via the test-identity owner profile) in another shell.
2. **Automatic revoke via owner session token:** set `SCION_HUB_URL`, `SCION_HUB_SESSION_TOKEN` (the token owner's session JWT, e.g. from `scion hub test-identity`), and `SCION_MCP_TOKEN_ID`. Passing a `scion_pat_*` UAT fails fast during config validation.

## Running

```bash
# Scenario B2 against an echo responder agent
SCION_MCP_URL="https://mcp.example.com/mcp" \
SCION_MCP_TOKEN="$TEST_UAT" \
SCION_MCP_PROJECT="$PROJECT_UUID" \
SCION_MCP_AGENT="echo-t" \
  go run -buildvcs=false ./hack/mcp-events-probe -scenario=b2

# Scenario B3 (kill after 1 reply, send post-kill ping while disconnected, resume from cursor)
SCION_MCP_URL="https://mcp.example.com/mcp" \
SCION_MCP_TOKEN="$TEST_UAT" \
SCION_MCP_PROJECT="$PROJECT_UUID" \
SCION_MCP_AGENT="echo-t" \
  go run -buildvcs=false ./hack/mcp-events-probe -scenario=b3

# Scenario B7 (operator runs 'scion hub token revoke <id>' once stream is active)
SCION_MCP_URL="https://mcp.example.com/mcp" \
SCION_MCP_TOKEN="$TEST_UAT" \
SCION_MCP_CONVERSATION="$CONV_ID" \
  go run -buildvcs=false ./hack/mcp-events-probe -scenario=b7 -expect-reason=unauthorized

# Scenario B7 (automatic revoke using the token owner's session JWT)
SCION_MCP_URL="https://mcp.example.com/mcp" \
SCION_MCP_TOKEN="$TEST_UAT" \
SCION_MCP_CONVERSATION="$CONV_ID" \
SCION_HUB_URL="https://hub.example.com" \
SCION_HUB_SESSION_TOKEN="$OWNER_SESSION_JWT" \
SCION_MCP_TOKEN_ID="$TEST_UAT_ID" \
  go run -buildvcs=false ./hack/mcp-events-probe -scenario=b7 -expect-reason=unauthorized
```

## Unit tests

```bash
go test -buildvcs=false -race -v ./hack/mcp-events-probe/...
```
