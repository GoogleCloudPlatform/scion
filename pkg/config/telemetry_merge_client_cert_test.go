/*
Copyright 2026 The Scion Authors.
*/

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

func telemetryWithClientCert(cert, key string) *api.ScionConfig {
	return &api.ScionConfig{Telemetry: &api.TelemetryConfig{Cloud: &api.TelemetryCloudConfig{
		Endpoint: "otel.example:4317",
		TLS:      &api.TelemetryTLS{CertFile: cert, KeyFile: key},
	}}}
}

// The telemetry client certificate and key merge as one setting per layer.
func TestMergeTelemetryConfig_ClientCertKeyPair(t *testing.T) {
	cases := []struct {
		name               string
		override           *api.ScionConfig
		wantCert, wantKey  string
		wantValidationFail bool
	}{
		{"override sets only cert", telemetryWithClientCert("/o/cert.pem", ""), "/o/cert.pem", "", true},
		{"override sets only key", telemetryWithClientCert("", "/o/key.pem"), "", "/o/key.pem", true},
		{"override sets both", telemetryWithClientCert("/o/cert.pem", "/o/key.pem"), "/o/cert.pem", "/o/key.pem", false},
		{"override sets neither", telemetryWithClientCert("", ""), "/b/cert.pem", "/b/key.pem", false},
		{"override has no tls", &api.ScionConfig{Telemetry: &api.TelemetryConfig{Cloud: &api.TelemetryCloudConfig{Endpoint: "e"}}}, "/b/cert.pem", "/b/key.pem", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := telemetryWithClientCert("/b/cert.pem", "/b/key.pem")
			got := MergeScionConfig(base, tc.override)
			tls := got.Telemetry.Cloud.TLS
			if tls.CertFile != tc.wantCert || tls.KeyFile != tc.wantKey {
				t.Errorf("merged cert/key = %q/%q, want %q/%q", tls.CertFile, tls.KeyFile, tc.wantCert, tc.wantKey)
			}
			if err := ValidateTelemetryTLS(tls); (err != nil) != tc.wantValidationFail {
				t.Errorf("ValidateTelemetryTLS = %v, want failure %v", err, tc.wantValidationFail)
			}
			if b := base.Telemetry.Cloud.TLS; b.CertFile != "/b/cert.pem" || b.KeyFile != "/b/key.pem" {
				t.Errorf("base modified: %q/%q", b.CertFile, b.KeyFile)
			}
		})
	}
}

func TestValidateTemplateConfigPreflight_TelemetryTLS(t *testing.T) {
	boolValue := func(v bool) *bool { return &v }
	withTLS := func(tls *api.TelemetryTLS) *api.ScionConfig {
		return &api.ScionConfig{Telemetry: &api.TelemetryConfig{Cloud: &api.TelemetryCloudConfig{
			Endpoint: "otel.example:4317",
			TLS:      tls,
		}}}
	}

	cases := []struct {
		name      string
		cfg       *api.ScionConfig
		wantError string
	}{
		{
			name: "neither telemetry nor tls",
			cfg:  &api.ScionConfig{},
		},
		{
			name: "nil tls",
			cfg:  withTLS(nil),
		},
		{
			name: "empty tls",
			cfg:  withTLS(&api.TelemetryTLS{}),
		},
		{
			name: "both cert and key",
			cfg:  telemetryWithClientCert("/certs/client.pem", "/certs/client-key.pem"),
		},
		{
			name:      "cert only",
			cfg:       telemetryWithClientCert("/certs/client.pem", ""),
			wantError: "cert_file and key_file must be set together",
		},
		{
			name:      "key only",
			cfg:       telemetryWithClientCert("", "/certs/client-key.pem"),
			wantError: "cert_file and key_file must be set together",
		},
		{
			name:      "plaintext with client cert",
			cfg:       withTLS(&api.TelemetryTLS{Enabled: boolValue(false), CertFile: "/certs/client.pem", KeyFile: "/certs/client-key.pem"}),
			wantError: "conflicts",
		},
		{
			name:      "merged cross-layer cert from base and key from override fails",
			cfg:       MergeScionConfig(telemetryWithClientCert("/b/cert.pem", ""), telemetryWithClientCert("", "/o/key.pem")),
			wantError: "cert_file and key_file must be set together",
		},
		{
			name:      "merged base pair overridden by cert only fails",
			cfg:       MergeScionConfig(telemetryWithClientCert("/b/cert.pem", "/b/key.pem"), telemetryWithClientCert("/o/cert.pem", "")),
			wantError: "cert_file and key_file must be set together",
		},
		{
			name:      "merged base pair overridden by key only fails",
			cfg:       MergeScionConfig(telemetryWithClientCert("/b/cert.pem", "/b/key.pem"), telemetryWithClientCert("", "/o/key.pem")),
			wantError: "cert_file and key_file must be set together",
		},
		{
			name: "merged base pair plus override with unrelated TLS field stays valid",
			cfg:  MergeScionConfig(telemetryWithClientCert("/b/cert.pem", "/b/key.pem"), withTLS(&api.TelemetryTLS{CAFile: "/o/ca.pem"})),
		},
		{
			name:      "merged plaintext base plus valid pair override conflicts",
			cfg:       MergeScionConfig(withTLS(&api.TelemetryTLS{Enabled: boolValue(false)}), telemetryWithClientCert("/o/cert.pem", "/o/key.pem")),
			wantError: "conflicts",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			findings := ValidateTemplateConfigPreflight(tc.cfg)
			if tc.wantError == "" {
				if len(findings) != 0 {
					t.Fatalf("ValidateTemplateConfigPreflight findings = %+v, want none", findings)
				}
				return
			}
			if len(findings) != 1 || findings[0].Path != "telemetry.cloud.tls" || !strings.Contains(findings[0].Message, tc.wantError) {
				t.Fatalf("ValidateTemplateConfigPreflight findings = %+v, want single telemetry.cloud.tls finding containing %q", findings, tc.wantError)
			}
		})
	}
}

func TestValidateTemplateAgentConfig_TelemetryTLS(t *testing.T) {
	cases := []struct {
		name      string
		yaml      string
		wantError string
	}{
		{
			name: "neither",
			yaml: "default_harness_config: claude\n",
		},
		{
			name: "both",
			yaml: "telemetry:\n  cloud:\n    tls:\n      cert_file: /certs/client.pem\n      key_file: /certs/client-key.pem\n",
		},
		{
			name:      "cert only",
			yaml:      "telemetry:\n  cloud:\n    tls:\n      cert_file: /certs/client.pem\n",
			wantError: "cert_file and key_file must be set together",
		},
		{
			name:      "key only",
			yaml:      "telemetry:\n  cloud:\n    tls:\n      key_file: /certs/client-key.pem\n",
			wantError: "cert_file and key_file must be set together",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// LoadConfig also loads persisted scion-agent.json at agent start,
			// so it must not hard-fail on telemetry TLS (start warns instead).
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "scion-agent.yaml"), []byte(tc.yaml), 0o644); err != nil {
				t.Fatal(err)
			}
			tpl := &Template{Name: "tls-test", Path: dir}
			if _, err := tpl.LoadConfig(); err != nil {
				t.Fatalf("LoadConfig unexpected error: %v", err)
			}

			findings, err := ValidateTemplateAgentConfig("scion-agent.yaml", []byte(tc.yaml))
			if err != nil {
				t.Fatalf("ValidateTemplateAgentConfig error = %v", err)
			}
			if tc.wantError == "" {
				if len(findings) != 0 {
					t.Fatalf("ValidateTemplateAgentConfig findings = %+v, want none", findings)
				}
			} else if len(findings) != 1 || findings[0].Path != "telemetry.cloud.tls" || !strings.Contains(findings[0].Message, tc.wantError) {
				t.Fatalf("ValidateTemplateAgentConfig findings = %+v, want single telemetry.cloud.tls finding containing %q", findings, tc.wantError)
			}
		})
	}
}
