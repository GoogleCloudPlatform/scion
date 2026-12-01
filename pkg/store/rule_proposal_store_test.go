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

package store

import (
	"strings"
	"testing"
)

// TestRuleProposalContentBoundCoversConsumers pins that MaxRuleProposalContentBytes
// (128 KiB) is at least as large as the largest trigger rule/actions payload
// bound (MaxTriggerActionsBytes) and message-policy rule/chain bounds
// (MaxMessagePolicyChainBytes and legacy rule + template bounds).
func TestRuleProposalContentBoundCoversConsumers(t *testing.T) {
	if MaxRuleProposalContentBytes < MaxTriggerActionsBytes {
		t.Fatalf("MaxRuleProposalContentBytes (%d) < MaxTriggerActionsBytes (%d)",
			MaxRuleProposalContentBytes, MaxTriggerActionsBytes)
	}
	if MaxRuleProposalContentBytes < MaxMessagePolicyChainBytes {
		t.Fatalf("MaxRuleProposalContentBytes (%d) < MaxMessagePolicyChainBytes (%d)",
			MaxRuleProposalContentBytes, MaxMessagePolicyChainBytes)
	}
	legacyPolicyMax := MaxMessagePolicyViolationRuleBytes +
		MaxMessagePolicySystemOneRuleBytes +
		2*MaxMessagePolicyTemplateBytes
	if MaxRuleProposalContentBytes < legacyPolicyMax {
		t.Fatalf("MaxRuleProposalContentBytes (%d) < legacy message policy max (%d)",
			MaxRuleProposalContentBytes, legacyPolicyMax)
	}
}

func TestRuleProposalValidationHelpers(t *testing.T) {
	for _, c := range []string{RuleProposalConsumerTrigger, RuleProposalConsumerMessagePolicy} {
		if !IsValidRuleProposalConsumer(c) {
			t.Errorf("expected consumer %q to be valid", c)
		}
	}
	for _, bad := range []string{"", "triggers", "policy", "unknown"} {
		if IsValidRuleProposalConsumer(bad) {
			t.Errorf("expected consumer %q to be invalid", bad)
		}
	}

	for _, v := range []string{
		RuleProposalVerbCreate,
		RuleProposalVerbUpdate,
		RuleProposalVerbDelete,
		RuleProposalVerbEnable,
		RuleProposalVerbModeChange,
	} {
		if !IsValidRuleProposalVerb(v) {
			t.Errorf("expected verb %q to be valid", v)
		}
	}
	for _, bad := range []string{"", "patch", "disable"} {
		if IsValidRuleProposalVerb(bad) {
			t.Errorf("expected verb %q to be invalid", bad)
		}
	}

	for _, st := range []string{
		RuleProposalStatusPending,
		RuleProposalStatusApproved,
		RuleProposalStatusRejected,
		RuleProposalStatusWithdrawn,
		RuleProposalStatusStale,
		RuleProposalStatusExpired,
	} {
		if !IsValidRuleProposalStatus(st) {
			t.Errorf("expected status %q to be valid", st)
		}
	}
	for _, bad := range []string{"", "active", "cancelled"} {
		if IsValidRuleProposalStatus(bad) {
			t.Errorf("expected status %q to be invalid", bad)
		}
	}

	d1 := ComputeRuleProposalDigest([]byte(`{"b":2,"a":1}`))
	d2 := ComputeRuleProposalDigest([]byte(`{"a":1,"b":2}`))
	if !strings.HasPrefix(d1, RuleProposalDigestPrefix) {
		t.Fatalf("digest %q missing prefix %q", d1, RuleProposalDigestPrefix)
	}
	if len(d1) != len(RuleProposalDigestPrefix)+64 {
		t.Fatalf("digest %q length = %d, want %d", d1, len(d1), len(RuleProposalDigestPrefix)+64)
	}
	if d1 == d2 {
		t.Fatalf("digests for differently formatted JSON bytes must differ: %q == %q", d1, d2)
	}
}
