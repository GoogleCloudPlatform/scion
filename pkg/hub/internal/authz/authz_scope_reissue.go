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

package authz

import (
	"context"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ReissueFilteredScopes returns the candidates a mint issues once the
// agent's edge carries edgeCeiling, recorded as the stored edge (whose
// delegator and provenance the re-issued edge keeps): the mint filter
// (FilterScopes) over the fold of edgeCeiling with the delegator agent's
// chain, loaded through loadScopeCeilings like every other mint. A nil
// delegator is a user: the edge is the whole chain.
func (a *AuthzService) ReissueFilteredScopes(ctx context.Context, candidates []principal.AgentTokenScope, edge *store.DelegationEdge, edgeCeiling store.EffectCeiling, delegator *store.Agent) ([]principal.AgentTokenScope, error) {
	chain := ChainCeiling{Ceiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal}}
	var sc ScopeCeilings
	if delegator != nil {
		var err error
		sc, err = a.loadScopeCeilings(ctx, delegator)
		if err != nil {
			return nil, err
		}
		chain = sc.Chain
	}
	return FilterScopes(candidates, FoldWithChain(edge, edgeCeiling, chain), sc), nil
}

// FoldWithChain folds a bounded edge ceiling with the chain ceiling above
// it, the way ChainEffectCeiling folds the hops: the edge contributes its hop
// ceiling (UatHopEffectCeiling with the stored edge's delegator and
// provenance).
func FoldWithChain(edge *store.DelegationEdge, edgeCeiling store.EffectCeiling, chain ChainCeiling) store.EffectCeiling {
	var bounded []permissions.FrozenPermissionCeiling
	if f, ok := UatHopEffectCeiling(edge.DelegatorType, edge.DelegatorID, edge.AuthorityProvenance, edgeCeiling).Frozen(); ok {
		bounded = append(bounded, f)
	}
	if f, ok := chain.Ceiling.Frozen(); ok {
		bounded = append(bounded, f)
	}
	return FoldCeilings(bounded, chain.UnrecordedHops)
}
