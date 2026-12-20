---
title: Separate Conduit Relays
description: Run conduit relays as their own processes with scion server --role relay, and what a relay is trusted with.
---

:::caution[Development and test hubs only]
Separate relays need the `hub.conduit` [experiment](/scion/reference/experiments/). A separate relay requires targets (agents and Runtime Brokers) on version X or later. Until then, and until the other production gates are met, run separate relays on development and test hubs only.
:::

## Overview

By default every hub process runs its own conduit relay (`server.hub.conduit.relay_mode: in_process`). With `relay_mode: external`, the hubs run no relay. Separate relay processes hold the conduit sessions instead, and each one is started with `scion server --role relay`.

A relay is **policy-free**:

- **Admission.** The relay forwards the dialer's credential headers to a hub, and the hub decides whether to admit the dialer and as whom. Only an allowlist of credential headers is forwarded, and proxy identity headers never are.
- **RPCs and refreshes.** The hub answers every RPC a user sends on a relay-held session and checks every in-band credential refresh.
- **Re-checks.** The relay schedules re-checks of its sessions and user streams: periodically, on the hub's revocation events (`conduit.authz.changed`, `agent.*.deleted`, `agent.*.ports`, `project.*.deleted`, `conduit.broker.changed`), and whenever its event connection reconnects. The hub evaluates each one, and the relay acts on the answer: close, renew or keep. When a Conduit grant signing key is rotated (`POST /api/v1/admin/conduit/grant-keys/rotate`) or revoked (`POST /api/v1/admin/conduit/grant-keys/revoke` with `{"kid": "..."}`), the hub publishes `conduit.grant_keys.changed` (`{"kid": "<kid>"}`): each hub node that receives it (or reconnects its `LISTEN` connection) invalidates its cached grant key ring so the next use reloads the ring from the store, and each relay (`followGrantKeys` / `NotifyGrantKeysChanged`) sends `GrantKeysChanged` on every `conduit.grant_keys.changed` event and every `LISTEN` reconnect to its live `stream_renewal.v2` target sessions so targets fetch the updated public keys from `GET /api/v1/conduit/grant-keys` at once.

The relay keeps each session's hub admission token and presents it unchanged. It never opens, parses or logs it.

## Trust

**Relays are trusted for availability only, not for authorization.** A relay can refuse or drop sessions and streams, but it cannot admit a principal, widen what a principal may do, or keep a stream alive past the hub's decision:

- **No secrets.** A relay holds no session secret and no grant signing key. Its only credential is the relay-peer credential — either its own per-peer Ed25519 private key (`server.hub.conduit.peer_key_file` with enrolled `server.hub.conduit.peers`, signing `X-Conduit-Peer-Signature-Version: 3` requests that hubs and peer relays verify against that relay's enrolled public key and `"relay"` role) or the shared relay-peer secret (`server.hub.conduit.peer_secret`) — which authenticates its calls to the hubs and to other relays.
- **Hub decisions.** Admission, RPCs, refreshes and re-checks are decided by a hub. When the hub cannot be reached, the relay admits nothing new and closes nothing on its own, and each stream still ends at the authorization deadline the hub set.
- **Database access.** The relay reaches the database only for the conduit registry, the `experiments` settings row, and the hub's dedicated `scion_ev_conduit` event channel, which carries identifiers only. Run it under a least-privilege database role. See [Relay database access](/scion/reference/server-config/#relay-settings-serverrelay).

## Hub ingress

Clients, Runtime Brokers and agents dial the hub's own `GET /api/v1/conduit`. The hub tells agents to dial it only while the ingress serves and at least one relay is eligible; an agent started at any other time keeps the port-forward tunnel until its next start. An agent told to dial keeps redialing with backoff while no relay is eligible (the hub answers `503` with reason `conduit_not_serving`) and runs no port-forward tunnel meanwhile; it is admitted once a relay is eligible again. With `server.hub.conduit.ingress: proxy` (the default), the hub passes each dial on to a relay:

- **Selection.** The hub samples two eligible relays (recently seen and not draining) and picks the one holding fewer sessions. If the session count cannot be read, it picks one of the two at random.
- **The proxied dial.** The hub forwards only the WebSocket upgrade, to the relay's internal listener, authenticated as `relay-peer`. The client's credential headers, path, query and `Host` pass unchanged, so a Runtime Broker's signature verifies as sent. The hub removes any relay-peer or ingress header the client sent, and names itself in an ingress header that the relay trusts only on that authenticated leg.
- **Session lifetime.** On a proxied dial the hub sends its own `server.hub.conduit.lifetime_cap`, and the relay uses the smaller of that value and its own `lifetime_cap`. The hub's value can only shorten a session. If the value is missing or outside `90s`-`24h`, the relay uses its own cap and logs the cause `ingress_cap_invalid`.
- **Shutdown.** On SIGTERM a hub stops proxying first, so no conduit dial reaches a relay after that. A Runtime Broker's dial gets `503` with reason `conduit_not_serving`; other dials get the hub's general shutdown `503`. The hub then asks every live relay to send `GoAway` to the sessions it proxied, keeps those sessions' connections open until they close, and closes any that remain at its hold deadline. The hold deadline is the end of the shutdown's conduit drain step, which has the same time limit as the hub's own conduit drain (12s when `server.hub.conduit.shutdown_grace` is unset), or, if earlier, 1s before the hub's HTTP drain must end (with `shutdown_grace: 10s`, 5s after SIGTERM). The drain deadline sent to the relays ends at least 1s before the hold deadline, and a drain only ever shortens a session. Failed calls are counted in `scion.hub.conduit.ingress_drain_failed` and never extend the step. A client whose session is closed reconnects through another hub.
- **Host binding.** The relay tells the hub how a dial arrived. A dial that came through a hub must name one of the hub's public hosts. A dial made directly to a relay must name that relay's public host. Any other combination is refused with `403`.
- **Retries.** The hub tries another relay only when the first refused the dial before admission: a connection failure before any answer, a relay that was not the one the leg was signed for, or a relay that is draining or not ready (`503` with reason `relay_not_admitting`). Every other answer reaches the client unchanged. When no relay is left, the dial gets `503` with reason `conduit_not_serving`.

Proxy ingress needs HMAC relay-peer authentication (`server.hub.conduit.peer_auth: hmac`), because on the proxied dial `Authorization` belongs to the client. Under any other resolved peer-auth mode (an explicit `oidc`, or the default `auto`, which resolves to `oidc` on GCP), the hub still starts, but its ingress proxy stays off. Conduit dials then get `503` with reason `conduit_not_serving` and no request reaches a relay. The hub logs a warning once at startup with the cause `ingress_requires_hmac`, and the readiness gauge `scion.hub.conduit.eligible_relays` carries the attribute `cause`. The HTTP readiness endpoint is not affected. To serve dials, set `peer_auth: hmac`. `redirect` is not supported yet; the hub refuses to start with it.

## Running a relay

**Upgrade order.** Relays never migrate the database; hubs do. Upgrade the hubs before the relays. A relay that starts before the hubs have migrated the schema (for example, the `relay_instances.features` column) fails startup with an error that says so, for example "relay_instances.features missing: upgrade the hubs first". A failed startup does not displace what is serving: on Cloud Run the old revision keeps serving, and a Kubernetes rollout stalls on readiness.

A relay reads its own configuration file, never the hub's. It needs:

- `server.relay.hub_internal_url`: the hub internal API, reachable only inside the cluster or VPC. It must be `https://` unless its host is loopback (a loopback IP literal: 127.0.0.0/8 or `::1`, not `localhost`).
- `server.relay.public_url`: the URL dialers reach this relay at. The relay admits a conduit dial on its public listener only over TLS, from its own host, or from a trusted TLS-terminating proxy; any other dial gets `403` `transport_not_confidential` before admission. While `server.trusted_proxies` is not set, only a proxy on the relay's own host (`127.0.0.1`, `::1`) is trusted; a relay behind a TLS terminator on another host works only when the terminator's addresses are listed there, and `[]` trusts no proxy.
- `server.hub.conduit.peer_secret`: the same secret the hubs use — or, for per-peer Ed25519 authentication without a shared secret across relays, `server.hub.conduit.peer_key_file` (an owner-only `0600` JSON file `{"keyId", "privateKey"}`) together with `server.hub.conduit.peers` listing every hub (`role: "hub"`) and relay (`role: "relay"`) by its `server.hub.conduit.instance_id` and Ed25519 `publicKey` entries.
- `server.hub.conduit.internal_listen`, and `internal_advertise` where the bound address is not reachable: the relay internal API that the hubs and other relays call.
- `server.hub.conduit.internal_tls_cert_file` and `internal_tls_key_file`, unless `internal_listen` is a loopback address (a loopback IP literal: 127.0.0.0/8 or `::1`, not `localhost`), and `internal_tls_ca_file` for a private or internal CA (on the hubs too). The relay and the hubs refuse a plaintext internal hop to a host that is not loopback; see [TLS on the internal hop](/scion/reference/server-config/#conduit-serverhubconduit).
- `database.url`: a relay-scoped database role.

The relay serves conduit sessions on `server.hub.host` and `server.hub.port`. It serves no hub API, web UI or Runtime Broker there.

```bash
scion server start --role relay --config /etc/scion-relay
```

The relay refuses to start while `hub.conduit` is off. If the setting cannot be read, it retries for up to a minute and then fails. While it runs, it re-reads the experiment every 15 seconds and on every settings change. Turning the experiment off stops admission and drains the open sessions, but the process keeps running. Turning it back on resumes admission.

At startup the relay logs the configuration files it loaded and its database driver, never the connection string.

### Upgrading

BREAKING: the conduit internal hop must use https:// unless it is a loopback address. Use loopback IP literals (`127.0.0.1` or `::1`), not `localhost`: no host name counts as loopback, because it would be resolved when the hop is dialed or bound. This covers `server.hub.conduit.internal_listen` and `server.hub.conduit.internal_advertise` (on hubs, and on separate relays, which use the same keys for their internal listener) and the relay's `server.relay.hub_internal_url`. Hubs and relays refuse to start with a non-loopback http:// internal endpoint, or with a non-loopback `internal_listen` without TLS, and never send a request to a peer whose endpoint is http:// on a non-loopback host. Upgrade all hubs and relays together: configure `server.hub.conduit.internal_tls_cert_file` and `internal_tls_key_file` (plus `internal_tls_ca_file` for a private CA, and `internal_tls_server_name` if the certificate does not name the dialed host) on every node, then roll them. Set these in the settings file or the `SCION_SERVER_HUB_CONDUIT_INTERNALTLS*` environment variables BEFORE upgrading, not as `--internal-tls-*` flags: older binaries ignore unknown settings with a warning but refuse unknown flags. During the rollout, an upgraded node refuses to reach a node not yet upgraded, so separate-relay streams, and in an HA hub the cross-node routing between hub nodes, are unavailable until every node runs TLS; plan a short window. Alternative: bind `internal_listen` to a loopback address behind a local TLS terminator and advertise the terminator's https:// address. TLS does not replace relay-peer authentication (HMAC with `server.hub.conduit.peer_secret`, or the configured `peer_auth` mode), which stays required. For Kubernetes deployments using the `scion-hub` Helm chart (`conduit.internalTls`, certificate Secret wiring, and render guards), see [Relay TLS between hub nodes](/scion/hosted/ha/helm/#relay-tls-between-hub-nodes).

### Kubernetes and GKE operations

On GKE Autopilot (`deploy/terraform/configurations/hub-gke`), separate relays are deployed via the dedicated `deploy/helm/scion-relay` Helm chart (release `<hub>-scion-relay`) rather than inline inside `deploy/helm/scion-hub`:

- **Split-chart upgrade ordering and migration:** `scion-hub` runs with `relay.enabled: false` (keeping the Hub Deployment, `server.database.relay_role`, and internal `:9443` Service), and `scion-relay` runs as a separate release ordered after `helm_release.hub` via `boot_prerequisites.hub_release_revision`. Hub schema migrations and `relay_role` PostgreSQL grants always finish before relay pods roll. Relay pods run a `lifecycle.preStop` delay (`preStopSleepSeconds`, default `5s`, set to `0` to disable) before `SIGTERM` and enforce `terminationGracePeriodSeconds >= shutdownGraceSeconds + preStopSleepSeconds + 15` (defaults `45s` / `25s` / `5s`, retaining at least a `5s` margin above `--role relay`'s `relayShutdownTimeout = shutdown_grace + 10s`).
  - *Migrating from an inline `scion-hub` relay deployment:* Terraform `moved` blocks preserve the `<hub>-system` namespace and `<hub>-conduit-peer` Secret in place. During the one-time cut-over, `scion-hub` removes its inline relay Deployment before `<hub>-scion-relay` installs (~30–60s relay-tier cut-over window). Subsequent upgrades have zero relay-tier downtime (`RollingUpdate maxUnavailable: 0, maxSurge: 1`). To roll back, set `conduit_relay_mode = "in_process"` and apply.
- **Rotating the peer secret and internal TLS certificates:**
  - *HMAC peer secret:* change `conduit_peer_secret_rotation` in Terraform tfvars (or `peer_secret_rotation` in `modules/conduit-pki`) to a new opaque token and keep it there permanently. In `mode = "terraform"`, `random_password.peer` uses `keepers = { rotation = var.peer_secret_rotation }`, regenerates `<hub>-conduit-peer`, and updates the `scion.dev/conduit-peer-checksum` pod annotation (hashing only the rotation token, never the secret bytes) on both Hub and Relay pods so both roll. In `mode = "existing_secret"`, update the operator-managed Secret out-of-band first, then bump `peer_secret_rotation` and apply. **Do not** rotate by tainting or replacing `random_password.peer` without changing `peer_secret_rotation` — rotating outside `peer_secret_rotation` regenerates the Secret without changing the pod checksum annotation, so pods will not roll until restarted manually. Because Hub rolls before Relay and Conduit has no dual-HMAC window, expect a brief peer-auth mismatch during sequential rollouts.
  - *Internal TLS certificates:* `modules/conduit-pki` provisions separate Hub (`<hub>-conduit-tls-hub`) and Relay (`<hub>-conduit-tls-relay`) leaf certificates (1-year validity, 60-day `early_renewal_hours = 1440`). Both Hub and Relay hot-reload rotated leaf certificates from the mounted Secret without restarting. Because hop clients read `ca.crt` once at startup, run `kubectl -n <hub>-system rollout restart deployment/<hub>-scion-hub deployment/<hub>-scion-relay` after an apply that replaces the 10-year CA inside its 90-day renewal window.
- **IAM database user (`CLOUD_IAM_SERVICE_ACCOUNT`) and legacy `BUILT_IN` cleanup:**
  - Enable `cloudsql.iam_authentication = on` on the Cloud SQL PostgreSQL instance (`configurations/shared-infra` with `sql_enable_iam_authentication = true`; dynamic flag on PostgreSQL 16, no restart).
  - Provision `<hub>-relay@<project>.iam` as a `CLOUD_IAM_SERVICE_ACCOUNT` user (no password in Terraform state or Secret Manager, not a member of `cloudsqlsuperuser`), set `server.database.relay_role` on the Hub so `AutoMigrate` applies least-privilege table grants automatically, and run the relay's `cloud-sql-proxy` sidecar with `--auto-iam-authn`.
  - When migrating off a legacy `BUILT_IN` `<hub>-relay` role (or disabling the dedicated relay user), `deletion_policy = "ABANDON"` removes the old user from Terraform state without failing on PostgreSQL's `DROP ROLE` privilege check. To remove the abandoned role afterward, connect to the hub database as the `<hub>` PostgreSQL user, revoke its grants, and drop the role:
    ```sql
    REVOKE ALL PRIVILEGES ON ALL TABLES IN SCHEMA public FROM "<hub>-relay";
    REVOKE USAGE ON SCHEMA public FROM "<hub>-relay";
    REVOKE CONNECT ON DATABASE "<hub_db>" FROM "<hub>-relay";
    DROP ROLE "<hub>-relay";
    ```
- **Relay `NetworkPolicy`:** `scion-relay` provides an opt-in relay-only `NetworkPolicy` (`networkPolicy.enabled: true`, default `false`). It selects only relay pods (Hub pods are left unpoliced so GKE standalone NEGs can deliver GFE and GCP health-check traffic directly to Hub pod IPs), restricts TCP `:9443` (`internalTls.port`) ingress to Hub and Relay pods in the same namespace, and omits pod-ingress rules for public port `:8080`. On GKE Autopilot (Dataplane V2), node-originated kubelet `/healthz` probes bypass pod-to-pod `NetworkPolicy` ingress restrictions.

### Cloud Run singleton relay (not HA)

Cloud Run instances cannot be addressed one by one, so a relay on Cloud Run runs as a single instance. It is a distinct availability profile, not HA: a restart drops every session, and clients reconnect but their streams do not resume.

- Set `server.relay.singleton: true` and run the service with `max_instances=1`, `min_instances=1` and `cpu_idle=false`. On Cloud Run (`K_SERVICE` set) the relay refuses to start without the setting. Elsewhere the setting is allowed and labels the relay non-HA.
- The relay lists the feature `singleton` in its `relay_instances` row and logs that it serves as a non-HA singleton.
- At startup it listens first, then retries its self-check for up to 60 seconds, because during a rollout the service URL still reaches the old instance. It registers once it answers itself; if the minute runs out, startup fails.
- The relay exports its metrics like a hub, from its own settings: with `server.hub.observability.metrics_enabled` unset, a set export project (`server.hub.gcp_project_id`) turns export on, and only an explicit `false` keeps it off.
- It never refuses to register because another row has the same internal endpoint. On every heartbeat (15s) it counts the other live, non-draining relays sharing that endpoint and reports the count in the gauge `scion.relay.singleton_endpoint_peers`, with a warning when it goes from 0 to more. A crash-restart overlap clears within about 75 seconds. A count that stays above 0 means two instances are running: alert on it. Hub calls that reach the other instance get `409 relay_target_mismatch` and re-resolve, so an overlap costs availability, never misrouting.

See [Relay Settings](/scion/reference/server-config/#relay-settings-serverrelay) for every setting.
