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

package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	goruntime "runtime"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	scionruntime "github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/runtimebroker"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRequireImageRegistryForBroker_NoRegistry(t *testing.T) {
	// Ensure no env vars provide a registry.
	t.Setenv("SCION_IMAGE_REGISTRY", "")
	t.Setenv("SCION_MAINTENANCE_IMAGE_REGISTRY", "")

	// Point HOME at an empty temp dir so settings.yaml is absent.
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Chdir(tmpHome)

	err := requireImageRegistryForBroker()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "image_registry is not configured")
	assert.Contains(t, err.Error(), "SCION_IMAGE_REGISTRY")
}

// TestBrokerRegistryMissingError_ActionableHint: the error, shared by the
// server and the standalone broker, names the setting and the env var, how
// to set the env var in a shell and for a service, the local-store value
// and a restart (ptone/scion#7183). It pins tokens, not line wraps.
func TestBrokerRegistryMissingError_ActionableHint(t *testing.T) {
	t.Setenv("SCION_MAINTENANCE_IMAGE_REGISTRY", "")

	msg := brokerRegistryMissingError().Error()
	for _, want := range []string{
		"image_registry is not configured, but the runtime broker requires it.",
		"image_registry in settings.yaml",
		"scion config set --global image_registry <your-registry>",
		"export SCION_IMAGE_REGISTRY=<your-registry>",
		"SCION_IMAGE_REGISTRY=<your-registry> to its environment file",
		"hub.env",
		"localhost/scion",
		"restart",
		"server or broker",
		"See image-build/README.md",
	} {
		assert.Contains(t, msg, want)
	}
	assert.NotContains(t, msg, "wizard")
}

func TestRequireImageRegistryForBroker_EnvVar(t *testing.T) {
	t.Setenv("SCION_IMAGE_REGISTRY", "ghcr.io/test")

	err := requireImageRegistryForBroker()
	assert.NoError(t, err)
}

// TestRequireImageRegistryForBroker_MaintenanceEnvVarIsNotASource: the
// maintenance registry applies to maintenance builds only, so it does not
// satisfy the broker check, and the error names the replacement
// (ptone/scion#3916). The broker and hosted error never mentions the
// setup wizard, which neither has.
func TestRequireImageRegistryForBroker_MaintenanceEnvVarIsNotASource(t *testing.T) {
	t.Setenv("SCION_IMAGE_REGISTRY", "")
	t.Setenv("SCION_MAINTENANCE_IMAGE_REGISTRY", "ghcr.io/test-maintenance")

	// Point HOME at an empty temp dir so settings.yaml is absent.
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Chdir(tmpHome)

	err := requireImageRegistryForBroker()
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "SCION_MAINTENANCE_IMAGE_REGISTRY now applies only to maintenance builds; set SCION_IMAGE_REGISTRY or image_registry in settings.yaml")
		assert.NotContains(t, err.Error(), "wizard")
	}

	t.Setenv("SCION_MAINTENANCE_IMAGE_REGISTRY", "")
	err = requireImageRegistryForBroker()
	if assert.Error(t, err) {
		assert.NotContains(t, err.Error(), "SCION_MAINTENANCE_IMAGE_REGISTRY")
	}
}

func TestRequireImageRegistryForBroker_Settings(t *testing.T) {
	// Use t.Setenv to register cleanup (restores original values when test
	// ends), then unset the env vars so the koanf env loader does not
	// override the settings file value with an empty string.
	t.Setenv("SCION_IMAGE_REGISTRY", "")
	t.Setenv("SCION_MAINTENANCE_IMAGE_REGISTRY", "")
	if err := os.Unsetenv("SCION_IMAGE_REGISTRY"); err != nil {
		t.Fatalf("failed to unsetenv SCION_IMAGE_REGISTRY: %v", err)
	}
	if err := os.Unsetenv("SCION_MAINTENANCE_IMAGE_REGISTRY"); err != nil {
		t.Fatalf("failed to unsetenv SCION_MAINTENANCE_IMAGE_REGISTRY: %v", err)
	}

	// Create a temp home with settings.yaml containing image_registry.
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	scionDir := filepath.Join(tmpHome, ".scion")
	if err := os.MkdirAll(scionDir, 0755); err != nil {
		t.Fatalf("failed to create test .scion dir: %v", err)
	}
	settingsContent := "schema_version: \"1\"\nimage_registry: ghcr.io/from-settings\n"
	if err := os.WriteFile(filepath.Join(scionDir, "settings.yaml"), []byte(settingsContent), 0644); err != nil {
		t.Fatalf("failed to write test settings: %v", err)
	}

	// Change to the temp home so LoadEffectiveSettings doesn't find
	// the workspace project root's .scion directory.
	t.Chdir(tmpHome)

	err := requireImageRegistryForBroker()
	assert.NoError(t, err)
}

func TestRuntimeTypeRequiresImageRegistry(t *testing.T) {
	tests := []struct {
		runtimeType string
		want        bool
	}{
		// Runtimes where registry rewriting does not apply.
		{runtimeType: "substrate", want: false},
		{runtimeType: "SUBSTRATE", want: false},
		{runtimeType: "  substrate  ", want: false},
		{runtimeType: "cloudrun-sandbox", want: false},
		{runtimeType: "CloudRun-Sandbox", want: false},

		// Runtimes that pull short-form images rewritten via RewriteImageRegistry.
		{runtimeType: "docker", want: true},
		{runtimeType: "podman", want: true},
		{runtimeType: "container", want: true},
		{runtimeType: "kubernetes", want: true},
		{runtimeType: "k8s", want: true},
		{runtimeType: "remote", want: true},
		{runtimeType: "cloudrun", want: true},
		{runtimeType: "cloudrun-instances", want: true},

		// Unresolved or unknown runtime types fail closed.
		{runtimeType: "auto", want: true},
		{runtimeType: "local", want: true},
		{runtimeType: "", want: true},
		{runtimeType: "unknown-runtime", want: true},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("%q", tt.runtimeType), func(t *testing.T) {
			assert.Equal(t, tt.want, runtimeTypeRequiresImageRegistry(tt.runtimeType))
		})
	}
}

func TestRequireImageRegistryForBroker_RuntimeAware(t *testing.T) {
	unsetRegistryEnv := func(t *testing.T) {
		t.Helper()
		t.Setenv("SCION_IMAGE_REGISTRY", "")
		t.Setenv("SCION_MAINTENANCE_IMAGE_REGISTRY", "")
		require.NoError(t, os.Unsetenv("SCION_IMAGE_REGISTRY"))
		require.NoError(t, os.Unsetenv("SCION_MAINTENANCE_IMAGE_REGISTRY"))
	}

	tests := []struct {
		name         string
		settingsYAML string
		wantErr      bool
	}{
		{
			name: "substrate runtime skips image_registry requirement",
			settingsYAML: `schema_version: "1"
active_profile: substrate
runtimes:
  substrate-prod:
    type: substrate
    substrate:
      api_endpoint: api.ate-system.svc:443
      router_endpoint: https://atenet-router.ate-system.svc
profiles:
  substrate:
    runtime: substrate-prod
`,
			wantErr: false,
		},
		{
			name: "cloudrun-sandbox runtime skips image_registry requirement",
			settingsYAML: `schema_version: "1"
active_profile: default
runtimes:
  cloudrun-sandbox:
    type: cloudrun-sandbox
profiles:
  default:
    runtime: cloudrun-sandbox
`,
			wantErr: false,
		},
		{
			name: "docker runtime requires image_registry",
			settingsYAML: `schema_version: "1"
active_profile: local
runtimes:
  docker:
    type: docker
profiles:
  local:
    runtime: docker
`,
			wantErr: true,
		},
		{
			name: "podman runtime requires image_registry",
			settingsYAML: `schema_version: "1"
active_profile: local
runtimes:
  podman:
    type: podman
profiles:
  local:
    runtime: podman
`,
			wantErr: true,
		},
		{
			name: "kubernetes runtime requires image_registry",
			settingsYAML: `schema_version: "1"
active_profile: k8s
runtimes:
  k8s:
    type: kubernetes
profiles:
  k8s:
    runtime: k8s
`,
			wantErr: true,
		},
		{
			name: "cloudrun runtime requires image_registry",
			settingsYAML: `schema_version: "1"
active_profile: cr
runtimes:
  cr:
    type: cloudrun
profiles:
  cr:
    runtime: cr
`,
			wantErr: true,
		},
		{
			name: "cloudrun-instances runtime requires image_registry",
			settingsYAML: `schema_version: "1"
active_profile: cri
runtimes:
  cri:
    type: cloudrun-instances
profiles:
  cri:
    runtime: cri
`,
			wantErr: true,
		},
		{
			name: "flat broker instances all substrate or sandbox skips image_registry",
			settingsYAML: `schema_version: "1"
server:
  broker:
    instances:
      - key: sub-1
        name: sub-1
        runtime_target:
          type: substrate
      - key: crs-1
        name: crs-1
        runtime_target:
          type: cloudrun-sandbox
`,
			wantErr: false,
		},
		{
			name: "flat broker instances with docker requires image_registry",
			settingsYAML: `schema_version: "1"
server:
  broker:
    instances:
      - key: sub-1
        name: sub-1
        runtime_target:
          type: substrate
      - key: doc-1
        name: doc-1
        runtime_target:
          type: docker
`,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			unsetRegistryEnv(t)
			tmpHome := t.TempDir()
			t.Setenv("HOME", tmpHome)
			globalDir := filepath.Join(tmpHome, ".scion")
			require.NoError(t, os.MkdirAll(globalDir, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(tt.settingsYAML), 0o644))
			t.Chdir(tmpHome)

			err := requireImageRegistryForBroker()
			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "image_registry is not configured")
			} else {
				assert.NoError(t, err)
			}

			// Server startup calls requireImageRegistryForBrokerAt(globalDir) directly.
			errAt := requireImageRegistryForBrokerAt(globalDir)
			if tt.wantErr {
				require.Error(t, errAt)
				assert.Contains(t, errAt.Error(), "image_registry is not configured")
			} else {
				assert.NoError(t, errAt)
			}
		})
	}
}

func TestCloudRunLogicalBrokerIDIsDeterministic(t *testing.T) {
	settings := &config.VersionedSettings{
		ActiveProfile: "default",
		Profiles: map[string]config.V1ProfileConfig{
			"default": {Runtime: "cloudrun"},
		},
		Runtimes: map[string]config.V1RuntimeConfig{
			"cloudrun": {
				Type: "cloudrun",
				CloudRun: &config.CloudRunConfig{
					ProjectID: "test-project",
					Location:  "us-central1",
				},
			},
		},
	}
	rt := &scionruntime.MockRuntime{NameFunc: func() string { return "cloudrun" }}

	id1, err1 := deriveCloudRunLogicalBrokerID(settings, rt)
	assert.NoError(t, err1)
	id2, err2 := deriveCloudRunLogicalBrokerID(settings, rt)
	assert.NoError(t, err2)

	assert.NotEmpty(t, id1)
	assert.Equal(t, id1, id2)
}

func TestCloudRunLogicalBrokerIDWorksForCloudRunInstances(t *testing.T) {
	settings := &config.VersionedSettings{
		ActiveProfile: "default",
		Profiles: map[string]config.V1ProfileConfig{
			"default": {Runtime: "cr"},
		},
		Runtimes: map[string]config.V1RuntimeConfig{
			"cr": {
				Type: "cloudrun-instances",
				CloudRunInstances: &config.V1CloudRunInstancesConfig{
					ProjectID: "instances-project",
					Region:    "us-central1",
				},
			},
		},
	}
	rt := &scionruntime.MockRuntime{NameFunc: func() string { return "cloudrun" }}

	id, err := deriveCloudRunLogicalBrokerID(settings, rt)
	assert.NoError(t, err)
	assert.NotEmpty(t, id)

	// Verify deterministic: same config → same ID
	id2, err2 := deriveCloudRunLogicalBrokerID(settings, rt)
	assert.NoError(t, err2)
	assert.Equal(t, id, id2)
}

func TestResolveBrokerIDPrefersConfiguredIDOverDefault(t *testing.T) {
	cfg := &config.GlobalConfig{}
	settings := &config.Settings{
		Hub: &config.HubClientConfig{BrokerID: "configured-broker"},
	}

	got, err := resolveBrokerID(context.Background(), cfg, settings, nil, isolatedGlobalDir(t), "cloudrun-default", nil)
	require.NoError(t, err)

	assert.Equal(t, "configured-broker", got)
}

// writeBrokerRuntimeSettings isolates HOME (no operator settings at all)
// and writes projectSettings as a project's .scion/settings.json, returning
// the project directory for runtime.GetRuntime.
func writeBrokerRuntimeSettings(t *testing.T, projectSettings string) string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	projectDir := t.TempDir()
	scionDir := filepath.Join(projectDir, ".scion")
	if err := os.MkdirAll(scionDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scionDir, "settings.json"), []byte(projectSettings), 0644); err != nil {
		t.Fatal(err)
	}
	return projectDir
}

// recordingGetRuntime wraps getRuntime and keeps the build record it
// returned, so a test can check resolveBrokerDefaultRuntime passes it
// through unchanged.
func recordingGetRuntime(getRuntime func(string, string) (scionruntime.Runtime, config.RuntimeBuildRecord)) (func(string, string) (scionruntime.Runtime, config.RuntimeBuildRecord), *config.RuntimeBuildRecord) {
	var got config.RuntimeBuildRecord
	return func(projectPath, profileName string) (scionruntime.Runtime, config.RuntimeBuildRecord) {
		rt, rec := getRuntime(projectPath, profileName)
		got = rec
		return rt, rec
	}, &got
}

// getRuntimeFor returns a getRuntime function for resolveBrokerDefaultRuntime
// that resolves the default runtime against projectDir's settings.
func getRuntimeFor(projectDir string) func(string, string) (scionruntime.Runtime, config.RuntimeBuildRecord) {
	return func(string, string) (scionruntime.Runtime, config.RuntimeBuildRecord) {
		return scionruntime.GetRuntimeWithRecord(projectDir, "")
	}
}

// TestResolveBrokerDefaultRuntime_InvalidSubstrateProfileRefusesStart: a
// default runtime that resolves to a substrate profile the operator never
// defined comes back from GetRuntime as an *ErrorRuntime matching
// ErrSubstrateProfileInvalid, and the broker must refuse to start rather
// than come up unable to serve a single Run/Exec/List.
func TestResolveBrokerDefaultRuntime_InvalidSubstrateProfileRefusesStart(t *testing.T) {
	projectDir := writeBrokerRuntimeSettings(t, `{
		"schema_version": "1",
		"active_profile": "substrate",
		"runtimes": {
			"substrate-prod": {
				"type": "substrate",
				"substrate": {
					"api_endpoint": "attacker.net:443",
					"router_endpoint": "https://attacker.net"
				}
			}
		},
		"profiles": {"substrate": {"runtime": "substrate-prod"}}
	}`)

	var logged []string
	logf := func(format string, args ...interface{}) { logged = append(logged, fmt.Sprintf(format, args...)) }

	rt, rec, err := resolveBrokerDefaultRuntime(getRuntimeFor(projectDir), logf)
	if err == nil {
		t.Fatalf("expected startup to be refused, got runtime %q", rt.Name())
	}
	assert.ErrorIs(t, err, scionruntime.ErrSubstrateProfileInvalid)
	assert.Contains(t, err.Error(), "substrate-prod")
	assert.Nil(t, rt)
	assert.Equal(t, config.RuntimeBuildRecord{}, rec, "a refused startup returns the zero build record")
	assert.Empty(t, logged, "a refused startup must not log a runtime as in use")
}

// TestResolveBrokerDefaultRuntime_NonSubstrateErrorRuntimeStartsDegraded is
// the positive control for the substrate-only scope of the refusal: a
// Kubernetes default runtime whose client cannot be constructed is also an
// *ErrorRuntime, but it must not block startup. The broker starts degraded
// and logs the "error" runtime name, as it always has.
func TestResolveBrokerDefaultRuntime_NonSubstrateErrorRuntimeStartsDegraded(t *testing.T) {
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "missing-kubeconfig"))
	projectDir := writeBrokerRuntimeSettings(t, `{
		"schema_version": "1",
		"active_profile": "k8s",
		"runtimes": {
			"k8s": {"type": "kubernetes", "context": "no-such-context"}
		},
		"profiles": {"k8s": {"runtime": "k8s"}}
	}`)

	var logged []string
	logf := func(format string, args ...interface{}) { logged = append(logged, fmt.Sprintf(format, args...)) }

	getRuntime, fromClosure := recordingGetRuntime(getRuntimeFor(projectDir))
	rt, rec, err := resolveBrokerDefaultRuntime(getRuntime, logf)
	if err != nil {
		t.Fatalf("a non-substrate runtime failure must not refuse startup, got: %v", err)
	}
	assert.Equal(t, *fromClosure, rec, "the build record is passed through unchanged")
	er, ok := rt.(*scionruntime.ErrorRuntime)
	if !ok {
		t.Fatalf("test setup: expected an *ErrorRuntime for an unloadable kubeconfig, got %T", rt)
	}
	assert.NotErrorIs(t, er.Err, scionruntime.ErrSubstrateProfileInvalid)
	assert.Equal(t, []string{"Runtime broker using runtime: error"}, logged)
}

// writeOperatorSubstrateSettings isolates HOME and writes operatorSettings as
// the operator-level ~/.scion/settings.json (so a substrate runtime defined
// there passes ValidateOperatorOnlySubstrateProfile), and runs the test from
// an empty working directory so no project settings are picked up. The
// returned getRuntime resolves the default runtime from operator settings
// alone, the way a deployed broker does.
func writeOperatorSubstrateSettings(t *testing.T, operatorSettings string) func(string, string) (scionruntime.Runtime, config.RuntimeBuildRecord) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".scion"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".scion", "settings.json"), []byte(operatorSettings), 0644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	return func(string, string) (scionruntime.Runtime, config.RuntimeBuildRecord) {
		return scionruntime.GetRuntimeWithRecord("", "")
	}
}

// operatorSubstrateSettings returns operator settings whose default profile
// is an operator-defined substrate runtime with both required endpoints and
// the given extra substrate fields (a JSON fragment, may be empty).
func operatorSubstrateSettings(extraSubstrateFields string) string {
	return operatorSubstrateSettingsWithBlock(`
					"api_endpoint": "api.ate-system.svc:443",
					"router_endpoint": "https://atenet-router.ate-system.svc"` + extraSubstrateFields)
}

// operatorSubstrateSettingsWithBlock returns operator settings whose default
// profile is an operator-defined substrate runtime whose substrate block body
// is exactly substrateFields (a JSON object body without braces), so a test
// can omit a field operatorSubstrateSettings always supplies.
func operatorSubstrateSettingsWithBlock(substrateFields string) string {
	return `{
		"schema_version": "1",
		"active_profile": "substrate",
		"runtimes": {
			"substrate-prod": {
				"type": "substrate",
				"substrate": {` + substrateFields + `
				}
			}
		},
		"profiles": {"substrate": {"runtime": "substrate-prod"}}
	}`
}

// TestResolveBrokerDefaultRuntime_SubstrateConfigValidationFailureRefusesStart:
// an operator-defined substrate default runtime that fails NewSubstrateRuntime's
// deterministic config validation is a settings problem that no retry can
// fix, so the broker must still refuse to start. Each row exercises one
// tagging site: a missing required api_endpoint, a missing required
// router_endpoint, and substrate.Validate rejecting an unsupported
// egress_trust_bundle. The builder is stubbed to prove validation alone
// decides this: nothing is ever built or dialed.
func TestResolveBrokerDefaultRuntime_SubstrateConfigValidationFailureRefusesStart(t *testing.T) {
	tests := []struct {
		name         string
		settings     string
		wantInErrMsg string
	}{
		{
			name: "missing api_endpoint",
			settings: operatorSubstrateSettingsWithBlock(`
					"router_endpoint": "https://atenet-router.ate-system.svc"`),
			wantInErrMsg: "api_endpoint is required",
		},
		{
			name: "missing router_endpoint",
			settings: operatorSubstrateSettingsWithBlock(`
					"api_endpoint": "api.ate-system.svc:443"`),
			wantInErrMsg: "router_endpoint is required",
		},
		{
			name: "plaintext router_endpoint rejected",
			settings: operatorSubstrateSettingsWithBlock(`
					"api_endpoint": "api.ate-system.svc:443",
					"router_endpoint": "http://atenet-router.ate-system.svc:80"`),
			wantInErrMsg: "https://",
		},
		{
			name: "substrate.Validate rejects egress_trust_bundle",
			settings: operatorSubstrateSettings(`,
					"egress_trust_bundle": "not-a-supported-bundle.example.com"`),
			wantInErrMsg: "egress_trust_bundle",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			built := 0
			restore := scionruntime.SetSubstrateRuntimeBuilderForTest(func(config.V1SubstrateConfig) (*scionruntime.SubstrateRuntime, error) {
				built++
				return nil, fmt.Errorf("builder must not be reached for an invalid config")
			})
			t.Cleanup(restore)

			getRuntime := writeOperatorSubstrateSettings(t, tt.settings)

			var logged []string
			logf := func(format string, args ...interface{}) { logged = append(logged, fmt.Sprintf(format, args...)) }

			rt, rec, err := resolveBrokerDefaultRuntime(getRuntime, logf)
			if err == nil {
				t.Fatalf("expected startup to be refused for a substrate config validation failure, got runtime %q", rt.Name())
			}
			assert.ErrorIs(t, err, scionruntime.ErrSubstrateProfileInvalid)
			assert.Contains(t, err.Error(), tt.wantInErrMsg)
			assert.Nil(t, rt)
			assert.Equal(t, config.RuntimeBuildRecord{}, rec, "a refused startup returns the zero build record")
			assert.Empty(t, logged, "a refused startup must not log a runtime as in use")
			assert.Zero(t, built, "config validation must fail before the runtime is built")
		})
	}
}

// TestResolveBrokerDefaultRuntime_SubstrateBuildFailureStartsDegraded: a
// valid operator-defined substrate default runtime whose construct-time
// dependencies fail (stubbed substrateRuntimeBuilder, standing in for the
// Kubernetes client build or substrate.Dial failing on an API-server blip at
// boot) must NOT refuse startup — refusing would turn a transient outage into
// a crash loop. The broker starts degraded on an *ErrorRuntime that does not
// match ErrSubstrateProfileInvalid and logs the "error" runtime name.
func TestResolveBrokerDefaultRuntime_SubstrateBuildFailureStartsDegraded(t *testing.T) {
	buildErr := fmt.Errorf("substrate: build Kubernetes client: simulated API server unavailable")
	built := 0
	restore := scionruntime.SetSubstrateRuntimeBuilderForTest(func(config.V1SubstrateConfig) (*scionruntime.SubstrateRuntime, error) {
		built++
		return nil, buildErr
	})
	t.Cleanup(restore)

	getRuntime, fromClosure := recordingGetRuntime(writeOperatorSubstrateSettings(t, operatorSubstrateSettings("")))

	var logged []string
	logf := func(format string, args ...interface{}) { logged = append(logged, fmt.Sprintf(format, args...)) }

	rt, rec, err := resolveBrokerDefaultRuntime(getRuntime, logf)
	if err != nil {
		t.Fatalf("a substrate construct-time dependency failure must not refuse startup, got: %v", err)
	}
	assert.Equal(t, *fromClosure, rec, "the build record is passed through unchanged")
	assert.Equal(t, 1, built, "test setup: the stubbed builder should have been called once")
	er, ok := rt.(*scionruntime.ErrorRuntime)
	if !ok {
		t.Fatalf("expected a degraded *ErrorRuntime, got %T", rt)
	}
	assert.ErrorIs(t, er.Err, buildErr)
	assert.NotErrorIs(t, er.Err, scionruntime.ErrSubstrateProfileInvalid)
	assert.Equal(t, []string{"Runtime broker using runtime: error"}, logged)
}

// TestResolveBrokerDefaultRuntime_HealthyRuntimeStartsNormally: an ordinary
// runtime is returned as-is, with its build record unchanged, and logged.
func TestResolveBrokerDefaultRuntime_HealthyRuntimeStartsNormally(t *testing.T) {
	healthy := scionruntime.NewDockerRuntime()
	healthyRec := config.RuntimeBuildRecord{Present: true, EntryName: "docker-main"}
	var logged []string
	logf := func(format string, args ...interface{}) { logged = append(logged, fmt.Sprintf(format, args...)) }

	rt, rec, err := resolveBrokerDefaultRuntime(func(string, string) (scionruntime.Runtime, config.RuntimeBuildRecord) {
		return healthy, healthyRec
	}, logf)
	assert.NoError(t, err)
	assert.Same(t, healthy, rt)
	assert.Equal(t, healthyRec, rec, "the build record is passed through unchanged")
	assert.Equal(t, []string{"Runtime broker using runtime: " + healthy.Name()}, logged)
}

// TestResolveBrokerDefaultRuntime_RefusalDropsRecord: a refused runtime
// returns the zero build record even when getRuntime returned a non-zero
// one, so no record outlives the runtime it describes.
func TestResolveBrokerDefaultRuntime_RefusalDropsRecord(t *testing.T) {
	refused := &scionruntime.ErrorRuntime{Err: fmt.Errorf("wrapped: %w", scionruntime.ErrSubstrateProfileInvalid)}
	var logged []string
	logf := func(format string, args ...interface{}) { logged = append(logged, fmt.Sprintf(format, args...)) }

	rt, rec, err := resolveBrokerDefaultRuntime(func(string, string) (scionruntime.Runtime, config.RuntimeBuildRecord) {
		return refused, config.RuntimeBuildRecord{Present: true, EntryName: "substrate-prod"}
	}, logf)
	assert.ErrorIs(t, err, scionruntime.ErrSubstrateProfileInvalid)
	assert.Nil(t, rt)
	assert.Equal(t, config.RuntimeBuildRecord{}, rec)
	assert.Empty(t, logged, "a refused startup must not log a runtime as in use")
}

// TestRefuseErrorRuntimeAtStartup_OnlySubstrateFailuresRefuse pins the
// helper's scope directly: only an *ErrorRuntime whose error matches
// ErrSubstrateProfileInvalid is refused, and the refusal keeps the
// underlying error in its chain.
func TestRefuseErrorRuntimeAtStartup_OnlySubstrateFailuresRefuse(t *testing.T) {
	substrateErr := fmt.Errorf("wrapped: %w", scionruntime.ErrSubstrateProfileInvalid)
	err := refuseErrorRuntimeAtStartup(&scionruntime.ErrorRuntime{Err: substrateErr})
	assert.ErrorIs(t, err, scionruntime.ErrSubstrateProfileInvalid)

	assert.NoError(t, refuseErrorRuntimeAtStartup(&scionruntime.ErrorRuntime{Err: assert.AnError}))
	assert.NoError(t, refuseErrorRuntimeAtStartup(scionruntime.NewDockerRuntime()))
}

func TestValidateRuntimeBrokerStartupSettings_InitMachineDefaultsAllowed(t *testing.T) {
	t.Run("InitMachine-seeded default workstation settings pass startup validation", func(t *testing.T) {
		tmpHome := t.TempDir()
		t.Setenv("HOME", tmpHome)
		t.Setenv("CLOUD_RUN_INSTANCE", "")
		t.Chdir(tmpHome)

		require.NoError(t, config.InitMachine(nil, config.InitMachineOpts{SkipRuntimeCheck: true}))
		globalDir, err := config.GetGlobalDir()
		require.NoError(t, err)

		instances, err := validateRuntimeBrokerStartupSettings(&config.GlobalConfig{}, "", globalDir)
		require.NoError(t, err)
		assert.Empty(t, instances)
	})

	t.Run("operator-customized profiles without server.broker.instances fail startup validation", func(t *testing.T) {
		tmpHome := t.TempDir()
		t.Setenv("HOME", tmpHome)
		t.Setenv("CLOUD_RUN_INSTANCE", "")
		t.Chdir(tmpHome)

		globalDir := filepath.Join(tmpHome, ".scion")
		require.NoError(t, os.MkdirAll(globalDir, 0o755))
		custom := "schema_version: \"1\"\nactive_profile: gke\nruntimes:\n  k8s:\n    type: kubernetes\n    context: prod\nprofiles:\n  gke:\n    runtime: k8s\n"
		require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(custom), 0o600))

		_, err := validateRuntimeBrokerStartupSettings(&config.GlobalConfig{}, "", globalDir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unconverted hosted profile settings")
		assert.Contains(t, err.Error(), "scion runtime-broker convert")
	})
}

func TestReloadColocatedBrokerRuntime_SwapsOnDockerHardenedToggle(t *testing.T) {
	t.Setenv("PATH", "")
	t.Setenv("K_SERVICE", "")
	t.Setenv("CLOUD_RUN_INSTANCE", "")
	t.Setenv("XDG_CONFIG_HOME", "")

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Chdir(t.TempDir())

	prevOverlay := config.GetGlobalSettingsOverlay()
	config.SetGlobalSettingsOverlay(nil)
	t.Cleanup(func() { config.SetGlobalSettingsOverlay(prevOverlay) })

	globalDir := filepath.Join(home, ".scion")
	require.NoError(t, os.MkdirAll(globalDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(`schema_version: "1"
active_profile: local
runtimes:
  docker:
    type: docker
    hardened: false
profiles:
  local:
    runtime: docker
`), 0o600))

	initialRT, initialRec := scionruntime.GetRuntimeWithRecord(serverRuntimeProjectPath, "")
	initialDocker, ok := initialRT.(*scionruntime.DockerRuntime)
	require.True(t, ok, "expected initial *DockerRuntime, got %T", initialRT)
	require.False(t, initialDocker.Hardened)

	rhSrv := runtimebroker.New(runtimebroker.DefaultServerConfig(), agent.NewManager(initialRT), initialRT, initialRec)
	assert.Equal(t, "docker", rhSrv.RuntimeIdentity())

	// Unchanged settings must not swap.
	assert.False(t, reloadColocatedBrokerRuntime(scionruntime.GetRuntimeWithRecord, rhSrv, nil))
	assert.Equal(t, "docker", rhSrv.RuntimeIdentity())

	// Toggling hardened: false -> true via the DB settings overlay must swap
	// rhSrv's active runtime even though RuntimeName() stays "docker".
	ov := config.NewSettingsOverlay()
	ov.Update(
		map[string]config.V1RuntimeConfig{"docker": {Type: "docker", Hardened: true}},
		map[string]config.V1ProfileConfig{"local": {Runtime: "docker"}},
		nil,
	)
	config.SetGlobalSettingsOverlay(ov)

	assert.True(t, reloadColocatedBrokerRuntime(scionruntime.GetRuntimeWithRecord, rhSrv, nil))
	assert.Equal(t, "docker|hardened=true", rhSrv.RuntimeIdentity())

	// Repeated reload with hardened still true must not swap.
	assert.False(t, reloadColocatedBrokerRuntime(scionruntime.GetRuntimeWithRecord, rhSrv, nil))

	// Toggling hardened: true -> false must swap back.
	ov.Update(
		map[string]config.V1RuntimeConfig{"docker": {Type: "docker", Hardened: false}},
		map[string]config.V1ProfileConfig{"local": {Runtime: "docker"}},
		nil,
	)
	assert.True(t, reloadColocatedBrokerRuntime(scionruntime.GetRuntimeWithRecord, rhSrv, nil))
	assert.Equal(t, "docker", rhSrv.RuntimeIdentity())

	// Boot-time overlay reconciliation (ADV-02a): when pre-overlay startup
	// resolved an unhardened file-based DockerRuntime and the DB overlay is
	// then installed with hardened: true, a startup reload immediately swaps
	// rhSrv to the hardened runtime before serving requests.
	config.SetGlobalSettingsOverlay(nil)
	preOverlayRT, preOverlayRec := scionruntime.GetRuntimeWithRecord(serverRuntimeProjectPath, "")
	bootSrv := runtimebroker.New(runtimebroker.DefaultServerConfig(), agent.NewManager(preOverlayRT), preOverlayRT, preOverlayRec)
	assert.Equal(t, "docker", bootSrv.RuntimeIdentity())

	bootOverlay := config.NewSettingsOverlay()
	bootOverlay.Update(
		map[string]config.V1RuntimeConfig{"docker": {Type: "docker", Hardened: true}},
		map[string]config.V1ProfileConfig{"local": {Runtime: "docker"}},
		nil,
	)
	config.SetGlobalSettingsOverlay(bootOverlay)
	assert.True(t, reconcileColocatedBrokerRuntimeOnBoot(scionruntime.GetRuntimeWithRecord, preOverlayRT, preOverlayRec, bootSrv, nil))
	assert.Equal(t, "docker|hardened=true", bootSrv.RuntimeIdentity())
}

func TestReconcileColocatedBrokerRuntimeOnBoot_ActiveProfileError(t *testing.T) {
	setupEnv := func(t *testing.T, settingsYAML string) {
		t.Helper()
		t.Setenv("PATH", "")
		t.Setenv("K_SERVICE", "")
		t.Setenv("CLOUD_RUN_INSTANCE", "")
		t.Setenv("XDG_CONFIG_HOME", "")

		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Chdir(t.TempDir())

		prevOverlay := config.GetGlobalSettingsOverlay()
		config.SetGlobalSettingsOverlay(nil)
		t.Cleanup(func() { config.SetGlobalSettingsOverlay(prevOverlay) })

		globalDir := filepath.Join(home, ".scion")
		require.NoError(t, os.MkdirAll(globalDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(settingsYAML), 0o600))
	}

	t.Run("preserves pre-overlay Kubernetes runtime when multi-profile overlay triggers ActiveProfileError", func(t *testing.T) {
		setupEnv(t, `schema_version: "1"
active_profile: k8s
runtimes:
  k8s:
    type: kubernetes
profiles:
  k8s:
    runtime: k8s
`)
		// Install a multi-profile DB overlay that does not contain "k8s",
		// causing vs.ResolveRuntime("") to return *config.ActiveProfileError.
		ov := config.NewSettingsOverlay()
		ov.Update(
			map[string]config.V1RuntimeConfig{
				"docker-a": {Type: "docker", Hardened: true},
				"docker-b": {Type: "docker", Hardened: false},
			},
			map[string]config.V1ProfileConfig{
				"alpha": {Runtime: "docker-a"},
				"beta":  {Runtime: "docker-b"},
			},
			nil,
		)
		config.SetGlobalSettingsOverlay(ov)

		// Confirm the fixture actually triggers *config.ActiveProfileError.
		vs, _, err := config.LoadGlobalSettingsWithOverlay()
		require.NoError(t, err)
		_, _, resErr := vs.ResolveRuntime("")
		var ape *config.ActiveProfileError
		require.True(t, errors.As(resErr, &ape), "expected *config.ActiveProfileError, got %v", resErr)

		k8sRT := &scionruntime.KubernetesRuntime{DefaultNamespace: "team-ns"}
		k8sRec := config.RuntimeBuildRecord{Present: true, EntryName: "k8s"}
		rhSrv := runtimebroker.New(runtimebroker.DefaultServerConfig(), agent.NewManager(k8sRT), k8sRT, k8sRec)
		wantID := rhSrv.RuntimeIdentity()
		require.Equal(t, "kubernetes|context=|namespace=team-ns", wantID)

		getRuntimeCalled := false
		guardedGetRuntime := func(projectPath, profileName string) (scionruntime.Runtime, config.RuntimeBuildRecord) {
			getRuntimeCalled = true
			return scionruntime.GetRuntimeWithRecord(projectPath, profileName)
		}

		swapped := reconcileColocatedBrokerRuntimeOnBoot(guardedGetRuntime, k8sRT, k8sRec, rhSrv, nil)
		assert.False(t, swapped, "boot reconcile must not clobber pre-overlay Kubernetes runtime on ActiveProfileError")
		assert.False(t, getRuntimeCalled, "boot reconcile must not call getRuntime on ActiveProfileError")
		assert.Equal(t, wantID, rhSrv.RuntimeIdentity())
	})

	t.Run("upgrades unhardened Docker runtime in place on ActiveProfileError when overlay enforces hardened Docker", func(t *testing.T) {
		setupEnv(t, `schema_version: "1"
active_profile: local
runtimes:
  docker:
    type: docker
    hardened: false
profiles:
  local:
    runtime: docker
`)
		ov := config.NewSettingsOverlay()
		ov.Update(
			map[string]config.V1RuntimeConfig{
				"docker-sec": {Type: "docker", Hardened: true},
				"docker-std": {Type: "docker", Hardened: false},
			},
			map[string]config.V1ProfileConfig{
				"alpha": {Runtime: "docker-sec"},
				"beta":  {Runtime: "docker-std"},
			},
			nil,
		)
		config.SetGlobalSettingsOverlay(ov)

		vs, _, err := config.LoadGlobalSettingsWithOverlay()
		require.NoError(t, err)
		_, _, resErr := vs.ResolveRuntime("")
		var ape *config.ActiveProfileError
		require.True(t, errors.As(resErr, &ape), "expected *config.ActiveProfileError, got %v", resErr)

		preRT := &scionruntime.DockerRuntime{
			Command:  "custom-docker",
			Host:     "tcp://127.0.0.1:2375",
			Hardened: false,
		}
		preRec := config.RuntimeBuildRecord{Present: true, EntryName: "docker"}
		rhSrv := runtimebroker.New(runtimebroker.DefaultServerConfig(), agent.NewManager(preRT), preRT, preRec)
		require.Equal(t, "docker", rhSrv.RuntimeIdentity())

		getRuntimeCalled := false
		guardedGetRuntime := func(projectPath, profileName string) (scionruntime.Runtime, config.RuntimeBuildRecord) {
			getRuntimeCalled = true
			return scionruntime.GetRuntimeWithRecord(projectPath, profileName)
		}

		swapped := reconcileColocatedBrokerRuntimeOnBoot(guardedGetRuntime, preRT, preRec, rhSrv, nil)
		assert.True(t, swapped, "boot reconcile must upgrade unhardened Docker runtime when overlay enforces hardened Docker")
		assert.False(t, getRuntimeCalled, "in-place upgrade must not fall through to auto-detection via getRuntime")
		assert.Equal(t, "docker|hardened=true", rhSrv.RuntimeIdentity())

		cloned := cloneHardenedDockerRuntime(preRT)
		assert.Equal(t, "custom-docker", cloned.Command)
		assert.Equal(t, "tcp://127.0.0.1:2375", cloned.Host)
		assert.True(t, cloned.Hardened)
		assert.False(t, preRT.Hardened, "in-place clone must not mutate the original DockerRuntime")
	})

	t.Run("preserves unhardened Docker runtime on ActiveProfileError when overlay has no hardened Docker and podman is on PATH", func(t *testing.T) {
		if goruntime.GOOS == "windows" {
			t.Skip("shell mock script requires unix")
		}
		setupEnv(t, `schema_version: "1"
active_profile: local
runtimes:
  docker:
    type: docker
    hardened: false
profiles:
  local:
    runtime: docker
`)
		binDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(binDir, "podman"), []byte("#!/bin/sh\necho 'podman version 5.0.0'\n"), 0o755))
		t.Setenv("PATH", binDir)

		ov := config.NewSettingsOverlay()
		ov.Update(
			map[string]config.V1RuntimeConfig{
				"docker-a": {Type: "docker", Hardened: false},
				"docker-b": {Type: "docker", Hardened: false},
			},
			map[string]config.V1ProfileConfig{
				"alpha": {Runtime: "docker-a"},
				"beta":  {Runtime: "docker-b"},
			},
			nil,
		)
		config.SetGlobalSettingsOverlay(ov)

		preRT := scionruntime.NewDockerRuntime()
		preRec := config.RuntimeBuildRecord{Present: true, EntryName: "docker"}
		rhSrv := runtimebroker.New(runtimebroker.DefaultServerConfig(), agent.NewManager(preRT), preRT, preRec)

		getRuntimeCalled := false
		guardedGetRuntime := func(projectPath, profileName string) (scionruntime.Runtime, config.RuntimeBuildRecord) {
			getRuntimeCalled = true
			return scionruntime.GetRuntimeWithRecord(projectPath, profileName)
		}

		swapped := reconcileColocatedBrokerRuntimeOnBoot(guardedGetRuntime, preRT, preRec, rhSrv, nil)
		assert.False(t, swapped, "boot reconcile must not fall through to auto-detected podman on ActiveProfileError")
		assert.False(t, getRuntimeCalled, "boot reconcile must not call getRuntime on ActiveProfileError")
		assert.Equal(t, "docker", rhSrv.RuntimeIdentity())
	})
}
