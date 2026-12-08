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
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	precheckGSA   = "agent@example-project.iam.gserviceaccount.com"
	precheckOther = "other@example-project.iam.gserviceaccount.com"
)

// precheckProfile is a Kubernetes profile with a recent, complete report
// that maps only precheckOther.
func precheckProfile(now time.Time) store.BrokerProfile {
	at := now.Add(-time.Minute)
	return store.BrokerProfile{
		Name: "gke",
		Type: "kubernetes",
		ServiceAccountMappings: []store.BrokerProfileSAMapping{
			{GSA: precheckOther, KSA: "other-ksa", Namespace: "agents", Source: api.BrokerKSASourceMapped},
		},
		MappingsReported:      true,
		MappingsComplete:      true,
		MappingsHash:          "h1",
		MappingsReportedAt:    &at,
		MappingsReportVersion: api.BrokerSAReportVersion,
	}
}

func precheckAssign(email string) *store.GCPIdentityConfig {
	return &store.GCPIdentityConfig{MetadataMode: store.GCPMetadataModeAssign, ServiceAccountEmail: email}
}

func TestKubernetesIdentityNotMapped(t *testing.T) {
	now := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name      string
		profile   func(p *store.BrokerProfile)
		selection string
		gcpID     *store.GCPIdentityConfig
		reject    bool
	}{
		{name: "recent complete report without the GSA rejects", reject: true},
		{name: "k8s alias type rejects", profile: func(p *store.BrokerProfile) { p.Type = "k8s" }, reject: true},
		{name: "report just inside the threshold rejects", profile: func(p *store.BrokerProfile) {
			at := now.Add(-ProfileSAReportFreshFor)
			p.MappingsReportedAt = &at
		}, reject: true},
		{name: "GSA present allows", profile: func(p *store.BrokerProfile) {
			p.ServiceAccountMappings = append(p.ServiceAccountMappings, store.BrokerProfileSAMapping{GSA: precheckGSA, KSA: "a", Namespace: "agents", Source: api.BrokerKSASourceDiscovered})
		}},
		{name: "GSA present in another case allows", gcpID: precheckAssign("Agent@Example-Project.iam.gserviceaccount.com"), profile: func(p *store.BrokerProfile) {
			p.ServiceAccountMappings = append(p.ServiceAccountMappings, store.BrokerProfileSAMapping{GSA: precheckGSA, KSA: "a"})
		}},
		{name: "ambiguous GSA allows", profile: func(p *store.BrokerProfile) { p.AmbiguousGSAs = []string{precheckGSA} }},
		{name: "stale report allows", profile: func(p *store.BrokerProfile) {
			at := now.Add(-ProfileSAReportFreshFor - time.Second)
			p.MappingsReportedAt = &at
		}},
		{name: "nil reported-at allows", profile: func(p *store.BrokerProfile) { p.MappingsReportedAt = nil }},
		{name: "incomplete report allows", profile: func(p *store.BrokerProfile) {
			p.MappingsComplete = false
			p.MappingsIncompleteReason = api.BrokerKSADiscoveryListFailed
		}},
		{name: "incomplete under ForceRuntime allows", profile: func(p *store.BrokerProfile) {
			p.MappingsComplete = false
			p.MappingsIncompleteReason = api.BrokerSAReportForceRuntime
		}},
		{name: "complete report without a version (4a-only broker) allows", profile: func(p *store.BrokerProfile) { p.MappingsReportVersion = 0 }},
		{name: "complete report at an older version allows", profile: func(p *store.BrokerProfile) { p.MappingsReportVersion = KubernetesSAReportMinVersion - 1 }},
		{name: "no report (older broker) allows", profile: func(p *store.BrokerProfile) {
			p.MappingsReported, p.MappingsComplete, p.MappingsReportedAt, p.ServiceAccountMappings = false, false, nil, nil
		}},
		{name: "non-Kubernetes profile with an old complete report allows", profile: func(p *store.BrokerProfile) { p.Type = "docker" }},
		{name: "no GSA allows", gcpID: precheckAssign("")},
		{name: "mode not assign allows", gcpID: &store.GCPIdentityConfig{MetadataMode: store.GCPMetadataModeBlock, ServiceAccountEmail: precheckGSA}},
		{name: "no GCP identity allows", gcpID: nil},
		{name: "agent without profile allows", selection: "-"},
		{name: "profile not on the broker allows", selection: "other"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := precheckProfile(now)
			if tt.profile != nil {
				tt.profile(&p)
			}
			broker := &store.RuntimeBroker{ID: "b1", Name: "broker-a", Profiles: []store.BrokerProfile{p}}
			gcpID := precheckAssign(precheckGSA)
			if tt.gcpID != nil || tt.name == "no GCP identity allows" {
				gcpID = tt.gcpID
			}
			sel := "gke"
			switch tt.selection {
			case "-":
				sel = ""
			case "":
			default:
				sel = tt.selection
			}
			got := kubernetesIdentityNotMapped(broker, sel, gcpID, now)
			if !tt.reject {
				assert.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			assert.Equal(t, IdentityNotMappedPrecheck{Account: precheckGSA, Profile: "gke", Broker: "broker-a", Namespace: "agents"}, *got)
		})
	}
}

// saDecisionCase is one row of the shared decision table.
type saDecisionCase struct {
	name      string
	noBroker  bool
	profile   func(p *store.BrokerProfile)
	selection string // "" means "gke"; "-" means no profile
	account   string // "" means precheckGSA; "-" means no account
	state     string
	reason    string
	namespace string
}

func saDecisionCases(now time.Time) []saDecisionCase {
	return []saDecisionCase{
		{name: "kubernetes, complete recent report without the account", state: SAMappingStateNotMapped, namespace: "agents"},
		{name: "k8s alias", profile: func(p *store.BrokerProfile) { p.Type = "k8s" }, state: SAMappingStateNotMapped, namespace: "agents"},
		{name: "report just inside the threshold", profile: func(p *store.BrokerProfile) {
			at := now.Add(-ProfileSAReportFreshFor)
			p.MappingsReportedAt = &at
		}, state: SAMappingStateNotMapped, namespace: "agents"},
		{name: "mapped", profile: func(p *store.BrokerProfile) {
			p.ServiceAccountMappings = append(p.ServiceAccountMappings, store.BrokerProfileSAMapping{GSA: precheckGSA, KSA: "a", Namespace: "team"})
		}, state: SAMappingStateMapped, namespace: "team"},
		{name: "mapped in another case", account: "Agent@Example-Project.iam.gserviceaccount.com", profile: func(p *store.BrokerProfile) {
			p.ServiceAccountMappings = append(p.ServiceAccountMappings, store.BrokerProfileSAMapping{GSA: precheckGSA, KSA: "a", Namespace: "team"})
		}, state: SAMappingStateMapped, namespace: "team"},
		{name: "docker needs no mapping", profile: func(p *store.BrokerProfile) { p.Type = "docker" }, state: SAMappingStateNotRequired},
		{name: "podman needs no mapping", profile: func(p *store.BrokerProfile) { p.Type = "podman" }, state: SAMappingStateNotRequired},
		{name: "container needs no mapping", profile: func(p *store.BrokerProfile) { p.Type = "container" }, state: SAMappingStateNotRequired},
		{name: "custom runtime key", profile: func(p *store.BrokerProfile) { p.Type = "gke" }, state: SAMappingStateUnknown, reason: SAMappingReasonRuntimeUnrecognized},
		{name: "no broker", noBroker: true, state: SAMappingStateUnknown, reason: SAMappingReasonNoBroker},
		{name: "no profile", selection: "-", state: SAMappingStateUnknown, reason: SAMappingReasonNoProfile},
		{name: "no account", account: "-", state: SAMappingStateUnknown, reason: SAMappingReasonNoAccount},
		{name: "profile not on broker", selection: "other", state: SAMappingStateUnknown, reason: SAMappingReasonProfileNotOnBroker},
		{name: "report missing", profile: func(p *store.BrokerProfile) {
			p.MappingsReported, p.MappingsComplete, p.MappingsReportedAt, p.ServiceAccountMappings = false, false, nil, nil
		}, state: SAMappingStateUnknown, reason: SAMappingReasonReportMissing},
		{name: "report incomplete", profile: func(p *store.BrokerProfile) {
			p.MappingsComplete = false
			p.MappingsIncompleteReason = api.BrokerKSADiscoveryListFailed
		}, state: SAMappingStateUnknown, reason: SAMappingReasonReportIncomplete},
		{name: "report unversioned", profile: func(p *store.BrokerProfile) { p.MappingsReportVersion = 0 }, state: SAMappingStateUnknown, reason: SAMappingReasonReportOldVersion},
		{name: "report older version", profile: func(p *store.BrokerProfile) { p.MappingsReportVersion = KubernetesSAReportMinVersion - 1 }, state: SAMappingStateUnknown, reason: SAMappingReasonReportOldVersion},
		{name: "report stale", profile: func(p *store.BrokerProfile) {
			at := now.Add(-ProfileSAReportFreshFor - time.Second)
			p.MappingsReportedAt = &at
		}, state: SAMappingStateUnknown, reason: SAMappingReasonReportStale},
		{name: "report without timestamp", profile: func(p *store.BrokerProfile) { p.MappingsReportedAt = nil }, state: SAMappingStateUnknown, reason: SAMappingReasonReportStale},
		{name: "ambiguous account", profile: func(p *store.BrokerProfile) { p.AmbiguousGSAs = []string{precheckGSA} }, state: SAMappingStateUnknown, reason: SAMappingReasonAmbiguousMapping},
	}
}

func (c saDecisionCase) inputs(now time.Time) (*store.RuntimeBroker, string, string) {
	p := precheckProfile(now)
	if c.profile != nil {
		c.profile(&p)
	}
	var broker *store.RuntimeBroker
	if !c.noBroker {
		broker = &store.RuntimeBroker{ID: "b1", Name: "broker-a", Profiles: []store.BrokerProfile{p}}
	}
	sel := "gke"
	switch c.selection {
	case "-":
		sel = ""
	case "":
	default:
		sel = c.selection
	}
	account := precheckGSA
	switch c.account {
	case "-":
		account = ""
	case "":
	default:
		account = c.account
	}
	return broker, sel, account
}

func TestProfileSAMappingDecision(t *testing.T) {
	now := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
	for _, tc := range saDecisionCases(now) {
		t.Run(tc.name, func(t *testing.T) {
			broker, sel, account := tc.inputs(now)
			d := profileSAMappingDecision(broker, sel, account, now)
			assert.Equal(t, tc.state, d.State)
			assert.Equal(t, tc.reason, d.Reason)
			assert.Equal(t, tc.namespace, d.Namespace)
			if tc.state != SAMappingStateUnknown {
				assert.Empty(t, d.Reason)
			}
		})
	}
}

// The dispatch refusal and the shared decision agree: for every row of the
// decision table, KubernetesIdentityNotMapped refuses if and only if the
// state is not_mapped.
func TestProfileSAMappingDecision_MatchesDispatchRefusal(t *testing.T) {
	now := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
	for _, tc := range saDecisionCases(now) {
		t.Run(tc.name, func(t *testing.T) {
			broker, sel, account := tc.inputs(now)
			d := profileSAMappingDecision(broker, sel, account, now)
			refusal := kubernetesIdentityNotMapped(broker, sel, precheckAssign(account), now)
			assert.Equal(t, d.State == SAMappingStateNotMapped, refusal != nil)
		})
	}
}

// The per-account status view, the not-mapped warnings and the dispatch
// refusal agree for every state of the shared decision (ptone/scion#4360):
// the view shows the decision's state and reason, a warning is given only
// on not_mapped, and the refusal refuses only on not_mapped. The view and
// the warnings always have a broker, a profile and an account, so the rows
// without one have no view or warning to compare.
func TestSAMappingDecision_StatusViewWarningsAndRefusalAgree(t *testing.T) {
	now := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
	svc := New(newUnitDeps())
	for _, tc := range saDecisionCases(now) {
		if tc.noBroker || tc.selection != "" || tc.account == "-" {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			broker, sel, account := tc.inputs(now)
			d := profileSAMappingDecision(broker, sel, account, now)
			require.Equal(t, tc.state, d.State)

			refusal := kubernetesIdentityNotMapped(broker, sel, precheckAssign(account), now)
			assert.Equal(t, d.State == SAMappingStateNotMapped, refusal != nil, "refusal")

			rows := svc.BrokerKubernetesProfileMappings([]*store.RuntimeBroker{broker})
			view := gcpSAProfileMappings(account, rows, now)
			switch {
			case d.State == SAMappingStateNotRequired:
				assert.Empty(t, view, "a profile that needs no mapping is not listed")
			case d.Reason == SAMappingReasonReportMissing:
				require.Len(t, view, 1)
				assert.Equal(t, GCPSAMappingNotReported, view[0].State, "no report at all reads as not_reported")
			default:
				require.Len(t, view, 1)
				assert.Equal(t, d.State, view[0].State, "status view state")
				assert.Equal(t, d.Reason, view[0].UnknownReason, "status view reason")
				assert.Equal(t, d.Reason == SAMappingReasonAmbiguousMapping, view[0].Ambiguous)
			}

			sa := &store.GCPServiceAccount{Scope: store.ScopeProject, ScopeID: "p1", Email: account}
			warnings := mappingViewWarningsAt(MappingViewFrom("this project", rows), []*store.GCPServiceAccount{sa}, now)
			if d.State == SAMappingStateNotMapped {
				require.Len(t, warnings, 1, "not_mapped warns")
				assert.Contains(t, warnings[0], "broker-a/gke")
			} else {
				assert.Empty(t, warnings, "only not_mapped warns")
			}
		})
	}
}

// A nil profile is decided, not dereferenced: unknown with reason
// no_profile, so no caller (the view, the warnings or the refusal) refuses
// or warns on it.
func TestProfileSAMappingDecisionOn_NilProfile(t *testing.T) {
	now := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
	d := profileSAMappingDecisionOn("broker-a", nil, precheckGSA, now)
	assert.Equal(t, SAMappingDecision{
		State: SAMappingStateUnknown, Reason: SAMappingReasonNoProfile,
		Account: precheckGSA, Broker: "broker-a",
	}, d)
}
