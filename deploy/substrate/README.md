# Substrate deployment for scion

This folder is meant to be self-contained: starting from an empty GKE
cluster, it takes an operator to a running scion agent on the Substrate
runtime, using nothing outside this directory (plus the upstream Substrate
installer itself, which isn't scion's to vendor).

## Install sequence

1. **Cluster prerequisites** — GKE version, node pools, the gVisor taint, and
   NetworkPolicy enforcement. See `cluster/README.md`.
2. **Agent Substrate itself** — out of scope for this repo; install it with
   Substrate's own tooling against `github.com/agent-substrate/substrate`.
   See `cluster/README.md`, "Install order".
3. **Cluster-level scion objects** — the dedicated `WorkerPool` and the
   NetworkPolicy objects this deployment depends on. See `cluster/README.md`,
   `cluster/workerpool.yaml`, and `cluster/networkpolicy.yaml`.
4. **The in-cluster broker** — `broker.yaml`, below. This is the bulk of this
   README: what it deploys, every placeholder it needs resolved, the Secret
   it expects to already exist, and how to validate and verify it.
5. **First agent** — see "First agent" near the end of this file, and
   `OPERATIONS.md` for warming the template before pointing real traffic at
   it.

Day-2 operations (broker restarts, stuck actors, force-clean recovery) live
in `OPERATIONS.md`, not here — this file is the install path.

## What `broker.yaml` is

Deploys the scion runtime broker as an in-cluster workload on the Substrate
GKE cluster, connected to a scion hub, with the `substrate` runtime profile
it needs to run agents as Substrate actors. This is scaffolding
(`.design/kubernetes/substrate-runtime.md` §1): a minimal manifest for the
end-to-end slice, not a polished Helm chart (that's future work).

`broker.yaml` is a **plain manifest**, not a chart. It uses `${VAR}`-style
placeholders resolved with `envsubst` (or an equivalent templating pass)
before `kubectl apply` — every other manifest in this folder follows the
same convention.

## Why an in-cluster broker

In Substrate v1.0.0, both control-plane surfaces enforce authentication and
authorization:

- `ateapi` verifies Kubernetes `TokenRequest` bearer tokens (or mTLS client
  certificates when `api_client_cert_file` is set — required for
  `Control.MintActorJwt`), enforces OpenFGA `AccessPolicy` permissions, and
  limits network ingress to namespaces labeled `ate.dev/api-access: "true"`.
- `atenet-router` requires TLS 1.3 mTLS on ports `443` (mapped to `8443`) and
  `8444` (`CONNECT`), and verifies client certificates against the SPIFFE IDs
  passed to the `atenet-router` Deployment's `--ingress-allowed-spiffe-ids` CLI
  flag (populated at install time by `ate-setup`'s
  `--ingress-allowed-spiffe-ids` flag / `ATE_INGRESS_ALLOWED_SPIFFE_IDS`
  variable).
- `ate-idp-server` (`https://idp.${ATE_SYSTEM_NAMESPACE}.svc`) publishes the
  actor OIDC discovery document and public JWKS used by `sciontool
  substrate-serve` to cryptographically verify minted bootstrap JWTs.

The broker runs in-cluster so it sits directly inside the cluster network beside
`api.${ATE_SYSTEM_NAMESPACE}.svc` and `atenet-router.${ATE_SYSTEM_NAMESPACE}.svc`
and receives Kubernetes-native workload identity (`TokenRequest`, projected
`PodCertificate`, and projected `ClusterTrustBundle`) without exposing `ateapi`
or `atenet-router` outside the cluster boundary.

## Agent image digest pinning and tag resolution

Substrate's `ActorTemplate` API requires every container image to be pinned by
sha256 digest (`@sha256:<64 lowercase hex chars>`,
`.design/kubernetes/substrate-runtime.md` §3).

By default (`image_digest_resolution: resolve`), the broker's Substrate runtime
handles both digest-pinned and registry-qualified tagged images automatically:

- **Already digest-pinned (`<registry>/<repo>@sha256:<64hex>`):** passed
  through directly with zero registry calls.
- **Registry-qualified tag (`<registry>/<repo>:<tag>` or untagged
  `<registry>/<repo>`):** resolved pre-flight via OCI Distribution v2
  (`HEAD /v2/<repo>/manifests/<tag>` with bounded `GET` fallback) to its
  immutable `@sha256:...` digest, cached in memory (default TTL `5m`,
  configurable via `image_digest_cache_ttl`), and pinned on the resulting
  `ActorTemplate`. Resolution uses static `auths` entries from Docker
  `config.json` when present (`credsStore`/`credHelpers` binaries are not
  executed), GCP Application Default Credentials (Workload Identity / node SA)
  for `gcr.io`, `*.gcr.io`, and `*-docker.pkg.dev`, or anonymous Bearer token
  exchange for public registries. Registry requests connect directly over
  HTTPS without honoring `HTTPS_PROXY`/`HTTP_PROXY` (SSRF defense).
- **Bare image names without a registry host (e.g. `scion-claude:latest`):**
  refused pre-flight with HTTP `422 Unprocessable Entity`
  (`image_digest_required`) without probing Docker Hub. Configure
  `image_registry` (so bare names are rewritten to your registry before
  runtime resolution), set a registry-qualified or digest-pinned `image:` in
  `profiles.<name>.harness_overrides.<hc>.image` or
  `harness_configs.<hc>.image`, or pass `--image`.

**Operator controls (under `runtimes.<name>.substrate`, operator-only):**

- `image_digest_resolution: strict` — disables network tag-to-digest
  resolution and fails closed with HTTP `422` (`image_digest_required`) for
  any image that is not already pinned by `@sha256:...`.
- `image_digest_allowed_registries: ["us-docker.pkg.dev", "*.gcr.io"]` —
  optional allowlist of public registry authorities permitted for
  tag-to-digest resolution (disallowed registries fail closed with HTTP `422`
  `image_digest_required`).
- `image_digest_cache_ttl: "5m"` — in-memory TTL for resolved digests (`"0s"`
  disables caching; max `"24h"`).

**Resolution order:** harness-config file → `settings.yaml`
`harness_configs.<hc>.image` → inline agent config →
`profiles.<name>.harness_overrides.<hc>.image` → `--image`; the last one set
wins, with `image_registry` rewriting bare names to
`<image_registry>/<image>` before the Substrate runtime runs. (Note: template
`scion-agent.yaml` files do not supply a live `image:` tier.)

**Recommended for reproducible production rollouts:** pin by digest in
`profiles.<name>.harness_overrides.<hc>.image` (or `harness_configs.<hc>.image`)
and optionally set `image_digest_resolution: strict`, or configure
`image_registry` so tagged images resolve automatically to immutable digests.

**Per-agent alternative:** pass `--image <registry>/scion-claude:tag` or
`--image <registry>/scion-claude@sha256:<digest>` at `scion start` time.

**Not recommended:** editing `image:` directly in the hub's `claude`
harness-config. That config is shared by every broker and runtime on the
hub:

- removing the key breaks non-substrate profiles, unless settings also set
  `harness_configs.claude.image`;
- existing agents keep whatever image they already resolved and must be
  recreated to pick up a change;
- a non-forced `scion harness-config upgrade` only fills in missing or
  empty keys (`mergeMissingMapValues`, `pkg/config/harness_config_upgrade.go`),
  so a digest pin survives it, but *deleting* the `image:` key instead of
  editing it gets the key re-added as `scion-claude:latest` on the next
  upgrade;
- `scion harness-config upgrade --force` reseeds `image:` from the bundled
  default unconditionally, discarding any pin here regardless of how it was
  set — re-apply it afterward if you go this route.

**Diagnostic:** `scion-agent.json` (the `image` field, in the agent's
directory on the broker) carries the image the agent's persisted config
resolved to, which `start` uses unless `--image` is passed — `--image` is
applied only for that one `start` call (`pkg/agent/run.go:353`) and is
never written back to `scion-agent.json`.

**Hub column note:** the hub's template image/config fields are not
populated by the template-upload path, though the file is read at runtime.
Verify the running image from the resolved actor image or broker log line,
not from the hub template record.

## Placeholders

Resolve every one of these before applying `broker.yaml`. None are secret;
secrets are handled separately (see "Secret creation" below). Cluster-level
placeholders for `cluster/workerpool.yaml` and `cluster/networkpolicy.yaml`
are documented in `cluster/README.md` — several are shared with this table
(`SUBSTRATE_WORKER_NAMESPACE`, `WORKER_SELECTOR_KEY`/`WORKER_SELECTOR_VALUE`,
`ATE_SYSTEM_NAMESPACE`); resolve them once and reuse the same values across
every manifest.

| Placeholder | Meaning |
|---|---|
| `BROKER_NAMESPACE` | Namespace the broker Deployment and its RBAC live in. Labeled `ate.dev/api-access: "true"` by `broker.yaml`, pinned by `cluster/networkpolicy.yaml`, and embedded in the broker's SPIFFE ID and OpenFGA `AccessPolicy` bindings (see below). |
| `BROKER_IMAGE` | Non-root `hub-gke` image (`--target hub-gke`, UID/GID `1000:1000`, or a published `scion-hub-gke` image) containing the `scion` binary (see "Building the broker image") |
| `ATE_SYSTEM_NAMESPACE` | Namespace hosting `ateapi` and `atenet-router` (upstream default: `ate-system`) |
| `SUBSTRATE_WORKER_NAMESPACE` | Namespace the actor **worker pods** run in. Not read by anything `broker.yaml` applies (agent logs are served per-actor via `/scion/v1/logs`, never from shared worker pods — see "Known limitations" below); used by `cluster/workerpool.yaml`, `cluster/networkpolicy.yaml`, and the verification commands below |
| `HUB_ENDPOINT` | The scion hub's URL |
| `HUB_BROKER_ID` | The broker's stable UUID from `scion runtime-broker register` (not secret — see below) |
| `HUB_CONNECTION_NAME` | The `--name` used at `register` time; also the credentials JSON filename |
| `WORKER_SELECTOR_KEY` / `WORKER_SELECTOR_VALUE` | One label key/value pinning actors to a `WorkerPool` — matched against **the `WorkerPool` object's own `metadata.labels`**, not any Pod label (see `cluster/README.md`, "`worker_selector`"). In Substrate v1.0.0, `sandbox_class` and `sandbox_config_name` moved to the `WorkerPool` (`cluster/workerpool.yaml` `spec.sandboxClasses[].configRef`). |
| `SNAPSHOT_STORAGE_URI` | Optional bucket/prefix for actor snapshots (`snapshot_config.storage_location`; requires Substrate's `PerTemplateSnapshotLocation` preview gate; leave empty to use `ate-api`'s `--snapshot-location`) |

(Note: CA trust uses the projected `servicedns.podcert.ate.dev/identity`
`ClusterTrustBundle` mounted via `ca_file` in `broker.yaml` — with dynamic
`ClusterTrustBundle` `list` fallback when `ca_file` and `cluster_trust_bundle`
are unset — rather than a static `CLUSTER_TRUST_BUNDLE_NAME` placeholder.)

**`BROKER_NAMESPACE` is baked into the router NetworkPolicy, router SPIFFE
allowlist, and `AccessPolicy` at apply time, not read live.** The optional
router `NetworkPolicy`'s `namespaceSelector` matches on `${BROKER_NAMESPACE}`'s
resolved value, and `atenet-router`'s `--ingress-allowed-spiffe-ids` flag plus
the OpenFGA `AccessPolicy` name `scion-substrate-broker` in
`${BROKER_NAMESPACE}`. If you later rename the broker's namespace, or redeploy
the broker into a different one, re-render `cluster/networkpolicy.yaml`, update
`atenet-router`'s `--ingress-allowed-spiffe-ids` flag (and your `ate-setup`
`ATE_INGRESS_ALLOWED_SPIFFE_IDS` / `--ingress-allowed-spiffe-ids` config so
re-runs keep it) plus the `AccessPolicy` bindings, and re-apply. The symptom
otherwise is exec/bootstrap or API calls failing with TLS/permission/timeout
errors even though the broker pod itself looks healthy.

**`egress_allow` entries are validated, and rejected entries block the
broker from starting an agent.** An actor's own egress policy must never let
it reach the router or other in-cluster services — that would undermine the
router SPIFFE mTLS and NetworkPolicy boundaries above that keep the
bootstrap-nonce fallback safe (see "Known limitations" below). `pkg/config.V1SubstrateConfig.Validate`
takes an allowlist-first approach: it accepts *only* public FQDNs
(optionally wildcarded as `*.example.com`), and rejects everything else,
including any IP/CIDR, catch-alls (`all`, `*`, `0.0.0.0/0`), non-ICANN or
internal-shaped hostnames, and hostnames ending in `.svc`, `.cluster.local`,
`.internal`, `.local`, or `.localhost`. See `ValidateEgressAllow`'s doc
comment (`pkg/config/substrate_egress.go`) for the exact rule set. None of
this protects against a validly-public hostname later resolving to a
private or in-cluster address — DNS rebinding, or a service that does this
by design.

**An actor's own git-clone remote and telemetry endpoint are added to its
egress allowlist only when `egress_allow` or a port-443 `egress_rules` entry
also covers them.** Both are
tenant-controllable (a workload's own `SCION_GIT_CLONE_URL`, or its
`SCION_OTEL_ENDPOINT`/`OTEL_EXPORTER_OTLP_*` telemetry endpoints), and
passing the same public-FQDN grammar above is not enough to trust them on
its own — a domain the tenant themselves registers, or a service like
nip.io/sslip.io that resolves an embedded IP octet on request (the cloud
metadata address included), is a perfectly well-formed public hostname. An
operator who wants an actor's real git remote or telemetry collector to
actually be reachable must list that host — or a wildcard covering it — in
`egress_allow` or a port-443 `egress_rules` entry themselves; an uncovered host
is silently dropped (logged, never added) rather than granted by default.

**The hub host added to an actor's egress allowlist comes from broker or
operator configuration only** — the request-level hub endpoint, the hub
connection endpoint, or this broker's own configured hub endpoint — never
from project settings or any other tenant-controllable source; when none of
those operator sources is available, no hub host is added to egress at all.

**The entire `runtimes.<name>` block above — not just `egress_allow` — is
operator-only.** A project's merged settings (an in-repo `.scion/settings.*`,
or a hub-managed project's own settings file) may only *select* an
operator-defined substrate profile by name; it may never define or override
`api_endpoint`, `router_endpoint`, `ca_file`/`cluster_trust_bundle`,
`router_ca_file`, `router_client_cert_file`, `router_server_name`,
`router_connect_endpoint`, `api_client_cert_file`, `bootstrap_auth`,
`actor_jwt_issuer`, `token_audience`, `egress_allow`, `state_namespace`, or
any other key in this table. The broker refuses to construct
a substrate runtime outright — a clear config error, never a silent merge — if
a project's settings define a substrate runtime block that doesn't match the
operator's own global settings byte for byte. This matters because this block
is exactly what a hijacked or malicious repo would need to control to redirect
the bootstrap payload (hub token, resolved secrets) to an attacker endpoint, or
to widen egress arbitrarily.

**Persisted actor state RBAC (`state_namespace`):** `broker.yaml` creates a
namespaced `scion-substrate-broker-state` Role/RoleBinding granting `secrets`
(`get, list, create, update, delete`) in `${BROKER_NAMESPACE}` so per-actor
state Secrets survive restarts and multi-replica HA. Keep `${BROKER_NAMESPACE}`
dedicated to the broker, or point `state_namespace` at a dedicated namespace
and move `scion-substrate-broker-state` into that namespace so the broker's
Secrets RBAC does not overlap with `scion-substrate-broker-hub-credentials`.

### `egress_trust_bundle`, `egress_trust_bundles`, and `egress_rules`: sdsmint MITM & credential injection

In Substrate v1, `buildEgressPolicy` emits protocol- and port-aware
`EgressPolicy` rules: when no MITM trust bundle is configured, public hosts on
port 443 use `TlsPassthrough` (SNI-filtered without TLS decryption, so actors
validate origins against public roots); when `egress-mitm.ate.dev` is
projected, public hosts on port 443 default to `Https` (gateway-intercepted)
for clusters running the **sdsmint** egress gateway
(`hack/install-ate.sh --deploy-atenet --experimental-use-sdsmint`) unless
`egress_default_protocol: tls_passthrough` or per-host `egress_rules` select
`tls_passthrough`. Under sdsmint, connections matched by an `https` rule have
TLS terminated at the gateway and re-originated with a per-SNI leaf certificate
chained to its own CA — not the origin's — so an actor validating only public
roots rejects it unless the MITM CA is projected.

Substrate supports two built-in trust bundle names:

- `egress-mitm.ate.dev` — the sdsmint egress gateway MITM CA;
- `system-roots.ate.dev` — Substrate's public WebPKI root CA store.

Configure either `egress_trust_bundle` (single name) or `egress_trust_bundles`
(list, mutually exclusive with `egress_trust_bundle`). When mixing `https`
(MITM) rules with `tls_passthrough` rules, project **both**
`egress-mitm.ate.dev` and `system-roots.ate.dev` (`egress_trust_bundles:
["egress-mitm.ate.dev", "system-roots.ate.dev"]`, or legacy
`egress_trust_bundle: egress-mitm.ate.dev` which appends `system-roots.ate.dev`
automatically when mixed with `tls_passthrough`). When enabled,
`buildActorTemplate` (`pkg/runtime/substrate_template.go`) adds a `system-info`
volume projecting the resolved bundles to `/run/ate/trust-bundle.pem`, and
points `NODE_EXTRA_CA_CERTS`, `GIT_SSL_CAINFO`, `SSL_CERT_FILE`,
`CURL_CA_BUNDLE`, `REQUESTS_CA_BUNDLE`, and `DENO_CERT` at that file, plus
`SSL_CERT_DIR=/run/ate`. See `docs/guides/egress-trust-bundle.md` in
agent-substrate/substrate for the full guide.

To inject API keys or service tokens at `atenet-egress` without placing raw
secrets inside actor memory, staged harness secret files, or
`/scion/v1/bootstrap`, add `egress_rules` with `protocol: https` and
`replace_headers` referencing `ate-secret://` credential provider URIs (or
`actor_jwt`). Setting `placeholder_env` (for example `ANTHROPIC_API_KEY` or
`OPENAI_API_KEY`) suppresses any raw secret for that environment variable from
bootstrap and injects a non-secret placeholder (`scion-egress-injected` by
default) so client SDKs still emit the target header while zero-secret Hub
deployments satisfy auth preflight without overriding explicit or auto-detected
non-API-key auth modes (such as `vertex-ai` or `oauth-token`). Avoid setting
`placeholder_env: GITHUB_TOKEN` when Scion's GitHub App token refresh flow is
enabled (it conflicts with installation token refresh) or when agents need
`git` HTTPS operations against `github.com` via `sciontool credential-helper`
(an `api.github.com`-only Bearer header rule does not cover `github.com` git
HTTP Basic auth). See `deploy/substrate/settings.example.yaml`
and `docs/guides/egress-credential-injection.md` in agent-substrate/substrate
for credential provider setup (`k8s-credential-provider-namespace-policy`).

`SSL_CERT_DIR` scopes Go and Python's `ssl` module to `/run/ate` (which holds
both the MITM CA and public WebPKI roots when `system-roots.ate.dev` is
projected, or only the MITM CA otherwise), while curl, git, and Node treat
their vars additively on top of system roots. substrate-serve's exec path
(`/scion/v1/exec`) carries all `substrateenv.TrustBundleVarNames` through
explicitly via a direct credential drop (never `su`).

**Setting `egress-mitm.ate.dev` on a plain (non-sdsmint) install breaks every
actor** — with nothing backing the `ClusterTrustBundle` name, the actor fails
to start entirely. Leaving both `egress_trust_bundle` and
`egress_trust_bundles` empty (the default) is byte-identical to not having this
feature at all.

### `websocket_egress`: opt in to Conduit & outbound tunnels on Substrate v1.1.0-rc.2+

By default (`websocket_egress: false`), `sciontool substrate-serve` keeps
outbound Conduit sessions, port-forward tunnels, and auto-expose disabled so
actors running on Substrate v1.0.x (where `atenet-egress` rejects WebSocket
upgrades with HTTP 403) do not spin retrying an unreachable tunnel.

On clusters running **Agent Substrate v1.1.0-rc.2 or newer** (which carries
WebSocket over HTTP/1.1 through `atenet-egress`), set
`runtimes.<name>.substrate.websocket_egress: true` in operator settings to
enable Conduit agent sessions (TCP port forwarding, Conduit PTY/SSH, and
control RPCs), legacy port-forward tunnel fallback, and auto-expose inside
actors. Like every other field under `runtimes.<name>.substrate`, this setting
is operator-only and cannot be overridden by project or repository settings.
`substrate-serve`'s own control port (`80` by default) is automatically denied
for Conduit TCP/SSH forwarding, legacy port-forwarding, and auto-expose.

Interactive terminal attach (`scion attach` and the Hub Web PTY) works via
`GET /scion/v1/pty` over `atenet-router` regardless of `websocket_egress` (and
also via Conduit PTY when `websocket_egress: true` and `hub.conduit` are
enabled).

### `server.broker.broker_id` in the ConfigMap

`HUB_BROKER_ID` fills `server.broker.broker_id` (`pkg/config/settings_v1.go`
`V1BrokerConfig`), populated by the same `scion runtime-broker register` run
that produces the credentials Secret. It's a stable UUID, not a credential,
so it's fine in a ConfigMap. The same struct also has `broker_token` — that
field **is** the secret (the older single-shared-secret auth mode) and must
never go in this ConfigMap. This deployment authenticates with the newer,
per-connection `hub-credentials/<name>.json` file instead (see "Secret
creation"), so `broker_token` is deliberately absent from `broker.yaml`.

## Building the broker image

The broker is the same `scion` binary the Hub uses, built from the repo-root
`Dockerfile`'s non-root **`hub-gke`** stage (`--target hub-gke`, stage 4:
`USER 1000:1000`, `ENV HOME=/home/scion`, `/home/scion/.scion` pre-created and
owned by `1000:1000` with mode `0755`, inheriting
`ENTRYPOINT ["/usr/local/bin/scion"]`). `broker.yaml` sets
`runAsNonRoot: true`, `runAsUser: 1000`, and `runAsGroup: 1000`, so the
default (no `--target`) `Dockerfile` stage — which runs as root — is refused
at pod admission. Build and push the `hub-gke` target from this repo (or use a
published `scion-hub-gke` image built by `image-build/cloudbuild-hub-gke.yaml`):

```sh
docker build -f Dockerfile \
  --target hub-gke \
  --build-arg GIT_COMMIT="$(git rev-parse HEAD)" \
  --build-arg VERSION="$(git describe --tags --exact-match 2>/dev/null || true)" \
  -t "${BROKER_IMAGE}" .
docker push "${BROKER_IMAGE}"
```

Passing `GIT_COMMIT` (and `VERSION` on tagged releases) stamps the binary via
`ldflags` because `.dockerignore` excludes `.git`. Without these build args,
the broker reports version `unknown` and the Hub flags it with
`broker_version_unknown`.

Nothing broker-specific is baked into the image — `broker.yaml`'s `args`
select broker-only mode (`--enable-runtime-broker` without `--enable-hub`).
The `hub-gke` stage's pre-created `1000:1000` (`0755`) `/home/scion/.scion`
directory is also what satisfies `scionfs.PolicyPrivateState` ownership and
permission checks when the broker writes local state (`project-configs/`,
`projects/`, `cache/`, launch markers) without mounting an `emptyDir` over
`/home/scion/.scion`.

## Secret creation (out-of-band, never in this manifest)

The broker connects **outward** to the scion hub using HMAC credentials
obtained by registering, not by anything baked into the image or the
ConfigMap.

1. From a machine with hub access (not the cluster), register:

   ```sh
   scion runtime-broker start --foreground &   # or as a background daemon
   scion runtime-broker register --name "${HUB_CONNECTION_NAME}" \
     --hub "${HUB_ENDPOINT}"
   ```

   This writes `~/.scion/hub-credentials/${HUB_CONNECTION_NAME}.json` and
   prints the broker's `brokerId` — that's `HUB_BROKER_ID` above.

2. Create the Secret directly from that file — never paste its contents into
   a committed manifest:

   ```sh
   kubectl create secret generic scion-substrate-broker-hub-credentials \
     --namespace "${BROKER_NAMESPACE}" \
     --from-file="${HUB_CONNECTION_NAME}.json=${HOME}/.scion/hub-credentials/${HUB_CONNECTION_NAME}.json"
   ```

   `broker.yaml` mounts this Secret read-only (`defaultMode: 0444`, decimal 292)
   at `/home/scion/.scion/hub-credentials/${HUB_CONNECTION_NAME}.json` inside
   the broker container. Kubelet projects Secret files owned by `root:root`
   regardless of `runAsUser`, so `0444` allows the non-root `hub-gke` process
   (`UID 1000`) to read the credentials without setting a pod-level `fsGroup`
   (matching `deploy/helm/scion-hub/templates/deployment.yaml` and preserving
   `scionfs.PolicyPrivateState` directory checks).

3. Rotation: re-run `register --force` on the registering machine, then
   `kubectl create secret ... --dry-run=client -o yaml | kubectl apply -f -`
   (or delete + recreate) with the refreshed file. There is no in-cluster
   rotation mechanism today.

## Substrate authorization and router allowlist

Substrate v1.0.0 requires explicit authorization on both `ateapi` (OpenFGA
`AccessPolicy`) and `atenet-router` (`--ingress-allowed-spiffe-ids` CLI flag):

### `ateapi` OpenFGA `AccessPolicy`

Grant permissions to **both** broker identities in the `AccessPolicy`
(TokenRequest bearer authentication resolves to the Kubernetes ServiceAccount
principal, while pod-cert mTLS via `api_client_cert_file` resolves to the
SPIFFE identity):

```sh
kubectl ate create access-policy --global -f - <<EOF
metadata:
  name: default
bindings:
  - role: owner
    members:
      - user:system:serviceaccount:${BROKER_NAMESPACE}:scion-substrate-broker
      - user:spiffe://cluster.local/ns/${BROKER_NAMESPACE}/sa/scion-substrate-broker
EOF
```

(If a global policy already exists, update it with `kubectl ate get access-policy --global`
and `kubectl ate update access-policy --global -f ...` rather than
overwriting existing members.)

### `ate-api-server` `MintActorJwt` authorization (required for default `bootstrap_auth: actor_jwt`)

By default (`bootstrap_auth: actor_jwt`, `.design/kubernetes/substrate-runtime.md` §5.2),
the broker cryptographically authenticates `POST /scion/v1/bootstrap` by minting
a short-lived, per-actor JWT via `ateapi`'s `Control.MintActorJwt` RPC and
configuring `sciontool substrate-serve` in the `ActorTemplate` to verify the
JWT's signature (against the cluster's public JWKS fetched via OIDC discovery
from `actor_jwt_issuer`, defaulting to `https://idp.${ATE_SYSTEM_NAMESPACE}.svc`),
issuer, audience (`scion-substrate-bootstrap`), expiration, and live per-actor
metadata projected into `/run/ate/actor/{atespace,name,uid}`.

In Agent Substrate, `Control.MintActorJwt` is gated on the `egress_gateway`
relation (`can_mint_actor_jwt`), which is granted **only** to callers presenting
an mTLS client certificate (`api_client_cert_file`, enabled by default in
`broker.yaml`) whose SPIFFE ID is passed to `ate-api-server` via
`--egress-gateway-spiffe-id` (configured via `ATE_EGRESS_GATEWAY_EXTRA_SPIFFE_IDS`
during installation):

```text
spiffe://cluster.local/ns/${BROKER_NAMESPACE}/sa/scion-substrate-broker
```

Even a `global owner` OpenFGA binding receives `PermissionDenied` from
`MintActorJwt` unless this SPIFFE ID is configured on `ate-api-server` and
`api_client_cert_file` is set in broker settings. If your cluster uses a custom
or federated actor JWT issuer URL, set `actor_jwt_issuer` explicitly in the
broker's substrate runtime config.

**Explicit legacy fallback:** on clusters where the operator cannot grant the
broker `--egress-gateway-spiffe-id` on `ate-api-server`, set
`bootstrap_auth: first_bootstrap_wins` in the broker's substrate runtime config.
This opts back into the single-shot "first bootstrap wins" verifier (which
relies on `atenet-router` mTLS + NetworkPolicy enforcement rather than per-actor
JWT verification).

### `atenet-router` SPIFFE mTLS allowlist

`atenet-router` only accepts mTLS connections from SPIFFE identities passed to
the `atenet-router` container via its `--ingress-allowed-spiffe-ids` CLI flag
(repeated or comma-separated). The broker's SPIFFE ID is:

```text
spiffe://cluster.local/ns/${BROKER_NAMESPACE}/sa/scion-substrate-broker
```

- **At install time (`ate-setup`):** `ATE_INGRESS_ALLOWED_SPIFFE_IDS` is an
  `ate-setup` install-time variable (fallback for `ate-setup`'s
  `--ingress-allowed-spiffe-ids` flag / `ingressAllowedSPIFFEIDs` config key).
  Include the broker's SPIFFE ID alongside any other clients (such as
  `spiffe://cluster.local/ns/${ATE_SYSTEM_NAMESPACE}/sa/atenet-client`) when
  running `ate-setup`:

  ```sh
  export ATE_INGRESS_ALLOWED_SPIFFE_IDS="spiffe://cluster.local/ns/${ATE_SYSTEM_NAMESPACE}/sa/atenet-client,spiffe://cluster.local/ns/${BROKER_NAMESPACE}/sa/scion-substrate-broker"
  ```

- **On an already-deployed cluster:** do **not** set
  `ATE_INGRESS_ALLOWED_SPIFFE_IDS` as a container environment variable on
  `Deployment/atenet-router` — the `atenet-router` binary ignores that env var
  and reads `--ingress-allowed-spiffe-ids` CLI flags from its `args` instead.
  Inspect the current `args` and append (or update) the flag on the
  `atenet-router` container:

  ```sh
  # Confirm container 0 is atenet-router and inspect its existing args:
  kubectl -n "${ATE_SYSTEM_NAMESPACE}" get deploy atenet-router \
    -o jsonpath='{range .spec.template.spec.containers[*]}{.name}: {.args}{"\n"}{end}'

  # Append the broker's SPIFFE ID as a repeated --ingress-allowed-spiffe-ids flag
  # (assuming container 0 is atenet-router; verify with the command above or edit
  # with `kubectl -n "${ATE_SYSTEM_NAMESPACE}" edit deploy atenet-router`):
  kubectl -n "${ATE_SYSTEM_NAMESPACE}" patch deploy atenet-router --type=json \
    -p="[{\"op\":\"add\",\"path\":\"/spec/template/spec/containers/0/args/-\",\"value\":\"--ingress-allowed-spiffe-ids=spiffe://cluster.local/ns/${BROKER_NAMESPACE}/sa/scion-substrate-broker\"}]"
  ```

  Updating `--ingress-allowed-spiffe-ids` rolls the `atenet-router` pod. Also
  update your `ate-setup` config / `ATE_INGRESS_ALLOWED_SPIFFE_IDS` value so a
  later `ate-setup` re-run does not overwrite the patched Deployment args.

## Apply order

```sh
# 0. Cluster prerequisites and cluster-level scion objects — see
#    cluster/README.md, cluster/workerpool.yaml, cluster/networkpolicy.yaml.
#    Do this first: broker.yaml's ConfigMap references a WorkerPool that
#    must already exist, and its NetworkPolicy verification steps below
#    assume enforcement is already on.

# 1. Resolve placeholders (envsubst reads ${VAR} from the environment).
export BROKER_NAMESPACE=scion-substrate-broker
export BROKER_IMAGE=...
export ATE_SYSTEM_NAMESPACE=ate-system
export SUBSTRATE_WORKER_NAMESPACE=scion-agents
export HUB_ENDPOINT=...
export HUB_BROKER_ID=...
export HUB_CONNECTION_NAME=scion-integration
# Must match the target WorkerPool's own metadata.labels, NOT a Pod label —
# see cluster/README.md, "worker_selector".
export WORKER_SELECTOR_KEY=pool
export WORKER_SELECTOR_VALUE=scion-agents
export SNAPSHOT_STORAGE_URI=gs://<your-bucket>/scion/   # or "" if using server --snapshot-location

envsubst < deploy/substrate/broker.yaml > /tmp/broker.rendered.yaml

# 2. Validate before touching the cluster (see "Validation" below).

# 3. Namespace (labeled ate.dev/api-access=true) + RBAC + ConfigMap + Deployment
#    first, so the Secret step below has somewhere to land and the Deployment
#    has everything it needs the moment it starts. (The router NetworkPolicy is
#    applied separately, in step 0, from cluster/networkpolicy.yaml.)
kubectl apply -f /tmp/broker.rendered.yaml

# 4. Create the Secret (see "Secret creation" above) — do this AFTER step 3
#    creates the namespace, before the Deployment's pod actually starts
#    scheduling. A missing (non-optional) Secret volume source leaves the
#    pod in ContainerCreating with a FailedMount event, not CrashLoopBackOff,
#    until the Secret exists.
kubectl create secret generic scion-substrate-broker-hub-credentials ...

# 5. Grant ateapi AccessPolicy permissions, add the broker SPIFFE ID to
#    ate-api-server's --egress-gateway-spiffe-id (required for MintActorJwt
#    bootstrap auth), and add it to atenet-router's
#    --ingress-allowed-spiffe-ids CLI flag (or ate-setup's
#    ATE_INGRESS_ALLOWED_SPIFFE_IDS at install time — see "Substrate
#    authorization and router allowlist" above).
```

`envsubst` isn't preinstalled everywhere; on Debian/Ubuntu it's in the
`gettext-base` package. If you don't have it, any templating pass that
resolves `${VAR}` (kustomize's `configMapGenerator` + patches, `sed`, etc.)
works equally well — the manifests themselves have no envsubst-specific
syntax.

## Validation

`kubectl apply --dry-run=client` needs a reachable API server for discovery
even in client-only mode, so it's not usable from a machine with no cluster
access at all. Two options that don't require one:

```sh
# Static schema validation: https://github.com/yannh/kubeconform
# Note: broker.yaml uses projected clusterTrustBundle and podCertificate
# volume sources (Kubernetes 1.35+).
go install github.com/yannh/kubeconform/cmd/kubeconform@latest
kubeconform -strict -summary -kubernetes-version 1.35.0 /tmp/broker.rendered.yaml

# Once you *do* have cluster access:
kubectl apply --dry-run=client -f /tmp/broker.rendered.yaml
kubectl apply --dry-run=server -f /tmp/broker.rendered.yaml   # catches RBAC/CRD-shape issues client-side can't
```

`cluster/workerpool.yaml` uses a Substrate CRD (`WorkerPool`,
`ate.dev/v1`) that a generic schema validator has no built-in schema
for — see `cluster/README.md`, "Validating `workerpool.yaml`", for the
CRD-schema `kubeconform` recipe (offline) and the `kubectl apply
--dry-run=server` alternative (once Substrate is installed).

## Broker API exposure

The Deployment passes `--host=0.0.0.0` so the broker's own API (port 9800,
used by the `readinessProbe`/`livenessProbe`) binds to all interfaces, not
just loopback. Without it, a standalone broker in `--hosted` mode (no
`--enable-hub`) binds to `127.0.0.1` by default — a safety net
(`loadAndReconcileConfig`, `cmd/server_foreground.go`) so a *fresh* broker
with no HMAC keys yet can still be reached locally by `scion runtime-broker
register` before those keys exist. kubelet's probes connect to the **pod
IP**, not to `127.0.0.1` inside the container's own network namespace, so
that default would make both probes fail with connection-refused.

**This is safe because the broker's own HMAC auth is unconditionally
"strict mode."** The live `ServerConfig` built for this deployment
(`startRuntimeBroker`, `cmd/server_foreground.go`) hardcodes `BrokerAuthEnabled: true,
BrokerAuthStrictMode: true` and, more importantly, **refuses to start at
all** on a non-loopback host unless valid HMAC keys are already loaded
(`validateBrokerAuthStartup`, `pkg/runtimebroker/server.go`). It does not
fall open to unauthenticated non-loopback listening under any configuration
this manifest produces. An **empty or invalid** Secret makes the container
fail closed (`CrashLoopBackOff`) rather than serve `:9800` unauthenticated. A
Secret that is **missing entirely** never reaches that code at all — the
non-optional Secret volume keeps the pod in `ContainerCreating` with a
`FailedMount` event until the Secret exists.

**There is now a bare default-deny-ingress NetworkPolicy on the broker
namespace** (`cluster/networkpolicy.yaml`'s `scion-broker-default-deny-ingress`),
denying any in-cluster peer other than kubelet (whose own readiness/
liveness probe traffic is exempt from NetworkPolicy enforcement, the same
as the router's probes — see `cluster/README.md`). This closes the gap a
previous version of this doc left open as "worth doing, but not added
here": it does not need the node-CIDR-dependent "kubelet only" *allow* rule
that question was stuck on, because a bare default-deny needs no peer list
at all — kubelet's probe traffic was never subject to a NetworkPolicy
denial in the first place. HMAC auth (above) is still the primary defense;
this NetworkPolicy is defense in depth, same as the worker-namespace
baseline.

## Bootstrap files: home delivery

`buildBootstrapFiles` (`pkg/runtime/substrate_bootstrap.go`) assembles the
`POST /scion/v1/bootstrap` payload's `files` array from three sources, in
precedence order: the broker-composed agent home (harness-config `home/`,
the template home, and skills), then resolved auth files, then file-type
resolved secrets. Later sources win on a path collision, and exactly one
entry per path reaches the wire.

**This delivery model is deliberately narrower than Docker/Podman or
cloudrun-sandbox, which bind-mount or relocate the home directly:**

- **Copy-in, one-way.** Files are read once, at bootstrap time. Nothing the
  actor writes afterwards syncs back.
- **Additive over the image's home, not a replacement.** The actor image's
  own `/home/scion` is not cleared first.
- **Only regular files are shipped.** The walk never follows a symlink, and
  skips (counting but never reading) fifos, sockets, and devices.

**No symlink traversal in a target's path.** A file-secret or auth target
that traverses a symlink anywhere in its path — including a system symlink
like `/var/run -> /run` — fails bootstrap with HTTP `422`
(`bootstrap_path_symlink`). Use the resolved form of the target instead
(`/run/secrets/...` rather than `/var/run/secrets/...`).

**Targets must resolve under the agent home.** A file-secret or auth target
that does not resolve under the agent home directory — an absolute path
outside it, or a `..`-relative escape from it — fails bootstrap with HTTP
`422` (`bootstrap_path_outside_home`), before anything is written.

**Size cap.** Total decoded size across every file (home + auth + secrets,
after dedup) is capped at 16 MiB (`maxBootstrapFilesTotalBytes`,
`pkg/runtime/substrate_bootstrap.go`) — sized with headroom under the 64 MiB
raw-body limit `sciontool substrate-serve`'s bootstrap handler enforces
(`maxBootstrapBodyBytes`, `pkg/sciontool/substrate/server.go`). Exceeding the
cap fails the run with an error naming only the cap and the total size,
never a path or file content.

**A separate, in-actor secrets path has its own symlink rule — not the same
rule as above.** Independent of the `POST /scion/v1/bootstrap` delivery
above, `sciontool init` also decodes and writes any `SCION_STAGED_SECRETS`
payload directly inside the actor (`pkg/stagedsecrets`) — the mechanism every
runtime, not just substrate, uses to stage file and variable secrets without
bind-mounting them from the host. This path has no "must resolve under the
agent home" rule at all (unlike the bootstrap targets above, any destination
is allowed), and its symlink handling is narrower than a blanket refusal: a
staged secret's parent directory is resolved component-by-component
(`dirfd.EnsureDirTrustedAncestorFollow`), and a symlink is followed, not
refused, when both it and its containing directory are root-owned and not
group/other-writable — a system-configured alias like `/var/run -> /run`
that no workload can have planted or redirected. Any symlink that doesn't
meet that trusted-ownership bar is refused, and init refuses the write
rather than following it.

## Verification commands (once applied to a real cluster)

```sh
# Broker pod is up and READY (the readinessProbe hits /readyz, which
# returns 503 while the default runtime is degraded; the broker image has
# no wget/curl, so don't exec a check into it).
kubectl -n "${BROKER_NAMESPACE}" get pods -l app=scion-substrate-broker

# Or hit /healthz from your own workstation:
kubectl -n "${BROKER_NAMESPACE}" port-forward deploy/scion-substrate-broker 9800:9800 &
curl -s localhost:9800/healthz

# Broker registered and heartbeating (from a machine with hub access):
scion runtime-broker status --broker "${HUB_BROKER_ID}"

# Projected certificates mounted cleanly (check events/mounts):
kubectl -n "${BROKER_NAMESPACE}" describe pod -l app=scion-substrate-broker

# TokenRequest RBAC works (always required: substrate.Dial attaches per-RPC
# ServiceAccount bearer credentials alongside api_client_cert_file mTLS, which
# is required for default bootstrap_auth: actor_jwt):
kubectl -n "${BROKER_NAMESPACE}" logs deploy/scion-substrate-broker | grep -i "substrate: mint ateapi token"

# active_profile: substrate is doing its job — the broker's own heartbeat
# should never fall back to auto-detecting a local container runtime:
kubectl -n "${BROKER_NAMESPACE}" logs deploy/scion-substrate-broker | grep -i "docker ps failed"
# Expect: no output.

# ---- Router ingress enforcement: verify on the cluster, not just that
# manifests applied. Check whether ate-setup's built-in NetworkPolicy/atenet-router
# is present (it permits ports https/8443 and connect-tls/8444 from all
# namespaces; because NetworkPolicies on the same pods are OR'd, applying
# cluster/networkpolicy.yaml alongside it does NOT narrow TCP access on
# 8443/8444 — actual enforcement comes from SPIFFE mTLS via
# --ingress-allowed-spiffe-ids). ----
kubectl -n "${ATE_SYSTEM_NAMESPACE}" get networkpolicy atenet-router \
  atenet-router-restrict-ingress --ignore-not-found

# (a) From a throwaway pod OUTSIDE the broker namespace:
kubectl run netpol-probe --rm -it --restart=Never \
  --namespace default \
  --image=curlimages/curl -- \
  curl -skS --max-time 5 "https://atenet-router.${ATE_SYSTEM_NAMESPACE}.svc/scion/v1/healthz"
# Expect:
# - On a standard `ate-setup` cluster (where `NetworkPolicy/atenet-router` is
#   present): reaches :8443 TCP and FAILS at mTLS client-certificate
#   verification (TLS handshake/certificate alert, or connection reset/broken
#   pipe under TLS 1.3 — never an HTTP 200/404), confirming
#   `--ingress-allowed-spiffe-ids` / mTLS enforcement is active. (Probing
#   plaintext `http://atenet-router.${ATE_SYSTEM_NAMESPACE}.svc/...` fails/times
#   out because plaintext ports are closed.)
# - If you explicitly removed `ate-setup`'s `NetworkPolicy/atenet-router` so
#   `atenet-router-restrict-ingress` is the sole ingress policy on 8443/8444:
#   fails with a TCP connect timeout (dropped at the NetworkPolicy layer
#   before the TLS handshake).

# (b) From a throwaway pod INSIDE the broker namespace: reaches :8443 TLS,
#     fails at mTLS client-cert verification (no PodCertificate on the throwaway
#     pod) rather than timing out; plaintext :80 fails/times out because
#     plaintext ports are closed.
kubectl run netpol-probe --rm -it --restart=Never \
  --namespace "${BROKER_NAMESPACE}" \
  --image=curlimages/curl -- \
  curl -skS --max-time 5 "https://atenet-router.${ATE_SYSTEM_NAMESPACE}.svc/scion/v1/healthz"
# Expect: TLS handshake/certificate alert or connection reset/broken pipe
# (TCP permitted; enforced by router mTLS), NOT a TCP connect timeout or HTTP
# response.

# ---- Worker-namespace NetworkPolicy: this manifest does NOT create one —
# Substrate's own atecontroller auto-creates a per-WorkerPool NetworkPolicy
# (podSelector on the pool name, ingress only from atenet-router pods within
# ATE_SYSTEM_NAMESPACE, all ports). What's left to verify is that it exists
# and works, not to create it: ----

# (c) Confirm the controller-generated policy exists for the WorkerPool
# backing SUBSTRATE_WORKER_NAMESPACE:
kubectl -n "${SUBSTRATE_WORKER_NAMESPACE}" get networkpolicy \
  -l 'ate.dev/worker-pool' -o wide
# Expect at least one NetworkPolicy. No result means either the WorkerPool
# doesn't exist yet (start an agent on this profile first) or the
# controller isn't running — either way, worker pods lack network-level
# ingress restriction (and the first_bootstrap_wins fallback has no
# worker-side protection at all).

# (d) Confirm it actually blocks direct pod-IP access from outside
# ate-system. Requires a real worker pod IP (start at least one agent
# first). :8080 is a plain-HTTP port on the worker pod's own container,
# convenient to probe with curl:
WORKER_POD_IP=$(kubectl -n "${SUBSTRATE_WORKER_NAMESPACE}" get pods \
  -o jsonpath='{.items[0].status.podIP}')

kubectl run netpol-probe --rm -it --restart=Never \
  --namespace default \
  --image=curlimages/curl -- \
  curl -sS --max-time 5 "http://${WORKER_POD_IP}:8080/readyz"
# Expect: a timeout/connection error. Any HTTP response means the packet
# reached the pod and no applicable policy blocked it.

# (e) Confirm it still allows the router itself through:
kubectl run netpol-probe --rm -it --restart=Never \
  --namespace "${ATE_SYSTEM_NAMESPACE}" \
  --overrides='{"metadata":{"labels":{"app":"atenet-router"}}}' \
  --image=curlimages/curl -- \
  curl -sS --max-time 5 -o /dev/null -w '%{http_code}\n' \
  "http://${WORKER_POD_IP}:8080/readyz"

# (f) Confirm a plain pod in ate-system WITHOUT that label is refused, same
# as (d) — proves the selector is really an AND of namespace and pod label:
kubectl run netpol-probe --rm -it --restart=Never \
  --namespace "${ATE_SYSTEM_NAMESPACE}" \
  --image=curlimages/curl -- \
  curl -sS --max-time 5 "http://${WORKER_POD_IP}:8080/readyz"
# Expect: refused, same as (d).
```

## First agent

Once the broker is `Ready` and registered (verification commands above):

1. **Configure a registry-qualified or digest-pinned image** (via
   `image_registry`, `profiles.<name>.harness_overrides.<hc>.image`,
   `harness_configs.<hc>.image`, or `--image`) — see "Agent image digest
   pinning and tag resolution" above. Bare image names without a registry host
   fail closed with HTTP `422` (`image_digest_required`).
2. **Warm the template** before pointing real traffic at it — the first
   create against any template builds its golden snapshot and can take well
   over a minute. See `OPERATIONS.md`, "Warm the template before first use".
3. **Start the agent:**
   ```sh
   scion start --profile substrate --broker "${HUB_CONNECTION_NAME}" my-first-agent "echo hello"
   scion list | grep my-first-agent
   ```
4. If it doesn't reach `running`, check the broker logs and the verification
   commands above before assuming the runtime itself is at fault — most
   first-run failures are a placeholder resolved wrong (`worker_selector`
   mismatched against the WorkerPool's own labels is the most common one —
   see `cluster/README.md`) or the Secret from "Secret creation" missing.

## Known limitations

- **`scion stop` destroys the agent on substrate; native checkpoint suspend is
  gated behind `hub.native_suspend`.** An explicit `Stop` calls `Delete`, so
  the actor, its workspace, and its worker slot are destroyed — a later
  `scion start` provisions a fresh actor from the template and any uncommitted
  work is lost. To checkpoint an agent without losing RAM or `/workspace`
  state, enable the server-only `hub.native_suspend` experiment on the Hub
  (off by default; added in `#5887`, `pkg/runtime/substrate_suspend.go`). When
  `hub.native_suspend` is enabled, suspend and idle/stalled auto-suspend call
  `SuspendActor` (`SNAPSHOT_FIDELITY_MEMORY` + durable `/workspace`), release
  the worker slot, and keep the actor resumable in place (reconciling
  `EgressPolicy` and refreshing hub tokens on resume; boot-time edits such as
  `image`, `resources`, `env`, `secrets`, or `limits` made while suspended
  still require a full `stop` and `start`). While `hub.native_suspend` is off,
  suspend dispatches `/stop` and destroys the actor.
- **Bootstrap auth fallback (`bootstrap_auth: first_bootstrap_wins`).**
  By default (`bootstrap_auth: actor_jwt`), `sciontool substrate-serve` verifies
  a `Control.MintActorJwt`-minted JWT bound to the actor's live
  `/run/ate/actor/{atespace,name,uid}` identity and rejects unauthenticated or
  forged requests with HTTP `401`. Only when an operator explicitly opts into
  `bootstrap_auth: first_bootstrap_wins` does `sciontool substrate-serve` accept
  any non-empty bearer token once, relying on `atenet-router` TLS 1.3 mTLS
  (`--ingress-allowed-spiffe-ids`, configured at install time via `ate-setup`'s
  `ATE_INGRESS_ALLOWED_SPIFFE_IDS` / `--ingress-allowed-spiffe-ids`) plus
  multiple NetworkPolicies from *different owners*: `ate-setup`'s built-in
  `NetworkPolicy/atenet-router` (which admits `8443`/`8444` from all
  namespaces, leaving SPIFFE mTLS as the primary router access boundary unless
  the operator deletes `NetworkPolicy/atenet-router` and relies on
  `atenet-router-restrict-ingress` from `cluster/networkpolicy.yaml`), the
  worker policy Substrate itself generates per `WorkerPool` (restricting
  worker-pod ingress to `atenet-router` pods within `ATE_SYSTEM_NAMESPACE`),
  and the default-deny ingress baseline this deployment adds for the worker
  namespace (`cluster/networkpolicy.yaml`). NetworkPolicy objects targeting
  the same pods are OR'd
  together: a **hand-written ALLOW policy** here would only *widen* access
  beyond what Substrate's tighter, purpose-built policy grants, which is why
  this folder doesn't hand-write one. A **default-deny with no rules** is
  different — it adds no allow to that union, so it cannot widen anything;
  it only closes ingress for pods the controller-generated policy doesn't
  already cover, which is why that one *is* shipped (`cluster/networkpolicy.yaml`).
  None of these alone is sufficient — verifying router mTLS/NetworkPolicy
  without also confirming the worker-side ones (verification steps (c)–(f)
  above) is not a complete check.
- **NetworkPolicy enforcement requires an enforcing CNI, and nothing warns
  if it's missing.** A GKE cluster created without Dataplane V2 or the
  Calico add-on silently accepts NetworkPolicy objects and enforces none of
  them. See `cluster/README.md`, "Enabling NetworkPolicy enforcement".
- **Kubelet health-check probes are exempt from NetworkPolicy on GKE, by
  design, on both enforcement backends.** Neither the router's own probes
  nor a worker pod's readiness probe need an explicit allow rule for this
  reason — a documented Kubernetes/GKE networking property, not something
  specific to this manifest.
- **Metrics/monitoring scraping on custom installs.** On standard `ate-setup`
  clusters, `ate-setup` ships `NetworkPolicy/ate-system-observability` in
  `${ATE_SYSTEM_NAMESPACE}` admitting `envoy-metrics` (`9902`) and health
  ports (Envoy admin `9901` is loopback-only in Substrate v1.0.0+). On custom
  clusters without `ate-system-observability`, `atenet-router-restrict-ingress`
  only opens TLS ports `8443`/`8444` to `${BROKER_NAMESPACE}` and does not add
  an allow rule for metrics scrapers.
- **The precise worker-pod-to-router allow rule is Substrate's
  responsibility, not this folder's.** This deployment adds a default-deny
  ingress floor for the worker namespace (`cluster/networkpolicy.yaml`), but
  the actual allow — worker pods reachable only from `atenet-router` pods —
  comes from Substrate's own per-`WorkerPool` controller-generated policy.
  This deployment has no control over that allow rule beyond verifying it
  exists (step (c) above) — if the pool controller isn't running, is
  misconfigured, or a future Substrate version changes that controller's
  behavior, worker pods lose their intended ingress restriction with no
  signal from anything in `deploy/substrate/` (though the default-deny
  baseline means the failure mode is "unreachable" rather than "open").
- **No Helm chart, no doctor integration.** This is a
  minimal fixture. The polished chart and automated pre-flight checks are
  future work. (Periodic ActorTemplate garbage collection is enabled by
  default; see `OPERATIONS.md`.)
- **No in-cluster Hub-credential rotation.** See "Secret creation" step 3.
  (Server CAs via `ca_file`/`router_ca_file`/`ClusterTrustBundle` and workload
  client certs via projected `PodCertificate` reload automatically without
  restarting the broker.)
- **Logs.** `scion logs` and the web log view read the actor's
  `/home/scion/agent.log` through the authenticated `GET /scion/v1/logs`
  control-server endpoint while the actor is running (never touching shared
  worker pod logs). Logs are not readable while an actor is suspended (reading
  logs does not auto-resume a suspended actor), for legacy actors bootstrapped
  before broker state persistence was enabled (or whose state Secret was
  deleted), or if the container crashed before `substrate-serve` completed
  bootstrap. For pre-bootstrap container crashes,
  operators who already hold `get` on `pods/log` in the worker namespace can
  still inspect worker-pod output filtered by actor UID:
  ```sh
  kubectl logs -n <worker-namespace> <worker-pod> -c ateom \
    | jq -Rc 'fromjson? | objects | select(.["logging.googleapis.com/labels"]?["ate.actor.uid"]? == "<actor-uid>")'
  ```
- **`profiles.local`/`profiles.remote` are repointed at the substrate
  runtime in the ConfigMap on purpose** — not an oversight. The embedded
  default settings always define these two profiles against the docker and
  Kubernetes runtimes; left alone, this broker would discover both as
  auxiliary runtimes on every request and their list calls would fail here
  (no docker binary, no pod-list RBAC). If your deployment ever names either
  profile intentionally expecting docker/Kubernetes semantics, treat this
  repoint as a one-line thing to revisit.
- **Volume-only resume across signing-key retirement.** In default
  `bootstrap_auth: actor_jwt` mode, the public JWKS baked into an
  `ActorTemplate` is immutable for actors created from that template. New
  launches automatically refresh the broker's cached JWKS and build a new
  content-addressed template when keys rotate, but if an older suspended actor
  falls back to a volume-only resume (requiring re-bootstrap) *after* its
  original template's signing key has been retired by `ate-api-server`,
  re-bootstrap fails with HTTP `401`; delete and recreate the agent to use a
  refreshed template.

## TODO (out of this folder for now)

- **A hand-written worker-namespace ALLOW rule of our own.** Not shipped —
  see "Bootstrap auth fallback (`bootstrap_auth: first_bootstrap_wins`)" above
  for why a hand-written *allow*
  would widen, not narrow, Substrate's own controller-generated policy. The
  default-deny baseline this folder does ship (`cluster/networkpolicy.yaml`)
  is a floor, not that allow rule; the real allow is Substrate's, and stays
  Substrate's.
- **A Helm chart.** `broker.yaml` and the manifests under `cluster/` stay
  plain manifests.

## Files

- `broker.yaml` — Namespace (labeled `ate.dev/api-access: "true"`),
  ServiceAccount, RBAC (TokenRequest-on-self, namespace-scoped `secrets` for
  per-actor state persistence, `ClusterTrustBundle` `get`/`list`),
  ConfigMap (substrate runtime profile), and Deployment (with projected
  `ClusterTrustBundle` + `PodCertificate` TLS volume). The router NetworkPolicy
  lives in `cluster/networkpolicy.yaml` — see that file and `cluster/README.md`.
- `settings.example.yaml` — the same runtime/profile shape as `broker.yaml`'s
  ConfigMap, standalone, for reference or for a non-Kubernetes broker.
- `cluster/` — cluster-level prerequisites, including both NetworkPolicy
  objects; see `cluster/README.md`.
- `OPERATIONS.md` — day-2 operations: template warm-up, broker restart
  semantics, and stuck-actor recovery.
- This README — install sequence and the broker runbook.
