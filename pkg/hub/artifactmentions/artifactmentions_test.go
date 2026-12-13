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
	reviewerLabel string

	sentUsers  []UserMentionNotification
	sentAgents []struct {
		artifactID string
		agentID    string
		body       string
	}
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

func (f *fakeDeps) ReviewerLabel(_ context.Context, _, _ string) string {
	return f.reviewerLabel
}

func (f *fakeDeps) SendUserMentionNotification(_ context.Context, req UserMentionNotification) error {
	f.sentUsers = append(f.sentUsers, req)
	return nil
}

func (f *fakeDeps) SendAgentMentionMessage(_ context.Context, artifactID, agentID, body string) {
	f.sentAgents = append(f.sentAgents, struct {
		artifactID string
		agentID    string
		body       string
	}{artifactID: artifactID, agentID: agentID, body: body})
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
	if a.agentID != "a-bot" {
		t.Errorf("agentID = %q, want a-bot", a.agentID)
	}
	if !strings.Contains(a.body, "scion artifact get scion://artifact/11111111-1111-1111-1111-111111111111@3") {
		t.Errorf("agent body missing fetch command: %q", a.body)
	}
	if !strings.Contains(a.body, "Mentioned comment (untrusted review text):") {
		t.Errorf("agent body missing untrusted label: %q", a.body)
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
