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

// DeleteExpiredIdentityLinkChallenges removes challenges whose expires_at is
// before cutoff.
func (s *IdentityLinkChallengeStore) DeleteExpiredIdentityLinkChallenges(ctx context.Context, cutoff time.Time) (int, error) {
	n, err := s.client.IdentityLinkChallenge.Delete().
		Where(identitylinkchallenge.ExpiresAtLT(cutoff.UTC().Truncate(time.Microsecond))).
		Exec(ctx)
	if err != nil {
		return 0, fmt.Errorf("delete expired identity link challenges: %w", err)
	}
	return n, nil
}
