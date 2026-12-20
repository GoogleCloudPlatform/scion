# Scion Hub Cloud Run HA Deployment

> For the **single-node** Cloud Run Instance tier (one Instance, sandbox-based agents, no external database), see [`scripts/single-node/`](../single-node/).

This directory deploys the production Cloud Run shape described in
`.design/hub-cloudrun-deployment.md`: a horizontally scalable Hub/Web service
with a co-located stateless Runtime Broker, protected by Cloud Run native IAP.

The production path uses Cloud SQL Postgres and GCS from the start. SQLite,
local filesystem storage, and GKE broker targeting are demo or alternate-runtime
material and are not configured by `deploy.sh`.

## Architecture

```text
User / agent / CLI
  -> Cloud Run native IAP
  -> scion server --enable-hub --enable-web --enable-runtime-broker
  -> Cloud SQL Postgres, GCS, Cloud Run Instances, Filestore
```

Key properties:

- Cloud Run native IAP is enabled directly on the service.
- The IAP audience is `/projects/<PROJECT_NUMBER>/locations/<REGION>/services/<SERVICE_NAME>`.
- Hub state and realtime events use Postgres, not SQLite.
- Template/workspace artifacts use GCS, not instance-local storage.
- Co-located flat Runtime Broker identity is derived deterministically per Hub/target and shared across Cloud Run replicas.
- The Runtime Broker is configured via flat `server.broker.instances` targeting Cloud Run Instances (`runtime_target.type: cloudrun`).

## Prerequisites

- `gcloud`, `docker`, `python3`, and `openssl`.
- Enabled APIs: Cloud Run, IAP, Artifact Registry, Secret Manager, IAM Credentials,
  Cloud SQL Admin, Cloud Storage, and Cloud Logging.
- Permission for the identity running `deploy.sh` to enable services
  (`serviceusage.services.enable`); each run enables the IAM Credentials API.
- A Cloud SQL Postgres instance in the target region.
- A GCS bucket for Hub artifacts.
- Filestore/NFS details for Cloud Run Instances workspaces.
- A VPC network/subnetwork usable by Cloud Run Instances.
- `iam.serviceAccounts.actAs` for the Hub service account on the runtime
  service account (`cloudrun.service_account`). `deploy.sh` grants it; see
  [actAs on the runtime service account](#actas-on-the-runtime-service-account).

## Required Configuration

Set these environment variables before running `deploy.sh`:

| Variable | Description |
| --- | --- |
| `SCION_PROJECT` | GCP project ID. Defaults to `deploy-demo-test`. |
| `SCION_REGION` | GCP region. Defaults to `us-central1`. |
| `SCION_SERVICE` | Cloud Run service name. Defaults to `scion-hub`. |
| `SCION_CLOUDSQL_INSTANCE` | Cloud SQL instance name, not the full connection name. |
| `SCION_DATABASE_NAME` | Postgres database name. Defaults to `scionhub`. |
| `SCION_DATABASE_USER` | Postgres user. Defaults to `scion`. |
| `SCION_DATABASE_PASSWORD` | Postgres password, used to render the DSN. |
| `SCION_DATABASE_PASSWORD_SECRET` | Alternative to `SCION_DATABASE_PASSWORD`; reads the latest Secret Manager version. |
| `SCION_DATABASE_URL` | Alternative full Postgres DSN. Use this to bypass DSN assembly. |
| `SCION_GCS_BUCKET` | GCS bucket for Hub storage. |
| `SCION_RUNTIME_NETWORK` | VPC network for Cloud Run Instances. |
| `SCION_RUNTIME_SUBNETWORK` | VPC subnetwork for Cloud Run Instances. |
| `SCION_FILESTORE_IP` | Filestore/NFS server IP. |
| `SCION_FILESTORE_EXPORT` | Filestore/NFS export path, for example `/scion-workspaces`. |
| `SCION_CLOUDRUN_CREDENTIALS_FILE` | Path inside the Hub container to the GCP credentials file for the Cloud Run runtime target (`runtime_target.credentials_file`). Operators must provide or mount this credentials file at that path in the container. |

Useful optional variables:

| Variable | Default | Description |
| --- | --- | --- |
| `SCION_MIN_INSTANCES` | `2` | Production HA minimum Cloud Run instances. |
| `SCION_MAX_INSTANCES` | `10` | Cloud Run max instances; size this against the DB connection budget. |
| `SCION_DB_MAX_OPEN_CONNS` | `10` | Per-replica Postgres max open connections. |
| `SCION_DB_MAX_IDLE_CONNS` | `5` | Per-replica Postgres idle connections. |
| `SCION_PUBLIC_URL` | discovered after first deploy | Public Hub URL injected into settings. |
| `SCION_BROKER_NAME` | `Cloud Run` | Display name for the flat Cloud Run Runtime Broker instance (distinct from legacy `Cloud Run Instances` rows so upgrades avoid name conflicts). |
| `SCION_BLOCK_SA_NAME` | `${SCION_RUNTIME_SA_NAME}-block` | Service account name (no IAM roles) used as `runtime_target.block_service_account`. |
| `SCION_SESSION_SECRET` | generated | Shared cookie/JWT signing secret stored in Secret Manager. |
| `SCION_IAP_CLIENT_ID` / `SCION_IAP_CLIENT_SECRET` | unset | Optional custom OAuth client for IAP. |
| `SCION_HUB_SA_MINTING` | `true` | `true` or `false`. `true` grants the Hub service account `roles/iam.serviceAccountAdmin` on the project so the Hub can mint service accounts for agents; `false` skips the grant (and does not revoke an earlier one). See [Hub-minted service accounts](#hub-minted-service-accounts). |

## Deploy

```bash
export SCION_PROJECT=deploy-demo-test
export SCION_REGION=us-central1
export SCION_CLOUDSQL_INSTANCE=scion-hub-postgres
export SCION_DATABASE_NAME=scionhub
export SCION_DATABASE_USER=scion
export SCION_DATABASE_PASSWORD_SECRET=scion-hub-db-password
export SCION_GCS_BUCKET=scion-hub-artifacts
export SCION_RUNTIME_NETWORK=projects/deploy-demo-test/global/networks/scion
export SCION_RUNTIME_SUBNETWORK=projects/deploy-demo-test/regions/us-central1/subnetworks/scion
export SCION_FILESTORE_IP=10.0.0.2
export SCION_FILESTORE_EXPORT=/scion-workspaces
export SCION_CLOUDRUN_CREDENTIALS_FILE=/etc/scion/cloudrun-credentials.json

./scripts/cloudrun/deploy.sh
```

Redeploy an already-pushed image:

```bash
./scripts/cloudrun/deploy.sh --skip-build
```

On a first deployment, the script may deploy twice. The first pass lets Cloud
Run allocate the service URL; the second pass updates the settings secret with
that URL unless `SCION_PUBLIC_URL` was provided.

## What the Script Does

1. Creates or reuses the Hub, transport-auth, and agent runtime service accounts.
2. Enables `iamcredentials.googleapis.com` and grants the Hub service account
   Cloud SQL, Secret Manager, GCS, Cloud Run Instances, logging, IAP tunnel, and
   service-account attachment permissions, plus `roles/iam.serviceAccountAdmin`
   unless `SCION_HUB_SA_MINTING=false`.
3. Grants the Hub service account token-creator access on the transport SA.
4. Builds and pushes the Hub container image to Artifact Registry.
5. Renders `hub-settings-template.yaml` with Postgres, GCS, IAP transport, and
   Cloud Run runtime configuration.
6. Stores settings and the shared session secret in Secret Manager.
7. Deploys Cloud Run with `--iap`, `--no-allow-unauthenticated`,
   `--no-cpu-throttling`, min instances `>= 2`, and Cloud SQL attachment, and
   sets `SCION_CLOUDRUN_CPU_ALWAYS_ALLOCATED=true` (see
   [CPU allocation and async agent launch](#cpu-allocation-and-async-agent-launch)).
8. Grants the IAP service agent `roles/run.invoker`.
9. Grants the transport SA `roles/iap.httpsResourceAccessor`.

## CPU allocation and async agent launch

With asynchronous agent create (always on in the Hub), the Hub answers the create request as soon as the broker accepts it, and the
broker finishes the launch in the background. On Cloud Run that background
work needs CPU outside requests:

- **Requirement:** deploy the service with `--no-cpu-throttling` (CPU always
  allocated). With minimum instances at zero, idle scale-in can end a broker
  in the middle of a launch, so keep minimum instances above zero.
- **Symptoms when CPU is allocated only during requests:** the launch stalls
  after the create response. The broker stops reporting, so the Hub ends the
  launch and sets the agent to `error` (`broker_lost`, or `launch_timeout`).
  A broker instance scaled in mid-launch shows up the same way.
- **Startup warning:** a server that runs the Runtime Broker on a Cloud Run
  service (`K_SERVICE` set, `CLOUD_RUN_INSTANCE` unset) logs this warning once
  at startup, because it cannot see the service's CPU setting:

  > If this Cloud Run service allocates CPU only during requests, async agent
  > launches will stall after the create response and be reaped. Deploy with
  > --no-cpu-throttling and set SCION_CLOUDRUN_CPU_ALWAYS_ALLOCATED=true to
  > silence this.

  Set `SCION_CLOUDRUN_CPU_ALWAYS_ALLOCATED=true` only on a service deployed
  with `--no-cpu-throttling`. `deploy.sh` sets both. If you later redeploy
  with CPU throttling, remove the variable too: it is an assertion, not a
  check.

## actAs on the runtime service account

The cloudrun runtime creates each agent Instance to run as
`cloudrun.service_account` (the runtime service account in
`hub-settings-template.yaml`). Cloud Run allows that only when the identity
creating the Instance, the Hub service account, holds
`iam.serviceAccounts.actAs` on that service account, which
`roles/iam.serviceAccountUser` grants. Without it every agent start fails
with an error that contains:

```
Permission 'iam.serviceaccounts.actAs' denied on service account <cloudrun.service_account> (or it may not exist)
```

This also applies when `cloudrun.service_account` is the Hub service account
itself: a service account does not implicitly have actAs on itself, so it
needs a binding on its own account. `deploy.sh` grants
`roles/iam.serviceAccountUser` to the Hub service account on the project and
on the runtime service account. If you set up the service accounts by hand,
or point `cloudrun.service_account` at another account, grant it on that
account (no Hub restart needed; IAM changes can take a few minutes to apply):

```bash
# INSTANCE_SA is cloudrun.service_account; it may be the Hub SA itself
INSTANCE_SA=scion-hub-sa@PROJECT_ID.iam.gserviceaccount.com
gcloud iam service-accounts add-iam-policy-binding "$INSTANCE_SA" \
  --member="serviceAccount:scion-hub-sa@PROJECT_ID.iam.gserviceaccount.com" \
  --role="roles/iam.serviceAccountUser"
```

`scion doctor --profile <cloudrun profile>` checks this grant ("Cloud Run
Instance Service Account (actAs)"). It checks the credentials doctor runs
with, so run it with the Hub service account's credentials to check the
identity that starts agents; a missing grant is reported as a warning.

## Hub-minted service accounts

Project owners can have the Hub mint new GCP service accounts for agents. The
Hub does this with its own credentials, which on this deployment are the Hub
service account (`SCION_SA_NAME`, default
`scion-hub-sa@PROJECT_ID.iam.gserviceaccount.com`). Minting creates the
account, sets IAM policy on it, and deletes it if a follow-up grant fails. The
deploy script therefore grants the Hub service account
`roles/iam.serviceAccountAdmin` on the project by default, and enables
`iamcredentials.googleapis.com`, which the Hub uses to issue tokens for minted
accounts. To skip the role grant, set `SCION_HUB_SA_MINTING=false` (the
environment-variable form of the single-node VM deploy's `hub_sa_minting`
key). That does not revoke a grant from an earlier deploy; the deploy output
prints the removal command.

`roles/iam.serviceAccountAdmin` applies to every service account in the
project, not only the ones the Hub mints. In a project shared with other
workloads or other hubs, the Hub service account can therefore change IAM
policy on, and delete, those accounts too. The default grant assumes one hub
per GCP project, in a project that holds no other privileged service accounts.
If you run more than one hub in the same project, or the project holds other
privileged service accounts, set `SCION_HUB_SA_MINTING=false` and grant
minting access separately, for example from a dedicated project.

For a deployment made before the script granted this role, re-run the deploy
script, or grant the role by hand (no Hub restart needed; IAM changes can take
a few minutes to apply):

```bash
gcloud projects add-iam-policy-binding PROJECT_ID \
  --member="serviceAccount:scion-hub-sa@PROJECT_ID.iam.gserviceaccount.com" \
  --role="roles/iam.serviceAccountAdmin" --condition=None
gcloud services enable iamcredentials.googleapis.com --project=PROJECT_ID
```

Minted accounts start with no roles: grant each one whatever its agents need
(for example `roles/aiplatform.user` for Vertex AI) before assigning it.

## Verification

```bash
URL=$(gcloud run services describe scion-hub \
  --region us-central1 --project deploy-demo-test \
  --format="value(status.url)")

gcloud run services describe scion-hub \
  --region us-central1 --project deploy-demo-test \
  --format="value(metadata.annotations.run.googleapis.com/iap-enabled)"

curl -I "$URL"
```

The unauthenticated request should be blocked or redirected by IAP. Grant human
access with:

```bash
gcloud iap web add-iam-policy-binding \
  --project=deploy-demo-test \
  --region=us-central1 \
  --resource-type=cloud-run \
  --service=scion-hub \
  --member=user:EMAIL \
  --role=roles/iap.httpsResourceAccessor
```

## Troubleshooting

### Every agent start fails with `Permission 'iam.serviceaccounts.actAs' denied`

The Hub service account lacks `roles/iam.serviceAccountUser` on
`cloudrun.service_account`, possibly its own account. Grant it as shown in
[actAs on the runtime service account](#actas-on-the-runtime-service-account).

## Files

| File | Purpose |
| --- | --- |
| `Dockerfile` | Multi-stage web plus Go build for Cloud Run. |
| `entrypoint.sh` | Starts Hub, Web, and Runtime Broker in production mode. |
| `deploy.sh` | End-to-end production Cloud Run deploy script. |
| `hub-settings-template.yaml` | Versioned production settings template. |
