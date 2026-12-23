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
	"errors"
	"fmt"
	"strings"
	"time"
)

// DraftState classifies the server-authoritative lifecycle state of a draft
// (design §4.1) or a content-free blank composer offer (amendment 1).
type DraftState string

const (
	DraftStateDraft               DraftState = "draft"
	DraftStateSending             DraftState = "sending"
	DraftStateAccepted            DraftState = "accepted"
	DraftStateDeliveryUnconfirmed DraftState = "delivery_unconfirmed"
	DraftStateFailed              DraftState = "failed"
	DraftStateCanceled            DraftState = "canceled"
	DraftStateExpired             DraftState = "expired"
	// DraftStateComposer is a content-free signal offering the user-initiated
	// blank composer when a provider model proposed a send without bound
	// user-input evidence (amendment 1). RecipientLabel, ProjectLabel, and
	// Body MUST be empty.
	DraftStateComposer DraftState = "composer"
)

// Valid reports whether s is a recognized DraftState.
func (s DraftState) Valid() bool {
	switch s {
	case DraftStateDraft,
		DraftStateSending,
		DraftStateAccepted,
		DraftStateDeliveryUnconfirmed,
		DraftStateFailed,
		DraftStateCanceled,
		DraftStateExpired,
		DraftStateComposer:
		return true
	default:
		return false
	}
}

// Terminal reports whether s is a terminal draft state that cannot transition
// to sending or be edited/canceled further.
func (s DraftState) Terminal() bool {
	switch s {
	case DraftStateAccepted,
		DraftStateDeliveryUnconfirmed,
		DraftStateFailed,
		DraftStateCanceled,
		DraftStateExpired:
		return true
	default:
		return false
	}
}

// DraftActionKind identifies an action on a draft or the user-initiated blank
// composer.
type DraftActionKind string

const (
	DraftActionSend        DraftActionKind = "send"
	DraftActionEdit        DraftActionKind = "edit"
	DraftActionCancel      DraftActionKind = "cancel"
	DraftActionCheckStatus DraftActionKind = "check_status"
	DraftActionDismiss     DraftActionKind = "dismiss"
	DraftActionCompose     DraftActionKind = "compose"
)

// Valid reports whether k is a recognized DraftActionKind.
func (k DraftActionKind) Valid() bool {
	switch k {
	case DraftActionSend,
		DraftActionEdit,
		DraftActionCancel,
		DraftActionCheckStatus,
		DraftActionDismiss,
		DraftActionCompose:
		return true
	default:
		return false
	}
}

// DraftFailureCode classifies why a confirmed draft send failed (design §4.1).
type DraftFailureCode string

const (
	DraftFailureUnavailable      DraftFailureCode = "unavailable"
	DraftFailureRateLimited      DraftFailureCode = "rate_limited"
	DraftFailureStaleDestination DraftFailureCode = "stale_destination"
	DraftFailureDenied           DraftFailureCode = "denied"
)

// Valid reports whether c is a recognized DraftFailureCode.
func (c DraftFailureCode) Valid() bool {
	switch c {
	case DraftFailureUnavailable,
		DraftFailureRateLimited,
		DraftFailureStaleDestination,
		DraftFailureDenied:
		return true
	default:
		return false
	}
}

// DraftCancelReason classifies why a draft was canceled (design §4.1).
type DraftCancelReason string

const (
	DraftCancelUser       DraftCancelReason = "user"
	DraftCancelSuperseded DraftCancelReason = "superseded"
	DraftCancelWithdrawn  DraftCancelReason = "withdrawn"
)

// Valid reports whether r is a recognized DraftCancelReason.
func (r DraftCancelReason) Valid() bool {
	switch r {
	case DraftCancelUser, DraftCancelSuperseded, DraftCancelWithdrawn:
		return true
	default:
		return false
	}
}

// DraftActionOutcome classifies whether a client draft.action succeeded or was
// rejected by the server-authoritative state machine.
type DraftActionOutcome string

const (
	DraftActionOutcomeOK       DraftActionOutcome = "ok"
	DraftActionOutcomeRejected DraftActionOutcome = "rejected"
)

// DraftActionRejectCode classifies why a client draft.action was rejected.
type DraftActionRejectCode string

const (
	DraftRejectStaleRevision   DraftActionRejectCode = "stale_revision"
	DraftRejectUnknownDraft    DraftActionRejectCode = "unknown_draft"
	DraftRejectExpired         DraftActionRejectCode = "expired"
	DraftRejectAlreadySending  DraftActionRejectCode = "already_sending"
	DraftRejectAlreadyTerminal DraftActionRejectCode = "already_terminal"
	DraftRejectNotAllowed      DraftActionRejectCode = "not_allowed"
	DraftRejectInvalidBody     DraftActionRejectCode = "invalid_body"
	DraftRejectRateLimited     DraftActionRejectCode = "rate_limited"
)

// DraftActionResult echoes the outcome of the client's most recent draft.action
// for strict action_id correlation (design §4.6).
type DraftActionResult struct {
	ActionID string                `json:"action_id"`
	Outcome  DraftActionOutcome    `json:"outcome"`
	Code     DraftActionRejectCode `json:"code,omitempty"`
}

// Validate checks DraftActionResult invariants.
func (r DraftActionResult) Validate() error {
	if r.ActionID == "" || len(r.ActionID) > MaxIdentifierLen {
		return fmt.Errorf("last_action.action_id must be 1-%d bytes", MaxIdentifierLen)
	}
	switch r.Outcome {
	case DraftActionOutcomeOK:
		if r.Code != "" {
			return errors.New("last_action.code must be empty when outcome is ok")
		}
	case DraftActionOutcomeRejected:
		if r.Code == "" {
			return errors.New("last_action.code is required when outcome is rejected")
		}
		if len(r.Code) > MaxIdentifierLen {
			return fmt.Errorf("last_action.code exceeds max length %d", MaxIdentifierLen)
		}
	default:
		return fmt.Errorf("invalid last_action.outcome %q", r.Outcome)
	}
	return nil
}

// DraftUpdateMessage is an idempotent, monotonic-by-seq Hub->Client snapshot of
// a server-authoritative draft or content-free blank composer offer. Emitted
// only when the session granted the independent "draft" capability (O5).
type DraftUpdateMessage struct {
	V              int                `json:"v"`
	Type           MessageType        `json:"type"`
	Epoch          uint64             `json:"epoch"`
	DraftID        string             `json:"draft_id"`
	Revision       int                `json:"revision"`
	Seq            uint64             `json:"seq"`
	State          DraftState         `json:"state"`
	RecipientLabel string             `json:"recipient_label"`
	ProjectLabel   string             `json:"project_label"`
	Body           string             `json:"body"`
	ReasonCategory string             `json:"reason_category,omitempty"`
	ExpiresAt      string             `json:"expires_at,omitempty"`
	Actions        []DraftActionKind  `json:"actions"`
	Token          string             `json:"token,omitempty"`
	RequestID      string             `json:"request_id"`
	MessageID      string             `json:"message_id,omitempty"`
	FailureCode    DraftFailureCode   `json:"failure_code,omitempty"`
	CancelReason   DraftCancelReason  `json:"cancel_reason,omitempty"`
	LastAction     *DraftActionResult `json:"last_action,omitempty"`
}

func (m DraftUpdateMessage) MessageType() MessageType { return TypeDraftUpdate }
func (m DraftUpdateMessage) Version() int             { return m.V }

func (m DraftUpdateMessage) Validate() error {
	if err := validateHeader(m.V, m.Type, TypeDraftUpdate); err != nil {
		return err
	}
	if m.Epoch == 0 {
		return errors.New("epoch must be >= 1")
	}
	if m.DraftID == "" || len(m.DraftID) > MaxIdentifierLen {
		return fmt.Errorf("draft_id must be 1-%d bytes", MaxIdentifierLen)
	}
	if m.Revision < 1 {
		return errors.New("revision must be >= 1")
	}
	if m.Seq == 0 {
		return errors.New("seq must be >= 1")
	}
	if !m.State.Valid() {
		return fmt.Errorf("invalid draft state %q", m.State)
	}
	if len(m.Body) > MaxDraftBodyBytes {
		return fmt.Errorf("body exceeds max length %d", MaxDraftBodyBytes)
	}
	if len(m.ReasonCategory) > MaxIdentifierLen {
		return fmt.Errorf("reason_category exceeds max length %d", MaxIdentifierLen)
	}
	if m.ExpiresAt != "" {
		if _, err := time.Parse(time.RFC3339, m.ExpiresAt); err != nil {
			return fmt.Errorf("invalid expires_at timestamp: %w", err)
		}
	}
	if len(m.Actions) > MaxDraftActions {
		return fmt.Errorf("actions length %d exceeds max %d", len(m.Actions), MaxDraftActions)
	}
	for i, a := range m.Actions {
		if !a.Valid() {
			return fmt.Errorf("actions[%d]: invalid action %q", i, a)
		}
	}
	if len(m.Token) > MaxIdentifierLen {
		return fmt.Errorf("token exceeds max length %d", MaxIdentifierLen)
	}
	if m.RequestID == "" || len(m.RequestID) > MaxIdentifierLen {
		return fmt.Errorf("request_id must be 1-%d bytes", MaxIdentifierLen)
	}
	if len(m.MessageID) > MaxIdentifierLen {
		return fmt.Errorf("message_id exceeds max length %d", MaxIdentifierLen)
	}
	if m.FailureCode != "" && !m.FailureCode.Valid() {
		return fmt.Errorf("invalid failure_code %q", m.FailureCode)
	}
	if m.CancelReason != "" && !m.CancelReason.Valid() {
		return fmt.Errorf("invalid cancel_reason %q", m.CancelReason)
	}
	if m.LastAction != nil {
		if err := m.LastAction.Validate(); err != nil {
			return err
		}
	}

	switch m.State {
	case DraftStateComposer:
		// Content-free invariant (amendment 1): never carry a model-proposed
		// recipient name, project, or message body in a blank composer offer.
		if m.RecipientLabel != "" || m.ProjectLabel != "" || m.Body != "" {
			return errors.New("composer draft.update must have empty recipient_label, project_label, and body")
		}
		if m.MessageID != "" {
			return errors.New("composer draft.update must have empty message_id")
		}
	case DraftStateDraft:
		if strings.TrimSpace(m.RecipientLabel) == "" {
			return errors.New("draft state requires non-empty recipient_label")
		}
		if strings.TrimSpace(m.Body) == "" {
			return errors.New("draft state requires non-empty body")
		}
		if m.Token == "" {
			return errors.New("draft state requires non-empty token")
		}
		if m.ExpiresAt == "" {
			return errors.New("draft state requires expires_at")
		}
		if m.MessageID != "" {
			return errors.New("draft state must have empty message_id")
		}
	case DraftStateAccepted:
		if m.MessageID == "" {
			return errors.New("accepted draft.update requires non-empty message_id")
		}
	case DraftStateFailed:
		if m.FailureCode == "" {
			return errors.New("failed draft.update requires failure_code")
		}
		if m.MessageID != "" {
			return errors.New("failed draft.update must have empty message_id")
		}
	case DraftStateCanceled:
		if m.CancelReason == "" {
			return errors.New("canceled draft.update requires cancel_reason")
		}
		if m.MessageID != "" {
			return errors.New("canceled draft.update must have empty message_id")
		}
	default:
		if m.MessageID != "" {
			return fmt.Errorf("%s draft.update must have empty message_id", m.State)
		}
	}
	return nil
}

// DraftActionMessage is a Client->Hub action targeting a specific draft
// revision (send|edit|cancel|check_status|dismiss) or submitting a
// user-initiated blank composer message (compose).
type DraftActionMessage struct {
	V        int             `json:"v"`
	Type     MessageType     `json:"type"`
	Epoch    uint64          `json:"epoch"`
	DraftID  string          `json:"draft_id,omitempty"`
	Revision int             `json:"revision,omitempty"`
	Token    string          `json:"token,omitempty"`
	ActionID string          `json:"action_id"`
	Action   DraftActionKind `json:"action"`
	Body     string          `json:"body,omitempty"`
	// AgentID is set strictly on action="compose" (user-initiated blank
	// composer) and is authorized against the live authorized directory.
	AgentID string `json:"agent_id,omitempty"`
}

func (m DraftActionMessage) MessageType() MessageType { return TypeDraftAction }
func (m DraftActionMessage) Version() int             { return m.V }

func (m DraftActionMessage) Validate() error {
	if err := validateHeader(m.V, m.Type, TypeDraftAction); err != nil {
		return err
	}
	if m.Epoch == 0 {
		return errors.New("epoch must be >= 1")
	}
	if m.ActionID == "" || len(m.ActionID) > MaxIdentifierLen {
		return fmt.Errorf("action_id must be 1-%d bytes", MaxIdentifierLen)
	}
	if !m.Action.Valid() {
		return fmt.Errorf("invalid draft action %q", m.Action)
	}
	if len(m.DraftID) > MaxIdentifierLen {
		return fmt.Errorf("draft_id exceeds max length %d", MaxIdentifierLen)
	}
	if len(m.Token) > MaxIdentifierLen {
		return fmt.Errorf("token exceeds max length %d", MaxIdentifierLen)
	}
	if len(m.AgentID) > MaxIdentifierLen {
		return fmt.Errorf("agent_id exceeds max length %d", MaxIdentifierLen)
	}
	if len(m.Body) > MaxDraftBodyBytes {
		return fmt.Errorf("body exceeds max length %d", MaxDraftBodyBytes)
	}

	switch m.Action {
	case DraftActionCompose:
		if strings.TrimSpace(m.AgentID) == "" {
			return errors.New("compose action requires non-empty agent_id")
		}
		if strings.TrimSpace(m.Body) == "" {
			return errors.New("compose action requires non-empty body")
		}
		if m.Token != "" {
			return errors.New("compose action must not carry a draft token")
		}
	case DraftActionSend, DraftActionEdit, DraftActionCancel:
		if m.DraftID == "" {
			return fmt.Errorf("%s action requires draft_id", m.Action)
		}
		if m.Revision < 1 {
			return fmt.Errorf("%s action requires revision >= 1", m.Action)
		}
		if m.Token == "" {
			return fmt.Errorf("%s action requires token", m.Action)
		}
		if m.AgentID != "" {
			return fmt.Errorf("%s action must not carry agent_id", m.Action)
		}
		if m.Action == DraftActionEdit && strings.TrimSpace(m.Body) == "" {
			return errors.New("edit action requires non-empty body")
		}
		if m.Action != DraftActionEdit && m.Body != "" {
			return fmt.Errorf("%s action must not carry body", m.Action)
		}
	case DraftActionCheckStatus, DraftActionDismiss:
		if m.DraftID == "" {
			return fmt.Errorf("%s action requires draft_id", m.Action)
		}
		if m.Revision < 1 {
			return fmt.Errorf("%s action requires revision >= 1", m.Action)
		}
		if m.AgentID != "" {
			return fmt.Errorf("%s action must not carry agent_id", m.Action)
		}
		if m.Body != "" {
			return fmt.Errorf("%s action must not carry body", m.Action)
		}
	}
	return nil
}
