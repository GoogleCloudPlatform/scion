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

package runtime_test

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/systemone/egress"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider/jevwire"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
)

func TestRuntime_WithHubScopedCredentialsOnly(t *testing.T) {
	compileBound := func(t *testing.T, instName string) *spec.Compiled {
		t.Helper()
		raw := []byte(`{
			"dialect": "system_one",
			"inputs": ["probe.text"],
			"spec": {
				"version": 1,
				"binding": {"instance": "` + instName + `"},
				"questions": [{"id": "q1", "type": "binary", "instructions": "Check"}],
				"output": {"question": "q1"}
			}
		}`)
		env := spec.ProbeEnvironment()
		compiled, err := spec.Compile(raw, spec.CompileOptions{
			Kind:        spec.KindJudgmentBool,
			Environment: &env,
		})
		require.NoError(t, err)
		return compiled
	}

	tests := []struct {
		name              string
		opts              map[string]string
		hubScopedOnly     bool
		wantClass         runtime.Class
		wantReason        provider.FailReason
		wantSecretReads   int32
		wantProviderCalls int32
		wantValidateErr   bool
	}{
		{
			name:              "hub_only_refuses_project_scoped_before_secret_read",
			opts:              map[string]string{provider.OptionSecretScope: provider.SecretScopeProject},
			hubScopedOnly:     true,
			wantClass:         runtime.ClassFailed,
			wantReason:        provider.FailNoEligibleInstance,
			wantSecretReads:   0,
			wantProviderCalls: 0,
			wantValidateErr:   true,
		},
		{
			name:              "hub_only_refuses_project_or_hub_before_secret_read",
			opts:              map[string]string{provider.OptionSecretScope: provider.SecretScopeProjectOrHub},
			hubScopedOnly:     true,
			wantClass:         runtime.ClassFailed,
			wantReason:        provider.FailNoEligibleInstance,
			wantSecretReads:   0,
			wantProviderCalls: 0,
			wantValidateErr:   true,
		},
		{
			name:              "hub_only_refuses_empty_secret_scope_fail_closed",
			opts:              map[string]string{provider.OptionSecretScope: ""},
			hubScopedOnly:     true,
			wantClass:         runtime.ClassFailed,
			wantReason:        provider.FailNoEligibleInstance,
			wantSecretReads:   0,
			wantProviderCalls: 0,
			wantValidateErr:   true,
		},
		{
			name:              "hub_only_allows_explicit_hub_secret_scope",
			opts:              map[string]string{provider.OptionSecretScope: provider.SecretScopeHub},
			hubScopedOnly:     true,
			wantClass:         runtime.ClassSuccess,
			wantSecretReads:   1,
			wantProviderCalls: 1,
			wantValidateErr:   false,
		},
		{
			name:              "hub_only_allows_instance_managed_no_secret_scope",
			opts:              nil,
			hubScopedOnly:     true,
			wantClass:         runtime.ClassSuccess,
			wantSecretReads:   1,
			wantProviderCalls: 1,
			wantValidateErr:   false,
		},
		{
			name:              "absent_option_preserves_project_scoped_behavior",
			opts:              map[string]string{provider.OptionSecretScope: provider.SecretScopeProject},
			hubScopedOnly:     false,
			wantClass:         runtime.ClassSuccess,
			wantSecretReads:   1,
			wantProviderCalls: 1,
			wantValidateErr:   false,
		},
		{
			name:              "absent_option_preserves_project_or_hub_behavior",
			opts:              map[string]string{provider.OptionSecretScope: provider.SecretScopeProjectOrHub},
			hubScopedOnly:     false,
			wantClass:         runtime.ClassSuccess,
			wantSecretReads:   1,
			wantProviderCalls: 1,
			wantValidateErr:   false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var providerCalls atomic.Int32
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				providerCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{
					"model": "jev-1.14.0",
					"answers": {"q1": {"type": "noul", "noul": 0.92}},
					"usage": {"input_tokens": 10, "output_tokens": 1}
				}`))
			}))
			defer srv.Close()

			var secretReads atomic.Int32
			inst := runtime.Instance{
				ID:       "inst-hub-only-test",
				Name:     "inst-1",
				Revision: 1,
				Adapter:  jevwire.AdapterNameTypeSafe,
				Model:    "jev-1.14.0",
				Endpoint: jevwire.DefaultTypeSafeEndpoint,
				Enabled:  true,
				Auth: runtime.InstanceAuth{
					Kind:       provider.InstanceAuthAPIKey,
					SecretName: "TEST_API_KEY",
				},
				Options: tc.opts,
			}

			rt := runtime.New(
				runtime.Config{
					Instances: runtime.StaticInstances(inst),
					AllowedSecretNames: func(provider.Adapter) []string {
						return []string{"TEST_API_KEY"}
					},
					Credentials: func(ctx context.Context, _ runtime.Instance) (string, error) {
						secretReads.Add(1)
						return "synthetic-secret", nil
					},
				},
				runtime.WithEgressOptionsForTesting(
					egress.WithDialerForTesting(staticPublicResolver{}, hostRoutingDialer{
						targets: map[string]string{"443": srv.Listener.Addr().String()},
					}),
					egress.WithTLSConfigForTesting(&tls.Config{InsecureSkipVerify: true}), //nolint:gosec // offline test TLS server
				),
			)
			t.Cleanup(rt.CloseIdleConnections)

			compiled := compileBound(t, inst.Name)
			ctx := runtime.WithEvalProjectID(context.Background(), "proj-1")
			if tc.hubScopedOnly {
				ctx = runtime.WithHubScopedCredentialsOnly(ctx)
			}

			valErr := rt.ValidateCompiled(ctx, compiled)
			if tc.wantValidateErr {
				require.Error(t, valErr)
			} else {
				require.NoError(t, valErr)
			}

			dec, evalErr := rt.Evaluate(ctx, compiled, runtime.ProbeInput("hello"), runtime.EvalOptions{
				ProjectID: "proj-1",
			})
			if tc.wantClass == runtime.ClassSuccess {
				require.NoError(t, evalErr)
				require.NotNil(t, dec.Eval)
				assert.Equal(t, runtime.ClassSuccess, dec.Eval.Class)
			} else {
				require.Error(t, evalErr)
				require.NotNil(t, dec.Eval)
				assert.Equal(t, tc.wantClass, dec.Eval.Class)
				assert.Equal(t, string(tc.wantReason), dec.Eval.Reason)
			}
			assert.Equal(t, tc.wantSecretReads, secretReads.Load(), "secret reads")
			assert.Equal(t, tc.wantProviderCalls, providerCalls.Load(), "provider calls")
		})
	}
}
