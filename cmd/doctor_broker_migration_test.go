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
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/brokerconvert"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEvaluateDoctorBrokerMigrationReadiness_CleanMigratedHostAndHub(t *testing.T) {
	hostIn := brokerMigrationHostInput{
		instances: []config.V1RuntimeBrokerInstanceConfig{
			{Key: "docker-main", Name: "docker-main", RuntimeTarget: &config.V1RuntimeTargetConfig{Type: "docker"}},
		},
		settings: &config.VersionedSettings{},
		journal:  &brokerconvert.Journal{RunID: "run-done", State: brokerconvert.JournalApplied},
	}
	hubIn := brokerMigrationHubInput{
		connected: true,
		brokers: []hubclient.RuntimeBroker{
			{
				ID:            "rb-flat-1",
				Name:          "flat-1",
				Status:        store.BrokerStatusOnline,
				RuntimeTarget: &api.RuntimeTargetDescriptor{ID: "rt-1", Type: "docker"},
			},
		},
		agents: []hubclient.Agent{
			{
				ID:                  "a-1",
				Slug:                "worker-1",
				Phase:               "running",
				RuntimeBrokerID:     "rb-flat-1",
				PinnedRuntimeTarget: &api.PinnedRuntimeTarget{ID: "rt-1", Type: "docker", RuntimeBrokerID: "rb-flat-1"},
			},
		},
		projects: []hubclient.Project{
			{ID: "p-1", Slug: "proj-1", Annotations: map[string]string{}},
		},
	}

	res := evaluateDoctorBrokerMigrationReadiness(hostIn, hubIn)
	assert.Equal(t, doctorBrokerMigrationCheckName, res.Name)
	assert.Equal(t, "pass", res.Status)
	assert.Contains(t, res.Message, "0 legacy brokers")
	assert.Empty(t, res.Remediation)
}

func TestEvaluateDoctorBrokerMigrationReadiness_HostIssuesAndK8sNote(t *testing.T) {
	hostIn := brokerMigrationHostInput{
		settings: &config.VersionedSettings{
			ActiveProfile: "docker",
			Runtimes: map[string]config.V1RuntimeConfig{
				"k8s-prod": {Type: "kubernetes"},
			},
			Profiles: map[string]config.V1ProfileConfig{
				"custom-k8s": {Runtime: "k8s-prod"},
			},
		},
		configuredRuntimes:  map[string]bool{"k8s-prod": true},
		configuredKnown:     true,
		journal:             &brokerconvert.Journal{RunID: "run-wip", State: brokerconvert.JournalApplying},
		unlabeledContainers: []string{"proj-1/legacy-agent [abcdef123456]"},
		dockerProbed:        true,
	}

	res := evaluateDoctorBrokerMigrationReadiness(hostIn, brokerMigrationHubInput{})
	assert.Equal(t, doctorBrokerMigrationCheckName, res.Name)
	assert.Equal(t, "warn", res.Status)
	assert.Contains(t, res.Message, "unconverted hosted-profile config")
	assert.Contains(t, res.Message, `active_profile="docker"`)
	assert.Contains(t, res.Message, "1 non-default profile(s)")
	assert.Contains(t, res.Message, "1 runtime entry(ies)")
	assert.Contains(t, res.Message, "in-progress broker conversion journal detected (state=applying, run=run-wip)")
	assert.Contains(t, res.Message, "1 legacy/unlabeled Docker container(s)")
	assert.Contains(t, res.Message, "ownership_unresolved")
	assert.Contains(t, res.Message, "proj-1/legacy-agent [abcdef123456]")
	assert.Contains(t, res.Message, "ptone/scion#5778")
	assert.Contains(t, res.Remediation, "scion runtime-broker convert --plan")
	assert.Contains(t, res.Remediation, "scion agent reincarnate --broker")
}

func TestEvaluateDoctorBrokerMigrationReadiness_HubFleetIssues(t *testing.T) {
	hostIn := brokerMigrationHostInput{
		instances: []config.V1RuntimeBrokerInstanceConfig{
			{Key: "docker-main", Name: "docker-main", RuntimeTarget: &config.V1RuntimeTargetConfig{Type: "docker"}},
		},
	}
	hubIn := brokerMigrationHubInput{
		connected: true,
		brokers: []hubclient.RuntimeBroker{
			{ID: "rb-legacy-on", Name: "legacy-on", Status: store.BrokerStatusOnline},
			{ID: "rb-legacy-off", Name: "legacy-off", Status: store.BrokerStatusOffline},
			{
				ID:            "rb-flat",
				Name:          "flat-1",
				Status:        store.BrokerStatusOnline,
				RuntimeTarget: &api.RuntimeTargetDescriptor{ID: "rt-1", Type: "docker"},
			},
		},
		agents: []hubclient.Agent{
			// Unpinned active on legacy -> counted
			{ID: "a-1", Slug: "active-legacy", Phase: "running", RuntimeBrokerID: "rb-legacy-on"},
			// Unpinned stopped on legacy -> not active, not counted
			{ID: "a-2", Slug: "stopped-legacy", Phase: "stopped", RuntimeBrokerID: "rb-legacy-on"},
			// Pinned active on flat -> not counted
			{
				ID:                  "a-3",
				Slug:                "pinned-flat",
				Phase:               "running",
				RuntimeBrokerID:     "rb-flat",
				PinnedRuntimeTarget: &api.PinnedRuntimeTarget{ID: "rt-1", Type: "docker", RuntimeBrokerID: "rb-flat-1"},
			},
		},
		projects: []hubclient.Project{
			{
				ID:   "p-1",
				Slug: "proj-legacy",
				Annotations: map[string]string{
					store.AnnotationProjectActiveProfile:                   "docker",
					store.AnnotationProjectDefaultGCPIdentitySAIDByProfile: `{"docker":"sa-1"}`,
				},
			},
		},
		hubLegacySections: []string{"runtimes", "profiles"},
	}

	res := evaluateDoctorBrokerMigrationReadiness(hostIn, hubIn)
	assert.Equal(t, "warn", res.Status)
	assert.Contains(t, res.Message, "2 legacy Runtime Broker(s) remaining (1 online, 1 offline)")
	assert.Contains(t, res.Message, "1 unpinned active agent(s) still assigned to legacy Runtime Broker(s)")
	assert.Contains(t, res.Message, "residual legacy project annotations (1 with "+store.AnnotationProjectActiveProfile+", 1 with "+store.AnnotationProjectDefaultGCPIdentitySAIDByProfile+")")
	assert.Contains(t, res.Message, "legacy hub_settings section(s) present (profiles, runtimes)")
	assert.Contains(t, res.Remediation, "scion runtime-broker convert --plan")
	assert.Contains(t, res.Remediation, "scion agent reincarnate --broker")
}

func TestIsNonEmptyJSONObject(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want bool
	}{
		{"empty", "", false},
		{"null", "null", false},
		{"empty object", "{}", false},
		{"whitespace empty object", " { } ", false},
		{"empty array", "[]", false},
		{"non-empty array", `[1,2]`, false},
		{"string", `"foo"`, false},
		{"number", `42`, false},
		{"non-empty object", `{"a":1}`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isNonEmptyJSONObject(json.RawMessage(tc.raw)))
		})
	}
}

func TestFetchDoctorHubInventory_ContinuesAfterBrokerOrAgentError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/runtime-brokers":
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"error":{"code":"forbidden","message":"denied"}}`)
		case "/api/v1/agents":
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"error":{"code":"forbidden","message":"denied"}}`)
		case "/api/v1/projects":
			_, _ = fmt.Fprintf(w, `{"projects":[{"id":"p-1","slug":"legacy-proj","annotations":{%q:"docker"}}]}`, store.AnnotationProjectActiveProfile)
		case "/api/v1/admin/server-config":
			_, _ = io.WriteString(w, `{}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	client := newDoctorTestClient(t, srv.URL)
	inv := fetchDoctorHubInventory(client)
	require.NotNil(t, inv)
	require.Error(t, inv.brokersErr)
	require.Error(t, inv.agentsErr)
	require.NoError(t, inv.projectsErr)
	require.Len(t, inv.projects, 1)

	// broker-references still returns skip on forbidden brokers.
	refs := checkDoctorBrokerReferencesWithInventory(srv.URL, true, client, inv)
	assert.Equal(t, "skip", refs.Status)

	// broker-migration-readiness still detects the residual project annotation
	// rather than silently assuming 0 projects.
	hubIn := collectDoctorBrokerMigrationHubInput(srv.URL, client, inv)
	res := evaluateDoctorBrokerMigrationReadiness(brokerMigrationHostInput{
		instances: []config.V1RuntimeBrokerInstanceConfig{
			{Key: "docker-main", Name: "docker-main", RuntimeTarget: &config.V1RuntimeTargetConfig{Type: "docker"}},
		},
	}, hubIn)
	assert.Equal(t, "warn", res.Status)
	assert.Contains(t, res.Message, "residual legacy project annotations (1 with "+store.AnnotationProjectActiveProfile)
}

func TestEvaluateDoctorBrokerMigrationReadiness_HubForbiddenDoesNotClaimZeroFleet(t *testing.T) {
	res := evaluateDoctorBrokerMigrationReadiness(
		brokerMigrationHostInput{
			instances: []config.V1RuntimeBrokerInstanceConfig{
				{Key: "docker-main", Name: "docker-main", RuntimeTarget: &config.V1RuntimeTargetConfig{Type: "docker"}},
			},
		},
		brokerMigrationHubInput{
			connected:  true,
			brokersErr: &apiclient.APIError{StatusCode: http.StatusForbidden, Message: "forbidden"},
		},
	)
	assert.Equal(t, "pass", res.Status)
	assert.Contains(t, res.Message, "Hub fleet check incomplete: insufficient permissions")
	assert.NotContains(t, res.Message, "0 legacy brokers")
}

func TestDoctorBrokerMigrationReadiness_HubServerConfigOutcomes(t *testing.T) {
	migratedHost := brokerMigrationHostInput{
		instances: []config.V1RuntimeBrokerInstanceConfig{
			{Key: "docker-main", Name: "docker-main", RuntimeTarget: &config.V1RuntimeTargetConfig{Type: "docker"}},
		},
	}

	newHub := func(t *testing.T, status int, body string) *httptest.Server {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/runtime-brokers":
				_, _ = io.WriteString(w, `{"brokers":[{"id":"rb-1","name":"flat-1","status":"online","runtimeTarget":{"id":"rt-1","type":"docker"}}]}`)
			case "/api/v1/agents":
				_, _ = io.WriteString(w, `{"agents":[]}`)
			case "/api/v1/projects":
				_, _ = io.WriteString(w, `{"projects":[]}`)
			case "/api/v1/admin/server-config":
				w.WriteHeader(status)
				_, _ = io.WriteString(w, body)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)
		return srv
	}

	t.Run("403 forbidden marks fleet check incomplete", func(t *testing.T) {
		srv := newHub(t, http.StatusForbidden, `{"error":{"code":"forbidden","message":"admin required"}}`)
		client := newDoctorTestClient(t, srv.URL)
		inv := fetchDoctorHubInventory(client)
		hubIn := collectDoctorBrokerMigrationHubInput(srv.URL, client, inv)
		res := evaluateDoctorBrokerMigrationReadiness(migratedHost, hubIn)
		assert.Equal(t, "pass", res.Status)
		assert.Contains(t, res.Message, "Hub fleet check incomplete: insufficient permissions")
		assert.NotContains(t, res.Message, "no residual legacy config")
	})

	t.Run("500 internal error warns", func(t *testing.T) {
		srv := newHub(t, http.StatusInternalServerError, `{"error":{"code":"internal_error","message":"db unavailable"}}`)
		client := newDoctorTestClient(t, srv.URL)
		inv := fetchDoctorHubInventory(client)
		hubIn := collectDoctorBrokerMigrationHubInput(srv.URL, client, inv)
		res := evaluateDoctorBrokerMigrationReadiness(migratedHost, hubIn)
		assert.Equal(t, "warn", res.Status)
		assert.Contains(t, res.Message, "hub: could not read hub_settings")
	})

	t.Run("legacy runtimes section warns", func(t *testing.T) {
		srv := newHub(t, http.StatusOK, `{"runtimes":{"docker":{"type":"docker"}}}`)
		client := newDoctorTestClient(t, srv.URL)
		inv := fetchDoctorHubInventory(client)
		hubIn := collectDoctorBrokerMigrationHubInput(srv.URL, client, inv)
		res := evaluateDoctorBrokerMigrationReadiness(migratedHost, hubIn)
		assert.Equal(t, "warn", res.Status)
		assert.Contains(t, res.Message, "legacy hub_settings section(s) present (runtimes)")
	})
}
