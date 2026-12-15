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

//go:build unix

package commands

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hub"
)

func clearProxyEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(k, "")
	}
}

func TestRunInit_UnresolvableHubHost_FailsWithClearError(t *testing.T) {
	clearProxyEnv(t)
	f := newRunInitStagedFixture(t)
	if err := os.MkdirAll(filepath.Dir(f.tokenPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.tokenPath, []byte("test-agent-token"), 0o600); err != nil {
		t.Fatal(err)
	}

	origLookup := lookupHubHost
	lookupHubHost = func(_ context.Context, host string) ([]string, error) {
		return nil, &net.DNSError{
			Err:        "no such host",
			Name:       host,
			Server:     "127.0.0.11:53",
			IsNotFound: true,
		}
	}
	t.Cleanup(func() { lookupHubHost = origLookup })

	t.Cleanup(hub.SetHubTestSandboxed())
	t.Setenv(hub.EnvHubEndpoint, "https://hub.unresolvable.invalid:8443")
	t.Setenv(hub.EnvHubURL, "")
	t.Setenv(hub.EnvAgentID, "agent-dns-test")

	childMarker := filepath.Join(t.TempDir(), "child-ran")
	got := f.run(t, `touch "$2"`, childMarker)
	if got == 0 {
		t.Fatalf("RunInit() = 0, want non-zero exit code when hub address cannot be resolved")
	}
	if _, err := os.Stat(childMarker); !os.IsNotExist(err) {
		t.Fatalf("child command should not have run when hub address cannot be resolved")
	}

	infoBytes, err := os.ReadFile(filepath.Join(f.agentHome, "agent-info.json"))
	if err != nil {
		t.Fatalf("expected agent-info.json to record init failure: %v", err)
	}
	var info struct {
		Phase  string `json:"phase"`
		Detail struct {
			Message string `json:"message"`
		} `json:"detail"`
	}
	if err := json.Unmarshal(infoBytes, &info); err != nil {
		t.Fatalf("unmarshal agent-info.json: %v", err)
	}
	if info.Phase != string(state.PhaseError) {
		t.Errorf("agent-info.json phase = %q, want %q", info.Phase, state.PhaseError)
	}
	if !strings.Contains(info.Detail.Message, "agent cannot resolve hub address") || !strings.Contains(info.Detail.Message, "hub.unresolvable.invalid") {
		t.Errorf("agent-info.json detail.message = %q, want clear hub address resolution error naming host", info.Detail.Message)
	}

	logOut := f.readLog()
	if !strings.Contains(logOut, "agent cannot resolve hub address") || !strings.Contains(logOut, "hub.unresolvable.invalid") {
		t.Errorf("agent.log missing clear hub address resolution error: %s", logOut)
	}
}

func TestRunInit_ProxiedHubHost_SkipsDirectLookupAndStartsChild(t *testing.T) {
	clearProxyEnv(t)
	f := newRunInitStagedFixture(t)
	if err := os.MkdirAll(filepath.Dir(f.tokenPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.tokenPath, []byte("test-agent-token"), 0o600); err != nil {
		t.Fatal(err)
	}

	origLookup := lookupHubHost
	lookupHubHost = func(_ context.Context, host string) ([]string, error) {
		t.Errorf("lookupHubHost unexpectedly called for proxied hub %q", host)
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	t.Cleanup(func() { lookupHubHost = origLookup })

	t.Cleanup(hub.SetHubTestSandboxed())
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:3128")
	t.Setenv(hub.EnvHubEndpoint, "https://hub.unresolvable.invalid:8443")
	t.Setenv(hub.EnvHubURL, "")
	t.Setenv(hub.EnvAgentID, "agent-dns-proxy")

	childMarker := filepath.Join(t.TempDir(), "child-ran")
	got := f.run(t, `touch "$2"`, childMarker)
	if got != 0 {
		t.Fatalf("RunInit() = %d, want 0 when hub is routed via HTTPS_PROXY (log: %s)", got, f.readLog())
	}
	if _, err := os.Stat(childMarker); err != nil {
		t.Fatalf("expected child command to run when hub is routed via proxy: %v", err)
	}
}

func TestRunInit_TransientDNSError_ContinuesStartup(t *testing.T) {
	clearProxyEnv(t)
	f := newRunInitStagedFixture(t)
	if err := os.MkdirAll(filepath.Dir(f.tokenPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.tokenPath, []byte("test-agent-token"), 0o600); err != nil {
		t.Fatal(err)
	}

	origLookup := lookupHubHost
	lookupHubHost = func(_ context.Context, host string) ([]string, error) {
		return nil, &net.DNSError{
			Err:         "server misbehaving",
			Name:        host,
			Server:      "127.0.0.11:53",
			IsTemporary: true,
		}
	}
	t.Cleanup(func() { lookupHubHost = origLookup })

	t.Cleanup(hub.SetHubTestSandboxed())
	t.Setenv(hub.EnvHubEndpoint, "https://hub.example.test:8443")
	t.Setenv(hub.EnvHubURL, "")
	t.Setenv(hub.EnvAgentID, "agent-dns-transient")

	childMarker := filepath.Join(t.TempDir(), "child-ran")
	got := f.run(t, `touch "$2"`, childMarker)
	if got != 0 {
		t.Fatalf("RunInit() = %d, want 0 on transient DNS failure (log: %s)", got, f.readLog())
	}
	if _, err := os.Stat(childMarker); err != nil {
		t.Fatalf("expected child command to run on transient DNS failure: %v", err)
	}
}

func TestRunInit_ResolvableHubHost_StartsChild(t *testing.T) {
	clearProxyEnv(t)
	f := newRunInitStagedFixture(t)
	if err := os.MkdirAll(filepath.Dir(f.tokenPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.tokenPath, []byte("test-agent-token"), 0o600); err != nil {
		t.Fatal(err)
	}

	origLookup := lookupHubHost
	var lookedUp string
	lookupHubHost = func(_ context.Context, host string) ([]string, error) {
		lookedUp = host
		return []string{"127.0.0.1"}, nil
	}
	t.Cleanup(func() { lookupHubHost = origLookup })

	t.Cleanup(hub.SetHubTestSandboxed())
	t.Setenv(hub.EnvHubEndpoint, "https://hub.example.test:8443")
	t.Setenv(hub.EnvHubURL, "")
	t.Setenv(hub.EnvAgentID, "agent-dns-ok")

	childMarker := filepath.Join(t.TempDir(), "child-ran")
	got := f.run(t, `touch "$2"`, childMarker)
	if got != 0 {
		t.Fatalf("RunInit() = %d, want 0 when hub host resolves (log: %s)", got, f.readLog())
	}
	if lookedUp != "hub.example.test" {
		t.Errorf("lookupHubHost called with %q, want %q", lookedUp, "hub.example.test")
	}
	if _, err := os.Stat(childMarker); err != nil {
		t.Fatalf("expected child command to run when hub host resolves: %v", err)
	}
}

func TestRunInit_LocalMode_SkipsHubResolution(t *testing.T) {
	clearProxyEnv(t)
	f := newRunInitStagedFixture(t)

	origLookup := lookupHubHost
	lookupHubHost = func(_ context.Context, host string) ([]string, error) {
		t.Errorf("lookupHubHost unexpectedly called in local mode for %q", host)
		return nil, errors.New("unexpected lookup")
	}
	t.Cleanup(func() { lookupHubHost = origLookup })

	t.Setenv(hub.EnvHubEndpoint, "")
	t.Setenv(hub.EnvHubURL, "")
	t.Setenv(hub.EnvAgentID, "")

	if got := f.run(t, "true"); got != 0 {
		t.Fatalf("RunInit() = %d, want 0 in local mode", got)
	}
}

func TestCheckHubHostResolvable(t *testing.T) {
	tests := []struct {
		name           string
		hubURL         string
		env            map[string]string
		lookupAddrs    []string
		lookupErr      error
		wantLookupHost string
		wantErrSubstr  []string
		forbidSubstr   string
	}{
		{
			name:   "ipv4 literal skips lookup",
			hubURL: "http://127.0.0.1:9810",
		},
		{
			name:   "ipv6 literal skips lookup",
			hubURL: "http://[::1]:9810",
		},
		{
			name:   "zoned ipv6 literal skips lookup",
			hubURL: "http://[fe80::1%25eth0]:9810",
		},
		{
			name:   "https proxy skips direct lookup",
			hubURL: "https://hub.unresolvable.invalid:8443",
			env:    map[string]string{"HTTPS_PROXY": "http://127.0.0.1:3128"},
		},
		{
			name:   "http proxy skips direct lookup for http hub",
			hubURL: "http://hub.unresolvable.invalid:8080",
			env:    map[string]string{"HTTP_PROXY": "http://proxy.internal:3128"},
		},
		{
			name:           "no_proxy bypasses proxy and checks hub host",
			hubURL:         "https://hub.unresolvable.invalid:8443",
			env:            map[string]string{"HTTPS_PROXY": "http://127.0.0.1:3128", "NO_PROXY": "hub.unresolvable.invalid"},
			lookupErr:      &net.DNSError{Err: "no such host", Name: "hub.unresolvable.invalid", Server: "127.0.0.11:53", IsNotFound: true},
			wantLookupHost: "hub.unresolvable.invalid",
			wantErrSubstr:  []string{"agent cannot resolve hub address", "hub.unresolvable.invalid", "no such host"},
			forbidSubstr:   "127.0.0.11",
		},
		{
			name:          "empty url rejected",
			hubURL:        "",
			wantErrSubstr: []string{"agent cannot resolve hub address", "invalid hub endpoint URL"},
		},
		{
			name:          "malformed url rejected",
			hubURL:        "://not-a-url",
			wantErrSubstr: []string{"agent cannot resolve hub address", "invalid hub endpoint URL"},
		},
		{
			name:          "url without host rejected",
			hubURL:        "https:///api/v1",
			wantErrSubstr: []string{"agent cannot resolve hub address", "invalid hub endpoint URL"},
		},
		{
			name:           "nxdomain fails fast without resolver IP",
			hubURL:         "https://hub.internal.test:443",
			lookupErr:      &net.DNSError{Err: "no such host", Name: "hub.internal.test", Server: "127.0.0.11:53", IsNotFound: true},
			wantLookupHost: "hub.internal.test",
			wantErrSubstr:  []string{"agent cannot resolve hub address", "hub.internal.test", "no such host"},
			forbidSubstr:   "127.0.0.11",
		},
		{
			name:           "transient temporary dns error tolerated",
			hubURL:         "https://hub.internal.test",
			lookupErr:      &net.DNSError{Err: "server misbehaving", Name: "hub.internal.test", IsTemporary: true},
			wantLookupHost: "hub.internal.test",
		},
		{
			name:           "dns timeout error tolerated",
			hubURL:         "https://hub.internal.test",
			lookupErr:      &net.DNSError{Err: "i/o timeout", Name: "hub.internal.test", IsTimeout: true},
			wantLookupHost: "hub.internal.test",
		},
		{
			name:           "context deadline exceeded tolerated",
			hubURL:         "https://hub.internal.test",
			lookupErr:      context.DeadlineExceeded,
			wantLookupHost: "hub.internal.test",
		},
		{
			name:           "empty address list rejected",
			hubURL:         "https://hub.internal.test",
			lookupAddrs:    []string{},
			wantLookupHost: "hub.internal.test",
			wantErrSubstr:  []string{"agent cannot resolve hub address", "hub.internal.test", "no addresses returned"},
		},
		{
			name:           "resolvable hostname succeeds",
			hubURL:         "https://hub.example.test:8443/prefix",
			lookupAddrs:    []string{"203.0.113.10"},
			wantLookupHost: "hub.example.test",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearProxyEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			origLookup := lookupHubHost
			var calledHost string
			called := false
			lookupHubHost = func(_ context.Context, host string) ([]string, error) {
				called = true
				calledHost = host
				return tc.lookupAddrs, tc.lookupErr
			}
			t.Cleanup(func() { lookupHubHost = origLookup })

			err := checkHubHostResolvable(context.Background(), tc.hubURL)
			if tc.wantLookupHost == "" {
				if called {
					t.Errorf("lookupHubHost unexpectedly called with %q", calledHost)
				}
			} else {
				if !called || calledHost != tc.wantLookupHost {
					t.Errorf("lookupHubHost called=(%v, %q), want (true, %q)", called, calledHost, tc.wantLookupHost)
				}
			}

			if len(tc.wantErrSubstr) == 0 {
				if err != nil {
					t.Fatalf("checkHubHostResolvable(%q) unexpected error: %v", tc.hubURL, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("checkHubHostResolvable(%q) = nil, want error containing %v", tc.hubURL, tc.wantErrSubstr)
			}
			for _, sub := range tc.wantErrSubstr {
				if !strings.Contains(err.Error(), sub) {
					t.Errorf("error %q missing substring %q", err.Error(), sub)
				}
			}
			if tc.forbidSubstr != "" && strings.Contains(err.Error(), tc.forbidSubstr) {
				t.Errorf("error %q must not contain %q", err.Error(), tc.forbidSubstr)
			}
		})
	}
}
