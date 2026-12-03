---
title: Federated Workloads (Experimental)
description: Register GCP service accounts, peer-hub agents, and CI OIDC jobs as linked workload visitors that can message agents through the Hub and MCP.
---

Federated workload linking lets a Hub administrator register a non-person OIDC principal — a **GCP service account**, a **peer-hub agent**, or a **CI OIDC job** (such as GitHub Actions or GitLab CI) — as a linked local workload account. Once registered, project owners can grant that workload `project-visitor` access so it can message agents and watch its direct-message conversations over the Hub API or the [MCP Server](/scion/hosted/user/mcp-server/).

:::note[Experimental feature gate]
Federated workloads reuse the **`federation.project_visitors`** [experiment](/scion/reference/experiments/) (off by default). While it is off, the workload registration and list routes return `404` and workload tokens remain raw federated identities (refused as message senders). MCP access also requires **`hub.mcp_server`**.
:::

## How registration and grants work

Trust is split into two explicit steps — nothing ever auto-links a workload:

1. **Hub admin registers `(issuer, subject)`** via `POST /api/v1/admin/federated-workloads` (requires `hub.config.update` with an interactive session, dev credential, or hub-bounded UAT carrying `hub_config:read` and `hub_config:update`). Registration creates an active local federated workload account with **no project access**.
2. **Project owner grants access** via the subject form of `POST /api/v1/projects/{id}/visitors` (`{"issuer": "...", "subject": "..."}`, requires `project.manage_visitors` and non-amplification). If the `(issuer, subject)` is not registered as a workload, the Hub returns `404` and creates nothing.

Subjects are stored and matched **byte-exact** (after trimming surrounding whitespace, 1–512 bytes, no control characters, no case folding). Wildcard or pattern subjects are not supported.

### Admin and project API summary

| Action | Route | Who |
| :--- | :--- | :--- |
| Register workload | `POST /api/v1/admin/federated-workloads` `{issuer, subject, display_name}` | Hub admin (`hub.config.update`) |
| List workloads | `GET /api/v1/admin/federated-workloads` (`?limit=50&cursor=...`, max `limit` 200) | Hub admin (`hub.config.read`) |
| Get one workload | `GET /api/v1/admin/federated-workloads/{id}` | Hub admin (`hub.config.read`) |
| Suspend / reactivate | `PATCH /api/v1/users/{id}` `{status: "suspended" \| "active"}` | Hub admin |
| Delete workload | `DELETE /api/v1/users/{id}` | Hub admin (cascades binding and grants) |
| Grant to project | `POST /api/v1/projects/{id}/visitors` `{issuer, subject, notBefore?, expiresAt?}` | Project owner (`project.manage_visitors`) |
| Update / revoke grant | `PATCH` / `DELETE /api/v1/projects/{id}/visitors/{visitorId}` | Project owner (`project.manage_visitors`) |

On a project's **Settings > Visitors** tab, granted workloads appear with their display name, a workload class badge (`Workload · service` or `Workload · agent`), and their exact subject.

---

## Recipe 1: GCP service account

### 1. Configure the trusted issuer

Add `https://accounts.google.com` as a `service_account` issuer in `settings.yaml` (or via **Admin > Federation**):

```yaml
server:
  federation:
    enabled: true
    trusted_issuers:
      - issuer_url: "https://accounts.google.com"
        jwks_url: "https://www.googleapis.com/oauth2/v3/certs"
        issuer_type: "service_account"
        expected_audience: "https://hub.example.com"
        # Optional: restrict which SA emails this issuer will accept
        allowed_emails:
          - "deploy-bot@my-gcp-project.iam.gserviceaccount.com"
```

:::note[Google `user`-typed issuers]
If this Hub already configures `https://accounts.google.com` with `issuer_type: "user"` (for human visitors or external bearer pass-through), GCP service accounts remain on that existing path rather than workload linking.
:::

### 2. Register the service account by its unique numeric ID

Use the service account's immutable **unique numeric ID** (`sub` in Google ID tokens, from `gcloud iam service-accounts describe <sa-email> --format='value(uniqueId)'`), not its email. If a service account is deleted and recreated with the same email, it gets a new numeric ID and cannot inherit the registration.

```bash
curl -fsS -X POST "https://hub.example.com/api/v1/admin/federated-workloads" \
  -H "Authorization: Bearer ${ADMIN_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{
    "issuer": "https://accounts.google.com",
    "subject": "112233445566778899001",
    "display_name": "deploy-bot@my-gcp-project.iam.gserviceaccount.com"
  }'
```

### 3. Grant project visitor access

```bash
curl -fsS -X POST "https://hub.example.com/api/v1/projects/${PROJECT_ID}/visitors" \
  -H "Authorization: Bearer ${OWNER_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{
    "issuer": "https://accounts.google.com",
    "subject": "112233445566778899001"
  }'
```

### 4. Mint an ID token and call the Hub / MCP server

Only OIDC **ID tokens** are accepted (OAuth2 access tokens are not JWTs):

```bash
WORKLOAD_FEDERATION_TOKEN="$(gcloud auth print-identity-token \
  --audiences=https://hub.example.com)"

# Present as X-Scion-Federation-Token to the Hub or MCP endpoint:
curl -fsS "https://hub.example.com/api/v1/auth/me" \
  -H "X-Scion-Federation-Token: ${WORKLOAD_FEDERATION_TOKEN}"
```

On GCE / Cloud Run / GKE Workload Identity, fetch the ID token from the metadata server:

```bash
WORKLOAD_FEDERATION_TOKEN="$(curl -fsS -H 'Metadata-Flavor: Google' \
  'http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/identity?audience=https://hub.example.com')"
```

---

## Recipe 2: Peer-hub agent

A peer Hub's agent can message agents on this Hub as a linked workload visitor. Linking is all-or-nothing per subject: once linked, the agent acts through its project-visitor grants and its issuer `default_scopes` no longer apply.

### 1. Configure the peer Hub as a trusted issuer

```yaml
server:
  federation:
    enabled: true
    trusted_issuers:
      - issuer_url: "https://peer-hub.example.com"
        issuer_type: "hub" # or omitted (defaults to "hub")
        expected_audience: "https://hub.example.com"
        allowed_projects: ["peer-project-uuid"]
        allowed_root_users: ["alice@example.com"]
```

### 2. Register the peer agent by its agent ID

Use the peer agent's **UUID** (`sub` in the token minted by the peer Hub's `POST /api/v1/agent/identity-token` with `scion_token_kind: agent`). A deleted and recreated agent gets a new ID and must be registered again.

```bash
curl -fsS -X POST "https://hub.example.com/api/v1/admin/federated-workloads" \
  -H "Authorization: Bearer ${ADMIN_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{
    "issuer": "https://peer-hub.example.com",
    "subject": "01950a2c-7e2b-7b1a-9f4e-3c1a2b3c4d5e",
    "display_name": "release-coordinator (peer-hub)"
  }'
```

### 3. Grant project visitor access

```bash
curl -fsS -X POST "https://hub.example.com/api/v1/projects/${PROJECT_ID}/visitors" \
  -H "Authorization: Bearer ${OWNER_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{
    "issuer": "https://peer-hub.example.com",
    "subject": "01950a2c-7e2b-7b1a-9f4e-3c1a2b3c4d5e"
  }'
```

### 4. Configure the peer agent's MCP client

On the peer Hub, mint a short-lived agent identity token for the target audience (`POST /api/v1/agent/identity-token`) and pass it via a non-reserved secret name (never `SCION_*`) in `X-Scion-Federation-Token`:

```yaml
secrets:
  - key: PEER_HUB_FEDERATION_TOKEN
mcp_servers:
  target-hub:
    transport: streamable-http
    url: https://mcp.example.com/mcp
    headers:
      X-Scion-Federation-Token: "${PEER_HUB_FEDERATION_TOKEN}"
```

Because federation tokens are short-lived and `mcp_servers.headers` are static, long-running peer agents must re-mint the token before expiry.

---

## Recipe 3: CI OIDC (GitHub Actions / GitLab CI)

CI OIDC issuers (such as GitHub Actions at `https://token.actions.githubusercontent.com`) issue JWTs with a `sub` claim and **no `email` claim**. `issuer_type: "service_account"` accepts email-less tokens as long as `allowed_emails` is empty.

### 1. Configure the CI OIDC issuer

```yaml
server:
  federation:
    enabled: true
    trusted_issuers:
      - issuer_url: "https://token.actions.githubusercontent.com"
        issuer_type: "service_account"
        # Set explicitly; GitHub's default audience is the org URL.
        expected_audience: "https://hub.example.com"
        # Must remain empty: GitHub Actions OIDC tokens carry no email claim.
        allowed_emails: []
```

:::caution[Shared issuer trust boundary]
`https://token.actions.githubusercontent.com` is shared by every repository on GitHub. `expected_audience` only prevents replay of tokens minted for other services; any GitHub repository can request a token with your Hub's audience. The **registered `sub` is the only binding** to your repository, so it must include `repository_owner_id` and `repository_id` (or `repo`). Do not set `default_scopes` on a shared CI issuer, because they would apply to every repository that authenticates against it.
:::

### 2. Harden your GitHub OIDC subject template (recommended)

By default, GitHub Actions emits subjects using mutable names such as `repo:ORG/REPO:ref:refs/heads/main` or `repo:ORG/REPO:environment:prod`. If a repository or organization is ever renamed, transferred, or deleted and recreated under the same name, a name-only subject could match the new repository.

In addition, a template containing only `repository_owner_id`, `repository_id`, and `ref` allows **any workflow** running on that ref to mint the same subject, and adding only `job_workflow_ref` still admits other triggers of that workflow on the same ref (`pull_request_target`, `workflow_run`, `issue_comment`, `pull_request_review`, `schedule`, `workflow_dispatch`). Include **`job_workflow_ref`** and **`event_name`** alongside the immutable repository IDs (or use a protected **`environment`** whose **deployment branches** are restricted to protected branches, and ideally also requires reviewers):

```json
{
  "use_default": false,
  "include_claim_keys": [
    "repository_owner_id",
    "repository_id",
    "ref",
    "job_workflow_ref",
    "event_name"
  ]
}
```

This produces an immutable, workflow- and trigger-pinned subject such as:

```text
repository_owner_id:12345678:repository_id:987654321:ref:refs/heads/main:job_workflow_ref:org/repo/.github/workflows/deploy.yml@refs/heads/main:event_name:push
```

:::danger[Never register `pull_request` subjects — and restrict triggers and environments]
Never register a `pull_request` subject (for example `repo:ORG/REPO:pull_request`, `...:ref:refs/pull/123/merge`, or `...:event_name:pull_request`). While fork pull requests normally do not receive `id-token: write`, any same-repository pull request branch can mint a `pull_request` subject without naming a protected branch. The Hub **refuses** any subject containing a `:`-separated `pull_request` segment or a `refs/pull/` reference at registration (`400 Bad Request`).

Be equally careful with **other base-ref triggers** (`pull_request_target`, `workflow_run`, `issue_comment`, `pull_request_review`, `schedule`): they run in the context of the base branch (`ref:refs/heads/main`) with `id-token: write` available. Pinning `job_workflow_ref` and `event_name` (for example `:event_name:push`) — and ensuring the pinned deploy workflow triggers only on `push` (never on `pull_request_target`, `workflow_run`, `issue_comment`, or other untrusted triggers) — prevents untrusted runs from minting your deploy subject.

If you use a protected **`environment`** instead of ref/event pinning, restrict the environment's **deployment branches** to protected branches (in addition to required reviewers): GitHub's default environment subject (`repo:ORG/REPO:environment:NAME`) carries no ref or event, so a same-repository PR job targeting that environment can otherwise mint it without hitting the Hub's `pull_request` refusal.
:::

### 3. Register and grant the CI workload

```bash
# 1. Hub admin registers the exact subject
curl -fsS -X POST "https://hub.example.com/api/v1/admin/federated-workloads" \
  -H "Authorization: Bearer ${ADMIN_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{
    "issuer": "https://token.actions.githubusercontent.com",
    "subject": "repository_owner_id:12345678:repository_id:987654321:ref:refs/heads/main:job_workflow_ref:org/repo/.github/workflows/deploy.yml@refs/heads/main:event_name:push",
    "display_name": "deploy (org/repo@main)"
  }'

# 2. Project owner grants visitor access to the project
curl -fsS -X POST "https://hub.example.com/api/v1/projects/${PROJECT_ID}/visitors" \
  -H "Authorization: Bearer ${OWNER_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{
    "issuer": "https://token.actions.githubusercontent.com",
    "subject": "repository_owner_id:12345678:repository_id:987654321:ref:refs/heads/main:job_workflow_ref:org/repo/.github/workflows/deploy.yml@refs/heads/main:event_name:push"
  }'
```

### 4. Request the OIDC token in GitHub Actions

Grant `id-token: write` to the job, request a token with `audience=https://hub.example.com`, and send it in `X-Scion-Federation-Token` (using non-reserved env/variable names — avoid `SCION_*` prefixes):

```yaml
permissions:
  id-token: write
  contents: read

jobs:
  notify-agent:
    runs-on: ubuntu-latest
    steps:
      - name: Fetch OIDC token and call Scion Hub
        env:
          HUB_BASE_URL: https://hub.example.com
        run: |
          WORKLOAD_FEDERATION_TOKEN="$(curl -fsS \
            -H "Authorization: bearer ${ACTIONS_ID_TOKEN_REQUEST_TOKEN}" \
            "${ACTIONS_ID_TOKEN_REQUEST_URL}&audience=${HUB_BASE_URL}" \
            | jq -r '.value')"

          curl -fsS "${HUB_BASE_URL}/api/v1/auth/me" \
            -H "X-Scion-Federation-Token: ${WORKLOAD_FEDERATION_TOKEN}"
```

GitLab CI works the same way using `id_tokens:` with `aud: "https://hub.example.com"` and registering the exact GitLab `sub` claim (for example `project_path:group/project:ref_type:branch:ref:main`). Register only **protected branch or tag refs** on GitLab: GitLab's `sub` does not carry `ref_protected`, and the Hub's `refs/pull/` refusal does not cover GitLab merge-request refs.

---

## Revocation and lifecycle

- **Revoke a project grant** (`DELETE /api/v1/projects/{id}/visitors/{visitorId}`): cuts off new Hub/MCP requests immediately (`403`) and terminates open `events/stream` / `/watch` streams on the next authorizer re-check.
- **Suspend a workload account** (`PATCH /api/v1/users/{id}` with `{"status": "suspended"}`): cuts off access across all projects immediately (`403`) and terminates open streams.
- **Delete a workload account** (`DELETE /api/v1/users/{id}`): removes the account, its `(issuer, subject)` binding, and its visitor grants. Subsequent tokens revert to raw unlinked identities and are never auto-linked.

## See also

- [Auth & Tenancy (OIDC-Based Federation)](/scion/hosted/single-node/auth/#oidc-based-federation)
- [MCP Server (Experimental)](/scion/hosted/user/mcp-server/)
- [Server Configuration Reference (`trusted_issuers[]`)](/scion/reference/server-config/#trusted-issuer-settings-serverfederationtrusted_issuers)
- [Experiments Reference](/scion/reference/experiments/)
