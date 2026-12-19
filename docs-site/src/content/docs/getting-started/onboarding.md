---
title: Onboarding Wizard
description: A guided, browser-based walkthrough that sets up your workstation the first time you run scion server start — identity, system checks, runtime, images, harnesses, and your first project.
---

**What you will learn**: How to set up Scion in [Workstation mode](/scion/choosing-a-mode/) using the browser-based onboarding wizard — from a fresh install to your first project — without touching a config file.

The onboarding wizard is the fastest way to get the hosted experience running locally. When you start the Workstation combo server for the first time, Scion opens a guided setup in your browser that walks through machine configuration, environment checks, runtime selection, harness images, and creating your first project.

:::note[Which mode is this?]
The wizard sets up **Workstation mode** — a single-tenant Scion server (Hub + Runtime Broker + Web dashboard) running on your own machine over loopback. This server is the hub that every `scion` command on this machine uses, from the web UI and from the CLI alike. To use a shared hub instead, see [Connecting to a Hub](/scion/hosted/user/hosted-user/).
:::

## Prerequisites

Before you start, you need a working Scion install and a container runtime. See the [Installation guide](/scion/getting-started/install/) for details. In short:

- Scion installed with its web assets. Use **Homebrew** (`brew tap homebrew-scion/scion && brew install homebrew-scion/scion/scion`) for a ready-to-run install; a bare `go install` does **not** embed the web UI, so the wizard would load blank. See the [Installation guide](/scion/getting-started/install/#install-with-homebrew-recommended) for details.
- A container runtime — Docker, Podman, or Apple Container.
- Git 2.48 or later (the wizard flags older versions).

You do **not** need to run `scion init --machine` first — the wizard handles machine initialization for you.

## Launching the wizard

Start the Workstation server:

```bash
scion server start
```

While onboarding is not complete (Scion asks the Hub for its onboarding status), Scion prints the web URL and **automatically opens your browser** to the wizard:

```
http://127.0.0.1:8080/onboarding
```

Once onboarding is complete, it opens the Web Dashboard instead. If the Hub's onboarding status cannot be read, Scion opens the wizard only when no global settings file existed before this start.

Scion opens it through a single-use sign-in link, which it also prints on a terminal as `Sign in: http://127.0.0.1:8080/auth/dev-signin?code=...`; the link signs your browser in to the local server. If the browser does not open (for example over SSH, in a headless environment, or when `SCION_NO_BROWSER` is set), open that link manually within two minutes, or run `scion server open --print` for a new one. The port is `8080` by default.

If no image registry is configured yet, the server starts the Hub and the web UI without the Runtime Broker and prints a warning, so you can set the registry in the wizard. Run `scion server restart` afterwards to start the Runtime Broker.

:::tip[You can leave and come back]
The wizard saves your progress. If you close the tab or restart setup, reopening `/onboarding` resumes past the steps you have already completed.
:::

## The steps

The wizard runs through six steps and finishes with a confirmation screen. Each step can be revisited with **Back**, and several can be skipped and completed later from the dashboard.

### 1. Welcome & identity

Enter a **display name** and **email**. This identity is attached to the agents and activity you create on this workstation. Saving this step (`PUT /api/v1/system/identity`) updates the local user record in the Hub database and the live development identity alongside `settings.yaml`, so `GET /api/v1/auth/me`, the dashboard, and `scion hub status` show the chosen display name and email immediately without a server restart. Provide at least one of the two to continue.

### 2. System check

The wizard runs diagnostics against your environment and shows each result as **pass**, **warn**, or **fail**. Use **Re-check** after fixing anything. A common warning is an out-of-date Git — Scion needs **Git 2.48+** for agent worktrees; upgrade (for example `brew install git`) and re-check. You can only advance once the checks report ready.

### 3. Container runtime

Scion detects the runtimes available on your machine and preselects the best one. Pick from **Docker**, **Podman**, or **Container (Apple Virtualization)**; runtimes that were not detected are shown but disabled.

:::caution[Apple Container needs DNS setup]
If you select **Container** (Apple Virtualization), agents need a container DNS rule to reach the Hub. The wizard shows the command; run it yourself (it needs `sudo`), and again after each reboot:

```bash
sudo container system dns create host.containers.internal --localhost 203.0.113.1
```

To avoid re-running it, install it as a LaunchDaemon; see [Apple Container DNS](/scion/local/apple-container/#automating-after-reboot).
:::

### 4. Image registry

Enter the container image registry that hosts the Scion harness images. When no registry is configured yet, the wizard pre-fills `ghcr.io/homebrew-scion` for public release images (stable, release-candidate, and preview releases publish images there; nightly builds leave the field blank because official nightlies do not publish images). You can accept `ghcr.io/homebrew-scion` or replace it with your own registry (for example `us-central1-docker.pkg.dev/my-project/scion` or `localhost/scion`).

Your container image tag should match your installed `scion` version (`scion version`). On a release build (`vX.Y.Z`, `vX.Y.Z-preview.N`, `vX.Y.Z-rc.N`, or `nightly-YYYYMMDD`), bundled `scion-*` images such as `<registry>/scion-claude:<version>` are pulled at the binary's version tag in the next step when `image_tag` is unset and `hub.image_tag_version_default` is on. Development builds — or setting `image_tag: latest` — pull `:latest`. Note that `:latest` in `ghcr.io/homebrew-scion` is not updated for new releases (it may be an older image, and newer harnesses have no `:latest` tag there), so if you use `:latest`, build images locally or point `image_registry` at a registry with current images. See [Image tag](/scion/reference/settings-precedence/#image-tag-experimental) for the full resolution rules.

:::tip[Building images locally instead]
If you prefer to build agent images on your own machine (or are running a nightly or development build), you need `bash`, `git`, and either **Docker** (with `docker buildx`) or **Podman**.

From a git checkout of Scion, build all layers locally with `image-build/scripts/build-images.sh`:

```bash
# Docker (default local-docker builder)
image-build/scripts/build-images.sh --target all --registry localhost/scion --tag <version>

# Podman
image-build/scripts/build-images.sh --builder local-podman --target all --registry localhost/scion --tag <version>
```

Use the release version from `scion version` for `<version>` on a release build, or omit `--tag` to tag `:latest` for a development build. To build images matching a release binary without cloning the repo first, use [`build-release-images.sh`](/scion/getting-started/install/#build-container-images).

Then enter `localhost/scion` in this step (or run `scion config set --global image_registry localhost/scion`), and the next step will detect your local images as **ready**. See [Build container images](/scion/getting-started/install/#build-container-images) and [Building Custom Images](/scion/local/custom-images/) for more options.
:::

If you are not ready, choose **Skip for now** and set it later.

### 5. AI harnesses

Select the [harnesses](/scion/supported-harnesses/) you want available (Claude Code, Gemini CLI, Codex, OpenCode, and others). For each selected harness the wizard checks whether its container image is present:

- **ready** — the image is available locally.
- **available** — the image exists in the registry and can be pulled.
- **not found / error** — the image could not be located.

Use **Pull selected** to fetch any images that are not local yet (progress streams live), then **Re-check** to confirm. You can add or reconfigure harnesses later from Hub settings, or **Skip for now**.

### 6. Welcome project (optional, experimental)

When the `hub.welcome_project` [experiment](/scion/reference/experiments/) is enabled (off by default), the wizard offers an opt-in **Welcome project** step (`step: "welcome"`) before **First workspace**:

- **Preview (`POST /api/v1/system/welcome/preview`)**: When the step opens, the Hub resolves `scion-frontiers/agent-team` (folder `templates`) and the allow-listed skill repositories its templates reference (`scion-frontiers/agent-team`, `addyosmani/agent-skills`, and `microsoft/playwright-cli`) to commit SHAs, downloads their tarballs from `github.com` / `codeload.github.com`, verifies each archive's PAX global header commit ID against the resolved commit SHA (`archive commit id does not match the requested commit` on mismatch), vendors each template's referenced skills into `skills/<name>/` with local paths, and returns a single-use `preview_id` (valid for 30 minutes), `expires_at`, `source` (`repo`, `path`, `sha`), `manifest` (`agent_team_repo`, `agent_team_sha`, `skills`, `templates`, `files_sha256`, `skipped_entries`), and `file_count` (recording `state: "previewed"` in the `welcome_project` `hub_settings` ledger, or `422 welcome_project_failed` on failure).
- **Continue (`POST /api/v1/system/welcome/install`)**: Sending `{"preview_id": "<id>"}` re-hashes the staged files against `manifest.files_sha256`, creates a Hub-managed `welcome` project (or `welcome-1` when `welcome` is taken, recording `scion.welcome/manifest` on the project), imports the staged templates at project scope, starts the `coordinator` agent from the `coordinator` template when a Runtime Broker and harness credentials are ready (transitioning `state` to `started`, or leaving `state` at `pending_credentials` or `pending_broker` without creating an unauthenticated agent), and returns `state`, `project_id`, `project_slug`, `project_name`, `agent_id`, and `manifest`.
- **Skip (`POST /api/v1/system/welcome/skip`)**: Records `state: "skipped"` in the `welcome_project` ledger without creating the project. Once the ledger reaches a final state (`created`, `pending_credentials`, `pending_broker`, `started`, `skipped`, or `failed`), the step does not run again (`409 welcome_project_done`).

### 7. First workspace

Create your first **project**. The wizard offers three ways to start:

- **Hub-managed project** — a workspace the Hub creates and manages for you; no git repository required.
- **Link a git repo** — connect an existing git repository for source-controlled workspaces.
- **Add local directory** — link a local directory that stays where it is and is operated on in place. The wizard validates the path and warns if it is already a git repo or already linked.

This step is optional — choose **Skip for now** to create projects later from the dashboard. A repository you work on from the CLI does not need this step: run `scion init` in it, and it links to this hub without a prompt (see the [Tutorial](/scion/getting-started/tutorial/)).

### You're all set

The final screen confirms your workstation is configured. Click **Go to Dashboard** to open the [Web Dashboard](/scion/workstation/dashboard/) at `http://127.0.0.1:8080` and start running agents.

## After onboarding

- Start your first agent from the CLI: follow the [Tutorial](/scion/getting-started/tutorial/).
- Want a ready-to-use set of roles right away? Import the [scion-frontiers/agent-team](https://github.com/scion-frontiers/agent-team) templates and start a `coordinator` — see [Start with an agent team](/scion/getting-started/tutorial/#start-with-an-agent-team).
- Manage the running server with `scion server status`, `scion server restart`, and `scion server stop`. See [Workstation Server Mode](/scion/workstation/workstation-server/) for the combo server, network bridges, and lifecycle details.
- Learn your way around the [Web Dashboard](/scion/workstation/dashboard/).
- Understand the pieces you just configured in [Core Concepts](/scion/concepts/).

## See also

- [Choosing a Mode](/scion/choosing-a-mode/) — where Workstation mode fits next to the hosted tiers.
- [Installation](/scion/getting-started/install/) — prerequisites and install methods.
- [Workstation Server Mode](/scion/workstation/workstation-server/) — the server the wizard starts.
