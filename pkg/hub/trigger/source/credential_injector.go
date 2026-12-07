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
	// runner surfaces non-empty values in the registration-ordered
	// ProjectBoundTokens() slice to post-injection hooks such as git
	// remote-restriction checks.
	OwnProjectToken string
	// TokenScopes maps an injected environment variable name (for example
	// "GITHUB_TOKEN") to a stable, non-secret principal scope (for example
	// "app:<installationID>") when the injected value is an ephemeral
	// per-dispatch token. Empty for static credentials or when no ephemeral
	// token was injected.
	TokenScopes map[string]string
}

// CredentialInjectionError is a typed, secret-free error returned by a
// CredentialInjector. The dispatch runner logs only Code and Reason (never raw
// wrapped error text) so upstream HTTP bodies or credential material cannot
// leak into logs.
type CredentialInjectionError struct {
	// Code is a stable machine-readable error class (e.g. "asa_auth_failed",
	// "atlassian_timeout").
	Code string
	// Reason is an optional short, secret-free human summary.
	Reason string
	// Err is the optional underlying cause for programmatic inspection via
	// errors.Is / errors.As. The runner never logs Err verbatim.
	Err error
}

func (e *CredentialInjectionError) Error() string {
	if e == nil {
		return ""
	}
	if e.Reason != "" {
		return e.Code + ": " + e.Reason
	}
	return e.Code
}

func (e *CredentialInjectionError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}
