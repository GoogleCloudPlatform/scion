---
title: Adding an app-shaped source
description: Contributor guide to the provider-free trigger source seams, guard tests, web extension hooks, and checklist for adding a new app-shaped trigger source.
---

An **app-shaped source** is a trigger source backed by an installed external provider app (GitHub Apps today, with Jira and GitLab as additional provider targets) that shares installation tenancy, a single Hub webhook route, short-lived app credentials, and outbound provider actions.

Rather than branching on provider names inside `pkg/hub/trigger`, neutral `pkg/hub` dispatch/handler files, or the generic Triggers UI, every app-shaped source plugs into the provider-free seam package `pkg/hub/trigger/source`, the source-kind and credential-injector registries in `pkg/hub/trigger` and `pkg/hub`, and the generic extension registries in `web/src/components/triggers/source-extensions.ts`. For the surrounding Hub architecture and generic trigger flow, see [Architecture Deep Dive](/scion/contributing/architecture/), [Triggers & Webhooks](/scion/hosted/user/triggers/), and [GitHub App Setup](/scion/hosted/single-node/github-app/).

## Seam-to-implementation map (GitHub)

The table below maps each provider-free seam to its GitHub implementation on `main`:

| Seam | Purpose | GitHub implementation |
| :--- | :--- | :--- |
| `RouteDeps` / `ServeHTTP` (`pkg/hub/trigger/source/route.go`) | Shared webhook ingress pipeline: method check, body read, `WireVerifier.Verify`, `InstallationResolver.OnLifecycle`, experiment gate (`ContentEnabled`), rate limit, `Normalizer.Normalize`, `InstallationResolver.Installation`, `ActorIdentity.IsSelf`, `InstallationResolver.Targets`, optional `FinalizingNormalizer.Finalize`, `EventSink.EnqueueForTargets`, receipt audit, and HTTP 202 response | Thin route handler `handleGitHubWebhook` in `pkg/hub/github_app_route.go` calling `s.githubSourceRouteDeps().ServeHTTP(w, r)` (assembled in `pkg/hub/github_webhook_ingress.go`) |
| `EventSink` (`pkg/hub/trigger/source/route.go`) | Per-target transactional fan-out: quota lock, dedup key (`<DedupKey>/<ProjectID>`) and body SHA-256 checks, pending cap, enqueue, and post-commit wake | Provider-neutral `triggerSourceEventSink.EnqueueForTargets` in `pkg/hub/trigger_source_sink.go` |
| `WireVerifier`, `InstallationResolver`, `Normalizer` (+ `FinalizingNormalizer`), `ActorIdentity`, `IdentityMinter`, `Readiness`, `Presets` (`pkg/hub/trigger/source/source.go`) | Core provider-free interfaces for verification, tenant/project routing, event normalization, own-actor loop detection, short-lived token minting, integration readiness, and preset schemas/compilation | Pure leaf adapters in `pkg/hub/trigger/github/seams.go` (backed by `normalize.go`, `presets.go`, `command.go`, `project.go`); Hub seam accessors `GitHubSource*()` in `pkg/hub/github_source_seams.go` |
| `Enricher` (`pkg/hub/trigger/source/source.go`) | Drainer-side enrichment hook consulted once per event before rule evaluation (`pkg/hub/trigger.SourceEnricher` aliases this interface) | `pkg/hub/trigger/github/enrich.go`, `pkg/hub/github_trigger_enrichment.go`, and `GitHubSourceEnricher()` in `pkg/hub/github_source_seams.go` |
| Shared HMAC & wire conformance (`pkg/hub/trigger/source/hmac.go`, `pkg/hub/trigger/source/sourcetest/verifier_conformance.go`) | Constant-time prefixed HMAC-SHA256 verification (`VerifyHMACSHA256Hex`, `IsValidHMACSHA256HexFormat`) and reusable `WireVerifier` security conformance suite (`RunWireVerifierConformance`) | Called by `pkg/hub/trigger/github/seams.go` and exercised in `pkg/hub/trigger/github/seams_test.go` |
| Split App lifecycle, setup, and token minting | Keeps webhook routing separate from installation lifecycle webhooks, post-install callbacks, and token minting (replacing the retired `handlers_github_app_webhook.go` monolith) | `pkg/hub/github_app_route.go` (`POST /api/v1/webhooks/github`), `pkg/hub/github_app_lifecycle.go` (`installation` / `installation_repositories`), `pkg/hub/github_app_setup.go` (`GET /github-app/setup`), `pkg/hub/github_app_mint.go` (App client + token minting) |
| `ProviderAction` (`pkg/hub/trigger/source/source.go`) + `providerFireAction` (`pkg/hub/action_provider_fire.go`) | Outbound provider actions with idempotency markers, template-slot validation/rendering, frozen-ceiling + live authz, rate limiting, content-free audit, and post counters | `CommentAction` (`github.comment`) in `pkg/hub/trigger/github/comment_action.go`; wired via `newGitHubCommentFireAction()` in `pkg/hub/action_github_comment.go`, `GitHubSourceCommentAction()` in `pkg/hub/github_source_seams.go`, and `Server.registerFireActions` in `pkg/hub/firecore_schedule_adapter.go` |
| `SourceKindPolicy` & `ActionPolicy` (`pkg/hub/trigger/source_policy.go`) + `TriggerSourceHubRegistration` (`pkg/hub/trigger_source_registry.go`) | Provider-neutral dispatcher policy, authoring/authorization/dispatch hooks, presets catalog/compiler, and settings handler (`GET/PUT /api/v1/projects/{id}/trigger-sources/{kind}`) | Single production registration `registerGitHubTriggerSource()` called from `init()` in `pkg/hub/github_source_registration.go` |
| `CredentialInjector` (`pkg/hub/trigger/source/credential_injector.go`, `pkg/hub/credential_injector.go`) | Provider-keyed agent-side credential delivery and `ProjectBoundTokens()` collection during agent create, start, and restart | `githubCredentialInjector` registered from `init()` in `pkg/hub/github_token_delivery.go` |
| Web trigger extension registries (`web/src/components/triggers/source-extensions.ts`, `source-providers.ts`) | `registerSourceKind` (with `manage`, `ManagedRuleLink.detach`, `presetIds`, `createRedirect`), `registerSourceCard`, `registerFormAuthoring`, `registerEventColumns`, `registerEventDetail`, `registerActionEditor` (with `ownedKeys`, `FORBIDDEN_ACTION_EDITOR_OWNED_KEYS`, `sourceKinds`) | `web/src/components/triggers/github/register.ts` (`registerGitHubExtensions`) and `github-comment-editor-registration.ts` (`createGitHubCommentActionEditorRegistration`); imported once in `web/src/components/triggers/source-providers.ts` |
| Admin Integrations UI section registry | Ordered lazy-loaded sections on **Admin → Integrations → \<Provider\>** | `GITHUB_ADMIN_SECTIONS` in `web/src/components/pages/admin-integrations-github-sections.ts` |

## `SourceKindPolicy` and Hub source-kind registries

Neutral trigger and Hub code reads provider behaviour from two paired registries rather than switching on source-kind strings:

1. **`pkg/hub/trigger/source_policy.go` (`trigger.RegisterSourceKind`, `trigger.LookupSourceKind`, `trigger.SupportedAuthoringSourceKinds`):** declares provider-free dispatcher and Hub policy fields on `SourceKindPolicy`:

| Field / method | Purpose |
| :--- | :--- |
| `Enabled` | Optional `func(ctx context.Context) bool` gate override. |
| `ExperimentName`, `RequiredExperiments`, `CheckExperiments(checkFn)` | Experiment flags checked when `Enabled` is nil; `CheckExperiments` requires every configured flag to be enabled, and `ExperimentDisabledMessage(kind)` formats the user-facing error. |
| `RequiresAssociationAuth` | Runs the registered `Authorizer` once per event before enrichment, evaluation, or firing, failing closed when no authorizer is registered. |
| `MatchesAnySourceID` | Lets active-trigger lookup and evaluation match rules stored with `source_id = ""` alongside exact `ev.SourceID` matches. |
| `ReplayProtected` | Declares source-level replay protection sufficient for agent-creating or command-executing actions (checked by `SourceReplayProtected` in `pkg/hub/trigger/signature.go`). |
| `VerifiedLabel` | Optional `func(ev *hubfire.FireEvent) string` returning the canonical integrity label (for example `ExternalVerifiedGitHubHMACSHA256Projected`). |
| `MetricsLabel` | Closed-set Prometheus/OTel `source_kind` label (empty falls back to `"other"`). |
| `AuthoringSupported` | Allows triggers to be authored with this source kind; returned in registration order by `SupportedAuthoringSourceKinds()`. |
| `DisplayName`, `FrameSourceLabel` | Human-readable provider name for error messages and optional `Source` line in `dispatch_agent` prompt framing trailers. |
| `AgentCallerSelfTargetOnly` | Restricts agent callers authoring `message` triggers for this source kind to target only themselves. |

2. **`pkg/hub/trigger_source_registry.go` (`RegisterTriggerSourceHub`):** groups Hub-layer hooks and sibling registries for each source kind in `TriggerSourceHubRegistration`:
   - `Authorizer` (`TriggerSourceAuthorizer`): fire-time association authorization (also invoked by dry-run simulate with `!isDryRunPreview(ctx)` so dry runs remain read-only);
   - `PostEvalHook` (`TriggerSourcePostEvalHook`): invoked when evaluation completes with zero matches and zero recorded fires;
   - `Authoring` (`*TriggerSourceAuthoringHooks`): create/update/resume validation and authorization callbacks consumed by `pkg/hub/handlers_triggers.go`;
   - `AckComment` (`*TriggerSourceAckCommentHook`): `ParsePayload`, `AuthorizeAuthoring`, and `AfterRecord` (used only by providers behind the single `AfterRecord` ack exception);
   - `Dispatch` (`*TriggerSourceDispatchHooks`): `DefaultCredentialModeOnAuthoring` and `DefaultCredentialModeAtRuntime`;
   - `Presets` (`*TriggerSourcePresetProvider`): `Catalog` (`source.Presets`) and HTTP `Compile` adapter consumed by `pkg/hub/handlers_trigger_presets.go`;
   - `SettingsHandler` (`TriggerSourceSettingsHandler`): handler for `GET`/`PUT /api/v1/projects/{id}/trigger-sources/{kind}`.

:::caution[Top-level hook functions only]
Both `trigger.RegisterSourceKind` (`pkg/hub/trigger/source_policy.go`) and `RegisterTriggerSourceHub` (`pkg/hub/trigger_source_registry.go`) treat identical re-registration as a no-op and **panic on conflicting re-registration** (tests use `RegisterTestSourceKind` and `RegisterTestTriggerSourceHub`, which restore state in `t.Cleanup`).

Every hook function (`Enabled`, `VerifiedLabel`, and every callback on `TriggerSourceHubRegistration`) **must be a top-level package function** — never a closure capturing state or a bound method value — and `Presets.Catalog` implementations must be stateless. Identical-registration detection compares function code pointers (`reflect.Value.Pointer()`) and catalog dynamic types (`reflect.TypeOf`): two closures created from the same function literal with different captured state share a code pointer, compare equal, and silently no-op instead of panicking on conflict (documented in `pkg/hub/trigger/source_policy.go` and `pkg/hub/trigger_source_registry.go`, and pinned by `TestSourceKindPolicy_ClosureCaptureLimitDocumented` in `pkg/hub/trigger/source_policy_ext_test.go`).
:::

## Import-boundary, AST seam, and call-site guards

CI enforces the seam boundaries with automated tests. Any new provider must keep these invariants intact:

| Guard test | File | What it forbids |
| :--- | :--- | :--- |
| `TestImportBoundaryGuard` | `pkg/hub/trigger/source/import_guard_test.go` | `pkg/hub/trigger/source` may import only the Go standard library and `pkg/hub/hubfire`. It must never directly or transitively import `pkg/hub`, `pkg/hub/trigger/github`, or `pkg/hub/githubapp`. |
| `TestImportBoundaryGuard_HubSeamFiles` | `pkg/hub/trigger/source/import_guard_test.go` | `pkg/hub/github_app_route.go`, `pkg/hub/github_webhook_ingress.go`, `pkg/hub/action_provider_fire.go`, and `pkg/hub/credential_injector.go` must never directly import `pkg/hub/trigger/github` or `pkg/hub/githubapp`, and the retired `pkg/hub/handlers_github_app_webhook.go` monolith must not reappear. |
| `TestNoHubImportGuard` | `pkg/hub/trigger/import_guard_test.go` | `pkg/hub/trigger` must never directly or transitively import `pkg/hub`, `pkg/hub/trigger/github`, or `pkg/hub/githubapp`. |
| `TestDispatcherNoGitHubIdentifiersOrLiterals` | `pkg/hub/trigger/import_guard_test.go` | `pkg/hub/trigger/dispatcher.go` must contain no GitHub identifiers or string literals outside import paths and comments. Provider-specific dispatcher behaviour belongs in `SourceKindPolicy` and action registration. |
| `TestNoTriggerSourceKindGitHubInNeutralCode`, `TestNoTriggerGitHubImportInNeutralHubFiles`, `TestSingleProductionGitHubSourceRegistration`, `TestAckCommentAfterRecordHookCallSiteGuard`, `TestNoRegisterTestCallsInProductionCode` | `pkg/hub/trigger/source_kind_guard_test.go` | Forbids `TriggerSourceKindGitHub` and `"github"` literals or `pkg/hub/trigger/github` imports in neutral trigger/hub files; enforces a single production GitHub source registration (`registerGitHubTriggerSource`); restricts `AckComment.AfterRecord` invocation to the single `action_dispatch_agent.go` site; forbids `RegisterTest*` helpers in production code. |
| `TestCredentialInjectorNeutralDispatchGuard` | `pkg/hub/trigger/source_kind_guard_test.go` | Type-checked guard ensuring neutral dispatch files (`credential_injector.go`, `httpdispatcher.go`, `personal_git_token.go`) contain no `"github"` string constants, `CredentialInjectionRunResult` exposes no provider-keyed lookup, `RegisterCredentialInjector` is called only from allow-listed provider registrations (`pkg/hub/github_token_delivery.go:init`), and `deliverGitHubToken` is called only from `(githubCredentialInjector).Inject`. |
| `TestNoHubImport` | `pkg/hub/trigger/github/no_hub_import_test.go` (and `pkg/hub/trigger/jira/no_hub_import_test.go`) | Provider leaf packages under `pkg/hub/trigger/<provider>` must remain pure leaf packages importing only the Go standard library and `pkg/hub/trigger/source` (plus `pkg/hub/hubfire` where needed) — never `pkg/hub`, another provider package, or external dependencies. |
| `TestGitHubRouteAndIngressSeamGuard` | `pkg/hub/github_app_seam_guard_test.go` | Type-checked AST guard over `pkg/hub/github_app_route.go` and `pkg/hub/github_webhook_ingress.go`. Forbids direct/aliased/dot imports, selectors, bare identifiers, same-package helper methods, vars, type aliases, or generic pass-throughs that expose `pkg/hub/trigger/github` or `pkg/hub/githubapp` types. Also asserts that `handlers_github_app_webhook.go` stays deleted and that the `GitHubSource*` seam accessors are actually invoked. |
| `TestProviderActionFireCallSiteGuard` | `pkg/hub/provider_fire_action_guard_test.go` | Enforces the exactly-two-`Fire`-sites rule (below), forbids positive `no_sqlite` build tags in non-test files under `pkg/hub/...`, and forbids non-test files outside `pkg/hub/...` from importing `pkg/hub/trigger/source` or `pkg/hub/trigger/github` or referencing `source.ActionFireRequest`. |
| Generic trigger UI guard | `web/src/components/triggers/github/generic-seams.test.ts` | Generic trigger UI files (`trigger-list.ts`, `action-editor.ts`, `trigger-fire-list.ts`, `trigger-event-list.ts`, `project-triggers.ts`, `source-extensions.ts`) must not contain GitHub identifiers. |

## The exactly-two-`Fire`-sites rule

`source.ProviderAction.Fire` (or any method named `Fire` accepting `source.ActionFireRequest` or `*source.ActionFireRequest`, whether invoked via `source.ProviderAction`, a concrete provider type, a narrow interface, or a generic type parameter) may be called from **only two production sites**:

1. **`pkg/hub/action_provider_fire.go` — `(*providerFireAction).Fire`:** invoked by the trigger dispatcher inside a leased fire row. Having a single entry point ensures marker idempotency, attempt counts, frozen-ceiling and live authorization checks, rate limiting, metrics, and once-write outcome bookkeeping are owned in one place.
2. **`pkg/hub/action_github_comment.go` — `(*Server).postDispatchAgentAckComment`:** the single named exception. The dispatcher's `AfterRecord` hook invokes this for `dispatch_agent` acknowledgement comments only, after `FinishTriggerFire`, under five conditions:
   - the caller is still the trigger dispatcher;
   - it fires at most once via the `:ack` idempotency marker without modifying the fire row's recorded outcome;
   - frozen ceiling and live authorization are re-checked at the hook, and project association is re-checked at token mint;
   - execution is bounded, and failures are recorded only on ack audit and metrics;
   - enforced by `TestProviderActionFireCallSiteGuard` in `pkg/hub/provider_fire_action_guard_test.go` (and `TestAckCommentAfterRecordHookCallSiteGuard` in `pkg/hub/trigger/source_kind_guard_test.go`).

:::caution[Target provenance invariant]
Every `source.Target` passed to `source.IdentityMinter.Mint` must come exclusively from `InstallationResolver.Targets` or a stored-row lookup (such as `store.Project` via `githubTargetFromStoredProject` in `pkg/hub/github_source_seams.go`), never from untrusted request headers or event payloads.
:::

## Agent-side credential delivery (`CredentialInjector`)

Agent-side credential injection during agent create, start, and restart runs through a provider-keyed `CredentialInjector` registry rather than provider branches in `HTTPAgentDispatcher`:

- **Neutral contract (`pkg/hub/trigger/source/credential_injector.go`):** declares `CredentialInjectorMeta` (`Provider() string`) and `CredentialInjectionResult` (`OwnProjectToken string`). Keeping only provider-free metadata and result types in `pkg/hub/trigger/source` preserves its import-boundary guard.
- **Hub interface and registry (`pkg/hub/credential_injector.go`):** defines the runnable `CredentialInjector` interface (embedding `source.CredentialInjectorMeta` and `Inject(ctx context.Context, d *HTTPAgentDispatcher, req *CredentialInjectionRequest) (source.CredentialInjectionResult, error)`), along with `RegisterCredentialInjector`, `LookupCredentialInjector`, `RegisteredCredentialInjectors`, and `RegisterTestCredentialInjector` (test helper with `t.Cleanup`).
- **Deterministic insertion order:** registered injectors run in registration order via `HTTPAgentDispatcher.runCredentialInjectors`. Re-registering an identical injector is a no-op; registering a nil injector, an empty provider key, or a conflicting injector for an already-registered provider panics.
- **Fail-closed, injector-owned error contract:**
  - On error, `req` must contain no credential material the injector added (env keys, secrets, as-needed keys, `InlineConfig` entries, or token); removals/strips performed before the failure stand.
  - Injectors must stage additions and commit them only on success. When updating `req.InlineConfig` (for example, staging a provider MCP server entry), deep-clone `InlineConfig` and any nested maps such as `MCPServers` rather than mutating `Agent.AppliedConfig.InlineConfig`.
  - Injector errors must never embed credential values — the runner logs `err` verbatim.
  - The runner performs no rollback: on a non-nil error it logs a warning, discards any `OwnProjectToken` returned by that injector, continues running remaining injectors, and never blocks agent dispatch.
- **Provider-neutral token handoff (`ProjectBoundTokens()`):** `CredentialInjectionRunResult.ProjectBoundTokens() []string` returns all non-empty `OwnProjectToken` values in registration order. Neutral dispatch code (`pkg/hub/httpdispatcher.go`, `pkg/hub/personal_git_token.go`) consumes this slice without naming any provider, enforced by `TestCredentialInjectorNeutralDispatchGuard` in `pkg/hub/trigger/source_kind_guard_test.go`.
- **GitHub registration:** `pkg/hub/github_token_delivery.go` registers `githubCredentialInjector{}` via `RegisterCredentialInjector` in `init()`.

To add agent-side credential delivery for a new provider (for example, `JIRA_*` environment variables or an MCP server entry):

1. Implement `CredentialInjector` in your provider's `pkg/hub/` file and call `RegisterCredentialInjector(...)` from `init()`.
2. Add the registration site to `allowedRegisterCredentialInjectorSites` in `pkg/hub/trigger/source_kind_guard_test.go`.
3. Ship a failing-mint test asserting that `req` retains no added credential material on error, and verify `InlineConfig` never aliases `Agent.AppliedConfig.InlineConfig`.
4. If a provider-neutral repository or resource scope is needed on `source.CredentialScope`, add an additive `Repositories []string` field rather than changing existing fields.

:::note[Installation-agent default role]
In `pkg/hub/action_dispatch_agent.go`, any `dispatch_agent` trigger whose resolved credential mode is `installation` (supplied by `TriggerSourceHubRegistration.Dispatch.DefaultCredentialModeOnAuthoring` / `DefaultCredentialModeAtRuntime`) resolves an omitted `agentRole` through the installation default ladder — project annotation `scion.io/default-installation-agent-role` → Hub `agent_defaults.default_installation_agent_role` → `baseline` — capped by existing ceilings and written solely by `nextDispatchRole`. New app-shaped sources that opt into `installation` credential mode inherit this reduced default role automatically.
:::

## Experiment gating

Every new app-shaped source should be gated behind a registered hub-wide experiment before rollout:

1. Register the experiment in `pkg/experiments/registry.go` with `Layers: []Layer{LayerServer, LayerWeb}` and `Default: false` (following `hub.github_triggers`), and classify it in `pkg/hub/test_admin_policy.go`.
2. Export the corresponding flag constant and helper in `web/src/utils/feature-flags.ts`.
3. Wire the server-side gate into:
   - `source.RouteDeps.ContentEnabled` so webhook content deliveries return `200 {"status":"ignored"}` while the experiment is off (lifecycle deliveries still run if needed);
   - `trigger.SourceKindPolicy.ExperimentName` and `RequiredExperiments` (evaluated via `SourceKindPolicy.CheckExperiments`) so neutral authoring handlers, dry-run simulation, and the dispatcher all enforce the same gate;
   - `providerFireAction.sourceEnabled` so outbound provider actions refuse while off;
   - any provider-specific HTTP routes via `requireExperiment`.
4. Wire the web gate into `isEnabled` on every `register*` call in `web/src/components/triggers/<provider>/register.ts` so no UI renders and no provider trigger API requests fire while the experiment is off.

See the [Experiments reference](/scion/reference/experiments/) for registry rules and [Removing an Experiment](/scion/contributing/removing-an-experiment/) when graduating or retiring the flag.

## Checklist: adding a new app-shaped source (Jira example)

An early leaf package for Jira Cloud webhooks already exists at `pkg/hub/trigger/jira/` (pure signature verification, freshness checks, normalization, ADF rendering, and self-actor detection, with `no_hub_import_test.go`). Taking Jira through the full app-shaped source path illustrates every step:

1. **Implement the leaf package (`pkg/hub/trigger/jira/`):**
   - Implement `source.WireVerifier` (using `source.VerifyHMACSHA256Hex` where HMAC-SHA256 applies), `source.InstallationResolver`, `source.Normalizer` (and `source.FinalizingNormalizer` if post-resolution refinement is needed), `source.ActorIdentity`, `source.IdentityMinter`, `source.Readiness`, `source.Presets`, and any `source.ProviderAction` (such as `jira.comment`).
   - Add golden normalization fixtures and a `no_hub_import_test.go` guard keeping the package free of `pkg/hub` and external imports.
2. **Run `RunWireVerifierConformance` against your verifier:**
   - In `pkg/hub/trigger/jira/*_test.go`, call `sourcetest.RunWireVerifierConformance(t, sourcetest.WireVerifierFixture{...})` from `pkg/hub/trigger/source/sourcetest/verifier_conformance.go`.
   - Supply `Verifier`, `Secret`, `NewValidRequest`, `CorruptSignature`, `StripSignature`, and (when applicable) `CorruptPostAuthHeaders`. This verifies fail-closed behaviour on bad/missing signatures, tampered bodies, missing secrets, empty/nil requests, and deterministic non-empty `DedupKey` output.
3. **Wire Hub seam accessors and the shared webhook route (`pkg/hub/`):**
   - Add `pkg/hub/jira_source_seams.go` exposing `JiraSource*()` accessors backed by store lookups and the provider client.
   - Build a `source.RouteDeps` value using the shared `triggerSourceEventSink` (`pkg/hub/trigger_source_sink.go`), rate limiter, audit, and metrics hooks, and mount a thin route handler (`pkg/hub/jira_route.go`) that calls `RouteDeps.ServeHTTP`.
   - Add the route file to `hubSeamOnlyFiles` in `pkg/hub/trigger/source/import_guard_test.go` (and add a seam AST guard if the provider has a Hub client package).
4. **Register source-kind policy, Hub hooks, provider actions, and agent credentials:**
   - Add `pkg/hub/jira_source_registration.go` with a single production `registerJiraTriggerSource()` called from `init()` that calls `trigger.RegisterSourceKind("jira", trigger.SourceKindPolicy{...})` and `RegisterTriggerSourceHub("jira", TriggerSourceHubRegistration{...})`. Every hook function must be a top-level package function (never a closure or bound method value) and `Presets.Catalog` must be stateless.
   - Wrap each `source.ProviderAction` in `providerFireAction` and register it in `Server.registerFireActions` (`pkg/hub/firecore_schedule_adapter.go`). Never add a direct `ProviderAction.Fire` call site; rely on `(*providerFireAction).Fire`.
   - If agents receive Jira credentials on dispatch, implement `CredentialInjector`, call `RegisterCredentialInjector` from `init()`, add the site to `allowedRegisterCredentialInjectorSites` in `pkg/hub/trigger/source_kind_guard_test.go`, and add a failing-mint test.
5. **Write the preset catalog and field-option sources:**
   - Implement `source.Presets` (`List` and `Compile`), using `source.PresetField.Options` (`FieldOptions{Source: "jira.<kind>"}`) for dynamic option pickers.
   - Register the catalog and HTTP compile callback in `TriggerSourceHubRegistration.Presets` so `GET /api/v1/trigger-presets?source=jira` and `POST /api/v1/trigger-presets/compile` dispatch to it without adding a provider branch in `pkg/hub/handlers_trigger_presets.go`.
6. **Add Web Dashboard registrations:**
   - Create `web/src/components/triggers/jira/register.ts` calling:
     - `registerSourceKind('jira', ...)` — set `sourceIdMode`, `defaultTypes`, `isEnabled`, and, if the provider has a dedicated project page, `manage` (optionally with `ManagedRuleLink.detach` for one-way detach to CEL-only rules), `presetIds`, and `createRedirect`;
     - `registerSourceCard('jira', ...)` (lazy-loading the card custom element via `load()`);
     - `registerEventColumns('jira', ...)` and `registerEventDetail('jira', ...)`;
     - `registerActionEditor('jira.comment', ...)` — declare an explicit `ownedKeys` allow-list (never including `FORBIDDEN_ACTION_EDITOR_OWNED_KEYS`: `type`, `command`, `noAuth`, `untrustedVars`) and restrict `sourceKinds: ['jira']` so the action appears only for Jira rules.
   - Add one side-effect import `import './jira/register.js';` in `web/src/components/triggers/source-providers.ts`.
   - If the provider has an **Admin → Integrations** page, register its sections in an ordered lazy-loaded section registry (following `web/src/components/pages/admin-integrations-github-sections.ts`).
   - Keep all generic trigger UI files free of provider identifiers.
7. **Gate behind an experiment:**
   - Register the flag in `pkg/experiments/registry.go`, classify it in `pkg/hub/test_admin_policy.go`, and wire both Hub and Web gates as described in [Experiment gating](#experiment-gating).
8. **Add documentation pages:**
   - Follow the [Docs pages](#docs-pages) list below.

## Docs pages

Follow the operational-mode spine in `docs-site/AGENTS.md` (link, do not duplicate; no screenshots or non-shipped media):

- **Hosted admin setup page** (`docs-site/src/content/docs/hosted/single-node/<provider>.md`): registering the external app, configuring credentials under **Admin → Integrations**, installation sync, and repository/resource routing (modeled on [GitHub App Setup](/scion/hosted/single-node/github-app/)).
- **Hosted user task guide** (`docs-site/src/content/docs/hosted/user/<provider>.md`): connecting a project, managing agent access, and configuring automation on the project provider page (modeled on [Working with GitHub](/scion/hosted/user/github/)).
- **Hosted user triggers reference** (`docs-site/src/content/docs/hosted/user/<provider>-triggers.md`): event types, normalized attributes (checked against the provider's golden fixtures), presets, semantics, limits, and security guidance (modeled on [GitHub triggers reference](/scion/hosted/user/github-triggers/)).
- **Pointer in Triggers & Webhooks:** add one short paragraph in [Triggers & Webhooks](/scion/hosted/user/triggers/) linking to the user guide and triggers reference.
- **Reference and glossary updates:** add the experiment to [Experiments](/scion/reference/experiments/), new routes to [API Reference](/scion/reference/api/), new commands to [CLI Reference](/scion/reference/cli/), any new domain terms to root `GLOSSARY.md` (and its docs projection), and an entry in [Release Notes](/scion/release-notes/).
