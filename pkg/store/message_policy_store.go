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
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

// MessagePolicyMode enumerates enforcement modes on a project message policy
// (consumer design §5.3). New policies default to MessagePolicyModeShadow.
const (
	MessagePolicyModeShadow  = "shadow"
	MessagePolicyModeEnforce = "enforce"
)

// MessagePolicyOutcome enumerates configured fallback outcomes for uncertain or
// failed evaluations (consumer design §§4.4, 5.3).
const (
	MessagePolicyOutcomeAdmit  = "admit"
	MessagePolicyOutcomeReject = "reject"
)

// MessagePolicyClass enumerates evaluation classes recorded on a
// MessagePolicyDecision (consumer design §§5.5, 5.8).
const (
	MessagePolicyClassPass      = "pass"
	MessagePolicyClassViolation = "violation"
	MessagePolicyClassUncertain = "uncertain"
	MessagePolicyClassFailed    = "failed"
)

// MessagePolicyDecisionAction enumerates actions recorded on a
// MessagePolicyDecision (consumer design §5.8).
const (
	MessagePolicyActionAdmitted = "admitted"
	MessagePolicyActionRejected = "rejected"
	MessagePolicyActionShadow   = "shadow"
)

// MessagePolicySurface constants identify outbound agent message hook surfaces
// (consumer design §§5.2, 5.3). Only agent_to_user and agent_to_conversation
// have hooks in M1 (H2); the remaining surfaces are reserved for M3 (H1/H3).
const (
	MessagePolicySurfaceAgentToUser         = "agent_to_user"
	MessagePolicySurfaceAgentToConversation = "agent_to_conversation"
	MessagePolicySurfaceAgentDM             = "agent_dm"
	MessagePolicySurfaceGroupPost           = "group_post"
	MessagePolicySurfaceGroupSet            = "group_set"
	MessagePolicySurfaceMentionFanout       = "mention_fanout"
	MessagePolicySurfaceMentionDelivery     = "mention_delivery"
)

// Operational caps and retention defaults for message policies and decisions
// (consumer design §§5.3, 5.8).
const (
	MaxMessagePoliciesPerProject               = 50
	MaxActiveMatchingMessagePolicies           = 10
	MaxMessagePolicyNameLen                    = 63
	MaxMessagePolicyViolationRuleBytes         = 4096
	MaxMessagePolicySystemOneRuleBytes         = 16384
	MaxMessagePolicyTemplateBytes              = 1024
	DefaultMessagePolicyDecisionMaxAge         = 7 * 24 * time.Hour
	DefaultMaxMessagePolicyDecisionsPerProject = 100_000

	// MessagePolicyChainVersion is the current version of the versioned
	// MessagePolicyChain JSON document stored in message_policies.chain.
	MessagePolicyChainVersion          = 1
	MaxMessagePolicyChainSteps         = 8
	MaxMessagePolicyChainJudgmentSteps = 2
	MaxMessagePolicyChainBytes         = 64 * 1024

	// MessagePolicyStepRole constants enumerate ordered chain step roles (SP1 §1.2).
	MessagePolicyStepRoleGuard     = "guard"
	MessagePolicyStepRoleViolation = "violation"
	MessagePolicyStepRoleJudgment  = "judgment"

	// MessagePolicyStepDialect constants enumerate chain step dialects (SP1 §1.2).
	MessagePolicyStepDialectCEL       = "cel"
	MessagePolicyStepDialectSystemOne = "system_one"

	// MessagePolicyChainSource constants distinguish authored chains from
	// read-time mapped legacy policies on GET responses (SP1 §1.2).
	MessagePolicyChainSourceAuthored     = "authored"
	MessagePolicyChainSourceLegacyMapped = "legacy_mapped"

	// MutationTypeMessagePolicyLegacyDeleted is the MutationAudit mutation_type
	// recorded for each old-format (chain IS NULL) message policy deleted by
	// startup cleanup.
	MutationTypeMessagePolicyLegacyDeleted = "message_policy.legacy_deleted"

	// MutationTypeMessagePolicyFlagFoldActivated is the MutationAudit
	// mutation_type recorded once per previously-gated chain policy when
	// hub.message_policy_chains is folded into hub.message_policies.
	MutationTypeMessagePolicyFlagFoldActivated = "message_policy.flag_fold_activated"

	// HubSettingsMessagePolicyFlagFoldSection is the non-operational
	// hub_settings section recording that AuditFlagFoldedMessagePolicies has
	// completed. Older binaries ignore unregistered non-operational sections.
	HubSettingsMessagePolicyFlagFoldSection = "migration:message_policy_chains_flag_fold"
)

// IsValidMessagePolicyName reports whether name is a canonical slug suitable
// for a project message policy (1..63 lowercase ASCII letters/digits separated
// by single hyphens, e.g. "no-prose-choices").
func IsValidMessagePolicyName(name string) bool {
	return name != "" && len(name) <= MaxMessagePolicyNameLen && api.Slugify(name) == name
}

// IsValidMessagePolicyMode reports whether mode is a valid policy enforcement
// mode ("shadow" or "enforce").
func IsValidMessagePolicyMode(mode string) bool {
	return mode == MessagePolicyModeShadow || mode == MessagePolicyModeEnforce
}

// IsValidMessagePolicyOutcome reports whether outcome is a valid fallback
// outcome ("admit" or "reject").
func IsValidMessagePolicyOutcome(outcome string) bool {
	return outcome == MessagePolicyOutcomeAdmit || outcome == MessagePolicyOutcomeReject
}

// IsValidMessagePolicyClass reports whether class is a valid evaluation class.
func IsValidMessagePolicyClass(class string) bool {
	switch class {
	case MessagePolicyClassPass,
		MessagePolicyClassViolation,
		MessagePolicyClassUncertain,
		MessagePolicyClassFailed:
		return true
	default:
		return false
	}
}

// IsValidMessagePolicyDecisionAction reports whether action is a valid
// recorded decision action ("admitted", "rejected", or "shadow").
func IsValidMessagePolicyDecisionAction(action string) bool {
	switch action {
	case MessagePolicyActionAdmitted,
		MessagePolicyActionRejected,
		MessagePolicyActionShadow:
		return true
	default:
		return false
	}
}

// MessagePolicySenderSelector restricts which agent senders a policy governs.
// When AllAgents is true or AgentIDs is empty, all agents in the project match.
type MessagePolicySenderSelector struct {
	AgentIDs  []string `json:"agent_ids,omitempty"`
	AllAgents bool     `json:"all_agents,omitempty"`
}

// Clone returns a deep copy of s.
func (s MessagePolicySenderSelector) Clone() MessagePolicySenderSelector {
	var ids []string
	if len(s.AgentIDs) > 0 {
		ids = slices.Clone(s.AgentIDs)
	}
	return MessagePolicySenderSelector{
		AgentIDs:  ids,
		AllAgents: s.AllAgents,
	}
}

// MessagePolicyRecipientSelector restricts which recipients a policy governs.
// Kinds may include "agent", "user", or "conversation" (M1 authoring refuses
// "agent" and non-empty AgentIDs because agent deliveries are M3 territory).
type MessagePolicyRecipientSelector struct {
	Kinds    []string `json:"kinds,omitempty"`
	AgentIDs []string `json:"agent_ids,omitempty"`
}

// Clone returns a deep copy of r.
func (r MessagePolicyRecipientSelector) Clone() MessagePolicyRecipientSelector {
	var kinds, ids []string
	if len(r.Kinds) > 0 {
		kinds = slices.Clone(r.Kinds)
	}
	if len(r.AgentIDs) > 0 {
		ids = slices.Clone(r.AgentIDs)
	}
	return MessagePolicyRecipientSelector{
		Kinds:    kinds,
		AgentIDs: ids,
	}
}

// MessagePolicyScope defines the surfaces and sender/recipient selectors
// governed by a MessagePolicy (consumer design §5.3). Contains no time.Time
// fields so it serializes cleanly in Ent JSON columns across SQLite and
// PostgreSQL.
type MessagePolicyScope struct {
	Surfaces  []string                       `json:"surfaces"`
	Sender    MessagePolicySenderSelector    `json:"sender,omitempty"`
	Recipient MessagePolicyRecipientSelector `json:"recipient,omitempty"`
}

// Clone returns a deep copy of sc.
func (sc MessagePolicyScope) Clone() MessagePolicyScope {
	var surfaces []string
	if len(sc.Surfaces) > 0 {
		surfaces = slices.Clone(sc.Surfaces)
	}
	return MessagePolicyScope{
		Surfaces:  surfaces,
		Sender:    sc.Sender.Clone(),
		Recipient: sc.Recipient.Clone(),
	}
}

// Matches reports whether sc covers a send on surface from senderAgentID to a
// recipient of recipientKind (and recipientAgentID when recipientKind == "agent").
func (sc MessagePolicyScope) Matches(surface, senderAgentID, recipientKind, recipientAgentID string) bool {
	if !slices.Contains(sc.Surfaces, surface) {
		return false
	}
	if !sc.Sender.AllAgents && len(sc.Sender.AgentIDs) > 0 {
		if !slices.Contains(sc.Sender.AgentIDs, senderAgentID) {
			return false
		}
	}
	if len(sc.Recipient.Kinds) > 0 {
		if !slices.Contains(sc.Recipient.Kinds, recipientKind) {
			return false
		}
	}
	if len(sc.Recipient.AgentIDs) > 0 {
		if recipientKind != "agent" || !slices.Contains(sc.Recipient.AgentIDs, recipientAgentID) {
			return false
		}
	}
	return true
}

// MessagePolicyAnswerMatch matches a System One question's typed answer
// primitive in a declarative VerdictMapping (SP1 §1.2).
type MessagePolicyAnswerMatch struct {
	Bool   *bool  `json:"bool,omitempty"`
	Choice string `json:"choice,omitempty"`
}

// Clone returns a deep copy of m.
func (m *MessagePolicyAnswerMatch) Clone() *MessagePolicyAnswerMatch {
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

// MessagePolicyMetricFloor specifies an optional confidence/metric floor for a
// declarative VerdictMapping (SP1 §1.2).
type MessagePolicyMetricFloor struct {
	Metric string  `json:"metric"`
	Op     string  `json:"op"`
	Value  float64 `json:"value"`
}

// Clone returns a deep copy of f.
func (f *MessagePolicyMetricFloor) Clone() *MessagePolicyMetricFloor {
	if f == nil {
		return nil
	}
	cp := *f
	return &cp
}

// MessagePolicyVerdictMapping specifies declarative direct-verdict thresholds
// on a judgment step (SP1 §1.2).
type MessagePolicyVerdictMapping struct {
	Question    string                    `json:"question"`
	AnswerMatch *MessagePolicyAnswerMatch `json:"answer_match,omitempty"`
	Metric      string                    `json:"metric"`
	Op          string                    `json:"op"`
	Threshold   float64                   `json:"threshold"`
	Verdict     string                    `json:"verdict"`
	Floor       *MessagePolicyMetricFloor `json:"floor,omitempty"`
}

// Clone returns a deep copy of vm.
func (vm *MessagePolicyVerdictMapping) Clone() *MessagePolicyVerdictMapping {
	if vm == nil {
		return nil
	}
	cp := *vm
	cp.AnswerMatch = vm.AnswerMatch.Clone()
	cp.Floor = vm.Floor.Clone()
	return &cp
}

// MessagePolicyStep is a single ordered step inside a MessagePolicyChain
// (SP1 §1.2).
type MessagePolicyStep struct {
	ID             string                       `json:"id"`
	Role           string                       `json:"role"`
	Dialect        string                       `json:"dialect"`
	Expr           string                       `json:"expr,omitempty"`
	SystemOne      json.RawMessage              `json:"system_one,omitempty"`
	Reason         string                       `json:"reason,omitempty"`
	Remediation    string                       `json:"remediation,omitempty"`
	VerdictMapping *MessagePolicyVerdictMapping `json:"verdict_mapping,omitempty"`
}

// Clone returns a deep copy of s.
func (s MessagePolicyStep) Clone() MessagePolicyStep {
	cp := s
	if len(s.SystemOne) > 0 {
		cp.SystemOne = slices.Clone(s.SystemOne)
	} else {
		cp.SystemOne = nil
	}
	cp.VerdictMapping = s.VerdictMapping.Clone()
	return cp
}

// MessagePolicyChain holds the versioned ordered rule chain document stored in
// the nullable JSON `chain` column on message_policies (SP1 §1.2).
// When non-nil on a MessagePolicy, legacy columns (violation_rule,
// system_one_rule, reject_reason, reject_remediation) carry a fail-closed
// downgrade sentinel and are ignored by this binary.
type MessagePolicyChain struct {
	Version           int                 `json:"v"`
	Steps             []MessagePolicyStep `json:"steps"`
	RejectReason      string              `json:"reject_reason,omitempty"`
	RejectRemediation string              `json:"reject_remediation,omitempty"`
}

// Clone returns a deep copy of c.
func (c *MessagePolicyChain) Clone() *MessagePolicyChain {
	if c == nil {
		return nil
	}
	cp := *c
	if len(c.Steps) > 0 {
		cp.Steps = make([]MessagePolicyStep, len(c.Steps))
		for i, st := range c.Steps {
			cp.Steps[i] = st.Clone()
		}
	} else {
		cp.Steps = nil
	}
	return &cp
}

// MessagePolicy is a project-scoped message admission policy record
// (consumer design §5.3).
type MessagePolicy struct {
	ID                string              `json:"id"`
	ProjectID         string              `json:"project_id"`
	Name              string              `json:"name"`
	Description       string              `json:"description,omitempty"`
	Enabled           bool                `json:"enabled"`
	Mode              string              `json:"mode"`
	Scope             MessagePolicyScope  `json:"scope"`
	ViolationRule     string              `json:"violation_rule,omitempty"`
	SystemOneRule     string              `json:"system_one_rule,omitempty"`
	SystemOneRefs     []string            `json:"system_one_refs,omitempty"`
	Chain             *MessagePolicyChain `json:"chain,omitempty"`
	OnUncertain       string              `json:"on_uncertain,omitempty"`
	OnFailed          string              `json:"on_failed"`
	OnFailedReasons   map[string]string   `json:"on_failed_reasons,omitempty"`
	RejectReason      string              `json:"reject_reason,omitempty"`
	RejectRemediation string              `json:"reject_remediation,omitempty"`
	Revision          int64               `json:"revision"`
	CreatedBy         string              `json:"created_by,omitempty"`
	UpdatedBy         string              `json:"updated_by,omitempty"`
	CreatedAt         time.Time           `json:"created_at"`
	UpdatedAt         time.Time           `json:"updated_at"`
}

// HasChain reports whether p is a chain-native policy (nullable chain column
// is non-nil).
func (p *MessagePolicy) HasChain() bool {
	return p != nil && p.Chain != nil
}

// Clone returns a deep copy of p.
func (p *MessagePolicy) Clone() *MessagePolicy {
	if p == nil {
		return nil
	}
	cp := *p
	cp.Scope = p.Scope.Clone()
	cp.Chain = p.Chain.Clone()
	if len(p.SystemOneRefs) > 0 {
		cp.SystemOneRefs = slices.Clone(p.SystemOneRefs)
	} else {
		cp.SystemOneRefs = nil
	}
	if len(p.OnFailedReasons) > 0 {
		cp.OnFailedReasons = make(map[string]string, len(p.OnFailedReasons))
		for k, v := range p.OnFailedReasons {
			cp.OnFailedReasons[k] = v
		}
	} else {
		cp.OnFailedReasons = nil
	}
	return &cp
}

// Matches reports whether p is enabled and its scope matches the given send.
func (p *MessagePolicy) Matches(surface, senderAgentID, recipientKind, recipientAgentID string) bool {
	if p == nil || !p.Enabled {
		return false
	}
	return p.Scope.Matches(surface, senderAgentID, recipientKind, recipientAgentID)
}

// MessagePolicyDecision is a content-free audit/telemetry record of one policy
// evaluation against a message send (consumer design §5.8). It intentionally
// carries NO message body or attachment content — only MessageID (empty when
// rejected before persistence).
type MessagePolicyDecision struct {
	ID             string          `json:"id"`
	ProjectID      string          `json:"project_id"`
	PolicyID       string          `json:"policy_id"`
	PolicyName     string          `json:"policy_name,omitempty"`
	PolicyRevision int64           `json:"policy_revision"`
	Mode           string          `json:"mode"`
	Surface        string          `json:"surface"`
	SenderKind     string          `json:"sender_kind,omitempty"`
	SenderID       string          `json:"sender_id,omitempty"`
	RecipientKind  string          `json:"recipient_kind,omitempty"`
	RecipientID    string          `json:"recipient_id,omitempty"`
	MessageID      string          `json:"message_id,omitempty"`
	Class          string          `json:"class"`
	Action         string          `json:"action"`
	Reason         string          `json:"reason,omitempty"`
	CELErrorReason string          `json:"cel_error_reason,omitempty"`
	Evaluation     json.RawMessage `json:"evaluation,omitempty"`
	Chain          json.RawMessage `json:"chain,omitempty"`
	ElapsedMs      int64           `json:"elapsed_ms"`
	CreatedAt      time.Time       `json:"created_at"`
}

// MessagePolicyFilter filters ListMessagePolicies queries.
type MessagePolicyFilter struct {
	ProjectID string
	Enabled   *bool
	Mode      string
}

// MessagePolicyDecisionFilter filters ListMessagePolicyDecisions queries.
type MessagePolicyDecisionFilter struct {
	ProjectID string
	PolicyID  string
	Mode      string
	Surface   string
	Class     string
	Action    string
}

// MessagePolicyDecisionTrim reports the result of one bounded
// TrimMessagePolicyDecisions pass.
type MessagePolicyDecisionTrim struct {
	// AgedDeleted is the number of rows deleted because CreatedAt < now - maxAge.
	AgedDeleted int
	// OverflowDeleted is the number of oldest rows deleted to enforce
	// maxRowsPerProject after the age pass.
	OverflowDeleted int
	// More reports whether eligible rows remain beyond this pass's candidate cap.
	More bool
}

// TotalDeleted returns AgedDeleted + OverflowDeleted.
func (t MessagePolicyDecisionTrim) TotalDeleted() int {
	return t.AgedDeleted + t.OverflowDeleted
}

// LegacyPolicyDeletion summarizes one old-format (chain IS NULL) message policy
// row deleted by DeleteLegacyMessagePolicies. Carries identity and metadata
// only — never rule text or message content.
type LegacyPolicyDeletion struct {
	PolicyID  string `json:"policy_id"`
	ProjectID string `json:"project_id"`
	Name      string `json:"name"`
	Mode      string `json:"mode"`
	Enabled   bool   `json:"enabled"`
}

// MessagePolicyStore defines persistence operations for project-scoped message
// policies and their content-free decision records (ptone/scion#8047).
type MessagePolicyStore interface {
	// CreateMessagePolicy creates a new message policy at Revision=1.
	// Mode defaults to "shadow" when empty. Enforces MaxMessagePoliciesPerProject
	// (50) per project, returning ErrQuotaExceeded when at cap, ErrAlreadyExists
	// on (ProjectID, Name) or ID collision, and ErrInvalidInput for invalid
	// fields. Populates ID (if empty), Mode, Revision, CreatedAt, and UpdatedAt.
	CreateMessagePolicy(ctx context.Context, policy *MessagePolicy) error

	// GetMessagePolicy retrieves a message policy by UUID.
	// Returns ErrNotFound if not found or id is not a valid UUID.
	GetMessagePolicy(ctx context.Context, id string) (*MessagePolicy, error)

	// GetMessagePolicyByName retrieves a message policy by (projectID, name).
	// Returns ErrNotFound if not found or projectID is not a valid UUID.
	GetMessagePolicyByName(ctx context.Context, projectID, name string) (*MessagePolicy, error)

	// ListMessagePolicies lists message policies ordered by (name ASC, id ASC).
	ListMessagePolicies(ctx context.Context, filter MessagePolicyFilter, opts ListOptions) (*ListResult[MessagePolicy], error)

	// UpdateMessagePolicy updates an existing message policy (resolved by ID when
	// non-empty, otherwise by (ProjectID, Name)) and increments Revision by 1 on
	// every edit (consumer design §5.3). When policy.Revision > 0, it must match
	// the stored Revision or ErrRevisionConflict is returned.
	UpdateMessagePolicy(ctx context.Context, policy *MessagePolicy) error

	// DeleteMessagePolicy deletes a message policy by UUID.
	// Returns ErrNotFound if no row with that ID exists.
	DeleteMessagePolicy(ctx context.Context, id string) error

	// CreateMessagePolicyDecision records one content-free policy evaluation
	// decision. MessageID may be empty (stored as NULL) when the send was
	// rejected before persistence. Populates ID (if empty) and CreatedAt (if
	// zero).
	CreateMessagePolicyDecision(ctx context.Context, decision *MessagePolicyDecision) error

	// ListMessagePolicyDecisions lists decision records ordered newest first
	// (created_at DESC, id DESC), with keyset pagination via opts.Cursor.
	ListMessagePolicyDecisions(ctx context.Context, filter MessagePolicyDecisionFilter, opts ListOptions) (*ListResult[MessagePolicyDecision], error)

	// TrimMessagePolicyDecisions trims decision records older than maxAge
	// (when maxAge > 0) and then trims each project's oldest remaining rows
	// above maxRowsPerProject (when maxRowsPerProject > 0), in bounded batches
	// safe on both SQLite and PostgreSQL.
	TrimMessagePolicyDecisions(ctx context.Context, now time.Time, maxAge time.Duration, maxRowsPerProject int) (MessagePolicyDecisionTrim, error)

	// DeleteLegacyMessagePolicies deletes all old-format message_policies rows
	// (WHERE chain IS NULL) and writes one content-free MutationAudit record per
	// deleted row in a single database transaction. Runs on every startup with
	// no completion marker; returns an empty slice and nil error when no legacy
	// rows exist.
	DeleteLegacyMessagePolicies(ctx context.Context) ([]LegacyPolicyDeletion, error)

	// AuditFlagFoldedMessagePolicies writes one content-free MutationAudit record
	// per previously-gated chain policy (when persisted hub.message_policy_chains
	// was not explicitly enabled) together with a durable non-operational marker
	// in hub_settings in a single database transaction. Never modifies retained
	// message_policies rows or the persisted experiments setting. Subsequent calls
	// after the marker is committed are a no-op returning (0, nil).
	AuditFlagFoldedMessagePolicies(ctx context.Context) (int, error)
}
