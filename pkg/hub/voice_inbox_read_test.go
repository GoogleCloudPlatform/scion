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

package hub

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	hubdelegate "github.com/GoogleCloudPlatform/scion/pkg/hub/delegate"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	hubvoice "github.com/GoogleCloudPlatform/scion/pkg/hub/voice"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

func voiceInboxSnap(t *testing.T, f *chatFixture, kind hubvoice.CredentialKind) hubvoice.AuthSnapshot {
	t.Helper()
	u := NewAuthenticatedUser(f.member, f.member+"@test.com", "Member", "member", string(ClientTypeWeb))
	return hubvoice.AuthSnapshot{UserID: u.ID(), Identity: u, CredentialKind: kind}
}

func enableVoiceInbox(t *testing.T, f *chatFixture, voiceMode, dashboard bool) {
	t.Helper()
	setExperimentOverrides(t, f.srv, map[string]bool{
		experiments.VoiceMode: voiceMode, experiments.InboxDashboard: dashboard,
	})
}

// ----- Per-read predicate (SEC-1, SEC-2) and the per-kind gate -----

func TestVoiceInbox_ReadAllowedMatrix(t *testing.T) {
	f := newChatFixture(t)
	d := voiceDeps{s: f.srv}
	ctx := context.Background()
	human := voiceInboxSnap(t, f, hubvoice.CredentialKindInteractive)

	// inbox needs voice_mode and the dashboard.
	enableVoiceInbox(t, f, true, true)
	assert.True(t, d.InboxReadAllowed(ctx, human))
	enableVoiceInbox(t, f, true, false)
	assert.False(t, d.InboxReadAllowed(ctx, human), "dashboard off")
	enableVoiceInbox(t, f, false, true)
	assert.False(t, d.InboxReadAllowed(ctx, human), "voice mode off")
	enableVoiceInbox(t, f, true, true)

	// The credential kind is the recorded one; unset or mismatched denies.
	for name, snap := range map[string]hubvoice.AuthSnapshot{
		"unset kind":                  voiceInboxSnap(t, f, ""),
		"dev kind on a session user":  voiceInboxSnap(t, f, hubvoice.CredentialKindDev),
		"unknown kind":                voiceInboxSnap(t, f, "uat"),
		"interactive on the dev user": {UserID: DevUserID, Identity: NewDevUser(DevUserConfig{}), IsDevUser: true, CredentialKind: hubvoice.CredentialKindInteractive},
		"dev user with no kind":       {UserID: DevUserID, Identity: NewDevUser(DevUserConfig{}), IsDevUser: true},
		"scoped token identity":       {UserID: f.member, Identity: NewScopedUserIdentity(NewAuthenticatedUser(f.member, f.member+"@test.com", "M", "member", string(ClientTypeWeb)), f.projA, []string{"inbox.read"}), CredentialKind: hubvoice.CredentialKindInteractive},
		"non-principal identity":      {UserID: f.member, Identity: map[string]string{"user_id": f.member}, CredentialKind: hubvoice.CredentialKindInteractive},
		"nil identity":                {UserID: f.member, CredentialKind: hubvoice.CredentialKindInteractive},
	} {
		assert.False(t, d.InboxReadAllowed(ctx, snap), name)
	}
	assert.True(t, d.InboxReadAllowed(ctx, hubvoice.AuthSnapshot{UserID: DevUserID, Identity: NewDevUser(DevUserConfig{}), IsDevUser: true, CredentialKind: hubvoice.CredentialKindDev}), "dev + dev")

	// Standing is re-checked live: a suspended account is denied.
	u, err := f.s.GetUser(ctx, f.member)
	require.NoError(t, err)
	u.Status = "suspended"
	require.NoError(t, f.s.UpdateUser(ctx, u))
	assert.False(t, d.InboxReadAllowed(ctx, human), "suspended")
}

func TestVoiceInbox_AdmitRecordsCredentialKindWithoutIdentityFallback(t *testing.T) {
	f := newChatFixture(t)
	setExperimentOverrides(t, f.srv, map[string]bool{experiments.VoiceMode: true})
	d := voiceDeps{s: f.srv}
	u := NewAuthenticatedUser(f.member, f.member+"@test.com", "Member", "member", string(ClientTypeWeb))
	admit := func(kind CredentialKind) hubvoice.AuthSnapshot {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/voice/ws", nil)
		ctx := contextWithIdentity(r.Context(), u)
		if kind != "" {
			ctx = contextWithCredentialContext(ctx, CredentialContext{Kind: kind})
		}
		res := d.AdmitRequest(r.WithContext(authctxWithGen(ctx, f, u)))
		require.Equal(t, http.StatusOK, res.Status, res.Message)
		return res.Snapshot
	}
	assert.Equal(t, hubvoice.CredentialKindInteractive, admit(CredentialKindInteractive).CredentialKind)
	// No recorded credential: never derived from the identity.
	assert.Equal(t, hubvoice.CredentialKind(""), admit("").CredentialKind)
	// Kinds that do not pair with *AuthenticatedUser record nothing.
	for _, k := range []CredentialKind{CredentialKindUAT, CredentialKindOAuth, CredentialKindAgentJWT, CredentialKindBroker, CredentialKindDev} {
		assert.Equal(t, hubvoice.CredentialKind(""), admit(k).CredentialKind, string(k))
	}
	// A dev user pairs with dev only.
	dev := func(kind CredentialKind) hubvoice.CredentialKind {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/voice/ws", nil)
		ctx := contextWithIdentity(r.Context(), NewDevUser(DevUserConfig{}))
		if kind != "" {
			ctx = contextWithCredentialContext(ctx, CredentialContext{Kind: kind})
		}
		res := d.AdmitRequest(r.WithContext(ctx))
		require.Equal(t, http.StatusOK, res.Status)
		return res.Snapshot.CredentialKind
	}
	assert.Equal(t, hubvoice.CredentialKindDev, dev(CredentialKindDev))
	assert.Equal(t, hubvoice.CredentialKind(""), dev(""))
	assert.Equal(t, hubvoice.CredentialKind(""), dev(CredentialKindInteractive))
}

func authctxWithGen(ctx context.Context, f *chatFixture, _ *AuthenticatedUser) context.Context {
	return ctx
}

// Legacy reply-history kinds still need voice mode even when the dashboard is
// on, and an inbox request never reaches the delegate area.
func TestVoiceInbox_LegacyKindsStillNeedVoiceMode(t *testing.T) {
	f := newChatFixture(t)
	d := voiceDeps{s: f.srv}
	ctx := context.Background()
	snap := voiceInboxSnap(t, f, hubvoice.CredentialKindInteractive)

	enableVoiceInbox(t, f, false, true)
	_, err := d.ReadRecall(ctx, snap, recall.Query{Requests: []recall.FactRequest{{Kind: recall.KindProjects, Limit: 5}}})
	assert.Error(t, err, "voice mode off must still block the legacy kinds")
	enableVoiceInbox(t, f, true, true)

	// A mixed request is refused, never split or silently answered.
	for _, q := range []recall.Query{
		{Requests: []recall.FactRequest{{Kind: recall.KindInbox}, {Kind: recall.KindProjects, Limit: 5}}},
		{Requests: []recall.FactRequest{{Kind: recall.KindProjects, Limit: 5}, {Kind: recall.KindInbox}}},
		{Requests: []recall.FactRequest{{Kind: recall.KindInbox, TargetHint: "x"}}},
		{Requests: []recall.FactRequest{{Kind: recall.KindInbox, Limit: 3}}},
	} {
		facts, err := d.ReadRecall(ctx, snap, q)
		assert.ErrorIs(t, err, hubdelegate.ErrInvalidSendInput)
		assert.Nil(t, facts.Inbox)
	}
	// The delegate area itself refuses an inbox request with voice mode on.
	enableVoiceInbox(t, f, true, true)
	user := snap.Identity.(principal.Identity)
	_, err = f.srv.delegateArea().ReadRecall(ctx, user, recall.Query{Requests: []recall.FactRequest{{Kind: recall.KindInbox}}})
	assert.ErrorIs(t, err, hubdelegate.ErrInvalidSendInput)
}

// ----- Denied reads carry zero counts and no source detail (SEC-2) -----

func TestVoiceInbox_DeniedReadsAreUnavailableHereWithNoData(t *testing.T) {
	f := newChatFixture(t)
	var ran atomic.Int32
	f.srv.inboxSourcesForTest = []inboxSourceEntry{{key: InboxCategoryDecisions, run: func(context.Context, inboxViewer, int, string) InboxCategory {
		ran.Add(1)
		return InboxCategory{State: InboxStateOK, Count: 9, CountsTowardTotal: true, AgentIDs: []string{"secret-agent"}}
	}}}
	d := voiceDeps{s: f.srv}
	q := recall.Query{Requests: []recall.FactRequest{{Kind: recall.KindInbox}}}
	enableVoiceInbox(t, f, true, true)

	denied := map[string]hubvoice.AuthSnapshot{
		"unset credential kind": voiceInboxSnap(t, f, ""),
		"wrong credential kind": voiceInboxSnap(t, f, hubvoice.CredentialKindDev),
		"scoped identity": {UserID: f.member, CredentialKind: hubvoice.CredentialKindInteractive,
			Identity: NewScopedUserIdentity(NewAuthenticatedUser(f.member, f.member+"@test.com", "M", "member", string(ClientTypeWeb)), f.projA, []string{"inbox.read"})},
		"delegated agent identity": {UserID: f.member, CredentialKind: hubvoice.CredentialKindInteractive, Identity: &DelegatedAgentIdentity{}},
	}
	for name, snap := range denied {
		facts, err := d.ReadRecall(context.Background(), snap, q)
		require.NoError(t, err, name)
		assert.Equal(t, recall.StatusUnavailable, facts.Status, name)
		assert.Equal(t, "unavailable_here", facts.Reason, name)
		assert.Nil(t, facts.Inbox, name)
		assert.Empty(t, facts.Facts, name)
	}
	assert.Zero(t, ran.Load(), "no source may run, and no context may be built, for a denied read")

	// The dashboard turned off after the read began: same fixed result.
	enableVoiceInbox(t, f, true, false)
	facts, err := d.ReadRecall(context.Background(), voiceInboxSnap(t, f, hubvoice.CredentialKindInteractive), q)
	require.NoError(t, err)
	assert.Equal(t, "unavailable_here", facts.Reason)
	assert.Nil(t, facts.Inbox)
	assert.Zero(t, ran.Load())
}

// ----- End to end through the Hub seam: allowlist, binding, leak probe -----

// Breakdown values seeded outside the voice allowlist. They are four digits so
// no two-digit wall-clock field in a serialized timestamp can contain them.
const (
	leakDrafts   = 7701
	leakDMs      = 5502
	leakMentions = 6603
	leakStarred  = 8804
)

var generatedAtField = regexp.MustCompile(`"generated_at":"[^"]*"`)

// leakedTokens returns the banned substrings present in a serialized payload.
// The generated_at timestamp is wall-clock data, not seeded data, so it is
// blanked first; everything else is checked verbatim.
func leakedTokens(body string, banned []string) []string {
	body = generatedAtField.ReplaceAllString(body, `"generated_at":""`)
	var found []string
	for _, b := range banned {
		if strings.Contains(body, b) {
			found = append(found, b)
		}
	}
	return found
}

func leakyInboxSources(seen *atomic.Pointer[context.Context]) []inboxSourceEntry {
	ok := func(key string, c InboxCategory) inboxSourceEntry {
		c.State, c.CountsTowardTotal, c.Href = InboxStateOK, true, "/leak/href"
		return inboxSourceEntry{key: key, run: func(ctx context.Context, v inboxViewer, previews int, chat string) InboxCategory {
			if seen != nil && key == InboxCategoryDecisions {
				seen.Store(&ctx)
				if previews != 0 || chat != InboxChatFilterAll || v.token != nil {
					panic("voice read must use previews=0, chat=all and no token")
				}
			}
			return c
		}}
	}
	exp := time.Date(2026, 12, 25, 1, 2, 3, 0, time.UTC)
	return []inboxSourceEntry{
		ok(InboxCategoryDecisions, InboxCategory{Count: 2, Previews: []any{map[string]string{"body": "LEAK-BODY"}}}),
		ok(InboxCategoryWaiting, InboxCategory{Count: 0, AgentIDs: []string{"LEAK-AGENT-ID"}}),
		ok(InboxCategoryAgentSecrets, InboxCategory{Count: 0, NextExpiresAt: &exp, Breakdown: map[string]int{InboxBreakdownSecretsProjects: 4, InboxBreakdownAgents: 2}}),
		ok(InboxCategoryPendingSecrets, InboxCategory{}),
		ok(InboxCategoryAgentExecutions, InboxCategory{}),
		ok(InboxCategoryReviews, InboxCategory{Count: 2, Breakdown: map[string]int{
			InboxBreakdownToAddress: 1, InboxBreakdownRequested: 1, InboxBreakdownDrafts: leakDrafts}}),
		ok(InboxCategoryChat, InboxCategory{Count: 3, Breakdown: map[string]int{
			InboxBreakdownUnreadConversations: 3, InboxBreakdownDMs: leakDMs, InboxBreakdownMentions: leakMentions, InboxBreakdownStarredMessages: leakStarred}}),
	}
}

func TestVoiceInbox_ReadProjectsAllowlistOnlyAndBindsContext(t *testing.T) {
	f := newChatFixture(t)
	enableVoiceInbox(t, f, true, true)
	var seen atomic.Pointer[context.Context]
	f.srv.inboxSourcesForTest = leakyInboxSources(&seen)
	d := voiceDeps{s: f.srv}

	facts, err := d.ReadRecall(context.Background(), voiceInboxSnap(t, f, hubvoice.CredentialKindInteractive),
		recall.Query{Requests: []recall.FactRequest{{Kind: recall.KindInbox}}})
	require.NoError(t, err)
	require.Equal(t, recall.StatusOK, facts.Status)
	require.NotNil(t, facts.Inbox)
	assert.Equal(t, []string{"Two decisions need you.", "One review needs your response.", "You've been asked to review one item.", "Three unread conversations."},
		recall.RenderInboxSummary(facts.Inbox))
	assert.Equal(t, 7, facts.Inbox.Total)

	// Leak probe: nothing seeded outside the allowlist appears in anything the
	// provider payload or the serialized projection can hold.
	payload, _ := json.Marshal(facts.ModelPayload())
	dto, _ := json.Marshal(facts.Inbox.ModelPayload())
	banned := []string{"LEAK", "leak", "agentIds", "nextExpires", "7701", "5502", "6603", "8804", "href", "preview"}
	assert.Empty(t, leakedTokens(string(payload), banned), "provider payload leaked")
	assert.Empty(t, leakedTokens(string(dto), banned), "serialized projection leaked")

	// The source context carries a credential bound to the exact identity.
	cp := seen.Load()
	require.NotNil(t, cp, "the decisions source never ran")
	assert.True(t, requestCredentialBindsIdentity(*cp))
	assert.Equal(t, CredentialKindInteractive, GetCredentialContextFromContext(*cp).Kind)
	cc := GetCredentialContextFromContext(*cp)
	assert.Empty(t, cc.Scopes)
	assert.Nil(t, cc.Boundary)
	assert.Empty(t, cc.ProjectID)
	cls, tok := inboxCredentialOf(*cp)
	assert.Equal(t, inboxCredentialSession, cls)
	assert.Nil(t, tok)
}

// The reviews source needs the credential bound to the identity. Through the
// Voice binder it is never silently "unavailable"; with the identity replaced
// after binding it is, and that surfaces as a named gap, never as zero.
func TestVoiceInbox_LeakProbeIgnoresWallClockTimestamp(t *testing.T) {
	banned := []string{"7701", "5502", "6603", "8804", "55", "66", "77", "88"}
	clean := `{"generated_at":"2026-12-25T18:55:07Z","total":7}`
	assert.Empty(t, leakedTokens(clean, banned), "a colliding timestamp is not a leak")
	for _, ts := range []string{"2026-12-25T17:55:07Z", "2026-12-25T11:66:77Z", "2026-12-25T18:08:88Z"} {
		assert.Empty(t, leakedTokens(`{"generated_at":"`+ts+`"}`, banned), ts)
	}
	leaky := `{"generated_at":"2026-12-25T18:55:07Z","dms":5502}`
	assert.Equal(t, []string{"5502"}, leakedTokens(leaky, []string{"5502", "6603"}))
}

func TestVoiceInbox_BinderKeepsReviewsAvailable(t *testing.T) {
	f := newChatFixture(t)
	enableVoiceInbox(t, f, true, true)
	snap := voiceInboxSnap(t, f, hubvoice.CredentialKindInteractive)
	u := snap.Identity.(UserIdentity)
	v := inboxViewer{userID: u.ID(), user: u}

	bound := voiceInboxContext(context.Background(), snap)
	require.True(t, requestCredentialBindsIdentity(bound))
	cat := f.srv.inboxReviewsCategory(bound, v, 0, "")
	assert.NotEqual(t, InboxStateUnavailable, cat.State, "reviews must not be silently degraded")

	// The same identity copied after binding does not bind (pointer identity).
	copied := *snap.Identity.(*AuthenticatedUser)
	replaced := contextWithIdentity(bound, &copied)
	require.False(t, requestCredentialBindsIdentity(replaced))
	degraded := f.srv.inboxReviewsCategory(replaced, v, 0, "")
	assert.Equal(t, InboxStateUnavailable, degraded.State)
	cats := map[string]InboxCategory{InboxCategoryReviews: degraded}
	for _, k := range []string{InboxCategoryDecisions, InboxCategoryWaiting, InboxCategoryAgentSecrets, InboxCategoryPendingSecrets, InboxCategoryAgentExecutions, InboxCategoryChat} {
		cats[k] = InboxCategory{State: InboxStateOK}
	}
	raw := projectInboxRaw(InboxSummaryResponse{Categories: cats})
	sum := recall.ProjectInbox(raw)
	for _, g := range sum.Groups {
		if g.ID == recall.GroupReviewsToAddress || g.ID == recall.GroupReviewsRequested {
			assert.Equal(t, recall.InboxStateUnavailable, g.State)
			assert.Zero(t, g.Count)
		}
	}
	assert.Contains(t, strings.Join(recall.RenderInboxSummary(&sum), " "), "I couldn't check reviews.")
	assert.False(t, sum.Clear())
}

// voiceInboxContext is the only place that binds a credential for a Voice
// read. It is defined in auth.go (the only file family allowed to record a
// request credential context), no voice file names the setter, and it has a
// single production caller.
func TestVoiceInbox_BinderHasSingleConstructionSiteAndCaller(t *testing.T) {
	credCall := regexp.MustCompile(`(?i)contextWithCredentialContext\(|principal\.ContextWithCredentialContext\(`)
	binderCall := regexp.MustCompile(`\bvoiceInboxContext\(`)
	var credSites, binderCalls, binderDefs []string
	// pkgmove:scan-covers guardScanSubdirs
	// scanned through guardScanSubdirs: pkg/hub and every area moved out of it.
	files, err := globGuardScanDirs(".", "*.go")
	require.NoError(t, err)
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		base := filepath.Base(path)
		isVoice := strings.Contains(base, "voice") || strings.Contains(filepath.Dir(path), "voice") || strings.Contains(filepath.Dir(path), "delegate")
		for i, line := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "//") {
				continue
			}
			if isVoice && credCall.MatchString(line) {
				credSites = append(credSites, base+":"+string(rune('0'+i%10)))
			}
			if strings.Contains(line, "func voiceInboxContext(") {
				binderDefs = append(binderDefs, base)
				continue
			}
			if binderCall.MatchString(line) {
				binderCalls = append(binderCalls, base)
			}
		}
	}
	assert.Empty(t, credSites, "voice files must not record a credential context themselves: %v", credSites)
	assert.Equal(t, []string{"auth.go"}, binderDefs, "voiceInboxContext must be defined in the authentication middleware file")
	assert.Equal(t, []string{"deps_voice.go"}, binderCalls, "voiceInboxContext must have exactly one caller")
}

// ----- runInboxSources: concurrency, deadline, goroutine lifetime (SEC-3) -----

func fakeSource(key string, delay time.Duration, active *atomic.Int32, count int) inboxSourceEntry {
	return inboxSourceEntry{key: key, run: func(ctx context.Context, _ inboxViewer, _ int, _ string) InboxCategory {
		active.Add(1)
		defer active.Add(-1)
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return InboxCategory{State: InboxStateError, ErrorCode: inboxCategoryErrorCode(ctx, ctx.Err())}
		}
		return InboxCategory{State: InboxStateOK, Count: count, CountsTowardTotal: true}
	}}
}

func TestRunInboxSources_ConcurrentPartialWithinOverallAndNoLeak(t *testing.T) {
	var active atomic.Int32
	sources := []inboxSourceEntry{
		fakeSource("a", 0, &active, 1),
		fakeSource("b", 10*time.Second, &active, 2), // never finishes in time
		fakeSource("c", 10*time.Second, &active, 3),
		fakeSource("d", 5*time.Millisecond, &active, 4),
	}
	start := time.Now()
	got := runInboxSources(context.Background(), sources, inboxViewer{}, inboxRunOpts{concurrent: true, overall: 150 * time.Millisecond})
	assert.Less(t, time.Since(start), 2*time.Second, "must return by the overall deadline")
	require.Len(t, got, 4)
	assert.Equal(t, 1, got["a"].Count)
	assert.Equal(t, 4, got["d"].Count)
	for _, k := range []string{"b", "c"} {
		assert.Equal(t, InboxStateError, got[k].State, k)
		assert.Equal(t, InboxErrorTimeout, got[k].ErrorCode, k)
		assert.Zero(t, got[k].Count, k)
		assert.NotNil(t, got[k].Previews)
	}
	// Returning cancels the per-call context, so the slow runners stop.
	require.Eventually(t, func() bool { return active.Load() == 0 }, 2*time.Second, 5*time.Millisecond, "runner goroutines leaked past return")
}

func TestRunInboxSources_ContextCancelStopsRunnersAndReportsTimeouts(t *testing.T) {
	var active atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	sources := []inboxSourceEntry{fakeSource("a", 10*time.Second, &active, 1), fakeSource("b", 10*time.Second, &active, 2)}
	done := make(chan map[string]InboxCategory, 1)
	go func() {
		done <- runInboxSources(ctx, sources, inboxViewer{}, inboxRunOpts{concurrent: true, overall: time.Minute})
	}()
	require.Eventually(t, func() bool { return active.Load() == 2 }, time.Second, time.Millisecond)
	cancel()
	select {
	case got := <-done:
		assert.Equal(t, InboxErrorTimeout, got["a"].ErrorCode)
		assert.Equal(t, InboxErrorTimeout, got["b"].ErrorCode)
	case <-time.After(2 * time.Second):
		t.Fatal("runner did not return after the context was cancelled")
	}
	require.Eventually(t, func() bool { return active.Load() == 0 }, 2*time.Second, 5*time.Millisecond)
}

func TestRunInboxSources_SlowEarlySourcesDoNotStarveLaterOnes(t *testing.T) {
	// Three slow early sources (the real order puts the important groups last).
	var active atomic.Int32
	sources := []inboxSourceEntry{
		fakeSource("slow1", 300*time.Millisecond, &active, 0),
		fakeSource("slow2", 300*time.Millisecond, &active, 0),
		fakeSource("slow3", 300*time.Millisecond, &active, 0),
		fakeSource("reviews", 0, &active, 1),
		fakeSource("chat", 0, &active, 3),
		fakeSource("decisions", 0, &active, 2),
	}
	start := time.Now()
	got := runInboxSources(context.Background(), sources, inboxViewer{}, inboxRunOpts{concurrent: true, overall: 2 * time.Second})
	assert.Less(t, time.Since(start), 900*time.Millisecond, "concurrent run costs the slowest source, not the sum")
	assert.Equal(t, 2, got["decisions"].Count)
	assert.Equal(t, 3, got["chat"].Count)
	assert.Equal(t, 1, got["reviews"].Count)
}

func TestRunInboxSources_SequentialModeIsTheHTTPBehaviour(t *testing.T) {
	var order []string
	var mu sync.Mutex
	mk := func(key string) inboxSourceEntry {
		return inboxSourceEntry{key: key, run: func(context.Context, inboxViewer, int, string) InboxCategory {
			mu.Lock()
			order = append(order, key)
			mu.Unlock()
			return InboxCategory{State: InboxStateOK}
		}}
	}
	got := runInboxSources(context.Background(), []inboxSourceEntry{mk("x"), mk("y"), mk("z")}, inboxViewer{}, inboxRunOpts{previews: 3, chatFilter: "dms"})
	assert.Equal(t, []string{"x", "y", "z"}, order)
	assert.Len(t, got, 3)
	for _, c := range got {
		assert.NotNil(t, c.Previews)
	}
}

// Real sources, real authorization and chat memos, run concurrently. This is
// the -race evidence that the shared memos are safe for the Voice runner.
func TestVoiceInbox_RealSourcesConcurrentlyShareMemosRaceFree(t *testing.T) {
	f := newChatFixture(t)
	setInboxDashboardExperiment(t, f.srv, true)
	u, err := f.s.GetUser(context.Background(), f.member)
	require.NoError(t, err)
	snap := voiceInboxSnap(t, f, hubvoice.CredentialKindInteractive)
	ident := snap.Identity.(UserIdentity)
	ctx := voiceInboxContext(context.Background(), snap)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			raw := buildVoiceInboxRaw(ctx, f.srv, inboxViewer{userID: u.ID, user: ident})
			sum := recall.ProjectInbox(raw)
			assert.Len(t, sum.Groups, 8)
		}()
	}
	wg.Wait()
}

// Voice reads bypass inboxSummaryFlight: concurrent identical asks each run
// their own sources, and cancellation propagates (the flight detaches it).
func TestVoiceInbox_BypassesSummaryFlight(t *testing.T) {
	f := newChatFixture(t)
	enableVoiceInbox(t, f, true, true)
	var runs atomic.Int32
	gate := make(chan struct{})
	f.srv.inboxSourcesForTest = []inboxSourceEntry{{key: InboxCategoryDecisions, run: func(ctx context.Context, _ inboxViewer, _ int, _ string) InboxCategory {
		runs.Add(1)
		select {
		case <-gate:
		case <-ctx.Done():
		}
		return InboxCategory{State: InboxStateOK, Count: 1, CountsTowardTotal: true}
	}}}
	d := voiceDeps{s: f.srv}
	snap := voiceInboxSnap(t, f, hubvoice.CredentialKindInteractive)
	q := recall.Query{Requests: []recall.FactRequest{{Kind: recall.KindInbox}}}
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := d.ReadRecall(context.Background(), snap, q)
			assert.NoError(t, err)
		}()
	}
	require.Eventually(t, func() bool { return runs.Load() == 3 }, 2*time.Second, time.Millisecond, "identical Voice reads were coalesced")
	close(gate)
	wg.Wait()

	// A cancelled turn context stops the read promptly.
	gate2 := make(chan struct{})
	defer close(gate2)
	f.srv.inboxSourcesForTest = []inboxSourceEntry{{key: InboxCategoryDecisions, run: func(ctx context.Context, _ inboxViewer, _ int, _ string) InboxCategory {
		<-ctx.Done()
		return InboxCategory{State: InboxStateError, ErrorCode: InboxErrorTimeout}
	}}}
	cctx, cancel := context.WithCancel(context.Background())
	res := make(chan recall.Facts, 1)
	go func() {
		facts, _ := d.ReadRecall(cctx, snap, q)
		res <- facts
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case facts := <-res:
		require.NotNil(t, facts.Inbox)
		assert.False(t, facts.Inbox.AnyOK())
	case <-time.After(2 * time.Second):
		t.Fatal("cancel did not propagate to the Voice read")
	}
}

func TestVoiceInbox_PartialTimeoutSlowChatIsPartialNotCleared(t *testing.T) {
	f := newChatFixture(t)
	enableVoiceInbox(t, f, true, true)
	zero := func(key string) inboxSourceEntry {
		return inboxSourceEntry{key: key, run: func(context.Context, inboxViewer, int, string) InboxCategory {
			c := InboxCategory{State: InboxStateOK, CountsTowardTotal: true}
			if key == InboxCategoryReviews {
				c.Breakdown = map[string]int{InboxBreakdownToAddress: 0, InboxBreakdownRequested: 0}
			}
			return c
		}}
	}
	f.srv.inboxSourcesForTest = []inboxSourceEntry{
		zero(InboxCategoryDecisions), zero(InboxCategoryReviews), zero(InboxCategoryWaiting),
		zero(InboxCategoryAgentSecrets), zero(InboxCategoryPendingSecrets), zero(InboxCategoryAgentExecutions),
		{key: InboxCategoryChat, run: func(ctx context.Context, _ inboxViewer, _ int, _ string) InboxCategory {
			<-ctx.Done() // slower than the per-category timeout
			return InboxCategory{State: InboxStateError, ErrorCode: inboxCategoryErrorCode(ctx, ctx.Err())}
		}},
	}
	start := time.Now()
	facts, err := voiceDeps{s: f.srv}.ReadRecall(context.Background(), voiceInboxSnap(t, f, hubvoice.CredentialKindInteractive),
		recall.Query{Requests: []recall.FactRequest{{Kind: recall.KindInbox}}})
	require.NoError(t, err)
	assert.Less(t, time.Since(start), 2200*time.Millisecond+500*time.Millisecond)
	require.Equal(t, recall.StatusOK, facts.Status, "a slow source is a partial read, not a lookup timeout")
	require.NotNil(t, facts.Inbox)
	assert.True(t, facts.Inbox.Partial())
	assert.False(t, facts.Inbox.Clear())
	assert.Equal(t, []string{"I couldn't check chat.", "Nothing else is pending."}, recall.RenderInboxSummary(facts.Inbox))
}

// ----- Shared golden fixture (Go side of the Go/TS projection parity) -----

func TestVoiceInbox_GoldenProjectionFixture(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "voiceproto", "recall", "testdata", "inbox_projection.json"))
	require.NoError(t, err)
	var fx struct {
		Cases []struct {
			Name     string               `json:"name"`
			Input    InboxSummaryResponse `json:"input"`
			Expected struct {
				GeneratedAt string   `json:"generated_at"`
				Partial     bool     `json:"partial"`
				Complete    bool     `json:"complete"`
				Total       int      `json:"total"`
				TotalCapped bool     `json:"total_capped"`
				Summary     []string `json:"summary"`
				Groups      []struct {
					ID     string `json:"id"`
					State  string `json:"state"`
					Count  int    `json:"count"`
					Capped bool   `json:"capped"`
				} `json:"groups"`
			} `json:"expected"`
		} `json:"cases"`
	}
	require.NoError(t, json.Unmarshal(raw, &fx))
	require.NotEmpty(t, fx.Cases)
	for _, c := range fx.Cases {
		t.Run(c.Name, func(t *testing.T) {
			sum := recall.ProjectInbox(projectInboxRaw(c.Input))
			require.Len(t, sum.Groups, len(c.Expected.Groups))
			for i, g := range c.Expected.Groups {
				assert.Equal(t, recall.InboxGroup{ID: recall.InboxGroupID(g.ID), State: recall.InboxGroupState(g.State), Count: g.Count, Capped: g.Capped}, sum.Groups[i], g.ID)
			}
			assert.Equal(t, c.Expected.Total, sum.Total)
			assert.Equal(t, c.Expected.TotalCapped, sum.TotalCapped)
			assert.Equal(t, c.Expected.Complete, sum.Complete)
			assert.Equal(t, c.Expected.Partial, sum.Partial())
			assert.Equal(t, c.Expected.GeneratedAt, sum.GeneratedAt.Format(time.RFC3339))
			got := recall.RenderInboxSummary(&sum)
			if len(got) != 0 || len(c.Expected.Summary) != 0 {
				assert.True(t, slices.Equal(got, c.Expected.Summary), "summary = %q, want %q", got, c.Expected.Summary)
			}
		})
	}
}

var _ = errors.New
