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

package preflight

import (
	"context"
	"strings"
	"testing"
)

func TestLayer1ServerEnvCheck_HubBlocksAndNamesReplacements(t *testing.T) {
	r := NewRegistry()
	r.Register(Layer1ServerEnvCheck())

	rep := r.RunAll(context.Background(), Env{
		Environ: []string{
			"SCION_SERVER_HUB_ADMINEMAILS=admin@example.com",
			"SCION_SERVER_AUTH_AUTHORIZEDDOMAINS=example.com",
			"SCION_SERVER_TELEMETRY_ENFORCED=true",
			"SCION_SERVER_ADMIN_MODE=true",
			"SCION_SERVER_PORT=8080", // Layer-0: must not be flagged
		},
	})
	if rep.Blocking != 4 {
		t.Fatalf("blocking = %d, want 4 (findings: %+v)", rep.Blocking, rep.Findings)
	}
	if rep.Warnings != 0 {
		t.Fatalf("warnings = %d, want 0", rep.Warnings)
	}

	bySubject := map[string]Finding{}
	for _, f := range rep.Findings {
		if f.Code != Layer1ServerEnvCheckName+".rejected" {
			t.Errorf("code = %q, want %q", f.Code, Layer1ServerEnvCheckName+".rejected")
		}
		if !f.BlocksStartup {
			t.Errorf("finding %q has BlocksStartup=false, want true", f.Code)
		}
		if len(f.Subjects) != 1 {
			t.Fatalf("subjects = %v, want 1 subject", f.Subjects)
		}
		// Never quote env values in preflight findings.
		if strings.Contains(f.Message, "admin@example.com") || strings.Contains(f.Remediation, "admin@example.com") {
			t.Errorf("finding leaked env value: %+v", f)
		}
		bySubject[f.Subjects[0]] = f
	}

	adminF := bySubject["SCION_SERVER_HUB_ADMINEMAILS"]
	if !strings.Contains(adminF.Remediation, "SCION_SEED_SERVER_HUB_ADMINEMAILS") ||
		!strings.Contains(adminF.Remediation, "scion admin promote --email <you>") {
		t.Errorf("admin_emails remediation = %q", adminF.Remediation)
	}

	domF := bySubject["SCION_SERVER_AUTH_AUTHORIZEDDOMAINS"]
	if !strings.Contains(domF.Remediation, "SCION_SEED_SERVER_AUTH_AUTHORIZEDDOMAINS") {
		t.Errorf("authorized_domains remediation = %q", domF.Remediation)
	}

	telF := bySubject["SCION_SERVER_TELEMETRY_ENFORCED"]
	if !strings.Contains(telF.Remediation, "no seed equivalent; set it in the Web UI or Admin API") {
		t.Errorf("telemetry.enforced remediation = %q", telF.Remediation)
	}

	maintF := bySubject["SCION_SERVER_ADMIN_MODE"]
	if !strings.Contains(maintF.Remediation, "no seed equivalent; set it in the Web UI or Admin API") ||
		!strings.Contains(maintF.Remediation, "Admin → Maintenance") {
		t.Errorf("admin_mode remediation = %q", maintF.Remediation)
	}
}

func TestLayer1ServerEnvCheck_BrokerOnlyAcceptsHubEndpointAndWarnsOthers(t *testing.T) {
	r := NewRegistry()
	r.Register(Layer1ServerEnvCheck())

	// Broker-only with only SCION_SERVER_HUB_ENDPOINT: clean.
	rep := r.RunAll(context.Background(), Env{
		HubDisabled: true,
		Environ:     []string{"SCION_SERVER_HUB_ENDPOINT=https://hub.example.com"},
	})
	if rep.Blocking != 0 || rep.Warnings != 0 || len(rep.Findings) != 0 {
		t.Fatalf("broker-only with HUB_ENDPOINT: got %+v, want clean", rep)
	}

	// Broker-only with HUB_ENDPOINT + another Layer-1 var: warns on the other only.
	rep = r.RunAll(context.Background(), Env{
		HubDisabled: true,
		Environ: []string{
			"SCION_SERVER_HUB_ENDPOINT=https://hub.example.com",
			"SCION_SERVER_HUB_ADMINEMAILS=admin@example.com",
		},
	})
	if rep.Blocking != 0 || rep.Warnings != 1 {
		t.Fatalf("broker-only: blocking=%d warnings=%d, want 0/1 (findings: %+v)", rep.Blocking, rep.Warnings, rep.Findings)
	}
	if rep.Findings[0].Code != Layer1ServerEnvCheckName+".ignored" || rep.Findings[0].Subjects[0] != "SCION_SERVER_HUB_ADMINEMAILS" {
		t.Fatalf("unexpected finding: %+v", rep.Findings[0])
	}
	if rep.Findings[0].BlocksStartup {
		t.Errorf("non-hub ignored warning must not set BlocksStartup=true")
	}
}

func TestLayer1ServerEnvCheck_RelayWarnsAllIncludingHubEndpoint(t *testing.T) {
	r := NewRegistry()
	r.Register(Layer1ServerEnvCheck())

	rep := r.RunAll(context.Background(), Env{
		Role: "relay",
		Environ: []string{
			"SCION_SERVER_HUB_ENDPOINT=https://hub.example.com",
			"SCION_SERVER_HUB_ADMINEMAILS=admin@example.com",
		},
	})
	if rep.Blocking != 0 || rep.Warnings != 2 {
		t.Fatalf("relay: blocking=%d warnings=%d, want 0/2 (findings: %+v)", rep.Blocking, rep.Warnings, rep.Findings)
	}
}
