//go:build !no_sqlite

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

// Leading-mention override routing tests: verifies that a message starting
// with @agent-name dispatches ONLY to the mentioned agents (override),
// while non-leading mentions remain additive (prepend default/DM agent).

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Test 1: Scenario C — leading sole mention overrides default
// Topic default = agent-a, message = "@agent-b please help" (leading, sole).
// Only agent-b dispatched; agent-a (default) is NOT dispatched.
func TestLeadingMention_SoleMentionOverridesDefault(t *testing.T) {
	srv, s, wcs, proj, db := setupSendTest(t)
	enableEnvelopeSwitch(t, srv, s)
	ctx := t.Context()

	dispatcher := &brokerMockDispatcher{}
	srv.SetDispatcher(dispatcher)

	agentA := &store.Agent{
		ID:        tid("lead-default-a"),
		ProjectID: proj.ID,
		Name:      "Default Agent A",
		Slug:      "lead-default-a",
		Phase:     "idle",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	agentB := &store.Agent{
		ID:        tid("lead-mention-b"),
		ProjectID: proj.ID,
		Name:      "Mentioned Agent B",
		Slug:      "lead-mention-b",
		Phase:     "idle",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	for _, a := range []*store.Agent{agentA, agentB} {
		if err := s.CreateAgent(ctx, a); err != nil {
			t.Fatalf("CreateAgent(%s): %v", a.Slug, err)
		}
	}

	topicID := tid("lead-topic-sole")
	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID:           topicID,
		ProjectID:    proj.ID,
		Name:         "leading-sole-mention",
		CreatedBy:    "dev",
		CreatedAt:    time.Now().UTC(),
		DefaultAgent: agentA.Slug,
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	setTopicConversationID(t, db, s, topicID, proj.ID)

	body := map[string]string{"content": "@lead-mention-b please help"}
	rec := doRequest(t, srv, http.MethodPost,
		"/api/v1/chat/conversations/"+topicID+"/messages", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	dispatched := dispatcher.getMessages()
	if len(dispatched) != 1 {
		slugs := make([]string, len(dispatched))
		for i, d := range dispatched {
			slugs[i] = d.agentSlug
		}
		t.Fatalf("expected 1 dispatch (only agent-b), got %d: %v", len(dispatched), slugs)
	}

	d := dispatched[0]
	if d.agentSlug != "lead-mention-b" {
		t.Fatalf("dispatched to %q, want %q", d.agentSlug, "lead-mention-b")
	}
	if d.structured == nil || d.structured.DeliveryText == "" {
		t.Fatal("dispatch has nil structured or empty DeliveryText")
	}

	env := parseAdditiveEnvelope(t, d.structured.DeliveryText)
	if env.Type != "message" {
		t.Errorf("type = %q, want %q (sole leading mention is primary)", env.Type, "message")
	}

	// Single recipient: no "to" field.
	rawJSON := extractDEF169JSON(t, d.structured.DeliveryText)
	var raw map[string]any
	if err := json.Unmarshal([]byte(rawJSON), &raw); err != nil {
		t.Fatalf("unmarshal raw JSON: %v", err)
	}
	if _, ok := raw["to"]; ok {
		t.Error("JSON contains 'to' key; want absent for single leading-mention override")
	}

	t.Logf("Test 1 (scenario C) — lead-mention-b envelope: %+v", env)
}

// Test 2: Scenario D — leading multi-mention, no default dispatched
// Topic default = agent-a, message = "@agent-b hello @agent-c" (leading + body).
// agent-b and agent-c dispatched; agent-a is NOT dispatched.
func TestLeadingMention_MultiMentionNoDefault(t *testing.T) {
	srv, s, wcs, proj, db := setupSendTest(t)
	enableEnvelopeSwitch(t, srv, s)
	ctx := t.Context()

	dispatcher := &brokerMockDispatcher{}
	srv.SetDispatcher(dispatcher)

	agentA := &store.Agent{
		ID:        tid("lead-multi-a"),
		ProjectID: proj.ID,
		Name:      "Default Agent A",
		Slug:      "lead-multi-a",
		Phase:     "idle",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	agentB := &store.Agent{
		ID:        tid("lead-multi-b"),
		ProjectID: proj.ID,
		Name:      "Lead Mention B",
		Slug:      "lead-multi-b",
		Phase:     "idle",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	agentC := &store.Agent{
		ID:        tid("lead-multi-c"),
		ProjectID: proj.ID,
		Name:      "Body Mention C",
		Slug:      "lead-multi-c",
		Phase:     "idle",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	for _, a := range []*store.Agent{agentA, agentB, agentC} {
		if err := s.CreateAgent(ctx, a); err != nil {
			t.Fatalf("CreateAgent(%s): %v", a.Slug, err)
		}
	}

	topicID := tid("lead-topic-multi")
	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID:           topicID,
		ProjectID:    proj.ID,
		Name:         "leading-multi-mention",
		CreatedBy:    "dev",
		CreatedAt:    time.Now().UTC(),
		DefaultAgent: agentA.Slug,
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	setTopicConversationID(t, db, s, topicID, proj.ID)

	body := map[string]string{"content": "@lead-multi-b hello @lead-multi-c"}
	rec := doRequest(t, srv, http.MethodPost,
		"/api/v1/chat/conversations/"+topicID+"/messages", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	dispatched := dispatcher.getMessages()
	if len(dispatched) != 2 {
		slugs := make([]string, len(dispatched))
		for i, d := range dispatched {
			slugs[i] = d.agentSlug
		}
		t.Fatalf("expected 2 dispatches (agent-b, agent-c), got %d: %v", len(dispatched), slugs)
	}

	// Verify agent-a is NOT dispatched.
	for _, d := range dispatched {
		if d.agentSlug == "lead-multi-a" {
			t.Fatal("default agent lead-multi-a was dispatched; leading mention should override")
		}
	}

	envelopes := collectEnvelopes(t, dispatched)

	envB, ok := envelopes["lead-multi-b"]
	if !ok {
		t.Fatal("no envelope found for lead-multi-b")
	}
	if envB.Type != "message" {
		t.Errorf("lead-multi-b (leading, primary): type = %q, want %q", envB.Type, "message")
	}

	envC, ok := envelopes["lead-multi-c"]
	if !ok {
		t.Fatal("no envelope found for lead-multi-c")
	}
	if envC.Type != "mention" {
		t.Errorf("lead-multi-c (secondary): type = %q, want %q", envC.Type, "mention")
	}

	wantTo := []string{"agent:lead-multi-b", "agent:lead-multi-c"}
	assertToEqual(t, "lead-multi-b", envB.To, wantTo)
	assertToEqual(t, "lead-multi-c", envC.To, wantTo)

	t.Logf("Test 2 (scenario D) — lead-multi-b envelope: %+v", envB)
	t.Logf("Test 2 (scenario D) — lead-multi-c envelope: %+v", envC)
}

// Test 3: Scenario B regression — non-leading mention is still additive
// Topic default = agent-a, message = "hey there @agent-b can you help" (non-leading).
// Both agent-a and agent-b dispatched (additive).
func TestLeadingMention_NonLeadingIsAdditive(t *testing.T) {
	srv, s, wcs, proj, db := setupSendTest(t)
	enableEnvelopeSwitch(t, srv, s)
	ctx := t.Context()

	dispatcher := &brokerMockDispatcher{}
	srv.SetDispatcher(dispatcher)

	agentA := &store.Agent{
		ID:        tid("lead-add-a"),
		ProjectID: proj.ID,
		Name:      "Default Agent A",
		Slug:      "lead-add-a",
		Phase:     "idle",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	agentB := &store.Agent{
		ID:        tid("lead-add-b"),
		ProjectID: proj.ID,
		Name:      "Mentioned Agent B",
		Slug:      "lead-add-b",
		Phase:     "idle",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	for _, a := range []*store.Agent{agentA, agentB} {
		if err := s.CreateAgent(ctx, a); err != nil {
			t.Fatalf("CreateAgent(%s): %v", a.Slug, err)
		}
	}

	topicID := tid("lead-topic-additive")
	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID:           topicID,
		ProjectID:    proj.ID,
		Name:         "leading-additive-regression",
		CreatedBy:    "dev",
		CreatedAt:    time.Now().UTC(),
		DefaultAgent: agentA.Slug,
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	setTopicConversationID(t, db, s, topicID, proj.ID)

	body := map[string]string{"content": "hey there @lead-add-b can you help"}
	rec := doRequest(t, srv, http.MethodPost,
		"/api/v1/chat/conversations/"+topicID+"/messages", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	dispatched := dispatcher.getMessages()
	if len(dispatched) != 2 {
		slugs := make([]string, len(dispatched))
		for i, d := range dispatched {
			slugs[i] = d.agentSlug
		}
		t.Fatalf("expected 2 dispatches (additive: agent-a + agent-b), got %d: %v", len(dispatched), slugs)
	}

	envelopes := collectEnvelopes(t, dispatched)

	envA, ok := envelopes["lead-add-a"]
	if !ok {
		t.Fatal("no envelope found for lead-add-a (default, additive)")
	}
	if envA.Type != "message" {
		t.Errorf("lead-add-a (default, primary): type = %q, want %q", envA.Type, "message")
	}

	envB, ok := envelopes["lead-add-b"]
	if !ok {
		t.Fatal("no envelope found for lead-add-b")
	}
	if envB.Type != "mention" {
		t.Errorf("lead-add-b (secondary): type = %q, want %q", envB.Type, "mention")
	}

	wantTo := []string{"agent:lead-add-a", "agent:lead-add-b"}
	assertToEqual(t, "lead-add-a", envA.To, wantTo)
	assertToEqual(t, "lead-add-b", envB.To, wantTo)

	t.Logf("Test 3 (scenario B regression) — lead-add-a envelope: %+v", envA)
	t.Logf("Test 3 (scenario B regression) — lead-add-b envelope: %+v", envB)
}

// Test 4: Leading mention IS the default agent
// Topic default = agent-a, message = "@agent-a hello" (leading, names the default).
// Single dispatch to agent-a, type:"message", no "to".
func TestLeadingMention_LeadingIsDefault(t *testing.T) {
	srv, s, wcs, proj, db := setupSendTest(t)
	enableEnvelopeSwitch(t, srv, s)
	ctx := t.Context()

	dispatcher := &brokerMockDispatcher{}
	srv.SetDispatcher(dispatcher)

	agentA := &store.Agent{
		ID:        tid("lead-self-a"),
		ProjectID: proj.ID,
		Name:      "Default Agent A",
		Slug:      "lead-self-a",
		Phase:     "idle",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	if err := s.CreateAgent(ctx, agentA); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}

	topicID := tid("lead-topic-self")
	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID:           topicID,
		ProjectID:    proj.ID,
		Name:         "leading-is-default",
		CreatedBy:    "dev",
		CreatedAt:    time.Now().UTC(),
		DefaultAgent: agentA.Slug,
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	setTopicConversationID(t, db, s, topicID, proj.ID)

	body := map[string]string{"content": "@lead-self-a hello"}
	rec := doRequest(t, srv, http.MethodPost,
		"/api/v1/chat/conversations/"+topicID+"/messages", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	dispatched := dispatcher.getMessages()
	if len(dispatched) != 1 {
		slugs := make([]string, len(dispatched))
		for i, d := range dispatched {
			slugs[i] = d.agentSlug
		}
		t.Fatalf("expected 1 dispatch (agent-a only), got %d: %v", len(dispatched), slugs)
	}

	d := dispatched[0]
	if d.agentSlug != "lead-self-a" {
		t.Fatalf("dispatched to %q, want %q", d.agentSlug, "lead-self-a")
	}
	if d.structured == nil || d.structured.DeliveryText == "" {
		t.Fatal("dispatch has nil structured or empty DeliveryText")
	}

	env := parseAdditiveEnvelope(t, d.structured.DeliveryText)
	if env.Type != "message" {
		t.Errorf("type = %q, want %q", env.Type, "message")
	}

	// Single recipient: no "to" field.
	rawJSON := extractDEF169JSON(t, d.structured.DeliveryText)
	var raw map[string]any
	if err := json.Unmarshal([]byte(rawJSON), &raw); err != nil {
		t.Fatalf("unmarshal raw JSON: %v", err)
	}
	if _, ok := raw["to"]; ok {
		t.Error("JSON contains 'to' key; want absent for single leading-mention-is-default")
	}

	t.Logf("Test 4 (leading is default) — lead-self-a envelope: %+v", env)
}

// Test 5: Leading unresolved mention falls back to additive
// Topic default = agent-a, agent-b in project, NO "nonexistent" agent.
// Message = "@nonexistent hello @agent-b" (leading is unresolved).
// Additive: agent-a + agent-b dispatched.
func TestLeadingMention_UnresolvedFallsBackToAdditive(t *testing.T) {
	srv, s, wcs, proj, db := setupSendTest(t)
	enableEnvelopeSwitch(t, srv, s)
	ctx := t.Context()

	dispatcher := &brokerMockDispatcher{}
	srv.SetDispatcher(dispatcher)

	agentA := &store.Agent{
		ID:        tid("lead-unres-a"),
		ProjectID: proj.ID,
		Name:      "Default Agent A",
		Slug:      "lead-unres-a",
		Phase:     "idle",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	agentB := &store.Agent{
		ID:        tid("lead-unres-b"),
		ProjectID: proj.ID,
		Name:      "Mentioned Agent B",
		Slug:      "lead-unres-b",
		Phase:     "idle",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	for _, a := range []*store.Agent{agentA, agentB} {
		if err := s.CreateAgent(ctx, a); err != nil {
			t.Fatalf("CreateAgent(%s): %v", a.Slug, err)
		}
	}

	topicID := tid("lead-topic-unres")
	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID:           topicID,
		ProjectID:    proj.ID,
		Name:         "leading-unresolved",
		CreatedBy:    "dev",
		CreatedAt:    time.Now().UTC(),
		DefaultAgent: agentA.Slug,
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	setTopicConversationID(t, db, s, topicID, proj.ID)

	// @nonexistent is not a known agent — it will be in mentionNames but not
	// in mentionedAgents (ResolveMentions returns not_found for it).
	// mentionedAgents[0] will be lead-unres-b, mentionNames[0] will be
	// "nonexistent", so EqualFold("lead-unres-b","nonexistent") == false
	// → isLeading = false → additive path.
	body := map[string]string{"content": "@nonexistent hello @lead-unres-b"}
	rec := doRequest(t, srv, http.MethodPost,
		"/api/v1/chat/conversations/"+topicID+"/messages", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	dispatched := dispatcher.getMessages()
	if len(dispatched) != 2 {
		slugs := make([]string, len(dispatched))
		for i, d := range dispatched {
			slugs[i] = d.agentSlug
		}
		t.Fatalf("expected 2 dispatches (additive fallback: agent-a + agent-b), got %d: %v", len(dispatched), slugs)
	}

	envelopes := collectEnvelopes(t, dispatched)

	envA, ok := envelopes["lead-unres-a"]
	if !ok {
		t.Fatal("no envelope found for lead-unres-a (default, additive fallback)")
	}
	if envA.Type != "message" {
		t.Errorf("lead-unres-a (default, primary): type = %q, want %q", envA.Type, "message")
	}

	envB, ok := envelopes["lead-unres-b"]
	if !ok {
		t.Fatal("no envelope found for lead-unres-b")
	}
	if envB.Type != "mention" {
		t.Errorf("lead-unres-b (secondary): type = %q, want %q", envB.Type, "mention")
	}

	wantTo := []string{"agent:lead-unres-a", "agent:lead-unres-b"}
	assertToEqual(t, "lead-unres-a", envA.To, wantTo)
	assertToEqual(t, "lead-unres-b", envB.To, wantTo)

	t.Logf("Test 5 (unresolved fallback) — lead-unres-a envelope: %+v", envA)
	t.Logf("Test 5 (unresolved fallback) — lead-unres-b envelope: %+v", envB)
}

// Test 6: Group conversation leading human mention routing (ptone/scion#10541).
// Verifies:
//  1. Leading human participant mention skips the topic's default agent
//     (and keeps any later agent mentions as explicit recipients).
//  2. Leading agent mention continues to override the default agent.
//  3. Mid-message human mention still routes to the default agent.
//  4. Leading unresolvable mention still routes to the default agent.
//  5. Leading human mention on a topic with a deleted default agent does not
//     report "agent_unreachable".
func TestLeadingMention_HumanParticipantRouting(t *testing.T) {
	srv, s, wcs, proj, db := setupSendTest(t)
	enableEnvelopeSwitch(t, srv, s)
	ctx := t.Context()

	dispatcher := &brokerMockDispatcher{}
	srv.SetDispatcher(dispatcher)

	defaultAgent := &store.Agent{
		ID:        tid("lead-human-def"),
		ProjectID: proj.ID,
		Name:      "Default Agent",
		Slug:      "lead-human-def",
		Phase:     "idle",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	otherAgent := &store.Agent{
		ID:        tid("lead-human-other"),
		ProjectID: proj.ID,
		Name:      "Other Agent",
		Slug:      "lead-human-other",
		Phase:     "idle",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	for _, a := range []*store.Agent{defaultAgent, otherAgent} {
		if err := s.CreateAgent(ctx, a); err != nil {
			t.Fatalf("CreateAgent(%s): %v", a.Slug, err)
		}
	}

	// Alice is a project human member.
	alice := addHumanMember(t, s, proj.ID, "alice@example.com", "Alice Smith")

	// Carol is a human conversation participant (not a project member).
	carol := &store.User{
		ID:          tid("user-carol"),
		Email:       "carol@example.com",
		DisplayName: "Carol Danvers",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	if err := s.CreateUser(ctx, carol); err != nil {
		t.Fatalf("CreateUser(carol): %v", err)
	}

	topicID := tid("lead-topic-human")
	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID:           topicID,
		ProjectID:    proj.ID,
		Name:         "leading-human-routing",
		CreatedBy:    "dev",
		CreatedAt:    time.Now().UTC(),
		DefaultAgent: defaultAgent.Slug,
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	setTopicConversationID(t, db, s, topicID, proj.ID)
	topic, err := wcs.GetTopic(ctx, topicID)
	if err != nil || topic == nil || topic.ConversationID == "" {
		t.Fatalf("GetTopic(%s): topic=%+v err=%v", topicID, topic, err)
	}
	if err := s.EnsureParticipant(ctx, &store.ConversationParticipant{
		ConversationID: topic.ConversationID,
		PrincipalKind:  "user",
		PrincipalID:    carol.ID,
		Role:           "member",
	}); err != nil {
		t.Fatalf("EnsureParticipant(carol): %v", err)
	}

	sendAndGetDispatchedSlugs := func(t *testing.T, targetTopicID, content string) ([]string, chatMessageResponse) {
		t.Helper()
		before := len(dispatcher.getMessages())
		rec := doRequest(t, srv, http.MethodPost,
			"/api/v1/chat/conversations/"+targetTopicID+"/messages",
			map[string]string{"content": content})
		if rec.Code != http.StatusCreated {
			t.Fatalf("POST %q: expected 201, got %d: %s", content, rec.Code, rec.Body.String())
		}
		var resp chatMessageResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		all := dispatcher.getMessages()
		var got []string
		for _, d := range all[before:] {
			got = append(got, d.agentSlug)
		}
		return got, resp
	}

	t.Run("leading human project member mention skips default agent", func(t *testing.T) {
		got, resp := sendAndGetDispatchedSlugs(t, topicID, "@alice can you check this")
		if len(got) != 0 {
			t.Fatalf("expected 0 dispatches (default skipped), got %v", got)
		}
		if resp.DispatchState == store.MessageDispatchNoRecipient {
			t.Errorf("expected addressed human message, got dispatch_state=%q", resp.DispatchState)
		}
	})

	t.Run("leading human conversation participant mention skips default agent", func(t *testing.T) {
		// Seed a prior human message (Alice) followed by an agent reply
		// (defaultAgent) so that if Carol were not recognized downstream as
		// addressed, unmentionedHumanNote would rewrite the body with a
		// "[note to @Alice-Smith: ...]" suffix.
		baseTime := time.Now().UTC().Add(-2 * time.Minute)
		for i, seed := range []struct {
			sender, senderID string
			at               time.Time
		}{
			{"user:" + alice.Email, alice.ID, baseTime},
			{"agent:" + defaultAgent.Slug, defaultAgent.ID, baseTime.Add(time.Minute)},
		} {
			if err := s.CreateMessage(ctx, &store.Message{
				ID:             tid("lead-human-seed-" + string(rune('a'+i))),
				ProjectID:      proj.ID,
				Sender:         seed.sender,
				SenderID:       seed.senderID,
				Recipient:      "thread:" + topicID,
				Msg:            "earlier",
				Type:           "chat",
				ThreadID:       topicID,
				ConversationID: topic.ConversationID,
				CreatedAt:      seed.at,
			}); err != nil {
				t.Fatalf("CreateMessage(seed %d): %v", i, err)
			}
		}

		const msgBody = "@carol can you take a look"
		got, resp := sendAndGetDispatchedSlugs(t, topicID, msgBody)
		if len(got) != 0 {
			t.Fatalf("expected 0 dispatches (default skipped for conversation participant), got %v", got)
		}
		if resp.DispatchState == store.MessageDispatchNoRecipient {
			t.Errorf("expected addressed human message for participant, got dispatch_state=%q", resp.DispatchState)
		}
		if resp.Content != msgBody {
			t.Errorf("response content = %q, want %q (must not append unmentioned note)", resp.Content, msgBody)
		}
		stored, err := s.GetMessagesByIDs(ctx, []string{resp.ID})
		if err != nil || stored[resp.ID] == nil {
			t.Fatalf("GetMessagesByIDs(%s): stored=%v err=%v", resp.ID, stored, err)
		}
		if stored[resp.ID].Msg != msgBody {
			t.Errorf("stored message body = %q, want %q", stored[resp.ID].Msg, msgBody)
		}
		if stored[resp.ID].DispatchState == store.MessageDispatchNoRecipient {
			t.Errorf("stored dispatch_state = %q, want addressed", stored[resp.ID].DispatchState)
		}
		var mentionCount int
		if err := db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM webchat_mention WHERE user_id = ? AND conversation_key = ? AND message_id = ?`,
			carol.ID, topicID, resp.ID).Scan(&mentionCount); err != nil {
			t.Fatalf("query webchat_mention(carol): %v", err)
		}
		if mentionCount != 1 {
			t.Errorf("webchat_mention rows for Carol on msg %s = %d, want 1", resp.ID, mentionCount)
		}
	})

	t.Run("leading human conversation participant with later agent mention skips default and records mention", func(t *testing.T) {
		got, resp := sendAndGetDispatchedSlugs(t, topicID, "@carol please check with @lead-human-other")
		if len(got) != 1 || got[0] != otherAgent.Slug {
			t.Fatalf("expected dispatch only to [%s], got %v", otherAgent.Slug, got)
		}
		var mentionCount int
		if err := db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM webchat_mention WHERE user_id = ? AND conversation_key = ? AND message_id = ?`,
			carol.ID, topicID, resp.ID).Scan(&mentionCount); err != nil {
			t.Fatalf("query webchat_mention(carol): %v", err)
		}
		if mentionCount != 1 {
			t.Errorf("webchat_mention rows for Carol on agent-routed msg %s = %d, want 1", resp.ID, mentionCount)
		}
	})

	t.Run("leading self-mention still routes to default agent", func(t *testing.T) {
		senderUser, err := s.GetUser(ctx, DevUserID)
		if err != nil || senderUser == nil {
			senderUser = &store.User{
				ID:          DevUserID,
				Email:       "devself@example.com",
				DisplayName: "Dev Self",
				Role:        store.UserRoleAdmin,
				Status:      "active",
			}
			if cerr := s.CreateUser(ctx, senderUser); cerr != nil {
				t.Fatalf("CreateUser(dev): %v", cerr)
			}
		}
		if err := s.EnsureParticipant(ctx, &store.ConversationParticipant{
			ConversationID: topic.ConversationID,
			PrincipalKind:  "user",
			PrincipalID:    senderUser.ID,
			Role:           "member",
		}); err != nil {
			t.Fatalf("EnsureParticipant(dev): %v", err)
		}
		selfHandle := senderUser.Email
		if at := len(selfHandle); at > 0 {
			for i := 0; i < len(selfHandle); i++ {
				if selfHandle[i] == '@' {
					selfHandle = selfHandle[:i]
					break
				}
			}
		}
		got, _ := sendAndGetDispatchedSlugs(t, topicID, "@"+selfHandle+" note to self")
		if len(got) != 1 || got[0] != defaultAgent.Slug {
			t.Fatalf("expected leading self-mention @%s to route to default [%s], got %v", selfHandle, defaultAgent.Slug, got)
		}
	})

	t.Run("leading human mention with later agent mention skips default and keeps later agent", func(t *testing.T) {
		got, _ := sendAndGetDispatchedSlugs(t, topicID, "@alice can you check this with @lead-human-other")
		if len(got) != 1 || got[0] != otherAgent.Slug {
			t.Fatalf("expected dispatch only to [%s], got %v", otherAgent.Slug, got)
		}
	})

	t.Run("leading agent mention overrides default", func(t *testing.T) {
		got, _ := sendAndGetDispatchedSlugs(t, topicID, "@lead-human-other please review")
		if len(got) != 1 || got[0] != otherAgent.Slug {
			t.Fatalf("expected dispatch only to [%s], got %v", otherAgent.Slug, got)
		}
	})

	t.Run("mid-message human mention still routes to default agent", func(t *testing.T) {
		got, _ := sendAndGetDispatchedSlugs(t, topicID, "can @alice check this")
		if len(got) != 1 || got[0] != defaultAgent.Slug {
			t.Fatalf("expected dispatch to default [%s], got %v", defaultAgent.Slug, got)
		}
	})

	t.Run("leading unresolvable mention still routes to default agent", func(t *testing.T) {
		got, _ := sendAndGetDispatchedSlugs(t, topicID, "@ghost can you check this")
		if len(got) != 1 || got[0] != defaultAgent.Slug {
			t.Fatalf("expected dispatch to default [%s], got %v", defaultAgent.Slug, got)
		}
	})

	t.Run("leading human mention on topic with deleted default agent does not report unreachable", func(t *testing.T) {
		deletedTopicID := tid("lead-topic-deleted-def")
		if err := wcs.CreateTopic(ctx, WebChatTopic{
			ID:           deletedTopicID,
			ProjectID:    proj.ID,
			Name:         "leading-human-deleted-default",
			CreatedBy:    "dev",
			CreatedAt:    time.Now().UTC(),
			DefaultAgent: "nonexistent-deleted-agent",
		}); err != nil {
			t.Fatalf("CreateTopic(deleted default): %v", err)
		}
		setTopicConversationID(t, db, s, deletedTopicID, proj.ID)

		got, resp := sendAndGetDispatchedSlugs(t, deletedTopicID, "@alice please check this")
		if len(got) != 0 {
			t.Fatalf("expected 0 dispatches, got %v", got)
		}
		if resp.DispatchState == store.MessageDispatchFailed {
			t.Errorf("expected normal human-to-human message, got dispatch_state=%q (code=%q)", resp.DispatchState, resp.DispatchFailureCode)
		}
	})
}
