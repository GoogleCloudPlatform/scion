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

package gcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtest"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Early warning for unmapped GCP service accounts (ptone/scion#3329 phase 2).

func newMappingTestProject(t *testing.T, opts ...hubtest.Option) (*fakeDeps, *Service, store.Store, *principal.AuthenticatedUser, string) {
	t.Helper()
	deps := newTestDeps(t, opts...)
	s := deps.Store()
	svc := New(deps)
	adminUser, adminIdent := seedGCPAdminUser(t, s)
	proj := seedGCPProject(t, s, hubtestutil.TID("map-proj-"+t.Name()), "Mapping Project", "map-proj-"+hubtestutil.TIDSlugSafe(t.Name()), adminUser.ID)
	return deps, &svc, s, adminIdent, proj.ID
}

func TestProjectSAMappingWarnings_Matrix(t *testing.T) {
	cases := []struct {
		name     string
		profiles [][]store.BrokerProfile // one entry per provider broker
		email    string
		want     []string // substrings; nil means no warning
	}{
		{
			name:     "no providers",
			email:    unmappedGSA,
			profiles: nil,
		},
		{
			name:     "docker-only broker",
			email:    unmappedGSA,
			profiles: [][]store.BrokerProfile{{{Name: "local", Type: "docker"}}},
		},
		{
			name:     "broker with no profiles (flat row)",
			email:    unmappedGSA,
			profiles: [][]store.BrokerProfile{{}},
		},
		{
			name:     "kubernetes profile maps it",
			email:    mappedGSA,
			profiles: [][]store.BrokerProfile{{authoritativeProfile("k8s", mappedGSA)}},
		},
		{
			name:     "kubernetes profile maps it, case-insensitive",
			email:    "Mapped@p.iam.gserviceaccount.com",
			profiles: [][]store.BrokerProfile{{authoritativeProfile("k8s", mappedGSA)}},
		},
		{
			name:     "kubernetes profile does not map it",
			email:    unmappedGSA,
			profiles: [][]store.BrokerProfile{{authoritativeProfile("k8s", mappedGSA)}},
			want:     []string{unmappedGSA, "b0/k8s", "kubernetes_service_account_mappings"},
		},
		{
			name:     "reported with nothing mapped",
			email:    unmappedGSA,
			profiles: [][]store.BrokerProfile{{authoritativeProfile("k8s")}},
			want:     []string{unmappedGSA},
		},
		{
			name:     "unreported (older broker) is unknown",
			email:    unmappedGSA,
			profiles: [][]store.BrokerProfile{{k8sProfile("k8s", false)}},
		},
		{
			name:  "mapped on another provider broker",
			email: mappedGSA,
			profiles: [][]store.BrokerProfile{
				{authoritativeProfile("k8s")},
				{authoritativeProfile("gke", mappedGSA)},
			},
		},
		{
			name:  "unmapped with one unreported profile notes it",
			email: unmappedGSA,
			profiles: [][]store.BrokerProfile{
				{authoritativeProfile("k8s", mappedGSA)},
				{k8sProfile("old", false)},
			},
			want: []string{unmappedGSA, "1 other Kubernetes profile(s) could not be checked"},
		},
		{
			// The shared decision cannot tell that a custom runtime key is
			// Kubernetes, so it is unknown and does not warn.
			name:  "custom-named runtime with a current report is unknown",
			email: unmappedGSA,
			profiles: [][]store.BrokerProfile{{func() store.BrokerProfile {
				p := authoritativeProfile("gke", mappedGSA)
				p.Type = "gke-prod"
				return p
			}()}},
		},
		{
			name:  "reported but incomplete is unknown",
			email: unmappedGSA,
			profiles: [][]store.BrokerProfile{{func() store.BrokerProfile {
				p := authoritativeProfile("k8s", mappedGSA)
				p.MappingsComplete, p.MappingsIncompleteReason = false, api.BrokerKSADiscoveryListFailed
				return p
			}()}},
		},
		{
			name:     "reported without completeness (older broker) is unknown",
			email:    unmappedGSA,
			profiles: [][]store.BrokerProfile{{k8sProfile("k8s", true, mappedGSA)}},
		},
		{
			name:  "stale report is unknown",
			email: unmappedGSA,
			profiles: [][]store.BrokerProfile{{func() store.BrokerProfile {
				p := authoritativeProfile("k8s", mappedGSA)
				at := time.Now().Add(-ProfileSAReportFreshFor - time.Minute)
				p.MappingsReportedAt = &at
				return p
			}()}},
		},
		{
			name:  "ambiguous account is unknown",
			email: unmappedGSA,
			profiles: [][]store.BrokerProfile{{func() store.BrokerProfile {
				p := authoritativeProfile("k8s", mappedGSA)
				p.AmbiguousGSAs = []string{unmappedGSA}
				return p
			}()}},
		},
		{
			name:  "not mapped on a current report, unknown on another: warns and notes it",
			email: unmappedGSA,
			profiles: [][]store.BrokerProfile{
				{authoritativeProfile("k8s", mappedGSA)},
				{k8sProfile("old", true, mappedGSA)},
			},
			want: []string{unmappedGSA, "profiles checked: b0/k8s;", "1 other Kubernetes profile(s) could not be checked"},
		},
		{
			name:  "docker profile with an old report needs no mapping",
			email: unmappedGSA,
			profiles: [][]store.BrokerProfile{{func() store.BrokerProfile {
				p := authoritativeProfile("local", mappedGSA)
				p.Type = "docker"
				return p
			}()}},
		},
		{
			name:     "upper-case reported GSA still matches",
			email:    mappedGSA,
			profiles: [][]store.BrokerProfile{{authoritativeProfile("k8s", "Mapped@p.iam.gserviceaccount.com")}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, svc, s, _, projectID := newMappingTestProject(t)
			for i, profiles := range tc.profiles {
				addProviderBroker(t, s, projectID, fmt.Sprintf("b%d", i), profiles...)
			}
			sa := mappingTestSA(t, s, projectID, tc.email)
			got := svc.ProjectSAMappingWarnings(context.Background(), projectID, sa)
			if tc.want == nil {
				assert.Empty(t, got)
				return
			}
			require.Len(t, got, 1)
			for _, sub := range tc.want {
				assert.Contains(t, got[0], sub)
			}
		})
	}
}

// A hub-scoped account is assignable from the project, so it is checked
// against the project's Kubernetes profiles like a project-scoped one
// (ptone/scion#4019). Another project's account is still skipped.
func TestProjectSAMappingWarnings_HubScopedAccountWarned(t *testing.T) {
	_, svc, s, _, projectID := newMappingTestProject(t)
	addProviderBroker(t, s, projectID, "b", authoritativeProfile("k8s", mappedGSA))
	hubSA := &store.GCPServiceAccount{
		ID: hubtestutil.TID("hub-sa"), Scope: store.ScopeHub, ScopeID: "hub", Email: unmappedGSA, ProjectID: "p", Verified: true,
	}
	hubMapped := &store.GCPServiceAccount{
		ID: hubtestutil.TID("hub-sa-mapped"), Scope: store.ScopeHub, ScopeID: "hub", Email: mappedGSA, ProjectID: "p", Verified: true,
	}
	otherProject := &store.GCPServiceAccount{
		ID: hubtestutil.TID("other-sa"), Scope: store.ScopeProject, ScopeID: "some-other-project",
		Email: "other@p.iam.gserviceaccount.com", ProjectID: "p", Verified: true,
	}
	warnings := svc.ProjectSAMappingWarnings(context.Background(), projectID, hubSA, hubMapped, otherProject)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], unmappedGSA)
	assert.Contains(t, warnings[0], "of this project")
}

// The hub-scope check reads every broker on the hub, not one project's
// providers: an account mapped on any broker's Kubernetes profile gets no
// warning, and project-scoped accounts are skipped.
func TestHubSAMappingWarnings_ChecksEveryBroker(t *testing.T) {
	_, svc, s, _, projectID := newMappingTestProject(t)
	otherProject := hubtestutil.TID("map-other-project")
	require.NoError(t, s.CreateProject(context.Background(), &store.Project{
		ID: otherProject, Name: "Other Mapping Project", Slug: "map-other-project",
	}))
	addProviderBroker(t, s, projectID, "b1", authoritativeProfile("k8s"))
	addProviderBroker(t, s, otherProject, "b2", authoritativeProfile("k8s", mappedGSA))

	hubUnmapped := &store.GCPServiceAccount{
		ID: hubtestutil.TID("hub-unmapped"), Scope: store.ScopeHub, ScopeID: "hub", Email: unmappedGSA, ProjectID: "p", Verified: true,
	}
	hubMapped := &store.GCPServiceAccount{
		ID: hubtestutil.TID("hub-mapped"), Scope: store.ScopeHub, ScopeID: "hub", Email: mappedGSA, ProjectID: "p", Verified: true,
	}
	projectScoped := &store.GCPServiceAccount{
		ID: hubtestutil.TID("proj-unmapped"), Scope: store.ScopeProject, ScopeID: projectID,
		Email: "proj@p.iam.gserviceaccount.com", ProjectID: "p", Verified: true,
	}

	warnings := svc.HubSAMappingWarnings(context.Background(), hubUnmapped, hubMapped, projectScoped)
	require.Len(t, warnings, 1, "only the hub-scoped account no broker maps is warned about")
	assert.Contains(t, warnings[0], unmappedGSA)
	assert.Contains(t, warnings[0], "of this hub")
	assert.Contains(t, warnings[0], "b1/k8s")
	assert.Contains(t, warnings[0], "b2/k8s")
}

// The hub-wide view is reused for HubSAMappingCacheTTL, so repeated
// hub-scope requests do not each walk every broker; after the window a new
// mapping is seen.
func TestHubSAMappingWarnings_ViewCachedForTTL(t *testing.T) {
	_, svc, s, _, projectID := newMappingTestProject(t)
	addProviderBroker(t, s, projectID, "b1", authoritativeProfile("k8s"))
	hubSA := &store.GCPServiceAccount{
		ID: hubtestutil.TID("hub-sa"), Scope: store.ScopeHub, ScopeID: "hub", Email: unmappedGSA, ProjectID: "p", Verified: true,
	}

	now := time.Now()
	orig := HubSAMappingNow
	HubSAMappingNow = func() time.Time { return now }
	t.Cleanup(func() { HubSAMappingNow = orig })

	require.Len(t, svc.HubSAMappingWarnings(context.Background(), hubSA), 1)

	// A second broker maps the account. Within the window the cached view
	// still answers; past it the walk runs again and sees the mapping.
	addProviderBroker(t, s, projectID, "b2", authoritativeProfile("k8s", unmappedGSA))
	now = now.Add(HubSAMappingCacheTTL - time.Second)
	assert.Len(t, svc.HubSAMappingWarnings(context.Background(), hubSA), 1, "cached view reused within the TTL")
	now = now.Add(2 * time.Second)
	assert.Empty(t, svc.HubSAMappingWarnings(context.Background(), hubSA), "view reloaded after the TTL")
}

// brokerListFaultCtrl configures a hubstorefakes.HookStore.OnListRuntimeBrokers
// hook without embedding store.Store (D5=C).
type brokerListFaultCtrl struct {
	fail    atomic.Bool
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func newMappingProjectWithBrokerListFault(t *testing.T, configure func(*brokerListFaultCtrl)) (*fakeDeps, *Service, store.Store, string, *brokerListFaultCtrl, *hubtestutil.StoreFaultSwitch) {
	t.Helper()
	ctrl := &brokerListFaultCtrl{}
	if configure != nil {
		configure(ctrl)
	}
	fault := &hubtestutil.StoreFaultSwitch{}
	deps, svc, s, _, projectID := newMappingTestProject(t, hubtest.WithStoreFault(func(h *hubstorefakes.HookStore) {
		h.Fault = fault
		h.OnListRuntimeBrokers = func(ctx context.Context, f store.RuntimeBrokerFilter, o store.ListOptions) (*store.ListResult[store.RuntimeBroker], error) {
			if ctrl.started != nil {
				ctrl.once.Do(func() { close(ctrl.started) })
			}
			if ctrl.release != nil {
				<-ctrl.release
			}
			if ctrl.fail.Load() {
				return nil, errors.New("listing failed")
			}
			return h.Store.ListRuntimeBrokers(ctx, f, o)
		}
	}))
	return deps, svc, s, projectID, ctrl, fault
}

// The cache lock is not held across the broker walk: while one request's
// walk is stuck, another request can still read the cache.
func TestHubSAMappings_LockNotHeldDuringLoad(t *testing.T) {
	deps, svc, s, projectID, hold, fault := newMappingProjectWithBrokerListFault(t, func(c *brokerListFaultCtrl) {
		c.started = make(chan struct{})
		c.release = make(chan struct{})
	})
	addProviderBroker(t, s, projectID, "b1", authoritativeProfile("k8s"))
	fault.Arm()

	done := make(chan ProjectSAMappingView, 1)
	go func() {
		done <- svc.HubSAMappings(context.Background())
	}()
	<-hold.started

	locked := make(chan struct{})
	go func() {
		deps.hubSAMappingCache.ProbeLockFree()
		close(locked)
	}()
	select {
	case <-locked:
	case <-time.After(5 * time.Second):
		t.Fatal("cache lock held while the broker walk is in progress")
	}

	close(hold.release)
	view := <-done
	require.Len(t, view.ProfileMappings(), 1)
	assert.Equal(t, "b1/k8s", view.ProfileMappings()[0].Label())
}

// A failed walk is not cached and does not replace the last good view: the
// previous view answers until a walk succeeds again.
func TestHubSAMappings_FailureReturnsLastGoodView(t *testing.T) {
	_, svc, s, projectID, flaky, fault := newMappingProjectWithBrokerListFault(t, nil)
	addProviderBroker(t, s, projectID, "b1", authoritativeProfile("k8s"))
	fault.Arm()
	hubSA := &store.GCPServiceAccount{
		ID: hubtestutil.TID("hub-sa"), Scope: store.ScopeHub, ScopeID: "hub", Email: unmappedGSA, ProjectID: "p", Verified: true,
	}

	now := time.Now()
	orig := HubSAMappingNow
	HubSAMappingNow = func() time.Time { return now }
	t.Cleanup(func() { HubSAMappingNow = orig })

	require.Len(t, svc.HubSAMappingWarnings(context.Background(), hubSA), 1)

	// Past the TTL the walk fails: the last good view still answers.
	flaky.fail.Store(true)
	now = now.Add(HubSAMappingCacheTTL + time.Second)
	assert.Len(t, svc.HubSAMappingWarnings(context.Background(), hubSA), 1, "last good view used on failure")
	last := svc.HubSAMappings(context.Background()).ProfileMappings()
	require.Len(t, last, 1)
	assert.Equal(t, "b1/k8s", last[0].Label())

	// The failure was not cached: the next walk succeeds and sees a new mapping.
	flaky.fail.Store(false)
	addProviderBroker(t, s, projectID, "b2", authoritativeProfile("k8s", unmappedGSA))
	assert.Empty(t, svc.HubSAMappingWarnings(context.Background(), hubSA), "view reloaded once the walk succeeds")
}

// With no good view yet, a failed walk answers with its partial view.
func TestHubSAMappings_FailureWithoutPriorViewReturnsPartial(t *testing.T) {
	deps, svc, s, projectID, flaky, fault := newMappingProjectWithBrokerListFault(t, nil)
	addProviderBroker(t, s, projectID, "b1", authoritativeProfile("k8s"))
	flaky.fail.Store(true)
	fault.Arm()
	assert.Empty(t, svc.HubSAMappings(context.Background()).ProfileMappings())
	assert.False(t, deps.hubSAMappingCache.IsLoaded(), "failed walk not cached")
}

// No Kubernetes profile anywhere on the hub: nothing to warn about.
func TestHubSAMappingWarnings_NoKubernetesBrokers(t *testing.T) {
	_, svc, s, _, projectID := newMappingTestProject(t)
	addProviderBroker(t, s, projectID, "b", store.BrokerProfile{Name: "local", Type: "docker"})
	hubSA := &store.GCPServiceAccount{
		ID: hubtestutil.TID("hub-sa"), Scope: store.ScopeHub, ScopeID: "hub", Email: unmappedGSA, ProjectID: "p", Verified: true,
	}
	assert.Empty(t, svc.HubSAMappingWarnings(context.Background(), hubSA))
}

// The embedded broker runs in the hub process, so its mappings are read live
// from the same settings it resolves them from at dispatch, not from its
// registration record.
func TestProjectSAMappingWarnings_EmbeddedBrokerReadsLiveSettings(t *testing.T) {
	deps, svc, s, _, projectID := newMappingTestProject(t)
	// The embedded broker's record does not report mappings and its stored
	// Type for "gke" is the key "gke-entry", which is not a Kubernetes name.
	// The live settings resolve the profile's own runtime entry and its
	// type, and map mappedGSA there.
	b := addProviderBroker(t, s, projectID, "embedded",
		store.BrokerProfile{Name: "gke", Type: "gke-entry"},
		store.BrokerProfile{Name: "local", Type: "docker"},
		store.BrokerProfile{Name: "default", Type: "kubernetes"}, // synthetic, not in live settings
	)
	deps.embeddedBroker = EmbeddedBrokerView{IDs: []string{b.ID}}
	loads := 0
	live := &config.VersionedSettings{
		Profiles: map[string]config.V1ProfileConfig{
			"gke":   {Runtime: "gke-entry"},
			"local": {Runtime: "docker"},
		},
		Runtimes: map[string]config.V1RuntimeConfig{
			"gke-entry": {Type: "kubernetes", KubernetesServiceAccountMappings: map[string]string{mappedGSA: "ksa"}},
			// The profile's Type is not its runtime entry: a mapping keyed
			// by Type must not be read.
			"kubernetes": {KubernetesServiceAccountMappings: map[string]string{unmappedGSA: "ksa"}},
		},
	}
	prev := LoadEmbeddedBrokerMappingSettings
	t.Cleanup(func() { LoadEmbeddedBrokerMappingSettings = prev })
	LoadEmbeddedBrokerMappingSettings = func() (*config.VersionedSettings, error) {
		loads++
		return live, nil
	}

	rows := svc.ProjectKubernetesProfileMappings(context.Background(), projectID)
	assert.Equal(t, 1, loads, "live settings are loaded once per broker")
	labels := []string{}
	byLabel := map[string]KubernetesProfileMappings{}
	for _, r := range rows {
		labels = append(labels, r.Label())
		byLabel[r.Label()] = r
	}
	assert.ElementsMatch(t, []string{"embedded/gke", "embedded/default"}, labels,
		"gke counts as Kubernetes by its live runtime type; the synthetic default falls back to its record")
	now := time.Now()
	gke := byLabel["embedded/gke"]
	assert.Equal(t, SAMappingStateMapped, kubernetesProfileMappingDecision(gke, mappedGSA, now).State, "the live explicit mapping wins")
	d := kubernetesProfileMappingDecision(gke, unmappedGSA, now)
	assert.Equal(t, SAMappingStateUnknown, d.State, "a mapping keyed by the profile's Type is not read")
	assert.Equal(t, SAMappingReasonRuntimeUnrecognized, d.Reason,
		"the stored type is a custom runtime key, which the shared decision (like the refusal) cannot tell is Kubernetes")

	mapped := mappingTestSA(t, s, projectID, mappedGSA)
	unmapped := mappingTestSA(t, s, projectID, unmappedGSA)
	assert.Empty(t, svc.ProjectSAMappingWarnings(context.Background(), projectID, mapped, unmapped),
		"without a current, complete stored report every unmapped decision is unknown")

	// Unreadable live settings: fall back to the records, none of which
	// report mappings, so unknown and no warning.
	LoadEmbeddedBrokerMappingSettings = func() (*config.VersionedSettings, error) {
		return nil, errors.New("boom")
	}
	assert.Empty(t, svc.ProjectSAMappingWarnings(context.Background(), projectID, unmapped))
}

// A live profile that names no runtime entry is unknown: it falls back to
// its stored record and counts as unreported.
func TestProjectSAMappingWarnings_EmbeddedProfileWithoutRuntimeIsUnknown(t *testing.T) {
	deps, svc, s, _, projectID := newMappingTestProject(t)
	b := addProviderBroker(t, s, projectID, "embedded",
		store.BrokerProfile{Name: "noruntime", Type: "kubernetes"},
		authoritativeProfile("k8s", mappedGSA),
	)
	deps.embeddedBroker = EmbeddedBrokerView{IDs: []string{b.ID}}
	prev := LoadEmbeddedBrokerMappingSettings
	t.Cleanup(func() { LoadEmbeddedBrokerMappingSettings = prev })
	LoadEmbeddedBrokerMappingSettings = func() (*config.VersionedSettings, error) {
		return &config.VersionedSettings{
			Profiles: map[string]config.V1ProfileConfig{
				"noruntime": {},
				"k8s":       {Runtime: "kubernetes"},
			},
			Runtimes: map[string]config.V1RuntimeConfig{
				"kubernetes": {KubernetesServiceAccountMappings: map[string]string{mappedGSA: "ksa"}},
			},
		}, nil
	}
	got := svc.ProjectSAMappingWarnings(context.Background(), projectID, mappingTestSA(t, s, projectID, unmappedGSA))
	require.Len(t, got, 1)
	assert.Contains(t, got[0], "profiles checked: embedded/k8s;")
	assert.Contains(t, got[0], "1 other Kubernetes profile(s) could not be checked")
}

// Live settings are not loaded for an embedded broker whose profiles are
// all local-only.
func TestProjectSAMappingWarnings_EmbeddedBrokerLoadsLazily(t *testing.T) {
	deps, svc, s, _, projectID := newMappingTestProject(t)
	b := addProviderBroker(t, s, projectID, "embedded", store.BrokerProfile{Name: "local", Type: "docker"})
	deps.embeddedBroker = EmbeddedBrokerView{IDs: []string{b.ID}}
	prev := LoadEmbeddedBrokerMappingSettings
	t.Cleanup(func() { LoadEmbeddedBrokerMappingSettings = prev })
	LoadEmbeddedBrokerMappingSettings = func() (*config.VersionedSettings, error) {
		t.Fatal("live settings must not be loaded without a possible Kubernetes profile")
		return nil, nil
	}
	assert.Empty(t, svc.ProjectSAMappingWarnings(context.Background(), projectID, mappingTestSA(t, s, projectID, unmappedGSA)))
}

// The profiles checked are listed once per response, not per warning.
func TestProjectSAMappingWarnings_ContextListedOnce(t *testing.T) {
	_, svc, s, _, projectID := newMappingTestProject(t)
	addProviderBroker(t, s, projectID, "b", authoritativeProfile("k8s"))
	a := mappingTestSA(t, s, projectID, "a@p.iam.gserviceaccount.com")
	c := mappingTestSA(t, s, projectID, "c@p.iam.gserviceaccount.com")
	got := svc.ProjectSAMappingWarnings(context.Background(), projectID, a, c)
	require.Len(t, got, 2)
	assert.Contains(t, got[0], "profiles checked: b/k8s")
	assert.NotContains(t, got[1], "profiles checked")
}

// --- HTTP surfaces ---

func TestCreateGCPServiceAccount_WarnsWhenUnmapped(t *testing.T) {
	deps, svc, s, adminIdent, projectID := newMappingTestProject(t)
	addProviderBroker(t, s, projectID, "b", authoritativeProfile("k8s", mappedGSA))

	for _, path := range []string{
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts", projectID),
		fmt.Sprintf("/api/v1/gcp-service-accounts?scope=project&scopeId=%s", projectID),
	} {
		t.Run(path, func(t *testing.T) {
			email := fmt.Sprintf("u%d@p.iam.gserviceaccount.com", len(path))
			rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost, path, map[string]string{"email": email})
			require.Equal(t, http.StatusCreated, rec.Code, "warnings must never fail the request: %s", rec.Body.String())
			var resp struct {
				ID       string   `json:"id"`
				Warnings []string `json:"warnings"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			assert.NotEmpty(t, resp.ID)
			require.Len(t, resp.Warnings, 1)
			assert.Contains(t, resp.Warnings[0], email)
		})
	}

	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost, fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts", projectID),
		map[string]string{"email": mappedGSA})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), `"warnings"`, "a mapped account gets no warnings field")
}

func TestCreateGCPServiceAccount_NoWarningWithoutKubernetesProviders(t *testing.T) {
	deps, svc, s, adminIdent, projectID := newMappingTestProject(t)
	addProviderBroker(t, s, projectID, "b", store.BrokerProfile{Name: "local", Type: "docker"})

	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost, fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts", projectID),
		map[string]string{"email": unmappedGSA})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), `"warnings"`)
}

// Registering a hub-scoped account warns when no Kubernetes broker profile
// on the hub maps it (ptone/scion#4019), and not when one does.
func TestHubScopedCreate_WarnsWhenUnmapped(t *testing.T) {
	deps, svc, s, adminIdent, projectID := newMappingTestProject(t)
	addProviderBroker(t, s, projectID, "b", authoritativeProfile("k8s", mappedGSA))

	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost, "/api/v1/gcp-service-accounts?scope=hub",
		map[string]string{"email": unmappedGSA})
	require.Less(t, rec.Code, 300, "warnings must never fail the request: %s", rec.Body.String())
	var resp struct {
		Warnings []string `json:"warnings"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Len(t, resp.Warnings, 1)
	assert.Contains(t, resp.Warnings[0], unmappedGSA)
	assert.Contains(t, resp.Warnings[0], "of this hub")

	rec = doGCPRequest(t, deps, svc, adminIdent, http.MethodPost, "/api/v1/gcp-service-accounts?scope=hub",
		map[string]string{"email": mappedGSA})
	require.Less(t, rec.Code, 300, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), `"warnings"`, "a mapped account gets no warnings field")
}

func TestListGCPServiceAccounts_Warnings(t *testing.T) {
	deps, svc, s, adminIdent, projectID := newMappingTestProject(t)
	addProviderBroker(t, s, projectID, "b", authoritativeProfile("k8s", mappedGSA))
	mappingTestSA(t, s, projectID, mappedGSA)
	mappingTestSA(t, s, projectID, unmappedGSA)
	hubSA := &store.GCPServiceAccount{
		ID: hubtestutil.TID("hub-sa-list"), Scope: store.ScopeHub, ScopeID: "hub",
		Email: "hubwide@p.iam.gserviceaccount.com", ProjectID: "p", Verified: true,
	}
	require.NoError(t, s.CreateGCPServiceAccount(context.Background(), hubSA))

	for _, path := range []string{
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts?includeHubScoped=true", projectID),
		fmt.Sprintf("/api/v1/gcp-service-accounts?scope=project&scopeId=%s&includeHubScoped=true", projectID),
	} {
		t.Run(path, func(t *testing.T) {
			rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodGet, path, nil)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var resp ListGCPServiceAccountsResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			assert.Len(t, resp.Items, 3)
			require.Len(t, resp.Warnings, 2, "the unmapped project-scoped and hub-scoped accounts are warned about")
			joined := strings.Join(resp.Warnings, "\n")
			assert.Contains(t, joined, unmappedGSA)
			assert.Contains(t, joined, hubSA.Email)
			assert.NotContains(t, joined, "account "+mappedGSA)
		})
	}

	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodGet, "/api/v1/gcp-service-accounts?scope=hub", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp ListGCPServiceAccountsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Len(t, resp.Warnings, 1, "the hub-scope list warns about its unmapped hub-scoped account")
	assert.Contains(t, resp.Warnings[0], hubSA.Email)
	assert.Contains(t, resp.Warnings[0], "of this hub")
}

func TestMintGCPServiceAccount_WarnsWhenUnmapped(t *testing.T) {
	deps, svc, s, adminIdent, projectID := newMappingTestProject(t)
	deps.iamAdmin = &mockGCPServiceAccountAdmin{}
	deps.config.GCPProjectID = "test-hub-project"
	deps.tokenGenerator = &mockGCPTokenGenerator{email: "hub-sa@test-hub-project.iam.gserviceaccount.com"}
	addProviderBroker(t, s, projectID, "b", authoritativeProfile("k8s", mappedGSA))

	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", projectID), map[string]string{})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var resp struct {
		store.GCPServiceAccount
		Warnings []string `json:"warnings"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.True(t, resp.Managed, "the account fields are unchanged by the wrapper")
	require.Len(t, resp.Warnings, 1)
	assert.Contains(t, resp.Warnings[0], resp.Email)
}

func TestVerifyGCPServiceAccount_Warnings(t *testing.T) {
	deps, svc, s, adminIdent, projectID := newMappingTestProject(t)
	deps.tokenGenerator = &mockGCPTokenGenerator{email: "hub@test.iam.gserviceaccount.com"}
	addProviderBroker(t, s, projectID, "b", authoritativeProfile("k8s", mappedGSA))
	sa := mappingTestSA(t, s, projectID, unmappedGSA)

	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/%s/verify", projectID, sa.ID), nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"warnings"`)
	assert.Contains(t, rec.Body.String(), unmappedGSA)

	// A hub-scoped account verified through the project route is checked
	// against the project's profiles, and through the parentless route
	// against every profile on the hub.
	hubSA := &store.GCPServiceAccount{
		ID: hubtestutil.TID("hub-sa-verify"), Scope: store.ScopeHub, ScopeID: "hub",
		Email: "hubverify@p.iam.gserviceaccount.com", ProjectID: "p",
	}
	require.NoError(t, s.CreateGCPServiceAccount(context.Background(), hubSA))
	rec = doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/%s/verify", projectID, hubSA.ID), nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "hubverify@p.iam.gserviceaccount.com is not mapped")
	assert.Contains(t, rec.Body.String(), "of this project")

	rec = doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/gcp-service-accounts/%s/verify", hubSA.ID), nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "hubverify@p.iam.gserviceaccount.com is not mapped")
	assert.Contains(t, rec.Body.String(), "of this hub")
}
