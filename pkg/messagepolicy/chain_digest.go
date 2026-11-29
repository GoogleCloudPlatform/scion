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

package messagepolicy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

const chainDigestDomainPrefix = "scion.message_policy.chain_digest.v1\n"

// AnswerMatchInput mirrors store.MessagePolicyAnswerMatch without importing
// pkg/store (SP1 §1.2, P4+P5 §2.2).
type AnswerMatchInput struct {
	Bool   *bool  `json:"bool,omitempty"`
	Choice string `json:"choice,omitempty"`
}

// Clone returns a deep copy of m.
func (m *AnswerMatchInput) Clone() *AnswerMatchInput {
	if m == nil {
		return nil
	}
	cp := *m
	if m.Bool != nil {
		b := *m.Bool
		cp.Bool = &b
	}
	return &cp
}

// MetricFloorInput mirrors store.MessagePolicyMetricFloor without importing
// pkg/store (SP1 §1.2, P4+P5 §2.2).
type MetricFloorInput struct {
	Metric string  `json:"metric"`
	Op     string  `json:"op"`
	Value  float64 `json:"value"`
}

// Clone returns a deep copy of f.
func (f *MetricFloorInput) Clone() *MetricFloorInput {
	if f == nil {
		return nil
	}
	cp := *f
	return &cp
}

// VerdictMappingInput mirrors store.MessagePolicyVerdictMapping without
// importing pkg/store (SP1 §1.2, P4+P5 §2.2).
type VerdictMappingInput struct {
	Question    string            `json:"question"`
	AnswerMatch *AnswerMatchInput `json:"answer_match,omitempty"`
	Metric      string            `json:"metric"`
	Op          string            `json:"op"`
	Threshold   float64           `json:"threshold"`
	Verdict     string            `json:"verdict"`
	Floor       *MetricFloorInput `json:"floor,omitempty"`
}

// Clone returns a deep copy of vm.
func (vm *VerdictMappingInput) Clone() *VerdictMappingInput {
	if vm == nil {
		return nil
	}
	cp := *vm
	cp.AnswerMatch = vm.AnswerMatch.Clone()
	cp.Floor = vm.Floor.Clone()
	return &cp
}

type canonicalChainDocument struct {
	Version           int             `json:"v"`
	Steps             []ChainStepSpec `json:"steps"`
	RejectReason      string          `json:"reject_reason,omitempty"`
	RejectRemediation string          `json:"reject_remediation,omitempty"`
}

// ComputeChainDigest computes the canonical SHA-256 chain_digest for an
// effective chain document (P4+P5 §2.4):
//
//	"sha256:" + lowercase_hex(SHA-256("scion.message_policy.chain_digest.v1\n" || canonical(effective_chain)))
//
// It covers the full ordered step list (including ids, roles, dialects, expr,
// system_one, reason, remediation, and verdict_mapping) plus reject_reason and
// reject_remediation. It never covers traces, revision, name, or mode.
func ComputeChainDigest(steps []ChainStepSpec, rejectReason, rejectRemediation string) (string, error) {
	doc := canonicalChainDocument{
		Version:           ChainVersion,
		Steps:             steps,
		RejectReason:      rejectReason,
		RejectRemediation: rejectRemediation,
	}
	canon, err := canonicalJSON(doc)
	if err != nil {
		return "", fmt.Errorf("messagepolicy: canonicalize chain for digest: %w", err)
	}
	h := sha256.New()
	_, _ = h.Write([]byte(chainDigestDomainPrefix))
	_, _ = h.Write(canon)
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

// ComputeLegacyChainDigest computes the canonical chain_digest for a legacy
// (non-chain) policy by projecting it through MapLegacyToSteps (P4+P5 §2.4).
func ComputeLegacyChainDigest(violationRule, systemOneRule, rejectReason, rejectRemediation string) (string, error) {
	steps := MapLegacyToSteps(violationRule, systemOneRule)
	return ComputeChainDigest(steps, rejectReason, rejectRemediation)
}

func canonicalJSON(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var normalized map[string]any
	if err := dec.Decode(&normalized); err != nil {
		return nil, err
	}
	return json.Marshal(normalized)
}
