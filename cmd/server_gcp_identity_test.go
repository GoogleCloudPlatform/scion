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
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func boolPtr(v bool) *bool { return &v }

func TestResolveGCPAmbientIdentity(t *testing.T) {
	tests := []struct {
		name         string
		hosted       bool
		hubClass     string
		configured   *bool
		wantEnabled  bool
		wantAuto     bool
		wantContains string
	}{
		{
			name:         "workstation unset defaults off",
			hosted:       false,
			hubClass:     "",
			configured:   nil,
			wantEnabled:  false,
			wantAuto:     false,
			wantContains: "workstation",
		},
		{
			name:         "workstation explicit true enables without auto-detect",
			hosted:       false,
			hubClass:     "",
			configured:   boolPtr(true),
			wantEnabled:  true,
			wantAuto:     false,
			wantContains: config.HubGCPAmbientIdentityKey + "=true",
		},
		{
			name:         "workstation explicit false disables",
			hosted:       false,
			hubClass:     "",
			configured:   boolPtr(false),
			wantEnabled:  false,
			wantAuto:     false,
			wantContains: config.HubGCPAmbientIdentityKey + "=false",
		},
		{
			name:         "hosted test-class unset defaults off",
			hosted:       true,
			hubClass:     config.HubClassTest,
			configured:   nil,
			wantEnabled:  false,
			wantAuto:     false,
			wantContains: "test-class",
		},
		{
			name:         "hosted test-class explicit true enables without auto-detect",
			hosted:       true,
			hubClass:     config.HubClassTest,
			configured:   boolPtr(true),
			wantEnabled:  true,
			wantAuto:     false,
			wantContains: config.HubGCPAmbientIdentityKey + "=true",
		},
		{
			name:         "hosted test-class explicit false disables",
			hosted:       true,
			hubClass:     config.HubClassTest,
			configured:   boolPtr(false),
			wantEnabled:  false,
			wantAuto:     false,
			wantContains: config.HubGCPAmbientIdentityKey + "=false",
		},
		{
			name:         "hosted production unset defaults on with auto-detect",
			hosted:       true,
			hubClass:     "",
			configured:   nil,
			wantEnabled:  true,
			wantAuto:     true,
			wantContains: "auto-detected",
		},
		{
			name:         "hosted production explicit true enables without auto-detect",
			hosted:       true,
			hubClass:     "",
			configured:   boolPtr(true),
			wantEnabled:  true,
			wantAuto:     false,
			wantContains: config.HubGCPAmbientIdentityKey + "=true",
		},
		{
			name:         "hosted production explicit false disables",
			hosted:       true,
			hubClass:     "",
			configured:   boolPtr(false),
			wantEnabled:  false,
			wantAuto:     false,
			wantContains: config.HubGCPAmbientIdentityKey + "=false",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveGCPAmbientIdentity(tc.hosted, tc.hubClass, tc.configured)
			assert.Equal(t, tc.wantEnabled, got.Enabled)
			assert.Equal(t, tc.wantAuto, got.AutoDetected)
			assert.Contains(t, got.Reason, tc.wantContains)
		})
	}
}

type fakeGCPIdentityTarget struct {
	tokenGen   hub.GCPTokenGenerator
	admin      hub.GCPServiceAccountAdmin
	projectID  string
	ptWired    bool
	probeWired bool
}

func (f *fakeGCPIdentityTarget) SetGCPTokenGenerator(g hub.GCPTokenGenerator)           { f.tokenGen = g }
func (f *fakeGCPIdentityTarget) SetGCPServiceAccountAdmin(a hub.GCPServiceAccountAdmin) { f.admin = a }
func (f *fakeGCPIdentityTarget) SetGCPProjectID(p string)                               { f.projectID = p }
func (f *fakeGCPIdentityTarget) SetSAAssignChecker(store.CallerPermissionChecker)       { f.ptWired = true }
func (f *fakeGCPIdentityTarget) SetHookIdentityChecker(store.CallerPermissionChecker)   {}
func (f *fakeGCPIdentityTarget) SetSAProjectAccessProbe(hub.SAProjectAccessProbe, string) {
	f.probeWired = true
}
func (f *fakeGCPIdentityTarget) DenyUnknownFailOpen() bool   { return false }
func (f *fakeGCPIdentityTarget) NoteSAAssignCheckCall(error) {}

type stubGCPTokenGen struct {
	email string
}

func (s *stubGCPTokenGen) GenerateAccessToken(context.Context, string, []string) (*hub.GCPAccessToken, error) {
	return nil, errors.New("unused")
}
func (s *stubGCPTokenGen) GenerateIDToken(context.Context, string, string) (*hub.GCPIDToken, error) {
	return nil, errors.New("unused")
}
func (s *stubGCPTokenGen) VerifyImpersonation(context.Context, string) error { return nil }
func (s *stubGCPTokenGen) ServiceAccountEmail() string                       { return s.email }

type stubGCPAdmin struct{}

func (stubGCPAdmin) CreateServiceAccount(context.Context, string, string, string, string) (string, string, error) {
	return "", "", errors.New("unused")
}
func (stubGCPAdmin) DeleteServiceAccount(context.Context, string) error { return nil }
func (stubGCPAdmin) SetIAMPolicy(context.Context, string, string, string) error {
	return nil
}
func (stubGCPAdmin) AddRoleMembers(context.Context, string, string, []string) error {
	return nil
}
func (stubGCPAdmin) RoleMembers(context.Context, string, string) ([]string, error) {
	return nil, nil
}

func TestInitHubGCPIdentity_DisabledSkipsAllProbes(t *testing.T) {
	cases := []struct {
		name       string
		hosted     bool
		hubClass   string
		configured *bool
	}{
		{name: "workstation default off", hosted: false},
		{name: "test-class default off", hosted: true, hubClass: config.HubClassTest},
		{name: "hosted explicit false", hosted: true, configured: boolPtr(false)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var probeCalls int
			var warnBuf bytes.Buffer
			deps := gcpIdentityInitDeps{
				newTokenGenerator: func(context.Context) (hub.GCPTokenGenerator, error) {
					probeCalls++
					return &stubGCPTokenGen{email: "hub@proj.iam.gserviceaccount.com"}, nil
				},
				newAdminClient: func(context.Context) (hub.GCPServiceAccountAdmin, error) {
					probeCalls++
					return stubGCPAdmin{}, nil
				},
				resolveProjectID: func(string) (string, error) {
					probeCalls++
					return "proj-1", nil
				},
				initPolicyTroubleshoot: func(context.Context, gcpIdentityHubTarget, string, string) error {
					probeCalls++
					return nil
				},
				logger: slog.New(slog.NewTextHandler(&warnBuf, &slog.HandlerOptions{Level: slog.LevelWarn})),
			}

			target := &fakeGCPIdentityTarget{}
			cfg := &config.GlobalConfig{}
			cfg.Hub.HubClass = tc.hubClass
			cfg.Hub.GCPAmbientIdentity = tc.configured

			initHubGCPIdentity(context.Background(), target, cfg, tc.hosted, deps)

			assert.Equal(t, 0, probeCalls, "must not probe ADC or metadata when ambient GCP identity is disabled")
			assert.Nil(t, target.tokenGen)
			assert.Nil(t, target.admin)
			assert.Empty(t, target.projectID)
			assert.False(t, target.ptWired)
			assert.Empty(t, warnBuf.String(), "must not emit auto-detect warning when disabled")
		})
	}
}

func TestInitHubGCPIdentity_HostedAutoDetectLogsProminentWarning(t *testing.T) {
	var warnBuf bytes.Buffer
	deps := gcpIdentityInitDeps{
		newTokenGenerator: func(context.Context) (hub.GCPTokenGenerator, error) {
			return &stubGCPTokenGen{email: "hub@proj.iam.gserviceaccount.com"}, nil
		},
		newAdminClient: func(context.Context) (hub.GCPServiceAccountAdmin, error) {
			return stubGCPAdmin{}, nil
		},
		resolveProjectID: func(string) (string, error) {
			return "proj-1", nil
		},
		initPolicyTroubleshoot: func(_ context.Context, target gcpIdentityHubTarget, _ string, _ string) error {
			target.SetSAAssignChecker(nil)
			return nil
		},
		logger: slog.New(slog.NewTextHandler(&warnBuf, &slog.HandlerOptions{Level: slog.LevelWarn})),
	}

	target := &fakeGCPIdentityTarget{}
	cfg := &config.GlobalConfig{}

	initHubGCPIdentity(context.Background(), target, cfg, true, deps)

	require.NotNil(t, target.tokenGen)
	require.NotNil(t, target.admin)
	assert.Equal(t, "proj-1", target.projectID)
	assert.True(t, target.ptWired)

	logged := warnBuf.String()
	assert.Contains(t, logged, "WARNING: ambient GCP credentials were auto-detected")
	assert.Contains(t, logged, "token_generation,service_account_minting,policy_troubleshooter")
	assert.Contains(t, logged, "hub@proj.iam.gserviceaccount.com")
	assert.Contains(t, logged, "proj-1")
	assert.Contains(t, logged, config.HubGCPAmbientIdentityKey)
	assert.Contains(t, logged, gcpAmbientIdentityEnvVar)
}

func TestInitHubGCPIdentity_HostedAutoDetectNoCredentialsEmitsNoWarning(t *testing.T) {
	var warnBuf bytes.Buffer
	deps := gcpIdentityInitDeps{
		newTokenGenerator: func(context.Context) (hub.GCPTokenGenerator, error) {
			return nil, errors.New("no ADC")
		},
		newAdminClient: func(context.Context) (hub.GCPServiceAccountAdmin, error) {
			return nil, errors.New("no ADC")
		},
		resolveProjectID: func(string) (string, error) {
			return "", errors.New("not on GCE")
		},
		initPolicyTroubleshoot: func(context.Context, gcpIdentityHubTarget, string, string) error {
			return errors.New("no ADC")
		},
		logger: slog.New(slog.NewTextHandler(&warnBuf, &slog.HandlerOptions{Level: slog.LevelWarn})),
	}

	target := &fakeGCPIdentityTarget{}
	cfg := &config.GlobalConfig{}

	initHubGCPIdentity(context.Background(), target, cfg, true, deps)

	assert.Nil(t, target.tokenGen)
	assert.Nil(t, target.admin)
	assert.Empty(t, target.projectID)
	assert.Empty(t, warnBuf.String(), "must not warn when no ambient credentials were found")
}

func TestInitHubGCPIdentity_ExplicitTrueEnablesInEveryModeWithoutWarning(t *testing.T) {
	cases := []struct {
		name     string
		hosted   bool
		hubClass string
	}{
		{name: "workstation", hosted: false},
		{name: "test-class", hosted: true, hubClass: config.HubClassTest},
		{name: "hosted", hosted: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var warnBuf bytes.Buffer
			deps := gcpIdentityInitDeps{
				newTokenGenerator: func(context.Context) (hub.GCPTokenGenerator, error) {
					return &stubGCPTokenGen{email: "hub@proj.iam.gserviceaccount.com"}, nil
				},
				newAdminClient: func(context.Context) (hub.GCPServiceAccountAdmin, error) {
					return stubGCPAdmin{}, nil
				},
				resolveProjectID: func(string) (string, error) {
					return "proj-1", nil
				},
				initPolicyTroubleshoot: func(_ context.Context, target gcpIdentityHubTarget, _ string, _ string) error {
					target.SetSAAssignChecker(nil)
					return nil
				},
				logger: slog.New(slog.NewTextHandler(&warnBuf, &slog.HandlerOptions{Level: slog.LevelWarn})),
			}

			target := &fakeGCPIdentityTarget{}
			cfg := &config.GlobalConfig{}
			cfg.Hub.HubClass = tc.hubClass
			cfg.Hub.GCPAmbientIdentity = boolPtr(true)

			initHubGCPIdentity(context.Background(), target, cfg, tc.hosted, deps)

			require.NotNil(t, target.tokenGen)
			require.NotNil(t, target.admin)
			assert.Equal(t, "proj-1", target.projectID)
			assert.True(t, target.ptWired)
			assert.Empty(t, warnBuf.String(), "explicit opt-in must not emit auto-detect warning")
		})
	}
}
