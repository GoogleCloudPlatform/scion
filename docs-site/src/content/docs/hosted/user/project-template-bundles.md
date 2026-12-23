---
title: Exporting and Importing Project Templates
description: Export a Scion project as a portable, versioned project template bundle (.scion-project.tgz), validate it offline, and import it on any Hub.
---

A **project template bundle** is a portable, versioned `.scion-project.tgz` archive (with a [`scion-project.yaml`](/scion/reference/project-bundle-manifest/) manifest) that packages a project's reusable configuration so it can be shared and imported on any Scion Hub — in workstation or hosted mode.

:::note[Experiment Gate]
Project template bundles are gated behind the `project.template_bundles` [experiment](/scion/reference/experiments/). Enable it on your Hub before exporting or importing bundles. Offline bundle validation (`scion project bundle validate`) requires no Hub and works regardless of experiment state.
:::

## What Travels in a Bundle

Exporting uses an allowlist per resource kind. Secrets, credentials, and hub-specific bindings are never exported.

| Category | Export behavior |
| :--- | :--- |
| **Agent templates** (`templates/<slug>/`) | Full file tree exported byte-for-byte |
| **Project harness-configs** (`harness-configs/<slug>/`) | Full file tree exported byte-for-byte |
| **Project-scoped skills** (`skills/<slug>/<version>/`) | Latest published, non-deprecated version exported |
| **Skill injections** | Own-project URIs rewritten to `skill://project/<name>@<version>`; global/platform/registry URIs kept verbatim and added to `requirements.skills`; other-project and user-scoped injections are excluded with a warning |
| **Portable project settings** | Allowlisted portable settings only (e.g., `defaultTemplate`, `defaultHarnessConfig`, `defaultModel`, `defaultMaxTurns`); importing an unusable `defaultHarnessConfig` (anything other than a single path component) fails with `422` (omitting or clearing it still works) |
| **Environment variables** | Plain env vars exported with values; `Sensitive` env vars exported as **declaration-only** (no value); `Secret` env vars exported as `requiredSecrets` |
| **Required secrets** | Metadata only (`key`, `type`, `target`, `description`); internal secrets are omitted |
| **Pre-start hook** | Active project pre-start hook script exported (`hooks/pre-start/<slug>.sh`); archived hooks are not exported |
| **Project metadata** | Custom labels (excluding `scion.io/*` and derived labels), shared-dir declarations (no file contents), and sanitized workspace/git remote settings |
| **Excluded items** | Hub-specific bindings (GCP service accounts, runtime broker IDs, GitHub App installations, visitor rules, non-portable settings) are listed in the inventory with their exclusion reasons and cannot be selected |

## Exporting a Project

Exporting requires `project.update` on the source project (and the `project.export` ceiling on scoped access tokens). `scion project export` is human-only and unavailable in agent mode.

### Inspecting the Export Inventory

Before exporting, list every exportable, declaration-only, and excluded item in a project with `--list`:

```bash
scion project export my-project --list
```

```text
ID                              MODE         DEFAULT  REASON
template/coder                  full         yes
harness-config/custom           full         yes
env/LOG_LEVEL                   full         yes
env/API_TOKEN                   declaration  yes      value not exported (sensitive)
secret/OPENAI_API_KEY           declaration  yes      value not exported (declaration only)
project/default-runtime-broker  excluded     no       Runtime Broker bindings are specific to this Hub
```

Pass `--json` for machine-readable inventory output, or combine `--list` with `--include` / `--exclude` to preview dependency warnings for a specific selection.

### Exporting a Bundle Archive

```bash
# Export all default-selected items to ./<name>-<version>.scion-project.tgz (0600)
scion project export my-project \
  --name web-dev-team \
  --version 1.2.0 \
  --description "Designer, coder, and QA agents for web apps"

# Write to a specific path
scion project export my-project -o ./bundles/web-dev-team.scion-project.tgz
```

Bundle archives are written with owner-only permissions (`0600` on Unix; owner-only DACL on Windows). On success, the CLI prints the output path, size, short content digest (`sha256:...`), and any dependency warnings from the selection.

### Selective Export and Manifest-Only Inspection

- Use repeatable `--include <id>` to whitelist specific item IDs (only listed items are exported).
- Use repeatable `--exclude <id>` to omit specific items from the default (or included) set.
- Use `--manifest-only` to print the generated `scion-project.yaml` manifest to stdout for inspection or diffing without creating a `.tgz` archive (combine with `-o FILE` to save it to disk).
- For projects bound to a Scion Application, use `--app-mode reference` (the default) to export a lightweight reference to the application source rather than embedding its files, or `--app-mode inline` to bundle the application's files directly into the archive.
- In the Web Dashboard (when `project.template_bundles` is enabled), **Settings → Project Templates** and the project settings page also provide an export wizard and an import panel (supporting both file uploads and remote URLs, with a post-import checklist banner for remaining secrets and environment variables).

```bash
# Export everything except the pre-start hook
scion project export my-project --exclude hook/setup

# Inspect the generated manifest YAML without downloading blobs
scion project export my-project --manifest-only
```

## Validating a Bundle Offline

`scion project bundle validate` verifies a `.scion-project.tgz` archive or an unpacked bundle directory completely offline — no Hub connection or authentication is required. It is available in both human and agent modes, and on Windows.

```bash
# Validate a .scion-project.tgz archive
scion project bundle validate ./web-dev-team-1.2.0.scion-project.tgz

# Validate an unpacked bundle directory (e.g., in CI)
scion project bundle validate ./web-dev-team-bundle/ --json
```

Offline validation checks:
- Archive safety (no symlinks, hardlinks, devices, `.git` entries, or path traversal)
- Size, file count, path length, and per-kind file limits
- Strict YAML decoding (no unknown fields, anchors, aliases, merge keys, custom tags, or multi-document streams)
- Supported `apiVersion` and required metadata fields
- Full SHA-256, size, and POSIX mode integrity against the manifest `files` index

## Importing a Bundle

Importing creates a **new** project (or a Hub project template with `--as-template`) owned by the importing user. It requires hub `project.create` permission (plus `project.clone` when using `--as-template`, and the `project.import` ceiling on scoped access tokens). `scion project import` is human-only and unavailable in agent mode.

You can import from a local `.scion-project.tgz` file or a **remote URL** (a GitHub bundle directory, a GitLab/Bitbucket/Azure DevOps bundle directory when `scm.multi_provider` is enabled, or an allowlisted archive URL). On hosted Hubs, remote URLs are checked against the Hub's import source policy (`allowed_import_sources` and SSRF protections).

```bash
# Preview the import plan without creating anything
scion project import ./web-dev-team-1.2.0.scion-project.tgz --dry-run

# Interactive import from a local archive
scion project import ./web-dev-team-1.2.0.scion-project.tgz \
  --name "Web Dev Team" \
  --git-remote https://github.com/example/my-app.git

# Import directly from a remote GitHub bundle folder
scion project import https://github.com/example/bundles/tree/main/web-dev-team \
  --name "Web Dev Team"
```

### Dry Run, Digest Pinning, and Executable Content

`scion project import` always performs a dry run first and pins the dry run's canonical content digest (`expectedDigest`) on the real import request so the imported bytes cannot change between preview and execution. For remote SCM URLs, the dry run also returns `sourceCommit` and the real import pins `expectedSourceCommit` alongside `expectedDigest` to prevent branch updates between preview and apply.

If the bundle contains executable or instruction content (a pre-start hook script, template MCP servers, services, container image overrides, system prompts, or skills):
- The CLI displays the full pre-start hook script and its SHA-256 hash before prompting.
- On an interactive TTY without `--yes`, you must confirm and acknowledge the content before import proceeds.
- Without a TTY (or in `--json` mode), import refuses unless `--yes` is explicitly passed.
- Once acknowledged, an imported pre-start hook is created **active** and runs before agent start in the new project. To import without the hook, pass `--exclude hook/<slug>`.

### Resolving Global-Name Conflicts

On hosted Hubs, project-scoped templates and harness-configs cannot shadow global ones with the same slug. By default (`--on-conflict=fail`), import stops and reports conflicts. You can resolve them automatically:

- `--on-conflict=skip` — omit conflicting items from the import.
- `--on-conflict=rename` — rename conflicting items by appending `-2`, `-3`, … and rewrite internal references (such as `settings.defaultTemplate`).

```bash
scion project import ./web-dev-team-1.2.0.scion-project.tgz \
  --on-conflict=rename \
  --yes
```

On workstation Hubs, shadowing is permitted and reported as a warning rather than a blocking conflict.

### Post-Import Setup Checklist

Secrets and sensitive environment variables are never stored in a bundle. After import, the CLI prints a **setup checklist** listing every required secret, declaration-only environment variable, and unmet requirement that you should configure before starting agents in the new project.

## Scion Applications (Experimental)

When the `project.applications` [experiment](/scion/reference/experiments/) is enabled, a project imported with `--bind-app` (or imported from a reference-mode bundle) stays bound to its upstream Scion Application source so you can track and apply updates over time:

- **Web UI:** Project Detail displays an application binding card with an update-available badge, a diff dialog that previews each change before applying, and **Upgrade**, **Rollback**, and **Detach** actions. For unbound projects, the Project Detail header Actions menu offers **Attach Application…** to late-bind an existing project to a Scion Application source.
- **CLI (`scion project app`):**
  - `scion project app show` — inspect the binding's source URL, tracked ref, pinned commit, snapshot digest, read-only mount path, apply state, and latest-version check (`up to date` or `update available`).
  - `scion project app attach <source> [--ref <ref>] [--path <subpath>] [--dry-run] [--resolve <item-id>=<action>] [--acknowledge-executable-content] [-y]` — late-bind an existing unbound project to a v1alpha2 Scion Application source (remote git URL, or a local directory on workstation Hubs).
  - `scion project app upgrade [--ref <ref>] [--dry-run] [--resolve <item-id>=<action>] [--acknowledge-executable-content] [-y]` — preview and apply an upgrade to a newer commit or ref.
  - `scion project app rollback [--to-digest <digest>] [--dry-run] [--acknowledge-executable-content] [-y]` — roll back to a retained snapshot (defaults to the most recent history entry).
  - `scion project app detach [-y]` — detach the application binding from the project.
  - `scion project app sync [-w|--watch]` — re-snapshot a workstation-local application from disk.

### Attaching an Existing Project

To attach an existing unbound project (or re-attach a previously detached project) to a Scion Application:

1. **Preview the plan** with `scion project app attach <source> --dry-run` (or **Attach Application…** from the Project Detail header menu). The Hub computes the snapshot digest, resolves the git commit SHA, and lists any collisions with existing project-scoped resources.
2. **Resolve resource collisions** using `--resolve <item-id>=<action>`:
   - `adopt` — claims an existing user-owned template, harness config, skill, pre-start hook, or non-sensitive environment variable when its content hash already matches the target application (ideal for clean `detach` → re-`attach` round-trips).
   - `replace` — overwrites the existing user-owned resource with the application's version and marks it `managed_by=app`.
   - `keep` — preserves the existing user-owned resource untouched and skips installing the application's copy.
   - `rename:<new-slug>` — installs the application's resource under `<new-slug>` alongside the existing user-owned row.
3. **Confirm and apply** (pinning `expectedDigest` and `expectedSourceCommit` from the preview, and passing `--acknowledge-executable-content` when the application installs or activates executable content such as a pre-start hook or `bin/` tools). Running agents keep their current mount until their next restart.

## See Also

- [Project Template Bundle Manifest (`scion-project.yaml`)](/scion/reference/project-bundle-manifest/) — full schema, strict YAML rules, limits, and digest format
- [Templates & Roles](/scion/local/templates/) — authoring agent templates (`scion-agent.yaml`)
- [Pre-Start Hooks](/scion/hosted/user/pre-start-hooks/) — how project pre-start hooks execute
- [Secrets & Environment](/scion/hosted/user/secrets/) — configuring required secrets after import
