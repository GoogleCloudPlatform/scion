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
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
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
	// InlineConfig is the optional deep-cloned per-dispatch ScionConfig override
	// (populated on create). The runner deep-clones InlineConfig (including
	// nested maps such as MCPServers, MCPServers[*].Headers/Env, and Env) before
	// invoking any injector so Agent.AppliedConfig.InlineConfig is never aliased
	// or mutated even if an injector writes nested maps in place.
	InlineConfig *api.ScionConfig
}

// CredentialInjectionRunResult aggregates provider-neutral outputs across all
// registered CredentialInjectors for a single dispatch.
type CredentialInjectionRunResult struct {
	// projectBoundTokens holds all non-empty OwnProjectToken values in
	// deterministic injector registration order.
	projectBoundTokens []string
	// tokenScopes maps injected environment variable names to non-secret
	// principal scopes reported by succeeding injectors.
	tokenScopes map[string]string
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

// TokenScope returns the principal scope reported for the given injected
// environment variable name, or "" when none was recorded.
func (r CredentialInjectionRunResult) TokenScope(envKey string) string {
	if len(r.tokenScopes) == 0 {
		return ""
	}
	return r.tokenScopes[envKey]
}

// CredentialInjector injects provider-specific credentials, environment
// variables, secrets, and optional InlineConfig overrides during agent
// dispatch (app-shaped-source-seams.md §3).
//
// Failure isolation and fail-closed contract:
//   - Each registered injector runs independently in deterministic registration
//     order.
//   - Error semantics are fail-closed and runner-enforced: before each injector
//     runs, the runner snapshots ResolvedEnv, EnvClassifications,
//     ResolvedSecrets, AvailableAsNeededKeys, and InlineConfig. On a non-nil
//     error, the runner rolls back any entries the injector added or overwrote
//     while preserving removals/strips performed before the failure, restores
//     InlineConfig to its pre-injector snapshot, discards any OwnProjectToken
//     returned by that injector, continues running remaining injectors, and
//     never blocks the agent dispatch. Injectors should still stage additions
//     and commit only on success as defense in depth.
//   - Injector errors must be typed and redacted (*source.CredentialInjectionError):
//     the runner logs only the safe Code/Reason (or "unclassified_error" with
//     the Go error type for untyped errors) and never logs raw error strings
//     verbatim.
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

func cloneBoolPtr(p *bool) *bool {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneFloat64Ptr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneTelemetryConfig(src *api.TelemetryConfig) *api.TelemetryConfig {
	if src == nil {
		return nil
	}
	t := *src
	t.Enabled = cloneBoolPtr(src.Enabled)
	if src.Cloud != nil {
		c := *src.Cloud
		c.Enabled = cloneBoolPtr(src.Cloud.Enabled)
		if src.Cloud.Headers != nil {
			c.Headers = maps.Clone(src.Cloud.Headers)
		}
		if src.Cloud.TLS != nil {
			tlsCopy := *src.Cloud.TLS
			tlsCopy.Enabled = cloneBoolPtr(src.Cloud.TLS.Enabled)
			tlsCopy.InsecureSkipVerify = cloneBoolPtr(src.Cloud.TLS.InsecureSkipVerify)
			c.TLS = &tlsCopy
		}
		if src.Cloud.Batch != nil {
			b := *src.Cloud.Batch
			c.Batch = &b
		}
		c.GCPProjectID = cloneStringPtr(src.Cloud.GCPProjectID)
		c.CloudLogging = cloneBoolPtr(src.Cloud.CloudLogging)
		if src.Cloud.Logs != nil {
			l := *src.Cloud.Logs
			l.Headers = maps.Clone(src.Cloud.Logs.Headers)
			l.Insecure = cloneBoolPtr(src.Cloud.Logs.Insecure)
			c.Logs = &l
		}
		t.Cloud = &c
	}
	if src.Hub != nil {
		h := *src.Hub
		h.Enabled = cloneBoolPtr(src.Hub.Enabled)
		t.Hub = &h
	}
	if src.Local != nil {
		l := *src.Local
		l.Enabled = cloneBoolPtr(src.Local.Enabled)
		l.Console = cloneBoolPtr(src.Local.Console)
		t.Local = &l
	}
	if src.Filter != nil {
		f := *src.Filter
		f.Enabled = cloneBoolPtr(src.Filter.Enabled)
		f.RespectDebugMode = cloneBoolPtr(src.Filter.RespectDebugMode)
		if src.Filter.Events != nil {
			e := *src.Filter.Events
			if src.Filter.Events.Include != nil {
				e.Include = slices.Clone(src.Filter.Events.Include)
			}
			if src.Filter.Events.Exclude != nil {
				e.Exclude = slices.Clone(src.Filter.Events.Exclude)
			}
			f.Events = &e
		}
		if src.Filter.Attributes != nil {
			a := *src.Filter.Attributes
			if src.Filter.Attributes.Redact != nil {
				a.Redact = slices.Clone(src.Filter.Attributes.Redact)
			}
			if src.Filter.Attributes.Hash != nil {
				a.Hash = slices.Clone(src.Filter.Attributes.Hash)
			}
			f.Attributes = &a
		}
		if src.Filter.Sampling != nil {
			s := *src.Filter.Sampling
			s.Default = cloneFloat64Ptr(src.Filter.Sampling.Default)
			if src.Filter.Sampling.Rates != nil {
				s.Rates = maps.Clone(src.Filter.Sampling.Rates)
			}
			f.Sampling = &s
		}
		t.Filter = &f
	}
	if src.Retention != nil {
		r := *src.Retention
		r.UsageEventsDays = cloneIntPtr(src.Retention.UsageEventsDays)
		r.HourlyRollupsDays = cloneIntPtr(src.Retention.HourlyRollupsDays)
		r.DailyRollupsDays = cloneIntPtr(src.Retention.DailyRollupsDays)
		r.ScopeCountersDays = cloneIntPtr(src.Retention.ScopeCountersDays)
		r.GroupRollupsDays = cloneIntPtr(src.Retention.GroupRollupsDays)
		r.BudgetStateDays = cloneIntPtr(src.Retention.BudgetStateDays)
		r.MeterHealthDays = cloneIntPtr(src.Retention.MeterHealthDays)
		r.BatchSize = cloneIntPtr(src.Retention.BatchSize)
		t.Retention = &r
	}
	if src.Resource != nil {
		t.Resource = maps.Clone(src.Resource)
	}
	return &t
}

func cloneAvatarPrimitives(src []api.AvatarPrimitive) []api.AvatarPrimitive {
	if src == nil {
		return nil
	}
	out := make([]api.AvatarPrimitive, len(src))
	for i, p := range src {
		cp := p
		cp.X = cloneFloat64Ptr(p.X)
		cp.Y = cloneFloat64Ptr(p.Y)
		cp.Width = cloneFloat64Ptr(p.Width)
		cp.Height = cloneFloat64Ptr(p.Height)
		cp.RX = cloneFloat64Ptr(p.RX)
		cp.CX = cloneFloat64Ptr(p.CX)
		cp.CY = cloneFloat64Ptr(p.CY)
		cp.R = cloneFloat64Ptr(p.R)
		cp.StrokeWidth = cloneFloat64Ptr(p.StrokeWidth)
		cp.Opacity = cloneFloat64Ptr(p.Opacity)
		cp.Primitives = cloneAvatarPrimitives(p.Primitives)
		out[i] = cp
	}
	return out
}

func cloneTemplateAvatarConfig(src *api.TemplateAvatarConfig) *api.TemplateAvatarConfig {
	if src == nil {
		return nil
	}
	out := *src
	if src.Portrait != nil {
		p := *src.Portrait
		if src.Portrait.Palettes != nil {
			p.Palettes = make([]api.AvatarPalette, len(src.Portrait.Palettes))
			for i, pal := range src.Portrait.Palettes {
				palCopy := pal
				if pal.Gradients != nil {
					palCopy.Gradients = make(map[string][]api.AvatarGradientStop, len(pal.Gradients))
					for k, stops := range pal.Gradients {
						if stops == nil {
							palCopy.Gradients[k] = nil
							continue
						}
						stopsCopy := make([]api.AvatarGradientStop, len(stops))
						for j, st := range stops {
							stCopy := st
							stCopy.Opacity = cloneFloat64Ptr(st.Opacity)
							stopsCopy[j] = stCopy
						}
						palCopy.Gradients[k] = stopsCopy
					}
				}
				p.Palettes[i] = palCopy
			}
		}
		if src.Portrait.Bodies != nil {
			p.Bodies = make([]api.AvatarBody, len(src.Portrait.Bodies))
			for i, body := range src.Portrait.Bodies {
				bodyCopy := body
				bodyCopy.Shell = cloneAvatarPrimitives(body.Shell)
				bodyCopy.BackAccessories = cloneAvatarPrimitives(body.BackAccessories)
				bodyCopy.FrontAccessories = cloneAvatarPrimitives(body.FrontAccessories)
				bodyCopy.HeroLayers = cloneAvatarPrimitives(body.HeroLayers)
				if body.Gesture != nil {
					g := *body.Gesture
					bodyCopy.Gesture = &g
				}
				p.Bodies[i] = bodyCopy
			}
		}
		out.Portrait = &p
	}
	return &out
}

func deepCloneReflect(v reflect.Value) reflect.Value {
	if !v.IsValid() {
		return v
	}
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			return reflect.Zero(v.Type())
		}
		cp := reflect.New(v.Type().Elem())
		cp.Elem().Set(deepCloneReflect(v.Elem()))
		return cp
	case reflect.Slice:
		if v.IsNil() {
			return reflect.Zero(v.Type())
		}
		cp := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		for i := 0; i < v.Len(); i++ {
			cp.Index(i).Set(deepCloneReflect(v.Index(i)))
		}
		return cp
	case reflect.Map:
		if v.IsNil() {
			return reflect.Zero(v.Type())
		}
		cp := reflect.MakeMapWithSize(v.Type(), v.Len())
		iter := v.MapRange()
		for iter.Next() {
			cp.SetMapIndex(deepCloneReflect(iter.Key()), deepCloneReflect(iter.Value()))
		}
		return cp
	case reflect.Struct:
		cp := reflect.New(v.Type()).Elem()
		cp.Set(v)
		for i := 0; i < v.NumField(); i++ {
			if cp.Field(i).CanSet() {
				cp.Field(i).Set(deepCloneReflect(v.Field(i)))
			}
		}
		return cp
	default:
		return v
	}
}

// cloneInlineConfig returns a deep copy of src so injectors cannot alias or
// mutate Agent.AppliedConfig.InlineConfig (including nested maps, slices, and
// pointers such as MCPServers, MCPServers[*].Headers, MCPServers[*].Env, Env,
// Kubernetes, Telemetry, Secrets, ClearedFields, ChangedFields, and Info).
func cloneInlineConfig(src *api.ScionConfig) *api.ScionConfig {
	if src == nil {
		return nil
	}
	out := *src
	if src.Env != nil {
		out.Env = maps.Clone(src.Env)
	}
	if src.Volumes != nil {
		out.Volumes = slices.Clone(src.Volumes)
	}
	out.Detached = cloneBoolPtr(src.Detached)
	if src.CommandArgs != nil {
		out.CommandArgs = slices.Clone(src.CommandArgs)
	}
	if src.SparsePaths != nil {
		out.SparsePaths = slices.Clone(src.SparsePaths)
	}
	out.ThinkingLevel = cloneIntPtr(src.ThinkingLevel)
	out.GitIdentity = src.GitIdentity.Clone()
	if src.Kubernetes != nil {
		k := *src.Kubernetes
		if src.Kubernetes.Resources != nil {
			r := *src.Kubernetes.Resources
			if src.Kubernetes.Resources.Requests != nil {
				r.Requests = maps.Clone(src.Kubernetes.Resources.Requests)
			}
			if src.Kubernetes.Resources.Limits != nil {
				r.Limits = maps.Clone(src.Kubernetes.Resources.Limits)
			}
			k.Resources = &r
		}
		if src.Kubernetes.NodeSelector != nil {
			k.NodeSelector = maps.Clone(src.Kubernetes.NodeSelector)
		}
		if src.Kubernetes.Tolerations != nil {
			k.Tolerations = slices.Clone(src.Kubernetes.Tolerations)
		}
		k.SafeToEvict = cloneBoolPtr(src.Kubernetes.SafeToEvict)
		out.Kubernetes = &k
	}
	if src.Substrate != nil {
		sub := *src.Substrate
		out.Substrate = &sub
	}
	if src.Resources != nil {
		r := *src.Resources
		out.Resources = &r
	}
	if src.Services != nil {
		out.Services = make([]api.ServiceSpec, len(src.Services))
		for i, svc := range src.Services {
			svcCopy := svc
			if svc.Command != nil {
				svcCopy.Command = slices.Clone(svc.Command)
			}
			if svc.Env != nil {
				svcCopy.Env = maps.Clone(svc.Env)
			}
			if svc.ReadyCheck != nil {
				rc := *svc.ReadyCheck
				svcCopy.ReadyCheck = &rc
			}
			out.Services[i] = svcCopy
		}
	}
	if src.MCPServers != nil {
		out.MCPServers = make(map[string]api.MCPServerConfig, len(src.MCPServers))
		for name, srv := range src.MCPServers {
			srvCopy := srv
			if srv.Args != nil {
				srvCopy.Args = slices.Clone(srv.Args)
			}
			if srv.Env != nil {
				srvCopy.Env = maps.Clone(srv.Env)
			}
			if srv.Headers != nil {
				srvCopy.Headers = maps.Clone(srv.Headers)
			}
			out.MCPServers[name] = srvCopy
		}
	}
	out.MaxTurns = cloneIntPtr(src.MaxTurns)
	out.MaxModelCalls = cloneIntPtr(src.MaxModelCalls)
	if src.Hub != nil {
		h := *src.Hub
		out.Hub = &h
	}
	out.Telemetry = cloneTelemetryConfig(src.Telemetry)
	if src.Secrets != nil {
		out.Secrets = make([]api.RequiredSecret, len(src.Secrets))
		for i, sec := range src.Secrets {
			secCopy := sec
			if sec.AlternativeEnvKeys != nil {
				secCopy.AlternativeEnvKeys = slices.Clone(sec.AlternativeEnvKeys)
			}
			out.Secrets[i] = secCopy
		}
	}
	if src.Skills != nil {
		out.Skills = slices.Clone(src.Skills)
	}
	if src.AgentPlugins != nil {
		out.AgentPlugins = slices.Clone(src.AgentPlugins)
	}
	if src.ClearedFields != nil {
		out.ClearedFields = slices.Clone(src.ClearedFields)
	}
	if src.ChangedFields != nil {
		out.ChangedFields = slices.Clone(src.ChangedFields)
	}
	out.Avatar = cloneTemplateAvatarConfig(src.Avatar)
	if src.Info != nil {
		out.Info = deepCloneReflect(reflect.ValueOf(src.Info)).Interface().(*api.AgentInfo)
	}
	return &out
}

type credentialInjectionSnapshot struct {
	env          map[string]string
	classes      map[string]api.EnvKind
	secrets      []ResolvedSecret
	asNeededKeys []string
	inlineConfig *api.ScionConfig
}

func snapshotCredentialRequest(req *CredentialInjectionRequest) credentialInjectionSnapshot {
	return credentialInjectionSnapshot{
		env:          maps.Clone(req.ResolvedEnv),
		classes:      maps.Clone(req.EnvClassifications),
		secrets:      slices.Clone(req.ResolvedSecrets),
		asNeededKeys: slices.Clone(req.AvailableAsNeededKeys),
		inlineConfig: cloneInlineConfig(req.InlineConfig),
	}
}

// rollbackCredentialAdditions reverts any entries added or overwritten by a
// failing injector while preserving removals/strips performed before failure.
func rollbackCredentialAdditions(req *CredentialInjectionRequest, snap credentialInjectionSnapshot) {
	if req.ResolvedEnv == nil {
		req.ResolvedEnv = make(map[string]string)
	}
	for k := range req.ResolvedEnv {
		if orig, existed := snap.env[k]; existed {
			req.ResolvedEnv[k] = orig
		} else {
			delete(req.ResolvedEnv, k)
		}
	}

	if req.EnvClassifications == nil {
		req.EnvClassifications = make(map[string]api.EnvKind)
	}
	for k := range req.EnvClassifications {
		if orig, existed := snap.classes[k]; existed {
			req.EnvClassifications[k] = orig
		} else {
			delete(req.EnvClassifications, k)
		}
	}

	if len(req.ResolvedSecrets) > 0 {
		remaining := make(map[ResolvedSecret]int, len(snap.secrets))
		for _, s := range snap.secrets {
			remaining[s]++
		}
		kept := make([]ResolvedSecret, 0, len(req.ResolvedSecrets))
		for _, s := range req.ResolvedSecrets {
			if remaining[s] > 0 {
				remaining[s]--
				kept = append(kept, s)
			}
		}
		if len(kept) == 0 {
			req.ResolvedSecrets = nil
		} else {
			req.ResolvedSecrets = kept
		}
	}

	if len(req.AvailableAsNeededKeys) > 0 {
		remaining := make(map[string]int, len(snap.asNeededKeys))
		for _, k := range snap.asNeededKeys {
			remaining[k]++
		}
		kept := make([]string, 0, len(req.AvailableAsNeededKeys))
		for _, k := range req.AvailableAsNeededKeys {
			if remaining[k] > 0 {
				remaining[k]--
				kept = append(kept, k)
			}
		}
		if len(kept) == 0 {
			req.AvailableAsNeededKeys = nil
		} else {
			req.AvailableAsNeededKeys = kept
		}
	}

	req.InlineConfig = snap.inlineConfig
}

// Run invokes every registered CredentialInjector in deterministic registration
// order. Nil ResolvedEnv and EnvClassifications maps on req are initialized and
// InlineConfig is deep-cloned before the first injector runs. Each injector
// failure is isolated and fail-closed: any additions or overwrites performed by
// the failing injector are rolled back (preserving pre-failure strips),
// InlineConfig is restored to its pre-injector snapshot, its OwnProjectToken is
// discarded, a redacted warning is logged, remaining injectors still run, and
// agent dispatch proceeds.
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
	req.InlineConfig = cloneInlineConfig(req.InlineConfig)

	injectors := r.snapshot()
	var result CredentialInjectionRunResult
	for _, inj := range injectors {
		provider := strings.TrimSpace(inj.Provider())
		snap := snapshotCredentialRequest(req)
		res, err := inj.Inject(ctx, d, req)
		if err != nil {
			rollbackCredentialAdditions(req, snap)
			if d != nil && d.log != nil {
				var projectID, agentID string
				if req.Agent != nil {
					projectID = req.Agent.ProjectID
					agentID = req.Agent.ID
				}
				var injErr *source.CredentialInjectionError
				if errors.As(err, &injErr) && injErr != nil {
					code := strings.TrimSpace(injErr.Code)
					if code == "" {
						code = "unclassified_error"
					}
					args := []any{
						"provider", provider,
						"project_id", projectID,
						"agent_id", agentID,
						"error_code", code,
					}
					if reason := strings.TrimSpace(injErr.Reason); reason != "" {
						args = append(args, "reason", reason)
					}
					d.log.Warn(req.Operation+": credential injector failed; continuing dispatch", args...)
				} else {
					d.log.Warn(req.Operation+": credential injector failed; continuing dispatch",
						"provider", provider,
						"project_id", projectID,
						"agent_id", agentID,
						"error_code", "unclassified_error",
						"error_type", fmt.Sprintf("%T", err),
					)
				}
			}
			continue
		}
		if res.OwnProjectToken != "" {
			result.projectBoundTokens = append(result.projectBoundTokens, res.OwnProjectToken)
		}
		for k, v := range res.TokenScopes {
			if k == "" || v == "" {
				continue
			}
			if result.tokenScopes == nil {
				result.tokenScopes = make(map[string]string, len(res.TokenScopes))
			}
			result.tokenScopes[k] = v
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
