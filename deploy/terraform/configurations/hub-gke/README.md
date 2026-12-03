# configurations/hub-gke: one Scion hub on GKE

This configuration deploys one Scion hub into the existing shared GKE Autopilot
cluster, using the in-repo Helm chart (`deploy/helm/scion-hub`). A global
external HTTPS load balancer with IAP, owned by Terraform, sits in front of it.
It is a sibling of `configurations/hub` (the Cloud Run hub). The two share the
shared infra, the per-hub naming rules and the state layout.

```
Internet -> global external ALB (managed cert, IAP on the backend service,
            timeout_sec 86400) -> zonal standalone NEGs -> hub pod (chart) in GKE
```

The load balancer is Terraform resources, not a GKE Ingress or Gateway, so the
24-hour backend timeout (the maximum WebSocket lifetime) and IAP stay under
Terraform's control.

## What it creates

| Module | Creates |
|---|---|
| `shared-lookup` | nothing; it reads the shared infra by naming convention |
| `hub-identity` | the hub, transport and agent GSAs and their IAM, plus (opt-in `hub_workload_identity_ksa`) `roles/iam.workloadIdentityUser` on the hub GSA for `<hub>-system/scion-hub` only |
| `cloudsql-database` | the hub's database, user and password |
| `agent-runtime-k8s` | the agent namespace `<hub>`, the agent KSA's Workload Identity binding, and the NFS PV/PVC. With `create_hub_rbac = false`, the chart owns the hub's RBAC instead |
| `hub-lb` | global IP (`prevent_destroy`), managed cert, HTTPS proxy and forwarding rule, HTTP->HTTPS redirect, health check (`/readyz` on 8080), backend service (IAP, Google-managed OAuth client), and IAP accessor grants (the health-check firewall rule is owned by `shared-infra` by default; optional per-hub fallback via `create_health_check_firewall = true`) |
| `hub-gke` | namespace `<hub>-system`, the NEG Service, the session secret, the artifacts bucket and the `helm_release` (which mounts this hub's NFS export in the hub pod; see "Workspace storage") |
| `hub-test-runner` | only with `test_runner.enabled` (off by default): service accounts `<hub>-uat` and `<hub>-issuer`, token-creator grants for the impersonators, IAP access for `<hub>-uat` on this hub's backend service, and optional alert objects. See "Test hubs (optional)" |

**Front-door contract.** `hub-gke` takes exactly two values from the front
door: `public_url` and `iap_audience`. It references no other `hub-lb`
attribute, so a different front (for example a future Cloud Run IAP front)
that produces those two values can replace `hub-lb`.

**No DNS resources.** DNS is external. See "DNS" below.

## Prerequisites

- `configurations/shared-infra` is applied, and its `name_prefix` is this
  configuration's `shared_prefix`.
- The hub-gke image is built and pushed to the shared Artifact Registry repo as
  `<repo>/scion-hub-gke` (see `image-build/cloudbuild-hub-gke.yaml`).
- `hub_image_digest` is set in your tfvars to **that build's** digest
  (`sha256:<64 hex>`). It is required and has no default: a digest exists only
  in the registry it was pushed to, so another build's digest will not pull.
  Read it from the build output or the Artifact Registry console.
- The shared cluster's control plane runs GKE **1.36.2-gke.3104000 or later**.
  The NEG Service uses the annotation's `zones` field (see "NEG zones"), and
  plan fails with a clear message on an older cluster.
- The operator has the roles listed in `../../README.md` ("Prerequisites").
  Kubernetes and Helm both authenticate as the operator's own Google identity
  against the cluster, so `roles/container.admin` covers them.

## Apply sequence

```bash
HUB=tfha-gke-h3
PREFIX=tfha
cd deploy/terraform/configurations/hub-gke
cp terraform.tfvars.example $HUB.tfvars    # then fill it in; tfvars are gitignored

terraform init \
  -backend-config="bucket=<project>-$PREFIX-tfstate" \
  -backend-config="prefix=$PREFIX/hubs/$HUB"

terraform plan  -var-file=$HUB.tfvars -out=/tmp/$HUB.tfplan
terraform apply /tmp/$HUB.tfplan
```

`state_prefix` in the tfvars must equal the `-backend-config` prefix, and
`hub_name` must start with `<shared_prefix>-`. Validation refuses anything else,
so one hub's variables can never be applied onto another hub's state. Cloud Run
hubs and GKE hubs share the `<prefix>/hubs/` namespace.

Everything happens in **one apply**, in this order. Terraform derives the order
from references; nothing here sleeps or shells out.

1. `hub-gke` creates the NEG Service (`kubernetes_service_v1 "<hub>-neg"`,
   annotated `cloud.google.com/neg: {"exposed_ports":{"8080":{"name":"<hub>-hub-neg"}}}`
   and selecting the chart's pods by `app.kubernetes.io/name` and
   `app.kubernetes.io/instance`). The annotation also carries
   `"zones": [<neg_zones>]`, so the GKE NEG controller creates one standalone
   NEG in every listed zone, with or without nodes there.
2. `hub-lb` reads each zonal NEG (`data "google_compute_network_endpoint_group"`,
   one per zone in `neg_zones`).
3. `hub-lb` creates the backend service and URL map, which produce `iap_audience`.
4. `hub-gke` installs the `helm_release`, with `auth.proxy.iap.audience` set to
   that `iap_audience`.

## First install: the IAP OAuth client ID

The chart needs `auth.transport.oidcAudience`, which is the IAP OAuth client ID
that agents present as their token audience. It refuses to render without it,
and the hub's HA preflight accepts no other transport mode on this shape
(postgres + gcs + IAP proxy). So `iap_oauth_client_id` controls whether the hub
itself is installed:

| `iap_oauth_client_id` | Result |
|---|---|
| unset (null) | Everything **except** the hub: namespace, NEG Service and NEGs, the load balancer with IAP, IAM, database and bucket. `helm_release` is skipped, the output `hub_installed = false`, and the `transport_audience_configured` check warns on every plan. |
| set | The hub is installed too, and `hub_installed = true`. |

**Two-step first install (the general case).**

1. Apply with `iap_oauth_client_id` unset. The backend service is created with
   IAP on, which uses the project's Google-managed OAuth client.
2. Discover the client ID, read-only. In the console, open Security ->
   Identity-Aware Proxy, find the `<hub>-hub-backend` backend service, and read
   its OAuth client. Google Auth Platform -> Clients also lists it. (The
   `gcloud alpha iap oauth-clients list` convenience command described in
   `../../README.md`, "IAP OAuth client", may also work, but it announces its
   own shutdown, so don't rely on it.)
3. Set `iap_oauth_client_id = "<id>.apps.googleusercontent.com"` in the tfvars
   and apply again. That apply installs the hub.

**A single-apply install may be possible.** The Google-managed client is per
project. If the project already runs IAP-protected hubs, the operator may
already know the client ID, for example from an existing hub's tfvars. Setting
it on the first apply should then install the hub in one go. This is possible
but not guaranteed: confirm the ID shown on this hub's backend service after
the apply matches what you set. The operator verifies this path on the first
live install.

**Do not unset it later.** With the release gated on this variable, going back
to null plans a **destroy** of the hub's `helm_release`.

## DNS

Terraform creates no DNS records. After the apply:

```bash
terraform output dns_record    # { name = "<hostname>", type = "A", value = "<lb_ip>" }
```

Create that A record in your DNS provider. The managed certificate stays
`PROVISIONING` until the record resolves to `lb_ip`, and until then HTTPS fails
with a certificate error. That is expected, and no apply waits for it. Check
progress with:

```bash
gcloud compute ssl-certificates list --filter="name~^<hub>-hub-"
```

The IP has `prevent_destroy` because it is the one value copied into DNS by
hand. See "Destroy".

## NEG zones

**The documented default is nodes-only zones.** Google's GKE docs say: "By
default, the GKE NEG controller creates a standalone NEG only in the zones
where the cluster has nodes." The cluster's `node_locations` lists every zone
nodes *may* run in, and a small Autopilot cluster often has no nodes in some of
them. Without the `zones` field below, `hub-lb`'s read of the NEG in such a
zone fails with a not-found error on every apply, and re-running does not help.

So `hub-gke` adds the optional `zones` field to the NEG annotation:

```
cloud.google.com/neg: {"exposed_ports":{"8080":{"name":"<hub>-hub-neg"}},"zones":["us-central1-a","us-central1-b","us-central1-c"]}
```

With an explicit list, the controller pre-provisions a NEG (empty until pods
land there) in each listed zone, plus any other zone that has nodes. `hub-lb`
reads exactly the listed zones, so every zone it reads has a NEG.

Source: <https://docs.cloud.google.com/kubernetes-engine/docs/how-to/standalone-neg>,
"Pre-provisioning empty NEGs". Points from that page that matter here:

- It needs GKE **1.36.2-gke.3104000 or later**. The `data
  "google_container_cluster" "agents"` postcondition parses the cluster's
  `master_version` as numbers (major, minor, patch, GKE build) and fails the
  plan on anything older or unparseable.
- The page marks pre-provisioning as **Preview**.
- Every listed zone must be in the cluster's region. The list comes from the
  cluster's own `node_locations`, so it always is.
- A malformed `zones` value is not an error: the controller falls back to
  nodes-only zones and raises a Warning event on the Service. If an apply fails
  at a NEG read, run `kubectl -n <hub>-system describe service <hub>-neg`
  and check its events.
- Empty NEGs count against the project's NEG quota.

**There is no zone override.** The zone list is always the cluster's
`node_locations`, used in both the annotation and `hub-lb`'s reads. The
`neg_zones` output shows it. An override is left out on purpose. The
annotation's `zones` field only adds zones: the controller still creates a NEG
in every zone that has nodes, but `hub-lb` attaches only the listed zones. With
a subset, a hub pod scheduled in an unlisted zone would sit in a NEG the load
balancer never sends traffic to. Requests routed to it would get 503s, while
helm still reports the release as healthy. Listing every zone the nodes may
run in rules that out.

### NEG race (known failure mode)

The NEG data reads in step 2 depend on the GKE NEG controller having created the
NEGs. `hub-gke`'s `neg_name` output is unknown until the NEG Service exists, so
on a fresh hub the reads move to apply time, after the Service is created. A
plan shows them as `will be read during apply`. They are not retried, and this
configuration deliberately adds **no** sleeps, `local-exec` or `time_sleep` to
cover them.

If the controller is slower than the read, the apply fails at
`module.hub_lb.data.google_compute_network_endpoint_group.this["<zone>"]`
with a not-found error for `<hub>-hub-neg`. The NEG Service and everything
before it already exist. **Recovery:** run the same plan/apply again. Once the
NEGs exist, later plans read them at plan time.

This has not been measured on a live cluster yet; the operator will measure
it on the first live install. If the race proves real, a later phase may
switch to a two-phase apply (NEG Service first, then everything else).

## Hub pod identity and boot

- The chart creates the KSA `scion-hub` in `<hub>-system`, annotated with the
  hub GSA. `hub-identity` grants that one KSA `roles/iam.workloadIdentityUser`
  on the hub GSA. The hub reaches Secret Manager (`gcpsm`), Cloud SQL (through
  the proxy sidecar) and GCS as the hub GSA.
- The proxy connects over the instance's private IP. If its log says
  "instance does not have IP of type PUBLIC", `cloudsql.privateIp` isn't true.
- The release depends on those grants existing (`boot_prerequisites`), but IAM
  takes time to propagate. If the first pod starts before it has, expect
  restarts until it settles. There is no sleep for it.
- The chart renders its own Role/RoleBinding in the agent namespace `<hub>` for
  its KSA, so `agent-runtime-k8s` runs with `create_hub_rbac = false`.

## Workspace storage

- `hub-gke` sets the chart's `workspaceStorage.nfs` value. From that one value
  the chart renders settings.yaml `server.project_storage` (backend `nfs`)
  and mounts the export in the hub pod at `<mount_root>/<hub_name>`
  (`/mnt/scion-nfs/<hub>` by default), so the settings and the mount cannot
  drift apart.
- The share is the one `agent-runtime-k8s` builds: the Filestore server from
  `shared-lookup`, the export `<share_path>/<hub>`, and the claim `<hub>-nfs`
  in the agent namespace `<hub>`. The share ID is the hub name. The plan fails
  if the server is empty or the export is not an absolute path (`hub-gke`'s
  `nfs` variable validations; an empty server means the shared Filestore
  instance reported no IP, so check `shared_prefix`), or if the share ID,
  export and claim disagree with what `agent-runtime-k8s` derives
  (preconditions on the `nfs_workspace` output).
- With backend `nfs`, the hub's `/readyz` returns 503 until
  `<mount_root>/<hub>` exists in the hub container. The load balancer's health
  check and the chart's probes use `/readyz`, so a hub whose mount fails never
  becomes ready. If the pod stays unready, check the pod's events for a mount
  error and the `/readyz` response for its reason.
- `nfs_uid`/`nfs_gid` set both the owner of the export (the
  `agent-runtime-k8s` init Job chowns it) and the hub's
  `hub.securityContext.runAsUser`/`runAsGroup`, which the chart also renders as
  the share's uid/gid. They come from one place because the hub writes
  workspaces that agents later read. The hub-gke image assumes 1000:1000.
- The module also accepts an empty `nfs.pv_name`. Agent pods then mount the
  share inline (one NFS volume per directory, by server path, with no NFS
  mount options), and the agent runtime in the hub pod must create every
  directory first through its mount of the export: the export must be
  writable by `nfs_uid`/`nfs_gid` (writes not mapped to an anonymous user
  that cannot write). This configuration still passes the claim `<hub>-nfs`.
- If agent create times out and a `scion-shared-*` claim in `<hub>` shows
  `ProvisioningFailed`, the hub isn't getting `project_storage`: check
  `chart_values.workspaceStorage.nfs` and the rendered settings.yaml.

## Rotating the DB password

This works as in `configurations/hub` (see `../../README.md`, "Rotating a hub's
DB password"): set `db_password_rotation` to a new value in the tfvars and
keep it there permanently. The chart deliberately does not roll pods on a
password-only change, because its settings checksum excludes the credential.
So `hub-gke` puts the marker (never the password) in a pod annotation,
`scion.dev/db-password-rotation`, and the same apply rolls the pods.

## Health-check firewall

`configurations/shared-infra` owns a single health-check firewall rule
(`<shared_prefix>-allow-lb-hc`) for all GKE hubs on the shared cluster. It
allows `35.191.0.0/16` and `130.211.0.0/22` to the TCP ports listed in
`gke_hub_health_check_ports` (default `[8080]`) on the shared network, with
the cluster's pod range as the only destination (`destination_ranges`, from the
cluster's `ip_allocation_policy[0].cluster_ipv4_cidr_block`). NEG endpoints are
pod IPs, so the rule reaches the pods and no other VM or alias IP in the shared
VPC. Autopilot nodes carry no tags Terraform controls, so the rule is scoped by
port, source range and destination range rather than by target tag.

That scope is the whole pod range, not a single hub: it admits the Google
health-check and GFE ranges to the configured TCP port(s) on **every pod in the
cluster** (every hub's pods and every agent pod). This is accepted because
Autopilot offers no tighter scope without manual steps, and it is why one
shared-infra rule serves every hub instead of duplicating identical per-hub
rules.

If a hub uses a non-default `hub_port`, add that port to
`gke_hub_health_check_ports` in `configurations/shared-infra` and apply
`shared-infra` before deploying the hub.

### Migrating existing hubs from per-hub firewall rules

Older deployments created one `<hub>-hub-allow-lb-hc` rule in each hub's state.
Because `configurations/shared-infra` and `configurations/hub-gke` use separate
Terraform state files, a `moved` block cannot transfer a resource across them.
Migrate with zero downtime in this order:

1. **Apply `configurations/shared-infra` first.** This creates
   `<shared_prefix>-allow-lb-hc` alongside any existing `<hub>-hub-allow-lb-hc`
   rules with no name collision and no interruption to live traffic or health
   checks.
2. **Apply each existing `configurations/hub-gke` root** (keeping the default
   `create_health_check_firewall = false`). A plan-time lookup
   (`data.http.shared_health_check`) verifies that
   `<shared_prefix>-allow-lb-hc` exists, is enabled, and allows `hub_port`
   before planning any change — so running `hub-gke` (manually or via daily CD)
   before `shared-infra` fails closed at plan time instead of destroying the
   live per-hub rule. Once `shared-infra` is applied, the plan shows
   `module.hub_lb.google_compute_firewall.health_check[0]` will be destroyed
   (moved from `module.hub_lb.google_compute_firewall.health_check`); because
   `<shared_prefix>-allow-lb-hc` is already active, health checks are never
   blocked.

**If you must apply a hub before `shared-infra` can be applied:** temporarily
set `create_health_check_firewall = true` in that hub's `.tfvars` file. This
skips the shared-rule lookup, and a `moved` block inside `modules/hub-lb` moves
the existing state address to `google_compute_firewall.health_check[0]` in
place with no destroy-then-create. Remove `create_health_check_firewall = true`
once `shared-infra` has been applied and re-apply the hub to delete the
redundant per-hub rule.

If you ever need to stop managing a per-hub rule in `hub-gke` without deleting
it in GCP, run:

```bash
# Before the moved block has been applied:
terraform state rm module.hub_lb.google_compute_firewall.health_check

# If the hub was already applied with create_health_check_firewall = true:
terraform state rm 'module.hub_lb.google_compute_firewall.health_check[0]'
```

(After `shared-infra` is applied, letting `hub-gke` destroy the redundant
per-hub rule in step 2 is preferred so no orphaned rule remains in GCP.)

## Test hubs (optional)

Two independent settings, both off by default. With defaults, neither adds a
resource or changes the chart values.

**`test_identities_enabled`** sets the chart's `hub.hubClass` to `"test"` and
`hub.testIdentities.enabled` to `true`, which lets the hub issue test
identities. When false (the default), both values are left out of the chart
values and the chart's own defaults (`""` and `false`) apply. This is
unrelated to test login, which the chart does not offer.

**`test_runner`** creates test-runner identities through
`modules/hub-test-runner`, so an agent on another hub can run user-surface
tests against this hub using only its own assigned service account:

```hcl
test_runner = {
  enabled                     = true
  impersonators               = ["serviceAccount:<dedicated-runner>@<project>.iam.gserviceaccount.com"]
  alert_notification_channels = []   # optional
}
```

- `impersonators` must be non-empty when enabled, and every entry must be a
  `serviceAccount:` member with a lowercase email. `group:` and `user:` are
  rejected. This validation lives only in `modules/hub-test-runner`.
- The plan fails unless the project records `DATA_READ` audit logs for
  `iamcredentials.googleapis.com` (or `allServices`) without exempting an
  impersonator in either config. Apply
  `configurations/shared-infra` with `iamcredentials_data_access_logs = true`
  first.
- The module passes this hub's backend service name from `hub-lb` at the root.
  `modules/hub-gke` itself still takes only the front-door contract.
- Outputs `test_runner_uat_email`, `test_runner_uat_unique_id`,
  `test_runner_issuer_email` and `test_runner_issuer_unique_id` are null while
  disabled.

Read `../../modules/hub-test-runner/README.md` before enabling it: the
impersonating service account must be dedicated and assigned only to the
testing agent (the module does not enforce this), logs on this side
attribute calls only to that account, and the audit-log check runs only at
plan time.

## Outputs

| Output | Meaning |
|---|---|
| `public_url` | `https://<hostname>` |
| `iap_audience` | `/projects/<number>/global/backendServices/<id>` |
| `lb_ip`, `dns_record` | the IP and the record to create in DNS |
| `hub_installed` | false while `iap_oauth_client_id` is unset |
| `backend_service` | name, `timeout_sec`, health-check path and port |
| `hub_image` | `<repo>/scion-hub-gke@<digest>` |
| `chart_values` | every non-secret value handed to the chart |
| `neg_zones` | zones the NEGs are created in and read from (the cluster's `node_locations`) |
| `test_runner_uat_email`, `test_runner_uat_unique_id`, `test_runner_issuer_email`, `test_runner_issuer_unique_id` | the test-runner accounts; null unless `test_runner.enabled` |
| `relay_sa_email` | `<hub>-relay` GSA email; null unless `conduit_relay_mode = "external"` |

## Multi-replica HA and separate Conduit Relays (optional)

By default `hub_replica_count = 1` and `conduit_relay_mode = "in_process"`,
leaving single-replica plans and `chart_values` unchanged.

To run multi-replica HA with separate Conduit Relay pods (`scion server start --role relay`):

```hcl
hub_replica_count   = 2
conduit_relay_mode  = "external"
relay_replica_count = 2
enable_hub_pdb      = true
enable_relay_pdb    = true
```

What Terraform and the `scion-hub` chart wire in this mode:

- **Internal hop TLS (`<hub>-conduit-tls`):** whenever `hub_replica_count > 1`
  or `conduit_relay_mode = "external"`, `modules/hub-gke` generates a per-hub
  ECDSA CA (10-year validity, `early_renewal_hours = 2160` / 90 days) and leaf
  certificate (1-year validity, `early_renewal_hours = 720` / 30 days) with SAN
  `<hub>-scion-hub-relay.<hub>-system.svc` (`hashicorp/tls`) and mounts it into
  both Hub and Relay pods (`conduit.internalTls`). Run `terraform apply` at
  least once inside the 30-day leaf renewal window (daily CD covers this
  automatically); Hub and Relay pods hot-reload rotated leaf certificates from
  the mounted Secret without restarting. Because hop clients read `ca.crt` once
  at startup, roll both `Deployment/<hub>-scion-hub` and
  `Deployment/<hub>-scion-hub-relay` (`kubectl rollout restart`) after an apply
  that replaces the 10-year CA inside its 90-day renewal window.
- **Relay-peer authentication (`<hub>-conduit-peer`):** in `external` mode,
  `modules/hub-gke` generates a 48-octet secret (distinct from the 64-octet
  session secret) injected via `SCION_SERVER_HUB_CONDUIT_PEERSECRET`, sets
  `conduit.peerAuth = "hmac"` so `hub-lb` stays unchanged (`ingress: proxy`
  forwards WebSocket upgrades through the Hub to Relay pods), and renders the
  internal `ClusterIP` Service `<hub>-scion-hub-relay:9443` (selecting Hub pods)
  for `server.relay.hub_internal_url`.
- **Fresh-DB bootstrap:** when `server.hub.conduit.relay_mode` is `external`
  and the `experiments` row in `hub_settings` has no explicit `hub.conduit`
  override yet, the Hub seeds `hub.conduit = true` during operational settings
  initialization so both Hub and `--role relay` pods boot cleanly on a brand-new
  database without manual intervention. (On a fresh database, relay pods may
  restart once if they query `hub_settings` in the brief window before the Hub
  finishes seeding `hub.conduit = true`; Kubernetes restarts them and the
  release converges within `helm_timeout`.)
- **Least-privilege Relay GSA (`<hub>-relay`):** `modules/hub-identity` creates
  `<hub>-relay` with only `roles/cloudsql.client`,
  `roles/cloudsql.instanceUser` (pre-granted alongside `cloudsql.client` for
  parity with the Hub GSA), and `roles/logging.logWriter` (bound via Workload
  Identity to `<hub>-system/scion-relay` — no Secret Manager, GCS, or
  `serviceAccountTokenCreator` access). Relay pods receive an isolated
  `<hub>-scion-hub-relay-settings` Secret containing no Hub session or OAuth
  secrets, and are probed on `/healthz`. With the default
  `enable_relay_db_user = false` (kept default so existing hubs see zero plan
  diff), relay pods still share the `<hub>` PostgreSQL user's password; enable
  `enable_relay_db_user = true` below to isolate the PostgreSQL role too.
- **Optional dedicated Relay DB user (`enable_relay_db_user = true`):**
  requires `conduit_relay_mode = "external"`. `modules/cloudsql-database`
  creates the Cloud SQL user `<hub>-relay` before `helm_release.hub`, and the
  chart wires `relay.database.user = "<hub>-relay"` on relay pods plus
  `server.database.relay_role = "<hub>-relay"` in the Hub's `settings.yaml`. On
  startup (including a fresh first install and every future schema upgrade), Hub
  schema migration automatically runs idempotent PostgreSQL `GRANT`s in
  `current_schema()` giving `<hub>-relay` `CONNECT`/`USAGE` (when missing),
  `SELECT, INSERT, UPDATE, DELETE` on `relay_instances` and `conduit_sessions`,
  `SELECT, INSERT, UPDATE` on `conduit_principal_epochs`, and `SELECT` on
  `hub_settings` — no manual SQL bootstrap step is required. (Note: on shared
  Cloud SQL instances, all `BUILT_IN` users remain members of
  `cloudsqlsuperuser`; see `../../README.md`, "Shared-infra trust domain and
  sizing".)
- **Disabling `enable_relay_db_user` or rolling back `external -> in_process`:**
  `google_sql_user.relay` sets `deletion_policy = "ABANDON"`. Once the Hub has
  granted table/schema/database privileges to `<hub>-relay`, PostgreSQL refuses
  `DROP ROLE` while those grants exist (`cannot be dropped because some objects
  depend on it`). With `ABANDON`, applying `enable_relay_db_user = false` (which
  is also required when rolling `conduit_relay_mode` back from `"external"` to
  `"in_process"`) updates the Helm release so pods stop using `<hub>-relay`,
  removes `server.database.relay_role` from the Hub's `settings.yaml`, destroys
  the `<hub>-relay-db-password` and `<hub>-relay-db-dsn` Secret Manager secrets,
  and drops `google_sql_user.relay` from Terraform state without failing the
  apply. The password-bearing `LOGIN` role `<hub>-relay` (with its existing
  grants) remains in the Cloud SQL instance until you clean it up manually. To
  remove the abandoned role after the apply completes:
  1. Connect to the hub database (`<hub_name with - replaced by _>`, for example
     `tfha_gke_h3`) **as the `<hub>` PostgreSQL user** (the granting role; `DROP
     OWNED BY` cannot be used without role membership) and revoke its grants in
     the hub schema (`public` by default):
     ```sql
     REVOKE ALL PRIVILEGES ON ALL TABLES IN SCHEMA public FROM "<hub>-relay";
     REVOKE USAGE ON SCHEMA public FROM "<hub>-relay";
     REVOKE CONNECT ON DATABASE "<hub_db>" FROM "<hub>-relay";
     ```
  2. Drop the abandoned role via SQL (`DROP ROLE "<hub>-relay";` from an admin
     session permitted to drop it) or via the Cloud SQL Admin API:
     ```bash
     gcloud sql users delete <hub>-relay --instance=<shared_prefix>-pg --project=<project>
     ```

## Destroy

The global address has `prevent_destroy`, so `terraform destroy` of this
configuration fails on purpose. To retire a hub, first remove the
`prevent_destroy` line from `modules/hub-lb/main.tf` in a deliberate change,
then destroy. Expect the hub's DNS record to stop resolving. The agent
namespace's NFS data follows the same rules as a Cloud Run hub (see
`../../README.md`, "Destroy runbook"). If `enable_relay_db_user = true` was ever
applied, `google_sql_user.relay` is abandoned on destroy (`deletion_policy =
"ABANDON"`); once the hub database `<hub_db>` is gone, delete the leftover
`<hub>-relay` Cloud SQL user (`DROP ROLE "<hub>-relay";` or `gcloud sql users
delete <hub>-relay --instance=<shared_prefix>-pg --project=<project>`).

## Tests

```bash
terraform init -backend=false
terraform validate
terraform test
```

The tests run with mock providers and need no credentials. They prove the root
composes and plans, the front-door contract, the LB's timeout and health check,
the digest pin, `auth=password`, `create_hub_rbac = false`, both
first-install states, the NEG zones (from `node_locations`) and the GKE version check, that the
per-hub health-check firewall is off by default and opts in cleanly, that the
test-hub settings add nothing by default, the `test_runner` module wiring and
pass-through outputs, and the `hub.testIdentities.enabled` chart value (the
`test_runner.impersonators` validations are tested in the module). They
cannot prove the APIs accept the resources, the NEG timing, or that the hub
boots. Those are live checks.
