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

package storetest

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// missingID returns a syntactically valid identifier that is guaranteed not to
// exist in a freshly created store. It is a UUID so backends that parse IDs
// (e.g. the Ent adapter) accept it and report ErrNotFound rather than a parse
// error.
func missingID() string {
	return uuid.NewString()
}

// RunStoreSuite runs the full CRUD-parity suite for every currently supported
// domain against stores produced by factory. As new domains are ported to the
// shared store interface, add their Domain descriptor here and they are covered
// automatically across all backends.
func RunStoreSuite(t *testing.T, factory Factory) {
	t.Helper()
	RunDomain(t, factory, GroupDomain())
	// PolicyDomain removed — R-5: PolicyStore interface deleted.
	RunDomain(t, factory, GCPServiceAccountDomain())
	RunDomain(t, factory, SubscriptionTemplateDomain())
	RunDomain(t, factory, NotificationSubscriptionDomain())
	RunDomain(t, factory, ProjectDomain())
	RunDomain(t, factory, RuntimeBrokerDomain())
	RunDomain(t, factory, BrokerSecretDomain())
	RunDomain(t, factory, BrokerJoinTokenDomain())
	RunDomain(t, factory, TemplateDomain())
	RunDomain(t, factory, HarnessConfigDomain())
	RunDomain(t, factory, SecretDomain())
	RunDomain(t, factory, EnvVarDomain())
	RunDomain(t, factory, AgentDomain())
	RunDomain(t, factory, UserDomain())
	RunDomain(t, factory, AllowListDomain())
	RunDomain(t, factory, InviteCodeDomain())

	// Agent optimistic locking is not expressible through the generic CRUD
	// categories, so it gets a dedicated backend-agnostic check.
	t.Run("agent/OptimisticLock", func(t *testing.T) { runAgentOptimisticLock(t, factory) })

	// Group-membership cleanup (ptone/scion#2769) is likewise not a CRUD
	// category; see GroupMembershipCleanupConformance.
	t.Run("group/MembershipCleanup", func(t *testing.T) { GroupMembershipCleanupConformance(t, factory) })
}

func listFrom[T any](items []T, err error) (*store.ListResult[T], error) {
	if err != nil {
		return nil, err
	}
	return &store.ListResult[T]{Items: items, TotalCount: len(items)}, nil
}

// GroupDomain describes the group entity for the CRUD-parity oracle.
func GroupDomain() Domain[store.Group] {
	return Domain[store.Group]{
		Name: "group",
		Make: func(seq int) *store.Group {
			id := uuid.NewString()
			return &store.Group{
				ID:          id,
				Name:        fmt.Sprintf("Group %d", seq),
				Slug:        fmt.Sprintf("group-%d-%s", seq, id[:8]),
				Description: fmt.Sprintf("description %d", seq),
				GroupType:   store.GroupTypeExplicit,
				Labels:      map[string]string{"seq": fmt.Sprintf("%d", seq)},
			}
		},
		GetID: func(g *store.Group) string { return g.ID },
		Create: func(ctx context.Context, s store.Store, g *store.Group) error {
			return s.CreateGroup(ctx, g)
		},
		Get: func(ctx context.Context, s store.Store, id string) (*store.Group, error) {
			return s.GetGroup(ctx, id)
		},
		List: func(ctx context.Context, s store.Store, opts store.ListOptions) (*store.ListResult[store.Group], error) {
			return s.ListGroups(ctx, store.GroupFilter{}, opts)
		},
		VerifyEqual: func(t *testing.T, want, got *store.Group) {
			assert.Equal(t, want.ID, got.ID)
			assert.Equal(t, want.Name, got.Name)
			assert.Equal(t, want.Slug, got.Slug)
			assert.Equal(t, want.Description, got.Description)
			assert.Equal(t, store.GroupTypeExplicit, got.GroupType)
			assert.False(t, got.Created.IsZero(), "Created timestamp should be set")
		},
		Mutate: func(g *store.Group) {
			g.Name = "Renamed " + g.Name
			g.Description = "updated description"
		},
		Update: func(ctx context.Context, s store.Store, g *store.Group) error {
			return s.UpdateGroup(ctx, g)
		},
		VerifyMutated: func(t *testing.T, got *store.Group) {
			assert.Contains(t, got.Name, "Renamed ")
			assert.Equal(t, "updated description", got.Description)
		},
		Delete: func(ctx context.Context, s store.Store, id string) error {
			return s.DeleteGroup(ctx, id)
		},
		// Groups are hard-deleted (no SoftDelete spec).
		Filters: []FilterCase[store.Group]{
			{
				Name: "ByGroupType",
				Seed: func(t *testing.T, ctx context.Context, s store.Store) {
					require.NoError(t, s.CreateGroup(ctx, &store.Group{
						ID: uuid.NewString(), Name: "Explicit", Slug: "explicit-" + uuid.NewString()[:8],
						GroupType: store.GroupTypeExplicit,
					}))
					require.NoError(t, s.CreateGroup(ctx, &store.Group{
						ID: uuid.NewString(), Name: "Project Agents", Slug: "project-agents-" + uuid.NewString()[:8],
						GroupType: store.GroupTypeProjectAgents,
					}))
				},
				List: func(ctx context.Context, s store.Store) (*store.ListResult[store.Group], error) {
					return s.ListGroups(ctx, store.GroupFilter{GroupType: store.GroupTypeExplicit}, store.ListOptions{})
				},
				WantCount: 1,
			},
		},
	}
}

// PolicyDomain removed — R-5 CO1 cutover: PolicyStore interface deleted.
// Ent schema retained per brief constraint (schema migration out of scope).

// GCPServiceAccountDomain describes the GCP service account entity for the
// CRUD-parity oracle. The store's List methods are unpaginated, so the generic
// List (pagination) category is omitted and listing is exercised via filters.
func GCPServiceAccountDomain() Domain[store.GCPServiceAccount] {
	return Domain[store.GCPServiceAccount]{
		Name: "gcp_service_account",
		Make: func(seq int) *store.GCPServiceAccount {
			id := uuid.NewString()
			return &store.GCPServiceAccount{
				ID:            id,
				Scope:         "project",
				ScopeID:       uuid.NewString(),
				Email:         fmt.Sprintf("sa-%d-%s@proj.iam.gserviceaccount.com", seq, id[:8]),
				ProjectID:     uuid.NewString(),
				DisplayName:   fmt.Sprintf("SA %d", seq),
				DefaultScopes: []string{"https://www.googleapis.com/auth/cloud-platform"},
				CreatedBy:     "tester",
			}
		},
		GetID: func(sa *store.GCPServiceAccount) string { return sa.ID },
		Create: func(ctx context.Context, s store.Store, sa *store.GCPServiceAccount) error {
			return s.CreateGCPServiceAccount(ctx, sa)
		},
		Get: func(ctx context.Context, s store.Store, id string) (*store.GCPServiceAccount, error) {
			return s.GetGCPServiceAccount(ctx, id)
		},
		VerifyEqual: func(t *testing.T, want, got *store.GCPServiceAccount) {
			assert.Equal(t, want.ID, got.ID)
			assert.Equal(t, want.Email, got.Email)
			assert.Equal(t, want.Scope, got.Scope)
			assert.Equal(t, want.ScopeID, got.ScopeID)
			assert.Equal(t, want.DefaultScopes, got.DefaultScopes)
			assert.False(t, got.CreatedAt.IsZero(), "CreatedAt should be set")
		},
		Mutate: func(sa *store.GCPServiceAccount) {
			sa.DisplayName = "Renamed " + sa.DisplayName
			sa.Verified = true
		},
		Update: func(ctx context.Context, s store.Store, sa *store.GCPServiceAccount) error {
			return s.UpdateGCPServiceAccount(ctx, sa)
		},
		VerifyMutated: func(t *testing.T, got *store.GCPServiceAccount) {
			assert.Contains(t, got.DisplayName, "Renamed ")
			assert.True(t, got.Verified)
			// Mutate flips only the bool, so this pins the coherence invariant
			// as a cross-store contract: no implementation may persist
			// Verified=true beside a status that says otherwise.
			assert.Equal(t, store.GCPVerificationVerified, got.VerificationStatus)
			assert.Empty(t, got.VerificationError)
		},
		Delete: func(ctx context.Context, s store.Store, id string) error {
			return s.DeleteGCPServiceAccount(ctx, id)
		},
		// GCP service accounts are hard-deleted (no SoftDelete spec).
		Filters: []FilterCase[store.GCPServiceAccount]{
			{
				Name: "ByManaged",
				Seed: func(t *testing.T, ctx context.Context, s store.Store) {
					require.NoError(t, s.CreateGCPServiceAccount(ctx, &store.GCPServiceAccount{
						ID: uuid.NewString(), Scope: "project", ScopeID: uuid.NewString(),
						Email:     "managed-" + uuid.NewString()[:8] + "@p.iam.gserviceaccount.com",
						ProjectID: uuid.NewString(), Managed: true, CreatedBy: "t",
					}))
					require.NoError(t, s.CreateGCPServiceAccount(ctx, &store.GCPServiceAccount{
						ID: uuid.NewString(), Scope: "project", ScopeID: uuid.NewString(),
						Email:     "byosa-" + uuid.NewString()[:8] + "@p.iam.gserviceaccount.com",
						ProjectID: uuid.NewString(), Managed: false, CreatedBy: "t",
					}))
				},
				List: func(ctx context.Context, s store.Store) (*store.ListResult[store.GCPServiceAccount], error) {
					managed := true
					return listFrom(s.ListGCPServiceAccounts(ctx, store.GCPServiceAccountFilter{Managed: &managed}))
				},
				WantCount: 1,
			},
			{
				Name: "ByEmailFold",
				Seed: func(t *testing.T, ctx context.Context, s store.Store) {
					require.NoError(t, s.CreateGCPServiceAccount(ctx, &store.GCPServiceAccount{
						ID: uuid.NewString(), Scope: "project", ScopeID: uuid.NewString(),
						Email: "Fold-Case@p.iam.gserviceaccount.com", ProjectID: uuid.NewString(), CreatedBy: "t",
					}))
					require.NoError(t, s.CreateGCPServiceAccount(ctx, &store.GCPServiceAccount{
						ID: uuid.NewString(), Scope: "project", ScopeID: uuid.NewString(),
						Email: "other-case@p.iam.gserviceaccount.com", ProjectID: uuid.NewString(), CreatedBy: "t",
					}))
				},
				List: func(ctx context.Context, s store.Store) (*store.ListResult[store.GCPServiceAccount], error) {
					return listFrom(s.ListGCPServiceAccounts(ctx, store.GCPServiceAccountFilter{
						EmailFold: "fold-case@P.iam.gserviceaccount.com",
					}))
				},
				// Only the account whose email differs in letter case.
				WantCount: 1,
			},
			// The next three pin IncludeHubScoped as one query with OR
			// semantics, at the store boundary where every implementation has
			// to honour it. Each seeds the same three accounts -- one in the
			// target project, one in a different project, one hub-scoped --
			// and differs only in the filter, so the counts describe the
			// predicate rather than the fixture.
			{
				Name: "ByProjectScope_ExcludesHubByDefault",
				Seed: seedGCPScopeMix,
				List: func(ctx context.Context, s store.Store) (*store.ListResult[store.GCPServiceAccount], error) {
					return listFrom(s.ListGCPServiceAccounts(ctx, store.GCPServiceAccountFilter{
						Scope: store.ScopeProject, ScopeID: gcpScopeMixProjectID,
					}))
				},
				// Only the target project's account. The default must stay
				// project-only: management views list what they can edit, and
				// widening it silently would change a live endpoint.
				WantCount: 1,
			},
			{
				Name: "IncludeHubScoped_UnionsHubWithProject",
				Seed: seedGCPScopeMix,
				List: func(ctx context.Context, s store.Store) (*store.ListResult[store.GCPServiceAccount], error) {
					return listFrom(s.ListGCPServiceAccounts(ctx, store.GCPServiceAccountFilter{
						Scope: store.ScopeProject, ScopeID: gcpScopeMixProjectID,
						IncludeHubScoped: true,
					}))
				},
				// Target project + hub. Two, not three: the union must not
				// reach the other project's account. A filter that degraded
				// into "ignore the scope terms" would return three here, which
				// is the failure this count is chosen to catch.
				WantCount: 2,
			},
			{
				Name: "IncludeHubScoped_StillAndsOtherTerms",
				Seed: seedGCPScopeMix,
				List: func(ctx context.Context, s store.Store) (*store.ListResult[store.GCPServiceAccount], error) {
					managed := true
					return listFrom(s.ListGCPServiceAccounts(ctx, store.GCPServiceAccountFilter{
						Scope: store.ScopeProject, ScopeID: gcpScopeMixProjectID,
						IncludeHubScoped: true, Managed: &managed,
					}))
				},
				// Only the hub account is managed in the fixture, so the OR
				// widening has to sit *inside* the AND with Managed. Building
				// it as a top-level OR alongside the other predicates would
				// return every hub account regardless of Managed, and this
				// case would see two.
				WantCount: 1,
			},
		},
	}
}

// gcpScopeMixProjectID is the project the scope-union filter cases target. It
// is a fixed value rather than a fresh UUID so the Seed and List halves of a
// FilterCase, which do not share a scope, can agree on it.
const gcpScopeMixProjectID = "proj-scope-mix-target"

// seedGCPScopeMix creates one SA in the target project, one in a different
// project, and one hub-scoped. The middle one is the discriminator: it is what
// separates a correct union from a filter that has stopped filtering.
func seedGCPScopeMix(t *testing.T, ctx context.Context, s store.Store) {
	t.Helper()
	mk := func(scope, scopeID, prefix string, managed bool) {
		require.NoError(t, s.CreateGCPServiceAccount(ctx, &store.GCPServiceAccount{
			ID: uuid.NewString(), Scope: scope, ScopeID: scopeID,
			Email:     prefix + "-" + uuid.NewString()[:8] + "@p.iam.gserviceaccount.com",
			ProjectID: uuid.NewString(), Managed: managed, CreatedBy: "t",
		}))
	}
	mk(store.ScopeProject, gcpScopeMixProjectID, "in-target", false)
	mk(store.ScopeProject, "proj-scope-mix-other", "in-other", false)
	mk(store.ScopeHub, "hub-instance-scope-mix", "hub-wide", true)
}

// SubscriptionTemplateDomain describes the subscription template entity for the
// CRUD-parity oracle. Templates have no update method and an unpaginated list,
// so only Create/Read/Delete plus a filter scenario are exercised.
func SubscriptionTemplateDomain() Domain[store.SubscriptionTemplate] {
	return Domain[store.SubscriptionTemplate]{
		Name: "subscription_template",
		Make: func(seq int) *store.SubscriptionTemplate {
			id := uuid.NewString()
			return &store.SubscriptionTemplate{
				ID:                id,
				Name:              fmt.Sprintf("template-%d-%s", seq, id[:8]),
				Scope:             "project",
				TriggerActivities: []string{"COMPLETED", "FAILED"},
				CreatedBy:         "tester",
			}
		},
		GetID: func(tmpl *store.SubscriptionTemplate) string { return tmpl.ID },
		Create: func(ctx context.Context, s store.Store, tmpl *store.SubscriptionTemplate) error {
			return s.CreateSubscriptionTemplate(ctx, tmpl)
		},
		Get: func(ctx context.Context, s store.Store, id string) (*store.SubscriptionTemplate, error) {
			return s.GetSubscriptionTemplate(ctx, id)
		},
		VerifyEqual: func(t *testing.T, want, got *store.SubscriptionTemplate) {
			assert.Equal(t, want.ID, got.ID)
			assert.Equal(t, want.Name, got.Name)
			assert.Equal(t, want.Scope, got.Scope)
			assert.Equal(t, want.TriggerActivities, got.TriggerActivities)
		},
		Delete: func(ctx context.Context, s store.Store, id string) error {
			return s.DeleteSubscriptionTemplate(ctx, id)
		},
		// Templates are hard-deleted (no SoftDelete spec).
		Filters: []FilterCase[store.SubscriptionTemplate]{
			{
				Name: "GlobalOnly",
				Seed: func(t *testing.T, ctx context.Context, s store.Store) {
					require.NoError(t, s.CreateSubscriptionTemplate(ctx, &store.SubscriptionTemplate{
						ID: uuid.NewString(), Name: "global-" + uuid.NewString()[:8],
						Scope: "project", TriggerActivities: []string{"COMPLETED"}, CreatedBy: "t",
					}))
					require.NoError(t, s.CreateSubscriptionTemplate(ctx, &store.SubscriptionTemplate{
						ID: uuid.NewString(), Name: "scoped-" + uuid.NewString()[:8],
						Scope: "project", TriggerActivities: []string{"FAILED"},
						ProjectID: uuid.NewString(), CreatedBy: "t",
					}))
				},
				List: func(ctx context.Context, s store.Store) (*store.ListResult[store.SubscriptionTemplate], error) {
					return listFrom(s.ListSubscriptionTemplates(ctx, ""))
				},
				WantCount: 1,
			},
		},
	}
}

// NotificationSubscriptionDomain describes the notification subscription entity
// for the CRUD-parity oracle. Project-scoped subscriptions are used so the
// fixtures do not depend on a pre-existing agent (agent-scoped subscriptions
// carry a foreign key to agents). The store's list methods are unpaginated, so
// the generic pagination category is omitted.
func NotificationSubscriptionDomain() Domain[store.NotificationSubscription] {
	return Domain[store.NotificationSubscription]{
		Name: "notification_subscription",
		Make: func(seq int) *store.NotificationSubscription {
			return &store.NotificationSubscription{
				ID:                uuid.NewString(),
				Scope:             store.SubscriptionScopeProject,
				SubscriberType:    "user",
				SubscriberID:      fmt.Sprintf("user-%d", seq),
				ProjectID:         uuid.NewString(),
				TriggerActivities: []string{"COMPLETED"},
				CreatedBy:         "tester",
			}
		},
		GetID: func(sub *store.NotificationSubscription) string { return sub.ID },
		Create: func(ctx context.Context, s store.Store, sub *store.NotificationSubscription) error {
			return s.CreateNotificationSubscription(ctx, sub)
		},
		Get: func(ctx context.Context, s store.Store, id string) (*store.NotificationSubscription, error) {
			return s.GetNotificationSubscription(ctx, id)
		},
		VerifyEqual: func(t *testing.T, want, got *store.NotificationSubscription) {
			assert.Equal(t, want.ID, got.ID)
			assert.Equal(t, want.Scope, got.Scope)
			assert.Equal(t, want.SubscriberID, got.SubscriberID)
			assert.Equal(t, want.TriggerActivities, got.TriggerActivities)
			assert.False(t, got.CreatedAt.IsZero(), "CreatedAt should be set")
		},
		Mutate: func(sub *store.NotificationSubscription) {
			sub.TriggerActivities = []string{"COMPLETED", "FAILED"}
		},
		Update: func(ctx context.Context, s store.Store, sub *store.NotificationSubscription) error {
			return s.UpdateNotificationSubscriptionTriggers(ctx, sub.ID, sub.TriggerActivities)
		},
		VerifyMutated: func(t *testing.T, got *store.NotificationSubscription) {
			assert.Equal(t, []string{"COMPLETED", "FAILED"}, got.TriggerActivities)
		},
		Delete: func(ctx context.Context, s store.Store, id string) error {
			return s.DeleteNotificationSubscription(ctx, id)
		},
		// Notification subscriptions are hard-deleted (no SoftDelete spec).
		Filters: []FilterCase[store.NotificationSubscription]{
			{
				Name: "ByProjectScope",
				Seed: func(t *testing.T, ctx context.Context, s store.Store) {
					projectID := uuid.NewString()
					require.NoError(t, s.CreateNotificationSubscription(ctx, &store.NotificationSubscription{
						ID: uuid.NewString(), Scope: store.SubscriptionScopeProject,
						SubscriberType: "user", SubscriberID: "u1", ProjectID: projectID,
						TriggerActivities: []string{"COMPLETED"}, CreatedBy: "t",
					}))
					require.NoError(t, s.CreateNotificationSubscription(ctx, &store.NotificationSubscription{
						ID: uuid.NewString(), Scope: store.SubscriptionScopeProject,
						SubscriberType: "user", SubscriberID: "u2", ProjectID: projectID,
						TriggerActivities: []string{"FAILED"}, CreatedBy: "t",
					}))
				},
				List: func(ctx context.Context, s store.Store) (*store.ListResult[store.NotificationSubscription], error) {
					// Both seeded subscriptions are project-scoped under distinct
					// projects; query project scope for the first project only.
					all, err := s.GetSubscriptionsForSubscriber(ctx, "user", "u1")
					return listFrom(all, err)
				},
				WantCount: 1,
			},
		},
	}
}

// agentDomainProjectID is the project every agent oracle entity references. It
// is seeded by AgentDomain.Prepare so the required project foreign key resolves
// across backends.
const agentDomainProjectID = "30000000-0000-0000-0000-0000000000d1"

// seedAgentProject creates the shared project agents reference. It is called
// once per fresh store before the agent categories run.
func seedAgentProject(t *testing.T, ctx context.Context, s store.Store) {
	t.Helper()
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID:   agentDomainProjectID,
		Name: "agent-oracle-project",
		Slug: "agent-oracle-" + agentDomainProjectID[:8],
	}))
}

// requestedOwnerFilterTestOwnerID is a fixed UUID shared between the
// ByRequestedOwnerID filter case's Seed and List closures below — owner_id is
// a UUID column, so it must be a real UUID rather than an arbitrary label.
const requestedOwnerFilterTestOwnerID = "e0000000-0000-0000-0000-0000000000e1"

// gcpSAFilterTestID is the registered service account id the
// ByGCPServiceAccountID filter case seeds and filters on.
const gcpSAFilterTestID = "e0000000-0000-0000-0000-0000000000f4"

// createdByFilterTestCreatorID is the created_by value the ByCreatedBy
// filter case seeds and queries (created_by is a UUID column).
const createdByFilterTestCreatorID = "e0000000-0000-0000-0000-0000000000e2"

// newOracleAgent builds a minimal valid agent referencing the seeded project.
func newOracleAgent(slug string) *store.Agent {
	id := uuid.NewString()
	return &store.Agent{
		ID:        id,
		Slug:      slug + "-" + id[:8],
		Name:      slug,
		Template:  "default",
		ProjectID: agentDomainProjectID,
		Phase:     "running",
	}
}

// softDeleteAgentAt marks agent id as soft-deleted at at via UpdateAgentDeletion.
func softDeleteAgentAt(t *testing.T, ctx context.Context, s store.AgentStore, id string, at time.Time) {
	t.Helper()
	n, err := s.UpdateAgentDeletion(ctx, id, store.DeletionPredicate{}, store.DeletionFields{DeletedAt: &at})
	require.NoError(t, err)
	require.Equal(t, 1, n)
}

// seedLiveAndDeleted inserts one live agent and one soft-deleted agent.
func seedLiveAndDeleted(t *testing.T, ctx context.Context, s store.Store) {
	t.Helper()
	live := newOracleAgent("live")
	require.NoError(t, s.CreateAgent(ctx, live))

	gone := newOracleAgent("gone")
	require.NoError(t, s.CreateAgent(ctx, gone))
	softDeleteAgentAt(t, ctx, s, gone.ID, time.Now())
}

// AgentDomain describes the agent entity for the CRUD-parity oracle. Beyond the
// standard categories it covers the agent-specific behaviors that must hold
// identically across backends: the ancestry membership filter, soft-delete
// exclusion, and (via runAgentOptimisticLock) state_version conflict handling.
func AgentDomain() Domain[store.Agent] {
	return Domain[store.Agent]{
		Name: "agent",
		Prepare: func(t *testing.T, ctx context.Context, s store.Store) {
			seedAgentProject(t, ctx, s)
		},
		Make: func(seq int) *store.Agent {
			id := uuid.NewString()
			return &store.Agent{
				ID:        id,
				Slug:      fmt.Sprintf("agent-%d-%s", seq, id[:8]),
				Name:      fmt.Sprintf("Agent %d", seq),
				Template:  "default",
				ProjectID: agentDomainProjectID,
				Phase:     "running",
				Activity:  "thinking",
				Labels:    map[string]string{"seq": fmt.Sprintf("%d", seq)},
			}
		},
		GetID: func(a *store.Agent) string { return a.ID },
		Create: func(ctx context.Context, s store.Store, a *store.Agent) error {
			return s.CreateAgent(ctx, a)
		},
		Get: func(ctx context.Context, s store.Store, id string) (*store.Agent, error) {
			return s.GetAgent(ctx, id)
		},
		List: func(ctx context.Context, s store.Store, opts store.ListOptions) (*store.ListResult[store.Agent], error) {
			return s.ListAgents(ctx, store.AgentFilter{}, opts)
		},
		VerifyEqual: func(t *testing.T, want, got *store.Agent) {
			assert.Equal(t, want.ID, got.ID)
			assert.Equal(t, want.Slug, got.Slug)
			assert.Equal(t, want.Name, got.Name)
			assert.Equal(t, want.ProjectID, got.ProjectID)
			assert.Equal(t, want.Phase, got.Phase)
			assert.Equal(t, int64(1), got.StateVersion, "CreateAgent should initialize state_version to 1")
			assert.False(t, got.Created.IsZero(), "Created timestamp should be set")
		},
		Mutate: func(a *store.Agent) {
			a.Name = "Renamed " + a.Name
			a.Image = "updated:image"
			a.Phase = "stopped" // ignored by UpdateAgent (ptone/scion#9919)
		},
		Update: func(ctx context.Context, s store.Store, a *store.Agent) error {
			return s.UpdateAgent(ctx, a)
		},
		VerifyMutated: func(t *testing.T, got *store.Agent) {
			assert.Contains(t, got.Name, "Renamed ")
			assert.Equal(t, "updated:image", got.Image)
			assert.Equal(t, "running", got.Phase, "UpdateAgent must not overwrite runtime status phase")
			assert.Equal(t, int64(2), got.StateVersion, "UpdateAgent should bump state_version")
		},
		// DeleteAgent is a hard delete; soft-delete (deleted_at via UpdateAgent)
		// is covered by the filter cases below.
		Delete: func(ctx context.Context, s store.Store, id string) error {
			return s.DeleteAgent(ctx, id)
		},
		Filters: []FilterCase[store.Agent]{
			{
				// Ancestry membership: only agents whose ancestry chain contains
				// the queried principal are returned.
				Name: "ByAncestor",
				Seed: func(t *testing.T, ctx context.Context, s store.Store) {
					child := newOracleAgent("child")
					child.Ancestry = []string{"root-user", "mid-agent"}
					require.NoError(t, s.CreateAgent(ctx, child))

					sibling := newOracleAgent("sibling")
					sibling.Ancestry = []string{"root-user"}
					require.NoError(t, s.CreateAgent(ctx, sibling))

					orphan := newOracleAgent("orphan")
					require.NoError(t, s.CreateAgent(ctx, orphan))
				},
				List: func(ctx context.Context, s store.Store) (*store.ListResult[store.Agent], error) {
					return s.ListAgents(ctx, store.AgentFilter{AncestorID: "root-user"}, store.ListOptions{})
				},
				WantCount: 2,
			},
			{
				// Soft-deleted agents are excluded from the default listing.
				Name: "ExcludeSoftDeleted",
				Seed: seedLiveAndDeleted,
				List: func(ctx context.Context, s store.Store) (*store.ListResult[store.Agent], error) {
					return s.ListAgents(ctx, store.AgentFilter{}, store.ListOptions{})
				},
				WantCount: 1,
			},
			{
				// ... but reappear when explicitly included.
				Name: "IncludeSoftDeleted",
				Seed: seedLiveAndDeleted,
				List: func(ctx context.Context, s store.Store) (*store.ListResult[store.Agent], error) {
					return s.ListAgents(ctx, store.AgentFilter{IncludeDeleted: true}, store.ListOptions{})
				},
				WantCount: 2,
			},
			{
				// HarnessConfig: matches the dedicated harness_config shadow
				// column, kept in sync with AppliedConfig.HarnessConfig at
				// write time (ptone/scion#2146). See
				// pkg/store/entadapter/agent_store_test.go for the
				// predicate-level tests (no-env, CreateInputs divergence,
				// corrupt-row tolerance) that exercise the column directly.
				Name: "ByHarnessConfig",
				Seed: func(t *testing.T, ctx context.Context, s store.Store) {
					claude := newOracleAgent("harness-claude")
					claude.AppliedConfig = &store.AgentAppliedConfig{HarnessConfig: "claude"}
					require.NoError(t, s.CreateAgent(ctx, claude))

					gemini := newOracleAgent("harness-gemini")
					gemini.AppliedConfig = &store.AgentAppliedConfig{HarnessConfig: "gemini"}
					require.NoError(t, s.CreateAgent(ctx, gemini))
				},
				List: func(ctx context.Context, s store.Store) (*store.ListResult[store.Agent], error) {
					return s.ListAgents(ctx, store.AgentFilter{HarnessConfig: "claude"}, store.ListOptions{})
				},
				WantCount: 1,
			},
			{
				// GCPServiceAccountID: matches the applied GCP identity's
				// service account id inside applied_config; agents with
				// another account, no GCP identity, or no applied config at
				// all do not match (ptone/scion#4018).
				Name: "ByGCPServiceAccountID",
				Seed: func(t *testing.T, ctx context.Context, s store.Store) {
					using := newOracleAgent("gcp-sa-using")
					using.AppliedConfig = &store.AgentAppliedConfig{GCPIdentity: &store.GCPIdentityConfig{
						MetadataMode: store.GCPMetadataModeAssign, ServiceAccountID: gcpSAFilterTestID,
					}}
					require.NoError(t, s.CreateAgent(ctx, using))

					other := newOracleAgent("gcp-sa-other")
					other.AppliedConfig = &store.AgentAppliedConfig{GCPIdentity: &store.GCPIdentityConfig{
						MetadataMode: store.GCPMetadataModeAssign, ServiceAccountID: uuid.NewString(),
					}}
					require.NoError(t, s.CreateAgent(ctx, other))

					block := newOracleAgent("gcp-sa-block")
					block.AppliedConfig = &store.AgentAppliedConfig{GCPIdentity: &store.GCPIdentityConfig{
						MetadataMode: store.GCPMetadataModeBlock,
					}}
					require.NoError(t, s.CreateAgent(ctx, block))

					noIdentity := newOracleAgent("gcp-sa-none")
					noIdentity.AppliedConfig = &store.AgentAppliedConfig{HarnessConfig: "claude"}
					require.NoError(t, s.CreateAgent(ctx, noIdentity))

					require.NoError(t, s.CreateAgent(ctx, newOracleAgent("gcp-sa-no-config")))
				},
				List: func(ctx context.Context, s store.Store) (*store.ListResult[store.Agent], error) {
					return s.ListAgents(ctx, store.AgentFilter{GCPServiceAccountID: gcpSAFilterTestID}, store.ListOptions{})
				},
				WantCount: 1,
			},
			{
				// RequestedOwnerID: a plain AND filter, independent of the
				// OwnerID/MemberOrOwnerProjectIDs Mine/Shared OR-classification
				// (ptone/scion#2146). owner_id is a UUID column, so the seeded
				// values must themselves be valid UUIDs.
				Name: "ByRequestedOwnerID",
				Seed: func(t *testing.T, ctx context.Context, s store.Store) {
					mine := newOracleAgent("owned-by-me")
					mine.OwnerID = requestedOwnerFilterTestOwnerID
					require.NoError(t, s.CreateAgent(ctx, mine))

					someoneElses := newOracleAgent("owned-by-someone-else")
					someoneElses.OwnerID = uuid.NewString()
					require.NoError(t, s.CreateAgent(ctx, someoneElses))
				},
				List: func(ctx context.Context, s store.Store) (*store.ListResult[store.Agent], error) {
					return s.ListAgents(ctx, store.AgentFilter{RequestedOwnerID: requestedOwnerFilterTestOwnerID}, store.ListOptions{})
				},
				WantCount: 1,
			},
			{
				// CreatedBy: exact match on created_by, ANDed with the other
				// filters; the user delete guard uses it to find agents a
				// user's schedules started (ptone/scion#2769). created_by is
				// a UUID column, so the seeded values must be valid UUIDs.
				Name: "ByCreatedBy",
				Seed: func(t *testing.T, ctx context.Context, s store.Store) {
					mine := newOracleAgent("created-by-me")
					mine.CreatedBy = createdByFilterTestCreatorID
					require.NoError(t, s.CreateAgent(ctx, mine))

					someoneElses := newOracleAgent("created-by-someone-else")
					someoneElses.CreatedBy = uuid.NewString()
					require.NoError(t, s.CreateAgent(ctx, someoneElses))

					noCreator := newOracleAgent("created-by-nobody")
					require.NoError(t, s.CreateAgent(ctx, noCreator))
				},
				List: func(ctx context.Context, s store.Store) (*store.ListResult[store.Agent], error) {
					return s.ListAgents(ctx, store.AgentFilter{CreatedBy: createdByFilterTestCreatorID}, store.ListOptions{})
				},
				WantCount: 1,
			},
			{
				// IDs / user-ID path: a user ID mixed into the candidate set
				// (Ancestry mixes user and agent principal IDs) is a
				// perfectly valid UUID — it simply matches no row in the
				// agents table, which is how "skip entries that are users"
				// falls out without extra bookkeeping for relationship
				// queries like CLI --ancestors (ptone/scion#2146). Split from
				// the malformed-entry case below so a regression in either
				// path is diagnosed by name, not just an opaque count
				// mismatch in one shared case.
				Name: "ByIDs_UserIDStandIn",
				Seed: func(t *testing.T, ctx context.Context, s store.Store) {
					require.NoError(t, s.CreateAgent(ctx, newOracleAgent("ids-keep")))
					require.NoError(t, s.CreateAgent(ctx, newOracleAgent("ids-drop")))
				},
				List: func(ctx context.Context, s store.Store) (*store.ListResult[store.Agent], error) {
					// Re-resolve the "keep" agent's ID from a fresh list since
					// it's randomly generated in newOracleAgent.
					all, err := s.ListAgents(ctx, store.AgentFilter{}, store.ListOptions{})
					if err != nil {
						return nil, err
					}
					var keepID string
					for _, a := range all.Items {
						if a.Name == "ids-keep" {
							keepID = a.ID
						}
					}
					userIDStandIn := uuid.NewString() // a valid UUID naming no agent
					return s.ListAgents(ctx, store.AgentFilter{IDs: []string{keepID, userIDStandIn}}, store.ListOptions{})
				},
				WantCount: 1,
			},
			{
				// a genuinely non-UUID entry is a distinct code path
				// (parseUUIDList's parse-failure drop) from the user-ID case
				// above.
				Name: "ByIDs_MalformedEntryDropped",
				Seed: func(t *testing.T, ctx context.Context, s store.Store) {
					require.NoError(t, s.CreateAgent(ctx, newOracleAgent("ids-malformed-keep")))
				},
				List: func(ctx context.Context, s store.Store) (*store.ListResult[store.Agent], error) {
					all, err := s.ListAgents(ctx, store.AgentFilter{}, store.ListOptions{})
					if err != nil {
						return nil, err
					}
					var keepID string
					for _, a := range all.Items {
						if a.Name == "ids-malformed-keep" {
							keepID = a.ID
						}
					}
					return s.ListAgents(ctx, store.AgentFilter{IDs: []string{keepID, "not-a-uuid-at-all"}}, store.ListOptions{})
				},
				WantCount: 1,
			},
		},
	}
}

// runAgentOptimisticLock verifies that a stale UpdateAgent (one carrying an
// out-of-date StateVersion) is rejected with ErrVersionConflict rather than
// silently overwriting a concurrent winner.
func runAgentOptimisticLock(t *testing.T, factory Factory) {
	ctx := context.Background()
	s := factory(t)
	seedAgentProject(t, ctx, s)

	a := newOracleAgent("locked")
	require.NoError(t, s.CreateAgent(ctx, a))

	first, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	second, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)

	// First writer wins, advancing the version.
	first.Name = "Winner"
	require.NoError(t, s.UpdateAgent(ctx, first))

	// Second writer holds the now-stale version and must conflict.
	second.Name = "Loser"
	assert.ErrorIs(t, s.UpdateAgent(ctx, second), store.ErrVersionConflict)

	final, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, "Winner", final.Name)
}
