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

package hub

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// CredentialInjectionRequest carries the mutable agent dispatch payload passed
// to each registered CredentialInjector.
//
// Injectors may:
//   - read Agent, Operation, and dispatcher dependencies (store, minters,
//     experiment flags, logger);
//   - set or delete entries in ResolvedEnv and EnvClassifications;
//   - filter or append entries in ResolvedSecrets and AvailableAsNeededKeys;
//   - clone and update InlineConfig (for example, staging a provider MCP server
//     entry) without ever mutating Agent.AppliedConfig.InlineConfig.
type CredentialInjectionRequest struct {
	// Agent is the agent being dispatched. Treat Agent and Agent.AppliedConfig
	// as read-only.
	Agent *store.Agent
	// Operation names the dispatch path for logging (e.g. "buildCreateRequest",
	// "DispatchAgentStart", "DispatchAgentRestart").
	Operation string
	// ResolvedEnv is the mutable container environment map. May be nil if the
	// caller has not initialized it.
	ResolvedEnv map[string]string
	// EnvClassifications records sensitivity classifications for keys in
	// ResolvedEnv. Injectors should update it via classifyEnv.
	EnvClassifications map[string]api.EnvKind
	// ResolvedSecrets is the mutable slice of resolved secrets to deliver.
	ResolvedSecrets []ResolvedSecret
	// AvailableAsNeededKeys is the mutable list of as-needed secret targets
	// (populated on create; nil on start/restart).
	AvailableAsNeededKeys []string
	// InlineConfig is the optional cloned per-dispatch ScionConfig override
	// (populated on create). Injectors that modify InlineConfig must clone it
	// (and any nested maps such as MCPServers) rather than mutating the stored
	// agent record.
	InlineConfig *api.ScionConfig
}

// CredentialInjectionRunResult aggregates provider-neutral outputs across all
// registered CredentialInjectors for a single dispatch.
type CredentialInjectionRunResult struct {
	// OwnProjectTokens maps each provider key to the non-empty OwnProjectToken
	// returned by that provider's injector, if any.
	OwnProjectTokens map[string]string
	// projectBoundTokens holds all non-empty OwnProjectToken values in
	// deterministic injector registration order.
	projectBoundTokens []string
}

// OwnProjectToken returns the own-project token reported by provider, or "".
func (r CredentialInjectionRunResult) OwnProjectToken(provider string) string {
	if r.OwnProjectTokens == nil {
		return ""
	}
	return r.OwnProjectTokens[provider]
}

// ProjectBoundTokens returns all non-empty own-project tokens reported by
// registered injectors, in deterministic registration order. Callers in neutral
// dispatch code use this instead of looking up a specific provider key.
func (r CredentialInjectionRunResult) ProjectBoundTokens() []string {
	if len(r.projectBoundTokens) == 0 {
		return nil
	}
	return append([]string(nil), r.projectBoundTokens...)
}

// CredentialInjector injects provider-specific credentials, environment
// variables, secrets, and optional InlineConfig overrides during agent
// dispatch (app-shaped-source-seams.md §3).
//
// Failure isolation and fail-closed contract:
//   - Each registered injector runs independently in deterministic registration
//     order.
//   - Error semantics are fail-closed and injector-owned: on error, the request
//     must contain no credential material the injector added (env keys, secrets,
//     as-needed keys, InlineConfig entries, or token); removals/strips performed
//     before the failure stand. Injectors must stage additions and commit them
//     only on success (e.g. clone InlineConfig and swap it in on success).
//   - Injector errors must not embed credential values (the runner logs err
//     verbatim).
//   - The runner performs no rollback: on a non-nil error it logs a warning,
//     discards any OwnProjectToken returned by that injector, continues running
//     remaining injectors, and never blocks the agent dispatch.
type CredentialInjector interface {
	source.CredentialInjectorMeta
	Inject(ctx context.Context, d *HTTPAgentDispatcher, req *CredentialInjectionRequest) (source.CredentialInjectionResult, error)
}

type credentialInjectorRegistry struct {
	mu        sync.RWMutex
	injectors map[string]CredentialInjector
	order     []string
}

func newCredentialInjectorRegistry() *credentialInjectorRegistry {
	return &credentialInjectorRegistry{
		injectors: make(map[string]CredentialInjector),
	}
}

var defaultCredentialInjectorRegistry = newCredentialInjectorRegistry()

func credentialInjectorEqual(a, b CredentialInjector) bool {
	if a == nil || b == nil {
		return a == b
	}
	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	if ta != tb {
		return false
	}
	if ta.Comparable() {
		return a == b
	}
	return false
}

// Register registers injector under its canonical provider key. Re-registering
// an identical injector for the same provider is a no-op; registering a nil
// injector, an empty provider key, or a conflicting injector for an
// already-registered provider panics.
func (r *credentialInjectorRegistry) Register(injector CredentialInjector) {
	if injector == nil {
		panic("hub: nil CredentialInjector")
	}
	provider := strings.TrimSpace(injector.Provider())
	if provider == "" {
		panic("hub: empty CredentialInjector provider")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if existing, exists := r.injectors[provider]; exists {
		if credentialInjectorEqual(existing, injector) {
			return
		}
		panic(fmt.Sprintf("hub: conflicting CredentialInjector registration for provider %q", provider))
	}
	r.order = append(r.order, provider)
	r.injectors[provider] = injector
}

// Lookup returns the registered CredentialInjector for provider.
func (r *credentialInjectorRegistry) Lookup(provider string) (CredentialInjector, bool) {
	r.mu.RLock()
	inj, ok := r.injectors[strings.TrimSpace(provider)]
	r.mu.RUnlock()
	return inj, ok
}

// Providers returns registered provider keys in deterministic registration order.
func (r *credentialInjectorRegistry) Providers() []string {
	r.mu.RLock()
	out := append([]string(nil), r.order...)
	r.mu.RUnlock()
	return out
}

// snapshot returns registered injectors in deterministic registration order.
func (r *credentialInjectorRegistry) snapshot() []CredentialInjector {
	r.mu.RLock()
	out := make([]CredentialInjector, 0, len(r.order))
	for _, p := range r.order {
		if inj := r.injectors[p]; inj != nil {
			out = append(out, inj)
		}
	}
	r.mu.RUnlock()
	return out
}

// Run invokes every registered CredentialInjector in deterministic registration
// order. Nil ResolvedEnv and EnvClassifications maps on req are initialized
// before the first injector runs. Each injector failure is isolated: a returned
// error is logged as a warning, its OwnProjectToken is discarded, remaining
// injectors still run, and agent dispatch proceeds without rollback.
func (r *credentialInjectorRegistry) Run(ctx context.Context, d *HTTPAgentDispatcher, req *CredentialInjectionRequest) CredentialInjectionRunResult {
	if req == nil {
		return CredentialInjectionRunResult{}
	}
	if req.ResolvedEnv == nil {
		req.ResolvedEnv = make(map[string]string)
	}
	if req.EnvClassifications == nil {
		req.EnvClassifications = make(map[string]api.EnvKind)
	}
	injectors := r.snapshot()
	var result CredentialInjectionRunResult
	for _, inj := range injectors {
		provider := strings.TrimSpace(inj.Provider())
		res, err := inj.Inject(ctx, d, req)
		if err != nil {
			if d != nil && d.log != nil {
				var projectID, agentID string
				if req.Agent != nil {
					projectID = req.Agent.ProjectID
					agentID = req.Agent.ID
				}
				d.log.Warn(req.Operation+": credential injector failed; continuing dispatch",
					"provider", provider,
					"project_id", projectID,
					"agent_id", agentID,
					"error", err,
				)
			}
			continue
		}
		if res.OwnProjectToken != "" {
			if result.OwnProjectTokens == nil {
				result.OwnProjectTokens = make(map[string]string, 1)
			}
			result.OwnProjectTokens[provider] = res.OwnProjectToken
			result.projectBoundTokens = append(result.projectBoundTokens, res.OwnProjectToken)
		}
	}
	return result
}

// RegisterCredentialInjector registers an agent-side CredentialInjector in the
// default hub registry. Re-registering an identical injector is a no-op;
// registering a nil injector, an empty provider key, or a conflicting injector
// for an already-registered provider panics.
func RegisterCredentialInjector(injector CredentialInjector) {
	defaultCredentialInjectorRegistry.Register(injector)
}

// LookupCredentialInjector returns the registered CredentialInjector for
// provider from the default hub registry.
func LookupCredentialInjector(provider string) (CredentialInjector, bool) {
	return defaultCredentialInjectorRegistry.Lookup(provider)
}

// RegisteredCredentialInjectors returns the provider keys registered in the
// default hub registry in deterministic registration order.
func RegisteredCredentialInjectors() []string {
	return defaultCredentialInjectorRegistry.Providers()
}

// RegisterTestCredentialInjector installs injector in the default registry for
// the duration of test t and restores the previous registry state in t.Cleanup.
func RegisterTestCredentialInjector(t trigger.TestCleanup, injector CredentialInjector) {
	t.Helper()
	if injector == nil {
		panic("hub: nil CredentialInjector")
	}
	provider := strings.TrimSpace(injector.Provider())
	if provider == "" {
		panic("hub: empty CredentialInjector provider")
	}
	r := defaultCredentialInjectorRegistry
	r.mu.Lock()
	prev, hadPrev := r.injectors[provider]
	prevOrder := append([]string(nil), r.order...)
	if !hadPrev {
		r.order = append(r.order, provider)
	}
	r.injectors[provider] = injector
	r.mu.Unlock()

	t.Cleanup(func() {
		r.mu.Lock()
		if hadPrev {
			r.injectors[provider] = prev
		} else {
			delete(r.injectors, provider)
		}
		r.order = prevOrder
		r.mu.Unlock()
	})
}

// runCredentialInjectors executes all registered CredentialInjectors in
// deterministic registration order for one agent dispatch.
func (d *HTTPAgentDispatcher) runCredentialInjectors(ctx context.Context, req *CredentialInjectionRequest) CredentialInjectionRunResult {
	return defaultCredentialInjectorRegistry.Run(ctx, d, req)
}
