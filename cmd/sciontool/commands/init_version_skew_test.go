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

package commands

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/provision"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/initenv"
	scionlog "github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
)

func TestReconcileCloneCredentialHelper_VersionSkewCases(t *testing.T) {
	const existingUnscoped = "!existing-working-helper"
	const staleScopedHost = "https://stale.example"
	const targetScope = "https://github.com"

	seedGitconfig := func(t *testing.T) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), ".gitconfig")
		writeGitconfig(t, p, [][2]string{
			{"credential.helper", existingUnscoped},
			{"credential." + staleScopedHost + ".helper", provision.GitTokenCredentialHelper},
			{"credential." + staleScopedHost + ".useHttpPath", "true"},
			{"credential.https://own.example.helper", "!agent-own-helper"},
		})
		return p
	}

	t.Run("case1_valid_scoped_remote_modern_broker", func(t *testing.T) {
		resetInitStartupWarnings()
		t.Setenv(api.EnvBrokerCapabilities, api.BrokerImageCapGitTokenRemote+","+api.BrokerImageCapNetnsSetup)
		t.Setenv(api.EnvGitTokenRemote, "github.com/org/repo")
		t.Setenv("SCION_GITHUB_APP_ENABLED", "")

		p := seedGitconfig(t)
		if err := reconcileCloneCredentialHelper(p, func(*exec.Cmd) {}, true); err != nil {
			t.Fatalf("reconcileCloneCredentialHelper: %v", err)
		}
		if got := gitConfigGet(t, p, "credential.helper"); got != "" {
			t.Errorf("unscoped helper survived: %q", got)
		}
		if got := gitConfigGet(t, p, "credential."+staleScopedHost+".helper"); got != "" {
			t.Errorf("stale scion helper survived: %q", got)
		}
		if got := gitConfigGet(t, p, "credential."+targetScope+".helper"); got != provision.GitTokenCredentialHelper {
			t.Errorf("scoped helper = %q, want %q", got, provision.GitTokenCredentialHelper)
		}
		if got := gitConfigGet(t, p, "credential."+targetScope+".useHttpPath"); got != "true" {
			t.Errorf("useHttpPath = %q, want true", got)
		}
		if got := gitConfigGet(t, p, "credential.https://own.example.helper"); got != "!agent-own-helper" {
			t.Errorf("agent own helper = %q, want preserved", got)
		}
		if warns := getInitStartupWarnings(); len(warns) != 0 {
			t.Errorf("unexpected startup warnings: %v", warns)
		}
	})

	t.Run("case2_capable_broker_no_token_fails_closed_and_warns", func(t *testing.T) {
		resetInitStartupWarnings()
		t.Setenv(api.EnvBrokerCapabilities, api.BrokerImageCapGitTokenRemote)
		t.Setenv(api.EnvGitTokenRemote, "")

		p := seedGitconfig(t)
		if err := reconcileCloneCredentialHelper(p, func(*exec.Cmd) {}, false); err != nil {
			t.Fatalf("reconcileCloneCredentialHelper: %v", err)
		}
		if got := gitConfigGet(t, p, "credential.helper"); got != "" {
			t.Errorf("unscoped helper survived fail-closed strip: %q", got)
		}
		if got := gitConfigGet(t, p, "credential."+staleScopedHost+".helper"); got != "" {
			t.Errorf("stale scion helper survived fail-closed strip: %q", got)
		}
		if got := gitConfigGet(t, p, "credential.https://own.example.helper"); got != "!agent-own-helper" {
			t.Errorf("agent own helper = %q, want preserved", got)
		}
		if warns := getInitStartupWarnings(); !slices.Contains(warns, startupWarnGitCredCleared) {
			t.Errorf("startup warnings = %v, want %q", warns, startupWarnGitCredCleared)
		}
	})

	t.Run("case2_intermediate_broker_mismatched_remote_fails_closed_and_warns", func(t *testing.T) {
		resetInitStartupWarnings()
		t.Setenv(api.EnvBrokerCapabilities, "")
		t.Setenv(api.EnvGitTokenRemote, "github.com/org/repo")

		p := seedGitconfig(t)
		// offerToken == false means clone URL didn't match the remote that WAS provided.
		if err := reconcileCloneCredentialHelper(p, func(*exec.Cmd) {}, false); err != nil {
			t.Fatalf("reconcileCloneCredentialHelper: %v", err)
		}
		if got := gitConfigGet(t, p, "credential.helper"); got != "" {
			t.Errorf("unscoped helper survived mismatch strip: %q", got)
		}
		if got := gitConfigGet(t, p, "credential."+staleScopedHost+".helper"); got != "" {
			t.Errorf("stale scion helper survived mismatch strip: %q", got)
		}
		if warns := getInitStartupWarnings(); !slices.Contains(warns, startupWarnGitCredCleared) {
			t.Errorf("startup warnings = %v, want %q", warns, startupWarnGitCredCleared)
		}
	})

	t.Run("case3_older_broker_missing_both_preserves_existing_and_warns", func(t *testing.T) {
		resetInitStartupWarnings()
		t.Setenv(api.EnvBrokerCapabilities, "")
		t.Setenv(api.EnvGitTokenRemote, "")

		p := seedGitconfig(t)
		if err := reconcileCloneCredentialHelper(p, func(*exec.Cmd) {}, false); err != nil {
			t.Fatalf("reconcileCloneCredentialHelper: %v", err)
		}
		if got := gitConfigGet(t, p, "credential.helper"); got != existingUnscoped {
			t.Errorf("unscoped helper = %q, want preserved %q", got, existingUnscoped)
		}
		if got := gitConfigGet(t, p, "credential."+staleScopedHost+".helper"); got != provision.GitTokenCredentialHelper {
			t.Errorf("existing scoped helper = %q, want preserved %q", got, provision.GitTokenCredentialHelper)
		}
		if warns := getInitStartupWarnings(); !slices.Contains(warns, startupWarnGitCredPreserved) {
			t.Errorf("startup warnings = %v, want %q", warns, startupWarnGitCredPreserved)
		}
	})
}

func TestConfigureSharedWorkspaceGit_VersionSkewCases(t *testing.T) {
	const existingUnscoped = "!existing-shared-helper"
	const staleScopedHost = "https://stale.example"

	seedHome := func(t *testing.T) (string, string) {
		t.Helper()
		home := t.TempDir()
		p := filepath.Join(home, ".gitconfig")
		writeGitconfig(t, p, [][2]string{
			{"credential.helper", existingUnscoped},
			{"credential." + staleScopedHost + ".helper", provision.GitTokenCredentialHelper},
			{"credential." + staleScopedHost + ".useHttpPath", "true"},
			{"credential.https://own.example.helper", "!agent-own-helper"},
		})
		return home, p
	}

	t.Run("case1_valid_scoped_remote", func(t *testing.T) {
		resetInitStartupWarnings()
		t.Setenv(api.EnvBrokerCapabilities, api.BrokerImageCapGitTokenRemote)
		t.Setenv(api.EnvGitTokenRemote, "github.com/org/shared")
		t.Setenv("SCION_GITHUB_APP_ENABLED", "")

		home, p := seedHome(t)
		if err := configureSharedWorkspaceGit(home, 0, 0, false); err != nil {
			t.Fatalf("configureSharedWorkspaceGit: %v", err)
		}
		if got := gitConfigGet(t, p, "credential.helper"); got != "" {
			t.Errorf("unscoped helper survived: %q", got)
		}
		if got := gitConfigGet(t, p, "credential."+staleScopedHost+".helper"); got != "" {
			t.Errorf("stale scion helper survived: %q", got)
		}
		if got := gitConfigGet(t, p, "credential.https://github.com.helper"); got != provision.GitTokenCredentialHelper {
			t.Errorf("scoped helper = %q, want %q", got, provision.GitTokenCredentialHelper)
		}
		if got := gitConfigGet(t, p, "credential.https://github.com.useHttpPath"); got != "true" {
			t.Errorf("useHttpPath = %q, want true", got)
		}
		if got := gitConfigGet(t, p, "credential.https://own.example.helper"); got != "!agent-own-helper" {
			t.Errorf("agent own helper = %q, want preserved", got)
		}
		if warns := getInitStartupWarnings(); len(warns) != 0 {
			t.Errorf("unexpected startup warnings: %v", warns)
		}
	})

	t.Run("case2_capable_broker_empty_remote_fails_closed_and_warns", func(t *testing.T) {
		resetInitStartupWarnings()
		t.Setenv(api.EnvBrokerCapabilities, api.BrokerImageCapGitTokenRemote)
		t.Setenv(api.EnvGitTokenRemote, "")

		home, p := seedHome(t)
		if err := configureSharedWorkspaceGit(home, 0, 0, false); err != nil {
			t.Fatalf("configureSharedWorkspaceGit: %v", err)
		}
		if got := gitConfigGet(t, p, "credential.helper"); got != "" {
			t.Errorf("unscoped helper survived: %q", got)
		}
		if got := gitConfigGet(t, p, "credential."+staleScopedHost+".helper"); got != "" {
			t.Errorf("stale scion helper survived: %q", got)
		}
		if got := gitConfigGet(t, p, "credential.https://own.example.helper"); got != "!agent-own-helper" {
			t.Errorf("agent own helper = %q, want preserved", got)
		}
		if warns := getInitStartupWarnings(); !slices.Contains(warns, startupWarnGitCredCleared) {
			t.Errorf("startup warnings = %v, want %q", warns, startupWarnGitCredCleared)
		}
	})

	t.Run("case2_intermediate_broker_invalid_remote_fails_closed_and_warns", func(t *testing.T) {
		resetInitStartupWarnings()
		t.Setenv(api.EnvBrokerCapabilities, "")
		t.Setenv(api.EnvGitTokenRemote, "github.com")

		home, p := seedHome(t)
		if err := configureSharedWorkspaceGit(home, 0, 0, false); err != nil {
			t.Fatalf("configureSharedWorkspaceGit: %v", err)
		}
		if got := gitConfigGet(t, p, "credential.helper"); got != "" {
			t.Errorf("unscoped helper survived: %q", got)
		}
		if got := gitConfigGet(t, p, "credential."+staleScopedHost+".helper"); got != "" {
			t.Errorf("stale scion helper survived: %q", got)
		}
		if warns := getInitStartupWarnings(); !slices.Contains(warns, startupWarnGitCredCleared) {
			t.Errorf("startup warnings = %v, want %q", warns, startupWarnGitCredCleared)
		}
	})

	t.Run("case3_older_broker_missing_both_preserves_existing_and_warns", func(t *testing.T) {
		resetInitStartupWarnings()
		t.Setenv(api.EnvBrokerCapabilities, "")
		t.Setenv(api.EnvGitTokenRemote, "")
		t.Setenv("SCION_AGENT_NAME", "skew-agent")

		home, p := seedHome(t)
		if err := configureSharedWorkspaceGit(home, 0, 0, false); err != nil {
			t.Fatalf("configureSharedWorkspaceGit: %v", err)
		}
		if got := gitConfigGet(t, p, "credential.helper"); got != existingUnscoped {
			t.Errorf("unscoped helper = %q, want preserved %q", got, existingUnscoped)
		}
		if got := gitConfigGet(t, p, "credential."+staleScopedHost+".helper"); got != provision.GitTokenCredentialHelper {
			t.Errorf("existing scoped helper = %q, want preserved %q", got, provision.GitTokenCredentialHelper)
		}
		if got := gitConfigGet(t, p, "user.name"); got != "Scion Agent (skew-agent)" {
			t.Errorf("user.name = %q, want git identity still configured", got)
		}
		if warns := getInitStartupWarnings(); !slices.Contains(warns, startupWarnGitCredPreserved) {
			t.Errorf("startup warnings = %v, want %q", warns, startupWarnGitCredPreserved)
		}
	})
}

// TestBrokerImageVersionSkewMatrix exercises the adjacent-version compatibility
// matrix (N/N, N+1/N, N/N+1, N+1/N+1, plus intermediate #4338 broker) across
// both clone (reconcileCloneCredentialHelper) and shared
// (configureSharedWorkspaceGitWithPolicy) workspaces over start, resume, and
// restart lifecycle states. It verifies gitconfig outcomes, WARN log emission,
// and propagation into buildInitStartupStatusUpdate (and omission from
// heartbeats).
func TestBrokerImageVersionSkewMatrix(t *testing.T) {
	const (
		existingUnscoped = "!existing-working-helper"
		staleScopedHost  = "https://stale.example"
		targetHostScope  = "https://github.com"
		cloneURL         = "https://github.com/org/repo.git"
		agentOwnScope    = "https://own.example"
		agentOwnHelper   = "!agent-own-helper"
	)

	// Lifecycle states represent what .gitconfig looks like when sciontool init
	// runs on start, resume, and restart.
	lifecycles := []struct {
		name        string
		seedEntries [][2]string
	}{
		{
			name: "start",
			seedEntries: [][2]string{
				{"credential.helper", existingUnscoped},
				{"credential." + agentOwnScope + ".helper", agentOwnHelper},
			},
		},
		{
			name: "resume",
			seedEntries: [][2]string{
				{"credential.helper", existingUnscoped},
				{"credential." + staleScopedHost + ".helper", provision.GitTokenCredentialHelper},
				{"credential." + staleScopedHost + ".useHttpPath", "true"},
				{"credential." + agentOwnScope + ".helper", agentOwnHelper},
			},
		},
		{
			name: "restart",
			seedEntries: [][2]string{
				{"credential.helper", existingUnscoped},
				{"credential." + staleScopedHost + ".helper", "!sciontool credential-helper"},
				{"credential." + staleScopedHost + ".useHttpPath", "true"},
				{"credential." + agentOwnScope + ".helper", agentOwnHelper},
			},
		},
	}

	type matrixCase struct {
		name             string
		brokerCaps       string
		brokerVersion    string
		tokenRemote      string
		cloneOfferToken  bool // for clone workspace: provision.CloneTokenAllowed result
		wantUnscoped     string
		wantStaleCleared bool
		wantTargetScoped bool
		wantWarnSubstr   string // empty means expect no WARN and no startup warning
		wantStartupWarn  string
	}

	cases := []matrixCase{
		{
			name:             "N+1_broker_N+1_image_matching_remote",
			brokerCaps:       api.BrokerImageCapGitTokenRemote + "," + api.BrokerImageCapNetnsSetup,
			brokerVersion:    "v0.14.0",
			tokenRemote:      "github.com/org/repo",
			cloneOfferToken:  true,
			wantUnscoped:     "",
			wantStaleCleared: true,
			wantTargetScoped: true,
		},
		{
			name:             "N+1_broker_N+1_image_empty_remote_fails_closed",
			brokerCaps:       api.BrokerImageCapGitTokenRemote + "," + api.BrokerImageCapNetnsSetup,
			brokerVersion:    "v0.14.0",
			tokenRemote:      "",
			cloneOfferToken:  false,
			wantUnscoped:     "",
			wantStaleCleared: true,
			wantTargetScoped: false,
			wantWarnSubstr:   startupWarnGitCredCleared,
			wantStartupWarn:  startupWarnGitCredCleared,
		},
		{
			name:             "N+1_broker_N+1_image_mismatched_remote_fails_closed",
			brokerCaps:       api.BrokerImageCapGitTokenRemote + "," + api.BrokerImageCapNetnsSetup,
			brokerVersion:    "v0.14.0",
			tokenRemote:      "github.com", // invalid scope for shared; mismatched for clone (offerToken=false)
			cloneOfferToken:  false,
			wantUnscoped:     "",
			wantStaleCleared: true,
			wantTargetScoped: false,
			wantWarnSubstr:   startupWarnGitCredCleared,
			wantStartupWarn:  startupWarnGitCredCleared,
		},
		{
			name:             "N_broker_N+1_image_preserves_existing_and_warns",
			brokerCaps:       "",
			brokerVersion:    "",
			tokenRemote:      "",
			cloneOfferToken:  false,
			wantUnscoped:     existingUnscoped,
			wantStaleCleared: false,
			wantTargetScoped: false,
			wantWarnSubstr:   startupWarnGitCredPreserved,
			wantStartupWarn:  startupWarnGitCredPreserved,
		},
		{
			name:             "intermediate_4338_broker_N+1_image_matching_remote",
			brokerCaps:       "",
			brokerVersion:    "",
			tokenRemote:      "github.com/org/repo",
			cloneOfferToken:  true,
			wantUnscoped:     "",
			wantStaleCleared: true,
			wantTargetScoped: true,
		},
		{
			name:             "intermediate_4338_broker_N+1_image_mismatched_remote_fails_closed",
			brokerCaps:       "",
			brokerVersion:    "",
			tokenRemote:      "github.com",
			cloneOfferToken:  false,
			wantUnscoped:     "",
			wantStaleCleared: true,
			wantTargetScoped: false,
			wantWarnSubstr:   startupWarnGitCredCleared,
			wantStartupWarn:  startupWarnGitCredCleared,
		},
	}

	for _, workspace := range []string{"clone", "shared"} {
		for _, lc := range lifecycles {
			for _, tc := range cases {
				t.Run(workspace+"/"+lc.name+"/"+tc.name, func(t *testing.T) {
					logPath := filepath.Join(t.TempDir(), "sciontool.log")
					scionlog.Reset()
					scionlog.SetLogPath(logPath)
					t.Cleanup(scionlog.Reset)

					resetInitStartupWarnings()
					t.Cleanup(resetInitStartupWarnings)

					t.Setenv(api.EnvBrokerCapabilities, tc.brokerCaps)
					t.Setenv(api.EnvBrokerVersion, tc.brokerVersion)
					t.Setenv(api.EnvGitTokenRemote, tc.tokenRemote)
					t.Setenv(api.EnvImageVersion, "v0.14.0")
					t.Setenv(api.EnvImageRevision, "deadbeef")
					t.Setenv("SCION_GITHUB_APP_ENABLED", "")
					t.Setenv("SCION_AGENT_NAME", "matrix-agent")

					home := t.TempDir()
					gitconfigPath := filepath.Join(home, ".gitconfig")
					writeGitconfig(t, gitconfigPath, lc.seedEntries)

					switch workspace {
					case "clone":
						// Verify CloneTokenAllowed matches the test's expectation on matching remote.
						if tc.cloneOfferToken {
							if !provision.CloneTokenAllowed(tc.tokenRemote, cloneURL) {
								t.Fatalf("expected CloneTokenAllowed(%q, %q) == true", tc.tokenRemote, cloneURL)
							}
						}
						if err := reconcileCloneCredentialHelper(gitconfigPath, func(*exec.Cmd) {}, tc.cloneOfferToken); err != nil {
							t.Fatalf("reconcileCloneCredentialHelper: %v", err)
						}
					case "shared":
						if err := configureSharedWorkspaceGitWithPolicy(home, 0, 0, false, initenv.Policy{}); err != nil {
							t.Fatalf("configureSharedWorkspaceGitWithPolicy: %v", err)
						}
					}

					if got := gitConfigGet(t, gitconfigPath, "credential.helper"); got != tc.wantUnscoped {
						t.Errorf("credential.helper = %q, want %q", got, tc.wantUnscoped)
					}
					if lc.name != "start" {
						gotStale := gitConfigGet(t, gitconfigPath, "credential."+staleScopedHost+".helper")
						if tc.wantStaleCleared && gotStale != "" {
							t.Errorf("stale scoped helper survived: %q", gotStale)
						}
						if !tc.wantStaleCleared && gotStale == "" {
							t.Errorf("existing scoped helper was unexpectedly cleared on %s", tc.name)
						}
					}
					gotTarget := gitConfigGet(t, gitconfigPath, "credential."+targetHostScope+".helper")
					if tc.wantTargetScoped {
						if gotTarget != provision.GitTokenCredentialHelper {
							t.Errorf("target scoped helper = %q, want %q", gotTarget, provision.GitTokenCredentialHelper)
						}
						if gotPath := gitConfigGet(t, gitconfigPath, "credential."+targetHostScope+".useHttpPath"); gotPath != "true" {
							t.Errorf("target useHttpPath = %q, want true", gotPath)
						}
					} else if gotTarget != "" {
						t.Errorf("unexpected target scoped helper written: %q", gotTarget)
					}
					if gotOwn := gitConfigGet(t, gitconfigPath, "credential."+agentOwnScope+".helper"); gotOwn != agentOwnHelper {
						t.Errorf("agent own helper = %q, want preserved %q", gotOwn, agentOwnHelper)
					}

					// Check sciontool WARN log output.
					logBytes, _ := os.ReadFile(logPath)
					logText := string(logBytes)
					if tc.wantWarnSubstr != "" {
						if !strings.Contains(logText, "[WARN]") || !strings.Contains(logText, tc.wantWarnSubstr) {
							t.Errorf("log output missing [WARN] %q; got:\n%s", tc.wantWarnSubstr, logText)
						}
					} else if strings.Contains(logText, startupWarnGitCredCleared) || strings.Contains(logText, startupWarnGitCredPreserved) {
						t.Errorf("unexpected git credential WARN in log:\n%s", logText)
					}

					// Verify startup warnings flow into initial buildInitStartupStatusUpdate
					// and are omitted from periodic heartbeats.
					upd := buildInitStartupStatusUpdate(time.Now().Add(-10*time.Millisecond), "2026-12-14T00:00:00Z")
					if upd.ReportedRuntime == nil || upd.ReportedRuntime.ImageRevision != "deadbeef" {
						t.Errorf("initial StatusUpdate missing expected ReportedRuntime: %+v", upd.ReportedRuntime)
					}
					if tc.wantStartupWarn != "" {
						if !slices.Contains(upd.StartupWarnings, tc.wantStartupWarn) {
							t.Errorf("initial StatusUpdate.StartupWarnings = %v, want %q", upd.StartupWarnings, tc.wantStartupWarn)
						}
					} else if len(upd.StartupWarnings) != 0 {
						t.Errorf("initial StatusUpdate.StartupWarnings = %v, want empty", upd.StartupWarnings)
					}

					hbRaw, err := json.Marshal(hub.StatusUpdate{Heartbeat: true})
					if err != nil {
						t.Fatalf("marshal heartbeat: %v", err)
					}
					if strings.Contains(string(hbRaw), "startupWarnings") || strings.Contains(string(hbRaw), "reportedRuntime") {
						t.Errorf("heartbeat JSON must omit startupWarnings and reportedRuntime: %s", hbRaw)
					}
				})
			}
		}
	}

	// Simulated N image (legacy sciontool that ignores SCION_BROKER_CAPABILITIES
	// and SCION_BROKER_VERSION) under both N+1 Broker and N Broker: verify the
	// additive broker env vars do not disturb TokenRemoteCredentialScope /
	// CloneTokenAllowed, and legacy StatusUpdate JSON cleanly omits provenance.
	for _, tc := range []struct {
		name        string
		brokerCaps  string
		tokenRemote string
		wantAllowed bool
	}{
		{
			name:        "N+1_broker_N_image_ignores_broker_caps_uses_token_remote",
			brokerCaps:  api.BrokerImageCapGitTokenRemote + "," + api.BrokerImageCapNetnsSetup,
			tokenRemote: "github.com/org/repo",
			wantAllowed: true,
		},
		{
			name:        "N_broker_N_image_no_caps_no_token_remote",
			brokerCaps:  "",
			tokenRemote: "",
			wantAllowed: false,
		},
	} {
		t.Run("simulated_legacy_image/"+tc.name, func(t *testing.T) {
			t.Setenv(api.EnvBrokerCapabilities, tc.brokerCaps)
			t.Setenv(api.EnvBrokerVersion, "v0.14.0")
			t.Setenv(api.EnvGitTokenRemote, tc.tokenRemote)

			gotAllowed := provision.CloneTokenAllowed(os.Getenv(api.EnvGitTokenRemote), cloneURL)
			if gotAllowed != tc.wantAllowed {
				t.Errorf("CloneTokenAllowed = %v, want %v", gotAllowed, tc.wantAllowed)
			}
			_, gotScoped := provision.TokenRemoteCredentialScope(os.Getenv(api.EnvGitTokenRemote))
			if gotScoped != tc.wantAllowed {
				t.Errorf("TokenRemoteCredentialScope scoped = %v, want %v", gotScoped, tc.wantAllowed)
			}

			// Legacy N image sends StatusUpdate without ReportedRuntime or StartupWarnings.
			legacyRaw, err := json.Marshal(hub.StatusUpdate{Phase: "running", Activity: "initializing", Message: "Agent started"})
			if err != nil {
				t.Fatalf("marshal legacy StatusUpdate: %v", err)
			}
			if strings.Contains(string(legacyRaw), "reportedRuntime") || strings.Contains(string(legacyRaw), "startupWarnings") {
				t.Errorf("legacy StatusUpdate unexpectedly contained N+1 fields: %s", legacyRaw)
			}
		})
	}
}
