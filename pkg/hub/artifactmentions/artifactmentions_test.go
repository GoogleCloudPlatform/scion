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

package artifactmentions

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
)

type fakeDeps struct {
	users         []UserCandidate
	agents        []AgentCandidate
	canRead       map[string]bool
	canReadErr    map[string]error
	inProject     map[string]bool // "userID:projectID" -> bool
	inProjectErr  map[string]error
	reviewerLabel string

	sentUsers  []UserMentionNotification
	sentAgents []AgentMentionMessage
}

func (f *fakeDeps) ListReadableUsers(_ context.Context, _, _, _ string) ([]UserCandidate, error) {
	return f.users, nil
}

func (f *fakeDeps) ListReadableAgents(_ context.Context, _, _, _ string) ([]AgentCandidate, error) {
	return f.agents, nil
}

func (f *fakeDeps) CanPrincipalRead(_ context.Context, _, kind, ref string) (bool, error) {
	key := kind + ":" + ref
	if err := f.canReadErr[key]; err != nil {
		return false, err
	}
	return f.canRead[key], nil
}

func (f *fakeDeps) IsUserInProject(_ context.Context, userID, projectID string) (bool, error) {
	key := userID + ":" + projectID
	if err := f.inProjectErr[key]; err != nil {
		return false, err
	}
	return f.inProject[key], nil
}

func (f *fakeDeps) ReviewerLabel(_ context.Context, _, _ string) string {
	return f.reviewerLabel
}

func (f *fakeDeps) SendUserMentionNotification(_ context.Context, req UserMentionNotification) error {
	f.sentUsers = append(f.sentUsers, req)
	return nil
}

func (f *fakeDeps) SendAgentMentionMessage(_ context.Context, req AgentMentionMessage) {
	f.sentAgents = append(f.sentAgents, req)
}

func TestResolveHandles_PrecedenceAndDisambiguation(t *testing.T) {
	users := []UserCandidate{
		{ID: "u-alice", Email: "alice@example.com", DisplayName: "Alice Smith", Status: "active"},
		{ID: "u-bob1", Email: "bob1@example.com", DisplayName: "Bob", Status: "active"},
		{ID: "u-bob2", Email: "bob2@example.com", DisplayName: "Bob", Status: "invited"},
		{ID: "u-bot", Email: "review-bot@example.com", DisplayName: "Review Bot", Status: "active"},
	}
	agents := []AgentCandidate{
		{ID: "a-bot-home", Slug: "review-bot", Name: "Review Bot", ProjectID: "proj-1"},
		{ID: "a-bot-other", Slug: "review-bot", Name: "Review Bot", ProjectID: "proj-2"},
		{ID: "a-helper", Slug: "helper", Name: "Helper", ProjectID: "proj-2"},
	}

	resolved, unresolved := ResolveHandles(
		[]string{"review-bot", "alice-smith", "alice@example.com", "bob", "bob2@example.com", "helper", "unknown"},
		users, agents, "proj-1", artifacts.PrincipalKindUser, "u-reviewer",
	)

	// review-bot -> home project agent (beats human & cross-project agent)
	// alice-smith + alice@example.com -> deduplicated to u-alice
	// bob -> ambiguous (2 Bobs)
	// bob2@example.com -> unique email match for invited user u-bob2
	// helper -> unique cross-project agent a-helper
	// unknown -> unresolved
	if len(resolved) != 4 {
		t.Fatalf("got %d resolved (%+v), want 4", len(resolved), resolved)
	}
	if resolved[0].Kind != artifacts.PrincipalKindAgent || resolved[0].Ref != "a-bot-home" {
		t.Errorf("resolved[0] = %+v, want a-bot-home", resolved[0])
	}
	if resolved[1].Kind != artifacts.PrincipalKindUser || resolved[1].Ref != "u-alice" {
		t.Errorf("resolved[1] = %+v, want u-alice", resolved[1])
	}
	if resolved[2].Kind != artifacts.PrincipalKindUser || resolved[2].Ref != "u-bob2" {
		t.Errorf("resolved[2] = %+v, want u-bob2", resolved[2])
	}
	if resolved[3].Kind != artifacts.PrincipalKindAgent || resolved[3].Ref != "a-helper" {
		t.Errorf("resolved[3] = %+v, want a-helper", resolved[3])
	}
	if len(unresolved) != 2 || unresolved[0] != "bob" || unresolved[1] != "unknown" {
		t.Errorf("unresolved = %v, want [bob unknown]", unresolved)
	}
}

func TestDispatch_AccessCheckDeduplicationAndDelivery(t *testing.T) {
	deps := &fakeDeps{
		users: []UserCandidate{
			{ID: "u-owner", Email: "owner@example.com", DisplayName: "Owner", Status: "active"},
			{ID: "u-reviewer", Email: "rev@example.com", DisplayName: "Reviewer", Status: "active"},
			{ID: "u-alice", Email: "alice@example.com", DisplayName: "Alice", Status: "active"},
			{ID: "u-noaccess", Email: "noaccess@example.com", DisplayName: "No Access", Status: "active"},
		},
		agents: []AgentCandidate{
			{ID: "a-bot", Slug: "review-bot", Name: "Review Bot", ProjectID: "proj-1"},
			{ID: "a-secret", Slug: "secret-bot", Name: "Secret Bot", ProjectID: "proj-1"},
		},
		canRead: map[string]bool{
			"user:u-owner":    true,
			"user:u-alice":    true,
			"agent:a-bot":     true,
			"user:u-noaccess": false,
		},
		canReadErr: map[string]error{
			"agent:a-secret": errors.New("transient store error"),
		},
		reviewerLabel: "Reviewer",
	}

	notice := artifacts.ReviewNotice{
		ArtifactID:   "11111111-1111-1111-1111-111111111111",
		Seq:          3,
		ScopeKind:    artifacts.ScopeKindProject,
		ScopeRef:     "22222222-2222-2222-2222-222222222222",
		OwnerKind:    artifacts.PrincipalKindUser,
		OwnerRef:     "u-owner",
		ReviewerKind: artifacts.PrincipalKindUser,
		ReviewerRef:  "u-reviewer",
	}

	comments := []CommentExcerpt{
		{Path: "README.md", Index: 2, Text: "Hey @owner @rev @alice @noaccess check this"},
		{Path: "README.md", Index: 5, Text: "Also @alice@example.com and @review-bot and @secret-bot"},
	}

	res := Dispatch(context.Background(), deps, DispatchInput{
		Notice:        notice,
		Comments:      comments,
		OwnerNotified: true,
	})

	if res.UsersNotified != 1 || res.AgentsNotified != 1 || res.DroppedNoRead != 2 {
		t.Fatalf("unexpected DispatchResult: %+v", res)
	}
	if len(deps.sentUsers) != 1 {
		t.Fatalf("sentUsers len = %d, want 1", len(deps.sentUsers))
	}
	u := deps.sentUsers[0]
	if u.SubscriberUserID != "u-alice" {
		t.Errorf("SubscriberUserID = %q, want u-alice", u.SubscriberUserID)
	}
	if u.VersionSeq != 3 || u.CommentIndex != 2 {
		t.Errorf("deep link = v%d#comment-%d, want v3#comment-2", u.VersionSeq, u.CommentIndex)
	}
	if !strings.Contains(u.Message, "2 review comments (v3)") {
		t.Errorf("unexpected user message: %q", u.Message)
	}

	if len(deps.sentAgents) != 1 {
		t.Fatalf("sentAgents len = %d, want 1", len(deps.sentAgents))
	}
	a := deps.sentAgents[0]
	if a.AgentID != "a-bot" {
		t.Errorf("AgentID = %q, want a-bot", a.AgentID)
	}
	if a.ArtifactID != notice.ArtifactID || a.VersionSeq != 3 {
		t.Errorf("artifact context = (%q, v%d), want (%q, v3)", a.ArtifactID, a.VersionSeq, notice.ArtifactID)
	}
	if a.ReviewerKind != artifacts.PrincipalKindUser || a.ReviewerRef != "u-reviewer" {
		t.Errorf("reviewer = (%q, %q), want (user, u-reviewer)", a.ReviewerKind, a.ReviewerRef)
	}
	if len(a.CommentIndexes) != 1 || a.CommentIndexes[0] != 5 {
		t.Errorf("CommentIndexes = %v, want [5]", a.CommentIndexes)
	}
	if !strings.Contains(a.Body, "scion artifact get scion://artifact/11111111-1111-1111-1111-111111111111@3") {
		t.Errorf("agent body missing fetch command: %q", a.Body)
	}
	if !strings.Contains(a.Body, "Mentioned comment (untrusted review text):") {
		t.Errorf("agent body missing untrusted label: %q", a.Body)
	}
}

func TestDispatch_AgentMultipleCommentIndexesSortedUnique(t *testing.T) {
	deps := &fakeDeps{
		agents: []AgentCandidate{
			{ID: "a-bot", Slug: "review-bot", Name: "Review Bot", ProjectID: "proj-1"},
			{ID: "a-rev", Slug: "rev-agent", Name: "Rev Agent", ProjectID: "proj-1"},
		},
		canRead: map[string]bool{
			"agent:a-bot": true,
		},
		reviewerLabel: "Rev Agent (agent)",
	}

	res := Dispatch(context.Background(), deps, DispatchInput{
		Notice: artifacts.ReviewNotice{
			ArtifactID:   "11111111-1111-1111-1111-111111111111",
			Seq:          7,
			ScopeKind:    artifacts.ScopeKindProject,
			ScopeRef:     "proj-1",
			ReviewerKind: artifacts.PrincipalKindAgent,
			ReviewerRef:  "a-rev",
		},
		Comments: []CommentExcerpt{
			{Path: "README.md", Index: 4, Text: "First @review-bot mention"},
			{Path: "README.md", Index: 2, Text: "Earlier @review-bot mention"},
			{Path: "README.md", Index: 4, Text: "Duplicate index @review-bot"},
		},
	})
	if res.AgentsNotified != 1 || len(deps.sentAgents) != 1 {
		t.Fatalf("unexpected dispatch result: %+v, sent=%d", res, len(deps.sentAgents))
	}
	got := deps.sentAgents[0]
	if got.ReviewerKind != artifacts.PrincipalKindAgent || got.ReviewerRef != "a-rev" {
		t.Errorf("reviewer = (%q, %q), want (agent, a-rev)", got.ReviewerKind, got.ReviewerRef)
	}
	if len(got.CommentIndexes) != 2 || got.CommentIndexes[0] != 2 || got.CommentIndexes[1] != 4 {
		t.Errorf("CommentIndexes = %v, want [2 4]", got.CommentIndexes)
	}
}

func TestDispatch_RecipientCap(t *testing.T) {
	deps := &fakeDeps{
		canRead:       make(map[string]bool),
		reviewerLabel: "Reviewer",
	}
	var mentionTokens []string
	for i := 0; i < messages.MaxMentionRecipients+4; i++ {
		uid := fmt.Sprintf("u-%02d", i)
		handle := fmt.Sprintf("user%02d", i)
		deps.users = append(deps.users, UserCandidate{
			ID: uid, Email: handle + "@example.com", DisplayName: handle, Status: "active",
		})
		deps.canRead["user:"+uid] = true
		mentionTokens = append(mentionTokens, "@"+handle)
	}

	res := Dispatch(context.Background(), deps, DispatchInput{
		Notice: artifacts.ReviewNotice{
			ArtifactID:   "11111111-1111-1111-1111-111111111111",
			Seq:          2,
			ReviewerKind: artifacts.PrincipalKindUser,
			ReviewerRef:  "u-other",
		},
		Comments: []CommentExcerpt{
			{Path: "README.md", Index: 1, Text: strings.Join(mentionTokens, " ")},
		},
	})

	if !res.Truncated {
		t.Errorf("expected Truncated=true")
	}
	if res.UsersNotified != messages.MaxMentionRecipients {
		t.Errorf("UsersNotified = %d, want %d", res.UsersNotified, messages.MaxMentionRecipients)
	}
}

func TestCheck_HandlesPrincipalsAndSameProjectGrantEligibility(t *testing.T) {
	deps := &fakeDeps{
		users: []UserCandidate{
			{ID: "u-alice", Email: "alice@example.com", DisplayName: "Alice", Status: "active"},
			{ID: "u-bob", Email: "bob@example.com", DisplayName: "Bob", Status: "invited"},
			{ID: "u-cross", Email: "cross@example.com", DisplayName: "Cross User", Status: "active"},
			{ID: "u-caller", Email: "caller@example.com", DisplayName: "Caller", Status: "active"},
		},
		agents: []AgentCandidate{
			{ID: "a-home-no-read", Slug: "home-bot", Name: "Home Bot", ProjectID: "proj-1"},
			{ID: "a-other-no-read", Slug: "other-bot", Name: "Other Bot", ProjectID: "proj-2"},
		},
		canRead: map[string]bool{
			"user:u-alice": true,
		},
		inProject: map[string]bool{
			"u-alice:proj-1": true,
			"u-bob:proj-1":   true,
			"u-cross:proj-2": true,
		},
	}

	res := Check(context.Background(), deps, CheckInput{
		ArtifactID:     "11111111-1111-1111-1111-111111111111",
		ScopeKind:      artifacts.ScopeKindProject,
		ScopeRef:       "proj-1",
		CallerKind:     artifacts.PrincipalKindUser,
		CallerRef:      "u-caller",
		CallerCanGrant: true,
		Handles:        []string{"alice", "bob@example.com", "caller", "home-bot", "unknown-handle"},
		Principals: []PrincipalRef{
			{Kind: artifacts.PrincipalKindUser, Ref: "u-alice"},          // duplicate of handle
			{Kind: artifacts.PrincipalKindUser, Ref: "u-cross"},          // cross-project user
			{Kind: artifacts.PrincipalKindAgent, Ref: "a-other-no-read"}, // cross-project agent
			{Kind: artifacts.PrincipalKindUser, Ref: "u-hidden"},         // unreadable/missing -> unresolved
			{Kind: artifacts.PrincipalKindUser, Ref: "u-caller"},         // self -> ignored
		},
	})

	if !res.CanGrant {
		t.Fatalf("expected top-level CanGrant=true")
	}
	if res.Truncated {
		t.Fatalf("expected Truncated=false")
	}
	if len(res.Unresolved) != 2 || res.Unresolved[0] != "unknown-handle" || res.Unresolved[1] != "user:u-hidden" {
		t.Errorf("Unresolved = %v, want [unknown-handle user:u-hidden]", res.Unresolved)
	}
	if len(res.Recipients) != 5 {
		t.Fatalf("got %d recipients (%+v), want 5", len(res.Recipients), res.Recipients)
	}

	// 0: alice (readable -> will_notify, no grant controls)
	if r := res.Recipients[0]; r.Ref != "u-alice" || r.Status != StatusWillNotify || !r.CanRead || r.CanGrant {
		t.Errorf("recipient[0] = %+v", r)
	}
	// 1: bob (same-project invited user without read -> no_access, canGrant=true, read/review)
	if r := res.Recipients[1]; r.Ref != "u-bob" || r.Status != StatusNoAccess || r.CanRead || !r.CanGrant ||
		r.AccountStatus != "invited" || r.DefaultGrantPermission != artifacts.GrantRead ||
		len(r.AllowedGrantPermissions) != 2 || r.AllowedGrantPermissions[0] != artifacts.GrantRead || r.AllowedGrantPermissions[1] != artifacts.GrantReview {
		t.Errorf("recipient[1] = %+v", r)
	}
	// 2: home-bot (same-project agent without read -> no_access, canGrant=true, read only)
	if r := res.Recipients[2]; r.Ref != "a-home-no-read" || r.Status != StatusNoAccess || r.CanRead || !r.CanGrant ||
		r.DefaultGrantPermission != artifacts.GrantRead ||
		len(r.AllowedGrantPermissions) != 1 || r.AllowedGrantPermissions[0] != artifacts.GrantRead {
		t.Errorf("recipient[2] = %+v", r)
	}
	// 3: u-cross (cross-project user without read -> no_access, canGrant=false)
	if r := res.Recipients[3]; r.Ref != "u-cross" || r.Status != StatusNoAccess || r.CanRead || r.CanGrant || len(r.AllowedGrantPermissions) != 0 {
		t.Errorf("recipient[3] = %+v", r)
	}
	// 4: a-other-no-read (cross-project agent without read -> no_access, canGrant=false)
	if r := res.Recipients[4]; r.Ref != "a-other-no-read" || r.Status != StatusNoAccess || r.CanRead || r.CanGrant || len(r.AllowedGrantPermissions) != 0 {
		t.Errorf("recipient[4] = %+v", r)
	}
}

func TestCheck_ReviewerOnlyAndUnhomedCannotGrant(t *testing.T) {
	deps := &fakeDeps{
		users: []UserCandidate{
			{ID: "u-bob", Email: "bob@example.com", DisplayName: "Bob", Status: "active"},
		},
		inProject: map[string]bool{
			"u-bob:proj-1": true,
		},
	}

	// Reviewer without canManage/canShare
	res1 := Check(context.Background(), deps, CheckInput{
		ArtifactID:     "11111111-1111-1111-1111-111111111111",
		ScopeKind:      artifacts.ScopeKindProject,
		ScopeRef:       "proj-1",
		CallerKind:     artifacts.PrincipalKindUser,
		CallerRef:      "u-reviewer",
		CallerCanGrant: false,
		Handles:        []string{"bob"},
	})
	if res1.CanGrant || len(res1.Recipients) != 1 || res1.Recipients[0].CanGrant {
		t.Errorf("canReview-only caller should have canGrant=false: %+v", res1)
	}

	// Unhomed artifact with CallerCanGrant=true
	res2 := Check(context.Background(), deps, CheckInput{
		ArtifactID:     "11111111-1111-1111-1111-111111111111",
		ScopeKind:      "",
		ScopeRef:       "",
		CallerKind:     artifacts.PrincipalKindUser,
		CallerRef:      "u-owner",
		CallerCanGrant: true,
		Handles:        []string{"bob"},
	})
	if res2.CanGrant || len(res2.Recipients) != 1 || res2.Recipients[0].CanGrant {
		t.Errorf("unhomed artifact should have canGrant=false: %+v", res2)
	}
}

func TestCheck_RecipientCapAndFailClosedErrors(t *testing.T) {
	deps := &fakeDeps{
		canRead:      make(map[string]bool),
		canReadErr:   map[string]error{"user:u-00": errors.New("boom")},
		inProject:    make(map[string]bool),
		inProjectErr: map[string]error{"u-00:proj-1": errors.New("membership err")},
	}
	var handles []string
	for i := 0; i < messages.MaxMentionRecipients+3; i++ {
		uid := fmt.Sprintf("u-%02d", i)
		h := fmt.Sprintf("user%02d", i)
		deps.users = append(deps.users, UserCandidate{ID: uid, Email: h + "@example.com", DisplayName: h, Status: "active"})
		deps.canRead["user:"+uid] = true
		deps.inProject[uid+":proj-1"] = true
		handles = append(handles, h)
	}

	res := Check(context.Background(), deps, CheckInput{
		ArtifactID:     "11111111-1111-1111-1111-111111111111",
		ScopeKind:      artifacts.ScopeKindProject,
		ScopeRef:       "proj-1",
		CallerKind:     artifacts.PrincipalKindUser,
		CallerRef:      "u-caller",
		CallerCanGrant: true,
		Handles:        handles,
	})
	if !res.Truncated {
		t.Errorf("expected Truncated=true")
	}
	if len(res.Recipients) != messages.MaxMentionRecipients {
		t.Fatalf("got %d recipients, want %d", len(res.Recipients), messages.MaxMentionRecipients)
	}
	// u-00 had both canReadErr and inProjectErr -> must fail closed (no_access, canGrant=false).
	if r := res.Recipients[0]; r.Ref != "u-00" || r.Status != StatusNoAccess || r.CanRead || r.CanGrant {
		t.Errorf("u-00 should fail closed: %+v", r)
	}
}
