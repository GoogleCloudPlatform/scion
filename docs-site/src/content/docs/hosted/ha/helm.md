---
title: Deploy via Helm (GKE)
description: Install the Scion Hub on Google Kubernetes Engine with the scion-hub Helm chart in deploy/helm/scion-hub.
---

The `scion-hub` Helm chart in
[`deploy/helm/scion-hub`](https://github.com/GoogleCloudPlatform/scion/tree/main/deploy/helm/scion-hub)
deploys the Scion Hub to Google Kubernetes Engine (GKE). Each hub pod runs the
Hub API, the web UI, and an in-process Runtime Broker that creates agent pods in
the cluster.

:::caution[Not yet validated on a live cluster]
The chart's static checks pass (`helm lint`, `helm template` with
`kubeconform -strict`, and the render-time assertions described below). The live
checks in
[`deploy/helm/scion-hub/VALIDATION.md`](https://github.com/GoogleCloudPlatform/scion/blob/main/deploy/helm/scion-hub/VALIDATION.md)
have not been run yet. If you install the chart against real infrastructure, run
those checks and record the results.
:::

## What the chart renders, and what it does not

The chart renders:

- A `Deployment` running the hub container (and, when Cloud SQL is enabled, the
  Cloud SQL Auth Proxy as a sidecar).
- A `ClusterIP` `Service` on port 80 (`service.port`) targeting the hub's web port.
- A `ServiceAccount`, optionally annotated for Workload Identity.
- A namespaced `Role` and `RoleBinding` for managing agent pods, or a
  `ClusterRole` and `ClusterRoleBinding` when `runtime.listAllNamespaces` is `true`.
- A `Secret` holding the hub's `settings.yaml`, mounted read-only (unless
  `config.existingSecret` is set), and a `ConfigMap` with the hub's environment.
- A `Secret` holding the session secret, only when you set `auth.sessionSecret`.

The hub container's environment includes `POD_NAME`, set from the pod's own name.
The hub prefixes its per-replica instance ID with it, so metric and trace legends
read as `<pod name>-<UUID>` (see the [Hub monitoring dashboard](/scion/hosted/single-node/hub-monitoring-dashboard/)),
and it is the default conduit relay instance ID. If `hub.extraEnv` already sets
`POD_NAME`, the chart keeps your entry instead; that value must be unique per pod.

The hub pod runs the Hub and the Runtime Broker in one process. The chart sets the
pod's `terminationGracePeriodSeconds` to 45 (`hub.terminationGracePeriodSeconds`)
instead of the Kubernetes default of 30, adds a `lifecycle.preStop` delay of 5
seconds (`hub.preStopSleepSeconds`, set to `0` to disable) so Kubernetes endpoint
removal propagates before `SIGTERM` flips HTTP handlers to `503`, and renders
`server.hub.conduit.shutdown_grace` from the remaining post-`preStop` window with a
10-second margin (`30s` at the defaults `45` and `5`, clamped to `1s` when the
remaining window is 10 or less) so the whole-process shutdown budget fits inside the
pod grace period (respecting an explicit override in `config.extra` or
`SCION_SERVER_HUB_CONDUIT_SHUTDOWNGRACE` in `hub.extraEnv`). On shutdown the broker
spends up to 10 seconds ending the agent launches in progress, and the extra time lets
the rest of the shutdown finish before the pod is killed. See
[Broker restarts during a launch](/scion/reference/server-config/#asynchronous-agent-create).

The chart does **not** create an Ingress, Gateway, load balancer, IAP
configuration, Cloud SQL instance, GCS bucket, Secret Manager permissions, or
any IAM binding. Provision those separately, for example with
[Terraform](/scion/hosted/ha/terraform/) or the manual steps in
[Deploy on GCP](/scion/hosted/ha/setup-gcp/). The Terraform `hub-gke`
configuration installs this chart for you behind a global load balancer with
IAP; see [Running a hub on GKE instead of Cloud Run](/scion/hosted/ha/terraform/#running-a-hub-on-gke-instead-of-cloud-run).

The chart defaults to `replicaCount: 1`. With more than one replica, the web
terminal, exec, log tailing, and port forwarding fail for roughly (N-1)/N of
requests unless the `hub.conduit` experiment is on and cross-node relay TLS is
configured (see [Relay TLS between hub nodes](#relay-tls-between-hub-nodes)):
the agent control channel, presence, and port tunnels are held in the memory of
the pod that owns them, and load-balancer session affinity does not fix that.

---

## 1. Prerequisites

1. A GKE cluster (Standard or Autopilot) with `linux/amd64` nodes available.
2. `kubectl`, and `helm` v3, with access to the cluster.
3. A clone of the Scion repository. The chart is installed from the local
   `deploy/helm/scion-hub` directory; no Helm chart repository is published.
4. A hub image built from the `hub-gke` target (next section), in a registry the
   cluster can pull from.
5. For an HA hosted deployment: a Cloud SQL for PostgreSQL instance, a GCS
   bucket, and a Google service account bound to the chart's Kubernetes
   ServiceAccount through Workload Identity.

---

## 2. Build the hub image

The chart always sets `runAsNonRoot: true`, and no value overrides it. By
default, `hub.securityContext.runAsUser` is `null` (omitted from pod and
container security contexts, with `hub.securityContext.runAsGroup: 1000`
applied at the container level) so Kubernetes enforces `runAsNonRoot: true`
against the image's own `USER` metadata — admitting the `hub-gke` image
(`USER 1000:1000`) as uid 1000 while rejecting root images at admission.
Setting `0` for either `runAsUser` or `runAsGroup` is refused; setting an
explicit non-zero `runAsUser` emits both fields at pod and container level and
overrides the image `USER` (for example to match a custom NFS export owner).
The chart needs the non-root `hub-gke` stage of the repository's root
`Dockerfile`, which also embeds the web UI.

:::danger[Do not use the published scion-hub-dev image]
The published `scion-hub-dev` image (built from `image-build/hub/Dockerfile`,
formerly named `scion-hub`) runs as root and is built without the web UI. Under
this chart it fails pod admission because of `runAsNonRoot`.
:::

`image-build/cloudbuild-hub-gke.yaml` builds the `hub-gke` stage for
`linux/amd64` only and pushes a single tag, the git short SHA, as
`<registry>/scion-hub-gke:<short-sha>`. No moving tag such as `latest` is pushed.
From the repository root:

```bash
gcloud builds submit \
  --config=image-build/cloudbuild-hub-gke.yaml \
  --ignore-file=image-build/gcloudignore-omni \
  --substitutions=_REGISTRY=<registry>,_SHORT_SHA=$(git rev-parse --short HEAD),_COMMIT_SHA=$(git rev-parse HEAD) \
  .
```

For a release build on an exact git tag, also append `,_VERSION=<tag>` (a
`vX.Y.Z[-preview.N|-rc.N]` form; and optionally
`,_BUILD_TIME=<YYYY-MM-DDTHH:MM:SSZ>`). Off-tag, `_VERSION` defaults to `''` so
the hub reports version `dev` and `image_tag: version` resolves to `latest`.

`--ignore-file=image-build/gcloudignore-omni` is required. The reasons are in
[`image-build/README.md`](https://github.com/GoogleCloudPlatform/scion/blob/main/image-build/README.md#gke-hub-image-cloudbuild-hub-gkeyaml).

Pin the image by digest with `image.digest`. `image.tag` is accepted, but a tag
can be repointed and a digest cannot. The two are mutually exclusive. If neither
is set, the tag defaults to the chart's `appVersion` (`0.1.0`), which is a
placeholder that no build pushes. Because the image is amd64 only, set
`hub.nodeSelector` to `{kubernetes.io/arch: amd64}` on clusters that also have
arm64 nodes.

---

## 3. Required values

The chart has no defaults for these values. Leaving one out, or setting it
wrongly, makes `helm template`/`helm install` fail with a message that names the
value.

| Value | Requirement |
| :--- | :--- |
| `hub.hubId` | The hub's stable identity. Blob-storage prefixes and secret scopes are keyed by it, so keep it the same on every upgrade. The chart never generates one. |
| `hub.baseUrl` | The external URL of the hub, for example `https://hub.example.com`. It must start with `https://`: the session cookie's `Secure` attribute is derived from that prefix. |
| `auth.existingSecret` or `auth.sessionSecret` | Exactly one. The session secret is both the cookie encryption key and the hub's JWT signing key, so every replica must see the same value. `auth.existingSecret` names a Secret you manage; the key defaults to `SCION_SERVER_SESSION_SECRET` and can be changed with `auth.existingSecretKey`. |
| `image.repository` | Your `scion-hub-gke` repository (see above). |
| `agents.imageRegistry` | The registry prefix agent images are pulled from, for example `us-docker.pkg.dev/my-project/scion`. The in-process Runtime Broker does not start without one. Operator CI/CD builds and pushes harness-config images (`{registry}/{image}:{tag}`) here; in-app end-user image builds are disabled on HA hubs. The chart also accepts `profiles.default.image_registry` set through `config.extra` (the chart fixes `active_profile` to `default`, and `config.extra` cannot override it), or `SCION_IMAGE_REGISTRY` set through `hub.extraEnv`. `SCION_IMAGE_REGISTRY` is the in-process Runtime Broker's node environment: it overrides every saved or file value, including one saved in the admin settings page. See [the image registry order](/scion/reference/settings-precedence/#image-registry-order). Under `config.existingSecret` this value is not checked, and your settings file must set it. |
| `auth.proxy.iap.audience` | Required while `auth.mode` is `proxy`, which is the default. See [Authentication](#4-authentication). |

Create the session secret before installing:

```bash
kubectl create namespace scion-system
kubectl create secret generic scion-hub-session \
  --namespace scion-system \
  --from-literal=SCION_SERVER_SESSION_SECRET="$(openssl rand -base64 48)"
```

### Example: single pod on SQLite

This is the smallest set of values that renders. It keeps the default
`database.driver: sqlite` and `storage.provider: local`, so the hub database and
blobs are stored in an `emptyDir` in the pod and **are lost whenever the pod is
replaced**. Use it to try the chart out, not to run a deployment.

With the default `auth.mode: proxy` and a placeholder audience, the hub refuses
every request until IAP is in front of it. To try the chart out without IAP, use
`auth.mode: oauth` with a web OAuth client instead (see
[Authentication](#4-authentication)), and remove `auth.proxy`.

```yaml
# values-minimal.yaml. Replace every <...> placeholder.
image:
  repository: us-docker.pkg.dev/<project>/<repo>/scion-hub-gke
  digest: sha256:<digest-from-your-build>

hub:
  hubId: my-hub
  baseUrl: https://hub.example.com
  nodeSelector:
    kubernetes.io/arch: amd64

agents:
  imageRegistry: us-docker.pkg.dev/<project>/<repo>

auth:
  existingSecret: scion-hub-session
  proxy:
    iap:
      # Placeholder audience for a first install; see "IAP audience" below.
      audience: /projects/000000000000/global/backendServices/0
```

---

## 4. Authentication

`auth.mode` selects how users sign in:

- `proxy` (default): Google IAP in front of the hub authenticates the user, and
  the hub verifies the signed IAP header. `auth.proxy.provider` accepts only
  `iap`.
- `oauth`: the hub runs its own OAuth or OIDC web login. Configure at least one
  complete web client under `auth.oauth.web.google` or `auth.oauth.web.github`
  (`clientId` and `clientSecret`), or enable an external OIDC provider under
  `auth.oidcLogin` (or both). `auth.proxy.iap.audience` must not be set in this
  mode.

See [Proxy Auth (Google IAP)](/scion/hosted/ha/auth-proxy-iap/) for the IAP side
of the setup, or [Authentication](/scion/hosted/single-node/auth/) for OAuth and
external OIDC login setup.

### External OIDC login (`auth.oidcLogin`)

When `auth.mode` is `oauth`, `auth.oidcLogin` configures an external OpenID
Connect identity provider (such as Microsoft Entra ID, Okta, or Keycloak) as a
browser login provider, rendered as `server.oidc_login` in `settings.yaml`. It
satisfies `auth.mode: oauth` on its own without requiring Google or GitHub
credentials under `auth.oauth.web`.

```yaml
auth:
  mode: oauth
  existingSecret: scion-hub-session
  oidcLogin:
    enabled: true
    displayName: Microsoft
    issuerUrl: https://login.microsoftonline.com/<tenant-id>/v2.0
    clientId: <application-client-id>
    clientSecret: <client-secret> # optional; omit for public OIDC clients
    scopes:
      - openid
      - email
      - profile
```

| Value | Requirement |
| :--- | :--- |
| `auth.oidcLogin.enabled` | Set `true` to render `server.oidc_login`. Setting any `auth.oidcLogin.*` field while `enabled` is `false` or while `auth.mode` is `proxy` is refused. |
| `auth.oidcLogin.issuerUrl` | Required when `enabled` is `true`. Must use `https://` (or `http://localhost` / `http://127.0.0.1` for local dev) with no query string or fragment. |
| `auth.oidcLogin.clientId` | Required when `enabled` is `true`. |
| `auth.oidcLogin.clientSecret` | Optional (omit for public OIDC clients). Rendered only into the settings Secret and redacted from `checksum/settings`. |
| `auth.oidcLogin.displayName` | Optional button label (defaults to `SSO` in the hub when omitted). |
| `auth.oidcLogin.scopes` | Optional list of non-empty scopes (defaults to `openid email profile` in the hub when omitted). |

### IAP audience

`auth.proxy.iap.audience` is the IAP resource path. It is not an OAuth client ID.
The chart accepts the same two forms the hub accepts:

| Front end | Audience |
| :--- | :--- |
| GKE load balancer | `/projects/<project-number>/global/backendServices/<backend-service-id>` |
| Cloud Run | `/projects/<project-number>/locations/<region>/services/<service-name>` |

On GKE, the backend-service ID exists only after your Ingress or Gateway has
reconciled. For the first install, use a placeholder with an all-zero
backend-service ID or project number, such as
`/projects/000000000000/global/backendServices/0`. The hub starts, and on an HA
shape (below) it logs at startup:

```
WARNING: IAP audience "<value>" looks like a bootstrap placeholder. IAP token validation will FAIL on real requests until a valid backend-service audience is configured. ...
```

Every request is refused until the real ID is set. Once the load balancer
exists, set the real audience and run `helm upgrade`. The change alters the
`checksum/settings` pod annotation, so the pods restart with the new value.

### Transport authentication

`auth.transport` controls how agents get through IAP to reach the hub. It is
rendered as `server.auth.transport` in `settings.yaml`.

| Value | Meaning |
| :--- | :--- |
| `auth.transport.mode` | `""` (not rendered), `none`, `iap`, or `cloudrun_invoker`. |
| `auth.transport.oidcAudience` | The audience of the OIDC tokens the hub mints for agents. For `iap` this is the IAP OAuth **client ID**, a different value from `auth.proxy.iap.audience`. Required when the mode is `iap`. |
| `auth.transport.platformAuthSa` | The email of the service account the hub impersonates to mint those tokens. Required when the mode is `iap` or `cloudrun_invoker`. |

Setting `oidcAudience` or `platformAuthSa` while the mode is `""` or `none` is
refused, because the values would have no effect.

---

## 5. HA hosted values

The hub treats a deployment as HA when `database.driver` is `postgres`, or when
`storage.provider` is `gcs` or `s3` and `auth.mode` is `proxy`. On an HA deployment the
hub runs its hosted HA preflight before serving anything. The chart checks the
same conditions at render time, so a configuration the preflight would refuse
also fails `helm template`. Under `auth.mode: proxy`, an HA deployment needs
`auth.transport.mode: iap` together with `oidcAudience` and `platformAuthSa`.

### Database: PostgreSQL (Cloud SQL or external Secret)

When `database.driver` is `postgres`, choose **one** of two ways to supply the
connection:

1. **Cloud SQL Auth Proxy (`cloudsql.enabled: true`):** requires
   `cloudsql.instanceConnectionName` (`project:region:instance`). The hub
   connects to the proxy on `127.0.0.1`, and the chart builds the connection URL
   from the values below:
   - `database.auth` is required, and there is no default:
     - `iam`: the proxy authenticates as the pod's Google service account, and the
       URL contains no password. `database.user` defaults to
       `serviceAccount.gcpServiceAccount` with the `.gserviceaccount.com` suffix
       removed. That is the form in which Cloud SQL registers IAM users.
     - `password`: requires `database.user` and `database.password`. The password is
       written only into the settings Secret.
   - `database.name` is required.
   - The proxy runs as a native sidecar (`cloudsql.nativeSidecar: true`), which
     needs Kubernetes 1.29 or later. On older clusters, set it to `false`. The proxy
     then starts unordered alongside the hub, so the hub can crash-loop for the
     first minute of each rollout until the proxy is ready. This recovers on its own.
   - `cloudsql.privateIp: true` connects over the instance's private IP.
2. **External or in-cluster PostgreSQL (`cloudsql.enabled: false` + `database.existingSecret`):**
   set `database.existingSecret` to a Kubernetes `Secret` you manage holding the
   full PostgreSQL DSN (for example
   `postgres://user:pass@postgres.db.svc:5432/scion?sslmode=require`), injected
   into the hub container as `SCION_SERVER_DATABASE_URL` via `secretKeyRef` so
   the DSN never passes through Helm values or release storage. Optional
   `database.existingSecretKey` overrides the Secret key (default
   `SCION_SERVER_DATABASE_URL`; refused when `database.existingSecret` is empty).
   `database.existingSecret` is mutually exclusive with `cloudsql.enabled: true`
   and with the Cloud SQL DSN fields (`database.auth`, `database.name`,
   `database.user`, `database.password`). Separate Relay pods inherit
   `database.existingSecret` automatically when `relay.database.existingSecret`
   is unset, or can name their own Secret via `relay.database.existingSecret` /
   `relay.database.existingSecretKey`.

In either mode, `storage.provider: gcs` or `s3` with a `storage.bucket` is
required under Postgres.

The chart grants no IAM. The Google service account named in
`serviceAccount.gcpServiceAccount` needs the Cloud SQL, GCS, and (with `gcpsm`)
Secret Manager roles your deployment uses. Granting them is the operator's job.

### Object storage (GCS or S3-compatible)

`storage.provider` selects the Hub's blob store: `local` (default, single-pod
only), `gcs`, or `s3`. When `storage.provider` is `gcs` or `s3`, `storage.bucket`
is required.

For S3-compatible object storage (AWS S3, MinIO, Cloudflare R2), the chart also
exposes:

- `storage.region`: rendered as `server.storage.region` (for example `us-west-2`
  or `auto`).
- `storage.endpoint`: custom endpoint URL rendered as `server.storage.endpoint`.
- `storage.forcePathStyle`: when `true`, renders `server.storage.force_path_style: true`.
- `storage.s3.existingSecret`: optional Kubernetes `Secret` name whose keys
  (`storage.s3.accessKeyIdKey`, default `AWS_ACCESS_KEY_ID`, and
  `storage.s3.secretAccessKeyKey`, default `AWS_SECRET_ACCESS_KEY`) are injected
  into the Hub container as environment variables — static S3 keys are never
  rendered into `settings.yaml`. Leave empty when authenticating with IRSA or
  workload identity.

See [S3-Compatible Object Storage](/scion/hosted/ha/object-storage-s3/) for
complete AWS S3, MinIO, and Cloudflare R2 Helm examples.

### Secrets backend

`secrets.backend` sets where the hub stores user and agent secrets:

- `local` (default): in the hub database.
- `gcpsm`: in Google Cloud Secret Manager. Requires `secrets.gcpsm.projectId`.
  `secrets.gcpsm.replicationLocations` optionally switches to user-managed
  regional replication. The hub authenticates with Application Default
  Credentials, which on GKE is the Workload Identity service account.

### Admins

`hub.adminEmails` lists email addresses that are given the admin role when they
sign in.

### Trusted proxies

`hub.trustedProxies` lists the IP addresses or CIDR ranges your load balancer or
ingress connects to the Hub from, rendered as `server.trusted_proxies` in the
Hub settings Secret. When empty (the default), the key is omitted: the Hub
honours no forwarded client address for per-IP rate limits or audit records,
and its Runtime Broker transport check trusts only loopback. For a GKE global
external Application Load Balancer (`modules/hub-lb`), list Google's documented
health-check and ALB proxy ranges (`130.211.0.0/22` and `35.191.0.0/16`). See
[Runtime Broker transport and trusted proxies](/scion/reference/server-config/#runtime-broker-transport-and-trusted-proxies).

### Public ingress

`hub.publicIngress` configures the Hub's optional non-IAP public ingress origin
(rendered as `server.hub.public_ingress` in `settings.yaml`, active when the
`hub.public_ingress` experiment is enabled):

```yaml
hub:
  publicIngress:
    url: https://public.example.com
    disabledCategories: [] # optional narrowing: health, oidc, webhooks
```

Traffic arrives on the existing single `hub.webPort` listener (`:8080`) with
`Host` pinned by the front door (for example `modules/hub-lb`'s
`host_rewrite`); no second container or Service port is created. Pair this with
`hub.trustedProxies` so per-IP webhook rate limits key on real caller IPs. See
[Proxy Auth (Google IAP) — Public unauthenticated ingress](/scion/hosted/ha/auth-proxy-iap/#public-unauthenticated-ingress-webhooks-oidc-health-probes).

### Example: HA hosted values

```yaml
# values-ha.yaml. Replace every <...> placeholder.
image:
  repository: us-docker.pkg.dev/<project>/<repo>/scion-hub-gke
  digest: sha256:<digest-from-your-build>

hub:
  hubId: my-hub
  name: My Scion Hub
  baseUrl: https://hub.example.com
  adminEmails:
    - alice@example.com
  nodeSelector:
    kubernetes.io/arch: amd64

serviceAccount:
  gcpServiceAccount: scion-hub@<project>.iam.gserviceaccount.com

agents:
  imageRegistry: us-docker.pkg.dev/<project>/<repo>

database:
  driver: postgres
  auth: iam
  name: scion

cloudsql:
  enabled: true
  instanceConnectionName: <project>:<region>:<instance>

storage:
  provider: gcs
  bucket: <bucket-name>

secrets:
  backend: gcpsm
  gcpsm:
    projectId: <project>

auth:
  mode: proxy
  existingSecret: scion-hub-session
  proxy:
    provider: iap
    iap:
      audience: /projects/<project-number>/global/backendServices/<backend-service-id>
  transport:
    mode: iap
    oidcAudience: <iap-oauth-client-id>.apps.googleusercontent.com
    platformAuthSa: scion-hub@<project>.iam.gserviceaccount.com
```

To use password authentication instead, override the `database` block:

```yaml
# values-db-password.yaml. Layer over values-ha.yaml.
database:
  auth: password
  user: scion
  password: <database-password>
```

### Example: refused render

This example is **intentionally refused**. It is a standalone values file, not
an overlay: a copy of `values-ha.yaml` with `auth.transport` removed. Pass it on
its own (`-f values-ha-no-transport.yaml`, without `-f values-ha.yaml`); layered
over `values-ha.yaml`, the `transport` block from that file still applies and
the render succeeds. Only the `auth` block is shown below, because it is the
only part that differs. The render stops before any manifest is produced:

```yaml
# values-ha-no-transport.yaml. Expected to FAIL. A standalone file, not an overlay:
# copy every other block from values-ha.yaml unchanged. Only the auth block differs.
auth:
  mode: proxy
  existingSecret: scion-hub-session
  proxy:
    provider: iap
    iap:
      audience: /projects/<project-number>/global/backendServices/<backend-service-id>
```

`helm template` exits non-zero with an error that begins:

```
Error: execution error at (scion-hub/templates/secret-settings.yaml:...): This release cannot start the deployment these values describe. server.hub.ha is true (...) ... Under auth.mode proxy that preflight refuses this settings.yaml: server.auth.transport.mode is "", and must be iap - set auth.transport.mode: iap; ...
```

---

## 6. Exposing the hub

The chart's `Service` is always `ClusterIP`. The chart targets container-native
load balancing, so an Ingress, Gateway, or a Service you manage outside the chart
sends traffic to the hub pods. `service.annotations` is passed through to the
chart's Service, for example for a NEG annotation.

:::note[Selector-label contract]
A Service owned outside the chart (for example, a Terraform-managed NEG Service)
must select hub pods by exactly these two labels:

```
app.kubernetes.io/name: scion-hub        # or nameOverride, if set
app.kubernetes.io/instance: <release-name>
```

These are the chart's selector labels, and the chart's tests pin them. Labels in
`hub.podLabels` cannot override them.
:::

### Relay TLS between hub nodes

`conduit.internalTls` wires the conduit relay's internal hop between hub nodes
over native TLS. `enabled` is `true`, `false` or `auto` (the default). `auto`
turns it on when `replicaCount` is above one, and the render then requires
`existingSecret`; at one replica, or under `config.existingSecret`, the chart
renders no relay listener. Set `enabled: false` to keep a multi-replica release
without it. When it is on, the chart:

- renders `server.hub.conduit.internal_listen` on `0.0.0.0:<port>` (default
  `9443`) with `internal_tls_cert_file`, `internal_tls_key_file`,
  `internal_tls_ca_file` and `internal_tls_server_name`;
- mounts `existingSecret` (a `kubernetes.io/tls` Secret with `tls.crt` and
  `tls.key`, for example from cert-manager) and the CA bundle (`caSecret`,
  default `existingSecret`, key `caKey`, default `ca.crt`) as whole directories,
  so a rotated certificate and key are picked up without a restart;
- sets `POD_IP`, so each node advertises `https://<pod IP>:<port>`, and declares
  the port on the pod only, never on the Service.

Every node verifies its peers against the CA and `serverName`, so one
certificate whose SAN is that name serves all replicas. The default is
`<fullname>-relay.<namespace>.svc`, usually
`<release>-scion-hub-relay.<namespace>.svc`: issue the certificate for that
name, or set `conduit.internalTls.serverName` to the name your certificate
carries. A set CA replaces the system roots, and a private CA requires it.
cert-manager fills `ca.crt` only for some issuers; for others, point `caSecret`
at a Secret holding the CA.

The hub reads the CA bundle and `serverName` once at startup. Changing
`serverName`, `caSecret` or `caKey` through `helm upgrade` already rolls the
pods, because the settings checksum or the pod spec changes. A change to a
Secret's CONTENT does not: after replacing the CA bundle inside an existing
Secret, run `kubectl rollout restart deployment/<fullname>`. (`<fullname>` is the
chart's full name: `<release>-scion-hub` by default, `<release>-<nameOverride>`
when `nameOverride` is set, just `<release>` when the release name already
contains that name and does not end in `-<name>`, and `fullnameOverride` when
that is set. When a long `nameOverride` pushes `<release>-<nameOverride>` past
63 characters, the chart truncates the prefix and appends a 10-character hex
SHA-256 digest of `<release>/<nameOverride>`.)

To rotate the CA without breaking the hop between nodes, keep both CAs trusted
while the leaf certificates move:

1. With the default `caSecret` (empty, so `existingSecret`): when
   `existingSecret` is issued by cert-manager, cert-manager owns its `ca.crt`
   and replaces it along with the leaf, so it cannot hold two CAs. For the
   overlap window, point `caSecret` at a Secret you manage that holds both the
   old and the new CA, and run `helm upgrade` (this rolls the pods). If you made
   `existingSecret` by hand, its `ca.crt` can hold both CAs directly; edit it and
   run `kubectl rollout restart deployment/<fullname>`.
2. Issue the leaf certificates from the new CA. The hub picks up the new
   certificate and key without a restart.
3. Remove the old CA, either by pointing `caSecret` back or by editing your
   Secret. A `caSecret` change through `helm upgrade` rolls the pods; an edit to
   the Secret's content needs `kubectl rollout restart deployment/<fullname>`.

```yaml
conduit:
  internalTls:
    enabled: true
    existingSecret: scion-relay-tls   # issued for <fullname>-relay.<namespace>.svc
```

**Hub image version.** The chart refuses the relay wiring when the hub image is
older than the first release that honours the `internal_tls_*` settings, because
an older hub would serve the relay listener in plaintext. The same check applies
to a non-loopback relay listener set through `config.extra` with
`conduit.internalTls` off. The image tag is `image.tag`, else the chart's
`appVersion`. A semver tag is compared by version (build metadata is ignored,
and a pre-release sorts below its release) and a `nightly-YYYYMMDD` tag by date;
a tag that starts like a version but is not valid semver, or has a version
number longer than 19 digits, is refused. An `image.digest`, or a tag that is
not a version (such as `latest`), cannot be checked and fails the render unless
you explicitly acknowledge it with `conduit.internalTls.allowUnverifiedImage:
true` (this does not bypass known-old version tags). When acknowledged,
`NOTES.txt` still prints a warning and the Deployment is annotated
`scion.dev/relay-tls-image-check: unverified`. Check such an image yourself.
The floor is `nightly-20261029` for a nightly tag and `v0.3.0-preview.5` for a
release tag. The chart's `appVersion` (the default image tag) is below the
floor, so with relay TLS on (the default above one replica), set `image.tag` to
`nightly-20261029` or later or to a release at or after `v0.3.0-preview.5`, or
set `image.digest` together with `conduit.internalTls.allowUnverifiedImage: true`.

**Rolling back.** Hub releases before `v0.3.0-preview.5` (or `nightly-20261029`)
ignore the `internal_tls_*` settings and would serve this listener in plaintext.
If you roll the hub image back below that release, roll the chart back with it,
or set `conduit.internalTls.enabled: false` first (for a listener set through
`config.extra`, remove it or bind it to loopback).

A relay listener that is not bound to loopback and has no TLS fails the render,
including one set through `config.extra`. `conduit.internalTls` is refused
together with `config.existingSecret`; put the same keys in your own settings
file instead.

### Separate Conduit Relays and PodDisruptionBudgets

Setting `conduit.relayMode: external` moves Conduit session hosting out of the
hub pods into a separate `Deployment` running `scion server start --role relay`
(see [Separate Conduit Relays](/scion/hosted/ha/separate-relay/)). Both
`conduit.relayMode: external` and `relay.enabled: true` require
`database.driver: postgres` — the chart refuses them together with
`database.driver: sqlite` because Hub and Relay pods would otherwise run against
separate, unshared SQLite files:

- **Peer authentication:** set `conduit.existingPeerSecret` (preferred; read as
  `SCION_SERVER_HUB_CONDUIT_PEERSECRET` via `secretKeyRef`) or
  `conduit.peerSecret` (redacted from `checksum/settings` and
  `checksum/relay-settings` annotations). In `external` mode, the default
  `conduit.peerAuth: auto` automatically resolves to `hmac` so proxy ingress
  (`server.hub.conduit.ingress: proxy`) preserves client `Authorization`
  headers; `conduit.peerAuth: oidc` is refused while proxy ingress is active.
- **Internal hop Service:** when `conduit.relayMode: external` (or
  `relay.enabled: true`), `conduit.internalTls` auto-enables and the chart
  renders an internal `ClusterIP` `Service` `<fullname>-relay` on
  `conduit.internalTls.port` (`9443`) selecting **Hub** pods (`scion-hub`
  selector labels) so relay pods reach `server.relay.hub_internal_url`
  (`https://<fullname>-relay.<namespace>.svc:9443`, matching the default
  `conduit.internalTls.serverName`).
- **Relay isolation, database role & probes:** `relay.*` renders a dedicated
  `Deployment` (with distinct `scion-hub-relay` selector labels),
  `ServiceAccount` (`relay.serviceAccount.gcpServiceAccount`), optional
  `PodDisruptionBudget` (`relay.pdb`), and isolated settings `Secret`
  (`<fullname>-relay-settings`) carrying no hub session secret, OAuth
  credentials, object storage config, or Secret Manager config. When
  `relay.database.user` (or IAM-derived relay user) differs from the Hub's
  `database.user`, the chart automatically sets `server.database.relay_role` in
  the Hub's `settings.yaml` so Hub schema migration grants that PostgreSQL role
  the exact least-privilege table permissions. Relay HTTP probes target
  `/healthz` (`--role relay` serves no `/readyz`).
- **Replica sizing, disruption budgets & topology spread:** run at least 2 Hub
  replicas (`replicaCount: 2`) and 2 Relay replicas (`relay.replicaCount: 2`)
  for zone-level HA, keeping `(replicaCount × database.maxOpenConns) + (relay.replicaCount × relay.database.maxOpenConns)`
  plus sidecar/listener overhead comfortably below your PostgreSQL
  `max_connections` limit. `hub.pdb.enabled` and `relay.pdb.enabled` default to
  `"auto"` (automatically rendering a `PodDisruptionBudget` with
  `maxUnavailable: 1` whenever the corresponding `replicaCount > 1`, and
  omitting it at 1 replica so single-replica releases never wedge voluntary
  node drains; set `true` or `false` to override) alongside
  `hub.topologySpreadConstraints` / `relay.topologySpreadConstraints`.
- **Optional Hub `NetworkPolicy`:** set `networkPolicy.enabled: true`
  (default `false`) to render an ingress `NetworkPolicy` selecting Hub pods
  only that permits TCP `hub.webPort` (`8080`, optionally restricted via
  `networkPolicy.allowHttpFrom`) and, when `conduit.internalTls` is active (or
  under `config.existingSecret` with `replicaCount > 1`), restricts TCP
  `conduit.internalTls.port` (`9443`) to Hub and Relay pods in the release
  namespace (overridable via `networkPolicy.relaySelectorLabels`). Inline Relay
  pods are not policed by this template; split `scion-relay` releases expose
  their own `networkPolicy.enabled`.
- **First-install and upgrade order:** on a brand-new database with
  `conduit.relayMode: external`, the Hub runs schema migrations, applies any
  `server.database.relay_role` PostgreSQL grants, and seeds `hub.conduit: true`
  in `hub_settings` (when no explicit override exists). Relay pods starting in
  the same `helm install` retry database/permission checks for up to 60 seconds
  and may restart once if they read `hub_settings` in the brief window before
  the Hub seeds `hub.conduit: true`; Kubernetes restarts them automatically and
  the release converges without manual steps. On version upgrades across
  separate releases, upgrade the Hub before separate relays (see
  [Running a relay](/scion/hosted/ha/separate-relay/#running-a-relay)).

The readiness and startup probes target `/readyz` on the hub's web port
(`hub.webPort`, default 8080). The path cannot be changed. The liveness probe is
off by default. When `probes.liveness.enabled` is `true`, it is a TCP check on
the web port. The startup budget (`periodSeconds` × `failureThreshold`) must be
at least 300 seconds to allow for first-boot migrations.

---

## 7. Install and upgrade

### Upgrade impact

:::caution[Set fullnameOverride before upgrading a *-scion-hub release]
Releases whose name ends in `-scion-hub` (such as `prod-scion-hub`, excluding
exact `scion-hub`) are **renamed on upgrade** from `<release>` to
`<release>-scion-hub`. Helm prints `NOTES.txt` only **after** an upgrade has
applied, so set `fullnameOverride` **before** running `helm upgrade` (or
rendering GitOps manifests) to avoid replacing live objects mid-service.
:::

Earlier chart versions skipped appending `-scion-hub` whenever the release name
contained `scion-hub`, so a release named `<prefix>-scion-hub` (`prod-scion-hub`)
rendered the exact same object names as a sibling `<prefix>` release (`prod`) in
the same namespace.

- **Unchanged releases:** releases named `scion-hub` (as in the commands below),
  `scion-hub-*`, infix names such as `my-scion-hub-1`, or names that do not
  contain `scion-hub` (such as `prod` or `myhub`) keep their existing object
  names unchanged.
- **Renamed on upgrade:** releases whose name ends in `-scion-hub` (or
  `-<nameOverride>`, excluding exact `scion-hub`) now render `<release>-scion-hub`
  (for example, `prod-scion-hub` becomes `prod-scion-hub-scion-hub`).
- **What breaks if an existing `*-scion-hub` release upgrades without
  `fullnameOverride`:** Helm deletes and recreates the Deployment, Service,
  ServiceAccount, Secrets, ConfigMap, and RBAC objects under
  `<release>-scion-hub`:
  - **Workload Identity binding:** when `serviceAccount.create` is `true` and
    `serviceAccount.name` is not set explicitly, the Kubernetes
    `ServiceAccount` moves from `<release>` to `<release>-scion-hub`. Because
    `roles/iam.workloadIdentityUser` on the Google service account is still
    bound only to `<release>`, Cloud SQL IAM authentication, Cloud Storage, and
    Secret Manager fail until rebound.
  - **Service name:** `Service/<release>` moves to
    `Service/<release>-scion-hub`, breaking any Ingress, Gateway backend, or
    external target pointing at `Service/<release>`.
  - **Relay TLS SAN:** the default conduit relay `serverName` moves from
    `<release>-relay.<namespace>.svc` to
    `<release>-scion-hub-relay.<namespace>.svc`, breaking cross-replica relay
    TLS verification unless the certificate is re-issued for the new SAN or
    `conduit.internalTls.serverName` is set explicitly.

**Set `fullnameOverride` BEFORE upgrading** an existing `*-scion-hub` release
(when **no** sibling `<prefix>` release shares the namespace) so every
chart-owned object keeps its current name in place without replacement, outage,
or temporary Deployment pod-selector overlap:

```yaml
# Add to your values file BEFORE running helm upgrade:
fullnameOverride: prod-scion-hub
```

If you instead want the release to move to the new `<release>-scion-hub` object
names (for example, to share a namespace with `<prefix>`), complete these steps
before or alongside the upgrade:

1. **Workload Identity:** pre-bind `roles/iam.workloadIdentityUser` on the
   Google service account to
   `serviceAccount:<project-id>.svc.id.goog[<namespace>/<release>-scion-hub]`.
2. **Service and relay TLS:** update any Ingress or Gateway backend that points
   at `Service/<release>`, and issue a relay TLS certificate whose SAN matches
   `<release>-scion-hub-relay.<namespace>.svc` (or set
   `conduit.internalTls.serverName` explicitly to your existing SAN).
3. **Rendered manifests (`helm template | kubectl apply` or Argo CD without
   prune):** remove the previous `<release>*` objects only after confirming no
   sibling `<prefix>` release in the namespace owns them.

### Running install or upgrade

From the repository root:

```bash
# Render without touching the cluster. This runs the schema and all render-time checks.
helm template scion-hub deploy/helm/scion-hub \
  --namespace scion-system \
  -f values-ha.yaml

# Install or upgrade.
helm upgrade --install scion-hub deploy/helm/scion-hub \
  --namespace scion-system \
  -f values-ha.yaml
```

Some changes reach the pods only after a restart, because `helm upgrade` updates
the Secret but the running containers keep the old value:

- the session secret (`auth.sessionSecret` or the Secret named by
  `auth.existingSecret`),
- `database.password`, or the DSN in `database.existingSecret` /
  `relay.database.existingSecret`,
- an OAuth or OIDC client secret (`auth.oauth.web.google.clientSecret`,
  `auth.oauth.web.github.clientSecret`, or `auth.oidcLogin.clientSecret`).

After changing one of these, run:

```bash
kubectl rollout restart deploy/scion-hub --namespace scion-system
```

Rotating the session secret signs every user out. Other changes to
`settings.yaml` alter the `checksum/settings` pod annotation and restart the pods
on their own.

---

## 8. Render-time checks

`values.schema.json` rejects unknown keys and wrong types. The templates also
refuse to render, with a message naming the value, in cases including:

- a missing or non-`https://` `hub.baseUrl`, a missing `hub.hubId`,
  `image.repository`, or agent image registry;
- no session secret, or both `auth.sessionSecret` and `auth.existingSecret`;
- both `image.tag` and `image.digest`;
- an HA deployment whose settings the hub's preflight would refuse (see above);
- `database.driver: postgres` without either `cloudsql.enabled: true` (and
  `database.auth`) or `database.existingSecret` (with `cloudsql.enabled: false`),
  or combining `database.existingSecret` with `cloudsql.enabled: true` or Cloud
  SQL DSN fields;
- `conduit.relayMode: external` or `relay.enabled: true` (including
  `server.hub.conduit.relay_mode: external` in `config.extra`) together with
  `database.driver: sqlite`;
- `rbac.createServiceAccounts: true` when `rbac.create` is `false` or
  `runtime.listAllNamespaces` is `true`;
- credential-like literals or case-insensitive credential-like variable names
  (matching a trailing `key`, `pat`, `secret`, `password`, `passwd`, `token`,
  `credential`, or `apikey` segment across hyphen, underscore, dot, colon, or
  camelCase boundaries — for example `CLIENTSECRET`, `DEVTOKEN`, or
  `ADMIN_TOKEN`) in `hub.args`, `hub.extraEnv` / `relay.extraEnv` (and
  `extraEnv` on the standalone `scion-relay` chart), pod annotations, pod
  labels, or scheduling values. Deliver credentials through
  `valueFrom.secretKeyRef` instead;
- `hub.extraEnv` entries that set `SCION_SERVER_SESSION_SECRET` or
  `SESSION_SECRET` (configure the Hub session secret via `auth.sessionSecret`
  or `auth.existingSecret` instead; both are also refused on `relay.extraEnv`
  and `scion-relay`'s `extraEnv`), `SCION_SERVER_DATABASE_*`,
  `SCION_SERVER_OIDC_*`, `SCION_SERVER_OIDCLOGIN_*`, or
  `SCION_SERVER_SECRETS_*`, or variables the chart already sets. Use
  `config.extra` to reach unmodelled `settings.yaml` keys;
- `config.extra` content that overwrites a key the chart renders, disables
  hosted mode, or sets `server.hub.public_url`;
- `config.existingSecret` combined with values that feed the rendered
  `settings.yaml`.

When the chart truncates a cluster-scoped RBAC name to 63 characters, it appends
a digest of the full release name and namespace, so two releases cannot end up
with the same `ClusterRole` name.

`config.existingSecret` lets you supply the whole `settings.yaml` yourself. In
that case the chart does not check the file's contents.

### Kubernetes RBAC and `rbac.createServiceAccounts`

By default (`rbac.create: true`), the chart grants the hub's Kubernetes
`ServiceAccount` only the verbs the Hub and embedded Runtime Broker use,
including read-only `get` and `list` on `serviceaccounts`. Setting
`rbac.createServiceAccounts: true` (default `false`) opts in to granting
`create` on `serviceaccounts` for Runtime Brokers configured with
`create_service_accounts: true` (Scion never updates, patches, or deletes
existing ServiceAccounts). Enable it only for namespaces dedicated to Scion
agents; the chart refuses `rbac.createServiceAccounts: true` when `rbac.create`
is `false` or `runtime.listAllNamespaces` is `true`.

### Cluster-scoped RBAC objects under the previous name

Earlier versions of the chart cut cluster-scoped RBAC names at 63 characters
with no digest, and collapsed releases ending in `-scion-hub` onto `<prefix>`. A
release whose full name moved or whose `<fullname>-<namespace>-agents` name
exceeded 63 characters gets a new `ClusterRole` and `ClusterRoleBinding` name
when it moves to the current chart. This applies only when `rbac.create` and
`runtime.listAllNamespaces` are both `true`. The default values leave
`runtime.listAllNamespaces` off, so a default install renders no cluster-scoped
objects.

After `helm install` or `helm upgrade`, the chart's NOTES print the current name
and the previous one. On the rendered-manifest path, take the previous name from
the manifest you applied before.

What happens to the previous pair depends on how you deploy the chart.

#### `helm upgrade`

A successful `helm upgrade` creates the new pair, then deletes the previous one,
because the previous names are in the last release manifest and not in the new
one. The same applies to Flux, whose helm-controller runs the Helm upgrade, and
to the Terraform `helm_release` resource. The previous pair stays in place when:

- the live object has the annotation `helm.sh/resource-policy: keep`,
- on Helm 3, Helm cannot read or delete the object, for example because the
  identity running the upgrade cannot delete `ClusterRoleBindings`. Helm 3 logs
  the failure and still reports the upgrade as successful, or
- on Helm 4, Helm cannot read the object. Helm 4 skips it and still reports
  the upgrade as successful. A refused delete fails a Helm 4 upgrade.

If the upgrade fails while creating or updating objects, it stops before the
delete step and the previous pair stays. If the upgrade fails later, while
waiting for readiness (for example on the `--wait` timeout), the delete has
already run: the previous pair is gone even though the upgrade reports failure.
If an `--atomic` (Helm 4: `--rollback-on-failure`) upgrade is rolled back, the
rollback restores the previous pair. After a create or update failure, a
rollback, or a Helm 4 upgrade that failed on the delete, the next successful
upgrade deletes the previous pair.

Check that the previous binding is gone:

```bash
kubectl get clusterrolebinding <previous-name>
```

Run this check after the upgrade, whatever the Helm version. A `NotFound`
error means Helm removed it. If the binding is still listed, follow the manual
steps below.

If the binding is `NotFound` and another install also used the previous name,
because it was adopted with `--take-ownership` or applied from rendered
manifests, that install has lost this binding. Move it to a chart that includes
the naming fix, by `helm upgrade` or by applying a new render, so that it gets
its own name.

#### Rendered manifests (`helm template | kubectl apply`)

`kubectl apply` does not delete objects that are missing from the new manifest,
so the previous pair remains after you apply the new render. Helm does not print
NOTES on this path, so check for the previous name yourself.

Argo CD renders the chart the way `helm template` does and applies the result.
Automated sync has `prune` off by default, so the previous pair remains and
Argo CD lists it as an object that requires pruning.

On this path, remove the previous binding by hand:

1. The previous name may belong to more than one release: every release with
   the same full name whose namespace was cut to the same text rendered the
   same object. Nothing on the object records all of them, so work from your
   own list of installs of this chart. A label selector does not help here,
   because those releases carry identical labels.
2. See which namespace applied the binding last:

   ```bash
   kubectl get clusterrolebinding <previous-name> \
     -o jsonpath='{.subjects[0].namespace}'
   ```

   If the binding is not found, there is nothing to remove. The output shows
   only the last install that applied it, not every install that uses it.
3. Once every release that shared the name runs a chart that includes the
   naming fix — and you have confirmed that no remaining release's current
   render still uses `<previous-name>` (such as an untruncated sibling
   namespace or a sibling `<prefix>` release) — delete the binding:

   ```bash
   kubectl delete clusterrolebinding <previous-name>
   ```

Leave the `ClusterRole` of the same name in place. Once nothing binds it, it
grants nothing. It has no subjects, so the object cannot show whether another
install still binds it, and because a binding's `roleRef` cannot be changed, a
binding whose `ClusterRole` was deleted can be fixed only by recreating the
`ClusterRole` under the same name.

---

## 9. Verification

The chart has no `helm test` hooks. After installing, run the live checks in
[`deploy/helm/scion-hub/VALIDATION.md`](https://github.com/GoogleCloudPlatform/scion/blob/main/deploy/helm/scion-hub/VALIDATION.md).
They cover the two-step IAP install, readiness through the load balancer, Cloud
SQL connectivity, and rollout behaviour.

---

## 10. Troubleshooting

Hub logs:

```bash
kubectl logs -n scion-system -l app.kubernetes.io/name=scion-hub -c hub
```

Cloud SQL Auth Proxy logs, when enabled:

```bash
kubectl logs -n scion-system -l app.kubernetes.io/name=scion-hub -c cloud-sql-proxy
```

- **Pod rejected with a `runAsNonRoot` error:** `image.repository` points at a
  root-running image. Use the `hub-gke` image.
- **Pod stays unready:** `/readyz` returns 503 with a JSON `reason`, such as
  `database not available`. Check it from inside the pod network, for example
  with `kubectl port-forward deploy/scion-hub 8080:8080 -n scion-system` and
  `curl localhost:8080/readyz`. With Cloud SQL, also check the proxy logs. The
  readiness probe does not restart the pod.
- **Every request returns 401 after install:** the IAP audience is still a
  placeholder, or does not match the backend service. Look for the placeholder
  warning in the hub log (logged only on an HA shape).
- **Users are signed out intermittently:** replicas disagree on the session
  secret. Check that every pod was restarted after the secret changed.
