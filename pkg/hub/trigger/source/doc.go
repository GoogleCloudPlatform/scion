// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package source defines the provider-free interfaces and record types for
// app-shaped external trigger sources (such as GitHub Apps, Jira, or GitLab).
//
// It intentionally imports only the Go standard library and the provider-free
// pkg/hub/hubfire types package, and never imports any provider package (such
// as pkg/hub/trigger/github or pkg/hub/githubapp) or pkg/hub. An
// import-boundary guard test enforces this invariant.
//
// ProviderAction invariant (app-shaped-source-seams.md §2.1):
// ProviderAction.Fire is only ever invoked by the trigger dispatcher inside a
// leased fire row so marker idempotency, attempts, and once-write outcome
// bookkeeping are owned in one place with no second entry point. There is
// exactly one named exception: the dispatcher's AfterRecord hook may invoke
// ProviderAction.Fire for the dispatch_agent ack comment only, after
// FinishTriggerFire, under conditions (i)-(v): (i) caller is still the
// dispatcher, (ii) at most once via the :ack marker without touching the fire
// row's outcome, (iii) ceiling plus live authz re-checked at the hook and
// association re-checked at mint, (iv) bounded with failure recorded on ack
// audit/metrics only, and (v) enforced by a call-site guard test. GitHub's
// github.comment implements ProviderAction in pkg/hub/trigger/github and is
// wired through pkg/hub's generic providerFireAction adapter behind the
// dispatcher's action registry.
//
// Target provenance invariant (app-shaped-source-seams.md §2, carry #7):
// Target values passed to any IdentityMinter must come exclusively from
// InstallationResolver.Targets or a stored-row lookup (such as store.Project),
// never from untrusted request or event input.
//
// CredentialInjector seam (app-shaped-source-seams.md §3, carry #6):
// Provider-neutral agent-side credential injection metadata and result types
// live in this package (credential_injector.go: CredentialInjectorMeta,
// CredentialInjectionResult). Because dispatch payloads carry hub-layer types
// (*store.Agent, *api.ScionConfig, ResolvedSecret, *HTTPAgentDispatcher) that
// this package must not import, the runnable CredentialInjector interface,
// provider-keyed registry, and dispatch runner live in
// pkg/hub/credential_injector.go. Providers register into that registry rather
// than adding provider branches to dispatch (GitHub is registered in
// pkg/hub/github_token_delivery.go). If a provider-neutral repository scope is
// ever needed on CredentialScope, add an additive Repositories []string field
// rather than breaking existing callers.
//
// See Triggers Stage 3 design §16 item 17 and app-shaped-source-seams.md §1–§3.
package source
