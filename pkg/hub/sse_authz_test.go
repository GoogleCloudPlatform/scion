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

package hub

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- authorizeSSESubjects unit tests ---

func TestAuthorizeSSESubjects_NoAuthzService_DeniesAll(t *testing.T) {
	ws := &WebServer{} // no authzService
	req := httptest.NewRequest("GET", "/events", nil)
	user := &webSessionUser{UserID: "user-1", Email: "a@b.com", Role: "user"}
	req = req.WithContext(context.WithValue(req.Context(), webUserContextKey{}, user))

	subjects := []string{
		"project.proj-1.chat.message",
		"user.other-user.chat.dm",
	}
	denied := ws.authorizeSSESubjects(req, subjects)
	assert.Equal(t, subjects, denied, "nil authzService must deny all (fail closed)")
}

func TestAuthorizeSSESubjects_WildcardRootDenied(t *testing.T) {
	ws := &WebServer{
		authzService: NewAuthzService(&mockAuthzStore{}, nil),
	}
	tests := []struct {
		name    string
		subject string
	}{
		{"bare >", ">"},
		{"bare *", "*"},
		{"*.>", "*.>"},
		{"*.*.chat.>", "*.*.chat.>"},
		{"* as root with children", "*.project.something"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/events", nil)
			// Admin user — would pass project/user checks, but wildcard
			// root must be rejected regardless.
			user := &webSessionUser{UserID: "admin-1", Email: "a@b.com", Role: "admin"}
			req = req.WithContext(context.WithValue(req.Context(), webUserContextKey{}, user))

			subjects := []string{tt.subject}
			denied := ws.authorizeSSESubjects(req, subjects)
			assert.Equal(t, subjects, denied,
				"wildcard root %q must be denied even for admin", tt.subject)
		})
	}
}

func TestAuthorizeSSESubjects_NoSessionUser(t *testing.T) {
	ws := &WebServer{
		authzService: NewAuthzService(&mockAuthzStore{}, nil),
	}
	req := httptest.NewRequest("GET", "/events", nil)
	// No web session user in context.

	subjects := []string{"project.proj-1.agent.status"}
	denied := ws.authorizeSSESubjects(req, subjects)
	assert.Equal(t, subjects, denied, "no session user should deny all subjects")
}

func TestAuthorizeSSESubjects_UserSubject_OwnID(t *testing.T) {
	ws := &WebServer{
		authzService: NewAuthzService(&mockAuthzStore{}, nil),
	}
	req := httptest.NewRequest("GET", "/events", nil)
	user := &webSessionUser{UserID: "user-1", Email: "a@b.com", Role: "user"}
	req = req.WithContext(context.WithValue(req.Context(), webUserContextKey{}, user))

	denied := ws.authorizeSSESubjects(req, []string{
		"user.user-1.chat.dm",
		"user.user-1.message",
	})
	assert.Nil(t, denied, "user should be allowed to subscribe to own user subjects")
}

func TestAuthorizeSSESubjects_UserSubject_OtherID(t *testing.T) {
	ws := &WebServer{
		authzService: NewAuthzService(&mockAuthzStore{}, nil),
	}
	req := httptest.NewRequest("GET", "/events", nil)
	user := &webSessionUser{UserID: "user-1", Email: "a@b.com", Role: "user"}
	req = req.WithContext(context.WithValue(req.Context(), webUserContextKey{}, user))

	denied := ws.authorizeSSESubjects(req, []string{
		"user.other-user.chat.dm",
	})
	assert.Equal(t, []string{"user.other-user.chat.dm"}, denied,
		"user should NOT be allowed to subscribe to another user's subjects")
}

func TestAuthorizeSSESubjects_MixedAllowedDenied_AllFail(t *testing.T) {
	ws := &WebServer{
		authzService: NewAuthzService(&mockAuthzStore{}, nil),
	}
	req := httptest.NewRequest("GET", "/events", nil)
	user := &webSessionUser{UserID: "user-1", Email: "a@b.com", Role: "user"}
	req = req.WithContext(context.WithValue(req.Context(), webUserContextKey{}, user))

	subjects := []string{
		"user.user-1.chat.dm",     // allowed (own ID)
		"user.other-user.chat.dm", // denied (other user)
		"broker.status",           // pass-through (no project/user prefix check)
	}
	denied := ws.authorizeSSESubjects(req, subjects)
	assert.Equal(t, []string{"user.other-user.chat.dm"}, denied,
		"only the denied subject should be returned")
}

func TestAuthorizeSSESubjects_ProjectSubject_AdminAllowed(t *testing.T) {
	// CO1: admin role alone is insufficient — needs super-admin role binding.
	ws := &WebServer{
		authzService: NewAuthzService(mockSuperAdminStore("admin-1"), nil),
	}
	req := httptest.NewRequest("GET", "/events", nil)
	user := &webSessionUser{UserID: "admin-1", Email: "admin@b.com", Role: "admin"}
	req = req.WithContext(context.WithValue(req.Context(), webUserContextKey{}, user))

	denied := ws.authorizeSSESubjects(req, []string{
		"project.proj-1.chat.message",
		"project.proj-1.agent.status",
		"project.proj-2.chat.topic",
	})
	assert.Nil(t, denied, "admin should be allowed to subscribe to all project subjects")
}

func TestAuthorizeSSESubjects_ProjectSubject_NonMemberDenied(t *testing.T) {
	ws := &WebServer{
		authzService: NewAuthzService(&mockAuthzStore{}, nil),
	}
	req := httptest.NewRequest("GET", "/events", nil)
	// Non-admin user with no policies — ComputeCapabilitiesBatch returns no actions.
	user := &webSessionUser{UserID: "user-1", Email: "a@b.com", Role: "user"}
	req = req.WithContext(context.WithValue(req.Context(), webUserContextKey{}, user))

	denied := ws.authorizeSSESubjects(req, []string{
		"project.proj-1.chat.message",
	})
	assert.Equal(t, []string{"project.proj-1.chat.message"}, denied,
		"non-member should be denied project subjects")
}

func TestAuthorizeSSESubjects_PassthroughSubjects(t *testing.T) {
	ws := &WebServer{
		authzService: NewAuthzService(&mockAuthzStore{}, nil),
	}
	req := httptest.NewRequest("GET", "/events", nil)
	user := &webSessionUser{UserID: "user-1", Email: "a@b.com", Role: "user"}
	req = req.WithContext(context.WithValue(req.Context(), webUserContextKey{}, user))

	// Broker subjects pass through without authorization; notification.* is denied.
	assert.Nil(t, ws.authorizeSSESubjects(req, []string{"broker.status"}),
		"broker subjects should pass through")
	assert.Equal(t, []string{"notification.user-1.inbox"},
		ws.authorizeSSESubjects(req, []string{"notification.user-1.inbox"}),
		"notification subjects must be denied")
}

// --- expandSSEWildcards: NATS wildcard expansion tests (F2) ---

func TestExpandSSEWildcards_ProjectWildcard_SingleProject(t *testing.T) {
	// User owns one project → project.> expands to project.<uuid>.>
	mockStore := &mockAuthzStore{
		projects: []store.Project{
			{ID: "proj-1", OwnerID: "user-1"},
		},
		projectMemberships: map[string]*store.ProjectMembership{
			"proj-1:user-1": {ProjectID: "proj-1", UserID: "user-1", Role: store.ProjectRoleOwner},
		},
	}
	ws := &WebServer{
		store:        mockStore,
		authzService: NewAuthzService(mockStore, nil),
	}
	req := httptest.NewRequest("GET", "/events", nil)
	user := &webSessionUser{UserID: "user-1", Email: "a@b.com", Role: "user"}
	req = req.WithContext(context.WithValue(req.Context(), webUserContextKey{}, user))

	expanded := ws.expandSSEWildcards(req, []string{"project.>", "broker.>"})

	assert.Contains(t, expanded, "project.proj-1.>",
		"project.> should expand to project.proj-1.>")
	assert.Contains(t, expanded, "broker.>",
		"broker.> should pass through unchanged")
	assert.NotContains(t, expanded, "project.>",
		"bare project.> should not remain after expansion")

	// Verify authz passes for the expanded subjects.
	denied := ws.authorizeSSESubjects(req, expanded)
	assert.Empty(t, denied, "expanded subjects should be authorized")
}

func TestExpandSSEWildcards_ProjectWildcard_ZeroProjects(t *testing.T) {
	// User with no projects → project.> expands to nothing (fail-closed).
	mockStore := &mockAuthzStore{
		projects: []store.Project{}, // no projects at all
	}
	ws := &WebServer{
		store:        mockStore,
		authzService: NewAuthzService(mockStore, nil),
	}
	req := httptest.NewRequest("GET", "/events", nil)
	user := &webSessionUser{UserID: "user-1", Email: "a@b.com", Role: "user"}
	req = req.WithContext(context.WithValue(req.Context(), webUserContextKey{}, user))

	expanded := ws.expandSSEWildcards(req, []string{"project.>", "broker.>"})

	// project.> should have been dropped (no accessible projects).
	for _, sub := range expanded {
		assert.False(t, len(sub) >= 8 && sub[:8] == "project.",
			"no project subjects should remain when user has 0 projects")
	}
	assert.Contains(t, expanded, "broker.>",
		"broker.> should pass through even when no projects")
}

func TestExpandSSEWildcards_NilListProjectsResult(t *testing.T) {
	// Regression: if ListProjects returns (nil, nil) — a store contract
	// violation — expandProjectWildcard must fail-closed (no panic).
	mockStore := &mockAuthzStore{
		listProjectsReturnNil: true,
	}
	ws := &WebServer{
		store:        mockStore,
		authzService: NewAuthzService(mockStore, nil),
	}
	req := httptest.NewRequest("GET", "/events", nil)
	user := &webSessionUser{UserID: "user-1", Email: "a@b.com", Role: "user"}
	req = req.WithContext(context.WithValue(req.Context(), webUserContextKey{}, user))

	expanded := ws.expandSSEWildcards(req, []string{"project.>", "broker.>"})

	// project.> should be dropped (fail-closed), broker.> passes through.
	for _, sub := range expanded {
		assert.False(t, len(sub) >= 8 && sub[:8] == "project.",
			"no project subjects should remain when ListProjects returns nil")
	}
	assert.Contains(t, expanded, "broker.>",
		"broker.> should pass through even when ListProjects returns nil")
}

func TestExpandSSEWildcards_ProjectWildcard_MultipleProjects(t *testing.T) {
	// User owns proj-1 and proj-2, but NOT proj-3 → only accessible ones expand.
	mockStore := &mockAuthzStore{
		projects: []store.Project{
			{ID: "proj-1", OwnerID: "user-1"},
			{ID: "proj-2", OwnerID: "user-1"},
			{ID: "proj-3", OwnerID: "other-user"},
		},
		projectMemberships: map[string]*store.ProjectMembership{
			"proj-1:user-1": {ProjectID: "proj-1", UserID: "user-1", Role: store.ProjectRoleOwner},
			"proj-2:user-1": {ProjectID: "proj-2", UserID: "user-1", Role: store.ProjectRoleOwner},
			// user-1 has no membership in proj-3
		},
	}
	ws := &WebServer{
		store:        mockStore,
		authzService: NewAuthzService(mockStore, nil),
	}
	req := httptest.NewRequest("GET", "/events", nil)
	user := &webSessionUser{UserID: "user-1", Email: "a@b.com", Role: "user"}
	req = req.WithContext(context.WithValue(req.Context(), webUserContextKey{}, user))

	expanded := ws.expandSSEWildcards(req, []string{"project.>"})

	assert.Contains(t, expanded, "project.proj-1.>")
	assert.Contains(t, expanded, "project.proj-2.>")
	assert.NotContains(t, expanded, "project.proj-3.>",
		"user should not get subjects for projects they can't access")
	assert.NotContains(t, expanded, "project.>",
		"bare wildcard should not remain")
}

func TestExpandSSEWildcards_SpecificProjectID_Unchanged(t *testing.T) {
	// Specific project ID (project.<uuid>.>) passes through without expansion.
	mockStore := &mockAuthzStore{}
	ws := &WebServer{
		store:        mockStore,
		authzService: NewAuthzService(mockStore, nil),
	}
	req := httptest.NewRequest("GET", "/events", nil)
	user := &webSessionUser{UserID: "user-1", Email: "a@b.com", Role: "user"}
	req = req.WithContext(context.WithValue(req.Context(), webUserContextKey{}, user))

	subjects := []string{"project.proj-1.>", "broker.>"}
	expanded := ws.expandSSEWildcards(req, subjects)

	assert.Equal(t, subjects, expanded,
		"subjects without wildcards in resource-ID position should pass through unchanged")
}

func TestExpandSSEWildcards_BrokerPassthrough_NotificationDenied(t *testing.T) {
	// broker.> passes through and is authorized; notification.> passes through
	// expansion unchanged so authorizeSSESubjects denies it explicitly.
	mockStore := &mockAuthzStore{}
	ws := &WebServer{
		store:        mockStore,
		authzService: NewAuthzService(mockStore, nil),
	}
	req := httptest.NewRequest("GET", "/events", nil)
	user := &webSessionUser{UserID: "user-1", Email: "a@b.com", Role: "user"}
	req = req.WithContext(context.WithValue(req.Context(), webUserContextKey{}, user))

	expanded := ws.expandSSEWildcards(req, []string{"notification.>", "broker.>"})

	assert.Equal(t, []string{"notification.>", "broker.>"}, expanded,
		"expandSSEWildcards preserves notification.> so authorizeSSESubjects can deny it")
	denied := ws.authorizeSSESubjects(req, expanded)
	assert.Equal(t, []string{"notification.>"}, denied,
		"notification.> must be denied by authorizeSSESubjects while broker.> remains allowed")
}

func TestExpandSSEWildcards_MixedSubjects(t *testing.T) {
	// Mixed: project.> + project.<uuid>.> + notification.> + user.> — each handled correctly.
	mockStore := &mockAuthzStore{
		projects: []store.Project{
			{ID: "proj-1", OwnerID: "user-1"},
		},
		projectMemberships: map[string]*store.ProjectMembership{
			"proj-1:user-1": {ProjectID: "proj-1", UserID: "user-1", Role: store.ProjectRoleOwner},
		},
	}
	ws := &WebServer{
		store:        mockStore,
		authzService: NewAuthzService(mockStore, nil),
	}
	req := httptest.NewRequest("GET", "/events", nil)
	user := &webSessionUser{UserID: "user-1", Email: "a@b.com", Role: "user"}
	req = req.WithContext(context.WithValue(req.Context(), webUserContextKey{}, user))

	expanded := ws.expandSSEWildcards(req, []string{
		"project.>",         // wildcard — should expand
		"project.proj-99.>", // specific — should pass through
		"notification.>",    // passthrough
		"broker.>",          // passthrough
	})

	assert.Contains(t, expanded, "project.proj-1.>",
		"project.> should expand to accessible project")
	assert.Contains(t, expanded, "project.proj-99.>",
		"specific project subject should pass through")
	assert.Contains(t, expanded, "notification.>")
	assert.Contains(t, expanded, "broker.>")
	assert.NotContains(t, expanded, "project.>")
}

// --- expandSSEWildcards: subject deduplication tests ---

func TestExpandSSEWildcards_DuplicateWildcardInput(t *testing.T) {
	// Duplicate wildcard input: ["project.>", "project.>", "broker.>"]
	// Each project.> independently expands to the same project subjects.
	// After dedup, each project.<uuid>.> should appear exactly once.
	mockStore := &mockAuthzStore{
		projects: []store.Project{
			{ID: "proj-1", OwnerID: "user-1"},
			{ID: "proj-2", OwnerID: "user-1"},
		},
		projectMemberships: map[string]*store.ProjectMembership{
			"proj-1:user-1": {ProjectID: "proj-1", UserID: "user-1", Role: store.ProjectRoleOwner},
			"proj-2:user-1": {ProjectID: "proj-2", UserID: "user-1", Role: store.ProjectRoleOwner},
		},
	}
	ws := &WebServer{
		store:        mockStore,
		authzService: NewAuthzService(mockStore, nil),
	}
	req := httptest.NewRequest("GET", "/events", nil)
	user := &webSessionUser{UserID: "user-1", Email: "a@b.com", Role: "user"}
	req = req.WithContext(context.WithValue(req.Context(), webUserContextKey{}, user))

	expanded := ws.expandSSEWildcards(req, []string{"project.>", "project.>", "broker.>"})

	// Count occurrences of each subject.
	counts := make(map[string]int)
	for _, s := range expanded {
		counts[s]++
	}
	assert.Equal(t, 1, counts["project.proj-1.>"],
		"project.proj-1.> should appear exactly once after dedup")
	assert.Equal(t, 1, counts["project.proj-2.>"],
		"project.proj-2.> should appear exactly once after dedup")
	assert.Equal(t, 1, counts["broker.>"],
		"broker.> should appear exactly once")

	// Total: 2 projects + 1 broker = 3 (not 2*2 + 1 = 5)
	assert.Equal(t, 3, len(expanded),
		"deduped length should be len(projects) + 1, not 2*len(projects) + 1")
}

func TestExpandSSEWildcards_WildcardExplicitOverlap(t *testing.T) {
	// Wildcard + explicit overlap: ["project.>", "project.proj-1.>"]
	// Expansion produces project.proj-1.> from the wildcard, which overlaps
	// with the explicit project.proj-1.> already in the list.
	// After dedup, project.proj-1.> should appear exactly once.
	mockStore := &mockAuthzStore{
		projects: []store.Project{
			{ID: "proj-1", OwnerID: "user-1"},
			{ID: "proj-2", OwnerID: "user-1"},
		},
		projectMemberships: map[string]*store.ProjectMembership{
			"proj-1:user-1": {ProjectID: "proj-1", UserID: "user-1", Role: store.ProjectRoleOwner},
			"proj-2:user-1": {ProjectID: "proj-2", UserID: "user-1", Role: store.ProjectRoleOwner},
		},
	}
	ws := &WebServer{
		store:        mockStore,
		authzService: NewAuthzService(mockStore, nil),
	}
	req := httptest.NewRequest("GET", "/events", nil)
	user := &webSessionUser{UserID: "user-1", Email: "a@b.com", Role: "user"}
	req = req.WithContext(context.WithValue(req.Context(), webUserContextKey{}, user))

	expanded := ws.expandSSEWildcards(req, []string{"project.>", "project.proj-1.>"})

	// Count occurrences.
	counts := make(map[string]int)
	for _, s := range expanded {
		counts[s]++
	}
	assert.Equal(t, 1, counts["project.proj-1.>"],
		"project.proj-1.> should appear exactly once (not twice from wildcard + explicit)")
	assert.Equal(t, 1, counts["project.proj-2.>"],
		"project.proj-2.> should appear exactly once from wildcard expansion")

	// Total: 2 unique project subjects (proj-1 deduped, proj-2 from wildcard)
	assert.Equal(t, 2, len(expanded),
		"deduped length should be 2, not 3")

	// The explicit subject should still be present (independently authorized).
	assert.Contains(t, expanded, "project.proj-1.>")
}

func TestExpandSSEWildcards_MixedBrokerDedup(t *testing.T) {
	// Mixed with broker dedup: ["project.>", "broker.>", "broker.>"]
	// broker.> appears twice in input — after dedup, only once.
	mockStore := &mockAuthzStore{
		projects: []store.Project{
			{ID: "proj-1", OwnerID: "user-1"},
		},
		projectMemberships: map[string]*store.ProjectMembership{
			"proj-1:user-1": {ProjectID: "proj-1", UserID: "user-1", Role: store.ProjectRoleOwner},
		},
	}
	ws := &WebServer{
		store:        mockStore,
		authzService: NewAuthzService(mockStore, nil),
	}
	req := httptest.NewRequest("GET", "/events", nil)
	user := &webSessionUser{UserID: "user-1", Email: "a@b.com", Role: "user"}
	req = req.WithContext(context.WithValue(req.Context(), webUserContextKey{}, user))

	expanded := ws.expandSSEWildcards(req, []string{"project.>", "broker.>", "broker.>"})

	counts := make(map[string]int)
	for _, s := range expanded {
		counts[s]++
	}
	assert.Equal(t, 1, counts["broker.>"],
		"broker.> should appear exactly once after dedup")
	assert.Equal(t, 1, counts["project.proj-1.>"],
		"project.proj-1.> should appear exactly once")

	// Total: 1 project + 1 broker = 2 (not 1 + 2 = 3)
	assert.Equal(t, 2, len(expanded),
		"deduped length should be 2")
}

func TestAuthorizeSSESubjects_WildcardInResourceID_Denied(t *testing.T) {
	// Belt-and-suspenders: if a wildcard somehow reaches authorizeSSESubjects
	// in the resource-ID position, it must be denied.
	mockStore := mockSuperAdminStore("admin-1")
	ws := &WebServer{
		authzService: NewAuthzService(mockStore, nil),
	}
	req := httptest.NewRequest("GET", "/events", nil)
	user := &webSessionUser{UserID: "admin-1", Email: "admin@b.com", Role: "admin"}
	req = req.WithContext(context.WithValue(req.Context(), webUserContextKey{}, user))

	denied := ws.authorizeSSESubjects(req, []string{"project.>", "user.>"})
	assert.Contains(t, denied, "project.>",
		"project.> must be denied in authorizeSSESubjects")
	assert.Contains(t, denied, "user.>",
		"user.> must be denied in authorizeSSESubjects")
}

func TestExpandSSEWildcards_UserWildcard_ExpandsToCallerID(t *testing.T) {
	// user.> should expand to user.<callerID>.>
	mockStore := &mockAuthzStore{}
	ws := &WebServer{
		store:        mockStore,
		authzService: NewAuthzService(mockStore, nil),
	}
	req := httptest.NewRequest("GET", "/events", nil)
	user := &webSessionUser{UserID: "user-1", Email: "a@b.com", Role: "user"}
	req = req.WithContext(context.WithValue(req.Context(), webUserContextKey{}, user))

	expanded := ws.expandSSEWildcards(req, []string{"user.>"})

	assert.Equal(t, []string{"user.user-1.>"}, expanded,
		"user.> should expand to user.<callerID>.>")
}

func TestExpandSSEWildcards_NoSessionUser(t *testing.T) {
	// No session user → subjects pass through unchanged (authz will deny).
	mockStore := &mockAuthzStore{}
	ws := &WebServer{
		store:        mockStore,
		authzService: NewAuthzService(mockStore, nil),
	}
	req := httptest.NewRequest("GET", "/events", nil)
	// No user in context.

	subjects := []string{"project.>", "notification.>"}
	expanded := ws.expandSSEWildcards(req, subjects)

	assert.Equal(t, subjects, expanded,
		"without session user, subjects should pass through unchanged")
}

// TestSSE_ChatStarsSubjectIsolation pins that a user's star invalidation
// (user.<id>.chat.stars) reaches only that user: another signed-in user
// may not subscribe to it explicitly, and the user.> wildcard a browser
// subscribes with expands to the caller's own subjects, so the other
// user's star events are never delivered on it.
func TestSSE_ChatStarsSubjectIsolation(t *testing.T) {
	mockStore := &mockAuthzStore{}
	ws := &WebServer{
		store:        mockStore,
		authzService: NewAuthzService(mockStore, nil),
	}
	req := httptest.NewRequest("GET", "/events", nil)
	user := &webSessionUser{UserID: "user-1", Email: "a@b.com", Role: "user"}
	req = req.WithContext(context.WithValue(req.Context(), webUserContextKey{}, user))

	assert.Nil(t, ws.authorizeSSESubjects(req, []string{"user.user-1.chat.stars"}),
		"a user may subscribe to its own star invalidations")
	assert.Equal(t, []string{"user.other-user.chat.stars"},
		ws.authorizeSSESubjects(req, []string{"user.other-user.chat.stars"}),
		"a user may not subscribe to another user's star invalidations")

	expanded := ws.expandSSEWildcards(req, []string{"user.>"})
	require.Equal(t, []string{"user.user-1.>"}, expanded)
	assert.Nil(t, ws.authorizeSSESubjects(req, expanded))

	pub := NewChannelEventPublisher()
	t.Cleanup(pub.Close)
	ch, unsub := pub.Subscribe(expanded...)
	defer unsub()
	pub.PublishChatStarsChanged(context.Background(), "other-user")
	pub.PublishChatStarsChanged(context.Background(), "user-1")

	var subjects []string
	timeout := time.After(200 * time.Millisecond)
collect:
	for {
		select {
		case evt := <-ch:
			subjects = append(subjects, evt.Subject)
		case <-timeout:
			break collect
		}
	}
	assert.Equal(t, []string{"user.user-1.chat.stars"}, subjects,
		"only the caller's own star invalidation is delivered")
}

// TestSSE_VoiceMemorySubjectIsolation pins that a user's voice memory
// invalidation (user.<id>.voice.memory, ptone/scion#12551) is authorized
// exclusively for that user: another signed-in user cannot subscribe to it,
// user.> expands only to the caller's own namespace, and the delivered payload
// is strictly content-free.
func TestSSE_VoiceMemorySubjectIsolation(t *testing.T) {
	mockStore := &mockAuthzStore{}
	ws := &WebServer{
		store:        mockStore,
		authzService: NewAuthzService(mockStore, nil),
	}
	req := httptest.NewRequest("GET", "/events", nil)
	user := &webSessionUser{UserID: "user-1", Email: "a@b.com", Role: "user"}
	req = req.WithContext(context.WithValue(req.Context(), webUserContextKey{}, user))

	assert.Nil(t, ws.authorizeSSESubjects(req, []string{"user.user-1.voice.memory"}),
		"a user may subscribe to its own voice memory invalidations")
	assert.Equal(t, []string{"user.other-user.voice.memory"},
		ws.authorizeSSESubjects(req, []string{"user.other-user.voice.memory"}),
		"a user may not subscribe to another user's voice memory invalidations")

	expanded := ws.expandSSEWildcards(req, []string{"user.>"})
	require.Equal(t, []string{"user.user-1.>"}, expanded)
	assert.Nil(t, ws.authorizeSSESubjects(req, expanded))

	pub := NewChannelEventPublisher()
	t.Cleanup(pub.Close)
	ch, unsub := pub.Subscribe(expanded...)
	defer unsub()
	pub.PublishVoiceMemoryChanged(context.Background(), "other-user", 1, "created")
	pub.PublishVoiceMemoryChanged(context.Background(), "user-1", 2, "updated")

	var subjects []string
	var payloads []string
	timeout := time.After(200 * time.Millisecond)
collect:
	for {
		select {
		case evt := <-ch:
			subjects = append(subjects, evt.Subject)
			payloads = append(payloads, string(evt.Data))
		case <-timeout:
			break collect
		}
	}
	assert.Equal(t, []string{"user.user-1.voice.memory"}, subjects,
		"only the caller's own voice memory invalidation is delivered")
	require.Len(t, payloads, 1)
	assert.Contains(t, payloads[0], `"memory_version":2`)
	assert.Contains(t, payloads[0], `"reason":"updated"`)
}

// TestSSE_ChatSendProgressSubjectIsolation pins that a sender's auto-resume
// progress event (user.<id>.send-progress, ptone/scion#9015) reaches only
// that user: another signed-in user may not subscribe to it explicitly,
// the user.> wildcard expands to the caller's own subjects, and neither
// user.<id>.chat.> nor project.> receives it.
func TestSSE_ChatSendProgressSubjectIsolation(t *testing.T) {
	mockStore := &mockAuthzStore{}
	ws := &WebServer{
		store:        mockStore,
		authzService: NewAuthzService(mockStore, nil),
	}
	req := httptest.NewRequest("GET", "/events", nil)
	user := &webSessionUser{UserID: "user-1", Email: "a@b.com", Role: "user"}
	req = req.WithContext(context.WithValue(req.Context(), webUserContextKey{}, user))

	assert.Nil(t, ws.authorizeSSESubjects(req, []string{"user.user-1.send-progress"}),
		"a user may subscribe to its own send-progress events")
	assert.Equal(t, []string{"user.other-user.send-progress"},
		ws.authorizeSSESubjects(req, []string{"user.other-user.send-progress"}),
		"a user may not subscribe to another user's send-progress events")

	expanded := ws.expandSSEWildcards(req, []string{"user.>"})
	require.Equal(t, []string{"user.user-1.>"}, expanded)
	assert.Nil(t, ws.authorizeSSESubjects(req, expanded))

	pub := NewChannelEventPublisher()
	t.Cleanup(pub.Close)
	ch, unsub := pub.Subscribe(expanded...)
	defer unsub()
	chatCh, unsubChat := pub.Subscribe("user.user-1.chat.>")
	defer unsubChat()
	projCh, unsubProj := pub.Subscribe("project.>")
	defer unsubProj()

	pub.PublishChatSendProgress(context.Background(), "other-user", ChatSendProgressEvent{
		ConversationKey: "topic-1",
		IdempotencyKey:  "idem-other",
		Stage:           ChatSendProgressResuming,
	})
	pub.PublishChatSendProgress(context.Background(), "user-1", ChatSendProgressEvent{
		ConversationKey: "topic-1",
		IdempotencyKey:  "idem-own",
		Stage:           ChatSendProgressResuming,
	})

	var subjects []string
	timeout := time.After(200 * time.Millisecond)
collect:
	for {
		select {
		case evt := <-ch:
			subjects = append(subjects, evt.Subject)
		case evt := <-chatCh:
			t.Fatalf("send-progress must not publish under user.<id>.chat.>: got %s", evt.Subject)
		case evt := <-projCh:
			t.Fatalf("send-progress must not publish under project.>: got %s", evt.Subject)
		case <-timeout:
			break collect
		}
	}
	assert.Equal(t, []string{"user.user-1.send-progress"}, subjects,
		"only the caller's own send-progress event is delivered")
}

// TestSSE_ChatMessageReactionsSubjectAuthz verifies SSE subject authorization
// and wildcard delivery isolation for chat.message.reactions (ptone/scion#10497):
//   - DM participant vs non-participant on user.<id>.chat.message.reactions
//   - Project member vs non-member on project.<id>.chat.message.reactions
func TestSSE_ChatMessageReactionsSubjectAuthz(t *testing.T) {
	mockStore := &mockAuthzStore{
		projects: []store.Project{
			{ID: "proj-1", OwnerID: "user-1"},
			{ID: "proj-2", OwnerID: "user-2"},
		},
		projectMemberships: map[string]*store.ProjectMembership{
			"proj-1:user-1": {ProjectID: "proj-1", UserID: "user-1", Role: store.ProjectRoleOwner},
			"proj-2:user-2": {ProjectID: "proj-2", UserID: "user-2", Role: store.ProjectRoleOwner},
		},
	}
	ws := &WebServer{
		store:        mockStore,
		authzService: NewAuthzService(mockStore, nil),
	}

	reqAs := func(uid, email string) *http.Request {
		req := httptest.NewRequest("GET", "/events", nil)
		u := &webSessionUser{UserID: uid, Email: email, Role: "user"}
		return req.WithContext(context.WithValue(req.Context(), webUserContextKey{}, u))
	}
	reqU1 := reqAs("user-1", "u1@test.com")
	reqU3 := reqAs("user-3", "u3@test.com") // neither DM participant nor project member

	// 1. DM user-scoped subject: participant allowed own subject, denied other user's subject.
	assert.Nil(t, ws.authorizeSSESubjects(reqU1, []string{"user.user-1.chat.message.reactions"}),
		"DM participant may subscribe to own user.<id>.chat.message.reactions")
	assert.Equal(t, []string{"user.user-2.chat.message.reactions"},
		ws.authorizeSSESubjects(reqU1, []string{"user.user-2.chat.message.reactions"}),
		"user may not subscribe to another user's reaction subject")
	assert.Equal(t, []string{"user.user-1.chat.message.reactions"},
		ws.authorizeSSESubjects(reqU3, []string{"user.user-1.chat.message.reactions"}),
		"DM non-participant may not subscribe to participant's reaction subject")

	// 2. Project-scoped subject: project member allowed, non-member denied.
	assert.Nil(t, ws.authorizeSSESubjects(reqU1, []string{"project.proj-1.chat.message.reactions"}),
		"project member may subscribe to project.<id>.chat.message.reactions")
	assert.Equal(t, []string{"project.proj-2.chat.message.reactions"},
		ws.authorizeSSESubjects(reqU1, []string{"project.proj-2.chat.message.reactions"}),
		"non-member must be denied another project's reaction subject")
	assert.Equal(t, []string{"project.proj-1.chat.message.reactions"},
		ws.authorizeSSESubjects(reqU3, []string{"project.proj-1.chat.message.reactions"}),
		"outsider must be denied project reaction subject")

	// 3. Expanded wildcard delivery isolation for both DM and project threads.
	u1Subs := ws.expandSSEWildcards(reqU1, []string{"user.>", "project.>"})
	u3Subs := ws.expandSSEWildcards(reqU3, []string{"user.>", "project.>"})
	require.Nil(t, ws.authorizeSSESubjects(reqU1, u1Subs))
	require.Nil(t, ws.authorizeSSESubjects(reqU3, u3Subs))

	pub := NewChannelEventPublisher()
	t.Cleanup(pub.Close)
	u1Ch, unsubU1 := pub.Subscribe(u1Subs...)
	defer unsubU1()
	u3Ch, unsubU3 := pub.Subscribe(u3Subs...)
	defer unsubU3()

	dmKey := "dm:user:user-1:user:user-2"
	pub.PublishChatMessageReactions(context.Background(), "", dmKey, ChatMessageReactionsEvent{
		ConversationKey: dmKey,
		ConversationID:  "conv-dm",
		MessageID:       "msg-dm",
		Rev:             1,
		Op:              "add",
		Emoji:           "👍",
		Reactions:       store.MessageReactions{Rev: 1, Items: []store.ReactionSummary{}},
	})
	pub.PublishChatMessageReactions(context.Background(), "proj-1", "topic-1", ChatMessageReactionsEvent{
		ConversationKey: "topic-1",
		ConversationID:  "conv-p1",
		MessageID:       "msg-p1",
		Rev:             1,
		Op:              "add",
		Emoji:           "🚀",
		Reactions:       store.MessageReactions{Rev: 1, Items: []store.ReactionSummary{}},
	})
	pub.PublishChatMessageReactions(context.Background(), "proj-2", "topic-2", ChatMessageReactionsEvent{
		ConversationKey: "topic-2",
		ConversationID:  "conv-p2",
		MessageID:       "msg-p2",
		Rev:             1,
		Op:              "add",
		Emoji:           "❤️",
		Reactions:       store.MessageReactions{Rev: 1, Items: []store.ReactionSummary{}},
	})

	collect := func(ch <-chan Event) []string {
		var got []string
		timeout := time.After(150 * time.Millisecond)
		for {
			select {
			case evt := <-ch:
				got = append(got, evt.Subject)
			case <-timeout:
				return got
			}
		}
	}
	u1Got := collect(u1Ch)
	u3Got := collect(u3Ch)
	assert.ElementsMatch(t, []string{
		"user.user-1.chat.message.reactions",
		"project.proj-1.chat.message.reactions",
	}, u1Got, "user-1 receives only its own DM and member-project reaction events")
	assert.Empty(t, u3Got, "non-participant / non-member receives no reaction events")
}

// --- SSE Handler integration test for authz ---

func TestSSEHandler_SubjectAuthzDenied(t *testing.T) {
	ws := newDevAuthWebServer(t)
	pub := NewChannelEventPublisher()
	ws.SetEventPublisher(pub)
	ws.SetAuthzService(NewAuthzService(&mockAuthzStore{}, nil))
	t.Cleanup(pub.Close)

	// DevUserID is admin, so project subjects are allowed. But subscribing
	// to another user's subject should be denied.
	req := httptest.NewRequest("GET", "/events?sub=user.other-user.chat.dm", nil)
	rec := httptest.NewRecorder()
	devSignedIn(t, ws).ServeHTTP(rec, req)

	resp := rec.Result()
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
}

func TestSSEHandler_SubjectAuthzAllowed(t *testing.T) {
	ws := newDevAuthWebServer(t)
	pub := NewChannelEventPublisher()
	ws.SetEventPublisher(pub)
	ws.SetAuthzService(NewAuthzService(&mockAuthzStore{}, nil))
	t.Cleanup(pub.Close)

	// DevUserID is admin; subscribing to own user subject should succeed.
	ts := httptest.NewServer(devSignedIn(t, ws))
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/events?sub=user." + DevUserID + ".chat.dm")
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

// --- validateSSESubjects: chat.* patterns pass syntax validation ---

func TestValidateSSESubjects_ChatPatterns(t *testing.T) {
	tests := []struct {
		name    string
		subject string
	}{
		{"chat message", "project.abc123.chat.message"},
		{"chat topic", "project.abc123.chat.topic"},
		{"chat typing", "project.abc123.chat.typing"},
		{"chat presence", "project.abc123.chat.presence"},
		{"chat wildcard", "project.abc123.chat.>"},
		{"chat star", "project.abc123.chat.*"},
		{"chat message reactions", "project.abc123.chat.message.reactions"},
		{"user chat dm", "user.uid123.chat.dm"},
		{"user chat message reactions", "user.uid123.chat.message.reactions"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errMsg := validateSSESubjects([]string{tt.subject})
			assert.Empty(t, errMsg, "subject %q should pass syntax validation", tt.subject)
		})
	}
}

// --- validateSSESubjects: wildcard root rejection (belt-and-suspenders for F1) ---

func TestValidateSSESubjects_WildcardRootRejected(t *testing.T) {
	tests := []struct {
		name    string
		subject string
	}{
		{"bare >", ">"},
		{"bare *", "*"},
		{"*.>", "*.>"},
		{"*.*.chat.>", "*.*.chat.>"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errMsg := validateSSESubjects([]string{tt.subject})
			assert.NotEmpty(t, errMsg, "wildcard root %q must fail syntax validation", tt.subject)
			assert.Contains(t, errMsg, "first token must not be a wildcard")
		})
	}
}

// --- mock store for authz tests ---
