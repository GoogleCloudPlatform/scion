---
title: S3-Compatible Object Storage
description: Operator guide for configuring AWS S3, MinIO, and Cloudflare R2 as the Hub's object storage backend in settings.yaml, environment variables, and the Helm chart.
---

The Scion Hub uses an object storage backend (`server.storage`) for durable blobs: templates, skills, harness configs, artifacts, workspace transfers, and agent move bundles. Alongside Google Cloud Storage (`gcs`), the Hub includes an in-tree S3-compatible backend (`s3`) built on AWS SDK for Go v2 that works with **AWS S3**, **MinIO**, **Cloudflare R2**, and other SigV4 S3-compatible stores.

:::note[Object storage vs. project storage]
`server.storage` (Helm: `storage.*`) is the Hub's **blob store**. It is separate from [`server.project_storage`](/scion/reference/server-config/#project-storage-serverproject_storage) (Helm: `workspaceStorage.*`), which provides the shared filesystem or NFS export mounted into agent workspaces.
:::

## Configuration fields

Configure S3-compatible storage in the Hub's global `settings.yaml` under `server.storage`, via `SCION_SERVER_STORAGE_*` environment variables, or via CLI flags on `scion server start`:

| `settings.yaml` (`server.storage.*`) | Type | Default | Environment variable | Notes |
| :--- | :--- | :--- | :--- | :--- |
| `provider` | string | `"local"` | `SCION_SERVER_STORAGE_PROVIDER` | Set to `"s3"`. CLI flag: `--storage-provider s3`. |
| `bucket` | string | `""` | `SCION_SERVER_STORAGE_BUCKET` | Required. Plain bucket name with no `s3://` prefix, no `/`, `\`, `..`, whitespace, or control characters. CLI flag: `--storage-bucket`. |
| `region` | string | `""` | `SCION_SERVER_STORAGE_REGION` | Cloud region (for example `us-east-1`, `us-west-2`, or `auto` for Cloudflare R2). Required when `endpoint` is empty (or set `AWS_REGION`). When `endpoint` is set and no region is configured, the Hub defaults to `us-east-1` for SigV4 signing. |
| `endpoint` | string | `""` | `SCION_SERVER_STORAGE_ENDPOINT` | Optional custom endpoint URL (`http://` or `https://`) with a non-empty host and no embedded credentials, query string, or fragment. Leave empty for standard AWS S3. |
| `force_path_style` | bool | `false` | `SCION_SERVER_STORAGE_FORCEPATHSTYLE` (or `SCION_SERVER_STORAGE_FORCE_PATH_STYLE`) | When `true`, uses path-style URLs (`https://<endpoint>/<bucket>/<key>`) instead of virtual-hosted-style URLs (`https://<bucket>.<endpoint>/<key>`). Required by most self-hosted MinIO and Ceph RGW deployments. |

All `server.storage.*` keys are **Layer-0** operator settings read at Hub startup; changing them requires a Hub restart. See [Storage (`server.storage`)](/scion/reference/server-config/#storage-serverstorage) for the full reference.

:::caution[Use HTTPS endpoints in hosted deployments]
`server.storage.endpoint` accepts `http://` for local development or isolated networks, but in `--hosted` mode the Hub logs a warning on startup when an `http://` endpoint is configured. Use `https://` for production deployments.
:::

### Hosted HA eligibility

`s3` is an HA-eligible remote object storage provider alongside `gcs`:

- On a hosted HA Hub (`server.hub.ha: true`, Cloud Run, or `server.storage.provider: s3` with `server.auth.mode: proxy`), the HA preflight requires `server.storage.provider` to be `gcs` or `s3` with a non-empty `server.storage.bucket`.
- If `s3` initialization fails on an HA Hub, startup aborts rather than falling back to local storage. On a non-HA Hub, initialization errors (except half-configured Hub SecretBackend credentials) log a warning and fall back to local storage.
- Set an explicit `server.hub.hub_id` (Helm: `hub.hubId`) so all replicas share the same `hubs/<hub_id>/` prefix in the bucket.

---

## Credential options

Static S3 keys are **never** stored in `settings.yaml`. The Hub resolves S3 credentials in the following order:

### 1. Hub SecretBackend (`S3_ACCESS_KEY_ID` / `S3_SECRET_ACCESS_KEY`)

At startup, the Hub checks its configured `SecretBackend` at Hub scope (`store.ScopeHub`, scoped to the Hub's `hub_id`) for two secrets:

- `S3_ACCESS_KEY_ID`
- `S3_SECRET_ACCESS_KEY`

If **both** are present and non-empty, the Hub uses them as static credentials and does not consult the AWS SDK default chain.

:::caution[Fail-closed on half-configured secrets]
If only one of `S3_ACCESS_KEY_ID` or `S3_SECRET_ACCESS_KEY` is present in the Hub `SecretBackend` (or either is blank), Hub startup **fails closed** rather than silently falling through to ambient IAM credentials. Set both keys or remove both to use the AWS SDK default credential chain.
:::

### 2. AWS SDK for Go v2 default credential chain (recommended on AWS)

When neither `S3_ACCESS_KEY_ID` nor `S3_SECRET_ACCESS_KEY` is stored in the Hub `SecretBackend`, the Hub uses `aws-sdk-go-v2`'s standard `LoadDefaultConfig` chain:

- **Workload identity (recommended on AWS):** EKS IAM Roles for Service Accounts (IRSA), EKS Pod Identity, ECS task IAM roles, or EC2 instance profiles (IMDS).
- **Environment variables:** `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` (plus optional `AWS_SESSION_TOKEN`). In the Helm chart, `storage.s3.existingSecret` injects these two environment variables from a Kubernetes `Secret` without writing credentials into `settings.yaml`.
- **Shared AWS files:** `~/.aws/credentials` and `~/.aws/config` (respecting `AWS_PROFILE`, `AWS_SHARED_CREDENTIALS_FILE`, `AWS_CONFIG_FILE`, and `AWS_REGION`).

### Required bucket permissions

Grant the Hub's IAM role or access key permissions on the target bucket and its objects:

- `s3:ListBucket` on `arn:aws:s3:::<bucket>`
- `s3:GetObject`, `s3:PutObject`, `s3:DeleteObject` on `arn:aws:s3:::<bucket>/*`

---

## Provider configuration examples

### AWS S3

Leave `endpoint` empty and `force_path_style: false` (the default) to use standard virtual-hosted-style AWS S3 endpoints. Always set `region` (or `AWS_REGION`).

**`settings.yaml`:**

```yaml
schema_version: "1"
server:
  hub:
    hub_id: my-hub
  storage:
    provider: s3
    bucket: scion-hub-blobs
    region: us-west-2
```

**Environment variables:**

```bash
export SCION_SERVER_STORAGE_PROVIDER=s3
export SCION_SERVER_STORAGE_BUCKET=scion-hub-blobs
export SCION_SERVER_STORAGE_REGION=us-west-2
```

Authenticate using IRSA / EKS Pod Identity / EC2 instance role, or supply `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` via your container secret store.

### MinIO

Point `endpoint` at your MinIO S3 API URL and enable `force_path_style: true`. If you omit `region`, the Hub defaults to `us-east-1` for SigV4 signing; set `region` explicitly if your MinIO server uses a custom site region.

**`settings.yaml`:**

```yaml
schema_version: "1"
server:
  hub:
    hub_id: my-hub
  storage:
    provider: s3
    bucket: scion-hub-blobs
    region: us-east-1
    endpoint: https://minio.internal:9000
    force_path_style: true
```

**Environment variables:**

```bash
export SCION_SERVER_STORAGE_PROVIDER=s3
export SCION_SERVER_STORAGE_BUCKET=scion-hub-blobs
export SCION_SERVER_STORAGE_REGION=us-east-1
export SCION_SERVER_STORAGE_ENDPOINT=https://minio.internal:9000
export SCION_SERVER_STORAGE_FORCEPATHSTYLE=true
export AWS_ACCESS_KEY_ID="<minio-access-key>"
export AWS_SECRET_ACCESS_KEY="<minio-secret-key>"
```

:::tip[Presigned URLs and network reachability]
The Hub issues SigV4 presigned GET/PUT URLs derived from `server.storage.endpoint` for direct workspace transfers (`scion sync to|from` and create-time workspace bootstrap), artifact access, and agent move bundles. Remote Runtime Brokers and browsers that follow presigned URLs must be able to reach that endpoint hostname and trust its TLS certificate. Runtime Brokers do not need object-storage credentials or `storage.bucket` configuration — only the Hub holds S3 credentials.
:::

### Cloudflare R2

Use your Cloudflare R2 account S3 API endpoint (`https://<account-id>.r2.cloudflarestorage.com`) and set `region: auto`. Create an R2 API token with **Object Read & Write** permission on the bucket and provide its Access Key ID and Secret Access Key via `AWS_ACCESS_KEY_ID` / `AWS_SECRET_ACCESS_KEY` (or Hub `SecretBackend`).

**`settings.yaml`:**

```yaml
schema_version: "1"
server:
  hub:
    hub_id: my-hub
  storage:
    provider: s3
    bucket: scion-hub-blobs
    region: auto
    endpoint: https://<account-id>.r2.cloudflarestorage.com
    force_path_style: true
```

**Environment variables:**

```bash
export SCION_SERVER_STORAGE_PROVIDER=s3
export SCION_SERVER_STORAGE_BUCKET=scion-hub-blobs
export SCION_SERVER_STORAGE_REGION=auto
export SCION_SERVER_STORAGE_ENDPOINT=https://<account-id>.r2.cloudflarestorage.com
export SCION_SERVER_STORAGE_FORCEPATHSTYLE=true
export AWS_ACCESS_KEY_ID="<r2-access-key-id>"
export AWS_SECRET_ACCESS_KEY="<r2-secret-access-key>"
```

---

## Helm chart configuration

The `deploy/helm/scion-hub` chart supports `storage.provider: s3` directly. See [Deploy via Helm](/scion/hosted/ha/helm/) for full chart installation instructions.

### Helm values

| Value | Default | Description |
| :--- | :--- | :--- |
| `storage.provider` | `"local"` | Set to `"s3"`. Together with `database.driver: postgres` (or `auth.mode: proxy`), this enables the chart's HA configuration and requires `storage.bucket`. |
| `storage.bucket` | `""` | S3 bucket name (no `s3://` prefix). Rendered as `server.storage.bucket`. Required when `storage.provider` is `"s3"`. |
| `storage.region` | `""` | Cloud region (for example `us-west-2` or `auto`). Rendered as `server.storage.region` when non-empty and `storage.provider` is `"s3"`. |
| `storage.endpoint` | `""` | Custom S3-compatible endpoint URL. Rendered as `server.storage.endpoint` when non-empty and `storage.provider` is `"s3"`. |
| `storage.forcePathStyle` | `false` | Rendered as `server.storage.force_path_style: true` when `true` and `storage.provider` is `"s3"`. |
| `storage.s3.existingSecret` | `""` | Name of an existing Kubernetes `Secret` in the release namespace. When non-empty and `storage.provider` is `"s3"`, the chart injects `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` into the Hub container via `secretKeyRef`. Leave empty when using IRSA / workload identity. |
| `storage.s3.accessKeyIdKey` | `"AWS_ACCESS_KEY_ID"` | Key inside `storage.s3.existingSecret` for `AWS_ACCESS_KEY_ID`. |
| `storage.s3.secretAccessKeyKey` | `"AWS_SECRET_ACCESS_KEY"` | Key inside `storage.s3.existingSecret` for `AWS_SECRET_ACCESS_KEY`. |

:::note[Using `config.existingSecret`]
When `config.existingSecret` is set, the chart refuses `storage.bucket`, `storage.region`, `storage.endpoint`, and `storage.forcePathStyle` because your own `settings.yaml` Secret owns those keys. `storage.s3.existingSecret` injects environment variables directly into the Hub container when `storage.provider` is `"s3"`.
:::

### Example: AWS S3 with IRSA (no static secret)

Annotate the Hub's Kubernetes `ServiceAccount` with your IAM role ARN and leave `storage.s3.existingSecret` empty:

```yaml
serviceAccount:
  annotations:
    eks.amazonaws.com/role-arn: arn:aws:iam::<aws-account-id>:role/scion-hub-s3

storage:
  provider: s3
  bucket: scion-hub-blobs
  region: us-west-2
```

### Example: MinIO or Cloudflare R2 with a Kubernetes Secret

Create the credentials Secret in the release namespace first:

```bash
kubectl create secret generic scion-s3-creds \
  --namespace scion \
  --from-literal=AWS_ACCESS_KEY_ID="<access-key-id>" \
  --from-literal=AWS_SECRET_ACCESS_KEY="<secret-access-key>"
```

Reference it from your Helm values:

```yaml
# MinIO example (for Cloudflare R2, set region: auto and
# endpoint: https://<account-id>.r2.cloudflarestorage.com)
storage:
  provider: s3
  bucket: scion-hub-blobs
  region: us-east-1
  endpoint: https://minio.internal:9000
  forcePathStyle: true
  s3:
    existingSecret: scion-s3-creds
    accessKeyIdKey: AWS_ACCESS_KEY_ID
    secretAccessKeyKey: AWS_SECRET_ACCESS_KEY
```

---

## Operational notes

- **Checksum compatibility:** The S3 backend configures `aws-sdk-go-v2` with `RequestChecksumCalculationWhenRequired` and `ResponseChecksumValidationWhenRequired` so `PutObject` and `DeleteObjects` work with MinIO, Cloudflare R2, and Ceph RGW without CRC32 trailer errors.
- **Presigned URL expiry:** SigV4 presigned URLs default to 15 minutes and accept expiries up to 7 days.
- **Workspace sync (`scion sync to|from`):** Running-agent workspace upload and apply use Hub-issued SigV4 presigned PUT/GET URLs identically on `s3` (AWS S3, MinIO, Cloudflare R2) and `gcs`. Runtime Brokers require no object-storage credentials or bucket configuration.
- **Storage migration:** `scion server migrate-storage` supports `s3` using the same `server.storage.*` settings and credential resolution (Hub `SecretBackend`, falling back to the AWS SDK default chain).
- **Chunked chat attachments (`storage.Composer`):** The `s3` backend implements `storage.Composer` for resumable chunked chat attachments (`hub.large_uploads` + `hub.attachment_artifacts`; see [Large File Uploads](/scion/hosted/ha/large-uploads/)). Keep `server.hub.uploads.chunk_bytes` at `>= 5 MiB` (default `8 MiB`) on S3 backends so every non-final chunk is composed 100% server-side via zero-copy `UploadPartCopy` (smaller non-final chunks are transparently coalesced through the Hub with a bounded `4 MiB` RAM spool). Add an S3 bucket lifecycle rule that aborts incomplete multipart uploads (for example after 7 days) and expires objects under `uploads-staging/` after **8 days** as a crash backstop alongside the Hub's `upload-session-sweep` job.
- **Trajectory conversion (`sciontool trajectory convert`):** `sciontool trajectory convert` accepts `s3://` storage URLs in builds compiled with `-tags sciontool_s3` (builds without that tag reject `s3://` URLs with a rebuild hint). See [Trajectory Converter](/scion/hosted/ha/trajectory-converter/).
- **Capability differences from GCS:** The `s3` backend intentionally does not implement `storage.GenerationDeleter` because S3 object versioning is not assumed.
