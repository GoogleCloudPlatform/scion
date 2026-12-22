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

package voiceproto

import (
	"context"
	"testing"
)

func TestDispatchAuthorization_ZeroAndMintInvariants(t *testing.T) {
	var nilAuth *DispatchAuthorization
	if nilAuth.Valid() {
		t.Fatal("nil DispatchAuthorization must not be valid")
	}
	zero := &DispatchAuthorization{}
	if zero.Valid() {
		t.Fatal("zero-value DispatchAuthorization must not be valid")
	}

	for _, kind := range []DispatchAuthorityKind{AuthoritySpeech, AuthorityUIGesture, AuthorityDraftConfirmed} {
		if !kind.Valid() {
			t.Fatalf("expected authority kind %q to be valid", kind)
		}
	}
	for _, bad := range []DispatchAuthorityKind{"", "recent_agent", "directory_match", "active_project", "model_confidence"} {
		if bad.Valid() {
			t.Fatalf("unexpectedly valid authority kind %q", bad)
		}
	}

	sess := NewSession(NewSimProvider(), NewSimDispatcher(nil), SessionConfig{SessionID: "vs_auth_1"})
	a1, err := sess.mintDispatchAuthorization(AuthoritySpeech, "req-1", "agent-a")
	if err != nil {
		t.Fatalf("mint a1: %v", err)
	}
	if !a1.Valid() {
		t.Fatal("minted authorization must be valid")
	}
	if a1.Kind() != AuthoritySpeech || a1.SessionID() != "vs_auth_1" || a1.RequestID() != "req-1" || a1.AgentID() != "agent-a" {
		t.Fatalf("unexpected authorization fields: kind=%q session=%q req=%q agent=%q", a1.Kind(), a1.SessionID(), a1.RequestID(), a1.AgentID())
	}

	a2, err := sess.mintDispatchAuthorization(AuthorityDraftConfirmed, "req-1", "agent-a")
	if err != nil {
		t.Fatalf("mint a2: %v", err)
	}
	if a1.Nonce() == a2.Nonce() {
		t.Fatal("distinct mints must produce distinct nonces")
	}

	if _, err := sess.mintDispatchAuthorization(DispatchAuthorityKind("recent_agent"), "req-1", ""); err == nil {
		t.Fatal("expected error for unrecognized authority kind")
	}
	if _, err := sess.mintDispatchAuthorization(AuthoritySpeech, "", ""); err == nil {
		t.Fatal("expected error for empty requestID")
	}
	var nilSess *Session
	if _, err := nilSess.mintDispatchAuthorization(AuthoritySpeech, "req-1", ""); err == nil {
		t.Fatal("expected error for nil session")
	}
}

func TestSimDispatcher_ResolveTarget_StrictVoiceAndPinned(t *testing.T) {
	ctx := context.Background()
	disp := NewSimDispatcher([]DirectoryAgent{
		{AgentID: "build-red", Project: "atlas", DisplayName: "Build Red", Allowed: true},
		{AgentID: "deploy-bot", Project: "atlas", DisplayName: "Deploy Bot", Allowed: true},
		{AgentID: "builder", Project: "alpha", DisplayName: "Builder", Allowed: true},
		{AgentID: "builder", Project: "beta", DisplayName: "Builder", Allowed: true},
		{AgentID: "secret-agent", Project: "atlas", DisplayName: "Secret Agent", Allowed: false},
	})

	// Exact spoken-normalized match.
	res, err := disp.ResolveTarget(ctx, ResolveTargetRequest{TargetHint: "build red", ProjectHint: "atlas"})
	if err != nil {
		t.Fatalf("resolve exact: %v", err)
	}
	if res.Outcome != ResolveOutcomeResolved || res.Target == nil || res.Target.AgentID != "build-red" || res.MatchKind != MatchKindExact || res.Target.Fingerprint == "" {
		t.Fatalf("unexpected exact result: %+v", res)
	}
	fp := res.Target.Fingerprint

	// Whole-token match.
	res, err = disp.ResolveTarget(ctx, ResolveTargetRequest{TargetHint: "deploy", ProjectHint: "atlas"})
	if err != nil {
		t.Fatalf("resolve token: %v", err)
	}
	if res.Outcome != ResolveOutcomeResolved || res.Target == nil || res.Target.AgentID != "deploy-bot" || res.MatchKind != MatchKindToken {
		t.Fatalf("unexpected token result: %+v", res)
	}

	// Substring-only match must NOT populate Target.
	res, err = disp.ResolveTarget(ctx, ResolveTargetRequest{TargetHint: "epl", ProjectHint: "atlas"})
	if err != nil {
		t.Fatalf("resolve substring: %v", err)
	}
	if res.Outcome != ResolveOutcomeSubstringOnly || res.Target != nil || res.MatchKind != MatchKindSubstring || len(res.Candidates) != 1 {
		t.Fatalf("substring-only must not resolve Target: %+v", res)
	}

	// Cross-project spoken collision -> ambiguous.
	res, err = disp.ResolveTarget(ctx, ResolveTargetRequest{TargetHint: "builder"})
	if err != nil {
		t.Fatalf("resolve collision: %v", err)
	}
	if res.Outcome != ResolveOutcomeAmbiguous || res.Target != nil || len(res.Candidates) != 2 {
		t.Fatalf("expected ambiguous collision: %+v", res)
	}

	// Unauthorized target -> denied.
	res, err = disp.ResolveTarget(ctx, ResolveTargetRequest{TargetHint: "secret-agent", ProjectHint: "atlas"})
	if err != nil {
		t.Fatalf("resolve unauthorized: %v", err)
	}
	if res.Outcome != ResolveOutcomeDenied || res.Target != nil {
		t.Fatalf("expected denied for unauthorized target: %+v", res)
	}

	// Pinned verification: valid, stale fingerprint, unauthorized.
	res, err = disp.ResolveTarget(ctx, ResolveTargetRequest{PinnedAgentID: "build-red", PinnedFingerprint: fp})
	if err != nil || res.Outcome != ResolveOutcomeResolved || res.Target == nil {
		t.Fatalf("expected valid pinned target: %+v err=%v", res, err)
	}
	res, err = disp.ResolveTarget(ctx, ResolveTargetRequest{PinnedAgentID: "build-red", PinnedFingerprint: "deadbeef"})
	if err != nil || res.Outcome != ResolveOutcomeStaleDestination || res.Target != nil {
		t.Fatalf("expected stale pinned target: %+v err=%v", res, err)
	}
	res, err = disp.ResolveTarget(ctx, ResolveTargetRequest{PinnedAgentID: "secret-agent"})
	if err != nil || res.Outcome != ResolveOutcomeDenied || res.Target != nil {
		t.Fatalf("expected denied pinned unauthorized target: %+v err=%v", res, err)
	}
}
