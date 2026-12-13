# Cloud Run IAP Reverse Proxy

A lightweight Go reverse proxy designed to run on Google Cloud Run to front internal VPC services (such as a Scion Hub instance running on a GCE VM) while preserving Identity-Aware Proxy (IAP) headers and supporting HTTP/2 streaming.

## Features

- **IAP Header Preservation:** Forwards and logs incoming Google Identity-Aware Proxy assertion headers:
  - `X-Goog-IAP-JWT-Assertion`
  - `X-Goog-Authenticated-User-Email`
  - `X-Goog-Authenticated-User-Id`
- **Host Header Rewriting:** Sets `req.Host` to the target host to properly route to virtual hosts on the backend.
- **HTTP/2 (H2C) Support:** Uses `golang.org/x/net/http2/h2c` to support HTTP/2 cleartext multiplexing on Cloud Run, crucial for high-concurrency event streams and Server-Sent Events (SSE).
- **Mode-Appropriate Timeouts:** In default IAP mode (`PROXY_MODE=iap`), sets `ReadHeaderTimeout=10s`, `ReadTimeout=60m`, `WriteTimeout=60m`, and `IdleTimeout=120s` to match Cloud Run's 60-minute (`--timeout=3600`) request timeout for long-lived WebSocket and SSE sessions.
- **Health Check Endpoint:** Provides `/proxy-healthz` for Cloud Run and external uptime checks without proxying back to the target service.
- **Direct VPC Egress Ready:** Easily deployed with Cloud Run Direct VPC Egress to reach internal compute instances on private RFC 1918 IPs.

## Architecture

```
[User Browser / Client]
          │
          ▼ (HTTPS)
 [Cloud Run (IAP Proxy)]
          │
          ▼ (Direct VPC Egress / Private IP)
   [Scion Hub (GCE VM)]
```

## Configuration

| Environment Variable | Description | Default | Required |
|----------------------|-------------|---------|----------|
| `PROXY_MODE` | Proxy mode: `iap` (default) or `public` (non-IAP public ingress) | `iap` | No |
| `TARGET_URL` | Destination backend URL (e.g., `http://10.128.0.2:8080`) | — | **Yes** |
| `PORT` | Listening port for the proxy server | `8080` | No |
| `PUBLIC_HOST` | Hostname pinned onto outbound `Host` header in `PROXY_MODE=public` (e.g., `public.example.com`) | — | **Yes** (when `PROXY_MODE=public`) |
| `CONTENT_HOST` | Optional secondary content hostname in `PROXY_MODE=public` (e.g., `content.example-usercontent.com`); must differ from `PUBLIC_HOST` | — | No |
| `TRUST_GFE_XFF` | In `PROXY_MODE=public`, preserve Google Front End's rightmost `X-Forwarded-For` client IP so Hub per-IP webhook rate limiting keys on distinct callers | `true` | No |
| `TRUST_GFE_PROTO` | Honor a single valid `X-Forwarded-Proto` (`http` or `https`) from Google Front End when TLS terminates before the container. **Set `TRUST_GFE_PROTO=false` when running outside Cloud Run or without a trusted TLS-terminating front end.** | `true` | No |
| `PRESERVE_HOST` | In `PROXY_MODE=iap`, forward the incoming external `Host` header instead of rewriting `Host` to `TARGET_URL` (disallowed in `PROXY_MODE=public`). With the default `PRESERVE_HOST=false`, configure Hub `server.trusted_proxies` (with the Direct VPC Egress subnet) or enable `PRESERVE_HOST=true` + `server.hub.public_url` so the Hub emits public transfer URLs rather than private target IPs. Note: with `PRESERVE_HOST=true` against strict TLS/HTTP2 upstreams, TLS SNI stays the `TARGET_URL` host while the HTTP `Host` header carries the external hostname. | `false` | No |

## Public Ingress Mode (`PROXY_MODE=public`)

When a Scion Hub runs behind IAP (`server.auth.mode: proxy`), deploy a second Cloud Run service from this same image with `PROXY_MODE=public` (IAP disabled, `--allow-unauthenticated`) to front unauthenticated machine/protocol endpoints (webhooks, OIDC discovery/JWKS, health probes) and optionally `server.hub.content_url`:

- **Host pinning:** Unconditionally rewrites outbound `Host` and `X-Forwarded-Host` to `PUBLIC_HOST` (or `CONTENT_HOST` when configured and matched by `in.Host`), preventing external callers from smuggling the authenticated Hub hostname.
- **Identity & credential header stripping:** Strips `X-Goog-IAP-JWT-Assertion`, `X-Goog-Authenticated-User-Email`, `X-Goog-Authenticated-User-Id`, `X-Auth-Proxy-JWT`, `Cf-Access-Jwt-Assertion`, `Cf-Access-Authenticated-User-Email`, `Cookie`, `Authorization`, `X-Forwarded-User-*`, and `X-Scion-*` except webhook verification headers (`X-Scion-Signature`, `X-Scion-Delivery`, `X-Scion-Event`, `X-Scion-Subject`).
- **Client-IP propagation:** With `TRUST_GFE_XFF=true` (default), forwards Google Front End's rightmost `X-Forwarded-For` client IP so Hub per-IP webhook rate limiting works when the Direct VPC Egress subnet CIDR is listed in `server.trusted_proxies`.
- **Tighter timeouts:** Uses `ReadHeaderTimeout=10s`, `ReadTimeout=30s`, `WriteTimeout=60s`.
- **No route table in the proxy:** The Hub's host-role guard on `:8080` remains the single authoritative route allowlist enforcer.

### Using `deploy-public.sh`

```bash
export TARGET_URL="http://<INTERNAL_IP>:8080"
export PUBLIC_HOST="public.example.com"
export PROJECT_ID="my-gcp-project"
export REGION="us-central1"
# Optional: share the proxy with server.hub.content_url
# export CONTENT_HOST="content.example-usercontent.com"

./deploy-public.sh
```

## Deployment

### Prerequisites

- `gcloud` CLI authenticated with permissions to deploy Cloud Run services and configure VPC access.
- An existing internal service (e.g. Scion Hub on GCE) with internal IP and port reachable within the VPC network.

### Using `deploy.sh`

```bash
export TARGET_URL="http://<INTERNAL_IP>:8080"
export PROJECT_ID="my-gcp-project"
export REGION="us-central1"
export SERVICE_NAME="scion-hub-iap-proxy"

./deploy.sh
```

### Manual Deployment via `gcloud`

```bash
gcloud run deploy scion-hub-iap-proxy \
    --project="my-gcp-project" \
    --region="us-central1" \
    --source="." \
    --set-env-vars="TARGET_URL=http://<INTERNAL_IP>:8080" \
    --network="default" \
    --subnet="default" \
    --vpc-egress="all-traffic" \
    --allow-unauthenticated \
    --port=8080 \
    --timeout=3600
```

## Development and Testing

Run unit tests locally:

```bash
go test -v ./...
```

Run proxy locally against a local backend:

```bash
TARGET_URL="http://localhost:8080" PORT=9000 go run .
```

## Forwarded headers

The proxy strips `Forwarded` and replaces `X-Forwarded-*` headers before forwarding to the Hub. `X-Forwarded-Host` is set to the incoming host (or pinned in `PROXY_MODE=public`) and `X-Forwarded-For` is set to the immediate peer (or GFE's rightmost client IP in `PROXY_MODE=public` when `TRUST_GFE_XFF=true`).

For `X-Forwarded-Proto`: when the proxy terminates TLS itself it always reports `https`. On Cloud Run, Google Front End (GFE) terminates TLS before the container and sets a single `X-Forwarded-Proto` header (`https` for HTTPS requests). With `TRUST_GFE_PROTO=true` (the default), a single valid `http` or `https` value from GFE is forwarded so the Hub generates `https://` external transfer URLs when the proxy subnet is in `server.trusted_proxies`; multiple headers, comma-separated lists, or other schemes are rejected and fall back to `http`. Set `TRUST_GFE_PROTO=false` when running outside Cloud Run without a trusted TLS-terminating front end.

With the default `PRESERVE_HOST=false`, outbound `Host` is rewritten to `TARGET_URL` while the external host is carried in `X-Forwarded-Host`. To ensure the Hub emits public transfer URLs instead of private target IPs, either list the Cloud Run Direct VPC Egress subnet in Hub `server.trusted_proxies` or set `PRESERVE_HOST=true` together with `server.hub.public_url` (noting that against strict TLS/HTTP2 upstreams, SNI remains the `TARGET_URL` host).
