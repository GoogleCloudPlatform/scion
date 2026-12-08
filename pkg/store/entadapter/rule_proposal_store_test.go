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

package entadapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

func int64Ptr(v int64) *int64 { return &v }

func seedTestTriggerForProposal(t *testing.T, cs *CompositeStore, projectID string) *store.Trigger {
	t.Helper()
	ctx := context.Background()
	tr := &store.Trigger{
		ID:            uuid.NewString(),
		ProjectID:     projectID,
		Name:          "active-trigger-" + uuid.NewString()[:8],
		Description:   "active trigger that must never be mutated by proposals",
		SourceKind:    store.TriggerSourceKindWebhook,
		SourceID:      uuid.NewString(),
		MatchTypes:    []string{"webhook.received"},
		MatchDialect:  store.TriggerDialectCEL,
		MatchRule:     `event.type == "webhook.received"`,
		ActionType:    store.TriggerActionMessage,
		ActionPayload: `{"agentId":"agent-1","message":"hello"}`,
		Status:        store.TriggerStatusActive,
	}
	if err := cs.CreateTrigger(ctx, tr); err != nil {
		t.Fatalf("CreateTrigger: %v", err)
	}
	return tr
}

func seedTestMessagePolicyForProposal(t *testing.T, cs *CompositeStore, projectID string) *store.MessagePolicy {
	t.Helper()
	ctx := context.Background()
	mp := &store.MessagePolicy{
		ID:          uuid.NewString(),
		ProjectID:   projectID,
		Name:        "active-policy-" + uuid.NewString()[:8],
		Description: "active message policy that must never be mutated by proposals",
		Enabled:     true,
		Mode:        store.MessagePolicyModeEnforce,
		Scope:       store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		Chain: &store.MessagePolicyChain{
			Version: store.MessagePolicyChainVersion,
			Steps: []store.MessagePolicyStep{
				{
					ID:      "forbid",
					Role:    store.MessagePolicyStepRoleViolation,
					Dialect: store.MessagePolicyStepDialectCEL,
					Expr:    `message.body.contains("forbidden")`,
				},
			},
		},
		OnFailed:  store.MessagePolicyOutcomeReject,
		CreatedBy: "user-1",
		UpdatedBy: "user-1",
	}
	if err := cs.CreateMessagePolicy(ctx, mp); err != nil {
		t.Fatalf("CreateMessagePolicy: %v", err)
	}
	return mp
}

func snapshotRawTriggerRow(t *testing.T, client *ent.Client, triggerID string) []byte {
	t.Helper()
	row, err := client.Trigger.Get(context.Background(), uuid.MustParse(triggerID))
	if err != nil {
		t.Fatalf("ent Trigger.Get(%s): %v", triggerID, err)
	}
	b, err := json.Marshal(row)
	if err != nil {
		t.Fatalf("json.Marshal(ent.Trigger): %v", err)
	}
	return b
}

func snapshotRawMessagePolicyRow(t *testing.T, client *ent.Client, policyID string) []byte {
	t.Helper()
	row, err := client.MessagePolicy.Get(context.Background(), uuid.MustParse(policyID))
	if err != nil {
		t.Fatalf("ent MessagePolicy.Get(%s): %v", policyID, err)
	}
	b, err := json.Marshal(row)
	if err != nil {
		t.Fatalf("json.Marshal(ent.MessagePolicy): %v", err)
	}
	return b
}

// TestRuleProposal_Property_PendingNeverMutatesActiveTrigger is the oracle /
// property test verifying that creating, listing, counting, and transitioning
// rule proposals across all verbs, both consumers (trigger and message_policy),
// and randomized payloads targeting existing active rules NEVER mutates the
// active raw rows (including json:"-" attribution/revision/ceiling columns),
// and deleting the active rules does NOT cascade-delete proposal rows.
func TestRuleProposal_Property_PendingNeverMutatesActiveTrigger(t *testing.T) {
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	ctx := context.Background()

	projectID := uuid.NewString()
	activeTrigger := seedTestTriggerForProposal(t, cs, projectID)
	activePolicy := seedTestMessagePolicyForProposal(t, cs, projectID)

	beforeTriggerBytes := snapshotRawTriggerRow(t, client, activeTrigger.ID)
	beforePolicyBytes := snapshotRawMessagePolicyRow(t, client, activePolicy.ID)

	consumers := []string{
		store.RuleProposalConsumerTrigger,
		store.RuleProposalConsumerMessagePolicy,
	}
	verbs := []string{
		store.RuleProposalVerbCreate,
		store.RuleProposalVerbUpdate,
		store.RuleProposalVerbDelete,
		store.RuleProposalVerbEnable,
		store.RuleProposalVerbModeChange,
	}
	terminalStatuses := []string{
		store.RuleProposalStatusApproved,
		store.RuleProposalStatusRejected,
		store.RuleProposalStatusWithdrawn,
		store.RuleProposalStatusStale,
		store.RuleProposalStatusExpired,
	}

	rng := rand.New(rand.NewSource(9948))
	const iterations = 60

	for i := 0; i < iterations; i++ {
		consumer := consumers[i%len(consumers)]
		verb := verbs[rng.Intn(len(verbs))]
		proposerID := fmt.Sprintf("agent-%02d", rng.Intn(5))

		// Build varied JSON object payloads with non-canonical key order and whitespace.
		payload := fmt.Sprintf(
			`{ "iter": %d , "consumer": %q, "verb": %q, "status": "paused", "enabled": false, "mode": "shadow", "name": "mutated-%d", "seq": %d }`,
			i, consumer, verb, i, rng.Intn(10000),
		)
		p := &store.RuleProposal{
			ProjectID:             projectID,
			Consumer:              consumer,
			Verb:                  verb,
			Content:               payload,
			ProposerPrincipalKind: store.DelegationPrincipalAgent,
			ProposerPrincipalID:   proposerID,
			ExpiresAt:             time.Now().UTC().Add(time.Duration(1+rng.Intn(72)) * time.Hour),
		}
		if verb != store.RuleProposalVerbCreate {
			if consumer == store.RuleProposalConsumerTrigger {
				p.TargetID = strPtr(activeTrigger.ID)
			} else {
				p.TargetID = strPtr(activePolicy.ID)
			}
			p.BaseRevision = int64Ptr(int64(1 + rng.Intn(10)))
		}

		if err := cs.CreateRuleProposal(ctx, p); err != nil {
			t.Fatalf("iter %d (consumer=%s verb=%s) CreateRuleProposal: %v", i, consumer, verb, err)
		}

		// Both active raw rows must remain byte-for-byte identical after create.
		if after := snapshotRawTriggerRow(t, client, activeTrigger.ID); !bytes.Equal(beforeTriggerBytes, after) {
			t.Fatalf("iter %d (consumer=%s verb=%s): active trigger raw row mutated after CreateRuleProposal\nbefore: %s\nafter:  %s",
				i, consumer, verb, beforeTriggerBytes, after)
		}
		if after := snapshotRawMessagePolicyRow(t, client, activePolicy.ID); !bytes.Equal(beforePolicyBytes, after) {
			t.Fatalf("iter %d (consumer=%s verb=%s): active message policy raw row mutated after CreateRuleProposal\nbefore: %s\nafter:  %s",
				i, consumer, verb, beforePolicyBytes, after)
		}

		// Randomly transition half the proposals to a terminal state.
		if rng.Intn(2) == 0 {
			nextStatus := terminalStatuses[rng.Intn(len(terminalStatuses))]
			_, ok, err := cs.TransitionRuleProposalStatus(ctx, p.ID, store.RuleProposalStatusPending, nextStatus, store.RuleProposalTransition{
				ApproverPrincipalKind: store.DelegationPrincipalUser,
				ApproverPrincipalID:   "user-reviewer-1",
				DecisionRef:           fmt.Sprintf("agent-0/D%d@1", i),
			})
			if err != nil || !ok {
				t.Fatalf("iter %d TransitionRuleProposalStatus(%s): ok=%v err=%v", i, nextStatus, ok, err)
			}
			if after := snapshotRawTriggerRow(t, client, activeTrigger.ID); !bytes.Equal(beforeTriggerBytes, after) {
				t.Fatalf("iter %d (consumer=%s verb=%s to=%s): active trigger raw row mutated after TransitionRuleProposalStatus",
					i, consumer, verb, nextStatus)
			}
			if after := snapshotRawMessagePolicyRow(t, client, activePolicy.ID); !bytes.Equal(beforePolicyBytes, after) {
				t.Fatalf("iter %d (consumer=%s verb=%s to=%s): active message policy raw row mutated after TransitionRuleProposalStatus",
					i, consumer, verb, nextStatus)
			}
		}
	}

	// Verify active rule lists still contain only the single untouched trigger & policy.
	listedTriggers, err := cs.ListTriggers(ctx, store.TriggerFilter{ProjectID: projectID}, store.ListOptions{Limit: 100})
	if err != nil {
		t.Fatalf("ListTriggers: %v", err)
	}
	if len(listedTriggers.Items) != 1 || listedTriggers.Items[0].ID != activeTrigger.ID {
		t.Fatalf("expected 1 untouched active trigger, got %d", len(listedTriggers.Items))
	}
	listedPolicies, err := cs.ListMessagePolicies(ctx, store.MessagePolicyFilter{ProjectID: projectID}, store.ListOptions{Limit: 100})
	if err != nil {
		t.Fatalf("ListMessagePolicies: %v", err)
	}
	if len(listedPolicies.Items) != 1 || listedPolicies.Items[0].ID != activePolicy.ID {
		t.Fatalf("expected 1 untouched active message policy, got %d", len(listedPolicies.Items))
	}

	// Verify NO FK cascade: deleting both active rules must leave all proposals intact.
	if err := cs.DeleteTrigger(ctx, activeTrigger.ID, 0); err != nil {
		t.Fatalf("DeleteTrigger: %v", err)
	}
	if err := cs.DeleteMessagePolicy(ctx, activePolicy.ID); err != nil {
		t.Fatalf("DeleteMessagePolicy: %v", err)
	}
	proposalsAfterDelete, err := cs.ListRuleProposals(ctx, store.RuleProposalFilter{
		ProjectID: projectID,
	}, store.ListOptions{Limit: 100})
	if err != nil {
		t.Fatalf("ListRuleProposals after deleting targets: %v", err)
	}
	if len(proposalsAfterDelete.Items) != iterations {
		t.Fatalf("expected all %d proposals to survive target deletion (no FK cascade), got %d",
			iterations, len(proposalsAfterDelete.Items))
	}
}

func TestRuleProposalStore_CreateGetValidationAndInvariants(t *testing.T) {
	s := NewRuleProposalStore(enttest.NewClient(t))
	ctx := context.Background()
	projectID := uuid.NewString()
	targetID := uuid.NewString()
	future := time.Now().UTC().Add(24 * time.Hour)

	// Valid create proposal (verb=create <=> target_id=nil && base_revision=nil),
	// preserving non-canonical JSON verbatim for deterministic digest.
	rawContent := `{  "z": 1,   "a": [true, false] }`
	createProp := &store.RuleProposal{
		ProjectID:             projectID,
		Consumer:              store.RuleProposalConsumerMessagePolicy,
		Verb:                  store.RuleProposalVerbCreate,
		Content:               rawContent,
		ProposerPrincipalKind: store.DelegationPrincipalAgent,
		ProposerPrincipalID:   uuid.NewString(),
		DecisionRef:           strPtr("agent-1/D1@1"),
		ExpiresAt:             future,
	}
	if err := s.CreateRuleProposal(ctx, createProp); err != nil {
		t.Fatalf("CreateRuleProposal(create): %v", err)
	}
	if createProp.ID == "" {
		t.Fatal("expected generated ID")
	}
	if createProp.Status != store.RuleProposalStatusPending {
		t.Fatalf("status = %q, want pending", createProp.Status)
	}
	wantDigest := store.ComputeRuleProposalDigest([]byte(rawContent))
	if createProp.ContentDigest != wantDigest {
		t.Fatalf("digest = %q, want %q", createProp.ContentDigest, wantDigest)
	}
	got, err := s.GetRuleProposal(ctx, createProp.ID)
	if err != nil {
		t.Fatalf("GetRuleProposal: %v", err)
	}
	if got.Content != rawContent {
		t.Fatalf("content altered on round-trip:\n got: %q\nwant: %q", got.Content, rawContent)
	}
	if got.TargetID != nil || got.BaseRevision != nil {
		t.Fatalf("create proposal must read back nil target_id and base_revision, got target=%v rev=%v",
			got.TargetID, got.BaseRevision)
	}
	if got.DecisionRef == nil || *got.DecisionRef != "agent-1/D1@1" {
		t.Fatalf("decision_ref = %v, want agent-1/D1@1", got.DecisionRef)
	}

	// R1 / C1 / Q2: every non-create verb accepts base_revision=1 and rejects
	// 0, -1, and math.MinInt64.
	for _, verb := range []string{
		store.RuleProposalVerbUpdate,
		store.RuleProposalVerbDelete,
		store.RuleProposalVerbEnable,
		store.RuleProposalVerbModeChange,
	} {
		okProp := &store.RuleProposal{
			ProjectID:             projectID,
			Consumer:              store.RuleProposalConsumerTrigger,
			TargetID:              strPtr(targetID),
			BaseRevision:          int64Ptr(1),
			Verb:                  verb,
			Content:               `{"name":"t1"}`,
			ContentDigest:         store.ComputeRuleProposalDigest([]byte(`{"name":"t1"}`)),
			ProposerPrincipalKind: store.DelegationPrincipalAgent,
			ProposerPrincipalID:   uuid.NewString(),
			ExpiresAt:             future,
		}
		if err := s.CreateRuleProposal(ctx, okProp); err != nil {
			t.Fatalf("CreateRuleProposal(%s, base_revision=1): %v", verb, err)
		}
		gotRev1, err := s.GetRuleProposal(ctx, okProp.ID)
		if err != nil {
			t.Fatalf("GetRuleProposal(%s, rev1): %v", verb, err)
		}
		if gotRev1.BaseRevision == nil || *gotRev1.BaseRevision != 1 {
			t.Fatalf("verb %s: expected non-nil BaseRevision == 1, got %v", verb, gotRev1.BaseRevision)
		}

		for _, badRev := range []int64{0, -1, math.MinInt64} {
			badProp := &store.RuleProposal{
				ProjectID:             projectID,
				Consumer:              store.RuleProposalConsumerTrigger,
				TargetID:              strPtr(targetID),
				BaseRevision:          int64Ptr(badRev),
				Verb:                  verb,
				Content:               `{}`,
				ProposerPrincipalKind: store.DelegationPrincipalAgent,
				ProposerPrincipalID:   "a1",
				ExpiresAt:             future,
			}
			if err := s.CreateRuleProposal(ctx, badProp); !errors.Is(err, store.ErrInvalidInput) {
				t.Fatalf("verb=%s base_revision=%d: expected ErrInvalidInput, got %v", verb, badRev, err)
			}
		}
	}

	// Invalid cases: Q1 unknown consumer, Q2 verb/target/base_revision violations,
	// bad digest, bad JSON, oversized content, non-pending status, past expiry.
	cases := []struct {
		name string
		prop *store.RuleProposal
	}{
		{
			name: "nil proposal",
			prop: nil,
		},
		{
			name: "Q1 unknown consumer",
			prop: &store.RuleProposal{
				ProjectID: projectID, Consumer: "unknown_consumer", Verb: store.RuleProposalVerbCreate,
				Content: `{}`, ProposerPrincipalKind: "agent", ProposerPrincipalID: "a1", ExpiresAt: future,
			},
		},
		{
			name: "Q2 create with target_id set",
			prop: &store.RuleProposal{
				ProjectID: projectID, Consumer: store.RuleProposalConsumerTrigger, Verb: store.RuleProposalVerbCreate,
				TargetID: strPtr(targetID), Content: `{}`, ProposerPrincipalKind: "agent", ProposerPrincipalID: "a1", ExpiresAt: future,
			},
		},
		{
			name: "Q2 create with base_revision=0 set",
			prop: &store.RuleProposal{
				ProjectID: projectID, Consumer: store.RuleProposalConsumerTrigger, Verb: store.RuleProposalVerbCreate,
				BaseRevision: int64Ptr(0), Content: `{}`, ProposerPrincipalKind: "agent", ProposerPrincipalID: "a1", ExpiresAt: future,
			},
		},
		{
			name: "Q2 update missing target_id",
			prop: &store.RuleProposal{
				ProjectID: projectID, Consumer: store.RuleProposalConsumerTrigger, Verb: store.RuleProposalVerbUpdate,
				BaseRevision: int64Ptr(1), Content: `{}`, ProposerPrincipalKind: "agent", ProposerPrincipalID: "a1", ExpiresAt: future,
			},
		},
		{
			name: "Q2 update missing base_revision",
			prop: &store.RuleProposal{
				ProjectID: projectID, Consumer: store.RuleProposalConsumerTrigger, Verb: store.RuleProposalVerbUpdate,
				TargetID: strPtr(targetID), Content: `{}`, ProposerPrincipalKind: "agent", ProposerPrincipalID: "a1", ExpiresAt: future,
			},
		},
		{
			name: "C1 update with base_revision=0",
			prop: &store.RuleProposal{
				ProjectID: projectID, Consumer: store.RuleProposalConsumerTrigger, Verb: store.RuleProposalVerbUpdate,
				TargetID: strPtr(targetID), BaseRevision: int64Ptr(0), Content: `{}`, ProposerPrincipalKind: "agent", ProposerPrincipalID: "a1", ExpiresAt: future,
			},
		},
		{
			name: "C1 update with negative base_revision",
			prop: &store.RuleProposal{
				ProjectID: projectID, Consumer: store.RuleProposalConsumerTrigger, Verb: store.RuleProposalVerbUpdate,
				TargetID: strPtr(targetID), BaseRevision: int64Ptr(-1), Content: `{}`, ProposerPrincipalKind: "agent", ProposerPrincipalID: "a1", ExpiresAt: future,
			},
		},
		{
			name: "Q2 delete missing base_revision",
			prop: &store.RuleProposal{
				ProjectID: projectID, Consumer: store.RuleProposalConsumerMessagePolicy, Verb: store.RuleProposalVerbDelete,
				TargetID: strPtr(targetID), Content: `{}`, ProposerPrincipalKind: "agent", ProposerPrincipalID: "a1", ExpiresAt: future,
			},
		},
		{
			name: "Q2 enable missing target_id",
			prop: &store.RuleProposal{
				ProjectID: projectID, Consumer: store.RuleProposalConsumerMessagePolicy, Verb: store.RuleProposalVerbEnable,
				BaseRevision: int64Ptr(2), Content: `{}`, ProposerPrincipalKind: "agent", ProposerPrincipalID: "a1", ExpiresAt: future,
			},
		},
		{
			name: "Q2 mode_change missing base_revision",
			prop: &store.RuleProposal{
				ProjectID: projectID, Consumer: store.RuleProposalConsumerMessagePolicy, Verb: store.RuleProposalVerbModeChange,
				TargetID: strPtr(targetID), Content: `{}`, ProposerPrincipalKind: "agent", ProposerPrincipalID: "a1", ExpiresAt: future,
			},
		},
		{
			name: "invalid JSON content",
			prop: &store.RuleProposal{
				ProjectID: projectID, Consumer: store.RuleProposalConsumerTrigger, Verb: store.RuleProposalVerbCreate,
				Content: `{not-json`, ProposerPrincipalKind: "agent", ProposerPrincipalID: "a1", ExpiresAt: future,
			},
		},
		{
			name: "O3 invalid UTF-8 content",
			prop: &store.RuleProposal{
				ProjectID: projectID, Consumer: store.RuleProposalConsumerTrigger, Verb: store.RuleProposalVerbCreate,
				Content: "{\"a\":\"\xff\xfe\"}", ProposerPrincipalKind: "agent", ProposerPrincipalID: "a1", ExpiresAt: future,
			},
		},
		{
			name: "O3 JSON null content",
			prop: &store.RuleProposal{
				ProjectID: projectID, Consumer: store.RuleProposalConsumerTrigger, Verb: store.RuleProposalVerbCreate,
				Content: `null`, ProposerPrincipalKind: "agent", ProposerPrincipalID: "a1", ExpiresAt: future,
			},
		},
		{
			name: "O3 JSON scalar content",
			prop: &store.RuleProposal{
				ProjectID: projectID, Consumer: store.RuleProposalConsumerTrigger, Verb: store.RuleProposalVerbCreate,
				Content: `1`, ProposerPrincipalKind: "agent", ProposerPrincipalID: "a1", ExpiresAt: future,
			},
		},
		{
			name: "O3 JSON array content",
			prop: &store.RuleProposal{
				ProjectID: projectID, Consumer: store.RuleProposalConsumerTrigger, Verb: store.RuleProposalVerbCreate,
				Content: `[1,2]`, ProposerPrincipalKind: "agent", ProposerPrincipalID: "a1", ExpiresAt: future,
			},
		},
		{
			name: "oversized content",
			prop: &store.RuleProposal{
				ProjectID: projectID, Consumer: store.RuleProposalConsumerTrigger, Verb: store.RuleProposalVerbCreate,
				Content:               `{"x":"` + strings.Repeat("a", store.MaxRuleProposalContentBytes) + `"}`,
				ProposerPrincipalKind: "agent", ProposerPrincipalID: "a1", ExpiresAt: future,
			},
		},
		{
			name: "mismatched content_digest",
			prop: &store.RuleProposal{
				ProjectID: projectID, Consumer: store.RuleProposalConsumerTrigger, Verb: store.RuleProposalVerbCreate,
				Content: `{"a":1}`, ContentDigest: "sha256:0000000000000000000000000000000000000000000000000000000000000000",
				ProposerPrincipalKind: "agent", ProposerPrincipalID: "a1", ExpiresAt: future,
			},
		},
		{
			name: "non-pending initial status",
			prop: &store.RuleProposal{
				ProjectID: projectID, Consumer: store.RuleProposalConsumerTrigger, Verb: store.RuleProposalVerbCreate,
				Content: `{}`, Status: store.RuleProposalStatusApproved,
				ProposerPrincipalKind: "agent", ProposerPrincipalID: "a1", ExpiresAt: future,
			},
		},
		{
			name: "expires_at in the past",
			prop: &store.RuleProposal{
				ProjectID: projectID, Consumer: store.RuleProposalConsumerTrigger, Verb: store.RuleProposalVerbCreate,
				Content: `{}`, ProposerPrincipalKind: "agent", ProposerPrincipalID: "a1",
				ExpiresAt: time.Now().UTC().Add(-time.Minute),
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := s.CreateRuleProposal(ctx, tc.prop)
			if !errors.Is(err, store.ErrInvalidInput) {
				t.Fatalf("expected ErrInvalidInput, got %v", err)
			}
		})
	}

	// Q1: ListRuleProposals also rejects unknown consumer with ErrInvalidInput.
	if _, err := s.ListRuleProposals(ctx, store.RuleProposalFilter{Consumer: "bogus"}, store.ListOptions{}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("ListRuleProposals(unknown consumer) expected ErrInvalidInput, got %v", err)
	}
}

func TestRuleProposalStore_ListPaginationAndPendingCount(t *testing.T) {
	s := NewRuleProposalStore(enttest.NewClient(t))
	ctx := context.Background()

	projectA := uuid.NewString()
	projectB := uuid.NewString()
	agent1 := uuid.NewString()
	agent2 := uuid.NewString()
	baseTime := time.Now().UTC().Truncate(time.Microsecond)

	// Create 5 proposals across projects, consumers, and proposers.
	specs := []struct {
		project  string
		consumer string
		proposer string
		offset   time.Duration
	}{
		{projectA, store.RuleProposalConsumerTrigger, agent1, 1 * time.Second},
		{projectA, store.RuleProposalConsumerMessagePolicy, agent1, 2 * time.Second},
		{projectA, store.RuleProposalConsumerTrigger, agent2, 3 * time.Second},
		{projectB, store.RuleProposalConsumerTrigger, agent1, 4 * time.Second},
		{projectA, store.RuleProposalConsumerTrigger, agent1, 5 * time.Second},
	}
	ids := make([]string, len(specs))
	for i, sp := range specs {
		p := &store.RuleProposal{
			ProjectID:             sp.project,
			Consumer:              sp.consumer,
			Verb:                  store.RuleProposalVerbCreate,
			Content:               fmt.Sprintf(`{"idx":%d}`, i),
			ProposerPrincipalKind: store.DelegationPrincipalAgent,
			ProposerPrincipalID:   sp.proposer,
			CreatedAt:             baseTime.Add(sp.offset),
			ExpiresAt:             baseTime.Add(24 * time.Hour),
		}
		if err := s.CreateRuleProposal(ctx, p); err != nil {
			t.Fatalf("CreateRuleProposal[%d]: %v", i, err)
		}
		ids[i] = p.ID
	}

	// CountPendingRuleProposalsByProposer: agent1 has 3 in projectA, 1 in projectB;
	// empty projectID is refused (per-agent pending cap is per project, O-d).
	cA, err := s.CountPendingRuleProposalsByProposer(ctx, projectA, agent1)
	if err != nil || cA != 3 {
		t.Fatalf("CountPending(projectA, agent1) = %d, %v; want 3", cA, err)
	}
	cB, err := s.CountPendingRuleProposalsByProposer(ctx, projectB, agent1)
	if err != nil || cB != 1 {
		t.Fatalf("CountPending(projectB, agent1) = %d, %v; want 1", cB, err)
	}
	if _, err := s.CountPendingRuleProposalsByProposer(ctx, "", agent1); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("CountPending(empty projectID, agent1): expected ErrInvalidInput, got %v", err)
	}
	if _, err := s.CountPendingRuleProposalsByProposer(ctx, uuid.Nil.String(), agent1); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("CountPending(nil UUID projectID, agent1): expected ErrInvalidInput, got %v", err)
	}

	// Transition one of agent1's projectA proposals out of pending -> count drops to 2.
	_, ok, err := s.TransitionRuleProposalStatus(ctx, ids[0], store.RuleProposalStatusPending, store.RuleProposalStatusWithdrawn, store.RuleProposalTransition{})
	if err != nil || !ok {
		t.Fatalf("Transition withdraw: ok=%v err=%v", ok, err)
	}
	cA2, err := s.CountPendingRuleProposalsByProposer(ctx, projectA, agent1)
	if err != nil || cA2 != 2 {
		t.Fatalf("CountPending after withdraw = %d, %v; want 2", cA2, err)
	}

	// Paginate projectA newest-first, page size 2 (4 rows -> 2 pages).
	page1, err := s.ListRuleProposals(ctx, store.RuleProposalFilter{ProjectID: projectA}, store.ListOptions{Limit: 2})
	if err != nil {
		t.Fatalf("List page1: %v", err)
	}
	if page1.TotalCount != 4 || len(page1.Items) != 2 || page1.NextCursor == "" {
		t.Fatalf("page1 unexpected: total=%d len=%d cursor=%q", page1.TotalCount, len(page1.Items), page1.NextCursor)
	}
	if page1.Items[0].ID != ids[4] || page1.Items[1].ID != ids[2] {
		t.Fatalf("page1 order = [%s, %s], want [%s, %s]", page1.Items[0].ID, page1.Items[1].ID, ids[4], ids[2])
	}

	page2, err := s.ListRuleProposals(ctx, store.RuleProposalFilter{ProjectID: projectA}, store.ListOptions{Limit: 2, Cursor: page1.NextCursor})
	if err != nil {
		t.Fatalf("List page2: %v", err)
	}
	if len(page2.Items) != 2 || page2.NextCursor != "" {
		t.Fatalf("page2 unexpected: len=%d cursor=%q", len(page2.Items), page2.NextCursor)
	}
	if page2.Items[0].ID != ids[1] || page2.Items[1].ID != ids[0] {
		t.Fatalf("page2 order = [%s, %s], want [%s, %s]", page2.Items[0].ID, page2.Items[1].ID, ids[1], ids[0])
	}

	// Combined filter: projectA + consumer=trigger + status=pending + proposer=agent1 -> only ids[4].
	filtered, err := s.ListRuleProposals(ctx, store.RuleProposalFilter{
		ProjectID:           projectA,
		Consumer:            store.RuleProposalConsumerTrigger,
		Status:              store.RuleProposalStatusPending,
		ProposerPrincipalID: agent1,
	}, store.ListOptions{})
	if err != nil {
		t.Fatalf("List filtered: %v", err)
	}
	if len(filtered.Items) != 1 || filtered.Items[0].ID != ids[4] {
		t.Fatalf("filtered items = %+v, want only %s", filtered.Items, ids[4])
	}
}

func TestRuleProposalStore_TransitionCAS(t *testing.T) {
	s := NewRuleProposalStore(enttest.NewClient(t))
	ctx := context.Background()

	p := &store.RuleProposal{
		ProjectID:             uuid.NewString(),
		Consumer:              store.RuleProposalConsumerTrigger,
		Verb:                  store.RuleProposalVerbCreate,
		Content:               `{"name":"cas-test"}`,
		ProposerPrincipalKind: store.DelegationPrincipalAgent,
		ProposerPrincipalID:   uuid.NewString(),
		ExpiresAt:             time.Now().UTC().Add(time.Hour),
	}
	if err := s.CreateRuleProposal(ctx, p); err != nil {
		t.Fatalf("CreateRuleProposal: %v", err)
	}

	// O1: structural single-use refuses non-pending fromStatus and pending toStatus.
	for _, tc := range []struct {
		name     string
		from, to string
	}{
		{"pending->pending", store.RuleProposalStatusPending, store.RuleProposalStatusPending},
		{"rejected->approved", store.RuleProposalStatusRejected, store.RuleProposalStatusApproved},
		{"approved->pending", store.RuleProposalStatusApproved, store.RuleProposalStatusPending},
		{"approved->rejected", store.RuleProposalStatusApproved, store.RuleProposalStatusRejected},
	} {
		res, ok, err := s.TransitionRuleProposalStatus(ctx, p.ID, tc.from, tc.to, store.RuleProposalTransition{
			ApproverPrincipalKind: store.DelegationPrincipalUser,
			ApproverPrincipalID:   "user-wrong",
		})
		if !errors.Is(err, store.ErrInvalidInput) || ok || res != nil {
			t.Fatalf("%s: got (%v, %v, %v), want (nil, false, ErrInvalidInput)", tc.name, res, ok, err)
		}
	}
	check, err := s.GetRuleProposal(ctx, p.ID)
	if err != nil {
		t.Fatalf("GetRuleProposal: %v", err)
	}
	if check.Status != store.RuleProposalStatusPending || check.ApproverPrincipalID != nil {
		t.Fatalf("row changed on refused transition: status=%q approver=%v", check.Status, check.ApproverPrincipalID)
	}

	// Valid CAS: pending -> approved sets approver, decision_ref, decided_at.
	decidedAt := time.Now().UTC().Truncate(time.Microsecond)
	updated, ok, err := s.TransitionRuleProposalStatus(ctx, p.ID, store.RuleProposalStatusPending, store.RuleProposalStatusApproved, store.RuleProposalTransition{
		ApproverPrincipalKind: store.DelegationPrincipalUser,
		ApproverPrincipalID:   "user-approver-1",
		DecisionRef:           "agent-1/D42@1",
		DecidedAt:             &decidedAt,
	})
	if err != nil || !ok || updated == nil {
		t.Fatalf("pending->approved: got (%v, %v, %v)", updated, ok, err)
	}
	if updated.Status != store.RuleProposalStatusApproved {
		t.Fatalf("status = %q, want approved", updated.Status)
	}
	if updated.ApproverPrincipalKind == nil || *updated.ApproverPrincipalKind != store.DelegationPrincipalUser {
		t.Fatalf("approver_kind = %v", updated.ApproverPrincipalKind)
	}
	if updated.ApproverPrincipalID == nil || *updated.ApproverPrincipalID != "user-approver-1" {
		t.Fatalf("approver_id = %v", updated.ApproverPrincipalID)
	}
	if updated.DecisionRef == nil || *updated.DecisionRef != "agent-1/D42@1" {
		t.Fatalf("decision_ref = %v", updated.DecisionRef)
	}
	if updated.DecidedAt == nil || !updated.DecidedAt.Equal(decidedAt) {
		t.Fatalf("decided_at = %v, want %v", updated.DecidedAt, decidedAt)
	}

	// Double transition (pending -> rejected after already approved) -> (nil, false, nil), no change.
	res2, ok2, err2 := s.TransitionRuleProposalStatus(ctx, p.ID, store.RuleProposalStatusPending, store.RuleProposalStatusRejected, store.RuleProposalTransition{
		ApproverPrincipalKind: store.DelegationPrincipalUser,
		ApproverPrincipalID:   "user-second",
	})
	if err2 != nil || ok2 || res2 != nil {
		t.Fatalf("double transition: got (%v, %v, %v), want (nil, false, nil)", res2, ok2, err2)
	}
	afterDouble, err := s.GetRuleProposal(ctx, p.ID)
	if err != nil {
		t.Fatalf("GetRuleProposal after double: %v", err)
	}
	if afterDouble.Status != store.RuleProposalStatusApproved || *afterDouble.ApproverPrincipalID != "user-approver-1" {
		t.Fatalf("row mutated on double transition: status=%q approver=%v", afterDouble.Status, afterDouble.ApproverPrincipalID)
	}

	// Missing ID -> ErrNotFound.
	_, okMissing, errMissing := s.TransitionRuleProposalStatus(ctx, uuid.NewString(), store.RuleProposalStatusPending, store.RuleProposalStatusExpired, store.RuleProposalTransition{})
	if okMissing || !errors.Is(errMissing, store.ErrNotFound) {
		t.Fatalf("missing ID: got ok=%v err=%v, want false, ErrNotFound", okMissing, errMissing)
	}
}

// TestRuleProposalStore_TransitionCAS_ConcurrentSingleWinner exercises the
// single conditional UPDATE under concurrent contention and verifies exactly
// one caller wins the pending -> terminal transition on both SQLite and Postgres.
func TestRuleProposalStore_TransitionCAS_ConcurrentSingleWinner(t *testing.T) {
	s := NewRuleProposalStore(enttest.NewClient(t))
	ctx := context.Background()

	p := &store.RuleProposal{
		ProjectID:             uuid.NewString(),
		Consumer:              store.RuleProposalConsumerTrigger,
		Verb:                  store.RuleProposalVerbCreate,
		Content:               `{"name":"concurrent-cas"}`,
		ProposerPrincipalKind: store.DelegationPrincipalAgent,
		ProposerPrincipalID:   uuid.NewString(),
		ExpiresAt:             time.Now().UTC().Add(time.Hour),
	}
	if err := s.CreateRuleProposal(ctx, p); err != nil {
		t.Fatalf("CreateRuleProposal: %v", err)
	}

	const workers = 16
	start := make(chan struct{})
	var wins atomic.Int32
	var errs atomic.Int32
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		i := i
		go func() {
			defer wg.Done()
			<-start
			toStatus := store.RuleProposalStatusApproved
			if i%2 == 1 {
				toStatus = store.RuleProposalStatusRejected
			}
			_, ok, err := s.TransitionRuleProposalStatus(ctx, p.ID, store.RuleProposalStatusPending, toStatus, store.RuleProposalTransition{
				ApproverPrincipalKind: store.DelegationPrincipalUser,
				ApproverPrincipalID:   fmt.Sprintf("user-%d", i),
			})
			if err != nil {
				errs.Add(1)
				t.Errorf("worker %d unexpected error: %v", i, err)
				return
			}
			if ok {
				wins.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if errs.Load() != 0 {
		t.Fatalf("expected 0 errors, got %d", errs.Load())
	}
	if wins.Load() != 1 {
		t.Fatalf("expected exactly 1 CAS winner out of %d concurrent workers, got %d", workers, wins.Load())
	}
}

// TestRuleProposalStore_DeleteProjectCascadeAndIdempotency verifies Q6:
// CompositeStore.DeleteProject removes the deleted project's rule_proposals
// inside the same transaction, leaves other projects' proposals untouched, and
// deleteProjectRuleProposals is idempotent when zero rows match.
func TestRuleProposalStore_DeleteProjectCascadeAndIdempotency(t *testing.T) {
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	ctx := context.Background()

	projA := &store.Project{ID: uuid.NewString(), Name: "PropProjA", Slug: "prop-proj-a-" + uuid.NewString()[:8]}
	projB := &store.Project{ID: uuid.NewString(), Name: "PropProjB", Slug: "prop-proj-b-" + uuid.NewString()[:8]}
	if err := cs.CreateProject(ctx, projA); err != nil {
		t.Fatalf("CreateProject A: %v", err)
	}
	if err := cs.CreateProject(ctx, projB); err != nil {
		t.Fatalf("CreateProject B: %v", err)
	}

	pA := &store.RuleProposal{
		ProjectID: projA.ID, Consumer: store.RuleProposalConsumerTrigger, Verb: store.RuleProposalVerbCreate,
		Content: `{"p":"a"}`, ProposerPrincipalKind: "agent", ProposerPrincipalID: "a1",
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	}
	pB := &store.RuleProposal{
		ProjectID: projB.ID, Consumer: store.RuleProposalConsumerMessagePolicy, Verb: store.RuleProposalVerbCreate,
		Content: `{"p":"b"}`, ProposerPrincipalKind: "agent", ProposerPrincipalID: "a2",
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	}
	if err := cs.CreateRuleProposal(ctx, pA); err != nil {
		t.Fatalf("CreateRuleProposal A: %v", err)
	}
	if err := cs.CreateRuleProposal(ctx, pB); err != nil {
		t.Fatalf("CreateRuleProposal B: %v", err)
	}

	if err := cs.DeleteProject(ctx, projA.ID); err != nil {
		t.Fatalf("DeleteProject A: %v", err)
	}

	if _, err := cs.GetRuleProposal(ctx, pA.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected projA proposal deleted with project, got err=%v", err)
	}
	if _, err := cs.GetRuleProposal(ctx, pB.ID); err != nil {
		t.Fatalf("expected projB proposal intact, got err=%v", err)
	}

	// Idempotent delete when zero rows remain for projA.
	projAUUID := uuid.MustParse(projA.ID)
	if err := deleteProjectRuleProposals(ctx, client, projAUUID); err != nil {
		t.Fatalf("second deleteProjectRuleProposals must be idempotent, got %v", err)
	}
}

// TestRuleProposalStore_WithTxRollback verifies O2: CreateRuleProposal and
// TransitionRuleProposalStatus participate in CompositeStore.WithTx and roll
// back cleanly when the transaction callback returns an error.
func TestRuleProposalStore_WithTxRollback(t *testing.T) {
	cs := NewCompositeStore(enttest.NewClient(t))
	ctx := context.Background()
	projectID := uuid.NewString()
	sentinel := errors.New("abort tx")

	// 1. Create inside a rolled-back tx must not persist.
	var rolledBackID string
	err := cs.WithTx(ctx, func(tx store.Store) error {
		p := &store.RuleProposal{
			ProjectID:             projectID,
			Consumer:              store.RuleProposalConsumerTrigger,
			Verb:                  store.RuleProposalVerbCreate,
			Content:               `{"tx":"create-rollback"}`,
			ProposerPrincipalKind: store.DelegationPrincipalAgent,
			ProposerPrincipalID:   "agent-tx",
			ExpiresAt:             time.Now().UTC().Add(time.Hour),
		}
		if err := tx.CreateRuleProposal(ctx, p); err != nil {
			return err
		}
		rolledBackID = p.ID
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("WithTx create rollback: expected sentinel, got %v", err)
	}
	if _, err := cs.GetRuleProposal(ctx, rolledBackID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("rolled-back CreateRuleProposal must not persist, got err=%v", err)
	}

	// 2. Transition inside a rolled-back tx must leave the proposal pending.
	committed := &store.RuleProposal{
		ProjectID:             projectID,
		Consumer:              store.RuleProposalConsumerMessagePolicy,
		Verb:                  store.RuleProposalVerbCreate,
		Content:               `{"tx":"transition-rollback"}`,
		ProposerPrincipalKind: store.DelegationPrincipalAgent,
		ProposerPrincipalID:   "agent-tx",
		ExpiresAt:             time.Now().UTC().Add(time.Hour),
	}
	if err := cs.CreateRuleProposal(ctx, committed); err != nil {
		t.Fatalf("CreateRuleProposal: %v", err)
	}
	err = cs.WithTx(ctx, func(tx store.Store) error {
		updated, ok, tErr := tx.TransitionRuleProposalStatus(ctx, committed.ID, store.RuleProposalStatusPending, store.RuleProposalStatusApproved, store.RuleProposalTransition{
			ApproverPrincipalKind: store.DelegationPrincipalUser,
			ApproverPrincipalID:   "user-tx",
			DecisionRef:           "agent-tx/D1@1",
		})
		if tErr != nil || !ok || updated == nil {
			return fmt.Errorf("unexpected transition result: ok=%v err=%v", ok, tErr)
		}
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("WithTx transition rollback: expected sentinel, got %v", err)
	}
	after, err := cs.GetRuleProposal(ctx, committed.ID)
	if err != nil {
		t.Fatalf("GetRuleProposal after tx rollback: %v", err)
	}
	if after.Status != store.RuleProposalStatusPending || after.ApproverPrincipalID != nil || after.DecidedAt != nil {
		t.Fatalf("rolled-back transition leaked state: status=%q approver=%v decidedAt=%v",
			after.Status, after.ApproverPrincipalID, after.DecidedAt)
	}
}
