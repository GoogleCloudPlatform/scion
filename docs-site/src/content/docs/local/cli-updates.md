---
title: CLI Updates & Hub Hosting
description: Configure scion update for GitHub or Hub-hosted CLI releases, version pinning, downgrade protection, passive update notices, version skew warnings, and Hub CLI binary hosting.
---

The `scion update` command checks for, verifies, and atomically replaces the `scion` CLI binary on Linux, macOS, and Windows, with single-step rollback (`scion update --rollback`).

`scion update` is a **human-mode** command and is unavailable inside running agent containers (agent container binaries are managed by their image).

## Update Sources

Scion supports two active update sources:

| Source | Description |
| :--- | :--- |
| **`github`** *(default)* | Resolves channel releases from `LATEST.json` on `raw.githubusercontent.com` (refusing redirects) and downloads platform archives + `SHA256SUMS` from GitHub Releases (`github.com` → `*.githubusercontent.com`). |
| **`hub`** | Resolves releases from a configured Scion Hub (`GET /api/v1/cli-releases/manifest`) and downloads verified archives directly through the Hub over your authenticated Hub credentials (refusing all HTTP redirects). |

:::caution[Strict No-Silent-Fallback]
Once an update source is configured, Scion **never** silently falls back to another source. If `source: hub` is unreachable, returns an authentication or `experiment_disabled` error, or lacks an archive for your OS/architecture, `scion update` fails closed with an actionable error naming `source: hub` and how to override explicitly (`scion update --source github`).
:::

## Global-Only Configuration

CLI update settings are read **strictly from your global `~/.scion/settings.yaml`** (and `SCION_CLI_UPDATE_*` environment variables). Any `cli.update` keys in a project-level `.scion/settings.yaml` are ignored with a warning so an untrusted repository cannot hijack your CLI update source.

```yaml
cli:
  update:
    source: github              # "github" (default) | "hub"
    channel: ""                 # "" (infer from current binary, fallback "stable") | "stable" | "preview" | "nightly"
    pin: ""                     # "" (follow latest) | exact release tag (e.g. "v0.12.0")
    auto_check: true            # passive cached update notice on interactive TTY commands
    auto_apply: false           # opt-in background auto-apply (default: false)
    check_interval_hours: 24    # passive check cache TTL in hours (default: 24, min: 1)
    github_repo: ""             # default: "GoogleCloudPlatform/scion"
    hub: ""                     # optional hub nickname from ~/.scion/context.yaml when source == "hub"
```

### Configuration Precedence

Settings resolve in strict order (highest to lowest):

1. **CLI flags** on `scion update` / `scion version --check`: `--source`, `--channel`, `--version` (overrides `pin` for that run), `--hub-endpoint`, `--hub-profile`.
2. **Environment variables:** `SCION_CLI_UPDATE_SOURCE`, `SCION_CLI_UPDATE_CHANNEL`, `SCION_CLI_UPDATE_PIN`, `SCION_CLI_UPDATE_AUTO_CHECK`, `SCION_CLI_UPDATE_AUTO_APPLY`, `SCION_CLI_UPDATE_GITHUB_REPO`.
3. **Global `~/.scion/settings.yaml`** (`cli.update.*`).
4. **Built-in defaults:** `source: github`, `channel` inferred from the running binary (fallback `stable`), `auto_check: true`, `auto_apply: false`, `check_interval_hours: 24`.

### Target Hub Resolution (`source: hub`)

When `source` is `hub`, the target Hub is selected in order:

1. `--hub-endpoint` / `--hub-profile` (or root `--hub`).
2. `cli.update.hub` nickname in `~/.scion/context.yaml`.
3. `current_hub` in `~/.scion/context.yaml`.
4. `SCION_HUB_ENDPOINT` environment variable.

If none is configured, `scion update` fails closed without contacting GitHub.

## Common Commands

```bash
# Check whether an update is available without modifying the binary
scion update --check
scion version --check

# Download, verify SHA-256 + binary self-check, without replacing the binary
scion update --dry-run

# Apply an update from the configured source
scion update

# One-shot override to update from GitHub or a specific Hub
scion update --source github
scion update --source hub --hub-endpoint https://hub.example.com

# Target a specific release tag (or pin persistently in ~/.scion/settings.yaml)
scion update --version v0.12.0

# Permit installing an older version (--yes never bypasses --allow-downgrade)
scion update --version v0.11.0 --allow-downgrade

# Restore the previous binary from ~/.scion/update/backup/
scion update --rollback
```

## Verification, Downgrade Guard & Package Managers

Every download from every source passes through the same integrity pipeline before replacing the installed binary:

1. **Transport & URL pinning:** HTTPS-only (loopback HTTP allowed only for local development Hubs), strict redirect rules (`github` allows `github.com` → `*.githubusercontent.com` with sensitive headers stripped; `hub` refuses all redirects and validates exact `/api/v1/cli-releases/<tag>/...` paths on the Hub origin).
2. **`SHA256SUMS` verification:** Constant-time SHA-256 check against `SHA256SUMS` (and cross-checked against manifest `sha256` when using `source: hub`).
3. **Hardened extraction:** Single regular-file entry (`scion` or `scion.exe`) with path containment and a 256 MiB uncompressed size cap.
4. **Pre-swap & post-swap self-check:** Runs `<binary> version --format json` in a sanitized environment (`LD_PRELOAD` and `DYLD_*` scrubbed) and verifies the reported version matches the target tag.
5. **Downgrade protection:** Moving to an older version (including matching an older Hub under `source: hub`) requires `--allow-downgrade` or interactive confirmation. Passing `--yes` alone never bypasses `--allow-downgrade`.
6. **Package-manager guard:** Installations managed by Homebrew, Scoop, Winget, or system packages (`/usr/bin/scion`) refuse in-place replacement unless `--force-replace` is passed.

## Passive Check Cache & Opt-In `auto_apply`

- When `cli.update.auto_check` is `true` (default), interactive human-mode TTY commands read `~/.scion/update/check-cache.json` (never printed in `--format json` or agent mode).
  - If the cache is fresh and an upgrade is available, Scion prints a one-line sanitized notice to `stderr`.
  - If the cache is older than `check_interval_hours`, Scion spawns a detached, non-blocking background refresh (2-second timeout) so command completion is never delayed.
- When `cli.update.auto_apply` is explicitly set to `true` (default `false`), Scion spawns a single lock-guarded background `scion update --yes --quiet` when an eligible upgrade is cached. It skips pinned-at-current, package-manager-managed, downgrade, `dev`/unknown builds, and any tag previously recorded in `suppressed_tag` after a failure.

## CLI ↔ Hub Version Skew Warnings

- The CLI sends `X-Scion-CLI-Version` on Hub API requests; the Hub attaches `X-Scion-Hub-Version` on authenticated `/api/*` responses, plus `X-Scion-CLI-Hosting: enabled` when Hub CLI hosting is active.
- **Patch/minor mismatch** (excluding `dev`/`unknown` builds): emits a sanitized `stderr` notice throttled once every 24 hours via `~/.scion/update/check-cache.json`.
- **Major version mismatch:** emits a prominent `stderr` warning on every interactive command (without hard-failing unless the Hub responds `426 Upgrade Required`).
- **One-time Hub hosting hint:** when a Hub advertises `X-Scion-CLI-Hosting: enabled` and your update source is not `hub`, Scion prints a one-time hint:
  `This Hub hosts matching CLI binaries. Run 'scion config set cli.update.source hub' to update from this Hub.`
  Scion never silently changes `cli.update.source` on your behalf.

## Hub CLI Hosting (Admin & Web UI Bootstrap)

Hub-hosted CLI releases are gated behind the **`hub.cli_releases`** experiment (see [Experiments](/scion/reference/experiments/)).

- **Admin management:** Under **Admin → Maintenance → CLI Releases & Hosting**, Hub administrators (holding `hub.maintenance.execute` over an interactive user session) can:
  - Enable hosting and choose `match_hub` (serve the Hub's running release) or `pinned` mode.
  - Enable automatic mirroring from GitHub Releases (hooked into Hub startup and binary updates; never overwrites admin-uploaded releases) or trigger an on-demand mirror.
  - Upload platform archives (`.tar.gz` for Linux/macOS, `.zip` for Windows) for air-gapped or custom builds.
  - Inspect the hosted catalog and delete cached releases.
- **First-time CLI bootstrap via Web UI:** When `hub.cli_releases` and Hub CLI hosting are active, authenticated users see **Download CLI** in the **Profile** sidebar menu. The dialog highlights their likely OS/architecture, provides direct session-authenticated downloads for all hosted platform archives and `SHA256SUMS`, and shows the `scion config set cli.update.source hub` command to stay synced with the Hub.
