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

package telegram

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

func TestParseNewArgs(t *testing.T) {
	cases := []struct{ in, name, tpl, task string }{
		{"/new", "", "", ""},
		{"/new fix-bug", "fix-bug", "", ""},
		{"/new fix-bug fix the login page", "fix-bug", "", "fix the login page"},
		{"/new@scion_bot fix-bug  fix it", "fix-bug", "", "fix it"},
		{"/new fix-bug template=fast-dev fix it", "fix-bug", "fast-dev", "fix it"},
		{"/new fix-bug template=fast-dev", "fix-bug", "fast-dev", ""},
	}
	for _, c := range cases {
		name, tpl, task := parseNewArgs(c.in)
		if name != c.name || tpl != c.tpl || task != c.task {
			t.Errorf("parseNewArgs(%q) = %q, %q, %q; want %q, %q, %q", c.in, name, tpl, task, c.name, c.tpl, c.task)
		}
	}
}

func TestProjectDefaults(t *testing.T) {
	spec := "alpha=dev-template:gpu, beta=:small"
	if tpl, prof := projectDefaults(spec, "alpha"); tpl != "dev-template" || prof != "gpu" {
		t.Fatalf("alpha: got %q %q", tpl, prof)
	}
	if tpl, prof := projectDefaults(spec, "ALPHA"); tpl != "dev-template" || prof != "gpu" {
		t.Fatalf("case: got %q %q", tpl, prof)
	}
	if tpl, prof := projectDefaults(spec, "beta"); tpl != "" || prof != "small" {
		t.Fatalf("beta: got %q %q", tpl, prof)
	}
	if tpl, prof := projectDefaults(spec, "gamma"); tpl != "" || prof != "" {
		t.Fatalf("unknown project: got %q %q", tpl, prof)
	}
	if tpl, prof := projectDefaults("", "alpha"); tpl != "" || prof != "" {
		t.Fatalf("empty spec: got %q %q", tpl, prof)
	}
}

func TestHTTPHubClient_CreateAgent(t *testing.T) {
	var gotBody CreateAgentRequest
	var gotPath, gotOnBehalf, gotSigned string
	status := http.StatusCreated
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotOnBehalf = r.URL.Path, r.Header.Get(onBehalfOfHeader)
		gotSigned = r.Header.Get("X-Scion-Signed-Headers")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		switch status {
		case http.StatusCreated:
			_, _ = w.Write([]byte(`{"agent":{"id":"a-1","slug":"bug","name":"bug"}}`))
		case http.StatusForbidden:
			_, _ = w.Write([]byte(`{"error":{"code":"forbidden","message":"You don't have permission to create agents in this project"}}`))
		case http.StatusGatewayTimeout:
			_, _ = w.Write([]byte(`{"error":{"code":"start_outcome_unknown","message":"still starting"}}`))
		}
	}))
	defer hub.Close()
	c := NewHTTPHubClient(hub.URL, "", "", nil).(AgentCreator)
	req := CreateAgentRequest{Name: "bug", Template: "t", Task: "do it", Notify: true}

	agent, err := c.CreateAgent(context.Background(), "proj-1", req, "user:alice@example.com")
	require.NoError(t, err)
	assert.Equal(t, "a-1", agent.ID)
	assert.Equal(t, "/api/v1/projects/proj-1/agents", gotPath)
	assert.Equal(t, req, gotBody)
	assert.Equal(t, "user:alice@example.com", gotOnBehalf)
	assert.Contains(t, gotSigned, "x-scion-on-behalf-of")

	status = http.StatusOK
	_, err = c.CreateAgent(context.Background(), "proj-1", req, "user:alice@example.com")
	assert.ErrorIs(t, err, errAgentExists)

	status = http.StatusForbidden
	_, err = c.CreateAgent(context.Background(), "proj-1", req, "user:alice@example.com")
	var he *HubError
	require.ErrorAs(t, err, &he)
	assert.Equal(t, "forbidden", he.Code)

	status = http.StatusGatewayTimeout
	_, err = c.CreateAgent(context.Background(), "proj-1", req, "user:alice@example.com")
	require.ErrorAs(t, err, &he)
	assert.Equal(t, "start_outcome_unknown", he.Code)
}

func TestTemplateRole(t *testing.T) {
	spec := " lead-hub = full , lead-codex-hub=full,bad,x=superuser,ro=readonly,=full,Case=none"
	cases := map[string]string{
		"lead-hub":       "full",
		"lead-codex-hub": "full",
		"ro":             "readonly",
		"Case":           "none",
		"case":           "",
		"x":              "",
		"bad":            "",
		"other":          "",
		"":               "",
	}
	for tpl, want := range cases {
		if got := templateRole(spec, tpl); got != want {
			t.Errorf("templateRole(%q) = %q, want %q", tpl, got, want)
		}
	}
	if got := templateRole("", "lead-hub"); got != "" {
		t.Errorf("empty spec = %q", got)
	}
}

func TestTemplateBroker(t *testing.T) {
	spec := " lead = broker-lead , other=b2,bad,spaced=a b,=x,Case=b3"
	cases := map[string]string{
		"lead":   "broker-lead",
		"other":  "b2",
		"Case":   "b3",
		"case":   "",
		"bad":    "",
		"spaced": "",
		"nope":   "",
		"":       "",
	}
	for tpl, want := range cases {
		if got := templateBroker(spec, tpl); got != want {
			t.Errorf("templateBroker(%q) = %q, want %q", tpl, got, want)
		}
	}
	if got := templateBroker("", "lead"); got != "" {
		t.Errorf("empty spec = %q", got)
	}
}

func TestCheckRemovedTemplateProfiles(t *testing.T) {
	require.NoError(t, checkRemovedTemplateProfiles(map[string]string{"template_brokers": "a=b"}))
	assert.ErrorContains(t, checkRemovedTemplateProfiles(map[string]string{"template_profiles": "a=gpu"}), "template_profiles")
	t.Setenv(removedTemplateProfilesEnv, "a=gpu")
	assert.ErrorContains(t, checkRemovedTemplateProfiles(nil), "SCION_TELEGRAM_TEMPLATE_PROFILES")
}

func TestLeadTemplateFor(t *testing.T) {
	spec := " alpha = lead-hub : lead-broker ,beta=lead2,bad,=x:y,gamma=:b"
	for _, tc := range []struct {
		project, tpl, broker string
		ok                   bool
	}{
		{"alpha", "lead-hub", "lead-broker", true},
		{"ALPHA", "lead-hub", "lead-broker", true},
		{"beta", "lead2", "", true},
		{"gamma", "", "b", false},
		{"bad", "", "", false},
		{"other", "", "", false},
	} {
		tpl, broker, ok := leadTemplateFor(spec, tc.project)
		assert.Equal(t, tc.ok, ok, tc.project)
		if ok {
			assert.Equal(t, tc.tpl, tpl, tc.project)
			assert.Equal(t, tc.broker, broker, tc.project)
		}
	}
}

func TestIsLeadTemplate(t *testing.T) {
	spec := " alpha = lead-hub : b ,beta=lead2,bad,gamma=:b"
	for tpl, want := range map[string]bool{
		"lead-hub": true, "lead2": true, "": false, "b": false, "bad": false, "Lead2": false, "worker": false,
	} {
		assert.Equal(t, want, isLeadTemplate(spec, tpl), tpl)
	}
	assert.False(t, isLeadTemplate("", "lead"))
}

func TestResolveBotMode(t *testing.T) {
	t.Run("config wins, each key falls back on its own", func(t *testing.T) {
		t.Setenv(modeEnv, "lead")
		t.Setenv(leadTemplatesEnv, "alpha=env-lead:b")
		mode, lead, err := resolveBotMode(map[string]string{"mode": "main"})
		require.NoError(t, err)
		assert.Equal(t, modeMain, mode)
		assert.Equal(t, "alpha=env-lead:b", lead, "lead_templates falls back even when mode comes from config")

		mode, lead, err = resolveBotMode(map[string]string{"lead_templates": "alpha=cfg:b"})
		require.NoError(t, err)
		assert.Equal(t, modeLead, mode, "mode falls back even when lead_templates comes from config")
		assert.Equal(t, "alpha=cfg:b", lead)
	})
	t.Run("invalid env mode", func(t *testing.T) {
		for _, v := range []string{"Main", "laed", "full"} {
			t.Setenv(modeEnv, v)
			_, _, err := resolveBotMode(map[string]string{})
			require.Error(t, err, v)
			assert.Contains(t, err.Error(), modeEnv)
		}
	})
	t.Run("invalid config mode", func(t *testing.T) {
		t.Setenv(modeEnv, "")
		_, _, err := resolveBotMode(map[string]string{"mode": "boss"})
		assert.ErrorContains(t, err, "invalid mode")
	})
}

func TestLeadAgentName(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	a, b := leadAgentName(now), leadAgentName(now)
	assert.NotEqual(t, a, b, "names in the same second differ")
	assert.True(t, strings.HasPrefix(a, "lead-"))
	assert.Equal(t, a, api.Slugify(a), "the name is already a valid slug")
}

func TestLooksLikeUUID(t *testing.T) {
	assert.True(t, looksLikeUUID("0b1e2c3d-4f50-6172-8394-a5b6c7d8e9f0"))
	assert.False(t, looksLikeUUID("lead-hub"))
	assert.False(t, looksLikeUUID("0b1e2c3d-4f50-6172-8394-a5b6c7d8e9fz"))
	assert.False(t, looksLikeUUID("0b1e2c3d04f50-6172-8394-a5b6c7d8e9f0"))
}
