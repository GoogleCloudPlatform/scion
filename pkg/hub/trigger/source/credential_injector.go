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

package source

// CredentialInjectorMeta identifies a provider-keyed agent-side credential
// injector (app-shaped-source-seams.md §3).
//
// Dispatch payloads carry hub-layer types (*store.Agent, *api.ScionConfig,
// ResolvedSecret, *HTTPAgentDispatcher) that pkg/hub/trigger/source cannot
// import without violating the import-boundary guard. The runnable hub-layer
// CredentialInjector interface (embedding CredentialInjectorMeta) and its
// provider-keyed registry live in pkg/hub/credential_injector.go.
type CredentialInjectorMeta interface {
	// Provider returns the canonical provider key (e.g. "github", "jira").
	Provider() string
}

// CredentialInjectionResult holds provider-neutral output returned by a single
// CredentialInjector invocation.
type CredentialInjectionResult struct {
	// OwnProjectToken is an optional provider-minted token bound to the agent's
	// own project (never a cross-project token-source token). The hub dispatch
	// runner surfaces non-empty values keyed by Provider() to post-injection
	// hooks such as git remote-restriction checks.
	OwnProjectToken string
}
