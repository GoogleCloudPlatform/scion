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

package entadapter

import (
	"context"
	"fmt"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/identitylinkchallenge"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

// IdentityLinkChallengeStore implements store.IdentityLinkChallengeStore using Ent ORM.
type IdentityLinkChallengeStore struct {
	client *ent.Client
}

// NewIdentityLinkChallengeStore creates a new Ent-backed IdentityLinkChallengeStore.
func NewIdentityLinkChallengeStore(client *ent.Client) *IdentityLinkChallengeStore {
	return &IdentityLinkChallengeStore{client: client}
}

func entIdentityLinkChallengeToStore(e *ent.IdentityLinkChallenge) *store.IdentityLinkChallenge {
	var initID string
	if e.InitiatingIdentityID != nil {
		initID = e.InitiatingIdentityID.String()
	}
	var consumedAt *time.Time
	if e.ConsumedAt != nil {
		t := *e.ConsumedAt
		consumedAt = &t
	}
	var verifiedSourceUserID string
	if e.VerifiedSourceUserID != nil {
		verifiedSourceUserID = e.VerifiedSourceUserID.String()
	}
	var ticketExpiresAt *time.Time
	if e.TicketExpiresAt != nil {
		t := *e.TicketExpiresAt
		ticketExpiresAt = &t
	}
	var committedAt *time.Time
	if e.CommittedAt != nil {
		t := *e.CommittedAt
		committedAt = &t
	}
	return &store.IdentityLinkChallenge{
		ID:                   e.ID.String(),
		StateHash:            e.StateHash,
		CSRFCookieHash:       e.CsrfCookieHash,
		UserID:               e.UserID.String(),
		InitiatingIdentityID: initID,
		SessionGeneration:    e.SessionGeneration,
		Purpose:              string(e.Purpose),
		Provider:             e.Provider,
		Nonce:                e.Nonce,
		PKCEVerifier:         e.PkceVerifier,
		RedirectAfter:        e.RedirectAfter,
		ExpiresAt:            e.ExpiresAt,
		ConsumedAt:           consumedAt,
		VerifiedSourceUserID: verifiedSourceUserID,
		VerifiedSourceSub:    e.VerifiedSourceSub,
		TicketExpiresAt:      ticketExpiresAt,
		CommittedAt:          committedAt,
		CreatedAt:            e.CreatedAt,
	}
}

// CreateIdentityLinkChallenge persists a new single-use challenge.
func (s *IdentityLinkChallengeStore) CreateIdentityLinkChallenge(ctx context.Context, ch *store.IdentityLinkChallenge) error {
	if ch == nil {
		return fmt.Errorf("create identity link challenge: %w: nil challenge", store.ErrInvalidInput)
	}
	userID, err := uuid.Parse(ch.UserID)
	if err != nil {
		return fmt.Errorf("invalid user ID %q: %w", ch.UserID, err)
	}

	var id uuid.UUID
	if ch.ID != "" {
		id, err = uuid.Parse(ch.ID)
		if err != nil {
			return fmt.Errorf("invalid challenge ID %q: %w", ch.ID, err)
		}
	} else {
		id = uuid.New()
		ch.ID = id.String()
	}

	purpose := identitylinkchallenge.Purpose(ch.Purpose)
	if err := identitylinkchallenge.PurposeValidator(purpose); err != nil {
		return fmt.Errorf("invalid challenge purpose %q: %w", ch.Purpose, store.ErrInvalidInput)
	}

	create := s.client.IdentityLinkChallenge.Create().
		SetID(id).
		SetStateHash(ch.StateHash).
		SetCsrfCookieHash(ch.CSRFCookieHash).
		SetUserID(userID).
		SetSessionGeneration(ch.SessionGeneration).
		SetPurpose(purpose).
		SetProvider(ch.Provider).
		SetNonce(ch.Nonce).
		SetPkceVerifier(ch.PKCEVerifier).
		SetRedirectAfter(ch.RedirectAfter).
		SetExpiresAt(ch.ExpiresAt.UTC().Truncate(time.Microsecond))
	if ch.InitiatingIdentityID != "" {
		initUUID, parseErr := uuid.Parse(ch.InitiatingIdentityID)
		if parseErr != nil {
			return fmt.Errorf("invalid initiating identity ID %q: %w", ch.InitiatingIdentityID, parseErr)
		}
		create.SetInitiatingIdentityID(initUUID)
	}

	saved, err := create.Save(ctx)
	if err != nil {
		if isUniqueViolation(err) {
			return fmt.Errorf("identity link challenge state conflict: %w: %w", store.ErrAlreadyExists, err)
		}
		return fmt.Errorf("create identity link challenge: %w", err)
	}
	ch.CreatedAt = saved.CreatedAt
	return nil
}

// ConsumeIdentityLinkChallenge atomically consumes a single-use challenge by
// (stateHash, csrfCookieHash, userID, purpose), clearing nonce and
// pkce_verifier in storage while returning the pre-clear challenge values.
func (s *IdentityLinkChallengeStore) ConsumeIdentityLinkChallenge(
	ctx context.Context,
	stateHash, csrfCookieHash, userID, purpose string,
	now time.Time,
) (*store.IdentityLinkChallenge, error) {
	uid, err := uuid.Parse(userID)
	if err != nil {
		return nil, store.ErrNotFound
	}
	entPurpose := identitylinkchallenge.Purpose(purpose)
	if err := identitylinkchallenge.PurposeValidator(entPurpose); err != nil {
		return nil, store.ErrNotFound
	}
	nowUTC := now.UTC().Truncate(time.Microsecond)

	row, err := s.client.IdentityLinkChallenge.Query().
		Where(
			identitylinkchallenge.StateHashEQ(stateHash),
			identitylinkchallenge.CsrfCookieHashEQ(csrfCookieHash),
			identitylinkchallenge.UserIDEQ(uid),
			identitylinkchallenge.PurposeEQ(entPurpose),
			identitylinkchallenge.ConsumedAtIsNil(),
			identitylinkchallenge.ExpiresAtGT(nowUTC),
		).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, store.ErrNotFound
		}
		return nil, fmt.Errorf("query identity link challenge: %w", err)
	}

	// Atomic single-use CAS: only one concurrent caller can transition
	// consumed_at from NULL to nowUTC while expires_at > nowUTC.
	n, err := s.client.IdentityLinkChallenge.Update().
		Where(
			identitylinkchallenge.IDEQ(row.ID),
			identitylinkchallenge.ConsumedAtIsNil(),
			identitylinkchallenge.ExpiresAtGT(nowUTC),
		).
		SetConsumedAt(nowUTC).
		SetNonce("").
		SetPkceVerifier("").
		Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("consume identity link challenge: %w", err)
	}
	if n == 0 {
		return nil, store.ErrNotFound
	}

	out := entIdentityLinkChallengeToStore(row)
	out.ConsumedAt = &nowUTC
	return out, nil
}

// SetIdentityLinkChallengeTicket binds a verified source account and ticket
// expiry onto an already-consumed merge_verify challenge.
func (s *IdentityLinkChallengeStore) SetIdentityLinkChallengeTicket(
	ctx context.Context,
	id, userID, sourceUserID, sourceSub string,
	ticketExpiresAt time.Time,
) error {
	cid, err := uuid.Parse(id)
	if err != nil {
		return store.ErrNotFound
	}
	uid, err := uuid.Parse(userID)
	if err != nil {
		return store.ErrNotFound
	}
	srcUID, err := uuid.Parse(sourceUserID)
	if err != nil {
		return fmt.Errorf("invalid source user ID %q: %w", sourceUserID, store.ErrInvalidInput)
	}
	expUTC := ticketExpiresAt.UTC().Truncate(time.Microsecond)

	n, err := s.client.IdentityLinkChallenge.Update().
		Where(
			identitylinkchallenge.IDEQ(cid),
			identitylinkchallenge.UserIDEQ(uid),
			identitylinkchallenge.PurposeEQ(identitylinkchallenge.PurposeMergeVerify),
			identitylinkchallenge.ConsumedAtNotNil(),
			identitylinkchallenge.VerifiedSourceUserIDIsNil(),
			identitylinkchallenge.CommittedAtIsNil(),
		).
		SetVerifiedSourceUserID(srcUID).
		SetVerifiedSourceSub(sourceSub).
		SetTicketExpiresAt(expUTC).
		Save(ctx)
	if err != nil {
		return fmt.Errorf("set merge ticket: %w", err)
	}
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// GetIdentityLinkChallengeTicket loads an uncommitted, unexpired merge_verify
// ticket owned by userID.
func (s *IdentityLinkChallengeStore) GetIdentityLinkChallengeTicket(
	ctx context.Context,
	id, userID string,
	now time.Time,
) (*store.IdentityLinkChallenge, error) {
	cid, err := uuid.Parse(id)
	if err != nil {
		return nil, store.ErrNotFound
	}
	uid, err := uuid.Parse(userID)
	if err != nil {
		return nil, store.ErrNotFound
	}
	nowUTC := now.UTC().Truncate(time.Microsecond)

	row, err := s.client.IdentityLinkChallenge.Query().
		Where(
			identitylinkchallenge.IDEQ(cid),
			identitylinkchallenge.UserIDEQ(uid),
			identitylinkchallenge.PurposeEQ(identitylinkchallenge.PurposeMergeVerify),
			identitylinkchallenge.ConsumedAtNotNil(),
			identitylinkchallenge.VerifiedSourceUserIDNotNil(),
			identitylinkchallenge.CommittedAtIsNil(),
			identitylinkchallenge.TicketExpiresAtGT(nowUTC),
		).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, store.ErrNotFound
		}
		return nil, fmt.Errorf("get merge ticket: %w", err)
	}
	return entIdentityLinkChallengeToStore(row), nil
}

// ConsumeIdentityLinkChallengeTicket atomically marks a merge_verify ticket as
// committed (single-use CAS).
func (s *IdentityLinkChallengeStore) ConsumeIdentityLinkChallengeTicket(
	ctx context.Context,
	id, userID string,
	now time.Time,
) (*store.IdentityLinkChallenge, error) {
	cid, err := uuid.Parse(id)
	if err != nil {
		return nil, store.ErrNotFound
	}
	uid, err := uuid.Parse(userID)
	if err != nil {
		return nil, store.ErrNotFound
	}
	nowUTC := now.UTC().Truncate(time.Microsecond)

	row, err := s.client.IdentityLinkChallenge.Query().
		Where(
			identitylinkchallenge.IDEQ(cid),
			identitylinkchallenge.UserIDEQ(uid),
			identitylinkchallenge.PurposeEQ(identitylinkchallenge.PurposeMergeVerify),
			identitylinkchallenge.ConsumedAtNotNil(),
			identitylinkchallenge.VerifiedSourceUserIDNotNil(),
			identitylinkchallenge.CommittedAtIsNil(),
			identitylinkchallenge.TicketExpiresAtGT(nowUTC),
		).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, store.ErrNotFound
		}
		return nil, fmt.Errorf("query merge ticket: %w", err)
	}

	n, err := s.client.IdentityLinkChallenge.Update().
		Where(
			identitylinkchallenge.IDEQ(cid),
			identitylinkchallenge.UserIDEQ(uid),
			identitylinkchallenge.PurposeEQ(identitylinkchallenge.PurposeMergeVerify),
			identitylinkchallenge.CommittedAtIsNil(),
			identitylinkchallenge.TicketExpiresAtGT(nowUTC),
		).
		SetCommittedAt(nowUTC).
		Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("consume merge ticket: %w", err)
	}
	if n == 0 {
		return nil, store.ErrNotFound
	}

	out := entIdentityLinkChallengeToStore(row)
	out.CommittedAt = &nowUTC
	return out, nil
}

// DeleteExpiredIdentityLinkChallenges removes challenges whose expires_at is
// before cutoff, preserving active merge tickets whose ticket_expires_at is
// still in the future (PR3-SEC-4).
func (s *IdentityLinkChallengeStore) DeleteExpiredIdentityLinkChallenges(ctx context.Context, cutoff time.Time) (int, error) {
	cutoffUTC := cutoff.UTC().Truncate(time.Microsecond)
	n, err := s.client.IdentityLinkChallenge.Delete().
		Where(
			identitylinkchallenge.ExpiresAtLT(cutoffUTC),
			identitylinkchallenge.Or(
				identitylinkchallenge.TicketExpiresAtIsNil(),
				identitylinkchallenge.TicketExpiresAtLT(cutoffUTC),
			),
		).
		Exec(ctx)
	if err != nil {
		return 0, fmt.Errorf("delete expired identity link challenges: %w", err)
	}
	return n, nil
}
