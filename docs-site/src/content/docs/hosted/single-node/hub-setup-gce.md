---
title: Hub Setup on GCE
description: Deploy a Scion Hub on a Google Compute Engine VM using the Developer Hub scripts or the binary-release single-node VM script.
---

## Overview

The quickest path to a deployed Scion Hub that builds from source is a single Google Compute Engine VM using the Developer Hub scripts in `scripts/starter-hub/`. These scripts automate VM provisioning, repository setup, TLS configuration, and Hub startup.

## Prerequisites

- A **GCP project** with billing enabled.
- The **gcloud CLI** installed and configured (`gcloud auth login`, project set).
- A **domain name** whose DNS is delegated to Cloud DNS. The default path obtains a wildcard certificate for it through a DNS-01 challenge. Without a public domain, follow [Internal Deployments (BYO TLS)](#internal-deployments-byo-tls) instead.

:::caution[Never use `scion` as an SSH or OS Login username]
The Hub runs as the `scion` Unix service user. On GCE, connecting via SSH or OS Login as `scion` (or having a `scion` key in project or instance SSH metadata) causes the Compute Engine guest agent to add `scion` to `google-sudoers`, granting passwordless root.

- `gce-demo-provision.sh` sets `block-project-ssh-keys=TRUE` on newly created VMs.
- If your local username is `scion` (for example inside a container), set `export SSH_USER=<other-user>` before running the starter scripts; the scripts refuse to connect as `scion`.
- `gce-demo-setup-repo.sh` checks `scion`'s group memberships on the VM and refuses to continue if `scion` is in `google-sudoers`.
:::

## Configuration

Every script sources `scripts/starter-hub/hub-config.sh`. That file generates nothing. It is a shared set of shell variables that sets resource names, domains, and file paths from `HUB_NAME` (default `demo`) and `BASE_DOMAIN` (default `scion-ai.dev`). Set those, and any other variable listed in `hub-config.sh`, such as `REGION` or `ZONE`, in your environment before you run a script. Set `CERT_EMAIL` in your environment to your own address; Let's Encrypt uses it for certificate notices. It has no default, and `gce-certs.sh` and `gce-demo-deploy.sh` stop with an error before changing anything if it is not set:

```bash
export HUB_NAME=demo
export BASE_DOMAIN=example.com    # the Hub is served at hub.demo.example.com
export CERT_EMAIL=admin@example.com
```

Then create the Hub environment file, which `gce-start-hub.sh --full` uploads to the VM as `hub.env`:

```bash
mkdir -p .scratch
cp scripts/starter-hub/hub.env.sample .scratch/hub-${HUB_NAME}.env
# Edit .scratch/hub-<name>.env with your values
```

:::caution[Choose who can sign in before you expose the Hub]
The default user access mode is `open`. Once OAuth is configured, any account that the identity provider accepts can sign in and gets an account with the default role (`member`). Before the Hub is reachable by others, restrict sign-in in `hub.env`:

- `SCION_SEED_SERVER_AUTH_AUTHORIZEDDOMAINS=example.com` allows only accounts from the listed domains.
- `SCION_SEED_SERVER_AUTH_USERACCESSMODE=invite_only` allows only invited or existing users (`domain_restricted` is the other non-default mode).

These set `server.auth.authorized_domains` and `server.auth.user_access_mode`. See [Who can sign in](/scion/hosted/single-node/auth/#who-can-sign-in-user-access-mode).
:::

### Public unauthenticated ingress (optional)

When fronting a GCE starter Hub with IAP (for example via `extras/cloudrun-iap-proxy/`), you can expose session-less webhooks, OIDC discovery/JWKS, and health probes on a separate non-IAP hostname without opening another port on the VM. Export these variables on the deploy workstation before running `gce-start-hub.sh --full`:

```bash
export HUB_PUBLIC_INGRESS_URL=https://public.example.com
export HUB_TRUSTED_PROXIES=10.128.0.0/20          # Cloud Run Direct VPC Egress subnet (comma-separated)
# Optional narrowing (health, oidc, webhooks):
# export HUB_PUBLIC_INGRESS_DISABLED_CATEGORIES=oidc
```

Enable the `hub.public_ingress` experiment (`SCION_SEED_SERVER_HUB_EXPERIMENTS=hub.public_ingress=true` in `hub.env` for a fresh database, or `scion hub experiments enable hub.public_ingress` on an existing Hub) and restart the Hub **before** deploying the companion Cloud Run public proxy (which immediately exposes a public `--no-iap --allow-unauthenticated` `*.run.app` URL targeting the Hub's internal `:8080` address):

```bash
TARGET_URL="http://<HUB_INTERNAL_IP>:8080" \
PUBLIC_HOST="public.example.com" \
PROJECT_ID="<PROJECT_ID>" \
REGION="<REGION>" \
./extras/cloudrun-iap-proxy/deploy-public.sh
```

After deploying, verify confinement (`curl -sI https://public.example.com/api/v1/agents | head -n 1` must return `404`). When turning public ingress off, delete or disable the public proxy service and DNS record **before** disabling `hub.public_ingress` or clearing `server.hub.public_ingress.url`.

See [Proxy Auth (Google IAP) — Public unauthenticated ingress](/scion/hosted/ha/auth-proxy-iap/#public-unauthenticated-ingress-webhooks-oidc-health-probes) for the allowlist, security model, and `server.oidc.issuer_url` guidance.

## Deploy

Run all scripts from the repository root.

### All-in-one (recommended)

```bash
./scripts/starter-hub/gce-demo-deploy.sh
```

`gce-demo-deploy.sh` runs every step below in order, so for a first deployment it is the only command you need. Running the individual scripts afterwards repeats the same work.

### Individual steps

Run these one at a time instead of `gce-demo-deploy.sh` when you need to skip or re-run a single step, for example on an [internal deployment](#internal-deployments-byo-tls). Each script is what `gce-demo-deploy.sh` runs at that step.

| Step | Script | What it does |
|------|--------|--------------|
| 0 | `gce-demo-preflight.sh` | Checks local tools, the env file, GCP auth, APIs, IAM permissions, and DNS readiness. It changes nothing. |
| 1 | `gce-demo-provision.sh` | Creates the GCE VM, its service account, a firewall rule for tcp:80 and tcp:443, and, when `ENABLE_GKE=true`, a GKE cluster. |
| 2 | `gce-demo-telemetry-sa.sh` | Creates a service account for agent telemetry export. |
| 3 | `gce-demo-setup-repo.sh` | Clones the Scion repository on the VM. |
| 4 | `gce-certs.sh` | Creates the Cloud DNS managed zone if it is missing, points an A record for the Hub domain at the VM's external IP, and runs certbot on the VM to get a Let's Encrypt wildcard certificate (`*.<CERT_DOMAIN>`) through a DNS-01 challenge. It then runs `fix-tls-rotation.sh` on the VM so that renewed certificates reach Caddy (see [Certificate renewal](#certificate-renewal)). It does not install Caddy or write its configuration. |
| 5 | `gce-start-hub.sh --full` | Uploads `hub.env`, writes `settings.yaml` and the systemd unit, installs Caddy, writes a Caddyfile that serves the certbot certificate from step 4 and proxies to the Hub on port 8080, builds the web assets, the `scion` binary, and the broker plugin binaries (`scion-plugin-*`) on the VM, and starts the Hub. |

The `settings.yaml` that step 5 writes turns on telemetry export and sets `telemetry.cloud.gcp_project_id` to the deployment project (`PROJECT_ID`), so the metrics dashboard in the web UI queries Cloud Monitoring in that project. Step 1 grants the VM's service account `roles/monitoring.viewer` so the Hub can read those metrics. A Hub deployed before this setting existed picks it up at the next `gce-start-hub.sh --full`; re-run `gce-demo-provision.sh` first so the VM's service account has `roles/monitoring.viewer`. See [Metrics & OpenTelemetry](/scion/hosted/single-node/metrics/) for the `telemetry` settings.

The same `settings.yaml` sets `image_registry`, the registry the Hub's runtime broker pulls agent images from. Without a registry the broker refuses to start, and so does the Hub. The value is `localhost/scion`, the VM's local image store (the value the [single-node VM deploy script](https://github.com/GoogleCloudPlatform/scion/blob/main/scripts/single-node-vm/deploy.sh) uses), or `IMAGE_REGISTRY` if you set it when running `gce-start-hub.sh --full`. `SCION_IMAGE_REGISTRY` in `hub.env` takes precedence over `settings.yaml`.

The starter scripts do not build agent images, so agents cannot start until the images exist. Either build them on the VM, from the repository checkout (see [`image-build/README.md`](https://github.com/GoogleCloudPlatform/scion/blob/main/image-build/README.md)):

```bash
sudo bash image-build/scripts/build-images.sh --builder local-docker --registry localhost/scion --target all
```

`--target all` also builds the Hub image and every catalog harness. To build less, build `core-base`, then `scion-base`, then `harnesses` or a single harness step ID such as `scion-claude`, with the same `--builder` and `--registry` flags.

or set `SCION_IMAGE_REGISTRY` in `hub.env` to a registry that already holds the images. With `ENABLE_GKE=true`, GKE nodes cannot pull from the VM's local store, so `gce-demo-preflight.sh` and `gce-start-hub.sh --full` refuse a loopback registry (`localhost`, `127.*`, `0.0.0.0` or `::1`, with or without a port). Set `SCION_IMAGE_REGISTRY` or `IMAGE_REGISTRY` to a registry the cluster can pull from.

:::note[Internal or private deployments]
If your VM has no external IP, or TLS is terminated upstream by a load balancer, reverse proxy, or similar appliance, skip step 4 and see [Internal Deployments (BYO TLS)](#internal-deployments-byo-tls) below.
:::

### Updating a running Hub

```bash
./scripts/starter-hub/gce-start-hub.sh
```

Without `--full`, `gce-start-hub.sh` only pulls the latest code on the VM, rebuilds the web assets, `scion`, and broker plugins (pass `--no-plugins` or set `SKIP_PLUGINS=true` to skip broker plugins), restarts the Hub, and checks its health. If a user-level plugin binary exists at `/home/scion/.scion/plugins/broker/scion-plugin-<name>` (for example from an in-app plugin update), Hub plugin discovery loads it in preference to `/usr/local/bin/scion-plugin-<name>`; `gce-start-hub.sh` warns when a shadowing file is present so you can remove or update it. Add `--full` again when you change `hub.env` or the generated configuration. When `/home/scion/.scion/settings.yaml` already exists on the VM, `gce-start-hub.sh --full` merges its generated settings into the existing file (`scripts/starter-hub/merge-settings.py`), preserving operator-owned plugin and message-broker sections (`server.plugins`, `server.message_broker`, and top-level `plugins`) and aborting without overwriting if the existing file cannot be parsed as YAML.

The `scion-hub.service` unit runs as `User=scion` and must never run as root. For in-place rebuilds and updates, `gce-start-hub.sh --full` installs a root-owned helper (`/usr/local/libexec/scion/scion-install-rebuild.sh`) and limits `/etc/sudoers.d/scion-rebuild-server` to that helper and `systemctl restart scion-hub`; the helper validates that `/home/scion/scion/scion.rebuild` is a regular, non-symlink file owned by `scion` before replacing `/usr/local/bin/scion`.

The final health check requests `https://<HUB_DOMAIN>/healthz` and verifies the TLS certificate, so it fails if the certificate is missing or not valid. For a self-signed or test certificate only, add `--insecure-health-check` (or set `HEALTH_CHECK_INSECURE=true`); the script then prints a warning that the certificate was not verified.

### Installed file ownership and permissions

`gce-start-hub.sh` installs `/usr/local/bin/scion` and `/usr/local/bin/scion-plugin-*` (`0755`), `/etc/systemd/system/scion-hub.service` (`0644`), and `/etc/sudoers.d/scion-rebuild-server` (`0440`) as `root:root` using `install -o root -g root -m` rather than `mv`, so neither the `scion` service user nor the operator login user owns or can modify them. On every run (including fast deploys without `--full`), it also repairs drifted ownership or mode on an existing `/etc/systemd/system/scion-hub.service` in place before verifying.

Before starting the `scion-hub` service, `gce-start-hub.sh` runs `scripts/starter-hub/check-install-perms.sh` on the VM and refuses to continue unless:

- `/usr/local/bin/scion` (`0755`), any installed `/usr/local/bin/scion-plugin-*` binaries (`0755`), `/etc/systemd/system/scion-hub.service` (`0644`), and `/etc/sudoers.d/scion-rebuild-server` (`0440`, required on `--full` runs and checked if present on fast runs) are regular files owned by `root:root` with those exact modes.
- Every command and destination path in the sudoers rules (`/usr/bin/install`, `/usr/bin/systemctl`, `/usr/local/bin/scion`, and any command paths listed in `/etc/sudoers.d/scion-rebuild-server`) and every parent directory up to `/` is root-owned and neither group- nor world-writable.

If the check fails (for example, if `/usr/local/bin` is group-writable), fix the reported ownership or mode on the VM and re-run `gce-start-hub.sh`.

### Certificate renewal

Caddy serves the certbot files in `/etc/letsencrypt/live/<CERT_DOMAIN>/` (the `tls` line of the Caddyfile that `gce-start-hub.sh --full` writes). It reads them only when it starts or reloads. certbot renews the files on disk twice a day through `certbot.timer`, from 30 days before expiry. Unless Caddy reloads afterwards, it keeps serving the old certificate until that certificate expires.

`gce-certs.sh` therefore runs `scripts/starter-hub/fix-tls-rotation.sh` on the VM. That installs the certbot deploy hook `/etc/letsencrypt/renewal-hooks/deploy/scion-reload-caddy.sh`. certbot runs it only after a successful renewal. The hook gives Caddy's group read access to the files the live links now point to, then reloads Caddy. If a permission step fails, the hook prints a warning and still reloads. If the reload itself fails, the hook prints `scion-reload-caddy: ERROR: reload failed (...)` and exits 1, so certbot logs the hook failure in `/var/log/letsencrypt/letsencrypt.log`. The Hub is not restarted. The script also enables `certbot.timer`. If the script finds a problem it cannot fix, it exits non-zero, and `gce-certs.sh` stops at that step. Run the script with `--check` on the VM to see the problem, fix it, then re-run `gce-certs.sh`.

#### Repairing an existing Hub

Hubs set up before this change may have no working hook. They then keep serving an expired certificate after a renewal. Copy the script to your home directory on the VM, and look at what it would change before it changes anything. Replace `<INSTANCE_NAME>` and `<ZONE>` with your values from `hub-config.sh`:

```bash
gcloud compute scp scripts/starter-hub/fix-tls-rotation.sh <INSTANCE_NAME>:fix-tls-rotation.sh --zone=<ZONE>
gcloud compute ssh <INSTANCE_NAME> --zone=<ZONE> --command='sudo bash ~/fix-tls-rotation.sh --check'
gcloud compute ssh <INSTANCE_NAME> --zone=<ZONE> --command='sudo bash ~/fix-tls-rotation.sh --dry-run'
gcloud compute ssh <INSTANCE_NAME> --zone=<ZONE> --command='sudo bash ~/fix-tls-rotation.sh'
```

- `--check` changes nothing. It reports the following, and exits 1 if something needs fixing:
  - The serial and expiry date (`notAfter`) of the certificate on disk and of the certificate Caddy serves.
  - The reload hooks it finds and whether the timer is enabled.
  - Whether the user Caddy runs as can read the certificate and key, or which path blocks it.
- `--dry-run` prints each change it would make and changes nothing.
- Without a flag, the script does the following:
  - Installs or updates the deploy hook. It always does, even when another hook seems to reload Caddy already (see below).
  - Removes the inline `renew_hook` that older `gce-certs.sh` versions stored in `/etc/letsencrypt/renewal/<CERT_DOMAIN>.conf`. That hook always failed before it reached the reload. The original file is kept as a `.bak-fix-tls-rotation` backup. The script never prints the content of an inline hook, because it can contain credentials.
  - Enables the timer.
  - Tests, as the user Caddy runs as (`User=` of `caddy.service`, default `caddy`), whether it can read the certificate and key. If it can, nothing is changed. Otherwise the script changes the group or mode only of the paths that block it, and prints each path with its old and new group and mode.
  - Runs `certbot renew` only if the certificate on disk expires within 30 days. `--renew-days` lowers that threshold. It cannot raise it, because certbot only renews within its own `renew_before_expiry` window (30 days by default). If certbot reports that the certificate is not yet due, the script says so and exits 1.
  - Reloads Caddy only if Caddy serves a different certificate from the one on disk. Without `--force`, Caddy skips a reload when the Caddyfile is unchanged, so the script and the hook choose the reload like this:
    - `systemctl reload caddy` when `caddy.service` reloads with `--force`.
    - Otherwise `caddy reload --force`, when `caddy reload --help` lists `--force`.
    - Otherwise `systemctl reload caddy`, with a warning that Caddy may keep the old certificate. The hook then exits 1, so certbot logs a hook failure rather than a silent success. Check the served certificate afterwards; restarting Caddy (not the Hub) makes it re-read the files.

    Caddy running without systemd is reloaded with `caddy reload --force`. If that `caddy` has no `--force`, the hook reports that it cannot force a reload and exits 1. If the reload fails, the hook prints an ERROR. If the reload ran but could not be forced, the hook says it reloaded without `--force` and adds a WARNING. In both cases the hook exits 1, and the script reports a problem ("reloading Caddy failed or could not be forced"), exits 1, and its result line says how many problems remain.
  - Ends with the same report as `--check`.

A second run changes nothing. Re-running `gce-certs.sh` has the same effect.

**An existing reload hook.** Some hubs already have a deploy hook added by hand, for example `/etc/letsencrypt/renewal-hooks/deploy/reload-caddy.sh`, or an inline `renew_hook` that reloads Caddy. The script still installs its own hook, and reports the other hook as a note, by name only:

```text
note:    existing hook reload-caddy.sh also appears to reload Caddy; Caddy will be reloaded twice per renewal, which is harmless; you may move it aside: sudo mv /etc/letsencrypt/renewal-hooks/deploy/reload-caddy.sh /root/reload-caddy.sh.bak
```

The script works out whether another hook "appears to reload Caddy" by reading its commands. It ignores commented-out lines, quoted text and `echo` or `printf` output. It notes separately a `caddy reload` without `--force`, which Caddy skips when the Caddyfile is unchanged. This check only affects the note, never whether the script's own hook is installed. The script never removes other hooks. To keep only the script's hook, move the old hook out of `renewal-hooks/deploy/` yourself, keeping a copy (certbot runs every executable in that directory, so renaming it in place is not enough):

```bash
sudo mv /etc/letsencrypt/renewal-hooks/deploy/reload-caddy.sh /root/reload-caddy.sh.bak
```

#### Checking the served certificate from outside

Compare the serial and expiry date that clients see with the `--check` output. Replace `<HUB_DOMAIN>` with your Hub's domain:

```bash
openssl s_client -connect <HUB_DOMAIN>:443 -servername <HUB_DOMAIN> </dev/null 2>/dev/null \
  | openssl x509 -noout -serial -enddate
```

If the serial differs from the one on disk, Caddy has not reloaded since the last renewal. Run the script to fix this.

## Post-Setup

Once the Hub is running:

1. **Access the Web Dashboard** — Navigate to your domain (or the VM's external IP) in a browser.
2. **Create your first project** — Use the dashboard or `scion project create` from the CLI.
3. **Register a Runtime Broker** — Connect a machine to execute agents. See [Runtime Broker](/scion/hosted/ha/runtime-broker/) for details on registering your local machine or a remote VM.
4. **Import starter templates and launch a coordinator** — Import the [scion-frontiers/agent-team](https://github.com/scion-frontiers/agent-team) templates (`https://github.com/scion-frontiers/agent-team/tree/main/templates`) in **Project Settings → Templates** (or via the CLI) and start a `coordinator` agent to help build out your project. See [Start with an Agent Team](/scion/hosted/user/hosted-user/#start-with-an-agent-team).

For ongoing Hub administration (auth, permissions, observability), see the other guides in the Hub Administration section.

## Binary Release Deployment (single-node VM)

If you don't need to build from source, `scripts/single-node-vm/deploy.sh` stands up a Hub from a published GitHub Release instead. It creates a GCE VM with no public IP that runs the `scion` binary under systemd with embedded SQLite, plus a Cloud Run reverse proxy protected by Identity-Aware Proxy (IAP). The proxy image is built on the VM, pushed to the `cloud-run-source-deploy` Artifact Registry repository, and deployed with `--image`. The deployment does not upload source to Cloud Storage, so it works in organizations whose policies block `storage.googleapis.com`. Re-running the script is idempotent. Building the container images on the VM (`container_images.source: build`) needs release v0.3.0-preview.4 or later. An older release given with `--version` is refused before anything is created, even if the VM already has its images; to keep an older release the VM already runs, re-run without `--version` (it is refused only if its images must be rebuilt), or use `container_images.source: registry`.

**CLI from a workstation.** IAP fronts the proxy URL, so the CLI needs an IAP transport token and a user access token instead of `scion hub auth login`. See [Workstation CLI access](/scion/hosted/ha/auth-proxy-iap/#workstation-cli-access-a-person).

**IAP SSH firewall rule.** The `scion-hub-HUB_NAME-allow-iap-ssh` rule targets only the hub VM's network tag, not every VM on the network. Deployments made before this scoping have an unscoped rule. Re-running `deploy.sh` narrows that rule in place, but only once it confirms the tag is on the hub VM. Any other VM that relied on the old rule for IAP SSH loses that access and needs its own firewall rule.

```bash
./scripts/single-node-vm/deploy.sh                    # interactive wizard
./scripts/single-node-vm/deploy.sh --version v0.5.0   # pin a release
```

The wizard asks for the Hub name, region, machine size, disk size, chat plugins, container image source, admin email, and **update policy**. When you select chat plugins, `deploy.sh` installs their binaries into `/home/scion/.scion/plugins/broker/` and registers each one under `server.plugins.broker` in `settings.yaml` (omitting `server.plugins` when none are selected) so the Hub loads them on startup; plugins without credentials yet log a configure error without blocking Hub startup so you can add tokens afterward.

**Headless installs.** Pass `--config <file>` to pre-answer the wizard from JSON. This is intended for non-interactive and agent-driven installs:

```bash
./scripts/single-node-vm/deploy.sh --config my-deploy-config.json
```

Fields in the file skip their prompt. Missing fields fall back to a prompt when a terminal is attached, or to defaults otherwise. With no terminal, a missing required field makes the script exit with an error rather than hang. See `scripts/single-node-vm/deploy-config.example.json` for every field, including `update_policy` and `release_channel`.

**Vertex AI out of the box.** The script enables the Vertex AI API (`aiplatform.googleapis.com`) and grants the VM service account `roles/aiplatform.user`. It then sets two things so agents can use that service account:

- `default_gcp_identity_mode: passthrough` together with the co-located flat Runtime Broker instance (`server.broker.instances` with `runtime_target.type: docker`) in `settings.yaml`. This is the [hub-default GCP identity](/scion/hosted/ha/permissions/#hub-default-gcp-identity), so new agents on the Hub's co-located Docker Runtime Broker inherit the VM service account unless the create request or project sets a different identity. To turn this off, change the mode to `block` or `assign` in **Admin > Server Config > Agent Defaults**.
- `GOOGLE_CLOUD_PROJECT` (the VM's project) and `GOOGLE_CLOUD_LOCATION` (`global`) as hub-scoped environment variables with injection mode `always`. The script only creates them if they are missing, so a redeploy never overwrites your edits. If this step fails, the script prints a warning and you can set them yourself with `scion hub env set --scope hub`.

Agents on the `antigravity` harness detect the metadata-server identity and select Vertex AI auth without a `gcloud-adc` file, so a fresh Hub runs Vertex AI inference with no manual credential setup.

**Versioned `/opt/scion` layout.** `deploy.sh` installs the binary into a versioned layout owned by the `scion` service user under `/opt/scion`:

- `/opt/scion/releases/<tag>/scion` — the installed release binary
- `/opt/scion/current` and `/opt/scion/previous` — symlinks owned by `scion` pointing to the active and previous release directories
- `/usr/local/bin/scion` — symlink to `/opt/scion/current/scion`
- `scion-hub.service` runs `/opt/scion/current/scion` and `settings.yaml` sets `server.maintenance.install_root: "/opt/scion"`
- a boot-failure guard: `scion-hub.service` has `StartLimitIntervalSec=300`, `StartLimitBurst=5` and `OnFailure=scion-hub-rollback.service`. When a newly installed release keeps crashing on startup, the root oneshot `scion-hub-rollback.service` runs the root-owned `/usr/local/libexec/scion/scion-hub-rollback.sh`, which swaps `current` and `previous`, records the rollback in `/opt/scion/rollback.marker`, and starts the Hub on the previous release. The Maintenance page then reports the update as rolled back. It acts only when the newly switched release has failed at least one restart (counted in `/opt/scion/start-attempts` by an `ExecStartPre=-` helper), and decides from `/opt/scion/update-state.json`: it leaves the Hub stopped when the update was already verified (the crash has another cause), when the new release migrated the database past what the previous release supports, or when the release was switched more than 30 minutes ago. It swaps binaries only and never swaps back; the database is restored by hand from the snapshot. Four residual cases are documented in the full guide's boot-failure guard section: (a) a crash loop right after the previous release used most of systemd's start limit leaves the Hub stopped instead of rolling back; (b) for a target release older than the update-state file and (c) when that file is missing or unreadable, a failed `systemctl stop` within 30 minutes of a switch and after at least two starts is rolled back like a crash loop; (d) the same applies to a stop that lands while the target is still starting up (for example during migrations), when that target predates the guard. Hub releases that include the guard exit 0 when a requested shutdown interrupts startup, so for them such a stop never reaches the guard. Only `deploy.sh` and releases that include the guard write `update-state.json`, so when a release that predates the guard performs an update (for example, updating back up after a downgrade to a pre-guard release), the file still describes the earlier update (if no such file exists yet, the missing-file case applies instead): a crash loop of the newly installed release is then not rolled back automatically. The guard refuses on the mismatch with the links and leaves the Hub stopped (it never swaps to a wrong release) until the next update by a guard-aware release (or the next `deploy.sh` switch) rewrites the file; restore by hand as described in the full guide's "Restoring after a failed update" section.

**Automatic updates.** The script writes a `server.maintenance` section with `deployment_tier: binary`, so the Hub checks GitHub Releases on a schedule. `update_policy` defaults to `notify` (shows an update banner in the admin UI, where an admin applies or dismisses it); set `auto` for unattended daily installation (default `04:00` UTC window) or `disabled` to turn off scheduled checks and lock automatic updates off. Administrators can also toggle daily automatic updates and choose the UTC hour from **Admin → Maintenance** without restarting, unless `update_policy: disabled` is set explicitly. The release channel defaults to `nightly` unless you set it. When an update runs (`update-binary` with a `target_version`, or scheduled daily auto-update), the Hub runs an installer preflight, resolves pinned GitHub release asset URLs, verifies per-asset SHA256 checksums against `SHA256SUMS` and the binary's `version` output, switches the `current`/`previous` symlinks atomically, and exits so systemd restarts it on the new binary. Pending updates are reconciled at boot and reported via `GET /api/v1/admin/maintenance/update-status`. See [Daily Automatic Release Updates](/scion/hosted/single-node/hub-server/#daily-automatic-release-updates) and [Maintenance (`server.maintenance`)](/scion/reference/server-config/#maintenance-servermaintenance) for details.

**Verified downloads.** Releases publish a `SHA256SUMS` file. `deploy.sh` checks that the chosen release has one before creating any GCP resources, and verifies the `scion` binary and chat plugins against it before installing them. The Hub's automatic updater also verifies downloads and refuses to install a release that has no `SHA256SUMS` file. To deploy an older release built before checksums were published, set `ALLOW_UNVERIFIED_RELEASE=true` when running `deploy.sh`.

**Converting an existing VM (`migrate-layout`).** Single-node VMs deployed before the `/opt/scion` layout (which had no repository path and relied on blanket `sudo` for updates) now report self-update as `unsupported`. Convert an existing VM in place with:

```bash
./scripts/single-node-vm/deploy.sh migrate-layout [--config my-deploy-config.json] [--update-policy notify|auto|disabled]
```

`migrate-layout` moves the installed binary into `/opt/scion/releases/<version>/scion`, creates the `current` and `/usr/local/bin/scion` symlinks, updates `settings.yaml` (setting `install_root: "/opt/scion"` and rewriting `update_policy: "auto"` to `"notify"` unless `auto` was explicitly requested), installs the boot-failure guard, re-renders `scion-hub.service`, and restarts the Hub. Re-run it on a VM converted before the guard existed to add the guard.

**Optional GKE runtime (hybrid tier).** Set `gke_target.name` and `gke_target.location` in the config file to attach an existing GKE cluster as a second, Kubernetes-based runtime alongside the VM's co-located Docker broker. The script also serves an NFS export from the VM and creates a PersistentVolumeClaim in the cluster, so agents on both runtimes share the same project [shared directories](/scion/reference/server-config/#shared-directory-storage-servershared_dir_storage) (see the hybrid tier guide for moving such a deployment to `server.project_storage`). The tier is off by default. The script attaches to the cluster but never creates or deletes it, and the cluster must be in the same project. With the tier enabled, `container_images.source: build` is refused (GKE nodes cannot pull from the VM's local Docker store), and `user_access_mode` must be `invite_only` (the default) or `domain_restricted`. See [`docs/deploy/hybrid-tier.md`](https://github.com/GoogleCloudPlatform/scion/blob/main/docs/deploy/hybrid-tier.md) for the full field list and teardown behavior.

The Hub snapshots its SQLite database (`VACUUM INTO`, requiring at least 2× the database size in free disk space) and `settings.yaml` into `/opt/scion/snapshots/` before every update and keeps the five most recent snapshots. Installing an older release than the running one is supported on SQLite down to the [downgrade floor](/scion/reference/hub-upgrade-rollback/#what-a-newer-build-rewrites-one-way) (defined by `pkg/version.DowngradeFloor` and reported as `downgrade.floor` by `GET /api/v1/admin/maintenance/update-status`) and requires explicit confirmation (`confirm_downgrade` matching the resolved target tag in the API, or the downgrade confirmation dialog on the Maintenance page). To return to the state before an update (stop the Hub, copy the snapshot over the database, copy the settings back if needed, point `current` at the earlier release, start the Hub), follow [Restoring after a failed update](https://github.com/GoogleCloudPlatform/scion/blob/main/docs/deploy/single-node-vm.md#restoring-after-a-failed-update) in the full guide. When running a co-located Runtime Broker on the same VM, place the SQLite database on a separate disk or volume from agent workspaces and build caches; see [SQLite (Default)](/scion/hosted/single-node/hub-server/#sqlite-default).

For the full guide, including architecture, access patterns, and troubleshooting, see [`docs/deploy/single-node-vm.md`](https://github.com/GoogleCloudPlatform/scion/blob/main/docs/deploy/single-node-vm.md). Teardown (`deploy.sh --delete`) removes the Hub service account's project-level IAM role bindings (and any `deleted:serviceAccount:...?uid=` tombstones for those roles) before deleting the service account so re-deploying with the same name starts with a clean IAM policy. If an AI agent is running the deployment for you, point it at the step-by-step [agent deployment runbook](https://github.com/GoogleCloudPlatform/scion/blob/main/docs/deploy/agent-runbook-single-node-vm.md). The runbook covers GCP preflight checks, the questions to ask the user, config file generation, and troubleshooting.

Deploying into a GCP organization with a security-hardening baseline (no default network, Shielded VM required, etc.)? See [Deploy on a VM (Hardened Org)](/scion/hosted/single-node/hub-setup-gce-hardened-org/) for the one manual prerequisite and what the script already handles for you.

## Internal Deployments (BYO TLS)

The steps above assume a public-facing VM with an external IP and public DNS. If your VM is internal-only — for example, on a private VPC with no external IP — the Hub works identically, but TLS must be provided by you or terminated upstream.

### What to skip

| Step | Script | Skip? |
|------|--------|-------|
| 1. Provision the VM | `gce-demo-provision.sh` | **No** — run the script as-is. It creates firewall rules for inbound HTTP/HTTPS (tcp:80, tcp:443) that are unnecessary if the VM is not publicly reachable; you can remove them afterward or let your network team manage internal firewall rules instead. |
| 4. DNS and certificates | `gce-certs.sh` | **Yes** — this script fetches the VM's external IP, creates public Cloud DNS records, and obtains Let's Encrypt certificates via DNS challenge. All of this requires a public IP and will fail without one. |

Steps 0, 2, and 3 work without modification. Step 5 needs a certificate and key at `/etc/letsencrypt/live/<CERT_DOMAIN>/fullchain.pem` and `privkey.pem`. The directory `/etc/letsencrypt/archive` must also exist; it may be empty. When `/etc/letsencrypt/live` exists, `gce-start-hub.sh --full` runs `chown -R` and `chmod -R` on both `live` and `archive` to give group `caddy` read access. The remote commands run under `set -euo pipefail`, so a missing `archive` directory stops the run before the Hub starts. The script then installs a Caddyfile that points at the certificate files and restarts Caddy when the Caddyfile changes; if the files are missing at that point, Caddy fails to start and the script stops before it starts the Hub.

To skip the Caddy/TLS step entirely, for example when TLS is terminated upstream ([Option B](#tls-options)), run `gce-start-hub.sh --full --no-tls` or set `SKIP_TLS=true`. The script then writes no Caddyfile, does not install or restart Caddy, and skips the final HTTPS health check; the health check on the VM still runs. In this mode the base URL that takes effect must be the `https://` URL of the upstream TLS terminator: a `SCION_SERVER_BASE_URL` in `hub.env` if it sets one (it overrides the unit's value, so if `HUB_BASE_URL` is also set the two must agree), else `HUB_BASE_URL`, which the systemd unit writes as `SCION_SERVER_BASE_URL`. `gce-start-hub.sh` and `gce-demo-deploy.sh` stop before provisioning or uploading anything otherwise: the Hub listens on `0.0.0.0:8080` without Caddy, and it refuses to start with an `http` base URL on a non-loopback listener (see [Web Base URL](/scion/reference/server-config/#web-base-url)). A Hub reached directly over `http://` on port 8080 is no longer supported. With `SKIP_TLS=true`, `gce-demo-deploy.sh` also skips step 4 and does not require `CERT_EMAIL`, so you can use the all-in-one script. Because step 4 is what creates the DNS record, nothing creates one in this mode: the terminator's name must resolve through your own DNS. Without it, run the [individual steps](#individual-steps) and skip step 4.

### Set `SCION_SERVER_BASE_URL`

The Hub uses `SCION_SERVER_BASE_URL` to construct OAuth redirect URIs and set the session cookie's `Secure` flag. When step 4 is skipped, you must set this variable yourself. It also serves as the fallback public URL when no `server.hub.public_url` is saved in the settings database (see [Hub Endpoint Resolution](/scion/reference/server-config/#hub-endpoint-resolution)).

In your `hub.env` file (see `scripts/starter-hub/hub.env.sample`):

```bash
# The URL that browsers and agents use to reach the Hub.
# Must include the scheme (https://) — the Hub derives cookie
# security from the URL scheme.
SCION_SERVER_BASE_URL=https://hub.internal.example.com
```

:::caution[HTTPS is strongly recommended]
If `SCION_SERVER_BASE_URL` uses `http://`, the Hub will not set the `Secure` flag on session cookies. Use `https://` in production even when TLS is terminated upstream.
:::

### TLS options

Choose the option that matches your environment:

**Option A — Caddy with your own certificates**

If you still want Caddy as a local reverse proxy but with your own certificate and key instead of Let's Encrypt, create a Caddyfile on the VM:

```caddy
hub.internal.example.com {
    tls /path/to/your/cert.pem /path/to/your/key.pem
    reverse_proxy localhost:8080
}
```

Then start Caddy manually (`sudo caddy start --config /etc/caddy/Caddyfile`) instead of running `gce-certs.sh`. `gce-start-hub.sh --full` installs its own `/etc/caddy/Caddyfile`, which points at `/etc/letsencrypt/live/<CERT_DOMAIN>/`, and restarts Caddy when it changes. Before each `--full` run, place your certificate and key at that path as `fullchain.pem` and `privkey.pem`, and make sure `/etc/letsencrypt/archive` exists (it may be empty); otherwise the run stops before it starts the Hub. The script sets group `caddy` on both directories itself. Restore your own Caddyfile after each `--full` run, or keep the generated one if it serves your certificate.

**Option B — TLS terminated upstream**

If TLS is terminated by an upstream load balancer, reverse proxy, or appliance (e.g., an F5, nginx, or GCP HTTPS Load Balancer), no local TLS configuration is needed. The upstream proxy forwards plain HTTP to the Hub on port 8080. Ensure `SCION_SERVER_BASE_URL` is still set to the `https://` URL that clients use, and list the proxy's source IP addresses or CIDR ranges in [`server.trusted_proxies`](/scion/reference/server-config/#runtime-broker-transport-and-trusted-proxies) (`SCION_SERVER_TRUSTEDPROXIES`) when the proxy runs on another host so Runtime Brokers can register, join, rotate secrets, and connect through it.

**Option C — Identity-Aware Proxy (GCP)**

For GCP deployments, you can front the Hub with [Identity-Aware Proxy (IAP)](/scion/hosted/ha/auth-proxy-iap/) instead of managing certificates directly. IAP handles both TLS and user authentication at the network edge. The IAP guide covers HA deployments but the same pattern works for a single VM behind an internal load balancer.
