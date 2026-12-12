---
title: Skill Registry & Federation
description: Administer the Hub skill registry and federate skills from GitHub, GCP Vertex AI, and external registries.
---

The Hub is the authoritative **Skill Registry** for the Skill Bank: it stores published skills and their versions, resolves skill reference URIs, and can **federate** resolution to external sources. This page is for Hub operators and administrators. If you are authoring or publishing skills, start with [Skills — Authoring & Publishing](/scion/local/skills/).

## Registry storage model

The Hub persists two record types:

- **Skill** — the logical skill: `name`, `slug`, `description`, `tags`, `scope` (`global`, `project`, `user`; the former `core` scope is retired) and optional `scope_id`, ownership, and `status` (`active` or `archived`). Skills are unique per `(slug, scope, scope_id)`.
- **SkillVersion** — an immutable release of a skill: `version` (semver), `status` (`draft`, `published`, `deprecated`, `archived`), a `sha256:` `content_hash`, the file manifest, publisher, download count, and — for deprecated versions — a deprecation message and optional replacement URI.

Resolving a version constraint or content hash considers only `published` and `deprecated` versions. Reading a file by version number, the versions list and a single version's details apply the same rule, except that callers who can update the skill also see its `draft` and `archived` versions, and so do the skill's owner and creator unless it is a global skill (for a global skill, that takes `skill.update_global`). A version outside that set is reported as not found, exactly like a version that does not exist. Signed file URLs that the Hub issues at dispatch serve the version they were issued for until they expire.

`scion skills delete` performs a **soft delete**: the skill's status becomes `archived` and its records are retained for audit and history.

The registry is exposed over the Hub REST API under `/api/v1/skills` (list/create, versions, upload/finalize, deprecate, download, and resolve), and administered through the [web UI](#web-ui).

## Federation overview

By default a skill reference resolves against the local Hub. Federation lets the Hub resolve references from **external sources** instead, keyed by the URI scheme or by a named external registry:

| Source | URI form | Notes |
| :--- | :--- | :--- |
| Another Scion Hub / external registry | `skill://<registry-name>/…` | Configured via `scion skills registries`. |
| GitHub repository | `gh://<owner>/<repo>/<name-or-path>[@<ref>][?token=<SECRET>]` | Sourced directly from GitHub (`skills/<name>` for a single segment, or explicit subpath when multi-segment). Supports private repos and browser URLs. |
| GCP Vertex AI | `gcp-skill://<alias>/<skillId>@<version>` | Resolves the alias to a registry endpoint. |

### GitHub source (`gh://`)

Skills can be sourced directly from a GitHub repository path. A single segment after `<owner>/<repo>` resolves to `skills/<name>`; multi-segment paths (such as `gh://owner/repo/.claude/skills/triage@<sha>`) resolve to that explicit directory path in the repository. The resolver lists the skill directory with one GitHub git trees API call and caches its resolutions locally. Requests are retried with exponential backoff, and individual files are capped at 10 MB. For what a resolved `gh://` skill contains (subdirectories, executable files, symlinks and submodules), see [GitHub skill URIs](/scion/local/skills/#github-skill-uris-gh).

#### Authentication & reliability

The GitHub resolver includes several optimizations and fallbacks:

* **Authentication Fallback**: The resolver first searches for a `GITHUB_TOKEN` or `GH_TOKEN` in the environment. If neither is set, it falls back to the project-scoped `GITHUB_TOKEN` provisioned credential on the Hub.
* **Unauthenticated Warning**: If no token can be resolved, the resolver proceeds unauthenticated but emits a warning. Unauthenticated requests are heavily rate-limited by GitHub (60 requests/hour), so providing a token is highly recommended.
* **Full SHA Short-Circuit**: If the requested `@<ref>` is a full 40-character git SHA, the resolver bypasses all GitHub API branch-existence checks and constructs the raw download URL directly, saving rate-limit quota.
* **Cache Diagnostics**: Cache initialization errors are recorded with detailed logging for immediate operator visibility.

#### Resolution caching and performance

To avoid hitting GitHub API rate limits during concurrent agent launches, the Runtime Broker implements a **broker-level singleton resolution cache**:
- **Broker-Level Singleton:** The cache is a long-lived, shared singleton service running within the Runtime Broker daemon, rather than a per-request ephemeral cache.
- **Extended TTLs:** General resolution metadata remains cached for **30 minutes**.
- **Git SHA Resolution (24h TTL):** Once a reference (like a branch or tag name) has been fully resolved to a specific Git commit SHA, the SHA resolution is cached for **24 hours**, bypassing external API queries entirely on subsequent requests.
- **Shared resolutions:** Concurrent creates that need the same ref with the same credential share one resolution instead of each calling GitHub, and at most four GitHub fetches run at once per credential.
- **Stale-while-revalidate:** After its 30-minute TTL expires, a branch or tag entry is still served for up to 24 hours from when it was cached while a background refresh runs. Full-SHA entries are not served stale.
- **Rate-limit cooldown:** A GitHub `429`, or a `403` reporting an exhausted or secondary rate limit, starts a cooldown for that credential (or for all unauthenticated requests), taken from `Retry-After` or `X-RateLimit-Reset`, defaulting to 60 seconds and capped at 5 minutes. During the cooldown no request is sent for that credential: a cached or stale entry is served without a refresh, and a miss fails immediately with a rate-limit error that names the ref. The Hub's own `gh://` resolution uses the same cooldown.
- **Resolution budget:** Each resolution has its own **20-second** budget, so a slow or retrying resolution fails inside the create request with an error that names the cause instead of a bare "context canceled".
- **Persistence:** Resolutions made with a credential are written to the Runtime Broker's on-disk cache (keyed by a fingerprint of the credential, never the token itself) along with anonymous ones, so they survive a Runtime Broker restart.

#### Private repository resolution

For private GitHub repositories, Scion resolves skills securely using your project's configured git credentials or custom secrets:

- **Default credentials**: A bare `gh://` URI automatically uses the project's default `GITHUB_TOKEN` (such as a GitHub App installation token or a Personal Access Token configured at the project level).
- **Named credentials (per-URI selection)**: You can select a specific project secret using the `?token=SECRET_NAME` query parameter on the URI:
  ```text
  gh://acme-corp/partner-skills/my-skill@v1.2.3?token=PARTNER_GITHUB_TOKEN
  ```
  The secret value is fetched during provisioning from the `ProvisionCredentials` channel. It is processed in memory and **never** forwarded to the agent's container environment or harness scripts.

#### Input validation & auto-normalization

To prevent typos, 404s, and duplicate entries, Scion automatically validates and transforms browser URLs to canonical `gh://` shorthand when added via the CLI, Web UI, or Hub API:

- **Browser tree URLs**: `https://github.com/org/repo/tree/main/skills/my-skill` is normalized to `gh://org/repo/my-skill@main`.
- **Browser blob URLs**: `https://github.com/org/repo/blob/main/skills/my-skill/SKILL.md` is normalized to `gh://org/repo/my-skill@main`.
- **Secret validation**: The secret name specified via `?token=SECRET_NAME` must match standard environment variable naming rules (`[A-Z][A-Z0-9_]*`).

:::note
The old `scion://` scheme is no longer supported and is rejected during validation with a clear error pointing to `skill://`.
:::

:::note
For private repository skills, the resolver preserves credentials end-to-end to prevent unauthenticated 404 errors during multi-step downloading. See [Secrets & Environment — Convention-based project secrets](/scion/hosted/user/secrets/#naming-convention) for configuring credentials for external private repositories, and [GitHub skill URIs — Private repository resolution](/scion/local/skills/#private-repository-resolution) for the metadata-visibility scope of project-level `GITHUB_TOKEN` PATs.
:::

### GCP Vertex AI source (`gcp-skill://`)

The `gcp-skill://<alias>/<skillId>` form resolves the alias to a registered `gcp`-type registry endpoint and fetches the skill using GCP Application Default Credentials (ADC) with the `cloud-platform` scope. Ensure the broker/agent environment has ADC available.

## Managing external registries

External registries are managed with the `scion skills registries` command group (all commands require a Hub connection):

```bash
# List configured registries
scion skills registries list

# Add an external registry (pinned trust by default)
scion skills registries add partner-hub \
  --endpoint https://hub.partner.example.com \
  --type hub \
  --description "Partner skill hub"

# Show, update, or remove a registry
scion skills registries show partner-hub
scion skills registries update partner-hub --trust trusted
scion skills registries update partner-hub --status disabled
scion skills registries remove partner-hub
```

**`add` flags:**

| Flag | Default | Description |
| :--- | :--- | :--- |
| `--endpoint` | *(required)* | Registry endpoint URL (HTTPS). |
| `--trust` | `pinned` | Trust level: `trusted` or `pinned` (see [Trust model](#trust-model)). |
| `--type` | `hub` | Registry type: `hub` (another Scion Hub) or `gcp` (Vertex AI). |
| `--description` | — | Human-readable description. |
| `--auth-token` | — | Bearer token for private registries. Sent as `Authorization: Bearer …`. |
| `--resolve-path` | `/api/v1/skills/resolve` | Custom resolve endpoint path if the registry differs. |

`update` accepts the same flags plus `--status` (`active` or `disabled`). Only the flags you set are changed. A `disabled` registry is skipped during resolution.

## Trust model

Every external registry has a **trust level** that governs whether its content is accepted:

- **`trusted`** — content resolved from the registry is accepted as-is.
- **`pinned`** (default) — only content whose `sha256:` hash has been explicitly **pinned** for a given URI is accepted. If the resolved content's hash does not match the pin, resolution fails with a trust violation. This protects against a compromised or mutated upstream registry.

Pin a hash for a pinned-trust registry:

```bash
scion skills registries pin partner-hub \
  "skill://partner-hub/global/deploy-tool@1.0.0" \
  --hash sha256:9f2b…
```

| Argument / flag | Required | Description |
| :--- | :--- | :--- |
| `<name-or-id>` | Yes | Registry name or ID. |
| `<skill-uri>` | Yes | The skill URI to pin. |
| `--hash` | Yes | The `sha256:` content hash to trust for that URI, in either form (see [Content hash forms](#content-hash-forms)). |

Pins can also be managed from the [registry admin UI](#web-ui). Obtain the hash to pin with `scion skills resolve <uri>` or `scion skills versions <name>`.

### Content hash forms

A skill version has two `sha256:` content hashes:

- **Content hash** (`contentHash`): covers the file contents only. Every hub records it and sends it, and every Runtime Broker verifies an installed skill against it. Existing pins hold this form.
- **Content hash v2** (`contentHashV2`): covers each file's path and normalized mode (executable bit) as well as its contents, so a rename or a chmod-only change gives a different value. A hub sends it only while the `hub.skill_content_hash_v2` [experiment](/scion/reference/experiments/) is on (on by default); it is derived from the version's file list, so versions published before it existed have one too. `scion skills resolve <uri>` prints it as `Content Hash v2`.

While the experiment is on, a pin, and an `@sha256:` version in a skill URI, match either form (the content hash first; when multiple versions of a skill share the same v1 `contentHash` because only paths or executable bits changed between them, an `@sha256:` lookup on that v1 hash resolves deterministically to the oldest matching version). An `@sha256:` lookup considers the same versions as the other version constraints: `published` and `deprecated` versions match, and `draft` and `archived` versions never do. For a federated skill the Hub also recomputes both hashes from the file list the registry returns and rejects the skill if the registry's claimed hash disagrees; a pinned registry must also list a hash for every file, and a skill with no content hash and no per-file hashes is rejected from any registry, since nothing could verify it. A Runtime Broker verifies the v2 hash whenever the Hub sends one, in addition to the content hash. While the experiment is off, a pin matches the content hash only, as before.

## Web UI

The web dashboard includes both user-facing and admin surfaces for skills:

- **Skills** (`/skills`) — browse and search skills by scope, view details and version history (`/skill-detail`), and create or publish skills (`/skill-create`) subject to your permissions.
- **Integrations → Skill Registries** (`/admin/integrations/skill-registries`) — list, create, edit, and remove external registries, toggle their status, and set their trust level. The registry detail page (`/admin/integrations/skill-registries/<id>`) manages the registry's **pinned hashes** (add and remove pins) for pinned-trust registries.

Registry administration is capability-gated; it is available to users with the appropriate admin permissions.

### Global catalog authoring

Global skills have their own permissions: `skill.create_global` to create one, `skill.update_global` to publish new versions, change it or deprecate a version, and `skill.delete_global` to delete it. The plain `skill.update` and `skill.delete` permissions, and owning the skill, do not cover global skills. Hub administrators hold all three by default. For non-admin users who need to author global skills, assign the system-scoped `global-catalog-author` role, which grants these three and the matching global template permissions, and nothing on project- or user-scoped records.

See [Global catalog authoring](/scion/hosted/ha/permissions/#global-catalog-authoring) for the full model, including the risk of putting a global skill on the Hub's injected list, and [Hub-boundary tokens for global catalog authoring](/scion/hosted/user/personal-access-tokens/#hub-boundary-tokens-for-global-catalog-authoring) for a CI token.

## See also

- [Skills — Authoring & Publishing](/scion/local/skills/) — authoring, publishing, versioning, and the `scion skills` commands.
- [Scion CLI Reference](/scion/reference/cli/#scion-skills) — full command reference including `scion skills registries`.
