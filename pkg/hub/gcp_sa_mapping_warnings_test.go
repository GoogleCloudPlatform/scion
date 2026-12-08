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

//go:build !no_sqlite

package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Cross-area broker heartbeat SA-mapping tests (applyProfileSAMappings and
// /api/v1/runtime-brokers/{id}/heartbeat stay in pkg/hub). Pure pkg/hub/gcp
// mapping warning tests live in pkg/hub/gcp/gcp_sa_mapping_warnings_test.go.

// --- heartbeat refresh ---

func TestApplyProfileSAMappings(t *testing.T) {
	now := time.Unix(2_000_000, 0).UTC()
	recent := now.Add(-time.Minute)
	m := func(gsas ...string) []store.BrokerProfileSAMapping {
		out := []store.BrokerProfileSAMapping{}
		for _, g := range gsas {
			out = append(out, store.BrokerProfileSAMapping{GSA: g})
		}
		return out
	}
	apply := func(profiles []store.BrokerProfile, reported []brokerProfileSAMappings) bool {
		changed, requested := applyProfileSAMappings(profiles, reported, nil, now)
		assert.False(t, requested, "a broker without hashes is never asked for the report")
		return changed
	}
	t.Run("sets and marks reported, ignores unknown names", func(t *testing.T) {
		profiles := []store.BrokerProfile{{Name: "k8s", Type: "kubernetes"}, {Name: "local", Type: "docker"}}
		changed := apply(profiles, []brokerProfileSAMappings{
			{Name: "k8s", ServiceAccountMappings: m(mappedGSA)},
			{Name: "ghost", ServiceAccountMappings: m(unmappedGSA)},
		})
		assert.True(t, changed)
		assert.True(t, profiles[0].MappingsReported)
		assert.Equal(t, m(mappedGSA), profiles[0].ServiceAccountMappings)
		assert.False(t, profiles[0].MappingsComplete, "a report without the completeness flag (older broker) is incomplete")
		assert.Equal(t, &now, profiles[0].MappingsReportedAt)
		assert.False(t, profiles[1].MappingsReported, "a profile not named keeps its value")
	})
	t.Run("unchanged report recently confirmed is not a change", func(t *testing.T) {
		profiles := []store.BrokerProfile{{Name: "k8s", MappingsReported: true, ServiceAccountMappings: m(mappedGSA), MappingsReportedAt: &recent}}
		assert.False(t, apply(profiles, []brokerProfileSAMappings{{Name: "k8s", ServiceAccountMappings: m(mappedGSA)}}))
		assert.Equal(t, &recent, profiles[0].MappingsReportedAt)
	})
	t.Run("unchanged report confirmed long ago refreshes reported-at", func(t *testing.T) {
		old := now.Add(-profileSAReportConfirmInterval)
		profiles := []store.BrokerProfile{{Name: "k8s", MappingsReported: true, ServiceAccountMappings: m(mappedGSA), MappingsReportedAt: &old}}
		assert.True(t, apply(profiles, []brokerProfileSAMappings{{Name: "k8s", ServiceAccountMappings: m(mappedGSA)}}))
		assert.Equal(t, &now, profiles[0].MappingsReportedAt)
	})
	t.Run("reported empty after mappings is a change", func(t *testing.T) {
		profiles := []store.BrokerProfile{{Name: "k8s", MappingsReported: true, ServiceAccountMappings: m(mappedGSA), MappingsReportedAt: &recent}}
		assert.True(t, apply(profiles, []brokerProfileSAMappings{{Name: "k8s", ServiceAccountMappings: m()}}))
		assert.Empty(t, profiles[0].ServiceAccountMappings)
		assert.True(t, profiles[0].MappingsReported)
	})
	t.Run("first empty report marks reported", func(t *testing.T) {
		profiles := []store.BrokerProfile{{Name: "k8s"}}
		assert.True(t, apply(profiles, []brokerProfileSAMappings{{Name: "k8s", ServiceAccountMappings: nil}}))
		assert.True(t, profiles[0].MappingsReported)
	})
	t.Run("reported empty again (stored nil) is not a change", func(t *testing.T) {
		profiles := []store.BrokerProfile{{Name: "k8s", MappingsReported: true, MappingsReportedAt: &recent}}
		assert.False(t, apply(profiles, []brokerProfileSAMappings{{Name: "k8s", ServiceAccountMappings: m()}}))
		assert.True(t, profiles[0].MappingsReported)
	})
	t.Run("a stored profile the report omits is cleared", func(t *testing.T) {
		profiles := []store.BrokerProfile{
			{Name: "k8s", MappingsReported: true, ServiceAccountMappings: m(mappedGSA), MappingsReportedAt: &recent},
			{Name: "was-k8s", Type: "docker", MappingsReported: true, MappingsComplete: true, ServiceAccountMappings: m(mappedGSA), MappingsHash: "h", MappingsReportedAt: &recent},
		}
		assert.True(t, apply(profiles, []brokerProfileSAMappings{{Name: "k8s", ServiceAccountMappings: m(mappedGSA)}}))
		assert.True(t, profiles[0].MappingsReported, "the reported profile keeps its report")
		assert.Equal(t, store.BrokerProfile{Name: "was-k8s", Type: "docker"}, profiles[1], "the omitted profile's report is cleared")
	})
	t.Run("flat row (no stored profiles) gets nothing", func(t *testing.T) {
		var profiles []store.BrokerProfile
		changed, requested := applyProfileSAMappings(profiles, []brokerProfileSAMappings{{Name: "k8s", ServiceAccountMappings: m(mappedGSA)}}, []brokerProfileSAMappingsHash{{Name: "k8s", Hash: "h"}}, now)
		assert.False(t, changed)
		assert.False(t, requested)
		assert.Empty(t, profiles)
	})
	t.Run("no field (older broker) changes nothing, nothing is cleared", func(t *testing.T) {
		profiles := []store.BrokerProfile{
			{Name: "k8s", MappingsReported: true, ServiceAccountMappings: m(mappedGSA)},
			{Name: "other", MappingsReported: true, ServiceAccountMappings: m(unmappedGSA)},
		}
		changed, requested := applyProfileSAMappings(profiles, nil, nil, now)
		assert.False(t, changed)
		assert.False(t, requested)
		assert.Equal(t, m(mappedGSA), profiles[0].ServiceAccountMappings)
		assert.True(t, profiles[1].MappingsReported)
		assert.Nil(t, profiles[0].MappingsReportedAt, "an older broker never sets reported-at")
	})
}

// Phase 4: the full report (KSA, namespace, source, completeness,
// ambiguous GSAs) and hashes.
func TestApplyProfileSAMappings_HashesAndCompleteness(t *testing.T) {
	now := time.Unix(2_000_000, 0).UTC()
	recent := now.Add(-time.Minute)
	full := brokerProfileSAMappings{
		Name: "k8s",
		ServiceAccountMappings: []store.BrokerProfileSAMapping{
			{GSA: mappedGSA, KSA: "agent-ksa", Namespace: "agents", Source: api.BrokerKSASourceMapped},
			{GSA: "d@example.com", KSA: "d-ksa", Namespace: "agents", Source: api.BrokerKSASourceDiscovered},
		},
		Complete:      true,
		AmbiguousGSAs: []string{"amb@example.com"},
	}
	hashes := []brokerProfileSAMappingsHash{{Name: "k8s", Hash: "h1"}}

	t.Run("full report with hash is stored whole", func(t *testing.T) {
		profiles := []store.BrokerProfile{{Name: "k8s", Type: "kubernetes"}}
		changed, requested := applyProfileSAMappings(profiles, []brokerProfileSAMappings{full}, hashes, now)
		assert.True(t, changed)
		assert.False(t, requested)
		p := profiles[0]
		assert.Equal(t, full.ServiceAccountMappings, p.ServiceAccountMappings)
		assert.True(t, p.MappingsReported)
		assert.True(t, p.MappingsComplete)
		assert.Empty(t, p.MappingsIncompleteReason)
		assert.Equal(t, []string{"amb@example.com"}, p.AmbiguousGSAs)
		assert.Equal(t, "h1", p.MappingsHash)
		assert.Equal(t, &now, p.MappingsReportedAt)
	})
	t.Run("incomplete report keeps its reason", func(t *testing.T) {
		profiles := []store.BrokerProfile{{Name: "k8s", Type: "kubernetes"}}
		inc := full
		inc.Complete, inc.IncompleteReason, inc.AmbiguousGSAs = false, api.BrokerKSADiscoveryListFailed, nil
		applyProfileSAMappings(profiles, []brokerProfileSAMappings{inc}, hashes, now)
		assert.False(t, profiles[0].MappingsComplete)
		assert.Equal(t, api.BrokerKSADiscoveryListFailed, profiles[0].MappingsIncompleteReason)
	})
	stored := func(at time.Time) []store.BrokerProfile {
		return []store.BrokerProfile{{
			Name: "k8s", Type: "kubernetes", MappingsReported: true, MappingsComplete: true,
			ServiceAccountMappings: full.ServiceAccountMappings, AmbiguousGSAs: full.AmbiguousGSAs,
			MappingsHash: "h1", MappingsReportedAt: &at,
		}}
	}
	t.Run("unchanged hash, no list: confirmed, throttled", func(t *testing.T) {
		profiles := stored(recent)
		changed, requested := applyProfileSAMappings(profiles, nil, hashes, now)
		assert.False(t, changed, "a recent confirmation is not rewritten")
		assert.False(t, requested)
		assert.Equal(t, &recent, profiles[0].MappingsReportedAt)

		old := now.Add(-profileSAReportConfirmInterval)
		profiles = stored(old)
		changed, requested = applyProfileSAMappings(profiles, nil, hashes, now)
		assert.True(t, changed)
		assert.False(t, requested)
		assert.Equal(t, &now, profiles[0].MappingsReportedAt, "reported-at moves forward")
		assert.Equal(t, full.ServiceAccountMappings, profiles[0].ServiceAccountMappings, "the stored list is kept")
	})
	t.Run("changed hash without list: kept as is, full report requested", func(t *testing.T) {
		profiles := stored(recent)
		changed, requested := applyProfileSAMappings(profiles, nil, []brokerProfileSAMappingsHash{{Name: "k8s", Hash: "h2"}}, now)
		assert.False(t, changed)
		assert.True(t, requested)
		assert.Equal(t, "h1", profiles[0].MappingsHash)
		assert.Equal(t, &recent, profiles[0].MappingsReportedAt, "not confirmed, so it ages")
	})
	t.Run("hash for a report stored without one (older broker or join) is requested", func(t *testing.T) {
		profiles := []store.BrokerProfile{{Name: "k8s", MappingsReported: true, ServiceAccountMappings: []store.BrokerProfileSAMapping{{GSA: mappedGSA}}}}
		_, requested := applyProfileSAMappings(profiles, nil, hashes, now)
		assert.True(t, requested)
		_, requested = applyProfileSAMappings([]store.BrokerProfile{{Name: "k8s"}}, nil, hashes, now)
		assert.True(t, requested, "nothing stored yet")
	})
	t.Run("hashes name every Kubernetes profile: an omitted one is cleared", func(t *testing.T) {
		profiles := append(stored(recent), store.BrokerProfile{Name: "was-k8s", MappingsReported: true, MappingsHash: "x", MappingsReportedAt: &recent})
		changed, requested := applyProfileSAMappings(profiles, nil, hashes, now)
		assert.True(t, changed)
		assert.False(t, requested)
		assert.Equal(t, store.BrokerProfile{Name: "was-k8s"}, profiles[1])
	})
	t.Run("hash for an unknown profile is ignored", func(t *testing.T) {
		profiles := stored(recent)
		_, requested := applyProfileSAMappings(profiles, nil, append(hashes, brokerProfileSAMappingsHash{Name: "ghost", Hash: "g"}), now)
		assert.False(t, requested)
	})
}

func postHeartbeat(t *testing.T, srv *Server, brokerID string, hb brokerHeartbeatRequest) {
	t.Helper()
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/runtime-brokers/"+brokerID+"/heartbeat", hb)
	require.Equal(t, http.StatusOK, rec.Code, "heartbeat: %s", rec.Body.String())
}

func postHeartbeatResponse(t *testing.T, srv *Server, brokerID string, hb brokerHeartbeatRequest) brokerHeartbeatResponse {
	t.Helper()
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/runtime-brokers/"+brokerID+"/heartbeat", hb)
	require.Equal(t, http.StatusOK, rec.Code, "heartbeat: %s", rec.Body.String())
	var resp brokerHeartbeatResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp), "heartbeat response body: %q", rec.Body.String())
	return resp
}

// End to end through the heartbeat handler: the report is persisted, a
// heartbeat without the field leaves it unchanged, and it drives warnings.
func TestBrokerHeartbeat_ProfileSAMappingsPersisted(t *testing.T) {
	srv, s, projectID := newMappingProject(t)
	b := addProviderBroker(t, s, projectID, "b", k8sProfile("k8s", false))
	sa := mappingTestSA(t, s, projectID, unmappedGSA)
	svc := srv.gcpSvc()
	assert.Empty(t, svc.ProjectSAMappingWarnings(context.Background(), projectID, sa), "unknown before any report")

	postHeartbeat(t, srv, b.ID, brokerHeartbeatRequest{
		Status: "online",
		ProfileSAMappings: []brokerProfileSAMappings{
			{Name: "k8s", ServiceAccountMappings: []store.BrokerProfileSAMapping{{GSA: mappedGSA}},
				Complete: true, ReportVersion: api.BrokerSAReportVersion},
		},
	})
	stored, err := s.GetRuntimeBroker(context.Background(), b.ID)
	require.NoError(t, err)
	require.Len(t, stored.Profiles, 1)
	assert.True(t, stored.Profiles[0].MappingsReported)
	assert.Equal(t, []store.BrokerProfileSAMapping{{GSA: mappedGSA}}, stored.Profiles[0].ServiceAccountMappings)
	assert.Len(t, svc.ProjectSAMappingWarnings(context.Background(), projectID, sa), 1, "the report drives the warning")

	// An older broker (or an unchanged report) sends no field.
	postHeartbeat(t, srv, b.ID, brokerHeartbeatRequest{Status: "online"})
	stored, err = s.GetRuntimeBroker(context.Background(), b.ID)
	require.NoError(t, err)
	assert.True(t, stored.Profiles[0].MappingsReported)
	assert.Equal(t, []store.BrokerProfileSAMapping{{GSA: mappedGSA}}, stored.Profiles[0].ServiceAccountMappings)
}

// End to end, phase 4: the full report is stored to the consumer contract
// (gsa, ksa, namespace, source, reported-at, completeness), an unchanged
// hash needs no list, a changed hash asks for the full report in the
// heartbeat response, and an older broker leaves everything untouched.
func TestBrokerHeartbeat_ProfileSAReportHashes(t *testing.T) {
	srv, s, projectID := newMappingProject(t)
	b := addProviderBroker(t, s, projectID, "b", k8sProfile("k8s", false))
	load := func() store.BrokerProfile {
		t.Helper()
		stored, err := s.GetRuntimeBroker(context.Background(), b.ID)
		require.NoError(t, err)
		require.Len(t, stored.Profiles, 1)
		return stored.Profiles[0]
	}
	entries := []store.BrokerProfileSAMapping{
		{GSA: "d@example.com", KSA: "d-ksa", Namespace: "agents", Source: api.BrokerKSASourceDiscovered},
		{GSA: mappedGSA, KSA: "agent-ksa", Namespace: "agents", Source: api.BrokerKSASourceMapped},
	}

	// Older broker: no report, no hashes. The response still says this Hub
	// reads hashes, and asks for nothing.
	resp := postHeartbeatResponse(t, srv, b.ID, brokerHeartbeatRequest{Status: "online"})
	assert.Equal(t, brokerHeartbeatResponse{ProfileSAMappingsHashes: true}, resp)
	assert.Equal(t, k8sProfile("k8s", false), load(), "older broker: profile untouched, report unknown")

	// Hash only, nothing stored yet: the Hub asks for the full report.
	resp = postHeartbeatResponse(t, srv, b.ID, brokerHeartbeatRequest{
		Status:                  "online",
		ProfileSAMappingsHashes: []brokerProfileSAMappingsHash{{Name: "k8s", Hash: "h1"}},
	})
	assert.True(t, resp.ProfileSAMappingsRequested)
	assert.False(t, load().MappingsReported)

	// The full report is stored whole.
	before := time.Now().Add(-time.Second)
	resp = postHeartbeatResponse(t, srv, b.ID, brokerHeartbeatRequest{
		Status:                  "online",
		ProfileSAMappings:       []brokerProfileSAMappings{{Name: "k8s", ServiceAccountMappings: entries, Complete: true, AmbiguousGSAs: []string{"amb@example.com"}}},
		ProfileSAMappingsHashes: []brokerProfileSAMappingsHash{{Name: "k8s", Hash: "h1"}},
	})
	assert.False(t, resp.ProfileSAMappingsRequested)
	p := load()
	assert.Equal(t, entries, p.ServiceAccountMappings)
	assert.True(t, p.MappingsReported)
	assert.True(t, p.MappingsComplete)
	assert.Equal(t, []string{"amb@example.com"}, p.AmbiguousGSAs)
	assert.Equal(t, "h1", p.MappingsHash)
	require.NotNil(t, p.MappingsReportedAt)
	assert.True(t, p.MappingsReportedAt.After(before))
	reportedAt := *p.MappingsReportedAt

	// Unchanged hash, no list: nothing requested, the report is kept.
	resp = postHeartbeatResponse(t, srv, b.ID, brokerHeartbeatRequest{
		Status:                  "online",
		ProfileSAMappingsHashes: []brokerProfileSAMappingsHash{{Name: "k8s", Hash: "h1"}},
	})
	assert.False(t, resp.ProfileSAMappingsRequested)
	p = load()
	assert.Equal(t, entries, p.ServiceAccountMappings)
	assert.True(t, p.MappingsReportedAt.Equal(reportedAt), "confirmation within the interval is not written")

	// Changed hash without the list: requested, stored report kept to age.
	resp = postHeartbeatResponse(t, srv, b.ID, brokerHeartbeatRequest{
		Status:                  "online",
		ProfileSAMappingsHashes: []brokerProfileSAMappingsHash{{Name: "k8s", Hash: "h2"}},
	})
	assert.True(t, resp.ProfileSAMappingsRequested)
	p = load()
	assert.Equal(t, "h1", p.MappingsHash)
	assert.Equal(t, entries, p.ServiceAccountMappings)

	// The listing API exposes the stored report.
	rec := doRequest(t, srv, http.MethodGet, "/api/v1/runtime-brokers/"+b.ID, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"mappingsReportedAt"`)
	assert.Contains(t, rec.Body.String(), `"ksa":"agent-ksa"`)
	assert.Contains(t, rec.Body.String(), `"namespace":"agents"`)
}

// A flat row stores no profiles, so profile-scoped heartbeat data is dropped.
func TestBrokerHeartbeat_ProfileSAMappingsDroppedForFlatRow(t *testing.T) {
	srv, s, projectID := newMappingProject(t)
	b := addProviderBroker(t, s, projectID, "flat")
	postHeartbeat(t, srv, b.ID, brokerHeartbeatRequest{
		Status: "online",
		ProfileSAMappings: []brokerProfileSAMappings{
			{Name: "k8s", ServiceAccountMappings: []store.BrokerProfileSAMapping{{GSA: mappedGSA}}},
		},
	})
	stored, err := s.GetRuntimeBroker(context.Background(), b.ID)
	require.NoError(t, err)
	assert.Empty(t, stored.Profiles)
}
