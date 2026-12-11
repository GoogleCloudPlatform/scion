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
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	core "github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/autoexpose"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/substrate"
)

func TestSubstrateServe_EnablePortForwardingGatingAndControlPortDenial(t *testing.T) {
	origDeps := defaultPrivilegeDropPreconditionDeps
	defaultPrivilegeDropPreconditionDeps = fakePrivilegeDropDeps(t)
	t.Cleanup(func() { defaultPrivilegeDropPreconditionDeps = origDeps })

	origFixup := bootstrapRootfsFixup
	bootstrapRootfsFixup = func(string) {}
	t.Cleanup(func() { bootstrapRootfsFixup = origFixup })

	tests := []struct {
		name            string
		addr            string
		enablePF        bool
		wantDisablePF   bool
		wantExtraDenied []int
	}{
		{
			name:            "default v1.0.x disabled on :80",
			addr:            ":80",
			enablePF:        false,
			wantDisablePF:   true,
			wantExtraDenied: []int{80},
		},
		{
			name:            "v1.1.0-rc.2 enabled on :80",
			addr:            ":80",
			enablePF:        true,
			wantDisablePF:   false,
			wantExtraDenied: []int{80},
		},
		{
			name:            "custom listen addr denies custom port",
			addr:            "127.0.0.1:8088",
			enablePF:        true,
			wantDisablePF:   false,
			wantExtraDenied: []int{8088},
		},
		{
			name:            "ephemeral port :0 adds no denied port",
			addr:            ":0",
			enablePF:        true,
			wantDisablePF:   false,
			wantExtraDenied: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			optsCh := make(chan InitRunOptions, 1)
			srv := newSubstrateServeServerWithAddr(tc.addr, func(_ []string, opts InitRunOptions) int {
				optsCh <- opts
				return 0
			}, substrate.WithNonceVerifier(substrate.FirstBootstrapWinsVerifier{}))

			body, err := json.Marshal(substrate.BootstrapRequest{
				Env:                  map[string]string{},
				StartCmd:             "true",
				ControlToken:         "tok",
				EnablePortForwarding: tc.enablePF,
			})
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			req := httptest.NewRequest(http.MethodPost, "/scion/v1/bootstrap", bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer nonce")
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("bootstrap status = %d, want 200; body = %s", rec.Code, rec.Body.String())
			}

			select {
			case got := <-optsCh:
				if got.DisablePortForwarding != tc.wantDisablePF {
					t.Errorf("DisablePortForwarding = %v, want %v", got.DisablePortForwarding, tc.wantDisablePF)
				}
				if !slices.Equal(got.ExtraDeniedPorts, tc.wantExtraDenied) {
					t.Errorf("ExtraDeniedPorts = %v, want %v", got.ExtraDeniedPorts, tc.wantExtraDenied)
				}
				if !got.RequirePrivilegeDrop {
					t.Error("RequirePrivilegeDrop = false, want true")
				}
				if !got.DisableReExec {
					t.Error("DisableReExec = false, want true")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for runInit")
			}
		})
	}
}

func TestConduitPolicyWithExtraDenied_MergesAndPreservesFailureSemantics(t *testing.T) {
	// Empty env policy + extra port 80 denies 80 and leaves other ports open.
	p := conduitPolicyWithExtraDenied(func(string) string { return "" }, []int{80})
	if !p.PortDenied(80) {
		t.Error("port 80 should be denied")
	}
	if p.PortDenied(3000) {
		t.Error("port 3000 should not be denied")
	}

	// Operator policy with existing deny_ports keeps both operator ports and 80.
	p = conduitPolicyWithExtraDenied(func(k string) string {
		if k == core.EnvPolicy {
			return `{"deny_ports":[5432],"disable_ssh":true}`
		}
		return ""
	}, []int{80, 5432})
	if !p.PortDenied(80) || !p.PortDenied(5432) || !p.DisableSSH {
		t.Errorf("merged policy = %+v, want ports 80 & 5432 denied and DisableSSH=true", p)
	}
	if p.PortDenied(3000) {
		t.Error("port 3000 should remain allowed")
	}

	// Malformed policy still fails closed on every port and SSH.
	p = conduitPolicyWithExtraDenied(func(k string) string {
		if k == core.EnvPolicy {
			return `{not-json`
		}
		return ""
	}, []int{80})
	if !p.PortDenied(3000) || !p.DisableSSH {
		t.Errorf("malformed policy did not fail closed: %+v", p)
	}
}

func TestMergeDeniedPorts_DoesNotMutateDefaultDeniedPorts(t *testing.T) {
	orig := append([]int(nil), autoexpose.DefaultDeniedPorts...)
	merged := mergeDeniedPorts(autoexpose.DefaultDeniedPorts, []int{80, 9810})
	if !slices.Equal(autoexpose.DefaultDeniedPorts, orig) {
		t.Fatalf("DefaultDeniedPorts mutated: got %v, want %v", autoexpose.DefaultDeniedPorts, orig)
	}
	if !slices.Contains(merged, 80) || !slices.Contains(merged, 9810) {
		t.Errorf("merged = %v, want 80 and 9810", merged)
	}
}

func TestSubstrateServe_BoundEphemeralListenerDeniesConcretePort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen :0: %v", err)
	}
	defer func() { _ = ln.Close() }()

	boundPort := ln.Addr().(*net.TCPAddr).Port
	if boundPort <= 0 {
		t.Fatalf("bound port = %d, want > 0", boundPort)
	}
	if got := parseSubstrateServePort(ln.Addr().String()); got != boundPort {
		t.Fatalf("parseSubstrateServePort(%q) = %d, want %d", ln.Addr().String(), got, boundPort)
	}
	opts := substrateServeInitOptionsForBootstrap(substrate.BootstrapInitOptions{EnablePortForwarding: true}, parseSubstrateServePort(ln.Addr().String()))
	if !slices.Equal(opts.ExtraDeniedPorts, []int{boundPort}) {
		t.Fatalf("ExtraDeniedPorts = %v, want [%d]", opts.ExtraDeniedPorts, boundPort)
	}
}

func TestParseSubstrateServePort(t *testing.T) {
	tests := []struct {
		addr string
		want int
	}{
		{":80", 80},
		{"0.0.0.0:80", 80},
		{"[::]:8080", 8080},
		{"127.0.0.1:18080", 18080},
		{":0", 0},
		{"", 0},
		{"not-an-addr", 0},
		{":99999", 0},
	}
	for _, tc := range tests {
		if got := parseSubstrateServePort(tc.addr); got != tc.want {
			t.Errorf("parseSubstrateServePort(%q) = %d, want %d", tc.addr, got, tc.want)
		}
	}
}
