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

package usagequota

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

func TestWeightedGroupResolver_NestedMembershipCacheAndIsolation(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	now := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)

	// Seed weighted group limit and legacy raw-token group limit.
	weightedDef, err := cs.CreateLimitDefinition(ctx, &store.LimitDefinition{
		Name:         store.LimitLLMUnitsPerGroupWeek,
		ResourceType: store.LimitResourceTypeLLMUnits,
		Unit:         store.LimitUnitQuotaMillis,
		System:       true,
	})
	require.NoError(t, err)
	legacyDef, err := cs.CreateLimitDefinition(ctx, &store.LimitDefinition{
		Name:         store.LimitLLMTokensPerGroupDay,
		ResourceType: store.LimitResourceTypeLLMTokens,
		Unit:         store.LimitUnitTokens,
		System:       true,
	})
	require.NoError(t, err)

	sam := &store.User{ID: uuid.New().String(), Email: "sam-wg@example.com", DisplayName: "Sam", Role: store.UserRoleMember, Status: "active"}
	nested := &store.User{ID: uuid.New().String(), Email: "nested-wg@example.com", DisplayName: "Nested", Role: store.UserRoleMember, Status: "active"}
	require.NoError(t, cs.CreateUser(ctx, sam))
	require.NoError(t, cs.CreateUser(ctx, nested))

	research := &store.Group{ID: uuid.New().String(), Name: "Research", Slug: "research-" + uuid.New().String()[:8], GroupType: store.GroupTypeExplicit}
	researchSub := &store.Group{ID: uuid.New().String(), Name: "ResearchSub", Slug: "research-sub-" + uuid.New().String()[:8], GroupType: store.GroupTypeExplicit}
	legacyOnly := &store.Group{ID: uuid.New().String(), Name: "LegacyOnly", Slug: "legacy-only-" + uuid.New().String()[:8], GroupType: store.GroupTypeExplicit}
	require.NoError(t, cs.CreateGroup(ctx, research))
	require.NoError(t, cs.CreateGroup(ctx, researchSub))
	require.NoError(t, cs.CreateGroup(ctx, legacyOnly))

	// Research contains ResearchSub.
	require.NoError(t, cs.AddGroupMember(ctx, &store.GroupMember{
		GroupID: research.ID, MemberType: store.GroupMemberTypeGroup, MemberID: researchSub.ID, Role: store.GroupMemberRoleMember,
	}))
	// Sam is in Research directly AND via ResearchSub, plus LegacyOnly.
	require.NoError(t, cs.AddGroupMember(ctx, &store.GroupMember{
		GroupID: research.ID, MemberType: store.GroupMemberTypeUser, MemberID: sam.ID, Role: store.GroupMemberRoleMember,
	}))
	require.NoError(t, cs.AddGroupMember(ctx, &store.GroupMember{
		GroupID: researchSub.ID, MemberType: store.GroupMemberTypeUser, MemberID: sam.ID, Role: store.GroupMemberRoleMember,
	}))
	require.NoError(t, cs.AddGroupMember(ctx, &store.GroupMember{
		GroupID: legacyOnly.ID, MemberType: store.GroupMemberTypeUser, MemberID: sam.ID, Role: store.GroupMemberRoleMember,
	}))
	// Nested is in Research ONLY via ResearchSub.
	require.NoError(t, cs.AddGroupMember(ctx, &store.GroupMember{
		GroupID: researchSub.ID, MemberType: store.GroupMemberTypeUser, MemberID: nested.ID, Role: store.GroupMemberRoleMember,
	}))

	// Give Research a positive weighted binding; give LegacyOnly a legacy raw-token binding only.
	_, err = cs.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		ID:                uuid.New().String(),
		LimitDefinitionID: weightedDef.ID,
		SubjectType:       store.EntitlementSubjectGroup,
		SubjectID:         research.ID,
		ScopeType:         store.QuotaScopeSystem,
		Value:             100_000,
		CreatedAt:         now,
		UpdatedAt:         now,
	})
	require.NoError(t, err)
	_, err = cs.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		ID:                uuid.New().String(),
		LimitDefinitionID: legacyDef.ID,
		SubjectType:       store.EntitlementSubjectGroup,
		SubjectID:         legacyOnly.ID,
		ScopeType:         store.QuotaScopeSystem,
		Value:             500_000,
		CreatedAt:         now,
		UpdatedAt:         now,
	})
	require.NoError(t, err)

	resolver := NewWeightedGroupResolver(cs)
	curNow := now
	resolver.SetNowFunc(func() time.Time { return curNow })

	got, err := resolver.ResolveForUsers(ctx, []string{sam.ID, nested.ID})
	require.NoError(t, err)
	assert.Equal(t, []string{research.ID}, got[sam.ID], "Sam must resolve Research once and exclude legacy-only groups")
	assert.Equal(t, []string{research.ID}, got[nested.ID], "Nested user must resolve Research via ResearchSub")

	// Add a second weighted group (Design) and verify cache serves stale until invalidated.
	design := &store.Group{ID: uuid.New().String(), Name: "Design", Slug: "design-" + uuid.New().String()[:8], GroupType: store.GroupTypeExplicit}
	require.NoError(t, cs.CreateGroup(ctx, design))
	require.NoError(t, cs.AddGroupMember(ctx, &store.GroupMember{
		GroupID: design.ID, MemberType: store.GroupMemberTypeUser, MemberID: sam.ID, Role: store.GroupMemberRoleMember,
	}))
	_, err = cs.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		ID:                uuid.New().String(),
		LimitDefinitionID: weightedDef.ID,
		SubjectType:       store.EntitlementSubjectGroup,
		SubjectID:         design.ID,
		ScopeType:         store.QuotaScopeSystem,
		Value:             80_000,
		CreatedAt:         now,
		UpdatedAt:         now,
	})
	require.NoError(t, err)

	// Still cached before invalidation.
	cached, err := resolver.ResolveForUser(ctx, sam.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{research.ID}, cached)

	// After InvalidateAll, Sam sees both Research and Design (sorted).
	resolver.InvalidateAll()
	fresh, err := resolver.ResolveForUser(ctx, sam.ID)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{research.ID, design.ID}, fresh)

	// Remove Sam from Design and verify InvalidateUser evicts only Sam.
	require.NoError(t, cs.RemoveGroupMember(ctx, design.ID, store.GroupMemberTypeUser, sam.ID))
	resolver.InvalidateUser(sam.ID)
	afterLeave, err := resolver.ResolveForUser(ctx, sam.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{research.ID}, afterLeave)

	// Error counter increments cleanly.
	assert.Equal(t, int64(0), resolver.ResolveErrorCount())
	resolver.RecordResolveError(ctx)
	assert.Equal(t, int64(1), resolver.ResolveErrorCount())
}

func TestValidateOperationalQuotaBindingShape(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	explicitGrp := &store.Group{ID: uuid.New().String(), Name: "Explicit", Slug: "exp-" + uuid.New().String()[:8], GroupType: store.GroupTypeExplicit}
	agentGrp := &store.Group{ID: uuid.New().String(), Name: "Agents", Slug: "ag-" + uuid.New().String()[:8], GroupType: store.GroupTypeProjectAgents}
	require.NoError(t, cs.CreateGroup(ctx, explicitGrp))
	require.NoError(t, cs.CreateGroup(ctx, agentGrp))

	// Valid pairings.
	assert.NoError(t, ValidateOperationalQuotaBindingShape(ctx, cs, store.LimitLLMUnitsPerAgentWeek, store.EntitlementSubjectSystemDefault, "", store.QuotaScopeSystem, ""))
	assert.NoError(t, ValidateOperationalQuotaBindingShape(ctx, cs, store.LimitLLMUnitsPerAgentWeek, store.EntitlementSubjectSystemDefault, "", store.QuotaScopeProject, "proj-1"))
	assert.NoError(t, ValidateOperationalQuotaBindingShape(ctx, cs, store.LimitLLMUnitsPerUserWeek, store.EntitlementSubjectUser, "u-1", store.QuotaScopeSystem, ""))
	assert.NoError(t, ValidateOperationalQuotaBindingShape(ctx, cs, store.LimitLLMUnitsPerUserWeek, store.EntitlementSubjectGroup, explicitGrp.ID, store.QuotaScopeSystem, ""))
	assert.NoError(t, ValidateOperationalQuotaBindingShape(ctx, cs, store.LimitLLMUnitsPerUserProjectWeek, store.EntitlementSubjectUser, "u-1", store.QuotaScopeProject, "proj-1"))
	assert.NoError(t, ValidateOperationalQuotaBindingShape(ctx, cs, store.LimitLLMUnitsPerProjectWeek, store.EntitlementSubjectSystemDefault, "", store.QuotaScopeProject, "proj-1"))
	assert.NoError(t, ValidateOperationalQuotaBindingShape(ctx, cs, store.LimitLLMUnitsPerGroupWeek, store.EntitlementSubjectGroup, explicitGrp.ID, store.QuotaScopeSystem, ""))
	assert.NoError(t, ValidateOperationalQuotaBindingShape(ctx, cs, store.LimitLLMUnitsPerGroupWeek, store.EntitlementSubjectGroup, explicitGrp.ID, store.QuotaScopeProject, "proj-1"))

	// Invalid pairings.
	assert.ErrorIs(t, ValidateOperationalQuotaBindingShape(ctx, cs, store.LimitLLMUnitsPerAgentWeek, store.EntitlementSubjectUser, "u-1", store.QuotaScopeSystem, ""), store.ErrInvalidInput)
	assert.ErrorIs(t, ValidateOperationalQuotaBindingShape(ctx, cs, store.LimitLLMUnitsPerUserWeek, store.EntitlementSubjectUser, "u-1", store.QuotaScopeProject, "proj-1"), store.ErrInvalidInput)
	assert.ErrorIs(t, ValidateOperationalQuotaBindingShape(ctx, cs, store.LimitLLMUnitsPerProjectWeek, store.EntitlementSubjectUser, "u-1", store.QuotaScopeProject, "proj-1"), store.ErrInvalidInput)
	assert.ErrorIs(t, ValidateOperationalQuotaBindingShape(ctx, cs, store.LimitLLMUnitsPerGroupWeek, store.EntitlementSubjectSystemDefault, "", store.QuotaScopeSystem, ""), store.ErrInvalidInput)
	assert.ErrorIs(t, ValidateOperationalQuotaBindingShape(ctx, cs, store.LimitLLMUnitsPerGroupWeek, store.EntitlementSubjectGroup, agentGrp.ID, store.QuotaScopeSystem, ""), store.ErrInvalidInput)
	assert.ErrorIs(t, ValidateOperationalQuotaBindingShape(ctx, cs, store.LimitLLMUnitsPerGroupWeek, store.EntitlementSubjectGroup, uuid.New().String(), store.QuotaScopeSystem, ""), store.ErrInvalidInput)
}

type invalidatingBindingStore struct {
	store.Store
	onListBindings func()
	triggered      bool
}

func (s *invalidatingBindingStore) ListEntitlementBindings(ctx context.Context, limitDefinitionID string) ([]*store.EntitlementBinding, error) {
	bindings, err := s.Store.ListEntitlementBindings(ctx, limitDefinitionID)
	if !s.triggered && s.onListBindings != nil {
		s.triggered = true
		s.onListBindings()
	}
	return bindings, err
}

func TestWeightedGroupResolver_ConcurrentInvalidateAllDoesNotCacheStale(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	now := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	weightedDef, err := cs.CreateLimitDefinition(ctx, &store.LimitDefinition{
		Name:         store.LimitLLMUnitsPerGroupWeek,
		ResourceType: store.LimitResourceTypeLLMUnits,
		Unit:         store.LimitUnitQuotaMillis,
		System:       true,
	})
	require.NoError(t, err)

	user := &store.User{ID: uuid.New().String(), Email: "gen-wg@example.com", DisplayName: "Gen", Role: store.UserRoleMember, Status: "active"}
	require.NoError(t, cs.CreateUser(ctx, user))
	g1 := &store.Group{ID: uuid.New().String(), Name: "G1", Slug: "g1-" + uuid.New().String()[:8], GroupType: store.GroupTypeExplicit}
	g2 := &store.Group{ID: uuid.New().String(), Name: "G2", Slug: "g2-" + uuid.New().String()[:8], GroupType: store.GroupTypeExplicit}
	require.NoError(t, cs.CreateGroup(ctx, g1))
	require.NoError(t, cs.CreateGroup(ctx, g2))
	require.NoError(t, cs.AddGroupMember(ctx, &store.GroupMember{GroupID: g1.ID, MemberType: store.GroupMemberTypeUser, MemberID: user.ID, Role: store.GroupMemberRoleMember}))
	require.NoError(t, cs.AddGroupMember(ctx, &store.GroupMember{GroupID: g2.ID, MemberType: store.GroupMemberTypeUser, MemberID: user.ID, Role: store.GroupMemberRoleMember}))

	_, err = cs.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		LimitDefinitionID: weightedDef.ID,
		SubjectType:       store.EntitlementSubjectGroup,
		SubjectID:         g1.ID,
		ScopeType:         store.QuotaScopeSystem,
		Value:             100_000,
		CreatedAt:         now,
		UpdatedAt:         now,
	})
	require.NoError(t, err)

	var resolver *WeightedGroupResolver
	wrapped := &invalidatingBindingStore{
		Store: cs,
		onListBindings: func() {
			// Simulate a concurrent binding creation + InvalidateAll() arriving
			// while the first activeWeightedGroups DB load is still in flight.
			_, bErr := cs.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
				LimitDefinitionID: weightedDef.ID,
				SubjectType:       store.EntitlementSubjectGroup,
				SubjectID:         g2.ID,
				ScopeType:         store.QuotaScopeSystem,
				Value:             80_000,
				CreatedAt:         now,
				UpdatedAt:         now,
			})
			require.NoError(t, bErr)
			resolver.InvalidateAll()
		},
	}
	resolver = NewWeightedGroupResolver(wrapped)
	resolver.SetNowFunc(func() time.Time { return now })

	// First call returns its in-flight snapshot (g1 only) but must NOT populate
	// the cache because generation advanced during the unlocked DB read.
	first, err := resolver.ResolveForUser(ctx, user.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{g1.ID}, first)

	// Next call at the exact same timestamp must reload fresh data (both g1 and g2)
	// rather than serving the stale pre-invalidation snapshot until TTL expiry.
	second, err := resolver.ResolveForUser(ctx, user.ID)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{g1.ID, g2.ID}, second)
}
