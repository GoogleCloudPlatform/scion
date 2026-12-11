# Substrate Runtime

This is the in-repo design reference for the `substrate` runtime backend, as
built. It documents what the code in `pkg/runtime` (the `SubstrateRuntime`),
`pkg/runtime/substrate` (the ateapi dialer and router client),
`pkg/sciontool/substrate` and `cmd/sciontool/commands` (the in-actor
`sciontool substrate-serve` control server), `pkg/substratecaps`,
`pkg/substrateenv`, `pkg/config` (`V1SubstrateConfig`), and
`deploy/substrate/` actually rely on. Section numbers below are stable
citation anchors (`substrate-runtime.md §N`); when a section is split further,
the subsection number (`§N.M`) is also stable. Extend this document by adding
sections, not by renumbering existing ones.

Deployment-manifest specifics (placeholders, RBAC, apply order, verification
commands) live in `deploy/substrate/README.md`, not here; this document is
cited from there for the parts that are actually code behavior rather than
operational procedure.

## 1. Architecture and topology

Substrate is a Kubernetes-hosted actor runtime: **actors** (OCI containers in
gVisor or microVM sandboxes) run on a shared pool of **worker** pods, at most
one actor per worker at a time, and can be suspended to object storage (`MEMORY`
fidelity) and resumed onto any free worker. scion maps one agent onto one actor.

```
 hub ──control channel──> scion runtime broker (in-cluster pod)
                              │ gRPC (TLS 1.3, TokenRequest or mTLS)   │ mTLS (:443 -> :8443, :8444 CONNECT)
                              ▼                                        ▼
                     api.ate-system (/substrate.ateapi.v1.Control)  atenet-router ──> actor: sciontool substrate-serve :80
                                                                                        └─ tmux ─ harness (claude, ...)
 actor egress (EgressPolicy: Http / Https / TlsPassthrough) ──> hub, git host, model API, telemetry
```

- **The broker is the existing scion runtime broker binary**, with the
  `substrate` runtime compiled in, deployed as a Kubernetes Deployment inside
  the Substrate cluster (`deploy/substrate/`). It reaches `ateapi`
  (`/substrate.ateapi.v1.Control/*`, TLS 1.3, `dns:///` + `round_robin`)
  using an in-cluster ServiceAccount token obtained via the Kubernetes
  TokenRequest API (audience `api.ate-system.svc` by default) and an optional
  projected mTLS client certificate (`api_client_cert_file`), and verifies
  serving certificates dynamically via `cluster_trust_bundle`, `ca_file`, or
  `servicedns.podcert.ate.dev/identity` `ClusterTrustBundle` listing
  (`pkg/runtime/substrate/dialer.go`, `grpc.go`, `tlssource.go`).
- **The router is Substrate's own `atenet-router`.** `RouterClient`
  (`pkg/runtime/substrate/router.go`) enforces TLS 1.3 mTLS
  (`NewRouterTLSSource`, reloading `router_client_cert_file` per handshake),
  sends port-80 control traffic to `router_endpoint` (`:443` -> `:8443`), and
  tunnels non-80 actor ports via HTTP/1.1 `CONNECT <actor>:<port>` on
  `router_connect_endpoint` (`:8444`), carrying
  `ate-target-actor: <atespace>/<actor>` (`TargetActorHeader`). Transient
  router `503` responses are retried with bounded backoff; pooled CONNECT
  transports are discarded via `DropActor` on actor suspend, resume, and
  delete/cleanup so connections to a previous worker never linger across
  MicroVM migrations. An inbound request to a suspended actor auto-resumes it.
- **The only new code that runs inside the actor is `sciontool substrate-serve`**
  (§5), shipped in the agent image as the template's entrypoint.
- **Why an in-cluster broker, not a remote one:** Substrate v1.0.0 enforces
  authorization on both `ateapi` (OpenFGA `AccessPolicy` + namespace label
  `ate.dev/api-access: "true"`) and `atenet-router` (SPIFFE mTLS via
  `--ingress-allowed-spiffe-ids` on the `atenet-router` Deployment, populated
  at install time from `ate-setup`'s `ATE_INGRESS_ALLOWED_SPIFFE_IDS` /
  `--ingress-allowed-spiffe-ids`). Running the broker in-cluster gives it
  direct Kubernetes `TokenRequest`, projected `PodCertificate`, and projected
  `ClusterTrustBundle` identity alongside internal service DNS without exposing
  `ateapi` or `atenet-router` outside the cluster. Standard `ate-setup`
  installs `NetworkPolicy/atenet-router` allowing `https` (`8443`) and
  `connect-tls` (`8444`) from all namespaces, so SPIFFE mTLS is the primary
  access boundary on `atenet-router`; `cluster/networkpolicy.yaml`'s
  `atenet-router-restrict-ingress` provides additional L3/L4 namespace
  isolation only when `NetworkPolicy/atenet-router` is absent or removed (§5.2).
- **ateapi client:** `go.ate.dev/substrate/api/ateapi/v1` (`v1.0.0`, Go
  package `ateapi`, service `substrate.ateapi.v1.Control`), vendored under
  `third_party/ateapipb/` (imported as alias `ateapipb`) with its license and
  source SHA recorded there, to avoid pulling the upstream module's full
  transitive dependency set into the build.
- **Egress** from the actor is HTTP(S)-only and default-deny without an
  EgressPolicy — see §7. On Substrate v1.0.x `atenet-egress` rejects WebSocket
  upgrades with HTTP 403, so outbound Conduit sessions, port-forward tunnels,
  and `sciontool` autoexpose default to disabled (`websocket_egress: false` in
  `V1SubstrateConfig`, passed as `enable_port_forwarding: false` in
  `POST /scion/v1/bootstrap`). On Agent Substrate v1.1.0-rc.2+ (which carries
  WebSocket over HTTP/1.1 through `atenet-egress`), operators opt in via
  `runtimes.<name>.substrate.websocket_egress: true`; `substrate-serve` then
  enables Conduit / port-forwarding and autoexpose while adding its own control
  server port (`80` by default) to the local denied-port lists.

## 2. Settings and profile keys

`V1SubstrateConfig` (`pkg/config/settings_v1.go`, under
`V1RuntimeConfig.Substrate`) holds every Substrate-specific setting:

| Key | Meaning |
|---|---|
| `api_endpoint` | ateapi Control gRPC endpoint, e.g. `api.ate-system.svc:443`. |
| `router_endpoint` | atenet-router HTTPS (mTLS) base URL for port-80 traffic, e.g. `https://atenet-router.ate-system.svc`. |
| `token_audience` | Audience for the in-cluster ServiceAccount TokenRequest. Defaults to `api.ate-system.svc`. |
| `ca_file` / `cluster_trust_bundle` | Verify `ateapi` (and `atenet-router` when `router_ca_file` is unset) against a PEM file (re-read when its content changes) or a named `ClusterTrustBundle` (refreshed periodically). When both are unset, lists `ClusterTrustBundle`s with signer `servicedns.podcert.ate.dev/identity` and label `podcert.ate.dev/canarying=live` (30s cache TTL, up to 1h stale fallback, `certificates.k8s.io/v1` falling back to `v1beta1`). When both are set, `cluster_trust_bundle` wins. |
| `router_ca_file` | Optional PEM CA bundle specifically for `atenet-router`, re-read when its content changes; falls back to `cluster_trust_bundle` / `ca_file` / CTB list. |
| `router_client_cert_file` | PEM credential bundle (certificate chain and private key) presented to `atenet-router` for mTLS, re-read on every handshake. Defaults to `/run/podidentity.podcert.ate.dev/credential-bundle.pem`. |
| `router_server_name` | Optional TLS server name verified on `atenet-router` (defaults to `router_endpoint`'s host). |
| `router_connect_endpoint` | Optional `CONNECT`-over-TLS `host:port` for actor ports other than 80 (defaults to `<router_endpoint host>:8444`). |
| `api_client_cert_file` | PEM credential bundle presented to `ateapi` for mTLS, re-read on every handshake. Required for default `bootstrap_auth: actor_jwt` so `ateapi` authenticates the broker's SPIFFE ID against `--egress-gateway-spiffe-id` for `Control.MintActorJwt` (`TokenRequest` RBAC remains required because `substrate.Dial` attaches per-RPC bearer credentials alongside mTLS). |
| `bootstrap_auth` | Bootstrap authentication mode (§5.2): `actor_jwt` (default, cryptographic verification using `Control.MintActorJwt`) or `first_bootstrap_wins` (explicit legacy fallback relying on single-shot claim + NetworkPolicy). |
| `actor_jwt_issuer` | Optional HTTPS OIDC issuer URL whose `/.well-known/openid-configuration` and `jwks_uri` publish the signing keys for `Control.MintActorJwt` (§5.2). When unset under `actor_jwt` mode, inferred as `https://idp.<ns>.svc` from `api_endpoint` (`api.<ns>.svc[.cluster.local]`). |
| `sandbox_class` | Deprecated and rejected in Substrate v1.0.0: sandbox class comes from the `WorkerPool`'s `spec.sandboxClasses` (`ate.dev/v1`), selected via `worker_selector`. |
| `sandbox_config_name` | Deprecated and rejected in Substrate v1.0.0: `SandboxConfig` is referenced by the `WorkerPool`'s `spec.sandboxClasses[].configRef`, selected via `worker_selector`. |
| `worker_selector` | Copied into the ActorTemplate's `workerSelector`, matched against a `WorkerPool`'s own `metadata.labels` (not a Pod label — see `deploy/substrate/README.md`). Map keys in YAML settings files should avoid `.` (dots) because `koanf` splits dot-delimited keys during settings loading before `ValidateOperatorOnlySubstrateProfile` runs. |
| `snapshot_storage` | Bucket/prefix sent as the ActorTemplate's `snapshot_config.storage_location`, e.g. `gs://bucket/prefix/` (accepted only with Substrate's `PerTemplateSnapshotLocation` preview gate; omit to use the `ate-api` server's `--snapshot-location`). |
| `egress_allow` | Additional hostnames beyond the hub/git/model/telemetry hosts the runtime always adds (§7). Public FQDNs only — see `ValidateEgressAllow`. |
| `egress_trust_bundle` | Names a single Substrate trust bundle to project into the actor (`egress-mitm.ate.dev` or `system-roots.ate.dev`, §7.1). Mutually exclusive with `egress_trust_bundles`. When set to `egress-mitm.ate.dev` alongside mixed `https` and `tls_passthrough` egress rules, `system-roots.ate.dev` is projected automatically alongside it. |
| `egress_trust_bundles` | Explicit list of Substrate trust bundle names to project into `TrustBundleDataSource.Names` (e.g. `["egress-mitm.ate.dev", "system-roots.ate.dev"]`, §7.1). Mutually exclusive with `egress_trust_bundle`. |
| `egress_default_protocol` | Default TLS protocol for public hosts (and `https://` hub endpoints) not matched by an explicit `egress_rules` entry: `https` or `tls_passthrough`. When empty, defaults to `https` if `egress-mitm.ate.dev` is projected, else `tls_passthrough`. |
| `egress_rules` | Per-host TLS protocol overrides (`https` vs `tls_passthrough`), optional explicit ports (default `[443]`), and optional `atenet-egress` credential header replacement rules (`replace_headers` with `ate-secret://` URIs or `actor_jwt`, plus optional `placeholder_env`/`placeholder_value` to keep raw secrets out of `/scion/v1/bootstrap`, §7.2). Public FQDNs only. |
| `websocket_egress` | Boolean, default `false`. Opt-in for Substrate v1.1.0-rc.2+ clusters whose `atenet-egress` carries WebSocket over HTTP/1.1: sets `enable_port_forwarding: true` in `POST /scion/v1/bootstrap` so `sciontool` enables Conduit agent sessions, port-forward tunnels, and autoexpose. Leave `false` on Substrate v1.0.x. |
| `template_ready_timeout` | Bounds how long `Run` waits for a newly created ActorTemplate to become ready. Go duration string; defaults to 10 minutes. |
| `image_digest_resolution` | Controls how `Run` handles unpinned image references (`""` or `"resolve"`, default: resolve registry-qualified tags to immutable `@sha256:...` digests via OCI Distribution v2; `"strict"`: refuse any unpinned image without contacting a registry). |
| `image_digest_allowed_registries` | Optional allowlist of public registry authorities (exact `host[:port]` or single-level `*.domain[:port]`) permitted for tag-to-digest resolution. When empty, any validated public registry hostname is permitted. |
| `image_digest_cache_ttl` | In-memory TTL for resolved tag-to-digest mappings (Go duration string; defaults to `5m`, `"0s"` disables caching, max `24h`). |
| `state_namespace` | Optional Kubernetes namespace (DNS-1123 label) where the broker persists per-actor state Secrets (`scion.dev/substrate-actor-state`, labeled `scion.dev/substrate-state=actor`) storing `substrateAgentRecords`, `substrateControlTokens`, and bounded `substrateExecSecrets`. Defaults to the broker pod's own namespace (`/var/run/secrets/kubernetes.io/serviceaccount/namespace`) when running in-cluster. |
| `template_gc_interval` | How often the broker sweeps unused Scion-managed ActorTemplates. Go duration string; defaults to `1h`; minimum non-zero value `1m`; `"0s"` disables background template GC. |
| `template_gc_ttl` | Minimum idle age (since creation, update, or last observed use) before an unreferenced Scion-managed ActorTemplate is eligible for TTL eviction. Go duration string; defaults to `24h`; `"0s"` disables TTL eviction. |
| `template_gc_max_count` | Optional per-atespace cap on Scion-managed ActorTemplates; when positive and an atespace exceeds this count after TTL eviction, the oldest unreferenced templates are evicted (LRU). `0` disables count-based eviction. |

**Selection is explicit only.** `pkg/runtime/factory.go`'s `substrate` case
is reachable only when a profile names it; there is no auto-detect branch
(unlike `docker`/`podman`/`cloudrun*`, which Linux auto-detection can
select). A settings
profile is free to name its `substrate` runtime entry anything (e.g.
`substrate-prod`, `substrate-nip`); `SubstrateRuntime.Name()` always reports
the literal `"substrate"` regardless, because that is the value the broker's
substrate-only code paths (e.g. the PTY-attach handling in
`pkg/runtimebroker/pty_handlers.go`) key off. Delete and stop resolution
(§9) does not key off `Name()` at all — it is project-ID-scoped uniformly,
on every runtime.

`NewSubstrateRuntime` memoizes one `*SubstrateRuntime` (and its dialed gRPC
`ClientConn`) per distinct `V1SubstrateConfig` for the life of the broker
process — see the memoization comment on `substrateRuntimesMu`
(`pkg/runtime/substrate_runtime.go`). Both CAs (`ca_file`/`router_ca_file`
re-read on change, or `ClusterTrustBundle` refreshed every 30s with up to 1h
stale fallback) and `PodCertificate` client bundles (`GetClientCertificate`
re-read on every handshake) reload dynamically without restarting the broker
(`pkg/runtime/substrate/tlssource.go`).

**The runtime block is operator-only.** Every key in the table above —
endpoints, CA/trust-bundle/client-cert paths, token audience, `egress_allow`,
everything under a `type: substrate` entry in `runtimes.<name>` — must be
defined in
the broker's own operator (global, `~/.scion`) settings, never in a
project's merged settings (an in-repo `.scion/settings.*`, or a hub-managed
project's own settings file). A project may only *select* an
operator-defined substrate profile by name (its own `active_profile`, or
the `profile` a create/start request names); it may never define or
override the runtime block itself. `pkg/runtime.GetRuntime` enforces this
(`ValidateOperatorOnlySubstrateProfile`) by comparing the project-merged
resolution against a `LoadGlobalSettings`-only resolution for the same
name and refusing construction outright — a clear config error, never a
silent merge or a silent fallback — on any mismatch. This exists because
the runtime block crosses the broker's trust boundary into the actor's
bootstrap payload (hub token, resolved secrets) and egress policy: letting
project-merged settings control it would let a repo redirect that payload
to an attacker endpoint or widen egress arbitrarily, the same class of risk
`resolveHubEndpointForCreate` (`pkg/runtimebroker/hubenv.go`) already
refuses for the hub endpoint.

## 3. ActorTemplate mapping

Templates are **generic and content-addressed**, never per-agent: per-agent
configuration (env, secrets, home files) is pushed after the actor starts,
via bootstrap (§5), not baked into the template. This keeps secrets out of
Substrate's Postgres and out of golden snapshots, and lets every agent on the
same image/resources/sandbox share one template.

- **Image must be digest-pinned** (`@sha256:<64 lowercase hex chars>`),
  with automatic OCI tag-to-digest resolution by default:
  - Already digest-pinned references (`<image>@sha256:<64hex>`) pass through
    without contacting any registry.
  - When `image_digest_resolution` is unset or `"resolve"` (default),
    `Run` resolves registry-qualified tagged (or untagged `:latest`) image
    references via OCI Distribution v2 (`HEAD /v2/<repo>/manifests/<tag>`
    with bounded `GET` fallback) using an SSRF-hardened HTTPS client
    (public-FQDN validation, private/loopback/metadata/CGNAT IP blocking at
    dial time, HTTPS-only redirects and token realms, Docker `config.json`
    + GCP ADC auth scoped to verified GCP registry hosts, singleflight
    deduplication, and bounded TTL caching). The resolved `@sha256:...`
    reference replaces `cfg.Image` before `substrateTemplateName`,
    `buildActorTemplate`, and `recordAgentState` run.
  - Bare image names without an explicit registry host (e.g.
    `scion-gemini-cli:latest` when `image_registry` is not configured)
    fail closed without probing Docker Hub.
  - Setting `image_digest_resolution: strict` disables network resolution
    and requires callers/templates to supply a pinned `@sha256:...` digest
    directly.
  - Deterministic digest validation and resolution refusals (unpinned in
    strict mode, bare image, invalid reference/digest, disallowed/unsafe
    registry, tag not found 404, registry auth failure 401/403) return a
    typed `*runtime.ImageDigestError` wrapped in `*runtime.LaunchFailure`
    (`api.LaunchCodeImageDigestRequired = "image_digest_required"`),
    surfacing as HTTP `422 Unprocessable Entity` cleanly through the
    broker, Hub, and CLI/API rather than an opaque `500`/`502`
    `runtime_error`. Transient upstream registry errors return `502`
    `image_digest_required` from the broker, which the Hub wraps as `502`
    `runtime_error` (preserving `(image_digest_required)` in the message
    for CLI `brokerFailureCategory` rendering). Invalid Substrate resource
    limits return `*runtime.ResourceLimitsError` (`400 validation_error`).
- **Template name** = `scion-` + the first 12 hex characters of
  `sha256("v1", image reference (digest-pinned), worker_selector,
  snapshot storage, effective template resource limits (`cpu_millicores`,
  `memory_bytes`), snapshot fidelity (`SNAPSHOT_FIDELITY_MEMORY`), golden
  snapshot mode (`GOLDEN_SNAPSHOT_MODE_ENABLED`), the container's added
  capabilities, substrate-serve entrypoint version (`substrate-serve/v3`), the
  container's wakeup probe)`, plus the bootstrap authentication parameters
  (`bootstrap_auth` mode, and in `actor_jwt` mode the issuer, audience, and
  `sha256` of the canonicalized public JWKS), plus the resolved trust bundle
  names and `substrateenv.TrustBundleVarNames` appended only when trust-bundle
  projection is enabled. Same
  inputs always produce the same name, so concurrent `Run`s for the same
  effective template converge on one `CreateActorTemplate` instead of racing to
  create distinct ones. The entrypoint version is folded in so a change to the
  `substrate-serve` wire protocol forces a new template rather than reusing
  golden state built against an older one; resources are resolved to their
  effective millicore/byte limits (defaulting to `2` CPU / `4Gi` memory when
  unset, matching `buildActorTemplate`) before hashing so a default change
  never silently reuses a stale golden template. Folding the canonical JWKS
  digest into the template name ensures signing key rotation creates a fresh
  template carrying the new public keys rather than reusing a golden snapshot
  baked with stale keys. Resolved trust bundle names and CA env var names are
  appended only when trust-bundle projection is enabled, since enabling or
  changing them changes `buildActorTemplate`'s output (the `system-info` volume
  and container Env — see §7.1), while per-actor `egress_rules` credential URIs
  that do not change the trust bundle list reuse the existing golden template.
- **Contents:** one container running the pinned image, command
  `["/usr/local/bin/sciontool", "substrate-serve"]`, `Env` carrying no secrets
  and no per-agent config ever — only cluster-wide public verification settings
  (`SCION_SUBSTRATE_BOOTSTRAP_JWT_ISSUER`, `SCION_SUBSTRATE_BOOTSTRAP_JWT_AUDIENCE`,
  `SCION_SUBSTRATE_BOOTSTRAP_JWT_JWKS` in `actor_jwt` mode, or
  `SCION_SUBSTRATE_BOOTSTRAP_ALLOW_FIRST_WINS=1` in `first_bootstrap_wins` mode)
  and the fixed CA-bundle paths when `egress_trust_bundle` or
  `egress_trust_bundles` is set (see §7.1); template-level `resources.limits`
  (`cpu_millicores` and `memory_bytes`, both required > 0 in Substrate v1, from
  `cfg.Resources` limits -> requests -> defaults `2`/`4Gi`); one `durableDir`
  volume at `/workspace`; in `actor_jwt` mode (and/or when `egress_trust_bundle`
  or `egress_trust_bundles` is set), a read-only `system-info` volume at
  `/run/ate` projecting per-actor identity metadata (`ActorMetadataDataSource` →
  `/run/ate/actor/{atespace,name,uid}`, regenerated on every `Run` and `Restore`
  and never persisted in golden snapshots) and, when trust-bundle projection is
  enabled, the gateway trust bundle(s); `snapshot_config`
  (`preferred_fidelity` = `SNAPSHOT_FIDELITY_MEMORY`,
  `golden_snapshot_config.mode` = `GOLDEN_SNAPSHOT_MODE_ENABLED`, optional
  `storage_location` from `snapshot_storage`); `worker_selector` from config
  (the `WorkerPool` supplies `sandboxClasses[].configRef` in v1); a
  `wakeup_probe` (`WakeupProbe` / `HttpGetAction`) on `GET /scion/v1/healthz`
  port 80 (timeout 120s), so every wakeup, including the golden actor's first
  boot, waits for `substrate-serve` to answer. A miss crashes the actor, so an
  image whose entrypoint exits fails at template time instead of producing a
  golden that cannot be restored. (Substrate's API guide also states that a
  template whose containers all declare a probe has its golden snapshot taken
  once the probe answers, rather than after a fixed warm-up delay.)
- **Creating a template boots a golden actor and snapshots it.**
  `ensureActorTemplate` calls `GetActorTemplate`, checkpoints
  `actor_template` and emits `actor_template` launch progress before
  `CreateActorTemplate` if missing, then polls `GetActorTemplate` until the
  golden snapshot is ready (bounded by `template_ready_timeout`, default 10
  minutes, honoring `ctx` cancellation) before `Run` proceeds to
  `CreateActor`. A cold template build can take on the order of a minute;
  with async launch (§4) the create request returns immediately while the
  golden builds in the background, and pre-warming remains optional for lower
  first-create latency (see `deploy/substrate/OPERATIONS.md`).
- **Periodic ActorTemplate garbage collection.** `SubstrateRuntime` implements
  `runtime.TemplateGarbageCollector` (`pkg/runtime/substrate_template_gc.go`),
  driven by the broker's background `templateGCSweeper`
  (`pkg/runtimebroker/template_gc_sweep.go`, scheduled one full
  `template_gc_interval` after startup/discovery, never at `t=0`). Each sweep
  lists all `ActorTemplate`s, `Actor`s, and `Tag`s across the cluster
  (fail-closed: if any list RPC fails, nothing is deleted), scopes strictly to
  Scion-managed templates (`scion-` atespace and `scion-` template name), and
  never deletes a template referenced by any actor in any state (running,
  suspended, suspending, resuming, crashed, reverting, deleting), any actor
  snapshot (`ActorStatus.Snapshots[].ActorTemplateUid`), any actor's
  `SourceTag`, any external non-golden `Tag` (failing closed per atespace if a
  non-golden tag has no template UID), an in-flight `Run` pin, or an
  in-progress golden build younger than `template_ready_timeout`. A template's
  own `golden_tag` is excluded from external tag checks because
  `DeleteActorTemplate` deletes it atomically with the template. Remaining
  templates are evicted if their golden snapshot failed, if an unready build
  has exceeded `template_ready_timeout`, if idle age reaches `template_gc_ttl`,
  or if per-atespace count exceeds `template_gc_max_count` (LRU by idle age),
  using `DeleteOptions{Uid}` preconditions.

## 4. Runtime lifecycle

`SubstrateRuntime` implements `runtime.Runtime` alongside the optional
`runtime.Suspender` (`pkg/runtime/suspender.go`, `pkg/runtime/substrate_suspend.go`),
`runtime.ResourceAbsenceChecker`, `runtime.ListedObjectHandler`
(`pkg/runtime/resource_presence.go`), `agent.UIDPreconditionDeleter`
(`DeleteResource` in `pkg/runtime/launch_resources.go`), and
`runtime.TemplateGarbageCollector` (`pkg/runtime/substrate_template_gc.go`)
capabilities:

| Method | Behaviour |
|---|---|
| `Name()` | Always `"substrate"` (§2). |
| `Run(cfg)` | Steps below (or in-place `runResume` when `cfg.Resume` is true and the actor exists). |
| `Delete(ref)` | See §9. |
| `DeleteResource(h)` / `ResourceAbsent(h)` / `ListedObjectHandle(o)` | Implements UID-preconditioned async-launch cleanup and ownership reconciliation for `api.ResourceKindSubstrateActor` handles (`Namespace: atespace`, `Name: actorName`, `UID: ResourceMetadata.uid`). `DeleteResource` verifies `GetActor`'s UID matches `h.UID` before deleting the actor's `default` `EgressPolicy` first (passing its cached policy UID precondition, or fetching via `GetActorEgressPolicy` and re-verifying `GetActor` when the cache is cold) and then `DeleteActor` with `DeleteOptions{Uid: h.UID}`, returning `nil` on `NotFound` or verified UID replacement (`Aborted` / `FailedPrecondition` confirmed via `GetActor`) without touching a replacement actor's state, while returning an error for retry on transient actor-lease contention (`Aborted` with matching UID). |
| `TemplateGCInterval()` / `CollectUnusedTemplates(ctx)` | Implements `runtime.TemplateGarbageCollector` (§3). |
| `Stop(ref)` | Same as `Delete`: an explicit stop deletes the actor rather than faking a stopped container. Checkpointing without discarding state goes through `Suspender.Suspend` (`POST /api/v1/agents/{id}/suspend` on the broker when `hub.native_suspend` is enabled). |
| `SuspendSupported()` / `Suspend(ref)` / `Resume(ref)` | Implements `runtime.Suspender`: `SuspendSupported()` returns `true`. `Suspend` calls `SuspendActor` with `DURABILITY_MODE_SYNCHRONOUS` (checkpointing `SNAPSHOT_FIDELITY_MEMORY` + durable `/workspace`), polls `GetActor` through `ACTOR_STATE_SUSPENDING` until `ACTOR_STATE_SUSPENDED`, and drops pooled router `CONNECT` tunnels via `DropActor` while keeping the actor, its egress policy, and its in-memory control token/record (already-`SUSPENDED` is idempotent; `NotFound` wraps `ErrSuspendTargetGone` so the broker answers with the stop envelope). `Resume` checks `GetActor`, enforces `ref.RunID` (`ErrRunMismatch`), wraps `NotFound` or non-resumable state in `ErrNotSuspended`, waits for any in-flight `SUSPENDING` to settle, calls `ResumeActor`, polls until `ACTOR_STATE_RUNNING`, drops pooled router tunnels, and polls `/scion/v1/healthz` (`awaiting-bootstrap` returns `errSubstrateMemoryNotRestored` so callers re-start through `Run` with `cfg.Resume`). |
| `List(labelFilter)` | `ListActors` across all atespaces (paginated via `ListOptions{PageSize: 1000, PageToken}`), keeping only actors in a `scion-`-prefixed atespace (`substrateAtespacePrefix`) — `List` has no project context to scope the call. When a durable state store is configured (default in production), `List` refreshes from the shared Kubernetes Secret store (`scion.dev/substrate-state=actor`, generation-checked against concurrent local writes/deletes and failing closed if the store errors) so pre-restart actors and actors started on other broker replicas are resolved cleanly. `ACTOR_STATE_SUSPENDED` maps to `Phase: "suspended"` (`state.PhaseSuspended`), so `pkg/agent`'s `Start` pre-clean keeps natively suspended entries on `Resume` (even if the broker pod restarted and lost its ephemeral local agent directory). Substrate actors carry no labels of their own, so `AgentInfo` for a **record-having** actor (one with a local or persisted record keyed by actor UID) reports the real agent slug as `Name`/`"scion.name"`. A **record-less** actor (no local or persisted record — e.g. created before persistence shipped or whose state Secret was deleted) is reported under its raw Substrate actor name (`scion-<uuid>`, or legacy `<project>--<agent>`) instead, deliberately: it is never resolvable by a caller-supplied slug or project filter at all, so it can appear in an unfiltered listing without ever being actioned by the wrong caller (§9, §10). When a `"scion.name"` filter has no project-scoping key alongside it and more than one record-having actor shares that slug, `List` excludes all of them rather than guessing (§9). |
| `GetLogs(id)` / `GetLogsTail(id, tail)` | `GET /scion/v1/logs` (with `?lines=<tail>` when `tail > 0`, implementing optional `runtime.TailLogsRuntime`) via the router, authorized with the `control_token` minted at bootstrap (§5.3), header `ate-target-actor: <atespace>/<actor>` (§1). On cache miss (post-restart or another replica) or HTTP `401` after a cross-replica token rotation (re-bootstrap), loads the actor's persisted Secret (`scion-substrate-actor-<sha256(id)[:32]>`) in O(1) and retries once on rotated tokens. Checks `GetActor` first and requires `ACTOR_STATE_RUNNING` so reading logs never triggers an unintended router auto-resume on a suspended actor. Never reads shared worker pod logs (`pods/log`). Error output is redacted against merged local + persisted `exec_secrets` and `control_token`. If an older actor image returns Go's default `404 page not found` (or `501`), wraps `ErrLogsNotSupported` so the broker degrades cleanly to HTTP 501 `runtime_logs_unsupported`. |
| `Exec(id, argv)` | `POST /scion/v1/exec` via the router, authorized with the `control_token` minted at bootstrap (§5.3), header `ate-target-actor: <atespace>/<actor>` (§1). On cache miss (post-restart or another replica) or HTTP `401` after a cross-replica token rotation (re-bootstrap), loads the actor's persisted Secret (`scion-substrate-actor-<sha256(id)[:32]>`) in O(1) and retries once on rotated tokens. Error output is redacted against merged local + persisted `exec_secrets` and `control_token`. Returns stdout; a non-zero exit becomes an error that includes stderr. |
| `DialPTY(id, cols, rows)` / `SupportsAttach()` | Implements `runtime.AttachCapableRuntime` (`SupportsAttach() == true`) and `runtime.PTYDialerRuntime` (`DialPTY` upgrades `GET /scion/v1/pty?cols=...&rows=...&session=scion&user=scion` over `atenet-router` using the `control_token` resolved from memory or persisted actor Secret — retrying once on HTTP `401` after cross-replica token rotation — and `ate-target-actor` header). The broker's direct-connect (`LocalPTYSession`) and control-channel (`StreamPTYHandler`) PTY bridges dial `DialPTY` and probe tmux readiness / post-exit state via `rt.Exec`, and `StaticCapabilities` advertises both `Attach: true` and `WebPTY: true`. When `websocket_egress: true` and `hub.conduit` are enabled, Conduit's `STREAM_KIND_PTY` path is also available. |
| `Attach`, `Sync`, `GetWorkspacePath` | Direct local CLI `Attach` returns an error directing callers to the Hub/broker PTY endpoint; `Sync` and `GetWorkspacePath` return errors naming the hub workspace API. |
| `ImageExists` / `PullImage` / `ImageID` / `RemoveImage` | `true` / no-op / return the digest / no-op — Substrate pulls the image itself from the template. |
| `ExecUser()` | `"scion"`. |

**`Run(cfg)` steps:**

1. Validate pre-flight before touching the Substrate control plane:
   validate `cfg.Resources` (`substrateTemplateLimits`, returning
   `*ResourceLimitsError` on invalid CPU/memory quantities), validate or
   resolve `cfg.Image` to a pinned `@sha256:...` digest (§3), build
   `start_cmd` (`buildSubstrateStartCmd`, using the same shared helper the
   docker/k8s runtimes use), and assemble the bootstrap `files` payload
   (`buildBootstrapFiles`: composed home + `ResolvedAuth.Files` + file-type
   secrets, §5.4). Any deterministic validation failure returns immediately
   with zero `ateapi` RPCs.
2. Compute `atespace = "scion-" + first 32 lowercase hex chars of sha256(cfg.ProjectID)`
   (`substrateAtespaceName` in `pkg/runtime/substrate_runtime.go`, 128-bit
   digest, 38 chars total — always a valid Kubernetes short name, avoiding
   prefix-truncation and sanitization collisions). `CreateAtespace` if missing,
   treating `AlreadyExists`
   as success.
3. Ensure the content-addressed ActorTemplate exists and its golden snapshot
   is ready (§3), pinning it in-flight until `CreateActor` finishes so a
   concurrent template GC sweep cannot evict it. On a cold build, checkpoint
   `actor_template` and report `actor_template` progress before
   `CreateActorTemplate`.
4. Checkpoint `actor_create`, mint a unique UUID-based actor name
   (`scion-<uuidv4>`, never reusing the agent slug or a prior deleted actor name
   so `atenet-egress`'s per-actor `EgressPolicy` cache keyed by `(atespace,
   actor_name)` cannot bleed across deletions —
   `agent-substrate/substrate#3267`/`#4022`), call `CreateActor(atespace/actor,
   template)`, and report `ResourceHandle{Kind: substrate_actor, Namespace:
   atespace, Name: actorName, UID: actorUID}` to `OnResourceCreated` /
   `ObserveResourceCreated`. A live duplicate recorded actor or an
   `AlreadyExists` collision surfaces as `agent.ErrContainerNameInUse`.
5. `CreateActorEgressPolicy` (§7), recording the egress policy UID for
   UID-preconditioned cleanup.
6. Report `container_start` progress, call `ResumeActor`; if the response does
   not already report `ACTOR_STATE_RUNNING`, poll `GetActor` until `RUNNING`
   (bounded).
7. Report `startup_gate` progress, poll `GET /scion/v1/healthz` via the router
   until `awaiting-bootstrap` (bounded backoff).
8. `POST /scion/v1/bootstrap`: env — see §5.3; `files` (§5.4) and `start_cmd`
   assembled pre-flight in step 1. Generate a random 32-byte hex
   `control_token`, persist the atomic per-actor Kubernetes `Secret`
   (`record.json` — including `Atespace`, `ActorName`, and `ContainerName` —
   `control_token`, and bounded `exec_secrets.json`) before posting
   `/scion/v1/bootstrap` so a crash immediately after the one-shot bootstrap
   cannot lose the token (rolling back both actor and Secret on any failure),
   and cache it in process memory.
9. Return `<atespace>/<actor>` as the runtime ID (the same string
   `splitSubstrateID` parses back into atespace/actor for every later call).

**In-place resume (`Run` with `cfg.Resume`):** before creating an atespace or
template, when `cfg.Resume` is true `Run` syncs persisted actor state for the
project's atespace (when a state store is configured, failing closed if the
store errors) and resolves the existing actor from `substrateAgentRecords`
(matching `(atespace, cfg.ProjectID)` and agent slug / container name), then
calls `GetActor(atespace/actorName)`. If no live recorded actor matches, it
checks a legacy `GetActor(atespace/cfg.Name)` (pre-UUID actors) and then probes
`RecordlessActors(cfg.ProjectID)`, failing closed if any non-`DELETING`
record-less actor exists in the project's atespace (so a pre-persistence actor
or a deleted state Secret never silently abandons a suspended UUID-named
actor). Only when no actor exists to resume does it fall through to the fresh
9-step launch above. Otherwise `runResume` refreshes the actor's persisted
Secret (when a state store is configured, failing closed if the store errors)
and fails closed before making any control-plane mutation if neither memory nor
persisted storage holds a `substrateAgentRecords[uid]` entry and
`control_token` for the actor (e.g. a pre-persistence actor whose Secret was
never written) or if the recorded `scion.agent_id` does not match
`cfg.Labels["scion.agent_id"]`. When those ownership checks pass, `runResume`
verifies the actor is in a resumable state (`SUSPENDED`, `SUSPENDING`,
`RESUMING`, or `RUNNING`), reconciles the `default` `EgressPolicy`
(`GetActorEgressPolicy` + `UpdateActorEgressPolicy` on `AlreadyExists` when
rules changed), calls `resumeActor` (dropping pooled router tunnels), and
checks `/scion/v1/healthz` (best-effort re-suspending via `SuspendActor` if a
formerly non-running actor was woken and a subsequent resume step fails):
- If `healthz` reports `running` (memory snapshot restored), `runResume`
  atomically writes the start's freshly minted `~/.scion/transport-token` and
  `~/.scion/scion-token` (`0600`, writing `transport-token` before
  `scion-token` so `sciontool`'s file watcher reloads both together) via
  `ExecWithStdin` (`refreshHubCredentials`, since the Hub revoked prior tokens
  on suspend), signals `SIGUSR2` best effort, merges prior + new
  `substrateExecSecrets` redaction candidates, persists the updated record and
  merged secrets to the actor's Kubernetes Secret while keeping the existing
  `control_token`, updates the local cache, and notifies `cfg.OnMemoryRestored`.
- If `healthz` reports `awaiting-bootstrap` (volumes restored without memory),
  `runResume` re-bootstraps the existing actor in place with a freshly minted
  `control_token` (persisting the new state before `/bootstrap` and rolling back
  on non-hijack failure, or deleting the actor and Secret if another
  bootstrapper wins a 409 race).

**Cleanup on failure:** on synchronous creates, if any step after `CreateActor`
fails, `Run` deletes the egress policy and actor (best effort, UID-preconditioned)
before returning the error. On async launches (`OnResourceCreated` set), `Run`
records the `substrate_actor` handle immediately after `CreateActor` and leaves
cleanup on post-create failure, cancellation, or timeout to the broker's
`CleanupLaunch` (`DeleteResource`, gated on Hub confirmation so a completed or
superseded launch is never torn down); the sole exception is a `409` bootstrap
hijack (§5.2), which still deletes the compromised actor immediately with its
UID precondition. In-place resume (`runResume`) checkpoints `launching` before
mutating egress policy or resuming and does not register the pre-existing actor
with `OnResourceCreated`, so a failed resume re-suspends rather than destroying
the actor and its `/workspace`.

**Error hygiene:** see §6.

## 5. Bootstrap protocol and the in-actor control server

`sciontool substrate-serve` (`cmd/sciontool/commands/substrate_serve.go`,
package `pkg/sciontool/substrate/`) is the ActorTemplate's entrypoint. It
listens on `:80`, the port the router targets by default, and is compiled
into the same `sciontool` binary as every other subcommand.

### 5.1 Endpoints

- `GET /scion/v1/healthz` — no auth. Always HTTP 200 for `GET` (`405` for any
  other method); the body's `state` field
  is one of `awaiting-bootstrap`, `running`, or `init-failed` (entered when
  the in-process init exits non-zero after a successful bootstrap; the
  control server stays up regardless — see §10). Never returns data.
- `POST /scion/v1/bootstrap` — accepted once per process lifetime, only in
  `awaiting-bootstrap`. Auth: the nonce (§5.2). Effect: write the files
  (§5.4), set the env, re-run the rootfs fixup (`fixupRootfsForScion`, a
  normally-no-op safety net — traversability and home ownership must hold
  before the next step), run the synchronous privilege-drop precondition
  check, and run the **existing** `sciontool init` path in-process (the same
  `InitRunner` seam the cmd layer already has, reused rather than forked).
  The server keeps serving afterwards. Responses: `409` if already
  bootstrapped, `401` on a missing/empty bearer (or, with a real verifier, a
  wrong one), `400` for an undecodable request body, `422` for a rejected
  file path (§5.5), `413` over the size cap (§5.4), `500` if a bootstrap file
  fails to write or the privilege-drop precondition fails
  (`privilegeDropPreconditionFailedMsg`).
- `POST /scion/v1/exec` — auth: `Bearer <control_token>` from bootstrap.
  Body `{"argv":[...], "user":"scion", "timeout_s":N}` (`"root"` is refused;
  the endpoint only ever runs the agent workload), response
  `{"stdout":"...","stderr":"...","exit_code":N}`. Output is capped at 4 MiB
  per stream (truncated, with a flag on the response). Runs as the scion
  user via a direct `syscall.Credential` drop (`runExec`), never `su`.
- `GET /scion/v1/logs` — auth: `Bearer <control_token>` from bootstrap (same
  gate as `/exec`, so it remains readable even after `init-failed`). Optional
  query parameter `?lines=N` (`0 <= N <= 10000`, matching
  `api.MaxAgentLogTail`). Reads a bounded tail (up to `MaxLogsBytes` = 4 MiB,
  seeking directly near EOF in O(1) for larger files and trimming any split
  leading line) of the fixed `/home/scion/agent.log` file — never from any
  caller-supplied path or environment variable. Opens every path component
  with `O_NOFOLLOW` via `pkg/sciontool/dirfd` (`O_NONBLOCK|O_CLOEXEC` on the
  leaf) and enforces `fstat` regular single-link file (`S_IFREG && Nlink == 1`),
  refusing symlinks, hardlinks, FIFOs, devices, and directories with HTTP
  `422` and a fixed path-free message. A missing `agent.log` returns `200 OK`
  with `{"logs":"","truncated":false}`.
- `GET /scion/v1/pty` — auth: `Bearer <control_token>` from bootstrap,
  WebSocket upgrade carrying `wsprotocol` `data`/`resize`/`ping` frames.
  Accepts `user=scion` (default `"scion"`, rejects any other user),
  `session=scion` (default `"scion"`, rejects any other session), and
  `cols`/`rows` (`1..4096`, defaults `80x24`). Attaches to the `"scion"` tmux
  session on a pollable PTY as the dropped-privilege `scion` user with
  `rootexec.Resolve("tmux")`, `rootexec.Env(...)`, and `procreap` PID
  registration; sends close `1000` on clean exit `0` and `4410` otherwise.

Not currently supported: `/rehydrate`, `/tunnel/open`.

### 5.2 Nonce

`bootstrapNonce` is the single call site for the bootstrap request's bearer
value, so the broker only ever has one place to change how it is derived.
`sciontool substrate-serve` defaults to fail-closed (`DenyAllNonceVerifier`)
when neither JWT verification nor explicit first-bootstrap-wins opt-in is
configured; invalid or contradictory auth flags fail startup.

Two configured modes exist (`V1SubstrateConfig.BootstrapAuth`):

- **Default: `actor_jwt` (`ActorJWTNonceVerifier` + `Control.MintActorJwt`).**
  Before ensuring the `ActorTemplate`, the broker fetches the cluster's public
  JWKS via OIDC Discovery (`<actor_jwt_issuer>/.well-known/openid-configuration`
  → `jwks_uri`, cached with TTL and singleflight refresh, authenticated against
  the broker's `servicedns` CA for in-cluster `.svc` issuers or OS roots for
  external HTTPS issuers), canonicalizes the public-key-only JWKS, and embeds
  the issuer, audience (`scion-substrate-bootstrap`), and canonical JWKS in the
  `ActorTemplate` container `Env` (hashed into `substrateTemplateName`) along
  with an `ActorMetadataDataSource` projecting `/run/ate/actor/{atespace,name,uid}`.
  At bootstrap time (both fresh `Run` and volume-only `Resume` re-bootstrap),
  the broker calls `ateapi`'s `Control.MintActorJwt` RPC for `<atespace>/<actor>`
  with audience `scion-substrate-bootstrap` (300s expiry) and sends the minted
  JWT as the `Authorization: Bearer` token on `POST /scion/v1/bootstrap`.
  `sciontool substrate-serve` scrubs `SCION_SUBSTRATE_BOOTSTRAP_*` from its
  process environment after loading the verifier (so child processes and
  workloads never inherit them, and `POST /scion/v1/bootstrap` refuses to
  override them), and on every `Verify` call verifies:
  1. Compact JWS structure, asymmetric algorithm allowlist (`ES256/384/512`,
     `RS256/384/512`), `typ` (`""` or `"JWT"`), and signature against the
     embedded JWKS by `kid` (with key-type/algorithm pinning).
  2. Exact `iss`, `aud` (`scion-substrate-bootstrap`), required `jti`/`exp`/
     `nbf`/`iat` (`exp > iat`, 1-minute clock skew tolerance).
  3. Actor claim type: rejects `worker-for-actor.ate.dev` tokens (even when
     paired with `actor.ate.dev`), requires `actor.ate.dev` with non-empty
     `atespace`, `actorName`, `actorUID`, empty `node`, and matching
     `sub == "actor/<atespace>/<actorName>"`.
  4. Live actor identity binding: reads `/run/ate/actor/{atespace,name,uid}`
     from disk on each `Verify` call (never cached at startup, so golden
     snapshot restores verify against the live target actor's identity;
     symlinks and non-regular files are refused) and compares all three values
     in constant time.
  Invalid, expired, wrong-audience, wrong-actor, or unauthenticated calls
  return HTTP `401` without consuming the single-shot bootstrap slot.
  Signing-key rotation: new launches automatically refresh the broker's cached
  JWKS and build a new content-addressed `ActorTemplate` carrying the rotated
  keys. If an older suspended actor later undergoes a volume-only resume
  (requiring re-bootstrap) after the signing key baked into its original
  template has been retired, re-bootstrap fails with HTTP `401` and instructs
  the operator to delete and recreate the agent.
  Authorization note: `ateapi` gates `Control.MintActorJwt` on
  `egress_gateway` (`--egress-gateway-spiffe-id` /
  `ATE_EGRESS_GATEWAY_EXTRA_SPIFFE_IDS`) over mTLS (`api_client_cert_file`);
  see `deploy/substrate/README.md`.
- **Explicit fallback: `first_bootstrap_wins` (`FirstBootstrapWinsVerifier`).**
  Selected only when `bootstrap_auth: first_bootstrap_wins` is set in operator
  settings (passing `SCION_SUBSTRATE_BOOTSTRAP_ALLOW_FIRST_WINS=1` in the
  template). The control server accepts any **non-empty** bearer token (a
  missing or empty `Authorization: Bearer` header is rejected with `401` before
  the verifier is consulted — `bearerToken`), and the single-shot "first
  bootstrap wins" check (§5.1, `409` on a second attempt) is the actual guard.
  This is acceptable only together with `atenet-router`'s mandatory SPIFFE mTLS
  allowlist (`--ingress-allowed-spiffe-ids`) and worker-side NetworkPolicies
  (plus optional router NetworkPolicy narrowing when `ate-setup`'s built-in
  `NetworkPolicy/atenet-router` is removed; see `deploy/substrate/README.md`) —
  the race window is otherwise any in-cluster caller able to reach the router
  before the broker's own bootstrap call.
  **A `409` from `/bootstrap` is treated as a compromise in both modes:** the
  broker deletes the actor and fails `Run` with a clear error.

Threat model for `egress_allow` validation (§7) ties back to this: Substrate's
egress default-deny plus the actor's own EgressPolicy is what keeps an actor
off the router and other in-cluster services in the first place; an
`egress_allow` entry that reached either would weaken defense-in-depth (and
defeat the fallback nonce's NetworkPolicy assumption), which is why
`V1SubstrateConfig.Validate` rejects CIDRs, catch-alls and internal-shaped
hostnames outright.

### 5.3 Bootstrap payload

```jsonc
{
  "env": {"K": "V", ...},
  "files": [{"path": "/home/scion/.claude/...", "mode": 384, "content_b64": "..."}],
  "start_cmd": "tmux new-session ... ",
  "control_token": "<random 32B hex>",
  "enable_port_forwarding": false
}
```

- `env` = `cfg.Harness.GetEnv()` (when a harness is set) + `GetTelemetryEnv()`
  when telemetry is enabled (the `cfg.TelemetryEnabled` gate in
  `buildBootstrapEnv`), since every other runtime includes these and
  the harness needs the model, task and telemetry env they carry to start at
  all, + `cfg.Env` + `ResolvedAuth.EnvVars` + env-type `ResolvedSecrets`, plus
  `SCION_RUNTIME=substrate` and
  `SCION_HOST_UID`/`SCION_HOST_GID`, both fixed at `1000` (the actor image's
  built-in `scion` user), so `sciontool init`'s privilege-drop path has a
  target UID/GID to drop to — Substrate's workspace is never bind-mounted
  from the broker's own filesystem, so there is no host identity to mirror
  the way Docker/Podman do (the NFS backend instead uses a stable,
  node-independent identity of its own — the operator-configurable
  `server.workspace_storage.nfs.uid`/`gid` settings, default `1000:1000`, carried
  through as the `NFSUID`/`NFSGID` fields on `RunConfig` — rather than
  mirroring host identity).
- `mode` is decimal (384 decimal == 0600 octal). Auth files and file-type
  secrets always get `0600`, since neither `api.FileMapping` nor
  `api.ResolvedSecret` carries a mode; home files keep their source
  permission bits (§5.4) — except a source with permission bits `0000`,
  where the broker sends `mode: 0` and serve-side `writeBootstrapFile`
  substitutes its own `defaultFileMode` (`pkg/sciontool/substrate/server.go`,
  `0o644`) instead of writing an unreadable file. Note the two
  same-named `defaultFileMode` constants differ: the broker's
  (`pkg/runtime/substrate_bootstrap.go`) is `0o600`, serve's is `0o644`.
- `files` — see §5.4 for composition and precedence, §5.5 for path safety.
- `start_cmd` — built by the shared `buildTmuxStartCmd` helper (not
  duplicated a third time), in its `tmuxPollSession` form like Cloud
  Run/-sandbox, since substrate-serve's child has no TTY; k8s and Docker use
  the `tmuxAttachSession` form.
- `control_token` — generated fresh per bootstrap, used as the `/exec` and
  `/pty` bearer (§5.1); it is independent of the bootstrap nonce, which
  `bootstrapNonce` generates separately and which is checked before this
  payload is ever parsed.
- `enable_port_forwarding` — boolean set from operator-only
  `V1SubstrateConfig.WebSocketEgress` (omitted / `false` by default). Controls
  whether `substrate-serve`'s embedded `RunInit` enables Conduit / port-forward
  tunnels and autoexpose (§1); passed outside `env` so tenant/workload env can
  never spoof it.

`postBootstrap` sends this payload through the router with the nonce as the
bearer. Any non-2xx response is an error; `409` specifically becomes
`errBootstrapHijacked` (§5.2), and `422` becomes a `*bootstrapPathRejectedError`
carrying the same stable code and path the server returned (§5.5).

### 5.4 Home delivery

`buildBootstrapFiles` (`pkg/runtime/substrate_bootstrap.go`) assembles
`files` from three sources, **in precedence order, deduped by final path
with the later source winning**, so exactly one entry per path reaches the
wire:

1. **The broker-composed agent home** (`RunConfig.HomeDir` — harness-config
   `home/`, e.g. `.claude.json`/`.claude/settings.json`, the template home,
   and skills). `homeBootstrapFiles(cfg.HomeDir, containerHome)` walks it
   with `filepath.WalkDir`, **never following a symlink**; regular files
   only (fifos, sockets and devices are skipped and counted, never read);
   mode = the source file's permission bits `& 0o777`. `HomeDir == ""`
   leaves the output unchanged (golden-tested against the pre-existing
   auth+secret-only behavior); a `HomeDir` that doesn't exist is an error.
2. `ResolvedAuth.Files` (read from `SourcePath`).
3. File-type `ResolvedSecrets`.

**This delivery model is deliberately narrower than Docker/Podman or
cloudrun-sandbox, which bind-mount or relocate `HomeDir` directly:**

- **Copy-in, one-way, at bootstrap.** Files are read once and written into
  the actor's filesystem. Nothing the actor writes afterwards is synced back
  to the broker's `HomeDir` — there is no persistent mount or ongoing sync.
- **Additive over the image's home, not a replacement for it.** The actor
  image's own home directory is not cleared or shadowed first; bootstrap
  only adds or overwrites the specific paths it ships.

**Size cap, measured, not assumed.** The router's ingress listener for
`POST /scion/v1/bootstrap` has no request-body cap of its own (no buffer
filter or `max_request_bytes`; the 1 MiB `per_connection_buffer_limit_bytes`
default is a flow-control watermark, not a cap — the body streams through
uninspected, under a 300s route timeout). `sciontool substrate-serve`'s own
handler is therefore the binding limit: `maxBootstrapBodyBytes` = 64 MiB
(`pkg/sciontool/substrate/server.go`), enforced via `http.MaxBytesReader`
(fails the read closed — a bounded error, not unbounded buffering — reported
as `413`). `maxBootstrapFilesTotalBytes` = 16 MiB decoded, across every file
combined after dedup (`pkg/runtime/substrate_bootstrap.go`), is sized with
headroom under that: 16 MiB decoded is ~21.3 MiB once base64-encoded (the
4/3 expansion), leaving roughly 3x headroom under the 64 MiB serve-side
limit even before the surrounding JSON envelope (`env`, `start_cmd`,
`control_token`, per-file path/mode/quoting) is added. The error on overflow
names only the cap and the total size, never a path or content.

**Hygiene:** home file contents (`settings.json` can carry env) are
secret-grade — never logged or put in an error — and cross the broker→router
hop encrypted inside TLS 1.3 mTLS (§6).

**Lifecycle hook redirect.** `writeBootstrapFile` chowns every file and
directory it writes to the scion user (§8's home-ownership model) — except
a path under `$HOME/.scion/hooks/`, which it instead redirects to a
dedicated, never-chowned, root-owned directory. See §8's "Lifecycle hook
privilege enforcement" for why.

### 5.5 Path safety: the symlink guard and the agent-home containment check

`writeBootstrapFile` (serve side, `pkg/sciontool/substrate/`) requires every
bootstrap file's target to resolve inside the agent home
(`util.GetHomeDir("scion")`) — except the enforced-hooks redirect target
under `hooks.EnforcedHooksDir`, which is root-owned by design (§5.3) — then
creates parent directories and chowns what it created for the scion user.
An outside-home target (e.g. `/etc/ld.so.preload` paired with a
workload-writable `.so` it names) is a root code-execution primitive, not a
legitimate bootstrap target, and is rejected before anything is created or
written.

- `mkdirAllTracked` Lstats **every existing component** of
  `filepath.Clean(dir)`, top-down from the first component to `dir` itself —
  not just the deepest one that happens to exist. (Stopping at the first
  existing ancestor is not sufficient: it never Lstats anything above that
  point, so a symlinked component whose target already contains the
  remaining subpath would pass unnoticed.) The first symlink found anywhere
  in that walk rejects the whole file, naming only its own path. The first
  missing component starts a suffix created top-down with plain `os.Mkdir`
  (never `os.MkdirAll`, which would reopen the same hole).
- This is a plain existence check followed by a separate create, not one
  atomic operation — safe only because nothing writes concurrently during
  bootstrap: `substrate-serve` is the sole writer, and the harness has not
  started yet. It is **not** a general TOCTOU-safe guarantee.
- The leaf file itself is handled separately: `writeFileAtomicMode`'s
  `os.Rename(tmp, path)` replaces whatever directory entry sits at `path`,
  including a pre-existing symlink, rather than following it — a symlink at
  the leaf is safe by construction.
- `writeBootstrapFile` cleans the bootstrap file's `Path` once
  (`filepath.Clean`) and uses that same cleaned value for both the component
  walk and the final write target, so a `..` segment can never resolve
  differently between the two.

**The symlink guard applies to every bootstrap `Path` that resolves inside
the agent home.** A target under a *system* symlink (e.g. `/var/run ->
/run` on Debian-based images, or a merged-`/usr` layout) is rejected exactly
like a symlinked path under home. **Workaround:** use the resolved form of
the target, e.g. `/run/secrets/...` instead of `/var/run/secrets/...`. No
real target is known to need an exemption (§11).

**Three stable error codes**, carried by a `*bootstrapPathError`
(`pkg/sciontool/substrate/helpers.go`) and returned as `422`:

- `bootstrap_path_symlink` — a path component is a symlink.
- `bootstrap_path_invalid` — an empty/relative path, or a path component
  that exists but is not a directory.
- `bootstrap_path_outside_home` — the target does not resolve inside the
  agent home (and is not the enforced-hooks redirect case). Only the
  target's own leaf component is named, never its full path or content.

The first two carry the rejected file's own `path`, never an internal
ancestor or content. `postBootstrap` (broker side) parses a `422` body into
a `*bootstrapPathRejectedError` with the same code and path, and `Run` logs
both explicitly before returning the redacted error — paths are
configuration and safe to log; file content stays secret-grade and is never
part of this error on either side. No new wire fields exist: the body is
still the pre-existing unstructured string `/bootstrap` has always returned
for every rejection, just with a stable, parseable
`"<code>: bootstrap file <quoted path> rejected: <detail>"` shape for this
class of error.

### 5.6 SIGTERM and eviction

**SIGTERM must not kill the harness.** `substrate-serve` is PID 1 in the
actor. It logs SIGTERM and keeps running — it does not forward
the signal to the harness and does not exit. This matters because Substrate
propagates SIGTERM into the actor's workload when a worker is drained, with
a 30-minute grace period before SIGKILL; forwarding it would kill the agent
on every eviction instead of surviving it. Full eviction handling —
suspending the actor within that grace period rather than just surviving
the signal — is future work (§11).

### 5.7 Harness working directory

The ateapi Container spec has no `workingDir` field, and ateom does not apply
the actor image's own `WORKDIR` — unlike Docker, Podman, Kubernetes, and
Cloud Run, which all honor it. Left unhandled, the harness process tree
(the agent process, its shell, and tmux) starts with its current directory
at `/`, which fails the agent's own folder-trust check (only `/workspace` is
trusted) before it can make its first model call.

`sciontool substrate-serve` supplies `RunInit` a working-directory resolver
(`InitRunOptions.ResolveWorkingDir`) rather than a precomputed value.
`RunInit` calls it directly after the workspace has been cloned and the
post-pre-start-hook ownership fixup has run — the two steps that can change
whether a directory is searchable by the `scion` uid — and before anything
that starts a long-running component on the harness's behalf (sidecar
services, the metadata server, the hub secret fetch) or builds
`supervisor.Run`'s config, threading the result into the same optional
`WorkingDir` field every other runtime's call site leaves unset (so their
behavior is unchanged):

- **Primary candidate:** `SCION_WORKSPACE_PATH`, required absolute, default
  `/workspace`.
- **Fallback:** the actor image's `scion` service-user home directory,
  looked up directly rather than read from `$HOME` — under substrate-serve's
  own still-root process, `$HOME` is `/root` or unset, never the
  dropped-privilege user's home.
- **Fail-closed:** because the chdir happens after the privilege drop, a
  candidate is accepted only if it, and every one of its ancestors
  (including through a symlink target), stats as searchable by the target
  uid/gid — never merely by what root itself can traverse. If neither
  candidate is usable, the harness is never started, and neither are the
  sidecar services, the metadata server, or the hub secret fetch: `RunInit`
  returns `exitCodeNoUsableHarnessCwd` (18), which is logged and reported to
  the Hub through the same init-failure path other init failures use, and
  `/healthz` reflects `init-failed`. The control server
  itself stays up — Substrate does not treat a PID 1 exit as a failure
  signal (§5.1, §10) — so the actor keeps running and holding its worker
  until it is stopped. This replaces a silent fallback to an unset
  `cmd.Dir`, which would have landed the harness back in substrate-serve's
  own root-owned cwd.
- **Never `/`.** A literal `/`, or any candidate that reduces to `/` after
  cleaning or symlink resolution, is rejected outright regardless of its
  permissions.

**Effect on tmux.** `start_cmd` is always a `tmux new-session` invocation
(§5.3); invoked without an explicit `-c` flag, `tmux new-session` defaults
its initial pane's directory to the invoking client's own cwd — i.e.
`cmd.Dir` — so the agent window, the shell window opened alongside it, and a
later `scion attach` all inherit the resolved directory without any change
to the shared tmux-invocation construction other runtimes also use.

`supervisor.Run` also sets the child's `PWD` environment variable whenever
`WorkingDir` is non-empty, so a symlinked workspace's logical path — not its
resolved physical path — stays visible to the shell, tmux, and any process
that reads `PWD` rather than calling `getcwd()`.

## 6. Error hygiene

No secrets — env values, file contents, or auth/secret material — appear in
ActorTemplates, logs, or error strings, on either side of the bootstrap
hop:

- The ActorTemplate's container `Env` never carries secrets or per-agent
  config (§3); only fixed CA-bundle paths when `egress_trust_bundle` or
  `egress_trust_bundles` is set.
- Bootstrap file content is never logged or put in an error, on either the
  broker or the serve side (§5.4). Rejected-path errors (§5.5) name only the
  path, never content. The size-cap error (§5.4) names only the cap and the
  total size.
- `redactErr` (`pkg/sciontool/substrate/helpers.go`) is the named seam for
  this invariant on the serve side; any new error path added to the server
  must be checked against it.
- **Transport encryption:** the broker→router hop uses TLS 1.3 mTLS
  (`NewRouterTLSSource`, `PodCertificate` + `servicedns` CA, reloaded per
  handshake), protecting bootstrap payloads (including composed home, auth,
  and secret files), `/exec`, and `/logs` traffic in transit.

## 7. Egress model

`Run` creates a per-actor `EgressPolicy` (`name: "default"`, step 5, §4) using
Substrate v1's protocol- and port-aware rules (`HttpRule`, `HttpsRule`,
`TlsPassthroughRule`, each with explicit `Ports` and sorted hostnames, grouped
by `(protocol, port, effects)` and chunked to `<= 256` hostnames per rule with
no duplicate `(host, port)` ties). Explicit `egress_rules` entries take
precedence on their `(hostname, port)` pairs (see §7.2); remaining public hosts
are emitted on port `443` using `EffectiveDefaultEgressProtocol` (`https` when
`egress-mitm.ate.dev` is projected unless overridden by
`egress_default_protocol: tls_passthrough`, else `tls_passthrough`); the
trusted hub endpoint gets an explicit-port `Http` rule for `http://` or the
public TLS rule on its own port for `https://` (unless an explicit TLS
`egress_rules` entry on that port already covers it).
The allowlist covers:

- the operator-configured hub endpoint host (never a creator/template
  override — see the trusted-hub-endpoint note in §5 or
  `pkg/runtime/interface.go`'s `RunConfig.TrustedHubEndpoint` doc comment).
  In-cluster `hub.endpoint` URLs (and `server.broker.hub_endpoint`) used by
  Substrate microVM actors must specify the full `.svc.cluster.local` FQDN
  (e.g. `https://scion-hub.<ns>.svc.cluster.local`) rather than short `.svc`
  hostnames, because Cloud-Hypervisor guest `/etc/resolv.conf` does not
  populate Kubernetes `search svc.cluster.local` domains;
- the git clone host, and the configured telemetry endpoint host — both
  tenant-derived, and both added **only if an operator `egress_allow` or
  port-443 `egress_rules` entry covers them** (exact match, or a wildcard entry
  one label above): a
  well-formed public hostname is not by itself trustworthy — a service like
  nip.io/sslip.io resolves an embedded IP octet on request, the cloud
  metadata address included, and a tenant can otherwise simply point their
  git remote or telemetry endpoint at any domain they register. An operator
  who wants an actor's own git clone or telemetry endpoint to actually reach
  the network must list that host (or a covering wildcard) in
  `egress_allow` themselves; an uncovered host is dropped and logged, never
  added;
- the harness model API hosts: `api.anthropic.com` and
  `oauth2.googleapis.com`, hardcoded, plus — only when
  `pkg/harness.ResolveVertexAIHost` determines Vertex AI auth is in play from
  the untranslated harness settings and runtime env
  (`SCION_HARNESS_SELECTED_AUTH=vertex-ai`, Claude auto-detection from
  `GOOGLE_CLOUD_PROJECT` + a region with no higher-priority Claude credential,
  or legacy `CLAUDE_CODE_USE_VERTEX` / `ANTHROPIC_VERTEX_PROJECT_ID` /
  `CLOUD_ML_REGION`) — the Vertex endpoint for that agent's own configured
  region (`<region>-aiplatform.googleapis.com`, or the bare
  `aiplatform.googleapis.com` for an empty or `"global"` region). **These
  defaults cover the Claude harness's own Vertex AI integration (plus explicit
  `vertex-ai` selections)** — a different harness with its own model-API host
  needs the same two-part treatment added for it: a validated,
  fixed-Google-suffix host via the trusted path, or the tenant-host coverage
  gate, whichever its trust shape matches. The resolved region
  (`CLOUD_ML_REGION`, `GOOGLE_CLOUD_LOCATION`, or `GOOGLE_CLOUD_REGION`) is
  validated as a single DNS label (`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`,
  `len(region)+len("-aiplatform") <= 63`) before being used to build the
  Vertex host; anything else — notably `*`, which would otherwise build a
  wildcard host — fails Run closed with a config error rather than being
  silently skipped or passed through. `ANTHROPIC_VERTEX_BASE_URL` (a model
  base-URL override an agent/template can set outright, unlike the
  constructed Vertex host) goes through the tenant-host coverage gate, not
  the trusted path. There is deliberately no `*.googleapis.com` wildcard:
  that would cover every Google API (GCS, Compute, BigQuery, and hundreds
  more), not just the ones this runtime actually calls. One consequence:
  GCP's own default Cloud Trace auto-export (`cloudtrace.googleapis.com`),
  which the old wildcard happened to also cover, now fails closed like any
  other uncovered host unless an operator explicitly lists it in
  `egress_allow` — the actual configured telemetry endpoint (via
  `SCION_OTEL_ENDPOINT` or the `OTEL_EXPORTER_OTLP_*` vars) is always
  subject to the tenant-host coverage rule above regardless;
- `egress_allow` entries from settings (§2), added directly (an
  operator-supplied entry is its own coverage).

`egress_allow` is **allowlist-first and validated** (`ValidateEgressAllow`,
`pkg/runtime/substrate/egress.go`): only public FQDNs (optionally wildcarded
as `*.example.com`) are accepted. Rejected include: any IP address or CIDR;
catch-alls (`all`, `*`, `0.0.0.0/0`, `::/0`); a hostname whose top-level
domain isn't a real, ICANN-delegated one (`egressAllowSuffixOK`; also
catching Kubernetes-internal-shaped names and reserved zones like
`.local`/`.internal`); the special-use `arpa`/`onion` top-level domains; a
hostname that is itself a public suffix rather than a name beneath one;
hostnames ending in `.svc`, `.cluster.local`, `.internal`, `.local`,
`.localhost`, or `localhost.localdomain`; a wildcard whose remainder is
itself a public-suffix wildcard rule (e.g. `*.run.app`); single-label
hostnames; entries over 253 characters; and entries containing `[`, `]`, or
`%`. The same normalization and rejection rules apply to a tenant-derived
host before its coverage is even checked, so a git-clone or telemetry host
that fails this grammar is dropped regardless of `egress_allow`. DNS
rebinding, or a covered hostname later resolving to a private or in-cluster
address, is not closed by any client-side allowlist — only a post-resolution
check by the egress proxy itself could close that, and none is added here.

### 7.1 `egress_trust_bundle` / `egress_trust_bundles`: the sdsmint MITM gateway and dual trust

Without a projected trust bundle, `buildEgressPolicy` emits `TlsPassthrough`
rules on port 443 so actors verify origin certificates directly against public
roots. When the cluster runs the **sdsmint** MITM egress gateway
(`hack/install-ate.sh --deploy-atenet --experimental-use-sdsmint`), the gateway
terminates every TLS connection matched by an `HttpsRule` and re-originates it
with a per-SNI leaf certificate chained to its own CA — an actor validating
only public roots rejects that certificate and every intercepted HTTPS request
fails.

Substrate supports two built-in trust bundle names: `egress-mitm.ate.dev` (the
egress gateway's MITM CA) and `system-roots.ate.dev` (Substrate's public WebPKI
root store). Operators configure either `egress_trust_bundle` (single name) or
`egress_trust_bundles` (list, mirroring `TrustBundleDataSource.Names`, mutually
exclusive with `egress_trust_bundle`):

- Pure MITM (`egress_trust_bundle: egress-mitm.ate.dev` with no
  `tls_passthrough` rules): projects `["egress-mitm.ate.dev"]` only, keeping
  `SSL_CERT_DIR=/run/ate` exclusive to the gateway CA for Go and Python `ssl`.
- Mixed `https` + `tls_passthrough` (`egress_trust_bundles:
  ["egress-mitm.ate.dev", "system-roots.ate.dev"]`, or legacy
  `egress_trust_bundle: egress-mitm.ate.dev` alongside `egress_default_protocol:
  tls_passthrough` or any `tls_passthrough` entry in `egress_rules`): projects
  both `egress-mitm.ate.dev` and `system-roots.ate.dev` into
  `/run/ate/trust-bundle.pem` so both gateway-intercepted `https` hosts and
  origin-verified `tls_passthrough` hosts validate cleanly. An explicit
  `egress_trust_bundles` list that includes `egress-mitm.ate.dev` while
  omitting `system-roots.ate.dev` fails validation closed when mixed with
  `tls_passthrough` rules.

When trust-bundle projection is enabled, `buildActorTemplate` adds a
`system-info` volume projecting the resolved bundle names to
`/run/ate/trust-bundle.pem` and sets `NODE_EXTRA_CA_CERTS`, `GIT_SSL_CAINFO`,
`SSL_CERT_FILE`, `CURL_CA_BUNDLE`, `REQUESTS_CA_BUNDLE`, `DENO_CERT` (all
pointing at `/run/ate/trust-bundle.pem`), and `SSL_CERT_DIR=/run/ate`. The
shared variable names live in `pkg/substrateenv.TrustBundleVarNames`, so
`buildActorTemplate`, `pkg/sciontool/initenv`, and serve-side `runExec` (§5.1)
never drift apart. Leaving both `egress_trust_bundle` and
`egress_trust_bundles` empty is byte-identical to having no trust bundle and
keeps the template's content-address unchanged (§3).

### 7.2 Per-host protocol selection and `atenet-egress` credential injection (`egress_rules`)

`egress_default_protocol` (`https` or `tls_passthrough`) and `egress_rules` let
operators select `https` (MITM-intercepted) vs `tls_passthrough` per hostname
(and optional explicit port list, default `[443]`) and attach
`HttpRuleEffects.ReplaceHeaders` (`ate-secret://` credential provider URIs or
`actor_jwt`) to `https` rules so model API keys and GitHub tokens are injected
by `atenet-egress` instead of copied into actor memory via
`/scion/v1/bootstrap`:

- Every hostname in `egress_rules` passes the same `NormalizeEgressAllowEntry`
  public-FQDN validator as `egress_allow`; cleartext `http` is rejected on
  public `egress_rules`.
- Explicit `egress_rules` entries take precedence over default port-443 rules
  (including hardcoded model hosts such as `api.anthropic.com`, derived
  `vertex-ai` hosts, and `egress_allow` entries) on matching or wildcard-covered
  `(hostname, port)` pairs without emitting shadowing default rules or
  duplicate admission ties; duplicate `(hostname, port)` declarations across
  `egress_rules` fail validation closed.
- A tenant-derived host covered by a port-443 `egress_rules` entry (exact or
  wildcard) is accepted without emitting a separate default-protocol rule that
  would shadow a wildcard rule's protocol or credential-injection effects.
- `replace_headers` entries validate HTTP header names (RFC 9110 token),
  control-character-free prefixes, case-insensitive header uniqueness, XOR
  between `credential_uri` (`ate-secret://<provider-class>/<provider-name>/<tail>`,
  matching `ateapi` admission) and `actor_jwt` (`audiences` 1..16 unique <=512
  chars, `expiration_seconds` 300..3600), and reject `tls_passthrough`.
- Setting `placeholder_env` (and optional `placeholder_value`, default
  `scion-egress-injected`) on a `replace_headers` entry wires placeholder
  substitution end-to-end across broker env-gather preflight
  (`pkg/runtimebroker`), auth resolution and harness secret staging
  (`pkg/agent/run.go` via `EgressPlaceholderEnvRuntime`), and defense-in-depth
  sanitization in `buildBootstrapEnvForSubstrate` +
  `buildBootstrapFilesForSubstrate` (covering env vars and
  `.scion/harness/secrets/<NAME>`). Raw secrets never enter actor memory,
  staged harness secret files, or `/scion/v1/bootstrap`, and zero-secret Hub
  deployments satisfy `CheckStagedAuth` and container-side `provision.py`
  without overriding explicit or auto-detected non-API-key auth modes (such as
  `vertex-ai`, `oauth-token`, or `auth-file`) on shared Substrate profiles.
  Reserved `SCION_*`, trust-bundle, core OS, and hook-denied variable names are
  rejected.
- All new fields live on operator-only `V1SubstrateConfig` and are enforced by
  `ValidateOperatorOnlySubstrateProfile` (§2). Gateway-side `EgressPolicy`
  updates (including changes to `replace_headers` URIs, headers, prefixes, or
  `actor_jwt`) reconcile in place across native suspend/resume via
  `ensureActorEgressPolicy` (`proto.Equal`); adding or changing
  `placeholder_env` / `placeholder_value` requires a full `stop` and `start`
  for already-running actor processes to observe the updated environment
  variable.

## 8. Privilege drop and rootfs

Substrate starts the actor process as **UID 0 with a minimal capability
set** (`AUDIT_WRITE`, `KILL`, `NET_BIND_SERVICE`) — the ateapi `Container`
spec has no `user` field, so there is no way to ask Substrate to start the
process as anything else. `sciontool init`'s privilege-drop and rootfs
assumptions were written against Docker's defaults, which don't hold here:

- **`/` is `0700` in the actor** (Substrate `bundle_linux.go`).
  `fixupRootfsForScion` (`cmd/sciontool/commands/substrate_rootfs.go`)
  chmods `/` to `0755`. It runs at `substrate-serve` startup (captured in
  the golden snapshot) and again at `/bootstrap`, and also re-chowns
  root-owned entries under the resolved `scion` user's home
  (`chownTreeRootOwned`) — image-layer files can appear owned by UID 0.
- **`checkPrivilegeDropFeasible`** (`cmd/sciontool/commands/init.go`) is
  `/bootstrap`'s synchronous precondition: it verifies every capability in
  `pkg/substratecaps.Required` is actually effective before `/bootstrap`
  ever responds `200`, so a missing capability fails fast and visibly
  instead of deep inside `RunInit` with a silently truncated log (see the
  next point).
- **Capabilities added beyond Substrate's default set**
  (`pkg/substratecaps.Required`, applied on the ActorTemplate's container
  `SecurityContext` by `buildActorTemplate`, and independently checked by
  `checkPrivilegeDropFeasible` — the two must never drift apart, which is
  why both consumers import the single dependency-free `substratecaps`
  package):

  | Capability | Reason |
  |---|---|
  | `SETUID` | The exec control-plane endpoint's own direct credential drop (`runExec`) and the supervisor's own credential drop both need it to leave root. |
  | `SETGID` | Same two consumers, for `setgroups`/`setgid`. |
  | `CHOWN` | `RunInit` unconditionally chowns the log file and the workspace/home tree from root to the scion user once a drop is expected. |
  | `DAC_OVERRIDE` | `RunInit`'s root phase writes into the scion-owned `0700` home (created by the rootfs fixup) and appends to the log after it has already been chowned to the scion user — without this, root is subject to the same permission check as any other non-owning UID, and (a second, independent effect) log writes after the chown fail silently, dropping every later init log line including the one that would have explained the failure. |

  A direct `syscall.Credential` drop grants the dropped-to process none of
  these, so nothing scion-owned ever runs with them.
- **Non-fatal, observed warnings:** gVisor `--allow-suid` is disabled;
  `RLIMIT_MEMLOCK` gives `EPERM`.

### 8.1 Lifecycle hook privilege enforcement

`sciontool init`'s lifecycle hook scripts (`pre-start`, `post-start`,
`pre-stop`, `session-end` — `pkg/sciontool/hooks/lifecycle.go`) run in the
root init process before any drop, with no ownership check, on every
runtime. On a runtime where root is only ever a container-local convention
that already maps to the unprivileged host user (`sudo` works, or the
runtime's own boundary already applies), that is not a privilege boundary.
On Substrate, `sudo` does not work and root is a real boundary: a workload
that writes an executable `~/.scion/hooks/session-end` (or plants one under
any other event directory) and exits gets it run as root, since
`post-start`/`pre-stop`/`session-end` all fire while or after the harness —
and so the workload — has control of `$HOME`.

**The rule (`InitRunOptions.RequirePrivilegeDrop` — substrate-serve only;
every other runtime keeps its own unrelated behavior unaffected):** for
every event, a hook script runs as root only if the script file *and every
directory from it up to `/`* are owned by uid 0 and are not group- or
world-writable (`pkg/sciontool/hooks.DecideExecAsRoot`, a pure function of
fstat results). Otherwise it runs dropped to the workload uid/gid, with
env/cwd handled the same way the harness child process itself gets them.
There is no per-event exception — pre-start is checked exactly like
session-end, closing the hole even for hooks that only ever fire before the
workload could plant anything, so the rule stays a single, auditable
invariant rather than a list of trusted event names.

**Root hooks after pre-start get a hardened environment and cwd, not the
workload's own HOME or working directory.** A root-eligible hook still
needs *some* environment, and the naive choice — the same `HOME=<agent
home>` a pre-start hook needs to find the harness bundle it staged there —
would, for any later event (post-start/pre-stop/session-end), point a root
process at a directory the workload has had full control of since the
harness started. A root hook that happens to invoke python, bash, git, or
pip would load workload-planted rc/site/config files and run them as root:
the same escalation class this whole mechanism exists to close, reintroduced
through the environment instead of the exec path. So a root-eligible hook at
any event *after* pre-start instead gets `HOME=/root`, `PYTHONNOUSERSITE=1`,
and a fixed, minimal `PATH`
(`pkg/sciontool/hooks.LifecycleManager.hardenedRootHookEnv`) — built from a
closed allowlist of exact variable names (`LANG`, `TERM` — display/locale
hints a hook's own output formatting might consult, never a code or config
search path; deliberately not `TZ`, and not any `SCION_*` variable by name or
by a blanket prefix, since no root-eligible hook today reads either) rather
than inheriting the rest of init's own environment, so an interpreter or
config-loader redirector variable
(`PYTHONPATH`, `BASH_ENV`, `LD_PRELOAD`, `XDG_CONFIG_HOME`, and similarly for
Node/Perl/Ruby/git) pointed at a workload-writable location by harness,
template, or operator configuration cannot reach it either — and `cmd.Dir`
is pinned to `/`, never left to inherit init's own cwd, which (nothing in
`sciontool` ever calls `Chdir`) is whatever the image sets as its `WORKDIR`,
i.e. the workload's own writable git workspace: many interpreters and tools
resolve code relative to cwd (`python3 -c`/`-m` puts `''` first on
`sys.path`, `node -e` reads `./node_modules`, `make` reads `./Makefile`,
dotenv loaders read `./.env`), so leaving it unpinned would reopen the same
class of hole through the working directory instead of the environment. A
hook that genuinely needs the workspace must `cd` there explicitly. Pre-start
is exempt from the `HOME`/cwd hardening (though it does still get
`PYTHONNOUSERSITE=1`, which costs it nothing) because its only remaining
root-eligible hook — a project/hub hook — runs once, before the workload
exists at all, and needs the agent-home `HOME` to find what was staged there
— see §11 for the invariant that exemption depends on.

The container-script harness's own pre-start provisioner is not part of this
exemption at all: `buildEnforcedCmd` recognizes it by its fixed staged
name (`pkg/harness.HarnessProvisionHookFilename`) and runs it under the
workload's own uid/gid instead, with supplementary groups cleared, regardless
of `DecideExecAsRoot`'s own root-eligible classification for it. The wrapper
script itself stays root-owned and trusted — that classification still proves
it is the genuine, broker-delivered file — but what it execs
(`sciontool harness provision`, and in turn the harness's own `provision.py`)
reads and writes `$HOME` and `/workspace`, both fully workload-controlled, so
the "before the workload exists" premise that lets other root-owned hooks
run safely does not apply here: `$HOME` and `/workspace` are exactly the
paths that premise is about, so this step must drop privilege regardless of
it. Because this drop does not depend on $HOME being fresh, it
is unconditionally safe under a resume/re-bootstrap over a persisted `$HOME`
too, unlike the project/hub hook case §11 still tracks.

**No TOCTOU.** The script is opened with `O_NOFOLLOW` at every path
component from `/` down to its own directory, then opened itself with
`O_NOFOLLOW` relative to that already-verified parent fd — never re-resolved
by path. The file `DecideExecAsRoot` inspects is therefore provably the
exact file `exec(2)` runs. A symlinked hook or a symlinked directory
anywhere in the chain is refused outright, never followed and never treated
as "does not exist" (`pkg/sciontool/hooks/exec_enforced.go`).

**Execution.** The script's own open file is opened `O_CLOEXEC` — unlike
every other fd this construction opens on the way there, this one carries a
secret-grade script (`30-project-custom` is `0700` for exactly that reason)
and must never leak into any OTHER, unrelated child this process happens to
fork while it is open. It is handed to the child through
`exec.Cmd.ExtraFiles`, which lands it as a fresh, independently-flagged
duplicate at the fixed descriptor 3 in *that* child only, and the command
execs `/proc/self/fd/3` (the fexecve(3)-equivalent for a language with no
native fexecve) — a magic symlink the kernel resolves directly to that open
file description, not through a further filesystem path lookup, so it runs
exactly the inode that was checked regardless of what (if anything) now sits
at the script's original path. Go's `ExtraFiles` dup clears the close-on-exec
flag on the duplicate independent of the source fd's own, which is what lets
it survive the child's own exec — required for a shebang script, since the
kernel hands the interpreter that same `/proc/self/fd/3` path, which the
interpreter then opens again itself.

One observable difference from the non-enforced exec path: since the script
runs via `/proc/self/fd/3`, a shebang interpreter sees `$0` as that magic
path, not the script's own location — a hook relying on `` `dirname "$0"` ``
would break on substrate only. `SCION_HOOK_PATH` is set in the hook's
environment to the real path as a workaround.

A refused entry (symlink or non-regular file) under a hooks directory other
than `hooks.EnforcedHooksDir` is logged and skipped, not treated as a hard
failure: `DecideExecAsRoot` would drop such an entry anyway, so refusing to
run it is already correct, and letting it abort every later hook for the
same event would let a workload trivially disable its own remaining
post-start/pre-stop/session-end hooks by planting one broken entry ahead of
them. A refusal under `hooks.EnforcedHooksDir` itself still hard-fails the
event — broker-delivered content is never expected to contain one, so its
presence there is treated as an anomaly worth aborting over.

**Where trusted, broker-delivered content lives.** The container-script
harness's pre-start wrapper (`20-harness-provision`) and any project/hub
pre-start hook (`30-project-custom`) are staged host-side under
`$HOME/.scion/hooks/pre-start.d/` and — for every other runtime — bind-
mounted or copied in with that ownership intact. On Substrate, everything
delivered via `POST /scion/v1/bootstrap`'s `files` array is written by
`writeBootstrapFile` and chowned to the scion user (§5.4) — which would make
these two hooks workload-owned by construction, before the ownership check
ever runs, and so always dropped even though they are broker/operator
content, not workload content. `writeBootstrapFile` closes that gap with a
path redirect (`pkg/sciontool/substrate/enforced_hooks.go`): a path under
exactly `$HOME/.scion/hooks/` is rewritten to
`<hooks.EnforcedHooksDir>/<rest>` — a dedicated directory (`/run/scion/hooks`;
a single named constant so the location can change in one place if `/run`'s
own live properties ever require it). Directories along the way are created
by `mkdirAllTracked` (unchanged, shared with every other bootstrap path):
an `Lstat`-then-`os.Mkdir` walk, refusing any existing component that is a
symlink or not a directory, *not* an `openat`/`mkdirat` sequence with
`O_NOFOLLOW` — that is safe under bootstrap's own documented trust model
(substrate-serve is the sole writer, and this all runs before the harness —
and so the workload — ever starts, so there is no concurrent writer to race
a check against a create), the same model the rest of `writeBootstrapFile`
already relies on. Every directory and file this redirect creates is
root-owned (the process is root at this point) and **never chowned**
afterward. Any other bootstrap path is unaffected. `$HOME/.scion/hooks`
itself stays registered with the lifecycle manager and subject to the same
ownership rule, so anything the workload plants there afterward is still,
correctly, dropped.

The redirect directory is cleared (symlink-safe, never following) before
each bootstrap writes into it — and, unlike every other step in this
paragraph, this one is fail-closed by consequence rather than by
construction: `handleBootstrap` treats a clear failure as a bootstrap
failure, aborting before any file is written or init starts, rather than
logging and continuing. That is what actually keeps a hook removed since a
previous bootstrap from surviving into this one — a clear that merely tried
and failed would not.

**Rootfs hardening, and where fail-closed actually rests.** `mkdirAllTracked`
only `chmod`s directories it creates; a pre-existing ancestor of
`hooks.EnforcedHooksDir` (`/`, `/run`) keeps whatever mode/owner it already
had. `fixupEnforcedHooksDirChain`
(`cmd/sciontool/commands/substrate_enforced_hooks.go`), run at the same two
call sites as `fixupRootfsForScion` (substrate-serve startup and the
`/bootstrap` fallback), strips any group/other-write bit and corrects
non-root ownership on every existing ancestor. This fixup is a proactive
correction, not the safety property itself: whether or not it runs or
succeeds, `DecideExecAsRoot` re-checks the real filesystem state at
hook-exec time and is what actually decides root vs. dropped. If a bad mode
or owner survives anyway (e.g. a read-only rootfs), the result is simply a
hook that runs dropped instead of as root — fail-closed, never the reverse.

## 9. Delete semantics

`Delete(ref)` (serialized per actor ID alongside `Suspend`, `Resume`, and
`Run`'s in-place `runResume`): when `ref.RunID` is set, reads
`GetActorEgressPolicy` (`name: "default"`, ignoring `NotFound`) before
`GetActor` so any actor replacement before or between the two reads is caught
before mutation. `GetActor` `NotFound` returns `nil` idempotently (cleaning up
any matching stale persisted Secret — RunID- and liveness-guarded — and local
state, and dropping pooled router transports when no other run owns the ID),
any other `GetActor`/`GetActorEgressPolicy` error fails closed without mutating
the actor or its egress policy, and after refreshing the actor's persisted
state Secret (when a state store is configured, failing closed on store errors)
a mismatch against `substrateAgentRecords[uid]`'s recorded `scion.run_id`
returns `ErrRunMismatch` (matching `Suspend` and `Resume`) without touching the
actor, its egress policy, or persisted/in-memory state. When `ref.RunID` is
empty, `GetActor` is best-effort to capture the actor's UID. Then
`DeleteActorEgressPolicy` (`name: "default"`, with `options.uid` when
`ref.RunID` is set and a policy UID was observed, ignoring `NotFound`,
surfacing a UID-replacement `FailedPrecondition` as `ErrRunMismatch`), then
`DeleteActor` (with `options.uid` when known; Substrate v1 terminates actors in
any state, tolerating `NotFound`, and when `ref.RunID` is set a
`FailedPrecondition` confirmed to be a UID replacement surfaces as
`ErrRunMismatch`), then deletes the persisted per-actor state Secret
(UID/RunID-guarded — and liveness-checked if `GetActor` and `DeleteActor` both
returned `NotFound` — using a bounded detached cleanup context) and drops the
local cache entries (`control_token`, `substrateExecSecrets`, and
`substrateAgentRecords[uid]`, using `DeleteActor`'s returned UID if speculative
`GetActor` failed and never clearing state belonging to another run), and calls
`r.router.DropActor(atespace, actorName)` when no other record owns that actor
ID. The ActorTemplate itself is never deleted by `Delete` — unused templates
are reclaimed by periodic template GC (§3).

**Delete is fire-and-forget.** The broker counts `DeleteActor`
being accepted (not erroring) as success; it does not confirm the actor
actually leaves `DELETING`. A stuck actor is invisible to the hub and
silently holds a worker (§10). Confirming deletion (poll until the actor
leaves `DELETING`, or report a stuck state) is future work (§11).

**Same-slug, cross-project safety.** `resolveDeleteTarget` and
`projectScopedTarget` (`pkg/runtimebroker/handlers.go`) resolve delete and
stop, respectively, to a single project-matched entry before acting, on
every runtime — not a substrate-specific mechanism:

- **`resolveDeleteTarget`** collects candidates via `Runtime.List` with the
  requested project ID included in the filter itself (across the default
  and every auxiliary runtime), so a project-scoped `List` call returns
  only that project's entries in the first place — `List`'s own
  same-slug ambiguity guard (§4) never has a reason to engage here, since
  the filter already carries a project-scoping key. The resolved entry's
  `ContainerID` (for substrate, the globally-unique `<atespace>/<actor>`
  pair) is what `Manager.DeleteTarget` acts on directly, so the
  runtime-level delete never lists by bare slug again either. No match in
  the requested project — after also checking a legacy no-project-identity
  fallback and the project's own file-only directory — is
  `errDeleteTargetNotFound`, answered as `404`, never a project-blind
  guess. `projectScopedTarget` gives `stopAgent` the same property via
  `LookupContainerID` (which uses the same project-scoped filter,
  `scopedNameFilter`), resolving to a container ID before calling
  `Manager.Stop`.
- **Record-less actors are never resolvable by slug or project filter, at
  all** — not even by a request scoped to their own project. `List` (§4)
  reports a record-less actor under its raw Substrate actor name (`scion-<uuid>`
  for actors created with UUID names, or legacy `<project>--<agent>`), never
  its agent slug, and assigns it no project labels. Recovering a
  record-less actor's slug and project by inverting its actor name and
  verifying the guess against its atespace cannot be made safe against
  every project-scoped caller (a lookup scoped to project B could still
  resolve to project A's sole record-less actor sharing that slug, since
  nothing available could verify which project a record-less actor
  actually belonged to strongly enough for every caller). This runtime
  does not attempt it: a record-less actor is simply unreachable by slug,
  making a wrong-actor action structurally impossible, at the cost of
  requiring an operator to re-identify it by other means. The durable fix
  is persisting agent records so they survive a broker restart (§11), not
  reconstructing identity from the actor name.
- **A delete, stop, or restart that would otherwise report idempotent success
  or start a fresh actor fails closed instead when the target project's
  atespace holds a record-less actor.** Because a record-less actor can never
  be resolved by slug (above), a project-scoped delete/stop/restart for an
  absent slug ordinarily looks indistinguishable from "genuinely nothing
  here" — but on a broker that has just restarted, "genuinely nothing here"
  and "the actor you meant has no record" are not the same thing, and reporting
  the former as success (or starting a fresh UUID actor in `restartAgent`)
  would let the hub treat the operation as complete or duplicate the agent
  while the pre-restart actor, its egress policy, and its worker are still
  live. `SubstrateRuntime` exposes a narrow, type-asserted
  `RecordlessActorProber` capability (`pkg/runtimebroker`, never added to the
  generic `Runtime` interface) that lists the record-less actors in a project's
  own atespace independent of slug matching, excluding any actor already in
  `ACTOR_STATE_DELETING` (see below). `resolveDeleteTarget`, the stop path
  (`stopAgent`), and `restartAgent` consult it, only when the requesting caller
  supplied a project ID, at every point they would otherwise answer
  not-found/idempotent or skip stopping and proceed to start — including, on
  delete, **before** accepting a file-only target from the local-file fallback
  below, not only when that fallback also finds nothing: a persisted project
  directory (a workstation broker, or any `$HOME` that survives a restart) can
  otherwise resolve a file-only delete for an agent whose actor is still
  running, record-less, on the cluster, deleting only the files and orphaning
  the rest. At least one record-less actor turns the answer into `HTTP 409
  agent_identity_unknown` (a generic body carrying only the count; the
  runtime-specific scope, such as the atespace, goes to the broker WARN log
  under `runtime_scope`) instead; none present leaves the ordinary idempotent
  404/202 or fresh restart unchanged; the probe itself erroring is an explicit
  failure, never treated as either outcome. See `deploy/substrate/OPERATIONS.md`,
  "After a broker restart", for the operator-facing behavior and cleanup steps,
  including the fail-closed consequences this accepts (atespace names now use a
  32-char SHA-256 hash of `ProjectID`, closing the earlier 12-char
  prefix-collision case; the remaining trade-offs are every absent-slug delete,
  stop, or restart in an affected project returning 409 until its record-less
  actors are cleaned up, and a narrow
  `CreateActor`-to-record-write window that can spuriously 409 an unrelated
  request in the same project).
- **Stop has a second failure mode delete does not: `projectScopedTarget`
  collapses any `LookupContainerID` error (not just a genuine miss) into
  the same `""` a not-found produces**, so a transient listing failure could
  otherwise reach the idempotent 202 for a still-existing, still-recorded
  agent. Re-deriving that outcome from a second, independent list call is
  not safe: a transient failure on the first call can resolve by the time
  the second one runs, silently masking exactly the failure this exists to
  catch. Instead, on a broker with at least one `RecordlessActorProber`
  runtime registered, `stopAgent` resolves the target through a single,
  error-preserving lookup (`projectScopedTargetErr`,
  `pkg/runtimebroker/handlers.go`) and decides directly from that one call's
  own error — an ambiguous match is also treated as "could not determine",
  never as not-found. Auxiliary runtimes are scanned in a fixed, sorted
  order, and a match found on any of them is authoritative: an earlier or
  later auxiliary runtime's own list error only becomes "could not
  determine" when no auxiliary runtime produces a match at all, so the
  outcome never depends on Go's randomized map iteration order. The rule is
  5xx when the lookup cannot determine the target: a primary-list error, or
  a stage that ends with no match after any auxiliary list error. The lookup
  runs a project-scoped stage and then an unscoped fallback stage
  (`scion.name` plus entries with no project label), and an error in the
  project-scoped stage is decisive: if that stage finds no match and its
  auxiliary scan errors, the lookup returns 5xx (fail-closed) without
  running the fallback stage, even though the fallback stage might have
  matched. Any of these outcomes returns an explicit 5xx rather than falling
  back to the idempotent 202. This same lookup also determines which
  manager `stopAgent` dispatches `Stop` through — the manager whose `List`
  call actually produced the matched entry, not a manager re-resolved by a
  second, independent lookup, which scans auxiliary runtimes in a different
  (map) order and so could return a manager for a different runtime than
  the one the target container ID came from. Every runtime without that
  capability is unaffected: `hasRecordlessProber` is false and `stopAgent`
  keeps calling `projectScopedTarget`/`resolveManagerForAgent` exactly as
  before, unchanged.
- **A record-less actor already in `ACTOR_STATE_DELETING` is excluded from
  the count above.** Stop is Delete (§4's `Stop` row): it drops
  this process's own in-memory record immediately, but Delete is
  fire-and-forget (above), so the actor can stay listed, in `DELETING`, for a
  while afterward. Without this exclusion, an ordinary same-project
  stop-then-delete sequence — no restart at all — would falsely report
  "broker restarted" for as long as that actor stayed listed. Excluding it
  is safe with respect to the egress leak this whole mechanism exists to
  prevent: an actor already in `DELETING` already had its egress policy
  removed first (Delete's own ordering, above), so there is nothing left for
  the count to protect, whether or not its `DELETING` state itself ever
  resolves. The proto documents no transition out of `DELETING` back to a
  live state either: `RevertActor`, the one RPC that returns an actor to a
  pre-delete state, only accepts CRASHED/RUNNING/SUSPENDED actors
  (`third_party/ateapipb/ateapi.proto`), and a deleted actor simply
  stops being listed. `ActorStatus.state` is also required on every listed
  actor, so a listed actor's state is never zero-valued/unknown; DELETING
  actors are observed either to finish deleting or to stay stuck, and none
  returns to a live state.
  **It is one of two documented exceptions to the invariant stated above**
  (the other is a second substrate profile on a different ateapi endpoint,
  not probed until its first `Run`; see `deploy/substrate/OPERATIONS.md`): a
  pre-restart actor that was already `DELETING` when the broker restarted
  (e.g. a pre-restart `Stop` that never finished) is excluded too, so a
  delete of its slug returns the ordinary idempotent `404` and the hub drops
  its record while the actor may still be sitting in the cluster, stuck.
  This is an accepted trade-off, not an oversight — see
  `deploy/substrate/OPERATIONS.md`, consequence (d), including the operator
  commands to find and clear one.
- **The broker's local-file deletion fallback (`findAgentInHubManagedProjects`,
  called from `findAgentProjectDir`) is itself project-scoped**: it only
  accepts a hub-managed project directory whose own recorded project ID
  equals the requested one, so a same-named agent's files in a different
  project are never returned as the delete target. For a matched
  record-having entry this fallback is unreachable anyway, since the
  matched entry's own trusted project path is used directly.

## 10. Known limitations

- **Synchronous-only creates that outlive the hub's 180s dispatch timeout can
  still race rollback cleanup.** Under default async launch
  (`hub.async_agent_launch` / `hub.async_agent_start`, enabled by default),
  `SubstrateRuntime` accepts creates/starts asynchronously (`launchPending:
  true`), checkpoints before `CreateActorTemplate` and `CreateActor`, reports
  `actor_template` / `container_start` / `startup_gate` progress, and cleans up
  aborted or timed-out launches via UID-preconditioned `DeleteResource` — so a
  cold golden build no longer blocks `POST /api/v1/agents` or orphans actors.
  For callers that explicitly force synchronous create, pre-warming the
  template (`deploy/substrate/OPERATIONS.md`) remains recommended.
- **PID-1 exit is not observed by Substrate.** A post-bootstrap init failure
  leaves a `RUNNING` actor holding a worker; `healthz` reports
  `init-failed`, but the hub only shows an error if the direct status report
  succeeds.
- A record-less actor (no in-memory record — e.g. after a broker restart)
  remains unreachable by slug even within its own project, by design (§9);
  an operator must re-identify it by other means until its record is
  restored. A project-scoped delete/stop targeting it (or any absent slug in
  the same atespace) fails closed with `409
  agent_identity_unknown` instead of silently reporting the usual
  idempotent success — including a delete resolved only from a persisted
  project directory (file-only target), and a stop whose own container
  lookup errored rather than a genuine not-found, both of which fail
  closed with an explicit error rather than the idempotent path they would
  otherwise fall back to (§9) — the actor is not touched either way, and the
  caller is told the actor may still exist rather than being told it is
  gone. A record-less actor
  already in `ACTOR_STATE_DELETING` is one of two exceptions (the other: a
  second substrate profile on a different ateapi endpoint, not probed until
  its first `Run`): it is never counted, so an ordinary same-project
  stop-then-delete sequence with no
  restart involved stays the ordinary idempotent 404/202 (§9). The same
  exclusion also means a *pre-restart* actor stuck in `DELETING` (e.g. a
  pre-restart `Stop` that never finished) is not counted either — its
  delete returns the ordinary idempotent 404 and the hub drops its record
  while the actor may still exist, stuck in the cluster (§9,
  `deploy/substrate/OPERATIONS.md` consequence (d)). A process-local record of
  this process's own delete requests could not distinguish this case from a
  genuinely pre-restart actor either, since the reason the deletion never
  finished is below scion.
- Exec, Logs, and Message against a record-less actor fail with an explicit
  "no control token cached" error — permanent for that specific actor, since
  bootstrap is one-shot (§5) and there is no way to re-mint or recover a
  token an earlier process already used.
- `substrateAgentRecords`, `substrateControlTokens`, and bounded
  `substrateExecSecrets` are now persisted atomically per actor in Kubernetes
  Secrets (`scion.dev/substrate-actor-state`, labeled
  `scion.dev/substrate-state=actor`) in the broker namespace (or
  `state_namespace`), reloaded at startup, read through across replicas, and
  cleaned up (with UID preconditions) on `Delete` (`pkg/runtime/substrate_state_store.go`).
  Actors created before persistence shipped (or whose state Secret was manually
  deleted) remain record-less and continue to fail closed with `409
  agent_identity_unknown` / `"no control token cached"` as documented above.
- Stop-then-delete can leak local broker-side files.
- A forced delete can still leak an actor that doesn't confirm `DELETING`
  (§9).
- Non-home image paths remain root-owned after the rootfs fixup (§8), which
  only re-chowns under the resolved home directory.
- **A bare unpinned image without `image_registry` still fails closed
  with HTTP 422 `image_digest_required` (§3).** Configure `image_registry`
  (so shipped harness-config names like `scion-claude:latest` rewrite to a
  registry-qualified image that the Substrate runtime resolves to a
  `@sha256:...` digest automatically), set a registry-qualified or
  digest-pinned `image:` in `profiles.<name>.harness_overrides.<hc>.image` or
  `harness_configs.<hc>.image`, or pass `--image`.
- **HTTPS egress inspection (`HttpsRule`) requires the sdsmint MITM gateway**
  and `egress-mitm.ate.dev` in `egress_trust_bundle` or `egress_trust_bundles`
  (§7.1); without it, public port-443 hosts use `TlsPassthrough` (SNI-filtered
  without TLS decryption).
- **The every-prefix symlink guard (§5.5) is not a general TOCTOU
  guarantee** — it depends on `substrate-serve` being the sole writer during
  bootstrap.
- No exemption exists for a bootstrap target that must traverse a system
  symlink (§5.5); the documented workaround is the resolved path form.
- **`worker_selector` map keys in YAML settings files should avoid `.` (dots)**
  (§2): `koanf` splits dot-delimited keys into nested maps during settings
  loading before `ValidateOperatorOnlySubstrateProfile` runs.
- **In-cluster `hub.endpoint` URLs used by Substrate microVM actors must use
  the full `.svc.cluster.local` FQDN** (e.g.
  `https://scion-hub.<ns>.svc.cluster.local`) rather than short `.svc`
  hostnames (§7), because Cloud-Hypervisor guest `/etc/resolv.conf` does not
  populate Kubernetes `search svc.cluster.local` domains.
- **Hub `PATCH` (`EditNow`) changes to boot-time fields (`image`, `resources`,
  `env`, `secrets`, `limits`) made while an agent is `suspended` do not apply
  to an in-place memory-restored resume** (`hub.native_suspend`, §4): `EgressPolicy`
  (`egress_allow`, `egress_rules` gateway-side rules/`replace_headers`) and
  `~/.scion/transport-token` + `~/.scion/scion-token` are reconciled in place
  on resume, whereas changing boot-time VM/container fields (including adding
  or changing `egress_rules[].replace_headers[].placeholder_env` or
  `placeholder_value`) requires a full `stop` and `start` to recreate the actor.

## 11. Future work

- Runtime-aware harness-config seeding so default installs without
  `image_registry` configured do not hit bare-image `422
  image_digest_required` refusals (registry-qualified tag-to-digest
  resolution is now built in — see §3).
- `$HOME` durableDir layout if full stop-without-memory-snapshot preservation of
  `$HOME` is ever desired beyond `Suspender` (`MEMORY` snapshot fidelity +
  durable `/workspace` under `hub.native_suspend`, §4).
- Eviction handling beyond "don't forward SIGTERM" (§5.6): watch for
  `WORKER_STATE_DRAINING`, and have the broker suspend proactively.
- Automatic detection of Substrate egress WebSocket capability (removing the
  need for the manual `websocket_egress: true` operator opt-in once Substrate
  v1.0.x is no longer supported).
- Confirm actor deletion (poll until `DELETING` clears, or report a stuck
  state) instead of the current fire-and-forget `Delete` (§9).
- Doctor integration for the substrate profile (API reachability, auth,
  atespace create permission, WorkerPool capacity, snapshot bucket, router
  mTLS reachability).
- A concrete exemption mechanism for a bootstrap target that must traverse
  a system symlink, if a real case ever needs one (§5.5) — none is known
  today, and an ownership heuristic can't reliably separate a benign
  symlink from a hostile one.
- The sdsmint trust-bundle projection (§7.1) as a supported, tested
  configuration on more than one cluster.
- The pre-start `HOME=<agent home>` exception in §8.1's lifecycle hook
  privilege enforcement (`buildEnforcedCmd`, `eventName == EventPreStart`) is
  safe under this runtime's own invariants for the one root-eligible hook it still
  applies to — a project/hub hook: bootstrap is one-shot per actor process (a
  repeat gets 409, checked before any side effect), and each actor resumes
  from a golden snapshot taken before its own bootstrap ever ran, so no
  workload code has touched `$HOME` when that hook runs. `Suspender`/`Resume`
  or any other mechanism that re-runs pre-start over a `$HOME` an earlier
  bootstrap already populated would invalidate that premise — a root
  project/hub hook would then be reading a HOME the workload had already had
  a chance to write into. Revisit the exception (e.g. by having the bootstrap
  redirect's clear step report whether it found prior content, and treating
  that as "a workload may already have run here") before any such mechanism
  ships. The harness provisioner does not share this exposure: it runs
  under the workload's own uid/gid regardless of `$HOME`'s freshness (§8.1),
  so a resume/re-bootstrap over a persisted `$HOME` cannot turn it into a
  root write against workload-controlled content the way it still could for
  a project/hub hook.

## 12. Snapshot tags (`source_tag`), prepare-snapshot, and `RevertActor`

Issue #7085 wires Agent Substrate's durable snapshot tagging (`CreateTag`,
`Actor.source_tag`) and in-place checkpoint rollback (`RevertActor`) into
`SubstrateRuntime`, the Runtime Broker, the Hub (gated behind
`hub.substrate_snapshots`), `hubclient`, and `scion create`/`scion start
--source-tag`.

### 12.1 Clean memory-snapshot tagging (`POST /scion/v1/prepare-snapshot`)

Because Scion's `ActorTemplate` uses `SNAPSHOT_FIDELITY_MEMORY`, tagging a
live running actor without quiescing would freeze the source actor's live
tmux session, `control_token`, PID 1 environment/secrets, and `~/.scion`
credentials into the tag and hand them to every forked actor.

When `SubstrateRuntime.CreateTag` is called:

1. If the actor is suspended and not already recorded as prepared for
   snapshotting, the runtime resumes it so the control server is reachable.
2. When `GET /scion/v1/healthz` reports `running` or `init-failed`, the
   runtime sends `POST /scion/v1/prepare-snapshot` authenticated with the
   actor's `control_token`.
3. Inside `sciontool substrate-serve`, `prepare-snapshot` cancels both the
   active `RunInit` context (skipping Hub `"stopping"`/`"stopped"` status
   reports, local crash status writes, and session-end hooks, and synchronously
   stopping the credential-state writer goroutine before `RunInit` returns) and
   any in-flight `/scion/v1/exec` handlers, waits for both to drain, quiesces
   tmux plus every live non-zombie process running under the `scion` UID via
   `/proc` (`SIGTERM` -> `SIGKILL` + `procreap.ReapUnmanagedZombies()`, failing
   closed if any process survives or `/proc/<pid>/status` cannot be read),
   resets PID 1 in-memory state (`hub.ResetTokenStore()`, `log.Reset()`, and
   verbatim restoration of the full pre-bootstrap `os.Environ()` snapshot so
   dynamically set variables such as refreshed `GITHUB_TOKEN` are also
   cleared), removes tracked bootstrap files,
   `/run/sciontool/{auth,credential-state.json}`, `/run/scion/{mem,git-ssh}`,
   enforced hooks, private root tmp, per-actor `$HOME`/`.scion` state
   (including `~/prompt.md`, `~/.scion/harness/`, `~/.scion/hooks/`,
   `~/.local/share/keyrings/`, `~/.config/gcloud/`, `~/.config/gh/hosts.yml`,
   runtime-written per-harness credential and MCP config files, env-overridden
   harness/keyring/gcloud/ADC targets, analytics outboxes,
   `.scion/trajectory-shipper/`, and `.scion/services/`), and `/tmp`
   credential caches & runtime marker files via fd-anchored `O_NOFOLLOW`
   helpers while preserving `/workspace` and
   warm caches (e.g., `~/.cache`), clears the `control_token`, and transitions
   `/healthz` back to `awaiting-bootstrap`.
4. `SubstrateRuntime` synchronously suspends the actor
   (`DURABILITY_MODE_SYNCHRONOUS`), records it as prepared, and calls
   `CreateTag` with `TAG_SCOPE_ATESPACE` (or `TAG_SCOPE_PUBLISHED` when
   `published: true`, which requires `hub.config.update` from a human principal
   on the Hub) and polls until
   `durable_snapshot.state == SNAPSHOT_STORAGE_STATE_COMPLETED`.

Older agent images whose `sciontool substrate-serve` does not implement
`/scion/v1/prepare-snapshot` answer `404`; `CreateTag` surfaces a clear
upgrade-image error instead of silently tagging an unscrubbed running actor.

### 12.2 Forking from `source_tag` and template security invariants

`source_tag` is configured with precedence: CLI `--source-tag` /
`StartOptions.SourceTag` > agent/template `config.substrate.source_tag` >
profile `substrate_source_tag` > runtime `runtimes.<name>.substrate.source_tag`.
Values are either `<tag>` (resolved in the project's atespace) or
`<atespace>/<tag>` (cross-atespace, requiring `TAG_SCOPE_PUBLISHED`).

Before calling `CreateActor` with `source_tag` (and before delivering any
bootstrap secrets), `SubstrateRuntime` calls `GetTag`, verifies the tag is
not deleting, has `SNAPSHOT_STORAGE_STATE_COMPLETED`, and is
`TAG_SCOPE_PUBLISHED` when cross-atespace, resolves the tag's
`actor_template_uid` in the tag's atespace, and verifies that the
`ActorTemplate` strictly matches Scion's security invariants:

- single container with exact digest-pinned image match against `cfg.Image`
- exact command `["/usr/local/bin/sciontool", "substrate-serve"]` and empty args
- container `env` matches only the expected trust-bundle CA variables (empty
  when `egress_trust_bundle` is unset) with no duplicate keys
- container `volume_mounts` match only the expected workspace and optional
  read-only trust-bundle mount with no duplicate mount names
- container `resources` and `security_context` (including capability drops/adds)
  match the expected Scion template build
- `wakeup_probe`, `worker_selector`, and `snapshot_config` (`storage_location`
  and `preferred_fidelity`) match `r.cfg`
- volumes contain only `workspace` (`DurableDir`) and, when configured,
  `system-info` with the exact `egress_trust_bundle`, rejecting duplicate volume
  names and unexpected proto3 union siblings

When the forked actor reaches `RUNNING`, `SubstrateRuntime` probes `/healthz`
and fails fast (deleting the actor) if the tag woke in any state other than
`awaiting-bootstrap`. On clean bootstrap, `sciontool init` preserves the
already-populated `/workspace` without re-cloning, and root-eligible
pre-start hooks continue to execute with hardened `HOME=/root` and `cwd=/`
(see `pkg/sciontool/hooks/lifecycle_enforced_unix.go`), while the harness
provisioner runs dropped as the workload user.

### 12.3 In-place rollback (`RevertActor`)

`SubstrateRuntime.Revert` calls Substrate's `RevertActor` RPC (preserving
the actor UID and atespace), polls `ACTOR_STATE_REVERTING` until
`ACTOR_STATE_SUSPENDED`, drops pooled router tunnels, and leaves the actor
record in place. A subsequent `Run(Resume: true)` wakes the reverted actor
and either re-bootstraps with a fresh `control_token` (when reverting to a
prepared tag checkpoint) or rotates credentials in place (when reverting to
a running suspend checkpoint).
