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

package opsettings

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/knadh/koanf/providers/confmap"
	"github.com/knadh/koanf/v2"
)

func TestMCPSection_LayerClassification(t *testing.T) {
	layer1Keys := []string{
		"server.mcp.enabled",
		"server.mcp.path",
		"server.mcp.public_url",
		"server.mcp.allowed_origins",
		"server.mcp.max_streams_per_principal",
		"server.mcp.stream_wait",
		"server.mcp.oauth",
		"server.mcp.oauth.static_clients",
	}
	for _, k := range layer1Keys {
		if got := OwningSection(k); got != MCPSectionName {
			t.Errorf("OwningSection(%q) = %q, want %q", k, got, MCPSectionName)
		}
		if !IsLayer1Key(k) {
			t.Errorf("IsLayer1Key(%q) = false, want true", k)
		}
	}

	layer0Keys := []string{
		"server.mcp.host",
		"server.mcp.port",
		config.MCPHubEndpointKey,
	}
	for _, k := range layer0Keys {
		if got := OwningSection(k); got != "" {
			t.Errorf("OwningSection(%q) = %q, want \"\" (Layer-0)", k, got)
		}
		if IsLayer1Key(k) {
			t.Errorf("IsLayer1Key(%q) = true, want false", k)
		}
		if !config.IsLayer0Key(k) {
			t.Errorf("config.IsLayer0Key(%q) = false, want true", k)
		}
	}

	restartKeys := []string{
		"server.mcp.enabled",
		"server.mcp.path",
		"server.mcp.public_url",
		"server.mcp.allowed_origins",
		"server.mcp.max_streams_per_principal",
		"server.mcp.stream_wait",
	}
	for _, k := range restartKeys {
		if !IsRestartRequired(k) {
			t.Errorf("IsRestartRequired(%q) = false, want true", k)
		}
	}
	if IsRestartRequired("server.mcp.oauth") || IsRestartRequired("server.mcp.oauth.static_clients") {
		t.Errorf("oauth.static_clients must be live-reloadable (RestartRequired=false)")
	}
}

func TestMCPSection_KoanfRoundTrip(t *testing.T) {
	k := koanf.New(".")
	err := k.Load(confmap.Provider(map[string]interface{}{
		"server.mcp.enabled":                   true,
		"server.mcp.host":                      "127.0.0.1",
		"server.mcp.port":                      9820,
		"server.mcp.hub_endpoint":              "https://hub.internal.example.com",
		"server.mcp.path":                      "/custom-mcp",
		"server.mcp.public_url":                "https://mcp.example.com",
		"server.mcp.allowed_origins":           []string{"https://app.example.com"},
		"server.mcp.max_streams_per_principal": 12,
		"server.mcp.stream_wait":               "45s",
		"server.mcp.oauth": map[string]interface{}{
			"static_clients": []interface{}{
				map[string]interface{}{
					"client_id":      "claude-desktop",
					"client_name":    "Claude Desktop",
					"redirect_uris":  []string{"http://127.0.0.1:8765/callback"},
					"allowed_scopes": []string{"mcp:messaging:read", "mcp:messaging"},
				},
			},
		},
	}, "."), nil)
	if err != nil {
		t.Fatalf("loading koanf: %v", err)
	}

	doc, err := ExtractSectionFromKoanf(k, MCPSectionName)
	if err != nil {
		t.Fatalf("ExtractSectionFromKoanf: %v", err)
	}
	if errs := Validate(MCPSectionName, doc); len(errs) > 0 {
		t.Fatalf("Validate returned unexpected errors: %+v", errs)
	}

	// Verify Layer-0 / never-writable keys are excluded from the extracted doc.
	var raw map[string]interface{}
	if err := json.Unmarshal(doc, &raw); err != nil {
		t.Fatalf("unmarshal extracted doc: %v", err)
	}
	for _, excluded := range []string{"host", "port", "hub_endpoint"} {
		if _, exists := raw[excluded]; exists {
			t.Errorf("extracted mcp section doc must not contain %q", excluded)
		}
	}

	loaded, err := LoadSectionsIntoKoanf(map[string]json.RawMessage{MCPSectionName: doc})
	if err != nil {
		t.Fatalf("LoadSectionsIntoKoanf: %v", err)
	}
	if !loaded.Bool("server.mcp.enabled") {
		t.Errorf("round-trip enabled = false, want true")
	}
	if got := loaded.String("server.mcp.path"); got != "/custom-mcp" {
		t.Errorf("round-trip path = %q, want /custom-mcp", got)
	}
	if got := loaded.String("server.mcp.public_url"); got != "https://mcp.example.com" {
		t.Errorf("round-trip public_url = %q, want https://mcp.example.com", got)
	}
	if got := loaded.String("server.mcp.stream_wait"); got != "45s" {
		t.Errorf("round-trip stream_wait = %q, want 45s", got)
	}
	if got := loaded.Int("server.mcp.max_streams_per_principal"); got != 12 {
		t.Errorf("round-trip max_streams_per_principal = %d, want 12", got)
	}
	if !loaded.Exists("server.mcp.oauth.static_clients") {
		t.Errorf("expected server.mcp.oauth.static_clients to exist after round-trip")
	}
}

func TestMCPSection_Validate(t *testing.T) {
	validCases := []struct {
		name string
		doc  string
	}{
		{"empty doc", `{}`},
		{"listener options with loopback http", `{"enabled":true,"path":"/mcp","public_url":"http://127.0.0.1:9820","allowed_origins":["https://app.example.com"],"max_streams_per_principal":0,"stream_wait":"55s"}`},
		{"https public_url and static clients", `{"public_url":"https://mcp.example.com/mcp","oauth":{"static_clients":[{"client_id":"cli-1","client_name":"CLI","redirect_uris":["http://localhost:9000/cb","https://app.example.com/cb"],"allowed_scopes":["mcp:messaging:read","mcp:artifact:read","mcp:artifact:invoke"]},{"client_id":"cli-2","redirect_uris":["http://[::1]:9000/cb"]}]}}`},
		{"empty static_clients clears list", `{"oauth":{"static_clients":[]}}`},
	}
	for _, tc := range validCases {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			if errs := Validate(MCPSectionName, json.RawMessage(tc.doc)); len(errs) > 0 {
				t.Fatalf("expected valid doc, got errors: %+v", errs)
			}
		})
	}

	invalidCases := []struct {
		name     string
		doc      string
		wantPath string
	}{
		{"hub_endpoint rejected by schema", `{"hub_endpoint":"https://hub.example.com"}`, ""},
		{"host rejected by schema", `{"host":"0.0.0.0"}`, ""},
		{"port rejected by schema", `{"port":9820}`, ""},
		{"unparseable stream_wait", `{"stream_wait":"not-a-duration"}`, "stream_wait"},
		{"zero stream_wait", `{"stream_wait":"0s"}`, "stream_wait"},
		{"negative stream_wait", `{"stream_wait":"-5s"}`, "stream_wait"},
		{"above ceiling stream_wait", `{"stream_wait":"56s"}`, "stream_wait"},
		{"negative max_streams_per_principal", `{"max_streams_per_principal":-1}`, "max_streams_per_principal"},
		{"non-loopback http public_url", `{"public_url":"http://mcp.example.com"}`, "public_url"},
		{"public_url with userinfo", `{"public_url":"https://user:pass@mcp.example.com"}`, "public_url"},
		{"public_url with query", `{"public_url":"https://mcp.example.com?a=1"}`, "public_url"},
		{"public_url with fragment", `{"public_url":"https://mcp.example.com#frag"}`, "public_url"},
		{"public_url with trailing whitespace", `{"public_url":"https://mcp.example.com "}`, "public_url"},
		{"empty client_id", `{"oauth":{"static_clients":[{"client_id":"","redirect_uris":["https://app.example.com/cb"]}]}}`, "oauth.static_clients[0].client_id"},
		{"whitespace client_id", `{"oauth":{"static_clients":[{"client_id":" cli ","redirect_uris":["https://app.example.com/cb"]}]}}`, "oauth.static_clients[0].client_id"},
		{"duplicate client_id", `{"oauth":{"static_clients":[{"client_id":"dup","redirect_uris":["https://a.example.com/cb"]},{"client_id":"dup","redirect_uris":["https://b.example.com/cb"]}]}}`, "oauth.static_clients[1].client_id"},
		{"missing redirect_uris", `{"oauth":{"static_clients":[{"client_id":"c1"}]}}`, "oauth.static_clients[0].redirect_uris"},
		{"non-loopback http redirect_uri", `{"oauth":{"static_clients":[{"client_id":"c1","redirect_uris":["http://evil.example.com/cb"]}]}}`, "oauth.static_clients[0].redirect_uris[0]"},
		{"redirect_uri with fragment", `{"oauth":{"static_clients":[{"client_id":"c1","redirect_uris":["https://app.example.com/cb#frag"]}]}}`, "oauth.static_clients[0].redirect_uris[0]"},
		{"redirect_uri with userinfo", `{"oauth":{"static_clients":[{"client_id":"c1","redirect_uris":["https://u:p@app.example.com/cb"]}]}}`, "oauth.static_clients[0].redirect_uris[0]"},
		{"invalid allowed_scope", `{"oauth":{"static_clients":[{"client_id":"c1","redirect_uris":["https://app.example.com/cb"],"allowed_scopes":["mcp:admin"]}]}}`, "oauth.static_clients[0].allowed_scopes[0]"},
		{"plural artifact scope alias rejected", `{"oauth":{"static_clients":[{"client_id":"c1","redirect_uris":["https://app.example.com/cb"],"allowed_scopes":["mcp:artifacts:read"]}]}}`, "oauth.static_clients[0].allowed_scopes[0]"},
		{"unpaired artifact invoke scope rejected", `{"oauth":{"static_clients":[{"client_id":"c1","redirect_uris":["https://app.example.com/cb"],"allowed_scopes":["mcp:artifact:invoke"]}]}}`, "oauth.static_clients[0].allowed_scopes"},
	}
	for _, tc := range invalidCases {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			errs := Validate(MCPSectionName, json.RawMessage(tc.doc))
			if len(errs) == 0 {
				t.Fatalf("expected validation error for %s, got none", tc.doc)
			}
			if tc.wantPath != "" {
				found := false
				for _, e := range errs {
					if e.Path == tc.wantPath || strings.Contains(e.Path, tc.wantPath) {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("expected error on path %q, got %+v", tc.wantPath, errs)
				}
			}
		})
	}
}
