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

//go:build linux

package maintenance

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/preflight"
)

// unsetTrustedProxiesFinding is the finding a hub with an https public URL
// and server.trusted_proxies unset gets.
func unsetTrustedProxiesFinding() []preflight.Finding {
	return []preflight.Finding{{
		Check: preflight.TransportProxyCheckName, Code: preflight.TransportProxyCheckName + ".trusted_proxies_not_set",
		Severity: preflight.SeverityWarn, Message: "server.trusted_proxies is not set", Remediation: "list the proxy",
	}}
}

// addReleaseWithScript publishes tag on gh with a custom shell script as the
// extracted `scion` binary.
func addReleaseWithScript(t *testing.T, gh *fakeGitHub, tag, published, script string) {
	t.Helper()
	tarball := createTestTarball(t, map[string][]byte{
		"scion":   []byte(script),
		"LICENSE": []byte("license"),
	})
	sum := sha256.Sum256(tarball)
	asset := BinaryAssetName()
	sums := fmt.Sprintf("%s  SHA256SUMS\n%s  %s\n", emptySHA256, hex.EncodeToString(sum[:]), asset)
	gh.files[downloadPath(tag, asset)] = tarball
	gh.files[downloadPath(tag, ChecksumsAssetName)] = []byte(sums)
	gh.setRelease(tag, published,
		"https://github.com"+downloadPath(tag, asset),
		"https://github.com"+downloadPath(tag, ChecksumsAssetName))
}

// update-binary writes the settings check after its preflight, and an
// unset required setting does not stop the update. When targeting an older
// binary that lacks `--settings-only`, it falls back safely to the running
// binary's settings check.
func TestBinaryUpdate_SettingsCheckWarnsOnly(t *testing.T) {
	gh := newFakeGitHub(t)
	gh.addRelease("nightly-20261023", "2026-10-23T04:00:00Z", "nightly-20261023")
	inst := &fakeInstaller{}
	e := newTestExecutor(gh, inst, "nightly-20261022")
	calls := 0
	e.settings = func() []preflight.Finding { calls++; return unsetTrustedProxiesFinding() }

	var log bytes.Buffer
	if err := e.Run(context.Background(), &log, map[string]string{"target_version": "nightly-20261023"}); err != nil {
		t.Fatalf("Run: %v\n%s", err, log.String())
	}
	out := log.String()
	if calls != 1 {
		t.Errorf("settings check ran %d times, want 1", calls)
	}
	section := strings.Index(out, "==> Settings check")
	if section < 0 || !strings.Contains(out, "WARNING ["+preflight.TransportProxyCheckName+".trusted_proxies_not_set]") {
		t.Fatalf("log lacks the settings check warning:\n%s", out)
	}
	if pre := strings.Index(out, "Preflight passed."); pre < 0 || pre > section {
		t.Errorf("the settings check is not after the installer preflight:\n%s", out)
	}
	if !strings.Contains(out, "does not support 'server preflight --settings-only'") {
		t.Errorf("log lacks fallback note for older binary:\n%s", out)
	}
	if !strings.Contains(strings.Join(inst.calls, ","), "restart") {
		t.Errorf("the update did not go on to the restart: %v", inst.calls)
	}

	// Without a settings check and with an older binary there is no section.
	var plain bytes.Buffer
	e2 := newTestExecutor(gh, &fakeInstaller{}, "nightly-20261022")
	if err := e2.Run(context.Background(), &plain, map[string]string{"target_version": "nightly-20261023"}); err != nil {
		t.Fatalf("Run: %v\n%s", err, plain.String())
	}
	if strings.Contains(plain.String(), "Settings check") {
		t.Errorf("a section without a settings check:\n%s", plain.String())
	}
}

func TestBinaryUpdate_CandidateSettingsCheck_Passes(t *testing.T) {
	gh := newFakeGitHub(t)
	argsFile := filepath.Join(t.TempDir(), "args.txt")
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "version" ]; then
  echo '{"version":"nightly-20261023"}'
  exit 0
fi
if [ "$1" = "server" ] && [ "$2" = "preflight" ]; then
  if [ "$3" = "--help" ]; then
    echo "Usage: scion server preflight --settings-only"
    exit 0
  fi
  echo "$*" > '%s'
  echo '{"version":1,"checks":["settings.transport_proxy"],"findings":[],"blocking":0,"warnings":0}'
  exit 0
fi
exit 1
`, argsFile)
	addReleaseWithScript(t, gh, "nightly-20261023", "2026-10-23T04:00:00Z", script)

	inst := &fakeInstaller{}
	e := newTestExecutor(gh, inst, "nightly-20261022")
	e.configPath = "/etc/scion/server.yaml"
	fallbackCalls := 0
	e.settings = func() []preflight.Finding { fallbackCalls++; return unsetTrustedProxiesFinding() }

	var log bytes.Buffer
	if err := e.Run(context.Background(), &log, map[string]string{"target_version": "nightly-20261023"}); err != nil {
		t.Fatalf("Run: %v\n%s", err, log.String())
	}
	out := log.String()
	if fallbackCalls != 0 {
		t.Errorf("fallback settings check called %d times, want 0", fallbackCalls)
	}
	section := strings.Index(out, "==> Settings check")
	install := strings.Index(out, "==> Installing nightly-20261023")
	verify := strings.Index(out, "==> Extracting and verifying binary")
	if section < 0 || verify < 0 || install < 0 || section < verify || section > install {
		t.Fatalf("settings check not between verification and install:\n%s", out)
	}
	if !strings.Contains(out, "No required settings are unset.") {
		t.Errorf("log missing clean settings check output:\n%s", out)
	}
	gotArgs, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read args file: %v", err)
	}
	if !strings.Contains(string(gotArgs), "-c /etc/scion/server.yaml") {
		t.Errorf("candidate binary did not receive -c config path: %q", string(gotArgs))
	}
	if !strings.Contains(strings.Join(inst.calls, ","), "restart") {
		t.Errorf("update did not complete restart: %v", inst.calls)
	}
}

func TestBinaryUpdate_CandidateSettingsCheck_WarnsAndContinues(t *testing.T) {
	tests := []struct {
		name     string
		exitCode int
		report   string
		wantText string
	}{
		{
			name:     "new binary reports new required setting warning",
			exitCode: 0,
			report:   `{"version":1,"checks":["settings.new_feature"],"findings":[{"check":"settings.new_feature","code":"settings.new_feature.missing_key","severity":"warn","message":"server.new_key is required in this release","remediation":"set server.new_key"}],"blocking":0,"warnings":1}`,
			wantText: "WARNING [settings.new_feature.missing_key]: server.new_key is required in this release",
		},
		{
			name:     "new binary exits 3 with blocking finding still warns only",
			exitCode: 3,
			report:   `{"version":1,"checks":["settings.new_feature"],"findings":[{"check":"settings.new_feature","code":"settings.new_feature.rejected","severity":"block","message":"server.new_key is invalid","remediation":"fix server.new_key"}],"blocking":1,"warnings":0}`,
			wantText: "WARNING [settings.new_feature.rejected]: server.new_key is invalid",
		},
		{
			name:     "new binary exits 1 without readable report still warns only",
			exitCode: 1,
			report:   `not json`,
			wantText: "WARNING: target binary's settings check exited with status 1 without a readable report; continuing update.",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gh := newFakeGitHub(t)
			script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "version" ]; then
  echo '{"version":"nightly-20261023"}'
  exit 0
fi
if [ "$1" = "server" ] && [ "$2" = "preflight" ]; then
  if [ "$3" = "--help" ]; then
    echo "Usage: scion server preflight --settings-only"
    exit 0
  fi
  echo '%s'
  exit %d
fi
exit 1
`, tc.report, tc.exitCode)
			addReleaseWithScript(t, gh, "nightly-20261023", "2026-10-23T04:00:00Z", script)

			inst := &fakeInstaller{}
			e := newTestExecutor(gh, inst, "nightly-20261022")
			fallbackCalls := 0
			e.settings = func() []preflight.Finding { fallbackCalls++; return unsetTrustedProxiesFinding() }

			var log bytes.Buffer
			if err := e.Run(context.Background(), &log, map[string]string{"target_version": "nightly-20261023"}); err != nil {
				t.Fatalf("Run: %v\n%s", err, log.String())
			}
			out := log.String()
			if fallbackCalls != 0 {
				t.Errorf("fallback settings check called %d times, want 0", fallbackCalls)
			}
			if !strings.Contains(out, tc.wantText) {
				t.Errorf("log missing %q:\n%s", tc.wantText, out)
			}
			if !strings.Contains(strings.Join(inst.calls, ","), "restart") {
				t.Errorf("update did not complete restart: %v", inst.calls)
			}
		})
	}
}

func TestBinaryUpdate_CandidateSettingsCheck_Timeout(t *testing.T) {
	t.Run("check run timeout warns and continues", func(t *testing.T) {
		gh := newFakeGitHub(t)
		script := `#!/bin/sh
if [ "$1" = "version" ]; then
  echo '{"version":"nightly-20261023"}'
  exit 0
fi
if [ "$1" = "server" ] && [ "$2" = "preflight" ]; then
  if [ "$3" = "--help" ]; then
    echo "Usage: scion server preflight --settings-only"
    exit 0
  fi
  sleep 10
  exit 0
fi
exit 1
`
		addReleaseWithScript(t, gh, "nightly-20261023", "2026-10-23T04:00:00Z", script)

		inst := &fakeInstaller{}
		e := newTestExecutor(gh, inst, "nightly-20261022")
		e.settingsCheckTimeout = 150 * time.Millisecond
		e.settingsCheckWaitDelay = 100 * time.Millisecond

		var log bytes.Buffer
		if err := e.Run(context.Background(), &log, map[string]string{"target_version": "nightly-20261023"}); err != nil {
			t.Fatalf("Run: %v\n%s", err, log.String())
		}
		out := log.String()
		if !strings.Contains(out, "WARNING: target binary's settings check timed out") {
			t.Errorf("log missing timeout warning:\n%s", out)
		}
		if !strings.Contains(strings.Join(inst.calls, ","), "restart") {
			t.Errorf("update did not complete restart after timeout: %v", inst.calls)
		}
	})

	t.Run("probe timeout falls back and continues", func(t *testing.T) {
		gh := newFakeGitHub(t)
		script := `#!/bin/sh
if [ "$1" = "version" ]; then
  echo '{"version":"nightly-20261023"}'
  exit 0
fi
if [ "$1" = "server" ] && [ "$2" = "preflight" ]; then
  sleep 10
  exit 0
fi
exit 1
`
		addReleaseWithScript(t, gh, "nightly-20261023", "2026-10-23T04:00:00Z", script)

		inst := &fakeInstaller{}
		e := newTestExecutor(gh, inst, "nightly-20261022")
		e.settingsCheckProbeTimeout = 150 * time.Millisecond
		e.settingsCheckWaitDelay = 100 * time.Millisecond
		fallbackCalls := 0
		e.settings = func() []preflight.Finding { fallbackCalls++; return unsetTrustedProxiesFinding() }

		var log bytes.Buffer
		if err := e.Run(context.Background(), &log, map[string]string{"target_version": "nightly-20261023"}); err != nil {
			t.Fatalf("Run: %v\n%s", err, log.String())
		}
		out := log.String()
		if fallbackCalls != 1 {
			t.Errorf("fallback settings check called %d times, want 1", fallbackCalls)
		}
		if !strings.Contains(out, "probing target binary for settings check timed out") {
			t.Errorf("log missing probe timeout note:\n%s", out)
		}
		if !strings.Contains(strings.Join(inst.calls, ","), "restart") {
			t.Errorf("update did not complete restart after probe timeout: %v", inst.calls)
		}
	})
}

func TestBinaryUpdate_CandidateSettingsCheck_BrokerBlockGating(t *testing.T) {
	tests := []struct {
		name        string
		exitCode    int
		report      string
		wantBlocked bool
		wantErrSub  string
	}{
		{
			name:        "blocks before swap on broker.private_state_permissions.unrepairable",
			exitCode:    3,
			report:      `{"version":1,"checks":["broker.private_state_permissions"],"findings":[{"check":"broker.private_state_permissions","code":"broker.private_state_permissions.unrepairable","severity":"block","message":"1 private-state directory is world-writable","remediation":"chmod o-w /var/lib/scion"}],"blocking":1,"warnings":0}`,
			wantBlocked: true,
			wantErrSub:  "broker.private_state_permissions.unrepairable",
		},
		{
			name:        "blocks before swap on broker.retired_markers.unrepairable",
			exitCode:    3,
			report:      `{"version":1,"checks":["broker.retired_markers"],"findings":[{"check":"broker.retired_markers","code":"broker.retired_markers.unrepairable","severity":"block","message":"1 project has conflicting marker","remediation":"reconcile marker"}],"blocking":1,"warnings":0}`,
			wantBlocked: true,
			wantErrSub:  "broker.retired_markers.unrepairable",
		},
		{
			name:        "warns and continues on broker.* warn and info findings",
			exitCode:    0,
			report:      `{"version":1,"checks":["broker.private_state_permissions","broker.retired_markers"],"findings":[{"check":"broker.private_state_permissions","code":"broker.private_state_permissions.repairable","severity":"warn","message":"1 repairable dir"},{"check":"broker.retired_markers","code":"broker.retired_markers.bare_root_debris","severity":"info","message":"1 debris dir"}],"blocking":0,"warnings":1}`,
			wantBlocked: false,
		},
		{
			name:        "warns and continues on non-broker block finding",
			exitCode:    3,
			report:      `{"version":1,"checks":["settings.transport_proxy"],"findings":[{"check":"settings.transport_proxy","code":"settings.transport_proxy.rejected","severity":"block","message":"non-broker block"}],"blocking":1,"warnings":0}`,
			wantBlocked: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gh := newFakeGitHub(t)
			script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "version" ]; then
  echo '{"version":"nightly-20261023"}'
  exit 0
fi
if [ "$1" = "server" ] && [ "$2" = "preflight" ]; then
  if [ "$3" = "--help" ]; then
    echo "Usage: scion server preflight --settings-only"
    exit 0
  fi
  echo '%s'
  exit %d
fi
exit 1
`, tc.report, tc.exitCode)
			addReleaseWithScript(t, gh, "nightly-20261023", "2026-10-23T04:00:00Z", script)

			inst := &fakeInstaller{}
			e := newTestExecutor(gh, inst, "nightly-20261022")

			var log bytes.Buffer
			err := e.Run(context.Background(), &log, map[string]string{"target_version": "nightly-20261023"})
			calls := strings.Join(inst.calls, ",")
			if tc.wantBlocked {
				if err == nil {
					t.Fatalf("expected error blocking update, got nil\nlog:\n%s", log.String())
				}
				if !strings.Contains(err.Error(), tc.wantErrSub) {
					t.Errorf("error = %q, want substring %q", err.Error(), tc.wantErrSub)
				}
				if strings.Contains(calls, "install") || strings.Contains(calls, "restart") {
					t.Errorf("blocked update must fail before install/restart, got installer calls: %v", inst.calls)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v\nlog:\n%s", err, log.String())
			}
			if !strings.Contains(calls, "restart") {
				t.Errorf("non-blocking update did not complete restart: %v", inst.calls)
			}
		})
	}
}
