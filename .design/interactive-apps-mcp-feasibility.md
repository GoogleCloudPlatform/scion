# Interactive Artifact Apps — Phase 2B MCP Apps Host Feasibility Report & Compatibility Matrix

- **Issue:** `ptone/scion#12161` (part of `ptone/scion#12158`)
- **Date:** 2026-12-20
- **Base revision:** `01cb6d5a9111e728f447f4b6d74bc232c99923f2` (upstream `main`, including Phase 1 `8aceece0`)
- **MCP Apps specification baseline:** `2026-01-26` (`io.modelcontextprotocol/ui`, SEP-1865)
- **Implementation scope:** Stateless MCP Apps adapter in `pkg/mcpserver/` gated on `hub.artifacts_apps`

## Executive Summary & Feasibility Decision

**Feasibility outcome: SATISFIED (verified negative for external nested-frame embedding + verified authenticated Scion web link fallback).**

Per the execution specification (`design.md` §Open Questions) and program plan (`interactive-apps.md` §6), a verified negative result for external nested-frame embedding paired with a working authenticated Scion web link fallback satisfies Phase 2B feasibility:

1. **External nested-frame embedding of Scion HTML artifact bundles is architecturally incompatible with Scion's sandbox and MUST NOT be enabled by weakening security headers.** `pkg/artifacts/view.go:viewCSP` emits `frame-ancestors 'self'`, `sandbox allow-scripts` (opaque origin, no `allow-same-origin`), `connect-src 'none'`, and `frame-src 'none'` on every `/api/v1/artifacts/view/<capability>/<path>` response. External MCP hosts render UI resources on their own third-party origin; browsers block framing `/api/v1/artifacts/view/...` under `frame-ancestors 'self'`, and splicing untrusted app HTML into the privileged `ui://scion/app-shell` resource would collapse the opaque-origin isolation boundary.
2. **Stateless MCP Apps adapter tools & authenticated Scion web link fallback are verified at the tool/protocol level.** `pkg/mcpserver/` registers a viewer-agnostic static shell stub `ui://scion/app-shell` (`text/html;profile=mcp-app`), model-callable `open_app` (associated with `ui://scion/app-shell`), and app-only `app_load`, `app_action`, and `app_wait` tools backed by the existing `/api/v1/artifacts/{id}/app/{load,requests,requests/{id}/wait}` Hub HTTP routes. These stateless adapter tools are verified at the **tool/protocol level** via an authenticated Go MCP client (`go-sdk v1.8.0`) against a real Hub (not verified end-to-end through a browser MCP host). `ui://scion/app-shell` is strictly a static bridge-handshake + authenticated Scion web-link fallback shell stub: in-shell action list, confirmation dialog, and `tools/call` invocation of `app_load`/`app_action`/`app_wait` from iframe JS are **NOT IMPLEMENTED / UNVERIFIED** in Phase 2B. All 5 general Scion messaging tools carry explicit `_meta.ui.visibility: ["model"]` when `hub.artifacts_apps` is enabled, keeping general chat/workload tools strictly separate from the app surface. `list_apps` is intentionally omitted until discovery rules are specified.
3. **External proprietary MCP Apps hosts remain `UNVERIFIED` in this headless Linux environment.** No external proprietary desktop/IDE client parity is inferred from SDK examples. Production activation for any specific external client requires running this matrix against that exact client version first.

---

## Tested Reference Hosts & Client Versions

| Host / Client | Exact Version / Build | Environment | Status | Evidence |
|---|---|---|---|---|
| **Scion Reference MCP Client (UI-capable)** | `github.com/modelcontextprotocol/go-sdk v1.8.0` (`StreamableClientTransport`, `io.modelcontextprotocol/ui` advertised with `text/html;profile=mcp-app`) | Headless Linux, real `hub.Server` + `pkg/artifacts.Service` + SQLite + 2 stateless `mcpserver.Server` replicas | **VERIFIED (Adapter + Protocol)** | `pkg/mcpserver/apps_test.go`, `pkg/mcpserver/apps_integration_test.go` |
| **Scion Reference MCP Client (Text-only / Non-UI)** | `github.com/modelcontextprotocol/go-sdk v1.8.0` (`StreamableClientTransport`, no `io.modelcontextprotocol/ui` extension) | Headless Linux, real `hub.Server` + `pkg/artifacts.Service` | **VERIFIED (Web Link Fallback)** | `TestMCPApps_OpenAppFallbackAndConfidentiality`, `TestMCPApps_Integration_EndToEndTwoViewersAndStatelessReplicas` |
| **Scion View Sandbox Policy** | `pkg/artifacts/view.go:viewCSP` at `01cb6d5a9111e728f447f4b6d74bc232c99923f2` | Go unit/browser policy inspection | **VERIFIED NEGATIVE (External Nested-Frame Embedding)** | `frame-ancestors 'self'` + `sandbox allow-scripts` + `connect-src 'none'` + `frame-src 'none'` |
| **Claude Desktop** | N/A (not runnable in headless Linux container) | External proprietary client | **UNVERIFIED** | Not tested; do not infer parity from SDK examples |
| **ChatGPT Web / Desktop** | N/A (not runnable in headless Linux container) | External proprietary client | **UNVERIFIED** | Not tested; do not infer parity from SDK examples |
| **VS Code Copilot / Cursor MCP Apps Host** | N/A (not runnable in headless Linux container) | External proprietary client | **UNVERIFIED** | Not tested; do not infer parity from SDK examples |
| **Goose / Other Third-Party MCP Apps Hosts** | N/A (not installed in container) | External client | **UNVERIFIED** | Not tested; do not infer parity from SDK examples |

---

## Program Plan §6 Compatibility Matrix

| # | §6 Proof Dimension | Reference Host Result (`go-sdk v1.8.0` + Real Hub) | External Proprietary Hosts | Policy & Fallback Outcome |
|---|---|---|---|---|
| 1 | **Initialize & resource preloading (`ui://scion/app-shell`)** | **PASS.** When `hub.artifacts_apps` is ON, `initialize` advertises `capabilities.extensions["io.modelcontextprotocol/ui"]` (`mimeTypes: ["text/html;profile=mcp-app"]`), `resources/list` exposes `ui://scion/app-shell`, and `resources/read` returns static `text/html;profile=mcp-app` bytes with `_meta.ui.csp` (`connectDomains: []`, `resourceDomains: []`, `frameDomains: []`). When `hub.artifacts_apps` is OFF, the extension, resource, and app tools are completely hidden and direct calls are refused. | **UNVERIFIED** | Gate remains default OFF (`hub.artifacts_apps`); hosts without `io.modelcontextprotocol/ui` fall back to text + authenticated web link. |
| 2 | **Two users of cached shell (Ada & Bo)** | **PASS.** Distinct authenticated viewers (Ada and Bo) reading `ui://scion/app-shell` receive byte-for-byte identical HTML containing zero viewer identity, bearer tokens, signed bindings, artifact IDs, or version data. Safe for host-wide preloading and caching. | **UNVERIFIED** | No per-viewer state is ever embedded in `ui://scion/app-shell`; viewer identity is always resolved per tool call via the gateway credential. |
| 3 | **Token & private result visibility (model vs UI)** | **PASS (Adapter-enforced).** `open_app` never fetches or returns bindings, credentials, view capability URLs, or private payloads. `app_load`, `app_action`, and `app_wait` carry `_meta.ui.visibility: ["app"]`, emit only redacted non-sensitive summaries in `CallToolResult.Content` and `StructuredContent`, and place signed bindings (`ab1.*`) and private results exclusively in `CallToolResult.Meta["scion/app"]`. Verified zero leakage into `Content`, `StructuredContent`, MCP `list_conversations` / conversation resources, and `slog` audit logs. All 5 general Scion messaging tools carry explicit `_meta.ui.visibility: ["model"]`. | **UNVERIFIED** (host enforcement of `_meta.ui.visibility: ["app"]` and hiding `_meta` from the model context must be verified per external host) | Even if a non-compliant host forwards `Content` or `StructuredContent` to the model, bindings and private results are absent from both. Disable private action support in any external host that exposes `_meta` to the model. |
| 4 | **Consent UI (human confirmation before action)** | **NOT IMPLEMENTED / UNVERIFIED.** `ui://scion/app-shell` is a static bridge-handshake + authenticated web-link fallback shell stub; in-shell action list, confirmation dialog, and `tools/call` invocation of `app_load`/`app_action`/`app_wait` from iframe JS are **NOT IMPLEMENTED / UNVERIFIED** in Phase 2B. The Hub still enforces a valid signed binding + fresh `operationId` at the protocol level, and headless Go tests cannot verify browser-level human gesture or host modal consent chrome. | **UNVERIFIED** | External hosts must implement and prove a non-spoofable host confirmation prompt before enabling private actions; otherwise use Scion web handoff. |
| 5 | **Local-asset bundle, script lifecycle, frame isolation, CSP, `frame-ancestors 'self'`, nested-frame policy** | **VERIFIED NEGATIVE (External Nested Framing).** `pkg/artifacts/view.go:viewCSP` enforces `frame-ancestors 'self'`, `sandbox allow-scripts` (opaque origin), `connect-src 'none'`, and `frame-src 'none'`. External hosts on third-party origins cannot frame `/api/v1/artifacts/view/...` without relaxing `frame-ancestors 'self'` (prohibited) or splicing untrusted HTML into `ui://scion/app-shell` (prohibited). Relative asset loading (`js/`, `css/`, `img/`) depends on the version-scoped view capability URL which is never exposed to MCP. | **UNSUPPORTED** (blocked by `frame-ancestors 'self'` by design) | **Use authenticated Scion web handoff** for full HTML bundle rendering. Never weaken `frame-ancestors 'self'` or `viewCSP`, and never expose `/api/v1/artifacts/view/...` capability URLs via MCP. |
| 6 | **Theme, display mode, sizing, keyboard selection, review overlay, remount & teardown** | **NOT IMPLEMENTED / LINK HANDOFF ONLY.** `ui://scion/app-shell` is a static bridge-handshake + authenticated web-link fallback shell stub (`color-scheme: light dark`, minimal in-memory state cleared on unmount/remount, never persisted to `localStorage` or URLs); in-shell action list, confirmation dialog, `tools/call` invocation of `app_load`/`app_action`/`app_wait` from iframe JS, display mode/sizing negotiation, keyboard selection, and collaborative HTML review overlay are **NOT IMPLEMENTED / UNVERIFIED** in Phase 2B. | **UNVERIFIED** | Expose only tested shell capabilities; always link to the authenticated Scion web URL for full interactive app actions, review overlay, and HTML inspection. |
| 7 | **Long-poll timeout (`204`), credential expiry (`401`), multi-replica statelessness, raw tool call rejection** | **PASS.** Verified against real `/api/v1/artifacts/{id}/app/*`: (a) `app_wait` handles HTTP `204 No Content` cleanly as `{timed_out: true}` and enforces per-principal `StreamLimiter` + disconnect/shutdown cancellation; (b) expired/invalid bearer credentials are rejected with HTTP `401` at the MCP front door; (c) stateless cross-replica operation verified with `app_load` on MCP replica 1 and `app_action` + `app_wait` on MCP replica 2; (d) raw `app_action` without binding, with tampered binding, or with wrong viewer (Bo replaying Ada's binding) is rejected (`403 invalid_binding`); (e) Bo calling `app_wait` on Ada's request is rejected (`404`); (f) disabling `hub.artifacts_apps` immediately hides app tools and refuses calls. | **UNVERIFIED** | Server-side Hub authorization and binding verification remain authoritative regardless of host behavior. |
| 8 | **Authenticated Scion web link fallback** | **PASS.** When `io.modelcontextprotocol/ui` is absent (and also alongside the UI shell when present), `open_app` verifies `artifact.read` via `GET /api/v1/artifacts/{id}` using the caller's credential and returns a normal authenticated Scion web URL (`https://<hub>/projects/<projectId>/artifacts/<artifactId>/v/<seq>`) when `Options.PublicURL` is configured (or omits `web_url` and informs the caller when unset/invalid). `ui://scion/app-shell` validates `^https?://` before assigning `link.href`. Contains zero view capability URLs, zero bearer tokens, and zero signed bindings. | **VERIFIED (Protocol-level fallback for any standard MCP client)** | Safe default fallback for all non-UI and external MCP clients. |

---

## Architecture & Security Audit Notes

### Tool Visibility Audit (`pkg/mcpserver/tools.go`, `pkg/mcpserver/apps.go`)

When `hub.artifacts_apps` is enabled:

| Tool | `_meta.ui.visibility` | `_meta.ui.resourceUri` | Purpose |
|---|---|---|---|
| `list_agents` | `["model"]` | — | General Scion workload tool (excluded from app surface) |
| `send_message` | `["model"]` | — | General Scion chat tool (excluded from app surface) |
| `list_conversations` | `["model"]` | — | General Scion chat tool (excluded from app surface) |
| `read_messages` | `["model"]` | — | General Scion chat tool (excluded from app surface) |
| `wait_for_messages` | `["model"]` | — | General Scion chat tool (excluded from app surface) |
| `open_app` | `["model"]` | `ui://scion/app-shell` | Opens app / returns safe authenticated Scion web link fallback |
| `app_load` | `["app"]` | — | App-only proxy to `POST /api/v1/artifacts/{id}/app/load` |
| `app_action` | `["app"]` | — | App-only proxy to `POST /api/v1/artifacts/{id}/app/requests` |
| `app_wait` | `["app"]` | — | App-only proxy to `GET /api/v1/artifacts/{id}/app/requests/{id}/wait` |

- `list_apps` is **not** registered (deferred until discovery rules are specified per `interactive-apps.md` §6).
- Because the MCP Apps `2026-01-26` specification defaults omitted `_meta.ui.visibility` to `["model", "app"]`, explicitly setting `["model"]` on all 5 general Scion messaging tools prevents spec-compliant hosts from exposing general chat/workload tools to the app iframe.

### Known Follow-Up Items (Out of Scope for Phase 2B)

1. **Dedicated `"mcp"` binding surface claim:** Phase 1 `pkg/artifacts/app_binding.go` and `pkg/artifacts/apps.go` currently accept only `surface: "web"`. To avoid cross-phase file contention with Phase 2A (`pkg/artifacts/`), the Phase 2B adapter sends `surface: "web"`. If external host action execution is promoted beyond web handoff in Phase 3+, add `AppSurfaceMCP = "mcp"` to `pkg/artifacts/app_binding.go` and `pkg/artifacts/apps.go` so web and MCP bindings are cryptographically audience-separated by surface.
2. **External proprietary host manual verification:** Before enabling `hub.artifacts_apps` for any external proprietary MCP host (Claude Desktop, ChatGPT, VS Code, Cursor), run the §6 matrix rows 1–8 manually against a real release version of that host and record its exact version and pass/fail evidence here.

---

## Reproduction Commands

```bash
# Unit tests (no_sqlite + race)
bash -c 'unset "${!SCION_@}"; exec "$@"' _ go test -buildvcs=false -tags no_sqlite -race -v -run '^TestMCPApps_' ./pkg/mcpserver/...

# Full unit + real-Hub SQLite integration tests (race)
bash -c 'unset "${!SCION_@}"; exec "$@"' _ go test -buildvcs=false -race -v -run '^TestMCPApps_' ./pkg/mcpserver/...
```
