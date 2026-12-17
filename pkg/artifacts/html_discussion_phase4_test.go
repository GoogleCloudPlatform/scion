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

package artifacts

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

type htmlPhase4Host struct {
	*htmlFeatureHost
	mu          sync.Mutex
	interactive map[string]bool
	names       map[string]string
	readable    map[string]bool
}

func (h *htmlPhase4Host) IsInteractiveSession(ctx context.Context) bool {
	kind, ref, _, ok := h.Principal(ctx)
	if !ok || kind != PrincipalKindUser {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.interactive[PrincipalRef(kind, ref)]
}

func (h *htmlPhase4Host) PrincipalDisplayNames(_ context.Context, refs []string) map[string]string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make(map[string]string, len(refs))
	for _, r := range refs {
		if dn, ok := h.names[r]; ok && dn != "" {
			out[r] = dn
		}
	}
	return out
}

type phase4RecipientSubject struct {
	allowed bool
}

func (s phase4RecipientSubject) Permits(_ context.Context, _, _ string) (bool, error) {
	return s.allowed, nil
}

func (s phase4RecipientSubject) Authorize(_ context.Context, _, _ string) (bool, error) {
	return s.allowed, nil
}

func (h *htmlPhase4Host) ResolveRecipient(_ context.Context, kind, ref string) (RecipientSubject, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	allowed, ok := h.readable[PrincipalRef(kind, ref)]
	if !ok {
		return nil, nil
	}
	return phase4RecipientSubject{allowed: allowed}, nil
}

func newHTMLPhase4Fixture(t *testing.T) (*fixture, *htmlPhase4Host) {
	t.Helper()
	f := newFixture(t, false)
	fh := &htmlFeatureHost{
		fakeHost: f.host,
		features: map[string]bool{
			FeatureHTMLReviews: true,
		},
	}
	p4 := &htmlPhase4Host{
		htmlFeatureHost: fh,
		interactive:     map[string]bool{},
		names:           map[string]string{},
		readable:        map[string]bool{},
	}
	f.svc.host = p4
	return f, p4
}

func TestHTMLDiscussionPresenceRoutesAndGuards(t *testing.T) {
	f, p4 := newHTMLPhase4Fixture(t)
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	f.svc.nowFn = func() time.Time { return now }

	userAda := principal{kind: PrincipalKindUser, ref: "user-ada"}
	readOnlyBo := principal{kind: PrincipalKindUser, ref: "user-bo"}
	patUser := principal{kind: PrincipalKindUser, ref: "user-pat"}
	unnamedUser := principal{kind: PrincipalKindUser, ref: "user-unnamed"}

	f.host.allow(userAda, "project-1", PermissionRead, PermissionCreate, PermissionUpdate)
	f.host.allow(readOnlyBo, "project-1", PermissionRead)
	f.host.allow(patUser, "project-1", PermissionRead)
	f.host.allow(unnamedUser, "project-1", PermissionRead)

	p4.interactive[PrincipalRef(PrincipalKindUser, "user-ada")] = true
	p4.interactive[PrincipalRef(PrincipalKindUser, "user-bo")] = true
	p4.interactive[PrincipalRef(PrincipalKindUser, "user-unnamed")] = true
	// user-pat is NOT interactive (simulates PAT / scoped UAT).
	p4.names[PrincipalRef(PrincipalKindUser, "user-ada")] = "Ada Lovelace"
	p4.names[PrincipalRef(PrincipalKindUser, "user-bo")] = "Bo Reviewer"
	p4.readable[PrincipalRef(PrincipalKindUser, "user-ada")] = true
	p4.readable[PrincipalRef(PrincipalKindUser, "user-bo")] = true
	p4.readable[PrincipalRef(PrincipalKindUser, "user-unnamed")] = true

	artID := publishTestHTMLArtifact(t, f,
		`<html><body><div data-review-id="card">Card</div></body></html>`,
		`{"schemaVersion":1,"targets":[{"tag":"card","file":"index.html","label":"Card"}]}`,
	)
	if _, err := f.store.PutGrant(context.Background(), &Grant{
		ID:          uuid.NewString(),
		ArtifactID:  artID,
		SubjectKind: SubjectPrincipal,
		SubjectRef:  PrincipalRef(userAda.kind, userAda.ref),
		Permission:  GrantReview,
		CreatedAt:   now,
	}, MaxGrantsPerArtifact, true, &Actor{Kind: agentA.kind, Ref: agentA.ref, Authority: "owner"}); err != nil {
		t.Fatalf("PutGrant userAda: %v", err)
	}

	validTab1 := "abcdefghijklmnopqrstuv01"
	validTab2 := "abcdefghijklmnopqrstuv02"

	// SEC-6: Agent token rejected on PUT/DELETE presence with 403.
	rec := f.do(&agentA, http.MethodPut, "/api/v1/artifacts/"+artID+"/html-discussion/presence/"+validTab1,
		[]byte(`{"viewedSeq":1}`), map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("agent PUT presence = %d, want 403 (body: %s)", rec.Code, rec.Body.String())
	}
	rec = f.do(&agentA, http.MethodDelete, "/api/v1/artifacts/"+artID+"/html-discussion/presence/"+validTab1, nil, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("agent DELETE presence = %d, want 403", rec.Code)
	}

	// SEC-6: Non-interactive user (PAT/UAT) rejected with 403.
	rec = f.do(&patUser, http.MethodPut, "/api/v1/artifacts/"+artID+"/html-discussion/presence/"+validTab1,
		[]byte(`{"viewedSeq":1}`), map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("PAT PUT presence = %d, want 403", rec.Code)
	}

	// SEC-6: Invalid tabID rejected with 400.
	rec = f.do(&userAda, http.MethodPut, "/api/v1/artifacts/"+artID+"/html-discussion/presence/too-short",
		[]byte(`{"viewedSeq":1}`), map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("short tabID PUT presence = %d, want 400", rec.Code)
	}

	// Read-only browser user CAN join presence (read gate).
	rec = f.do(&readOnlyBo, http.MethodPut, "/api/v1/artifacts/"+artID+"/html-discussion/presence/"+validTab1,
		[]byte(`{"viewedSeq":1}`), map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusOK {
		t.Fatalf("read-only user PUT presence = %d: %s", rec.Code, rec.Body.String())
	}

	// Ada joins on 2 tabs; unnamedUser joins too (should be omitted from GET /presence).
	for _, tab := range []string{validTab1, validTab2} {
		rec = f.do(&userAda, http.MethodPut, "/api/v1/artifacts/"+artID+"/html-discussion/presence/"+tab,
			[]byte(`{"viewedSeq":1}`), map[string]string{"Content-Type": "application/json"})
		if rec.Code != http.StatusOK {
			t.Fatalf("ada PUT presence %s = %d: %s", tab, rec.Code, rec.Body.String())
		}
	}
	rec = f.do(&unnamedUser, http.MethodPut, "/api/v1/artifacts/"+artID+"/html-discussion/presence/"+validTab1,
		[]byte(`{"viewedSeq":1}`), map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusOK {
		t.Fatalf("unnamed PUT presence = %d", rec.Code)
	}

	// GET /presence deduplicates Ada, includes read-only Bo, omits unnamedUser (no raw ID fallback).
	getRec := f.do(&readOnlyBo, http.MethodGet, "/api/v1/artifacts/"+artID+"/html-discussion/presence", nil, nil)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET presence = %d: %s", getRec.Code, getRec.Body.String())
	}
	var roster htmlPresenceResponse
	if err := json.Unmarshal(getRec.Body.Bytes(), &roster); err != nil {
		t.Fatalf("decode presence: %v", err)
	}
	if len(roster.Participants) != 2 {
		t.Fatalf("participants = %+v, want 2 (Ada + Bo, unnamed omitted)", roster.Participants)
	}
	if roster.Participants[0].DisplayName != "Ada Lovelace" || roster.Participants[1].DisplayName != "Bo Reviewer" {
		t.Fatalf("unexpected participant names: %+v", roster.Participants)
	}
	if strings.Contains(getRec.Body.String(), "user-unnamed") || strings.Contains(getRec.Body.String(), "user-ada") {
		t.Fatalf("presence response leaked raw principal IDs: %s", getRec.Body.String())
	}

	// Stale/wrong tab cannot delete another tab's lease; Ada deleting validTab1 leaves validTab2 alive.
	rec = f.do(&userAda, http.MethodDelete, "/api/v1/artifacts/"+artID+"/html-discussion/presence/"+validTab1, nil, nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE presence = %d, want 204", rec.Code)
	}
	// Bo trying to delete Ada's validTab2 does NOT affect Ada's lease.
	rec = f.do(&readOnlyBo, http.MethodDelete, "/api/v1/artifacts/"+artID+"/html-discussion/presence/"+validTab2, nil, nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("Bo DELETE non-owned tab = %d, want 204", rec.Code)
	}
	getRec = f.do(&readOnlyBo, http.MethodGet, "/api/v1/artifacts/"+artID+"/html-discussion/presence", nil, nil)
	_ = json.Unmarshal(getRec.Body.Bytes(), &roster)
	if len(roster.Participants) != 2 {
		t.Fatalf("after deleting tab1, Ada's tab2 should still keep her in roster: %+v", roster.Participants)
	}

	// Revoking Bo's read access immediately filters Bo from GET /presence.
	p4.mu.Lock()
	p4.readable[PrincipalRef(PrincipalKindUser, "user-bo")] = false
	p4.mu.Unlock()
	getRec = f.do(&userAda, http.MethodGet, "/api/v1/artifacts/"+artID+"/html-discussion/presence", nil, nil)
	_ = json.Unmarshal(getRec.Body.Bytes(), &roster)
	if len(roster.Participants) != 1 || roster.Participants[0].DisplayName != "Ada Lovelace" {
		t.Fatalf("revoked Bo should be filtered out: %+v", roster.Participants)
	}

	// Up to 8 live tabs per principal per artifact; 9th returns 409.
	// Ada currently has 1 live tab (validTab2). Add 7 more -> 8 total.
	for i := 3; i <= 9; i++ {
		tab := fmt.Sprintf("abcdefghijklmnopqrstuv%02d", i)
		rec = f.do(&userAda, http.MethodPut, "/api/v1/artifacts/"+artID+"/html-discussion/presence/"+tab,
			[]byte(`{"viewedSeq":1}`), map[string]string{"Content-Type": "application/json"})
		if rec.Code != http.StatusOK {
			t.Fatalf("tab %d PUT = %d: %s", i, rec.Code, rec.Body.String())
		}
	}
	// Renewing an existing tab succeeds even at 8 tabs.
	rec = f.do(&userAda, http.MethodPut, "/api/v1/artifacts/"+artID+"/html-discussion/presence/"+validTab2,
		[]byte(`{"viewedSeq":1}`), map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusOK {
		t.Fatalf("renew existing tab at cap = %d, want 200", rec.Code)
	}
	// 9th distinct tab rejected with 409.
	rec = f.do(&userAda, http.MethodPut, "/api/v1/artifacts/"+artID+"/html-discussion/presence/abcdefghijklmnopqrstuv10",
		[]byte(`{"viewedSeq":1}`), map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusConflict {
		t.Fatalf("9th live tab PUT = %d, want 409 (body: %s)", rec.Code, rec.Body.String())
	}

	// Advancing clock past 45s TTL expires all leases and ReapExpiredHTMLDiscussion sweeps them.
	now = now.Add(HTMLPresenceTTL + time.Second)
	getRec = f.do(&userAda, http.MethodGet, "/api/v1/artifacts/"+artID+"/html-discussion/presence", nil, nil)
	_ = json.Unmarshal(getRec.Body.Bytes(), &roster)
	if len(roster.Participants) != 0 {
		t.Fatalf("expired leases should not appear: %+v", roster.Participants)
	}
	reaped, err := f.store.ReapExpiredHTMLDiscussion(context.Background(), now)
	if err != nil || reaped == 0 {
		t.Fatalf("ReapExpiredHTMLDiscussion = (%d, %v), want >0", reaped, err)
	}

	// SEC-3: Dedicated presence rate-limit bucket throttles presence writes with 429
	// without consuming pending or submit buckets.
	hit429 := false
	for i := 0; i < 40; i++ {
		rec = f.do(&userAda, http.MethodPut, "/api/v1/artifacts/"+artID+"/html-discussion/presence/"+validTab2,
			[]byte(`{"viewedSeq":1}`), map[string]string{"Content-Type": "application/json"})
		if rec.Code == http.StatusTooManyRequests {
			hit429 = true
			break
		}
	}
	if !hit429 {
		t.Fatalf("expected 429 from dedicated presence rate-limit bucket")
	}
	// Pending bucket must still allow writes!
	pendRec := f.do(&userAda, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/pending",
		[]byte(`{"operationId":"`+uuid.NewString()+`","viewedSeq":1,"anchor":{"kind":"element","file":"index.html","tag":"card"},"body":"still allowed"}`),
		map[string]string{"Content-Type": "application/json"})
	if pendRec.Code != http.StatusCreated {
		t.Fatalf("pending create after presence 429 = %d, want 201", pendRec.Code)
	}
}

func TestHTMLDiscussionTypedMentionsAndPerRecipientAggregation(t *testing.T) {
	f, p4 := newHTMLPhase4Fixture(t)
	now := time.Date(2026, 12, 16, 13, 0, 0, 0, time.UTC)
	f.svc.nowFn = func() time.Time { return now }

	userAda := principal{kind: PrincipalKindUser, ref: "user-ada"}
	f.host.allow(userAda, "project-1", PermissionRead, PermissionCreate, PermissionUpdate)

	p4.names[PrincipalRef(PrincipalKindUser, "user-ada")] = "Ada Lovelace"
	p4.names[PrincipalRef(PrincipalKindUser, "user-bo")] = "Bo Reviewer"
	p4.names[PrincipalRef(PrincipalKindAgent, "agent-helper")] = "Helper Bot"
	p4.names[PrincipalRef(agentA.kind, agentA.ref)] = "Owner Bot"

	p4.readable[PrincipalRef(PrincipalKindUser, "user-ada")] = true
	p4.readable[PrincipalRef(PrincipalKindUser, "user-bo")] = true
	p4.readable[PrincipalRef(PrincipalKindAgent, "agent-helper")] = true
	p4.readable[PrincipalRef(agentA.kind, agentA.ref)] = true
	p4.readable[PrincipalRef(PrincipalKindUser, "user-noaccess")] = false

	var lastCheckerCanGrant bool
	f.svc.SetMentionsChecker(func(_ context.Context, in MentionsCheckInput) MentionsCheckResponse {
		lastCheckerCanGrant = in.CallerCanGrant
		resp := MentionsCheckResponse{
			CanGrant:   in.CallerCanGrant,
			Recipients: []MentionsCheckRecipient{},
			Unresolved: []string{},
		}
		for _, p := range in.Principals {
			key := PrincipalRef(p.Kind, p.Ref)
			allowed, exists := p4.readable[key]
			if !exists {
				resp.Unresolved = append(resp.Unresolved, key)
				continue
			}
			status := "no_access"
			if allowed {
				status = "will_notify"
			}
			resp.Recipients = append(resp.Recipients, MentionsCheckRecipient{
				Kind:        p.Kind,
				Ref:         p.Ref,
				DisplayName: p4.names[key],
				Status:      status,
				CanRead:     allowed,
			})
		}
		return resp
	})

	artID := publishTestHTMLArtifact(t, f,
		`<html><body><div data-review-id="card">Card</div></body></html>`,
		`{"schemaVersion":1,"targets":[{"tag":"card","file":"index.html","label":"Card"}]}`,
	)
	if _, err := f.store.PutGrant(context.Background(), &Grant{
		ID:          uuid.NewString(),
		ArtifactID:  artID,
		SubjectKind: SubjectPrincipal,
		SubjectRef:  PrincipalRef(userAda.kind, userAda.ref),
		Permission:  GrantReview,
		CreatedAt:   now,
	}, MaxGrantsPerArtifact, true, &Actor{Kind: agentA.kind, Ref: agentA.ref, Authority: "owner"}); err != nil {
		t.Fatalf("PutGrant userAda: %v", err)
	}

	// SEC-4: Reject overlapping spans, out-of-range offsets, and missing '@' prefix.
	badCases := []struct {
		name string
		body string
		ms   []HTMLMention
	}{
		{"missing_at", "hello bo", []HTMLMention{{Kind: "user", Ref: "user-bo", Start: 6, End: 8}}},
		{"out_of_range", "hi @bo", []HTMLMention{{Kind: "user", Ref: "user-bo", Start: 3, End: 99}}},
		{"overlapping", "hi @bo", []HTMLMention{
			{Kind: "user", Ref: "user-bo", Start: 3, End: 6},
			{Kind: "agent", Ref: "agent-helper", Start: 3, End: 5},
		}},
		{"bad_kind", "hi @bo", []HTMLMention{{Kind: "group", Ref: "g1", Start: 3, End: 6}}},
	}
	for _, tc := range badCases {
		payload, _ := json.Marshal(map[string]any{
			"operationId": uuid.NewString(),
			"viewedSeq":   1,
			"anchor":      map[string]any{"kind": "element", "file": "index.html", "tag": "card"},
			"body":        tc.body,
			"mentions":    tc.ms,
		})
		rec := f.do(&userAda, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/pending",
			payload, map[string]string{"Content-Type": "application/json"})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400 (body: %s)", tc.name, rec.Code, rec.Body.String())
		}
	}

	createPending := func(body string, ms []HTMLMention) string {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{
			"operationId": uuid.NewString(),
			"viewedSeq":   1,
			"anchor":      map[string]any{"kind": "element", "file": "index.html", "tag": "card"},
			"body":        body,
			"mentions":    ms,
		})
		rec := f.do(&userAda, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/pending",
			payload, map[string]string{"Content-Type": "application/json"})
		if rec.Code != http.StatusCreated {
			t.Fatalf("create pending = %d: %s", rec.Code, rec.Body.String())
		}
		var out struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode pending: %v", err)
		}
		return out.ID
	}

	// "🎉 @bo and @owner" -> rune indices: 🎉(0) ' '(1) @(2) b(3) o(4) ' '(5) a(6) n(7) d(8) ' '(9) @(10)..(16)
	c1 := createPending("🎉 @bo and @owner", []HTMLMention{
		{Kind: "user", Ref: "user-bo", Start: 2, End: 5, DisplayName: "SPOOFED"},
		{Kind: agentA.kind, Ref: agentA.ref, Start: 10, End: 16},
	})
	c2 := createPending("Ask @helper and @ada", []HTMLMention{
		{Kind: "agent", Ref: "agent-helper", Start: 4, End: 11},
		{Kind: "user", Ref: "user-ada", Start: 16, End: 20},
	})
	c3 := createPending("Follow up @bo", []HTMLMention{
		{Kind: "user", Ref: "user-bo", Start: 10, End: 13},
	})

	// Mentioning a no_access user fails closed on submit and never grants access.
	cBad := createPending("Ping @nope", []HTMLMention{
		{Kind: "user", Ref: "user-noaccess", Start: 5, End: 10},
	})
	badSub, _ := json.Marshal(map[string]any{
		"operationId":        uuid.NewString(),
		"viewedSeq":          1,
		"expectedCurrentSeq": 1,
		"items":              []map[string]any{{"id": cBad, "expectedRev": 1}},
	})
	recBad := f.do(&userAda, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit",
		badSub, map[string]string{"Content-Type": "application/json"})
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("submit with no_access mention = %d, want 400 (body: %s)", recBad.Code, recBad.Body.String())
	}
	if lastCheckerCanGrant {
		t.Fatalf("HTML submit must always pass CallerCanGrant=false")
	}

	// Submit the 3 valid comments atomically.
	subPayload, _ := json.Marshal(map[string]any{
		"operationId":        uuid.NewString(),
		"viewedSeq":          1,
		"expectedCurrentSeq": 1,
		"items": []map[string]any{
			{"id": c1, "expectedRev": 1},
			{"id": c2, "expectedRev": 1},
			{"id": c3, "expectedRev": 1},
		},
	})
	subRec := f.do(&userAda, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit",
		subPayload, map[string]string{"Content-Type": "application/json"})
	if subRec.Code != http.StatusOK {
		t.Fatalf("submit 3 comments = %d: %s", subRec.Code, subRec.Body.String())
	}

	// Claim notices and verify exact per-recipient aggregation:
	// - agentA (owner): [c1, c2, c3] (1 notice even though also mentioned in c1)
	// - user-bo: [c1, c3]
	// - agent-helper: [c2]
	// - user-ada (submitter): 0 notices
	notices, err := f.store.ClaimDueHTMLNotices(context.Background(), now.Add(time.Second), time.Minute, 10)
	if err != nil {
		t.Fatalf("ClaimDueHTMLNotices: %v", err)
	}
	if len(notices) != 3 {
		t.Fatalf("claimed notices = %d, want 3 (owner + user-bo + agent-helper): %+v", len(notices), notices)
	}
	byRecipient := map[string][]string{}
	for _, n := range notices {
		byRecipient[PrincipalRef(n.RecipientKind, n.RecipientRef)] = n.CommentIDs
	}
	want := map[string][]string{
		PrincipalRef(agentA.kind, agentA.ref):            {c1, c2, c3},
		PrincipalRef(PrincipalKindUser, "user-bo"):       {c1, c3},
		PrincipalRef(PrincipalKindAgent, "agent-helper"): {c2},
	}
	for k, wantIDs := range want {
		got := byRecipient[k]
		if strings.Join(got, ",") != strings.Join(wantIDs, ",") {
			t.Fatalf("recipient %s commentIds = %v, want %v", k, got, wantIDs)
		}
	}

	// Verify GET /comments?ids=c1 returns server-resolved DisplayName ("Bo Reviewer", NOT "SPOOFED") (SEC-4).
	lookupRec := f.do(&userAda, http.MethodGet, "/api/v1/artifacts/"+artID+"/html-discussion/comments?version=1&ids="+c1, nil, nil)
	if lookupRec.Code != http.StatusOK {
		t.Fatalf("GET /comments = %d: %s", lookupRec.Code, lookupRec.Body.String())
	}
	var lookup htmlCommentsLookupResponse
	if err := json.Unmarshal(lookupRec.Body.Bytes(), &lookup); err != nil {
		t.Fatalf("decode lookup: %v", err)
	}
	if len(lookup.Comments) != 1 || len(lookup.Comments[0].Mentions) != 2 {
		t.Fatalf("unexpected lookup comments/mentions: %+v", lookup.Comments)
	}
	if lookup.Comments[0].Mentions[0].DisplayName != "Bo Reviewer" {
		t.Fatalf("mention[0].DisplayName = %q, want %q (must ignore client spoof)", lookup.Comments[0].Mentions[0].DisplayName, "Bo Reviewer")
	}
	if lookup.Comments[0].Mentions[1].DisplayName != "Owner Bot" {
		t.Fatalf("mention[1].DisplayName = %q, want %q", lookup.Comments[0].Mentions[1].DisplayName, "Owner Bot")
	}
}
