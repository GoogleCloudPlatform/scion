# `mcp-events-probe`

On-demand Go probe for live verification of Scion's MCP Events (`io.modelcontextprotocol/events`) push delivery over a real ingress (design §9 B scenarios **B2**, **B3**, and **B7**).

## Scenarios

- **`b2`** — `events/stream` receives `notifications/events/active`, then `notifications/events/event` for a reply, then `notifications/events/heartbeat`.
- **`b3`** — Kills the client mid-stream after `-resume-kill-after` of `-resume-total` events, reconnects with the last cursor, and verifies all remaining events arrive without loss (deduplicating by `eventId`).
- **`b7`** — Opens `events/stream`, revokes the UAT (automatically when `SCION_HUB_URL` + `SCION_MCP_TOKEN_ID` are set, or externally via `scion token revoke`), and asserts `notifications/events/terminated` with reason `unauthorized` or `forbidden`.
- **`all`** — Runs `b2`, `b3`, and `b7` in sequence.

## Environment variables

| Variable | Required | Description |
| :--- | :--- | :--- |
| `SCION_MCP_URL` | Yes | MCP Streamable HTTP endpoint URL (e.g. `https://mcp.example.com/mcp`) |
| `SCION_MCP_TOKEN` | One of token/fed | Scion UAT or user bearer token (`Authorization: Bearer ...`) |
| `SCION_MCP_FEDERATION_TOKEN` | One of token/fed | Visitor OIDC JWT (`X-Scion-Federation-Token: ...`) |
| `SCION_MCP_PROJECT` | With `SCION_MCP_AGENT` | Project UUID (or slug with `project:list`) when sending triggers to an echo responder |
| `SCION_MCP_AGENT` | With `SCION_MCP_PROJECT` | Responder agent slug or ID (e.g. `echo-t`) |
| `SCION_MCP_CONVERSATION` | Alternative to project/agent | Existing conversation ID to stream directly |
| `SCION_MCP_CURSOR` | No | Optional starting watch cursor |
| `SCION_MCP_FILTER` | No | Watch filter: `others` (default), `addressed`, or `all` |
| `SCION_HUB_URL` | For auto B7 revoke | Hub base URL (e.g. `https://hub.example.com`) |
| `SCION_HUB_TOKEN` | No | Bearer token for `DELETE /api/v1/tokens/<id>` (defaults to `SCION_MCP_TOKEN`) |
| `SCION_MCP_TOKEN_ID` | For auto B7 revoke | UAT token ID to revoke during B7 |

## Running

```bash
# Scenario B2 against an echo responder agent
SCION_MCP_URL="https://mcp.example.com/mcp" \
SCION_MCP_TOKEN="$TEST_UAT" \
SCION_MCP_PROJECT="$PROJECT_UUID" \
SCION_MCP_AGENT="echo-t" \
  go run -buildvcs=false ./hack/mcp-events-probe -scenario=b2

# Scenario B3 (kill after 1 of 2 replies, resume from cursor)
SCION_MCP_URL="https://mcp.example.com/mcp" \
SCION_MCP_TOKEN="$TEST_UAT" \
SCION_MCP_PROJECT="$PROJECT_UUID" \
SCION_MCP_AGENT="echo-t" \
  go run -buildvcs=false ./hack/mcp-events-probe -scenario=b3 -resume-total=2 -resume-kill-after=1

# Scenario B7 (revoke UAT mid-stream and assert terminated{unauthorized})
SCION_MCP_URL="https://mcp.example.com/mcp" \
SCION_MCP_TOKEN="$TEST_UAT" \
SCION_MCP_CONVERSATION="$CONV_ID" \
SCION_HUB_URL="https://hub.example.com" \
SCION_HUB_TOKEN="$ADMIN_TOKEN" \
SCION_MCP_TOKEN_ID="$TEST_UAT_ID" \
  go run -buildvcs=false ./hack/mcp-events-probe -scenario=b7 -expect-reason=unauthorized
```

## Unit tests

```bash
go test -buildvcs=false -v ./hack/mcp-events-probe/...
```
