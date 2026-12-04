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
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// TestCredentialInjectorRegistry_DeepClonesInlineConfigNestedMaps pins B1
// Security Low-2: even a deliberately non-cloning injector that mutates nested
// InlineConfig maps and slices in place (MCPServers, MCPServers[*].Headers,
// MCPServers[*].Env, MCPServers[*].Args, and InlineConfig.Env) cannot mutate
// Agent.AppliedConfig.InlineConfig.
func TestCredentialInjectorRegistry_DeepClonesInlineConfigNestedMaps(t *testing.T) {
	reg := newCredentialInjectorRegistry()
	reg.Register(&stubCredentialInjector{
		provider: "non-cloning-mutator",
		injectFn: func(_ context.Context, _ *HTTPAgentDispatcher, req *CredentialInjectionRequest) (source.CredentialInjectionResult, error) {
			require.NotNil(t, req.InlineConfig)
			// Mutate every nested map and slice directly in place without cloning.
			req.InlineConfig.Env["EXISTING_ENV"] = "mutated"
			req.InlineConfig.Env["INJECTED_ENV"] = "added"

			existing := req.InlineConfig.MCPServers["existing"]
			existing.Headers["Authorization"] = "Bearer mutated"
			existing.Headers["X-Injected"] = "yes"
			existing.Env["MCP_KEY"] = "mutated"
			existing.Env["MCP_NEW"] = "added"
			existing.Args[0] = "--mutated"
			req.InlineConfig.MCPServers["existing"] = existing

			req.InlineConfig.MCPServers["injected-mcp"] = api.MCPServerConfig{
				Transport: api.MCPTransportStreamableHTTP,
				URL:       "https://mcp.example.test",
				Headers:   map[string]string{"Authorization": "Bearer ${TOKEN}"},
			}

			// Mutate Services env/command, Telemetry.Resource, and Kubernetes maps in place.
			req.InlineConfig.Services[0].Env["SVC_KEY"] = "mutated"
			req.InlineConfig.Services[0].Env["SVC_NEW"] = "added"
			req.InlineConfig.Services[0].Command[0] = "mutated-cmd"
			req.InlineConfig.Telemetry.Resource["service.name"] = "mutated-svc"
			req.InlineConfig.Telemetry.Resource["extra"] = "added"
			req.InlineConfig.Kubernetes.NodeSelector["pool"] = "mutated-pool"
			req.InlineConfig.Kubernetes.NodeSelector["added"] = "yes"
			req.InlineConfig.Kubernetes.Resources.Requests["cpu"] = "99"
			req.InlineConfig.Kubernetes.Resources.Limits["memory"] = "99Gi"

			return source.CredentialInjectionResult{}, nil
		},
	})

	storedInline := &api.ScionConfig{
		Env: map[string]string{
			"EXISTING_ENV": "original",
		},
		MCPServers: map[string]api.MCPServerConfig{
			"existing": {
				Transport: api.MCPTransportStreamableHTTP,
				URL:       "https://existing.example.test",
				Args:      []string{"--original"},
				Env:       map[string]string{"MCP_KEY": "original"},
				Headers:   map[string]string{"Authorization": "Bearer original"},
			},
		},
		Services: []api.ServiceSpec{
			{
				Name:    "sidecar",
				Command: []string{"orig-cmd"},
				Env:     map[string]string{"SVC_KEY": "original"},
			},
		},
		Telemetry: &api.TelemetryConfig{
			Resource: map[string]string{"service.name": "orig-svc"},
		},
		Kubernetes: &api.KubernetesConfig{
			NodeSelector: map[string]string{"pool": "orig-pool"},
			Resources: &api.K8sResources{
				Requests: map[string]string{"cpu": "1"},
				Limits:   map[string]string{"memory": "2Gi"},
			},
		},
	}

	req := &CredentialInjectionRequest{
		Agent: &store.Agent{
			ID:        "agent-low2",
			ProjectID: "proj-low2",
			AppliedConfig: &store.AgentAppliedConfig{
				InlineConfig: storedInline,
			},
		},
		Operation:    "buildCreateRequest",
		ResolvedEnv:  map[string]string{},
		InlineConfig: storedInline, // deliberately pass the exact stored pointer
	}

	reg.Run(t.Context(), &HTTPAgentDispatcher{}, req)

	// The dispatch request received all injector mutations.
	require.NotNil(t, req.InlineConfig)
	assert.NotSame(t, storedInline, req.InlineConfig)
	assert.Equal(t, "mutated", req.InlineConfig.Env["EXISTING_ENV"])
	assert.Equal(t, "added", req.InlineConfig.Env["INJECTED_ENV"])
	assert.Contains(t, req.InlineConfig.MCPServers, "injected-mcp")
	assert.Equal(t, "Bearer mutated", req.InlineConfig.MCPServers["existing"].Headers["Authorization"])
	assert.Equal(t, "mutated", req.InlineConfig.MCPServers["existing"].Env["MCP_KEY"])
	assert.Equal(t, "--mutated", req.InlineConfig.MCPServers["existing"].Args[0])
	assert.Equal(t, "mutated", req.InlineConfig.Services[0].Env["SVC_KEY"])
	assert.Equal(t, "mutated-cmd", req.InlineConfig.Services[0].Command[0])
	assert.Equal(t, "mutated-svc", req.InlineConfig.Telemetry.Resource["service.name"])
	assert.Equal(t, "mutated-pool", req.InlineConfig.Kubernetes.NodeSelector["pool"])
	assert.Equal(t, "99", req.InlineConfig.Kubernetes.Resources.Requests["cpu"])
	assert.Equal(t, "99Gi", req.InlineConfig.Kubernetes.Resources.Limits["memory"])

	// The stored Agent.AppliedConfig.InlineConfig and every nested map/slice
	// must be completely untouched.
	assert.Equal(t, map[string]string{"EXISTING_ENV": "original"}, storedInline.Env)
	assert.NotContains(t, storedInline.MCPServers, "injected-mcp")
	assert.Equal(t, map[string]string{"Authorization": "Bearer original"}, storedInline.MCPServers["existing"].Headers)
	assert.Equal(t, map[string]string{"MCP_KEY": "original"}, storedInline.MCPServers["existing"].Env)
	assert.Equal(t, []string{"--original"}, storedInline.MCPServers["existing"].Args)
	assert.Equal(t, map[string]string{"SVC_KEY": "original"}, storedInline.Services[0].Env)
	assert.Equal(t, []string{"orig-cmd"}, storedInline.Services[0].Command)
	assert.Equal(t, map[string]string{"service.name": "orig-svc"}, storedInline.Telemetry.Resource)
	assert.Equal(t, map[string]string{"pool": "orig-pool"}, storedInline.Kubernetes.NodeSelector)
	assert.Equal(t, map[string]string{"cpu": "1"}, storedInline.Kubernetes.Resources.Requests)
	assert.Equal(t, map[string]string{"memory": "2Gi"}, storedInline.Kubernetes.Resources.Limits)
}

// TestCredentialInjectorRegistry_FailingInjectorRollsBackAdditionsPreservesStripsAndRedactsLogs
// pins B1 Security Info-2 and the runner-enforced fail-closed error contract:
//   - Additions and overwrites to ResolvedEnv, EnvClassifications,
//     ResolvedSecrets, AvailableAsNeededKeys, and InlineConfig are rolled back
//     when an injector returns a non-nil error.
//   - Pre-failure removals/strips stand.
//   - OwnProjectToken from a failing injector is discarded.
//   - Logged warnings contain only redacted error_code / reason (or
//     error_code=unclassified_error + error_type) and never raw wrapped error
//     strings or secret values.
func TestCredentialInjectorRegistry_FailingInjectorRollsBackAdditionsPreservesStripsAndRedactsLogs(t *testing.T) {
	t.Run("typed error rolls back additions, preserves strips, redacts wrapped secret", func(t *testing.T) {
		reg := newCredentialInjectorRegistry()
		reg.Register(&stubCredentialInjector{
			provider: "failing-typed",
			injectFn: func(_ context.Context, _ *HTTPAgentDispatcher, req *CredentialInjectionRequest) (source.CredentialInjectionResult, error) {
				// 1. Legitimate pre-failure strips (must survive rollback).
				delete(req.ResolvedEnv, "STRIPPED_ENV")
				delete(req.EnvClassifications, "STRIPPED_ENV")
				req.ResolvedSecrets = req.ResolvedSecrets[:1]       // drops KEEP_STRIP_SECRET at index 1
				req.AvailableAsNeededKeys = []string{"KEEP_NEEDED"} // drops STRIPPED_NEEDED

				// 2. Partial credential additions/overwrites before failing (must be rolled back).
				req.ResolvedEnv["KEEP_ENV"] = "overwritten-bad"
				req.ResolvedEnv["LEAKED_PARTIAL_ENV"] = "partial-token"
				classifyEnv(&req.EnvClassifications, "KEEP_ENV", api.EnvKindSecretInjected)
				classifyEnv(&req.EnvClassifications, "LEAKED_PARTIAL_ENV", api.EnvKindSecretInjected)
				req.ResolvedSecrets = append(req.ResolvedSecrets, ResolvedSecret{
					Name: "LEAKED_SECRET", Type: store.SecretTypeEnvironment, Target: "LEAKED_SECRET", Value: "bad-val",
				})
				req.AvailableAsNeededKeys = append(req.AvailableAsNeededKeys, "LEAKED_NEEDED")
				req.InlineConfig.MCPServers["leaked-mcp"] = api.MCPServerConfig{URL: "https://leaked.example.test"}
				req.InlineConfig.Env["LEAKED_INLINE"] = "bad"

				return source.CredentialInjectionResult{
						OwnProjectToken: "own-token-must-be-discarded",
					}, &source.CredentialInjectionError{
						Code:   "provider_auth_failed",
						Reason: "upstream token mint failed",
						Err:    errors.New("raw http body echoing super-secret-client-secret-12345"),
					}
			},
		})

		var logBuf bytes.Buffer
		disp := &HTTPAgentDispatcher{
			log: slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})),
		}
		req := &CredentialInjectionRequest{
			Agent:     &store.Agent{ID: "ag-fail", ProjectID: "proj-fail"},
			Operation: "buildCreateRequest",
			ResolvedEnv: map[string]string{
				"KEEP_ENV":     "original-val",
				"STRIPPED_ENV": "must-stay-stripped",
			},
			EnvClassifications: map[string]api.EnvKind{
				"KEEP_ENV":     api.EnvKindPlain,
				"STRIPPED_ENV": api.EnvKindSecretFetchable,
			},
			ResolvedSecrets: []ResolvedSecret{
				{Name: "KEEP_SECRET", Type: store.SecretTypeEnvironment, Target: "KEEP_SECRET", Value: "keep"},
				{Name: "STRIP_SECRET", Type: store.SecretTypeEnvironment, Target: "STRIP_SECRET", Value: "drop"},
			},
			AvailableAsNeededKeys: []string{"KEEP_NEEDED", "STRIPPED_NEEDED"},
			InlineConfig: &api.ScionConfig{
				Env: map[string]string{"ORIG_INLINE": "ok"},
				MCPServers: map[string]api.MCPServerConfig{
					"orig-mcp": {URL: "https://orig.example.test"},
				},
			},
		}

		res := reg.Run(t.Context(), disp, req)

		assert.Empty(t, res.ProjectBoundTokens(), "OwnProjectToken from failing injector must be discarded")

		// Additions/overwrites rolled back; strips preserved.
		assert.Equal(t, map[string]string{"KEEP_ENV": "original-val"}, req.ResolvedEnv)
		assert.Equal(t, map[string]api.EnvKind{"KEEP_ENV": api.EnvKindPlain}, req.EnvClassifications)
		assert.Equal(t, []ResolvedSecret{
			{Name: "KEEP_SECRET", Type: store.SecretTypeEnvironment, Target: "KEEP_SECRET", Value: "keep"},
		}, req.ResolvedSecrets)
		assert.Equal(t, []string{"KEEP_NEEDED"}, req.AvailableAsNeededKeys)
		require.NotNil(t, req.InlineConfig)
		assert.Equal(t, map[string]string{"ORIG_INLINE": "ok"}, req.InlineConfig.Env)
		assert.Contains(t, req.InlineConfig.MCPServers, "orig-mcp")
		assert.NotContains(t, req.InlineConfig.MCPServers, "leaked-mcp")

		// Redacted log assertions.
		logText := logBuf.String()
		assert.Contains(t, logText, "provider=failing-typed")
		assert.Contains(t, logText, "error_code=provider_auth_failed")
		assert.Contains(t, logText, `reason="upstream token mint failed"`)
		assert.NotContains(t, logText, "super-secret-client-secret-12345")
		assert.NotContains(t, logText, "raw http body")
		assert.NotContains(t, logText, "own-token-must-be-discarded")
	})

	t.Run("untyped error is redacted to unclassified_error and never logged verbatim", func(t *testing.T) {
		reg := newCredentialInjectorRegistry()
		reg.Register(&stubCredentialInjector{
			provider: "failing-untyped",
			injectFn: func(_ context.Context, _ *HTTPAgentDispatcher, req *CredentialInjectionRequest) (source.CredentialInjectionResult, error) {
				req.ResolvedEnv["BAD_KEY"] = "bad"
				return source.CredentialInjectionResult{}, errors.New("verbatim-secret-bearer-xyz987")
			},
		})

		var logBuf bytes.Buffer
		disp := &HTTPAgentDispatcher{
			log: slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})),
		}
		req := &CredentialInjectionRequest{
			Agent:       &store.Agent{ID: "ag-untyped", ProjectID: "proj-untyped"},
			Operation:   "DispatchAgentStart",
			ResolvedEnv: map[string]string{"OK": "1"},
		}

		reg.Run(t.Context(), disp, req)

		assert.Equal(t, map[string]string{"OK": "1"}, req.ResolvedEnv)
		logText := logBuf.String()
		assert.Contains(t, logText, "provider=failing-untyped")
		assert.Contains(t, logText, "error_code=unclassified_error")
		assert.Contains(t, logText, "error_type=*errors.errorString")
		assert.NotContains(t, logText, "verbatim-secret-bearer-xyz987")
	})
}
