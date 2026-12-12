# MCP Client Auth Fixture (`hack/mcp-auth-fixture`)

Self-hosted OAuth 2.1 Authorization Server and read-only Streamable HTTP MCP server (`auth_probe`) for P1/P23 live integration testing of native MCP client authentication (`ptone/scion#10066`).

This is a **real protocol test target**, not a fixed-response mock or a production Scion OAuth server. Every authorization, PKCE S256, single-use code, bearer token, resource, scope, and session-isolation check is enforced in-process.

## Pinned Dependencies & Protocol Reference

Record these versions in the P23 live run manifest:

- **Go toolchain:** `go1.26.11`
- **Official MCP Go SDK:** `github.com/modelcontextprotocol/go-sdk v1.8.0`
- **Password hashing (Argon2id):** `golang.org/x/crypto v0.59.0`
- **Protocol specs consulted:**
  - MCP Authorization (`2025-11-25`): `https://modelcontextprotocol.io/specification/2025-11-25/basic/authorization`
  - MCP Tools (`2025-11-25`): `https://modelcontextprotocol.io/specification/2025-11-25/server/tools`
  - OAuth 2.1 / RFC 8414 / RFC 8707 / RFC 9728 / RFC 7636 (PKCE S256)

## Endpoints

Given configured run-specific base URL `B` and callback port `N` (default `18541`):

### Public Listener (`--listen`, loopback only, routed behind executor HTTPS proxy at `B`)

| Method & Path | Purpose |
|---|---|
| `GET <B>/.well-known/oauth-protected-resource` | RFC 9728 Protected Resource Metadata (`resource: B/mcp`, `authorization_servers: [B/auth]`, `scopes_supported: ["probe:read"]`) |
| `GET <B>/.well-known/oauth-authorization-server/auth` | RFC 8414 AS Metadata (`issuer: B/auth`, `authorization_endpoint: B/auth/authorize`, `token_endpoint: B/auth/token`, `response_types_supported: ["code"]`, `grant_types_supported: ["authorization_code"]`, `code_challenge_methods_supported: ["S256"]`, `token_endpoint_auth_methods_supported: ["none"]`) |
| `GET <B>/auth/authorize` | Validates exact `client_id` (`scion-mcp-auth-test`), `redirect_uri` (`http://localhost:<N>/callback`), `resource` (`B/mcp`), `scope` (`probe:read`), `code_challenge_method=S256`, S256 `code_challenge`, and non-empty `state`. Renders synthetic login or CSRF-protected consent page. |
| `POST <B>/auth/login` | Verifies CSRF + salted Argon2id password hash for run-generated synthetic accounts (`user-a` / `synth:user-a`, `user-b` / `synth:user-b`). Sets `HttpOnly`, `SameSite=Lax`, `Secure` (auto-enabled for `https://` `B`) session cookie. |
| `POST <B>/auth/consent` | Verifies session + CSRF token. On `approve`, issues random 256-bit single-use code (60s TTL) bound to subject/client/redirect/resource/scope/challenge. On `deny`, redirects with `error=access_denied`. |
| `POST <B>/auth/logout` | Clears synthetic browser session so a tester can switch between `user-a` and `user-b`. |
| `POST <B>/auth/token` | Atomically verifies `grant_type=authorization_code`, `client_id`, `redirect_uri`, optional `resource`, and PKCE S256 `code_verifier`, then consumes the code and issues a random 256-bit opaque Bearer access token (stored hashed, 5m TTL, no refresh token). Replay fails and revokes any token issued for that code. |
| `POST/GET/DELETE <B>/mcp` | Official MCP Go SDK Streamable HTTP endpoint. Enforces Bearer token, expiration, resource (`B/mcp`), and `probe:read` scope before JSON-RPC; returns `401` with `WWW-Authenticate: Bearer ... resource_metadata="<B>/.well-known/oauth-protected-resource"` on missing/invalid/expired tokens and `403` `insufficient_scope` on missing scope. Allows only `initialize`, `notifications/initialized`, `tools/list`, and `tools/call` for read-only `auth_probe` (`challenge` <= 64 chars -> `{challenge, subject, run_id}`). |

### Executor-Only Admin Listener (`--admin-listen`, loopback only, NEVER exposed behind `B`)

| Method & Path | Purpose |
|---|---|
| `GET /healthz` | Returns `{"status":"ok","run_id":"..."}` |
| `GET /receipts` | Returns sanitized evidence receipts `{"run_id":"...","receipts":[...]}` |
| `POST /reset` | Invalidates all active sessions, auth requests, codes, and access tokens; rotates `run_id` and synthetic passwords and rewrites `--credentials-file`. |

## Running Tests

```bash
cd hack/mcp-auth-fixture
go test -buildvcs=false -race -v ./...
```

## P23 Executor Runbook

### 1. Prepare an isolated run directory

Create a run-specific directory with `0700` permissions outside the repository:

```bash
RUN_ID="p23-$(date -u +%Y%m%dT%H%M%SZ)"
RUN_DIR="$(mktemp -d "/tmp/mcp-auth-fixture-${RUN_ID}.XXXXXX")"
chmod 0700 "$RUN_DIR"
```

### 2. Build and start the fixture on loopback

Set `BASE_URL` to the exact run-specific HTTPS URL `B` routed by the executor's reverse proxy to `127.0.0.1:18540`, and `CALLBACK_PORT` to the chosen port `N` (recommended `18541` after verifying availability on both hosts):

```bash
BASE_URL="https://<ii2-host>/<run-prefix>"   # or http://127.0.0.1:18540 for local-only checks
CALLBACK_PORT=18541

(cd hack/mcp-auth-fixture && go build -buildvcs=false -o "${RUN_DIR}/mcp-auth-fixture" .)

"${RUN_DIR}/mcp-auth-fixture" \
  --listen 127.0.0.1:18540 \
  --admin-listen 127.0.0.1:18542 \
  --base-url "${BASE_URL}" \
  --callback-port "${CALLBACK_PORT}" \
  --client-id scion-mcp-auth-test \
  --run-id "${RUN_ID}" \
  --credentials-file "${RUN_DIR}/credentials.json" \
  --receipts-file "${RUN_DIR}/receipts.jsonl" \
  >"${RUN_DIR}/fixture.log" 2>&1 &
FIXTURE_PID=$!
```

Wait for readiness:

```bash
curl -fsS http://127.0.0.1:18542/healthz
```

### 3. Deliver synthetic credentials via protected channel

Read run-generated synthetic credentials (`user-a` / `user-b`) from `${RUN_DIR}/credentials.json` (mode `0600`). Do **not** paste them into chat transcripts, logs, or repository files.

### 4. Configure the dedicated Claude test agent and tunnel

In the dedicated test agent (native user scope, no static `Authorization` header):

```bash
claude mcp add --transport http \
  --callback-port "${CALLBACK_PORT}" \
  --client-id scion-mcp-auth-test \
  auth-probe "${BASE_URL}/mcp"
```

On the browser workstation (after exposing port `${CALLBACK_PORT}` on the test agent):

```bash
scion tunnel <test-agent> --port "${CALLBACK_PORT}" --local-port "${CALLBACK_PORT}"
```

### 5. Collect sanitized evidence receipts

Each line in `${RUN_DIR}/receipts.jsonl` (and each item from `GET http://127.0.0.1:18542/receipts`) has the strictly sanitized schema:

```json
{"run_id":"...","subject":"synth:user-a","method":"tools/call","challenge":"<non-secret>","outcome":"ok","timestamp":"2026-11-29T17:00:00Z"}
```

Receipts never contain HTTP headers, bearer tokens, token hashes, authorization codes, callback/query URLs, or passwords.

To invalidate all sessions/tokens between sub-tests without restarting the process:

```bash
curl -fsS -X POST http://127.0.0.1:18542/reset
```

### 6. Teardown

1. Preserve only the sanitized evidence file (`${RUN_DIR}/receipts.jsonl`) to the run evidence bundle.
2. Stop the fixture process:
   ```bash
   kill -TERM "${FIXTURE_PID}" && wait "${FIXTURE_PID}" 2>/dev/null || true
   ```
3. Log out / remove synthetic credentials in the dedicated test agent using the native Claude command (`claude mcp remove auth-probe` / logout).
4. Erase the run directory containing `${RUN_DIR}/credentials.json` and the compiled binary:
   ```bash
   rm -rf "${RUN_DIR}"
   ```
