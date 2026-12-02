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
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/tunnelclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tunnelMemStateStore is an in-memory tunnelclient.StateStore.
type tunnelMemStateStore struct {
	records []tunnelclient.Record
	err     error
}

func (s *tunnelMemStateStore) Open() (tunnelclient.RecordWriter, error) {
	return nil, errors.New("not supported")
}

func (s *tunnelMemStateStore) List() ([]tunnelclient.Record, error) { return s.records, s.err }

func tunnelSampleRecords() []tunnelclient.Record {
	opened := time.Date(2026, 10, 11, 10, 0, 0, 0, time.UTC)
	deadline := opened.Add(time.Hour)
	mk := func(ep, subject, session, agent string) tunnelclient.Record {
		return tunnelclient.Record{
			Schema: tunnelclient.RecordSchema, PID: 1, StartedAt: opened, Endpoint: ep,
			Credential: tunnelclient.Identity{Kind: tunnelclient.CredentialOAuth, Subject: subject, Scope: tunnelclient.ScopeHub},
			SessionIDs: []string{session},
			Tunnels:    []tunnelclient.TunnelRecord{{Agent: agent, Project: "proj", Kind: "tcp", Port: 5173, OpenedAt: opened, AuthzDeadline: &deadline}},
		}
	}
	return []tunnelclient.Record{
		mk("https://hub.example.com/", "u1", "s1", "a1"),
		mk("https://HUB.example.com", "u1", "s2", "a2"),
		mk("https://other.example.com", "u1", "s3", "b1"),
	}
}

func TestTunnelStatusJSON(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, writeTunnelStatus(&out, &tunnelMemStateStore{records: tunnelSampleRecords()}, "", true))
	var st tunnelclient.Status
	require.NoError(t, json.Unmarshal(out.Bytes(), &st))
	require.Len(t, st.Entries, 2)
	assert.Equal(t, "https://hub.example.com", st.Entries[0].Endpoint)
	assert.Equal(t, []string{"s1", "s2"}, st.Entries[0].SessionIDs)
	assert.Len(t, st.Entries[0].Tunnels, 2)
	assert.Equal(t, tunnelclient.Identity{Kind: "oauth", Subject: "u1", Scope: "hub"}, st.Entries[0].Credential)
}

func TestTunnelStatusFiltersByHub(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, writeTunnelStatus(&out, &tunnelMemStateStore{records: tunnelSampleRecords()}, "https://other.example.com/", true))
	var st tunnelclient.Status
	require.NoError(t, json.Unmarshal(out.Bytes(), &st))
	require.Len(t, st.Entries, 1)
	assert.Equal(t, []string{"s3"}, st.Entries[0].SessionIDs)
}

func TestTunnelStatusEmptyAndText(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, writeTunnelStatus(&out, &tunnelMemStateStore{}, "", true))
	assert.JSONEq(t, `{"entries":[]}`, out.String())

	out.Reset()
	require.NoError(t, writeTunnelStatus(&out, &tunnelMemStateStore{}, "", false))
	assert.Equal(t, "No open tunnels.\n", out.String())

	out.Reset()
	require.NoError(t, writeTunnelStatus(&out, &tunnelMemStateStore{records: tunnelSampleRecords()}, "", false))
	assert.Contains(t, out.String(), "Hub:        https://hub.example.com")
	assert.Contains(t, out.String(), "AGENT")
	assert.Contains(t, out.String(), "a2")
}

// An idle --local-port listener is shown with its local port, in JSON as
// local_port and in text under LOCAL PORT, with no open tunnel.
func TestTunnelStatusListsListeners(t *testing.T) {
	opened := time.Date(2026, 10, 11, 10, 0, 0, 0, time.UTC)
	rec := tunnelclient.Record{
		Schema: tunnelclient.RecordSchema, PID: 1, StartedAt: opened, Endpoint: "https://hub.example.com",
		Credential: tunnelclient.Identity{Kind: tunnelclient.CredentialDev, Subject: "u1", Scope: tunnelclient.ScopeHub},
		SessionIDs: []string{"s1"},
		Tunnels:    []tunnelclient.TunnelRecord{},
		Listeners:  []tunnelclient.ListenerRecord{{Agent: "a1", Project: "proj", Kind: "tcp", LocalPort: 15173, OpenedAt: opened}},
	}
	store := &tunnelMemStateStore{records: []tunnelclient.Record{rec}}

	var out bytes.Buffer
	require.NoError(t, writeTunnelStatus(&out, store, "", true))
	var st tunnelclient.Status
	require.NoError(t, json.Unmarshal(out.Bytes(), &st))
	require.Len(t, st.Entries, 1)
	assert.Equal(t, rec.Listeners, st.Entries[0].Listeners)
	assert.Empty(t, st.Entries[0].Tunnels)
	assert.Contains(t, out.String(), `"local_port": 15173`)

	out.Reset()
	require.NoError(t, writeTunnelStatus(&out, store, "", false))
	text := out.String()
	assert.Contains(t, text, "Listeners:")
	assert.Contains(t, text, "LOCAL PORT")
	assert.Regexp(t, `a1\s+proj\s+tcp\s+15173\s`, text)
	assert.Contains(t, text, "No open tunnels.")
}

func TestTunnelStatusStoreErrorExits1(t *testing.T) {
	err := writeTunnelStatus(&bytes.Buffer{}, &tunnelMemStateStore{err: errors.New("refusing tunnel state: group- or world-accessible")}, "", true)
	assert.Equal(t, tunnelclient.ExitError, tunnelclient.CodeOf(err))
}

func TestTunnelStatusCLIExtraArgExits2(t *testing.T) {
	code, stderr := tunnelRunCLI(t, nil, "tunnel", "status", "extra")
	assert.Equal(t, tunnelclient.ExitUsage, code)
	tunnelAssertOneLine(t, stderr)
}

func TestTunnelStatusCLIJSONNoRecords(t *testing.T) {
	code, _ := tunnelRunCLI(t, nil, "tunnel", "status", "--json")
	assert.Equal(t, 0, code)
}

// Status output never shows the endpoint's userinfo, query or fragment,
// even for a record that carries them.
func TestTunnelStatusRedactsEndpoint(t *testing.T) {
	recs := tunnelSampleRecords()
	recs[0].Endpoint = "https://alice:s3cret@hub.example.com/?token=TOK123#frag"
	for _, asJSON := range []bool{true, false} {
		var out bytes.Buffer
		require.NoError(t, writeTunnelStatus(&out, &tunnelMemStateStore{records: recs}, "", asJSON))
		for _, secret := range []string{"alice", "s3cret", "TOK123", "frag"} {
			assert.NotContains(t, out.String(), secret)
		}
	}
}

// tunnelHub.Whoami carries the hub's reported credentialKind and
// credentialScope into tunnelclient.ResolveIdentity, so scion tunnel status
// (--json and text) prefers the hub's answer when present and falls back to
// local / unknown when absent.
func TestTunnelStatusPrefersHubCredentialAndFallsBack(t *testing.T) {
	opened := time.Date(2026, 10, 11, 10, 0, 0, 0, time.UTC)

	cases := []struct {
		name      string
		cred      tunnelclient.Credential
		mePayload string
		want      tunnelclient.Identity
	}{
		{
			name:      "pat_with_hub_kind_and_project_scope",
			cred:      tunnelclient.Credential{Token: "scion_pat_live_secret", Kind: tunnelclient.CredentialToken},
			mePayload: `{"id":"u1","email":"u1@example.com","credentialKind":"uat","credentialScope":"project:proj-1"}`,
			want:      tunnelclient.Identity{Kind: "uat", Subject: "u1", Scope: "project:proj-1"},
		},
		{
			name:      "pat_with_hub_kind_and_hub_scope",
			cred:      tunnelclient.Credential{Token: "scion_pat_hub_secret", Kind: tunnelclient.CredentialToken},
			mePayload: `{"id":"u1","email":"u1@example.com","credentialKind":"uat","credentialScope":"hub"}`,
			want:      tunnelclient.Identity{Kind: "uat", Subject: "u1", Scope: "hub"},
		},
		{
			name:      "pat_without_hub_fields_falls_back_to_local_and_unknown",
			cred:      tunnelclient.Credential{Token: "scion_pat_oldhub_secret", Kind: tunnelclient.CredentialToken},
			mePayload: `{"id":"u1","email":"u1@example.com"}`,
			want:      tunnelclient.Identity{Kind: tunnelclient.CredentialToken, Subject: "u1", Scope: tunnelclient.ScopeUnknown},
		},
		{
			name:      "oauth_without_hub_fields_falls_back_to_local_and_hub",
			cred:      tunnelclient.Credential{Token: "oauth-tok", Kind: tunnelclient.CredentialOAuth},
			mePayload: `{"id":"u1","email":"u1@example.com"}`,
			want:      tunnelclient.Identity{Kind: tunnelclient.CredentialOAuth, Subject: "u1", Scope: tunnelclient.ScopeHub},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "/api/v1/auth/me", r.URL.Path)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.mePayload))
			}))
			defer srv.Close()

			hub := &tunnelHub{endpoint: srv.URL}
			user, err := hub.Whoami(context.Background(), tc.cred)
			require.NoError(t, err)

			id := tunnelclient.ResolveIdentity(tc.cred, user, nil)
			assert.Equal(t, tc.want, id)

			rec := tunnelclient.Record{
				Schema:     tunnelclient.RecordSchema,
				PID:        1,
				StartedAt:  opened,
				Endpoint:   srv.URL,
				Credential: id,
				SessionIDs: []string{"s1"},
				Tunnels:    []tunnelclient.TunnelRecord{},
			}

			var jsonOut bytes.Buffer
			require.NoError(t, writeTunnelStatus(&jsonOut, &tunnelMemStateStore{records: []tunnelclient.Record{rec}}, "", true))
			assert.NotContains(t, jsonOut.String(), tc.cred.Token)

			var st tunnelclient.Status
			require.NoError(t, json.Unmarshal(jsonOut.Bytes(), &st))
			require.Len(t, st.Entries, 1)
			assert.Equal(t, tc.want, st.Entries[0].Credential)

			var textOut bytes.Buffer
			require.NoError(t, writeTunnelStatus(&textOut, &tunnelMemStateStore{records: []tunnelclient.Record{rec}}, "", false))
			assert.Contains(t, textOut.String(), "Credential: "+tc.want.Kind+" "+tc.want.Subject+" (scope "+tc.want.Scope+")")
			assert.NotContains(t, textOut.String(), tc.cred.Token)
		})
	}
}
