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

package authz

import (
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The adoption details name adoption only for a denial an adopted ceiling
// would address: an unrecorded row denied a permission some compatibility
// policy V1 ceiling carries. A permission withheld from every unrecorded
// chain and absent from V1 (the artifact permissions) is not, and neither is
// agent.identity_token, which no V1 row carries. The expected outcome for
// every permission that requires recorded provenance is a literal, so a
// change to the coverage set fails here.
func TestUnrecordedHopAdoptableOnlyForAdoptedCeilingPermissions(t *testing.T) {
	a := &AuthzService{}
	unrecorded := &store.DelegationEdge{EffectCeiling: store.EffectCeiling{Kind: store.EffectCeilingUnrecorded}}
	v2 := &store.DelegationEdge{
		AuthorityProvenance: store.AuthorityProvenance{ProvenanceVersion: 2},
		EffectCeiling:       store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
	}
	note := func(edge *store.DelegationEdge, permissionID string) bool {
		var n unrecordedHopNote
		a.logUnrecordedHop(&n, DenyCauseCeilingUnrecorded, edge, permissionID)
		return n.adoptable
	}
	assert.True(t, note(unrecorded, "gcp_service_account.assign"))
	assert.False(t, note(v2, "gcp_service_account.assign"), "unsupported provenance version")

	wantAdoptable := map[string]bool{
		"gcp_service_account.use":    true,
		"gcp_service_account.assign": true,
		"project.secret_read":        true,
		"secret.use":                 true,
		"secret.deliver":             true,
		"env_var.deliver":            true,
		"skill_injection.deliver":    true,
		"agent.identity_token":       false,
	}
	wantIDs := make([]string, 0, len(wantAdoptable))
	for id := range wantAdoptable {
		wantIDs = append(wantIDs, id)
	}
	require.ElementsMatch(t, RecordedProvenanceRequiredIDs, wantIDs,
		"every permission that requires recorded provenance has a literal expected outcome")
	for id, want := range wantAdoptable {
		assert.Equal(t, want, AdoptionCeilingCovers(id), id)
		assert.Equal(t, want, note(unrecorded, id), id)
		assert.False(t, note(v2, id), "%s: unsupported provenance version", id)
	}
	require.NotEmpty(t, LegacyChainExcludedPermissions)
	for id := range LegacyChainExcludedPermissions {
		assert.False(t, AdoptionCeilingCovers(id), id)
		assert.False(t, note(unrecorded, id), id)
	}
}

func TestDecisionAdoptionDetailsCause(t *testing.T) {
	assert.Equal(t, DenyCauseCeilingUnrecorded, Decision{DenyCause: DenyCauseCeilingUnrecorded, adoptionRemediable: true}.AdoptionDetailsCause())
	assert.Empty(t, Decision{DenyCause: DenyCauseCeilingUnrecorded}.AdoptionDetailsCause(), "unknown provenance version")
	assert.Empty(t, Decision{DenyCause: DenyCauseCeilingEffectExceeded, adoptionRemediable: true}.AdoptionDetailsCause())
	assert.Empty(t, Decision{}.AdoptionDetailsCause())
}
