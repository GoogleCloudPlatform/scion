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
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/mcpoauthaccesstoken"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/mcpoauthauthcode"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/mcpoauthauthrequest"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/mcpoauthclient"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/mcpoauthgrant"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/mcpoauthrefreshtoken"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

// MCPOAuthStore implements store.MCPOAuthStore using Ent ORM.
type MCPOAuthStore struct {
	client *ent.Client
	inTx   bool
}

// NewMCPOAuthStore creates a new Ent-backed MCPOAuthStore.
func NewMCPOAuthStore(client *ent.Client) *MCPOAuthStore {
	return &MCPOAuthStore{client: client}
}

func marshalStringSliceJSON(items []string) (string, error) {
	if items == nil {
		items = []string{}
	}
	b, err := json.Marshal(items)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func unmarshalStringSliceJSON(raw string) []string {
	if raw == "" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

func entClientToStore(e *ent.MCPOAuthClient) *store.MCPOAuthClient {
	return &store.MCPOAuthClient{
		ID:                 e.ID.String(),
		ClientID:           e.ClientID,
		ClientName:         e.ClientName,
		RedirectURIs:       unmarshalStringSliceJSON(e.RedirectUris),
		AllowedScopes:      unmarshalStringSliceJSON(e.AllowedScopes),
		RegistrationIPHash: e.RegistrationIPHash,
		LastUsedAt:         e.LastUsedAt,
		CreatedAt:          e.CreatedAt,
		ExpiresAt:          e.ExpiresAt,
	}
}

func entAuthRequestToStore(e *ent.MCPOAuthAuthRequest) *store.MCPOAuthAuthRequest {
	return &store.MCPOAuthAuthRequest{
		ID:            e.ID.String(),
		ClientID:      e.ClientID,
		ClientName:    e.ClientName,
		ClientKind:    e.ClientKind,
		RedirectURI:   e.RedirectURI,
		CodeChallenge: e.CodeChallenge,
		Resource:      e.Resource,
		Scopes:        unmarshalStringSliceJSON(e.Scopes),
		State:         e.State,
		ConsumedAt:    e.ConsumedAt,
		ExpiresAt:     e.ExpiresAt,
		CreatedAt:     e.CreatedAt,
	}
}

func entAuthCodeToStore(e *ent.MCPOAuthAuthCode) *store.MCPOAuthAuthCode {
	return &store.MCPOAuthAuthCode{
		ID:            e.ID.String(),
		CodeHash:      e.CodeHash,
		GrantID:       e.GrantID.String(),
		UserID:        e.UserID.String(),
		ClientID:      e.ClientID,
		RedirectURI:   e.RedirectURI,
		CodeChallenge: e.CodeChallenge,
		Resource:      e.Resource,
		Scopes:        unmarshalStringSliceJSON(e.Scopes),
		ConsumedAt:    e.ConsumedAt,
		ExpiresAt:     e.ExpiresAt,
		CreatedAt:     e.CreatedAt,
	}
}

func entGrantToStore(e *ent.MCPOAuthGrant) *store.MCPOAuthGrant {
	g := &store.MCPOAuthGrant{
		ID:             e.ID.String(),
		UserID:         e.UserID.String(),
		ClientID:       e.ClientID,
		ClientName:     e.ClientName,
		ClientKind:     e.ClientKind,
		Resource:       e.Resource,
		BoundaryKind:   e.BoundaryKind,
		Scopes:         unmarshalStringSliceJSON(e.Scopes),
		CeilingVersion: int(e.CeilingVersion),
		Revoked:        e.Revoked,
		RevokedAt:      e.RevokedAt,
		LastUsedAt:     e.LastUsedAt,
		CreatedAt:      e.CreatedAt,
		UpdatedAt:      e.UpdatedAt,
	}
	if e.ProjectID != nil {
		g.ProjectID = e.ProjectID.String()
	}
	if e.CeilingPermissionIds != nil {
		g.CeilingPermissionIDsSet = true
		g.CeilingPermissionIDs = unmarshalStringSliceJSON(*e.CeilingPermissionIds)
	}
	return g
}

func entAccessTokenToStore(e *ent.MCPOAuthAccessToken) *store.MCPOAuthAccessToken {
	t := &store.MCPOAuthAccessToken{
		ID:             e.ID.String(),
		GrantID:        e.GrantID.String(),
		UserID:         e.UserID.String(),
		ClientID:       e.ClientID,
		KeyHash:        e.KeyHash,
		Prefix:         e.Prefix,
		Resource:       e.Resource,
		BoundaryKind:   e.BoundaryKind,
		Scopes:         unmarshalStringSliceJSON(e.Scopes),
		CeilingVersion: int(e.CeilingVersion),
		Revoked:        e.Revoked,
		ExpiresAt:      e.ExpiresAt,
		LastUsedAt:     e.LastUsedAt,
		CreatedAt:      e.CreatedAt,
	}
	if e.ProjectID != nil {
		t.ProjectID = e.ProjectID.String()
	}
	if e.CeilingPermissionIds != nil {
		t.CeilingPermissionIDsSet = true
		t.CeilingPermissionIDs = unmarshalStringSliceJSON(*e.CeilingPermissionIds)
	}
	return t
}

func (s *MCPOAuthStore) CreateMCPOAuthClient(ctx context.Context, c *store.MCPOAuthClient) error {
	if c == nil {
		return fmt.Errorf("%w: client is nil", store.ErrInvalidInput)
	}
	if strings.TrimSpace(c.ClientID) == "" || len(c.RedirectURIs) == 0 {
		return fmt.Errorf("%w: client_id and redirect_uris are required", store.ErrInvalidInput)
	}
	uid, err := parseUUID(c.ID)
	if err != nil {
		return err
	}
	urisJSON, err := marshalStringSliceJSON(c.RedirectURIs)
	if err != nil {
		return fmt.Errorf("marshal redirect_uris: %w", err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	if c.CreatedAt.IsZero() {
		c.CreatedAt = now
	} else {
		c.CreatedAt = c.CreatedAt.UTC().Truncate(time.Microsecond)
	}

	b := s.client.MCPOAuthClient.Create().
		SetID(uid).
		SetClientID(c.ClientID).
		SetClientName(c.ClientName).
		SetRedirectUris(urisJSON).
		SetRegistrationIPHash(c.RegistrationIPHash).
		SetCreatedAt(c.CreatedAt)
	if len(c.AllowedScopes) > 0 {
		scopesJSON, err := marshalStringSliceJSON(c.AllowedScopes)
		if err != nil {
			return fmt.Errorf("marshal allowed_scopes: %w", err)
		}
		b = b.SetAllowedScopes(scopesJSON)
	}
	if c.LastUsedAt != nil {
		t := c.LastUsedAt.UTC().Truncate(time.Microsecond)
		c.LastUsedAt = &t
		b = b.SetLastUsedAt(t)
	}
	if c.ExpiresAt != nil {
		t := c.ExpiresAt.UTC().Truncate(time.Microsecond)
		c.ExpiresAt = &t
		b = b.SetExpiresAt(t)
	}
	_, err = b.Save(ctx)
	return mapError(err)
}

func (s *MCPOAuthStore) GetMCPOAuthClientByClientID(ctx context.Context, clientID string) (*store.MCPOAuthClient, error) {
	if strings.TrimSpace(clientID) == "" {
		return nil, store.ErrNotFound
	}
	e, err := s.client.MCPOAuthClient.Query().
		Where(mcpoauthclient.ClientID(clientID)).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entClientToStore(e), nil
}

func (s *MCPOAuthStore) CountActiveMCPOAuthClients(ctx context.Context, now time.Time) (int, error) {
	now = now.UTC().Truncate(time.Microsecond)
	n, err := s.client.MCPOAuthClient.Query().
		Where(mcpoauthclient.Or(
			mcpoauthclient.ExpiresAtIsNil(),
			mcpoauthclient.ExpiresAtGT(now),
		)).
		Count(ctx)
	if err != nil {
		return 0, mapError(err)
	}
	return n, nil
}

func (s *MCPOAuthStore) TouchMCPOAuthClientLastUsed(ctx context.Context, id string, usedAt time.Time, expiresAt time.Time) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	usedAt = usedAt.UTC().Truncate(time.Microsecond)
	expiresAt = expiresAt.UTC().Truncate(time.Microsecond)
	_, err = s.client.MCPOAuthClient.Update().
		Where(mcpoauthclient.ID(uid)).
		SetLastUsedAt(usedAt).
		SetExpiresAt(expiresAt).
		Save(ctx)
	return mapError(err)
}

func entRefreshTokenToStore(e *ent.MCPOAuthRefreshToken) *store.MCPOAuthRefreshToken {
	rt := &store.MCPOAuthRefreshToken{
		ID:        e.ID.String(),
		GrantID:   e.GrantID.String(),
		UserID:    e.UserID.String(),
		ClientID:  e.ClientID,
		TokenHash: e.TokenHash,
		Resource:  e.Resource,
		RotatedAt: e.RotatedAt,
		Revoked:   e.Revoked,
		ExpiresAt: e.ExpiresAt,
		CreatedAt: e.CreatedAt,
	}
	if e.ParentID != nil {
		rt.ParentID = e.ParentID.String()
	}
	return rt
}

func (s *MCPOAuthStore) CreateMCPOAuthAuthRequest(ctx context.Context, req *store.MCPOAuthAuthRequest) error {
	if req == nil {
		return fmt.Errorf("%w: auth request is nil", store.ErrInvalidInput)
	}
	uid, err := parseUUID(req.ID)
	if err != nil {
		return err
	}
	scopesJSON, err := marshalStringSliceJSON(req.Scopes)
	if err != nil {
		return fmt.Errorf("marshal scopes: %w", err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	if req.CreatedAt.IsZero() {
		req.CreatedAt = now
	} else {
		req.CreatedAt = req.CreatedAt.UTC().Truncate(time.Microsecond)
	}
	req.ExpiresAt = req.ExpiresAt.UTC().Truncate(time.Microsecond)

	_, err = s.client.MCPOAuthAuthRequest.Create().
		SetID(uid).
		SetClientID(req.ClientID).
		SetClientName(req.ClientName).
		SetClientKind(req.ClientKind).
		SetRedirectURI(req.RedirectURI).
		SetCodeChallenge(req.CodeChallenge).
		SetResource(req.Resource).
		SetScopes(scopesJSON).
		SetState(req.State).
		SetExpiresAt(req.ExpiresAt).
		SetCreatedAt(req.CreatedAt).
		Save(ctx)
	return mapError(err)
}

func (s *MCPOAuthStore) GetMCPOAuthAuthRequest(ctx context.Context, id string) (*store.MCPOAuthAuthRequest, error) {
	uid, err := parseUUID(id)
	if err != nil {
		return nil, err
	}
	e, err := s.client.MCPOAuthAuthRequest.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	return entAuthRequestToStore(e), nil
}

func (s *MCPOAuthStore) ConsumeMCPOAuthAuthRequest(ctx context.Context, id string, now time.Time) (bool, error) {
	uid, err := parseUUID(id)
	if err != nil {
		return false, err
	}
	now = now.UTC().Truncate(time.Microsecond)
	n, err := s.client.MCPOAuthAuthRequest.Update().
		Where(
			mcpoauthauthrequest.ID(uid),
			mcpoauthauthrequest.ConsumedAtIsNil(),
			mcpoauthauthrequest.ExpiresAtGT(now),
		).
		SetConsumedAt(now).
		Save(ctx)
	if err != nil {
		return false, mapError(err)
	}
	return n == 1, nil
}

func (s *MCPOAuthStore) ApproveMCPOAuthConsent(ctx context.Context, requestID string, now time.Time, grant *store.MCPOAuthGrant, code *store.MCPOAuthAuthCode) (bool, error) {
	if grant == nil || code == nil {
		return false, fmt.Errorf("%w: grant and code are required", store.ErrInvalidInput)
	}
	if err := grant.ValidateBoundary(); err != nil {
		return false, err
	}
	reqUID, err := parseUUID(requestID)
	if err != nil {
		return false, err
	}
	grantUID, err := parseUUID(grant.ID)
	if err != nil {
		return false, err
	}
	userUID, err := parseUUID(grant.UserID)
	if err != nil {
		return false, err
	}
	codeUID, err := parseUUID(code.ID)
	if err != nil {
		return false, err
	}
	var projectUID *uuid.UUID
	if grant.ProjectID != "" {
		parsed, err := parseUUID(grant.ProjectID)
		if err != nil {
			return false, err
		}
		projectUID = &parsed
	}

	grantScopesJSON, err := marshalStringSliceJSON(grant.Scopes)
	if err != nil {
		return false, fmt.Errorf("marshal grant scopes: %w", err)
	}
	codeScopesJSON, err := marshalStringSliceJSON(code.Scopes)
	if err != nil {
		return false, fmt.Errorf("marshal code scopes: %w", err)
	}
	var ceilingJSON *string
	if grant.CeilingPermissionIDsSet {
		raw, err := marshalStringSliceJSON(grant.CeilingPermissionIDs)
		if err != nil {
			return false, fmt.Errorf("marshal ceiling permission ids: %w", err)
		}
		ceilingJSON = &raw
	}

	now = now.UTC().Truncate(time.Microsecond)
	if grant.CreatedAt.IsZero() {
		grant.CreatedAt = now
	} else {
		grant.CreatedAt = grant.CreatedAt.UTC().Truncate(time.Microsecond)
	}
	grant.UpdatedAt = now
	if code.CreatedAt.IsZero() {
		code.CreatedAt = now
	} else {
		code.CreatedAt = code.CreatedAt.UTC().Truncate(time.Microsecond)
	}
	code.ExpiresAt = code.ExpiresAt.UTC().Truncate(time.Microsecond)

	run := func(c *ent.Client) (bool, error) {
		n, err := c.MCPOAuthAuthRequest.Update().
			Where(
				mcpoauthauthrequest.ID(reqUID),
				mcpoauthauthrequest.ConsumedAtIsNil(),
				mcpoauthauthrequest.ExpiresAtGT(now),
			).
			SetConsumedAt(now).
			Save(ctx)
		if err != nil {
			return false, mapError(err)
		}
		if n != 1 {
			return false, nil
		}

		gb := c.MCPOAuthGrant.Create().
			SetID(grantUID).
			SetUserID(userUID).
			SetClientID(grant.ClientID).
			SetClientName(grant.ClientName).
			SetClientKind(grant.ClientKind).
			SetResource(grant.Resource).
			SetBoundaryKind(grant.BoundaryKind).
			SetScopes(grantScopesJSON).
			SetCeilingVersion(int32(grant.CeilingVersion)).
			SetRevoked(false).
			SetCreatedAt(grant.CreatedAt).
			SetUpdatedAt(grant.UpdatedAt)
		if projectUID != nil {
			gb = gb.SetProjectID(*projectUID)
		}
		if ceilingJSON != nil {
			gb = gb.SetCeilingPermissionIds(*ceilingJSON)
		}
		if _, err := gb.Save(ctx); err != nil {
			return false, mapError(err)
		}

		if _, err := c.MCPOAuthAuthCode.Create().
			SetID(codeUID).
			SetCodeHash(code.CodeHash).
			SetGrantID(grantUID).
			SetUserID(userUID).
			SetClientID(code.ClientID).
			SetRedirectURI(code.RedirectURI).
			SetCodeChallenge(code.CodeChallenge).
			SetResource(code.Resource).
			SetScopes(codeScopesJSON).
			SetExpiresAt(code.ExpiresAt).
			SetCreatedAt(code.CreatedAt).
			Save(ctx); err != nil {
			return false, mapError(err)
		}
		return true, nil
	}

	if s.inTx {
		return run(s.client)
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return false, mapError(err)
	}
	ok, err := run(tx.Client())
	if err != nil {
		_ = tx.Rollback()
		return false, err
	}
	if !ok {
		_ = tx.Rollback()
		return false, nil
	}
	if err := tx.Commit(); err != nil {
		return false, mapError(err)
	}
	return true, nil
}

func (s *MCPOAuthStore) GetMCPOAuthAuthCodeByHash(ctx context.Context, codeHash string) (*store.MCPOAuthAuthCode, error) {
	if strings.TrimSpace(codeHash) == "" {
		return nil, store.ErrNotFound
	}
	e, err := s.client.MCPOAuthAuthCode.Query().
		Where(mcpoauthauthcode.CodeHash(codeHash)).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entAuthCodeToStore(e), nil
}

func (s *MCPOAuthStore) ConsumeMCPOAuthAuthCodeAndMintAccessToken(ctx context.Context, codeID string, now time.Time, token *store.MCPOAuthAccessToken) (bool, error) {
	return s.ConsumeMCPOAuthAuthCodeAndMintTokens(ctx, codeID, now, token, nil)
}

func (s *MCPOAuthStore) ConsumeMCPOAuthAuthCodeAndMintTokens(ctx context.Context, codeID string, now time.Time, token *store.MCPOAuthAccessToken, refresh *store.MCPOAuthRefreshToken) (bool, error) {
	if token == nil {
		return false, fmt.Errorf("%w: token is nil", store.ErrInvalidInput)
	}
	if err := token.ValidateBoundary(); err != nil {
		return false, err
	}
	codeUID, err := parseUUID(codeID)
	if err != nil {
		return false, err
	}
	tokUID, err := parseUUID(token.ID)
	if err != nil {
		return false, err
	}
	grantUID, err := parseUUID(token.GrantID)
	if err != nil {
		return false, err
	}
	userUID, err := parseUUID(token.UserID)
	if err != nil {
		return false, err
	}
	var projectUID *uuid.UUID
	if token.ProjectID != "" {
		parsed, err := parseUUID(token.ProjectID)
		if err != nil {
			return false, err
		}
		projectUID = &parsed
	}
	scopesJSON, err := marshalStringSliceJSON(token.Scopes)
	if err != nil {
		return false, fmt.Errorf("marshal token scopes: %w", err)
	}
	var ceilingJSON *string
	if token.CeilingPermissionIDsSet {
		raw, err := marshalStringSliceJSON(token.CeilingPermissionIDs)
		if err != nil {
			return false, fmt.Errorf("marshal ceiling permission ids: %w", err)
		}
		ceilingJSON = &raw
	}

	var (
		refreshUID       uuid.UUID
		refreshParentUID *uuid.UUID
	)
	if refresh != nil {
		refreshUID, err = parseUUID(refresh.ID)
		if err != nil {
			return false, err
		}
		if refresh.ParentID != "" {
			parsed, err := parseUUID(refresh.ParentID)
			if err != nil {
				return false, err
			}
			refreshParentUID = &parsed
		}
	}

	now = now.UTC().Truncate(time.Microsecond)
	if token.CreatedAt.IsZero() {
		token.CreatedAt = now
	} else {
		token.CreatedAt = token.CreatedAt.UTC().Truncate(time.Microsecond)
	}
	token.ExpiresAt = token.ExpiresAt.UTC().Truncate(time.Microsecond)
	if refresh != nil {
		if refresh.CreatedAt.IsZero() {
			refresh.CreatedAt = now
		} else {
			refresh.CreatedAt = refresh.CreatedAt.UTC().Truncate(time.Microsecond)
		}
		refresh.ExpiresAt = refresh.ExpiresAt.UTC().Truncate(time.Microsecond)
	}

	run := func(c *ent.Client) (bool, error) {
		n, err := c.MCPOAuthAuthCode.Update().
			Where(
				mcpoauthauthcode.ID(codeUID),
				mcpoauthauthcode.ConsumedAtIsNil(),
			).
			SetConsumedAt(now).
			Save(ctx)
		if err != nil {
			return false, mapError(err)
		}
		if n != 1 {
			return false, nil
		}

		tb := c.MCPOAuthAccessToken.Create().
			SetID(tokUID).
			SetGrantID(grantUID).
			SetUserID(userUID).
			SetClientID(token.ClientID).
			SetKeyHash(token.KeyHash).
			SetPrefix(token.Prefix).
			SetResource(token.Resource).
			SetBoundaryKind(token.BoundaryKind).
			SetScopes(scopesJSON).
			SetCeilingVersion(int32(token.CeilingVersion)).
			SetRevoked(false).
			SetExpiresAt(token.ExpiresAt).
			SetCreatedAt(token.CreatedAt)
		if projectUID != nil {
			tb = tb.SetProjectID(*projectUID)
		}
		if ceilingJSON != nil {
			tb = tb.SetCeilingPermissionIds(*ceilingJSON)
		}
		if _, err := tb.Save(ctx); err != nil {
			return false, mapError(err)
		}

		if refresh != nil {
			rb := c.MCPOAuthRefreshToken.Create().
				SetID(refreshUID).
				SetGrantID(grantUID).
				SetUserID(userUID).
				SetClientID(refresh.ClientID).
				SetTokenHash(refresh.TokenHash).
				SetResource(refresh.Resource).
				SetRevoked(false).
				SetExpiresAt(refresh.ExpiresAt).
				SetCreatedAt(refresh.CreatedAt)
			if refreshParentUID != nil {
				rb = rb.SetParentID(*refreshParentUID)
			}
			if _, err := rb.Save(ctx); err != nil {
				return false, mapError(err)
			}
		}

		_, err = c.MCPOAuthGrant.Update().
			Where(mcpoauthgrant.ID(grantUID)).
			SetLastUsedAt(now).
			SetUpdatedAt(now).
			Save(ctx)
		if err != nil {
			return false, mapError(err)
		}
		return true, nil
	}

	if s.inTx {
		return run(s.client)
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return false, mapError(err)
	}
	ok, err := run(tx.Client())
	if err != nil {
		_ = tx.Rollback()
		return false, err
	}
	if !ok {
		_ = tx.Rollback()
		return false, nil
	}
	if err := tx.Commit(); err != nil {
		return false, mapError(err)
	}
	return true, nil
}

func (s *MCPOAuthStore) GetMCPOAuthGrant(ctx context.Context, id string) (*store.MCPOAuthGrant, error) {
	uid, err := parseUUID(id)
	if err != nil {
		return nil, err
	}
	e, err := s.client.MCPOAuthGrant.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	return entGrantToStore(e), nil
}

func (s *MCPOAuthStore) ListMCPOAuthGrantsByUser(ctx context.Context, userID string) ([]*store.MCPOAuthGrant, error) {
	userUID, err := parseUUID(userID)
	if err != nil {
		return nil, err
	}
	rows, err := s.client.MCPOAuthGrant.Query().
		Where(
			mcpoauthgrant.UserID(userUID),
			mcpoauthgrant.Revoked(false),
		).
		Order(ent.Desc(mcpoauthgrant.FieldCreatedAt)).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]*store.MCPOAuthGrant, 0, len(rows))
	for _, row := range rows {
		out = append(out, entGrantToStore(row))
	}
	return out, nil
}

func (s *MCPOAuthStore) RevokeMCPOAuthGrantFamilyForUser(ctx context.Context, grantID, userID string, now time.Time) (bool, error) {
	grantUID, err := parseUUID(grantID)
	if err != nil {
		return false, err
	}
	userUID, err := parseUUID(userID)
	if err != nil {
		return false, err
	}
	now = now.UTC().Truncate(time.Microsecond)

	run := func(c *ent.Client) (bool, error) {
		n, err := c.MCPOAuthGrant.Update().
			Where(
				mcpoauthgrant.ID(grantUID),
				mcpoauthgrant.UserID(userUID),
				mcpoauthgrant.Revoked(false),
			).
			SetRevoked(true).
			SetRevokedAt(now).
			SetUpdatedAt(now).
			Save(ctx)
		if err != nil {
			return false, mapError(err)
		}
		if n == 0 {
			return false, nil
		}
		if _, err := c.MCPOAuthAccessToken.Update().
			Where(mcpoauthaccesstoken.GrantID(grantUID)).
			SetRevoked(true).
			Save(ctx); err != nil {
			return false, mapError(err)
		}
		if _, err := c.MCPOAuthRefreshToken.Update().
			Where(mcpoauthrefreshtoken.GrantID(grantUID)).
			SetRevoked(true).
			Save(ctx); err != nil {
			return false, mapError(err)
		}
		return true, nil
	}

	if s.inTx {
		return run(s.client)
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return false, mapError(err)
	}
	revoked, err := run(tx.Client())
	if err != nil {
		_ = tx.Rollback()
		return false, err
	}
	if !revoked {
		_ = tx.Rollback()
		return false, nil
	}
	if err := tx.Commit(); err != nil {
		return false, mapError(err)
	}
	return true, nil
}

func (s *MCPOAuthStore) RevokeMCPOAuthGrantFamily(ctx context.Context, grantID string, now time.Time) error {
	grantUID, err := parseUUID(grantID)
	if err != nil {
		return err
	}
	now = now.UTC().Truncate(time.Microsecond)

	run := func(c *ent.Client) error {
		if _, err := c.MCPOAuthGrant.Update().
			Where(mcpoauthgrant.ID(grantUID)).
			SetRevoked(true).
			SetRevokedAt(now).
			SetUpdatedAt(now).
			Save(ctx); err != nil {
			return mapError(err)
		}
		if _, err := c.MCPOAuthAccessToken.Update().
			Where(mcpoauthaccesstoken.GrantID(grantUID)).
			SetRevoked(true).
			Save(ctx); err != nil {
			return mapError(err)
		}
		if _, err := c.MCPOAuthRefreshToken.Update().
			Where(mcpoauthrefreshtoken.GrantID(grantUID)).
			SetRevoked(true).
			Save(ctx); err != nil {
			return mapError(err)
		}
		return nil
	}

	if s.inTx {
		return run(s.client)
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return mapError(err)
	}
	if err := run(tx.Client()); err != nil {
		_ = tx.Rollback()
		return err
	}
	return mapError(tx.Commit())
}

func (s *MCPOAuthStore) GetMCPOAuthAccessTokenByHash(ctx context.Context, keyHash string) (*store.MCPOAuthAccessToken, error) {
	if strings.TrimSpace(keyHash) == "" {
		return nil, store.ErrNotFound
	}
	e, err := s.client.MCPOAuthAccessToken.Query().
		Where(mcpoauthaccesstoken.KeyHash(keyHash)).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entAccessTokenToStore(e), nil
}

func (s *MCPOAuthStore) TouchMCPOAuthAccessTokenLastUsed(ctx context.Context, id string, usedAt time.Time) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	usedAt = usedAt.UTC().Truncate(time.Microsecond)
	_, err = s.client.MCPOAuthAccessToken.Update().
		Where(mcpoauthaccesstoken.ID(uid)).
		SetLastUsedAt(usedAt).
		Save(ctx)
	return mapError(err)
}

func (s *MCPOAuthStore) GetMCPOAuthAccessToken(ctx context.Context, id string) (*store.MCPOAuthAccessToken, error) {
	uid, err := parseUUID(id)
	if err != nil {
		return nil, err
	}
	e, err := s.client.MCPOAuthAccessToken.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	return entAccessTokenToStore(e), nil
}

func (s *MCPOAuthStore) RevokeMCPOAuthAccessToken(ctx context.Context, id string) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	_, err = s.client.MCPOAuthAccessToken.Update().
		Where(mcpoauthaccesstoken.ID(uid)).
		SetRevoked(true).
		Save(ctx)
	return mapError(err)
}

func (s *MCPOAuthStore) RevokeMCPOAuthForUser(ctx context.Context, userID string, now time.Time) (int, error) {
	userUID, err := parseUUID(userID)
	if err != nil {
		return 0, err
	}
	now = now.UTC().Truncate(time.Microsecond)

	run := func(c *ent.Client) (int, error) {
		n, err := c.MCPOAuthGrant.Update().
			Where(
				mcpoauthgrant.UserID(userUID),
				mcpoauthgrant.Revoked(false),
			).
			SetRevoked(true).
			SetRevokedAt(now).
			SetUpdatedAt(now).
			Save(ctx)
		if err != nil {
			return 0, mapError(err)
		}
		if _, err := c.MCPOAuthAccessToken.Update().
			Where(
				mcpoauthaccesstoken.UserID(userUID),
				mcpoauthaccesstoken.Revoked(false),
			).
			SetRevoked(true).
			Save(ctx); err != nil {
			return 0, mapError(err)
		}
		if _, err := c.MCPOAuthRefreshToken.Update().
			Where(
				mcpoauthrefreshtoken.UserID(userUID),
				mcpoauthrefreshtoken.Revoked(false),
			).
			SetRevoked(true).
			Save(ctx); err != nil {
			return 0, mapError(err)
		}
		return n, nil
	}

	if s.inTx {
		return run(s.client)
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return 0, mapError(err)
	}
	n, err := run(tx.Client())
	if err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, mapError(err)
	}
	return n, nil
}

func (s *MCPOAuthStore) GetMCPOAuthRefreshTokenByHash(ctx context.Context, tokenHash string) (*store.MCPOAuthRefreshToken, error) {
	if strings.TrimSpace(tokenHash) == "" {
		return nil, store.ErrNotFound
	}
	e, err := s.client.MCPOAuthRefreshToken.Query().
		Where(mcpoauthrefreshtoken.TokenHash(tokenHash)).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entRefreshTokenToStore(e), nil
}

func (s *MCPOAuthStore) RotateMCPOAuthRefreshToken(ctx context.Context, oldRefreshTokenID string, now time.Time, newRefreshToken *store.MCPOAuthRefreshToken, newAccessToken *store.MCPOAuthAccessToken) (bool, error) {
	if newRefreshToken == nil || newAccessToken == nil {
		return false, fmt.Errorf("%w: new refresh token and access token are required", store.ErrInvalidInput)
	}
	if err := newAccessToken.ValidateBoundary(); err != nil {
		return false, err
	}
	oldUID, err := parseUUID(oldRefreshTokenID)
	if err != nil {
		return false, err
	}
	newRefreshUID, err := parseUUID(newRefreshToken.ID)
	if err != nil {
		return false, err
	}
	newAccessUID, err := parseUUID(newAccessToken.ID)
	if err != nil {
		return false, err
	}
	grantUID, err := parseUUID(newRefreshToken.GrantID)
	if err != nil {
		return false, err
	}
	userUID, err := parseUUID(newRefreshToken.UserID)
	if err != nil {
		return false, err
	}
	var parentUID *uuid.UUID
	if newRefreshToken.ParentID != "" {
		parsed, err := parseUUID(newRefreshToken.ParentID)
		if err != nil {
			return false, err
		}
		parentUID = &parsed
	}
	var projectUID *uuid.UUID
	if newAccessToken.ProjectID != "" {
		parsed, err := parseUUID(newAccessToken.ProjectID)
		if err != nil {
			return false, err
		}
		projectUID = &parsed
	}
	scopesJSON, err := marshalStringSliceJSON(newAccessToken.Scopes)
	if err != nil {
		return false, fmt.Errorf("marshal token scopes: %w", err)
	}
	var ceilingJSON *string
	if newAccessToken.CeilingPermissionIDsSet {
		raw, err := marshalStringSliceJSON(newAccessToken.CeilingPermissionIDs)
		if err != nil {
			return false, fmt.Errorf("marshal ceiling permission ids: %w", err)
		}
		ceilingJSON = &raw
	}

	now = now.UTC().Truncate(time.Microsecond)
	if newRefreshToken.CreatedAt.IsZero() {
		newRefreshToken.CreatedAt = now
	} else {
		newRefreshToken.CreatedAt = newRefreshToken.CreatedAt.UTC().Truncate(time.Microsecond)
	}
	newRefreshToken.ExpiresAt = newRefreshToken.ExpiresAt.UTC().Truncate(time.Microsecond)
	if newAccessToken.CreatedAt.IsZero() {
		newAccessToken.CreatedAt = now
	} else {
		newAccessToken.CreatedAt = newAccessToken.CreatedAt.UTC().Truncate(time.Microsecond)
	}
	newAccessToken.ExpiresAt = newAccessToken.ExpiresAt.UTC().Truncate(time.Microsecond)

	run := func(c *ent.Client) (bool, error) {
		grantActive, err := c.MCPOAuthGrant.Query().
			Where(
				mcpoauthgrant.ID(grantUID),
				mcpoauthgrant.Revoked(false),
			).
			Exist(ctx)
		if err != nil {
			return false, mapError(err)
		}
		if !grantActive {
			return false, nil
		}

		n, err := c.MCPOAuthRefreshToken.Update().
			Where(
				mcpoauthrefreshtoken.ID(oldUID),
				mcpoauthrefreshtoken.RotatedAtIsNil(),
				mcpoauthrefreshtoken.Revoked(false),
			).
			SetRotatedAt(now).
			Save(ctx)
		if err != nil {
			return false, mapError(err)
		}
		if n != 1 {
			return false, nil
		}

		rb := c.MCPOAuthRefreshToken.Create().
			SetID(newRefreshUID).
			SetGrantID(grantUID).
			SetUserID(userUID).
			SetClientID(newRefreshToken.ClientID).
			SetTokenHash(newRefreshToken.TokenHash).
			SetResource(newRefreshToken.Resource).
			SetRevoked(false).
			SetExpiresAt(newRefreshToken.ExpiresAt).
			SetCreatedAt(newRefreshToken.CreatedAt)
		if parentUID != nil {
			rb = rb.SetParentID(*parentUID)
		}
		if _, err := rb.Save(ctx); err != nil {
			return false, mapError(err)
		}

		tb := c.MCPOAuthAccessToken.Create().
			SetID(newAccessUID).
			SetGrantID(grantUID).
			SetUserID(userUID).
			SetClientID(newAccessToken.ClientID).
			SetKeyHash(newAccessToken.KeyHash).
			SetPrefix(newAccessToken.Prefix).
			SetResource(newAccessToken.Resource).
			SetBoundaryKind(newAccessToken.BoundaryKind).
			SetScopes(scopesJSON).
			SetCeilingVersion(int32(newAccessToken.CeilingVersion)).
			SetRevoked(false).
			SetExpiresAt(newAccessToken.ExpiresAt).
			SetCreatedAt(newAccessToken.CreatedAt)
		if projectUID != nil {
			tb = tb.SetProjectID(*projectUID)
		}
		if ceilingJSON != nil {
			tb = tb.SetCeilingPermissionIds(*ceilingJSON)
		}
		if _, err := tb.Save(ctx); err != nil {
			return false, mapError(err)
		}

		if _, err := c.MCPOAuthGrant.Update().
			Where(mcpoauthgrant.ID(grantUID)).
			SetLastUsedAt(now).
			SetUpdatedAt(now).
			Save(ctx); err != nil {
			return false, mapError(err)
		}
		return true, nil
	}

	if s.inTx {
		return run(s.client)
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return false, mapError(err)
	}
	ok, err := run(tx.Client())
	if err != nil {
		_ = tx.Rollback()
		return false, err
	}
	if !ok {
		_ = tx.Rollback()
		return false, nil
	}
	if err := tx.Commit(); err != nil {
		return false, mapError(err)
	}
	return true, nil
}

func (s *MCPOAuthStore) SweepMCPOAuthExpired(ctx context.Context, cutoffs store.MCPOAuthSweepCutoffs) (store.MCPOAuthSweepResult, error) {
	var res store.MCPOAuthSweepResult

	if !cutoffs.AuthRequestsExpiresBefore.IsZero() {
		cutoff := cutoffs.AuthRequestsExpiresBefore.UTC().Truncate(time.Microsecond)
		n, err := s.client.MCPOAuthAuthRequest.Delete().
			Where(mcpoauthauthrequest.ExpiresAtLT(cutoff)).
			Exec(ctx)
		if err != nil {
			return res, mapError(err)
		}
		res.AuthRequestsDeleted = n
	}

	if !cutoffs.AuthCodesExpiresBefore.IsZero() {
		cutoff := cutoffs.AuthCodesExpiresBefore.UTC().Truncate(time.Microsecond)
		n, err := s.client.MCPOAuthAuthCode.Delete().
			Where(mcpoauthauthcode.ExpiresAtLT(cutoff)).
			Exec(ctx)
		if err != nil {
			return res, mapError(err)
		}
		res.AuthCodesDeleted = n
	}

	if !cutoffs.AccessTokensExpiresBefore.IsZero() {
		cutoff := cutoffs.AccessTokensExpiresBefore.UTC().Truncate(time.Microsecond)
		n, err := s.client.MCPOAuthAccessToken.Delete().
			Where(mcpoauthaccesstoken.ExpiresAtLT(cutoff)).
			Exec(ctx)
		if err != nil {
			return res, mapError(err)
		}
		res.AccessTokensDeleted = n
	}

	if !cutoffs.RefreshTokensTerminalBefore.IsZero() {
		cutoff := cutoffs.RefreshTokensTerminalBefore.UTC().Truncate(time.Microsecond)
		revokedGrantIDs, err := s.client.MCPOAuthGrant.Query().
			Where(
				mcpoauthgrant.Revoked(true),
				mcpoauthgrant.RevokedAtNotNil(),
				mcpoauthgrant.RevokedAtLT(cutoff),
			).
			IDs(ctx)
		if err != nil {
			return res, mapError(err)
		}
		pred := mcpoauthrefreshtoken.Or(
			mcpoauthrefreshtoken.And(
				mcpoauthrefreshtoken.RotatedAtNotNil(),
				mcpoauthrefreshtoken.RotatedAtLT(cutoff),
			),
			mcpoauthrefreshtoken.ExpiresAtLT(cutoff),
		)
		if len(revokedGrantIDs) > 0 {
			pred = mcpoauthrefreshtoken.Or(
				pred,
				mcpoauthrefreshtoken.And(
					mcpoauthrefreshtoken.Revoked(true),
					mcpoauthrefreshtoken.GrantIDIn(revokedGrantIDs...),
				),
			)
		}
		n, err := s.client.MCPOAuthRefreshToken.Delete().
			Where(pred).
			Exec(ctx)
		if err != nil {
			return res, mapError(err)
		}
		res.RefreshTokensDeleted = n
	}

	if !cutoffs.GrantsRevokedBefore.IsZero() {
		cutoff := cutoffs.GrantsRevokedBefore.UTC().Truncate(time.Microsecond)
		n, err := s.client.MCPOAuthGrant.Delete().
			Where(
				mcpoauthgrant.Revoked(true),
				mcpoauthgrant.RevokedAtNotNil(),
				mcpoauthgrant.RevokedAtLT(cutoff),
			).
			Exec(ctx)
		if err != nil {
			return res, mapError(err)
		}
		res.GrantsDeleted = n
	}

	if !cutoffs.ClientsExpiresBefore.IsZero() {
		cutoff := cutoffs.ClientsExpiresBefore.UTC().Truncate(time.Microsecond)
		n, err := s.client.MCPOAuthClient.Delete().
			Where(
				mcpoauthclient.ExpiresAtNotNil(),
				mcpoauthclient.ExpiresAtLT(cutoff),
			).
			Exec(ctx)
		if err != nil {
			return res, mapError(err)
		}
		res.ClientsDeleted = n
	}

	return res, nil
}

var _ store.MCPOAuthStore = (*MCPOAuthStore)(nil)
