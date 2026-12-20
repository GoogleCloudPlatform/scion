# Developer Hub — GCE Demo Deployment

> **Note:** The directory is still named `scripts/starter-hub/` for backward
> compatibility. The deployment tier is now called **Developer Hub**.

Scripts for provisioning and operating a Scion Hub on a Google Compute Engine VM.
This tier builds from source, uses GCS for storage, and GCP Secret Manager for
secrets. For a simpler binary-based deployment, see the
[Single-Node VM](../../docs/deploy/single-node-vm.md) tier.

## Prerequisites

- Google Cloud SDK (`gcloud`) authenticated with a project
- A registered domain with DNS delegated to Cloud DNS (see `gce-certs.sh`)
- **Do not use `scion` as an SSH or OS Login username** on the Hub VM. On GCE, an SSH or OS Login user named `scion` collides with the `scion` hub service account and causes the Compute Engine guest agent to add `scion` to `google-sudoers` (passwordless root). `gce-demo-provision.sh` sets `block-project-ssh-keys=TRUE` on the VM, the SSH scripts refuse when the effective SSH user is `scion` (set `SSH_USER` to another username if your local user is `scion`), and `gce-demo-setup-repo.sh` refuses to proceed if `scion` is already in `google-sudoers`.

## Configuration

All scripts source `hub-config.sh`, which derives resource names, domains, and
file paths from two primary variables:

| Variable | Default | Purpose |
|----------|---------|---------|
| `HUB_NAME` | `demo` | Deployment name — drives GCE instance, SA, firewall rule, cluster, and DNS names |
| `BASE_DOMAIN` | `scion-ai.dev` | Root domain — combined with `HUB_NAME` to form `hub.<name>.<base>` |
| `ENABLE_GKE` | `false` | Set to `true` to provision a GKE cluster, grant `container.admin`, configure credentials, and use Kubernetes as the default runtime. |
| `REGION` | `us-central1` | GCP region for GKE and resource locations |
| `ZONE` | `us-central1-a` | GCP zone for the GCE VM instance |
| `SSH_USER` | *(local user)* | Optional SSH username for `gcloud compute ssh`/`scp`. Must not be `scion` (set this when running from a workstation or container whose local user is `scion`). |
| `MACHINE_TYPE` | *(derived)* | Compute machine type to use (overrides `SIZE_CHOICE`) |
| `CERT_EMAIL` | *(none, required)* | Contact address Let's Encrypt uses for certificate notices, for example `admin@example.com`. `gce-certs.sh` and `gce-demo-deploy.sh` stop with an error if it is empty (unless `SKIP_TLS=true`). |
| `DNS_ZONE_DESCRIPTION` | `Scion Hub zone for <CERT_DOMAIN>` | Description `gce-certs.sh` sets on a new Cloud DNS zone |
| `SKIP_TLS` | `false` | Set to `true` for a Hub behind an upstream TLS terminator: `gce-demo-deploy.sh` skips `gce-certs.sh`, and `gce-start-hub.sh` skips the Caddy/TLS step (same as `--no-tls`). The base URL that takes effect (a `SCION_SERVER_BASE_URL` in `hub.env`, which must agree with `HUB_BASE_URL` if both are set, else `HUB_BASE_URL`) must then be the terminator's `https://` URL: both scripts stop before provisioning or uploading anything otherwise, because the Hub refuses to start with an `http` base URL on a non-loopback listener. Nothing creates a DNS record in this mode. |
| `SKIP_PLUGINS` | `false` | Set to `true` to skip building and installing broker plugin binaries (`scion-plugin-*`) in `gce-start-hub.sh` (same as `--no-plugins`). |
| `HUB_BASE_URL` | `https://<HUB_DOMAIN>`; with `SKIP_TLS=true`, required (`https://`) unless `hub.env` sets an `https://` `SCION_SERVER_BASE_URL` | Base URL `gce-start-hub.sh --full` writes into the systemd unit as `SCION_SERVER_BASE_URL`. A `SCION_SERVER_BASE_URL` in `hub.env` takes precedence. Behind an upstream TLS terminator, use the `https://` URL that clients use. |
| `HEALTH_CHECK_INSECURE` | `false` | Set to `true` to skip TLS certificate verification in the final HTTPS health check (same as `--insecure-health-check`). Only for a self-signed or test certificate. |

To stand up a second hub (e.g., "staging"):

```bash
export HUB_NAME=staging
# All scripts now target scion-staging, hub.staging.scion-ai.dev, etc.
```

Any derived variable can also be overridden individually via the environment.
See `hub-config.sh` for the full list.

## Environment Setup

1. Copy the sample env file and fill in your values:

   ```bash
   mkdir -p .scratch
   cp scripts/starter-hub/hub.env.sample .scratch/hub-demo.env
   # Edit .scratch/hub-demo.env with your secrets
   # For a second hub: cp hub.env.sample .scratch/hub-staging.env
   ```

2. Configure OAuth credentials for Google and/or GitHub. See the
   [Authentication & Identity docs](https://scion-ai.dev/hub-admin/auth/)
   for how to create OAuth client IDs and secrets for both web and CLI flows.

## Initial Provision (one-time)

Run the all-in-one deploy script from the repo root:

```bash
./scripts/starter-hub/gce-demo-deploy.sh
```

This runs six steps in sequence:

| Step | Script | What it does |
|------|--------|-------------|
| 0 | `gce-demo-preflight.sh` | Validates local tools, env file, GCP auth, APIs, IAM permissions, and DNS readiness |
| 1 | `gce-demo-provision.sh` | Creates GCE VM, service account, firewall rules, and (optionally) a GKE cluster |
| 2 | `gce-demo-telemetry-sa.sh` | Creates a least-privilege GCP service account for agent telemetry export |
| 3 | `gce-demo-setup-repo.sh` | Clones the repo on the VM |
| 4 | `gce-certs.sh` | Cloud DNS zone + Let's Encrypt wildcard certificates |
| 5 | `gce-start-hub.sh --full` | Uploads config, builds the `scion` binary, broker plugins (`scion-plugin-*`), and web assets, installs Caddy + systemd, and starts the hub |

You can also run the preflight check standalone to verify prerequisites
without provisioning anything:

```bash
./scripts/starter-hub/gce-demo-preflight.sh
```

## Redeploying / Restarting

To push the latest code and restart the hub (fast path — no config changes; rebuilds web assets, `scion`, and broker plugins):

```bash
./scripts/starter-hub/gce-start-hub.sh
```

Pass `--no-plugins` (or set `SKIP_PLUGINS=true`) to skip rebuilding broker plugins during fast iteration. Note that if a user-level plugin binary exists at `/home/scion/.scion/plugins/broker/scion-plugin-<name>` (for example from an in-app plugin update), Hub plugin discovery loads it in preference to `/usr/local/bin/scion-plugin-<name>`; `gce-start-hub.sh` prints a warning when it detects a shadowing file.

To also re-upload config files, update systemd/Caddy, and refresh GKE credentials:

```bash
./scripts/starter-hub/gce-start-hub.sh --full
```

On `--full` updates (without `--reset-db`), `merge-settings.py` merges the
generated `settings.yaml` into any existing `/home/scion/.scion/settings.yaml`
so operator-managed sections (`server.plugins`, `server.message_broker`,
`plugins`) survive; YAML comments are not preserved across the merge round-trip
(key order is kept).

`scion-hub.service` always runs as `User=scion` and must never run as root.
`gce-start-hub.sh --full` installs `/usr/local/libexec/scion/scion-install-rebuild.sh`
(root-owned, `0755`) and scopes `/etc/sudoers.d/scion-rebuild-server` to that
helper plus `systemctl restart scion-hub`; the helper verifies that
`/home/scion/scion/scion.rebuild` is a regular, non-symlink file owned by
`scion` before installing it to `/usr/local/bin/scion`.

Behind an upstream TLS terminator, skip the Caddy/TLS step (no Caddyfile, no
Caddy install, no HTTPS health check) and give the terminator's `https://` URL;
the script stops without it, because the Hub refuses an `http` base URL on a
non-loopback listener:

```bash
HUB_BASE_URL=https://hub.example.com ./scripts/starter-hub/gce-start-hub.sh --full --no-tls
```

The final health check verifies the TLS certificate of `https://<HUB_DOMAIN>`.
For a self-signed or test certificate only, add `--insecure-health-check`.
Run `gce-start-hub.sh --help` for all options.

To wipe the hub database on restart:

```bash
./scripts/starter-hub/gce-start-hub.sh --reset-db
```

## Installed File Ownership and Permissions

`gce-start-hub.sh` installs system files with `install -o root -g root -m` so
none of them are writable by the `scion` service user or the operator's login
user:

- `/usr/local/bin/scion` and `/usr/local/bin/scion-plugin-*`: `root:root`, mode `0755`
- `/etc/systemd/system/scion-hub.service`: `root:root`, mode `0644`
- `/etc/sudoers.d/scion-rebuild-server`: `root:root`, mode `0440`

Before starting `scion-hub`, `gce-start-hub.sh` repairs any drifted ownership
or mode on `/etc/systemd/system/scion-hub.service` in place, then runs
`check-install-perms.sh` on the VM and refuses to continue if any of those
files, any command or destination path in the sudoers rules
(`/usr/bin/install`, `/usr/bin/systemctl`, `/usr/local/bin/scion`), or any of
their parent directories up to `/` is not root-owned or is group- or
world-writable. You can also run the check manually on the VM:

```bash
sudo bash /home/scion/scion/scripts/starter-hub/check-install-perms.sh --require-sudoers
```

## Certificate renewal

certbot renews the certificate through `certbot.timer`. Caddy reads the
certificate only when it starts or reloads. `gce-certs.sh` therefore runs
`fix-tls-rotation.sh` on the VM, which installs a certbot deploy hook that
reloads Caddy after each renewal. To repair a hub set up before this change,
copy the script to the VM and run it with `sudo`. Use `--check` (read-only)
and `--dry-run` first, then run it without a flag. The script always
installs its own hook; another hook that also reloads Caddy is reported as
a note (a double reload is harmless), and you may move it aside yourself.
A non-zero exit from the script stops `gce-certs.sh`. See *Certificate renewal* in
`docs-site/src/content/docs/hosted/single-node/hub-setup-gce.md`.

## Tests

`tests/run.sh` runs the script tests against stub `gcloud`, `curl`, and
`sleep` commands, and runs `fix-tls-rotation.sh` against a fake root with stub
`systemctl`, `certbot`, `caddy`, `runuser`, `id`, and `openssl s_client`
(`tests/lib-tls`). It
never contacts GCP and needs bash, openssl, and `python3` with `PyYAML`:

```bash
./scripts/starter-hub/tests/run.sh
```

## Teardown

```bash
./scripts/starter-hub/gce-demo-provision.sh delete
```

This removes the VM, service account, firewall rules, GKE cluster (if created), and
the telemetry service account.

## Script Reference

| Script | Purpose |
|--------|---------|
| `gce-demo-deploy.sh` | All-in-one initial deployment (runs preflight then the five scripts below) |
| `gce-demo-preflight.sh` | Preflight validation — checks tools, env file, GCP auth/APIs/IAM, and DNS before deploying |
| `gce-demo-provision.sh` | Provision/delete GCE VM and GCP resources |
| `gce-demo-cluster.sh` | Create/delete GKE Autopilot cluster for agent workloads |
| `gce-demo-setup-repo.sh` | Clone the repo on the VM |
| `gce-demo-telemetry-sa.sh` | Telemetry service account and key management |
| `gce-start-hub.sh` | Build, deploy, and restart the hub service |
| `scion-install-rebuild.sh` | Root-owned helper installed at `/usr/local/libexec/scion/scion-install-rebuild.sh` that validates `/home/scion/scion/scion.rebuild` is a regular, non-symlink file owned by `scion` before installing it to `/usr/local/bin/scion` |
| `check-install-perms.sh` | Verify ownership and permissions of installed `scion` and `scion-plugin-*` binaries, systemd unit, sudoers drop-in, sudoers command and destination paths, and parent directories |
| `gce-certs.sh` | Cloud DNS setup and Let's Encrypt wildcard certificates |
| `gce-demo-cloud-init.yaml` | Cloud-init config installed on the VM at provision time |
| `gce-setup-nats.sh` | *(Archived)* Standalone NATS server setup — superseded by in-process events |
| `hub-config.sh` | Shared configuration — all scripts source this for parameterized naming |
| `hub.env.sample` | Template for the environment file (copy to `.scratch/hub-<name>.env`) |
