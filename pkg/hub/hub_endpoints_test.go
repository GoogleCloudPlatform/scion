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

package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/urlredact"
)

func resolveForTest(t *testing.T, base HubEndpoints, dbValue string) (HubEndpoints, string) {
	t.Helper()
	var buf bytes.Buffer
	got := ResolveHubEndpoints(base, dbValue, slog.New(slog.NewTextHandler(&buf, nil)))
	return got, buf.String()
}

// TestResolveHubEndpoints_Precedence covers the precedence of
// server.hub.public_url at startup: a valid database value first, then the
// operator endpoint (flags, SCION_SERVER_BASE_URL, settings.yaml, fallbacks)
// as a Layer-0 default beneath the DB value.
func TestResolveHubEndpoints_Precedence(t *testing.T) {
	const (
		fileURL = "https://file.example.com"
		envURL  = "https://env.example.com"
		dbURL   = "https://db.example.com"
	)
	tests := []struct {
		name       string
		base       HubEndpoints
		dbValue    string
		wantPublic string
		wantSource string
	}{
		{"file only", HubEndpoints{Operator: fileURL, OperatorSource: "file"}, "", fileURL, "file"},
		{"env only", HubEndpoints{Operator: envURL, OperatorSource: "env"}, "", envURL, "env"},
		{"database only", HubEndpoints{Operator: "http://localhost:8080", OperatorSource: "localhost"}, dbURL, dbURL, HubEndpointSourceDatabase},
		{"database over file", HubEndpoints{Operator: fileURL, OperatorSource: "file"}, dbURL, dbURL, HubEndpointSourceDatabase},
		{"database over env", HubEndpoints{Operator: envURL, OperatorSource: "env"}, dbURL, dbURL, HubEndpointSourceDatabase},
		{"database over flag", HubEndpoints{Operator: "https://flag.example.com", OperatorSource: "flag"}, dbURL, dbURL, HubEndpointSourceDatabase},
		{"database value normalized", HubEndpoints{Operator: fileURL, OperatorSource: "file"}, "HTTPS://db.example.com/", dbURL, HubEndpointSourceDatabase},
		{"database value equal to operator", HubEndpoints{Operator: "http://hub.internal:8080", OperatorSource: "file"}, "http://hub.internal:8080/", "http://hub.internal:8080", "file"},
		{"database value differing only in case", HubEndpoints{Operator: "https://hub.example.com", OperatorSource: "file"}, "HTTPS://hub.example.com/", "https://hub.example.com", "file"},
		{"database value differing only in host case", HubEndpoints{Operator: "https://hub.example.com", OperatorSource: "file"}, "https://HUB.Example.com", "https://hub.example.com", "file"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, _ := resolveForTest(t, tt.base, tt.dbValue)
			if got.Public != tt.wantPublic || got.PublicSource != tt.wantSource {
				t.Errorf("Public = %q (source %q), want %q (source %q)", got.Public, got.PublicSource, tt.wantPublic, tt.wantSource)
			}
			if got.Operator != tt.base.Operator {
				t.Errorf("Operator = %q, want it unchanged (%q)", got.Operator, tt.base.Operator)
			}
		})
	}
}

// publicURLRejectedForms are public URL values the settings database must
// not hold. The save test (TestPutServerConfigDB_PublicURLRejected) and the
// startup fallback test share this table.
var publicURLRejectedForms = map[string]string{
	"relative":                 "db.example.com",
	"no host":                  "https://",
	"other scheme":             "ftp://db.example.com",
	"http non-loopback":        "http://db.example.com",
	"http localhost subdomain": "http://db.localhost",
	"credentials":              "https://u:p@db.example.com",
	"fragment":                 "https://db.example.com/#x",
	"query":                    "https://db.example.com/?a=b",
	"path":                     "https://db.example.com/hub",
	"port out of range":        "https://db.example.com:99999",
	"ipv6 zone":                "http://[fe80::1%25eth0]:80",
}

// TestResolveHubEndpoints_InvalidDatabaseValueFallsBack checks that an
// invalid database value is not used: the operator endpoint applies and an
// error is logged.
func TestResolveHubEndpoints_InvalidDatabaseValueFallsBack(t *testing.T) {
	for name, bad := range publicURLRejectedForms {
		t.Run(name, func(t *testing.T) {
			got, logged := resolveForTest(t, HubEndpoints{Operator: "https://file.example.com", OperatorSource: "file"}, bad)
			if got.Public != "https://file.example.com" || got.PublicSource != "file" {
				t.Errorf("Public = %q (source %q), want the file value", got.Public, got.PublicSource)
			}
			if !strings.Contains(logged, "level=ERROR") || !strings.Contains(logged, "invalid and is not used") {
				t.Errorf("expected an error log for the invalid database value, got: %s", logged)
			}
		})
	}
}

// TestResolveHubEndpoints_LogLines checks the startup log: one line naming
// the source and value of each endpoint, and a line when the database value
// overrides a settings.yaml value.
func TestResolveHubEndpoints_LogLines(t *testing.T) {
	_, logged := resolveForTest(t, HubEndpoints{Operator: "https://file.example.com", OperatorSource: "file"}, "https://db.example.com")
	for _, want := range []string{
		`msg="Hub operator endpoint (environment, flags and settings.yaml)" source=file endpoint=https://file.example.com`,
		`msg="Hub endpoint in effect" source=database endpoint=https://db.example.com`,
		"overrides the settings.yaml value",
	} {
		if !strings.Contains(logged, want) {
			t.Errorf("log does not contain %q:\n%s", want, logged)
		}
	}
	if n := strings.Count(logged, `msg="Hub endpoint in effect"`); n != 1 {
		t.Errorf("logged the endpoint in effect %d times, want once", n)
	}

	_, logged = resolveForTest(t, HubEndpoints{Operator: "http://localhost:8080", OperatorSource: "localhost"}, "https://db.example.com")
	if strings.Contains(logged, "overrides the settings.yaml value") {
		t.Errorf("no settings.yaml value was present, so no override line is expected, got:\n%s", logged)
	}
}

// TestResolveHubEndpoints_LogLinesSummarizeURLs checks that startup endpoint
// log lines summarize operator URLs (keeping scheme://host[:port] visible, or
// urlredact.Mask when unparseable) and omit userinfo, path, and query strings.
func TestResolveHubEndpoints_LogLinesSummarizeURLs(t *testing.T) {
	const (
		fakePass  = "fake-op-pass"
		fakeToken = "fake-op-token"
		rawOp     = "https://ops:" + fakePass + "@file.example.com:8443/prefix?token=" + fakeToken
		wantOp    = "https://file.example.com:8443"
		rawBad    = "https://ops:" + fakePass + "@file example.com/prefix?token=" + fakeToken
	)

	t.Run("override and operator lines", func(t *testing.T) {
		got, logged := resolveForTest(t, HubEndpoints{Operator: rawOp, OperatorSource: "file"}, "https://db.example.com")
		if got.Operator != rawOp {
			t.Errorf("Operator = %q, want original %q", got.Operator, rawOp)
		}
		for _, want := range []string{
			"file_value=" + wantOp,
			"database_value=https://db.example.com",
			`msg="Hub operator endpoint (environment, flags and settings.yaml)" source=file endpoint=` + wantOp,
			`msg="Hub endpoint in effect" source=database endpoint=https://db.example.com`,
		} {
			if !strings.Contains(logged, want) {
				t.Errorf("log does not contain %q:\n%s", want, logged)
			}
		}
		for _, forbidden := range []string{fakePass, fakeToken, "ops:", "/prefix", rawOp} {
			if strings.Contains(logged, forbidden) {
				t.Errorf("log must not contain %q:\n%s", forbidden, logged)
			}
		}
	})

	t.Run("operator in effect without db override", func(t *testing.T) {
		got, logged := resolveForTest(t, HubEndpoints{Operator: rawOp, OperatorSource: "env"}, "")
		if got.Public != rawOp {
			t.Errorf("Public = %q, want original %q", got.Public, rawOp)
		}
		for _, want := range []string{
			`msg="Hub operator endpoint (environment, flags and settings.yaml)" source=env endpoint=` + wantOp,
			`msg="Hub endpoint in effect" source=env endpoint=` + wantOp,
		} {
			if !strings.Contains(logged, want) {
				t.Errorf("log does not contain %q:\n%s", want, logged)
			}
		}
		for _, forbidden := range []string{fakePass, fakeToken, "ops:", "/prefix", rawOp} {
			if strings.Contains(logged, forbidden) {
				t.Errorf("log must not contain %q:\n%s", forbidden, logged)
			}
		}
	})

	t.Run("unparseable operator value masked", func(t *testing.T) {
		_, logged := resolveForTest(t, HubEndpoints{Operator: rawBad, OperatorSource: "file"}, "https://db.example.com")
		if !strings.Contains(logged, "file_value="+urlredact.Mask) {
			t.Errorf("expected masked file_value in log:\n%s", logged)
		}
		if !strings.Contains(logged, "endpoint="+urlredact.Mask) {
			t.Errorf("expected masked operator endpoint in log:\n%s", logged)
		}
		for _, forbidden := range []string{fakePass, fakeToken, "ops:", "/prefix", rawBad} {
			if strings.Contains(logged, forbidden) {
				t.Errorf("log must not contain %q:\n%s", forbidden, logged)
			}
		}
	})
}

// TestHubEndpointUses checks the per-use table: every use has an entry, and
// every use, including the OIDC issuer and transport audience defaults,
// gets the endpoint in effect (ptone/scion#3905).
func TestHubEndpointUses(t *testing.T) {
	uses := []HubEndpointUse{
		HubEndpointForAgents,
		HubEndpointForInviteLinks,
		HubEndpointForChatBridge,
		HubEndpointForPluginBrokers,
		HubEndpointForProjectSettings,
		HubEndpointForJoinResponse,
		HubEndpointForOIDCIssuer,
		HubEndpointForTransportAudience,
		HubEndpointForConduitCheck,
		HubEndpointForAgentLinks,
		HubEndpointForWebhooks,
		HubEndpointForSCIM,
	}
	if len(uses) != len(hubEndpointUses) {
		t.Errorf("hubEndpointUses has %d entries, this test lists %d uses", len(hubEndpointUses), len(uses))
	}
	e := HubEndpoints{Operator: "https://operator.example.com", Public: "https://db.example.com"}
	for _, use := range uses {
		if _, ok := hubEndpointUses[use]; !ok {
			t.Errorf("use %q has no entry in hubEndpointUses", use)
		}
		if got := e.For(use); got != e.Public {
			t.Errorf("For(%q) = %q, want the endpoint in effect %q", use, got, e.Public)
		}
	}
	if got := (HubEndpoints{Operator: "https://operator.example.com"}).For(HubEndpointForAgents); got != "https://operator.example.com" {
		t.Errorf("For with no public endpoint = %q, want the operator endpoint", got)
	}
}

// TestHubEndpointsFromConfig checks that a server built without resolved
// endpoints uses HubEndpoint for every use, and one with them uses the
// endpoint in effect.
func TestHubEndpointsFromConfig(t *testing.T) {
	srv := &Server{config: ServerConfig{HubEndpoint: "https://operator.example.com"}}
	if got := srv.HubEndpointFor(HubEndpointForInviteLinks); got != "https://operator.example.com" {
		t.Errorf("HubEndpointFor without resolved endpoints = %q, want HubEndpoint", got)
	}
	srv = &Server{config: ServerConfig{
		HubEndpoint:  "https://operator.example.com",
		HubEndpoints: &HubEndpoints{Operator: "https://operator.example.com", Public: "https://db.example.com"},
	}}
	for _, use := range []HubEndpointUse{HubEndpointForInviteLinks, HubEndpointForAgents, HubEndpointForOIDCIssuer} {
		if got := srv.HubEndpointFor(use); got != "https://db.example.com" {
			t.Errorf("HubEndpointFor(%q) = %q, want the database value", use, got)
		}
	}
}

// TestStoredPublicURL checks which settings rows count as a saved public URL
// at startup: an admin-saved (managed) row does; a seeded row does not, so a
// stale seeded value from an earlier settings.yaml cannot override the
// current file value.
func TestStoredPublicURL(t *testing.T) {
	ctx := context.Background()
	doc := json.RawMessage(`{"public_url":"https://saved.example.com"}`)

	t.Run("no row", func(t *testing.T) {
		got, err := StoredPublicURL(ctx, newFakeHubSettingStore())
		if err != nil || got != "" {
			t.Errorf("StoredPublicURL = %q, %v; want \"\", nil", got, err)
		}
	})
	t.Run("managed row", func(t *testing.T) {
		st := newFakeHubSettingStore()
		if _, err := st.UpsertHubSetting(ctx, "endpoints", doc, "admin@example.com", -1, "managed"); err != nil {
			t.Fatal(err)
		}
		got, err := StoredPublicURL(ctx, st)
		if err != nil || got != "https://saved.example.com" {
			t.Errorf("StoredPublicURL = %q, %v; want the saved value", got, err)
		}
	})
	t.Run("row awaiting origin backfill", func(t *testing.T) {
		st := newFakeHubSettingStore()
		if _, err := st.UpsertHubSetting(ctx, "endpoints", doc, "admin@example.com", -1, "seeded"); err != nil {
			t.Fatal(err)
		}
		got, err := StoredPublicURL(ctx, st)
		if err != nil || got != "https://saved.example.com" {
			t.Errorf("StoredPublicURL = %q, %v; want the saved value (BackfillOrigin makes this row managed)", got, err)
		}
	})
	t.Run("stale seeded row does not override a changed file value", func(t *testing.T) {
		st := newFakeHubSettingStore()
		stale := json.RawMessage(`{"public_url":"https://old-file.example.com"}`)
		if _, err := st.UpsertHubSetting(ctx, "endpoints", stale, "seed", -1, "seeded"); err != nil {
			t.Fatal(err)
		}
		got, err := StoredPublicURL(ctx, st)
		if err != nil || got != "" {
			t.Fatalf("StoredPublicURL = %q, %v; want a seeded row ignored", got, err)
		}
		resolved, _ := resolveForTest(t, HubEndpoints{Operator: "https://new-file.example.com", OperatorSource: "file"}, got)
		if resolved.Public != "https://new-file.example.com" || resolved.PublicSource != "file" {
			t.Errorf("Public = %q (source %q), want the current file value", resolved.Public, resolved.PublicSource)
		}
	})
	t.Run("malformed row", func(t *testing.T) {
		st := newFakeHubSettingStore()
		if _, err := st.UpsertHubSetting(ctx, "endpoints", json.RawMessage(`{"public_url":1}`), "admin@example.com", -1, "managed"); err != nil {
			t.Fatal(err)
		}
		got, err := StoredPublicURL(ctx, st)
		if err != nil || got != "" {
			t.Errorf("StoredPublicURL = %q, %v; want a malformed row ignored", got, err)
		}
	})
}

func TestAgentWebURL(t *testing.T) {
	srv := &Server{config: ServerConfig{
		HubEndpoint:  "https://operator.example.com/",
		HubEndpoints: &HubEndpoints{Operator: "https://operator.example.com/", Public: "https://public.example.com/"},
	}}
	if got, want := srv.AgentWebURL("agent-123"), "https://public.example.com/agents/agent-123"; got != want {
		t.Errorf("AgentWebURL = %q, want %q", got, want)
	}
	if got, want := srv.AgentWebURL("agent/with space"), "https://public.example.com/agents/agent%2Fwith%20space"; got != want {
		t.Errorf("AgentWebURL escaped = %q, want %q", got, want)
	}
	if got := srv.AgentWebURL("   "); got != "" {
		t.Errorf("AgentWebURL empty agentID = %q, want empty", got)
	}

	fallbackSrv := &Server{config: ServerConfig{HubEndpoint: "http://127.0.0.1:9810"}}
	if got, want := fallbackSrv.AgentWebURL("agent-abc"), "http://127.0.0.1:9810/agents/agent-abc"; got != want {
		t.Errorf("AgentWebURL fallback = %q, want %q", got, want)
	}

	emptyBaseSrv := &Server{}
	if got := emptyBaseSrv.AgentWebURL("agent-abc"); got != "" {
		t.Errorf("AgentWebURL empty base = %q, want empty", got)
	}
}

func setPublicIngressExperimentForEndpointsTest(t *testing.T, srv *Server, enabled bool) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range srv.experimentRegistry().All() {
		if e.Name == experiments.HubPublicIngress {
			e.Default = enabled
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	srv.experiments = reg
}

// TestHubEndpoints_PublicIngressFor verifies that HubEndpoints.For routes only
// HubEndpointForWebhooks to PublicIngress when set, while keeping all other
// uses on Public, and preserves existing Public/Operator fallback when unset.
func TestHubEndpoints_PublicIngressFor(t *testing.T) {
	e := HubEndpoints{
		Operator:      "https://operator.example.com",
		Public:        "https://hub.example.com",
		PublicIngress: "https://public.example.com",
	}
	if got := e.For(HubEndpointForWebhooks); got != e.PublicIngress {
		t.Errorf("For(HubEndpointForWebhooks) = %q, want %q", got, e.PublicIngress)
	}
	for _, use := range []HubEndpointUse{
		HubEndpointForAgents,
		HubEndpointForInviteLinks,
		HubEndpointForChatBridge,
		HubEndpointForPluginBrokers,
		HubEndpointForProjectSettings,
		HubEndpointForJoinResponse,
		HubEndpointForOIDCIssuer,
		HubEndpointForTransportAudience,
		HubEndpointForConduitCheck,
		HubEndpointForAgentLinks,
	} {
		if got := e.For(use); got != e.Public {
			t.Errorf("For(%q) with PublicIngress set = %q, want Public %q", use, got, e.Public)
		}
	}

	// Unset PublicIngress falls back to Public, then Operator.
	unset := HubEndpoints{Operator: "https://operator.example.com", Public: "https://hub.example.com"}
	if got := unset.For(HubEndpointForWebhooks); got != unset.Public {
		t.Errorf("For(HubEndpointForWebhooks) without PublicIngress = %q, want Public %q", got, unset.Public)
	}
	opOnly := HubEndpoints{Operator: "https://operator.example.com"}
	if got := opOnly.For(HubEndpointForWebhooks); got != opOnly.Operator {
		t.Errorf("For(HubEndpointForWebhooks) with Operator only = %q, want Operator %q", got, opOnly.Operator)
	}
}

// TestServerHubEndpoints_PublicIngress verifies that Server.HubEndpoints
// populates PublicIngress only when hub.public_ingress is active and the
// configured URL is valid and non-conflicting.
func TestServerHubEndpoints_PublicIngress(t *testing.T) {
	tests := []struct {
		name               string
		experimentOn       bool
		publicURL          string
		agentEndpoint      string
		publicIngressURL   string
		disabledCategories []string
		wantPublicIngress  string
		wantWebhookBase    string
	}{
		{
			name:              "active and normalized",
			experimentOn:      true,
			publicURL:         "https://hub.example.com",
			publicIngressURL:  "HTTPS://Public.Example.com/",
			wantPublicIngress: "https://public.example.com",
			wantWebhookBase:   "https://public.example.com",
		},
		{
			name:              "experiment disabled suppresses public ingress",
			experimentOn:      false,
			publicURL:         "https://hub.example.com",
			publicIngressURL:  "https://public.example.com",
			wantPublicIngress: "",
			wantWebhookBase:   "https://hub.example.com",
		},
		{
			name:              "unset public ingress URL",
			experimentOn:      true,
			publicURL:         "https://hub.example.com",
			publicIngressURL:  "",
			wantPublicIngress: "",
			wantWebhookBase:   "https://hub.example.com",
		},
		{
			name:              "invalid public ingress URL ignored",
			experimentOn:      true,
			publicURL:         "https://hub.example.com",
			publicIngressURL:  "https://public.example.com/with-path",
			wantPublicIngress: "",
			wantWebhookBase:   "https://hub.example.com",
		},
		{
			name:              "conflict with public_url host ignored",
			experimentOn:      true,
			publicURL:         "https://hub.example.com",
			publicIngressURL:  "https://hub.example.com:8443",
			wantPublicIngress: "",
			wantWebhookBase:   "https://hub.example.com",
		},
		{
			name:              "conflict with agent_endpoint host ignored",
			experimentOn:      true,
			publicURL:         "https://hub.example.com",
			agentEndpoint:     "https://agents.example.com",
			publicIngressURL:  "https://agents.example.com",
			wantPublicIngress: "",
			wantWebhookBase:   "https://hub.example.com",
		},
		{
			name:               "webhooks category disabled falls back to public for webhooks",
			experimentOn:       true,
			publicURL:          "https://hub.example.com",
			publicIngressURL:   "https://public.example.com",
			disabledCategories: []string{config.PublicIngressCategoryWebhooks},
			wantPublicIngress:  "https://public.example.com",
			wantWebhookBase:    "https://hub.example.com",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := &Server{config: ServerConfig{
				HubEndpoint:   tc.publicURL,
				HubEndpoints:  &HubEndpoints{Operator: tc.publicURL, Public: tc.publicURL},
				AgentEndpoint: tc.agentEndpoint,
				PublicIngress: config.PublicIngressConfig{
					URL:                tc.publicIngressURL,
					DisabledCategories: tc.disabledCategories,
				},
			}}
			setPublicIngressExperimentForEndpointsTest(t, srv, tc.experimentOn)

			eps := srv.HubEndpoints()
			if eps.PublicIngress != tc.wantPublicIngress {
				t.Errorf("HubEndpoints().PublicIngress = %q, want %q", eps.PublicIngress, tc.wantPublicIngress)
			}
			if got := srv.HubEndpointFor(HubEndpointForWebhooks); got != tc.wantWebhookBase {
				t.Errorf("HubEndpointFor(HubEndpointForWebhooks) = %q, want %q", got, tc.wantWebhookBase)
			}
			if got := srv.HubEndpointFor(HubEndpointForOIDCIssuer); got != tc.publicURL {
				t.Errorf("HubEndpointFor(HubEndpointForOIDCIssuer) = %q, want Public %q", got, tc.publicURL)
			}
		})
	}
}

// TestPublicIngress_AdvertisedWebhookURLs verifies that HMAC trigger webhook
// URLs, GitHub App webhook URL, and Jira webhook URL switch to PublicIngress
// when active, while hub_token trigger webhook URLs and GitHub App Setup URL
// always stay on Public (falling back to Operator).
func TestPublicIngress_AdvertisedWebhookURLs(t *testing.T) {
	const (
		operatorOrigin = "https://operator.example.com"
		hubOrigin      = "https://hub.example.com"
		publicOrigin   = "https://public.example.com"
		endpointID     = "11111111-2222-3333-4444-555555555555"
	)

	t.Run("public ingress active", func(t *testing.T) {
		srv := &Server{config: ServerConfig{
			HubEndpoint:   operatorOrigin,
			HubEndpoints:  &HubEndpoints{Operator: operatorOrigin, Public: hubOrigin},
			PublicIngress: config.PublicIngressConfig{URL: publicOrigin},
		}}
		setPublicIngressExperimentForEndpointsTest(t, srv, true)

		if got, want := srv.webhookEndpointIngressURL(endpointID, store.WebhookAuthModeHMAC), publicOrigin+"/api/v1/hooks/"+endpointID; got != want {
			t.Errorf("webhookEndpointIngressURL(hmac) = %q, want %q", got, want)
		}
		if got, want := srv.webhookEndpointIngressURL(endpointID, store.WebhookAuthModeHubToken), hubOrigin+"/api/v1/hooks/"+endpointID; got != want {
			t.Errorf("webhookEndpointIngressURL(hub_token) = %q, want %q", got, want)
		}
		hmacResp := srv.buildWebhookEndpointResponseWithCache(context.Background(), store.WebhookEndpoint{ID: endpointID, AuthMode: store.WebhookAuthModeHMAC}, nil)
		if got, want := hmacResp.URL, publicOrigin+"/api/v1/hooks/"+endpointID; got != want {
			t.Errorf("buildWebhookEndpointResponseWithCache(hmac).URL = %q, want %q", got, want)
		}
		defaultResp := srv.buildWebhookEndpointResponseWithCache(context.Background(), store.WebhookEndpoint{ID: endpointID}, nil)
		if got, want := defaultResp.URL, publicOrigin+"/api/v1/hooks/"+endpointID; got != want {
			t.Errorf("buildWebhookEndpointResponseWithCache(default).URL = %q, want %q", got, want)
		}
		hubTokenResp := srv.buildWebhookEndpointResponseWithCache(context.Background(), store.WebhookEndpoint{ID: endpointID, AuthMode: store.WebhookAuthModeHubToken}, nil)
		if got, want := hubTokenResp.URL, hubOrigin+"/api/v1/hooks/"+endpointID; got != want {
			t.Errorf("buildWebhookEndpointResponseWithCache(hub_token).URL = %q, want %q", got, want)
		}
		if got, want := srv.jiraWebhookURL(), publicOrigin+"/api/v1/webhooks/jira"; got != want {
			t.Errorf("jiraWebhookURL = %q, want %q", got, want)
		}
		if got, want := githubAppWebhookURL(srv.HubEndpointFor(HubEndpointForWebhooks)), publicOrigin+"/api/v1/webhooks/github"; got != want {
			t.Errorf("githubAppWebhookURL = %q, want %q", got, want)
		}
		if got, want := githubAppSetupURL(srv.HubEndpoints()), hubOrigin+"/github-app/setup"; got != want {
			t.Errorf("githubAppSetupURL = %q, want %q", got, want)
		}
	})

	t.Run("public ingress unset", func(t *testing.T) {
		srv := &Server{config: ServerConfig{
			HubEndpoint:  operatorOrigin,
			HubEndpoints: &HubEndpoints{Operator: operatorOrigin, Public: hubOrigin},
		}}
		setPublicIngressExperimentForEndpointsTest(t, srv, false)

		if got, want := srv.webhookEndpointIngressURL(endpointID, store.WebhookAuthModeHMAC), hubOrigin+"/api/v1/hooks/"+endpointID; got != want {
			t.Errorf("webhookEndpointIngressURL(hmac) = %q, want %q", got, want)
		}
		if got, want := srv.webhookEndpointIngressURL(endpointID, store.WebhookAuthModeHubToken), hubOrigin+"/api/v1/hooks/"+endpointID; got != want {
			t.Errorf("webhookEndpointIngressURL(hub_token) = %q, want %q", got, want)
		}
		if got, want := srv.jiraWebhookURL(), hubOrigin+"/api/v1/webhooks/jira"; got != want {
			t.Errorf("jiraWebhookURL = %q, want %q", got, want)
		}
		if got, want := githubAppWebhookURL(srv.HubEndpointFor(HubEndpointForWebhooks)), hubOrigin+"/api/v1/webhooks/github"; got != want {
			t.Errorf("githubAppWebhookURL = %q, want %q", got, want)
		}
		if got, want := githubAppSetupURL(srv.HubEndpoints()), hubOrigin+"/github-app/setup"; got != want {
			t.Errorf("githubAppSetupURL = %q, want %q", got, want)
		}
	})

	t.Run("operator fallback when Public is empty", func(t *testing.T) {
		srv := &Server{config: ServerConfig{
			HubEndpoint:   operatorOrigin,
			HubEndpoints:  &HubEndpoints{Operator: operatorOrigin},
			PublicIngress: config.PublicIngressConfig{URL: publicOrigin},
		}}
		setPublicIngressExperimentForEndpointsTest(t, srv, true)

		if got, want := srv.webhookEndpointIngressURL(endpointID, store.WebhookAuthModeHubToken), operatorOrigin+"/api/v1/hooks/"+endpointID; got != want {
			t.Errorf("webhookEndpointIngressURL(hub_token) operator fallback = %q, want %q", got, want)
		}
		if got, want := githubAppSetupURL(srv.HubEndpoints()), operatorOrigin+"/github-app/setup"; got != want {
			t.Errorf("githubAppSetupURL operator fallback = %q, want %q", got, want)
		}
	})

	t.Run("empty base falls back to relative paths", func(t *testing.T) {
		srv := &Server{}
		if got, want := srv.jiraWebhookURL(), "/api/v1/webhooks/jira"; got != want {
			t.Errorf("jiraWebhookURL empty = %q, want %q", got, want)
		}
		if got, want := githubAppWebhookURL(""), "/api/v1/webhooks/github"; got != want {
			t.Errorf("githubAppWebhookURL empty = %q, want %q", got, want)
		}
		if got, want := githubAppSetupURL(HubEndpoints{}), "/github-app/setup"; got != want {
			t.Errorf("githubAppSetupURL empty = %q, want %q", got, want)
		}
	})
}
