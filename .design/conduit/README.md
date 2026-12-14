# Conduit designs

Design records for Conduit, the agent and broker connection layer, that are kept in the repository. The main Conduit design (v2.21, including the §3.7 control-handler rules) is still kept outside the repo, in the project scratchpad archive. Amendments that ship code are committed here.

| File | What | Status |
|---|---|---|
| `v2.22-deliver-message.md` | The `deliver-message` control route: message delivery over the agent's Conduit session (ptone/scion#7353). Amends §3.7 for keyed idempotency. | FROZEN 2026-11-14 |
| `exec-control-routes.md` | The `exec-start` and `exec-status` control routes for exec-only schedules (ptone/scion#7882, design D9 = b'): the one bounded exception to "no generic exec over conduit". | DRAFT for owner review (Q5) |

## Internal API contracts

- **Closed `X-Conduit-Stale-Reason` set (ptone/scion#5157):** `pkg/conduit/relay/client.go` (`ownerStaleReasons`, `staleRouteErr`) enforces the single closed set of owner-relay stale-route reasons on HTTP 404/409 for all callers (agent and broker) on both the HTTP RPC (`statusErr`) and WebSocket stream dial (`openHop`) paths: `not_local`, `relay_target_mismatch`, `relay_not_serving`, `not_sent`, and the inadmissible `registry.Reason` values (`not_found`, `not_routable`, `relay_missing`, `relay_superseded`, `relay_stale`, `session_stale`, `draining`, `project_mismatch`, `exec_scope_mismatch`, `incarnation_mismatch`, `capability_missing`, `epoch_obsolete`). A 404/409 without `X-Conduit-Stale-Reason` or with a value outside this set is treated as an ordinary failure rather than `ErrStaleRoute`. Registry read errors (`read_error`) are relay-wide and are sent by the owner relay as HTTP 503 `X-Conduit-Refusal-Reason: registry_unavailable` (`ErrOwnerUnreachable`), not as a stale-route 409.
- **Internal stream `origin` query parameter (ptone/scion#5471):** `GET /internal/v1/conduit/sessions/{id}/stream` accepts an optional `origin` query parameter from the closed allow-list `proxy`, `tunnel`, `pty` (`pkg/conduit/relay/internal.go`, `StreamOrigin`). The parameter is part of `RequestURI` and is covered by relay-peer authentication (`HMACPeerAuth` and Ed25519 `PeerKeys`). The owning relay reads it solely to choose the log level for `"Conduit internal stream opened"` (`INFO` for `tunnel` and `pty`; `DEBUG` for `proxy`, absent, or unrecognised values), never for admission or authorization, and never logs raw query strings or unrecognised query parameter names or values.
