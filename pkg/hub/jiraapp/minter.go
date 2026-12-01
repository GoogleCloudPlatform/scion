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

package jiraapp

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	// defaultCacheRefreshSkew refreshes a cached token when fewer than 5
	// minutes remain before expiry (§3.6.2).
	defaultCacheRefreshSkew = 5 * time.Minute

	// defaultAuthFailureDebounceWindow ensures the minter writes auth_failed
	// status at most once per minute per ASA (§3.3 writers table).
	defaultAuthFailureDebounceWindow = 1 * time.Minute

	// defaultFlightTimeout bounds a singleflight mint detached from the first
	// caller's cancellation so one canceled caller cannot abort other waiters
	// while still guaranteeing an upper bound on upstream calls.
	defaultFlightTimeout = 25 * time.Second
)

// CredentialLookup loads an ASA's OAuth client_id and hub-internal
// client_secret for minting.
type CredentialLookup func(ctx context.Context, asaID string) (clientID, clientSecret string, err error)

// StatusRecorder persists monotonic checked_at-guarded status updates for an ASA.
type StatusRecorder interface {
	UpdateJiraServiceAccountStatus(ctx context.Context, id string, update store.JiraServiceAccountStatusUpdate) (bool, error)
}

// MinterConfig configures a Minter.
type MinterConfig struct {
	Client                   *Client
	Credentials              CredentialLookup
	StatusRecorder           StatusRecorder
	CacheRefreshSkew         time.Duration
	AuthFailureDebounceAfter time.Duration
	FlightTimeout            time.Duration
	Now                      func() time.Time
}

type tokenCacheKey struct {
	asaID       string
	accessLevel string
}

// Minter mints and caches short-lived Atlassian OAuth 2.0 tokens per
// (service_account_id, access_level) with singleflight deduplication and a
// per-ASA debounced auth_failed status recorder (§3.3, §3.6.2).
type Minter struct {
	client        *Client
	credentials   CredentialLookup
	statusStore   StatusRecorder
	refreshSkew   time.Duration
	debounceWait  time.Duration
	flightTimeout time.Duration
	nowFn         func() time.Time

	sf singleflight.Group

	mu                sync.Mutex
	cache             map[tokenCacheKey]MintedToken
	gen               map[string]uint64
	lastAuthFailWrite map[string]time.Time
}

// NewMinter constructs a new Minter.
func NewMinter(cfg MinterConfig) *Minter {
	skew := cfg.CacheRefreshSkew
	if skew <= 0 {
		skew = defaultCacheRefreshSkew
	}
	debounce := cfg.AuthFailureDebounceAfter
	if debounce <= 0 {
		debounce = defaultAuthFailureDebounceWindow
	}
	flightTimeout := cfg.FlightTimeout
	if flightTimeout <= 0 {
		flightTimeout = defaultFlightTimeout
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Minter{
		client:            cfg.Client,
		credentials:       cfg.Credentials,
		statusStore:       cfg.StatusRecorder,
		refreshSkew:       skew,
		debounceWait:      debounce,
		flightTimeout:     flightTimeout,
		nowFn:             nowFn,
		cache:             make(map[tokenCacheKey]MintedToken),
		gen:               make(map[string]uint64),
		lastAuthFailWrite: make(map[string]time.Time),
	}
}

// MintForASA returns a valid bearer token for (asaID, accessLevel), serving
// from the in-memory cache when at least refreshSkew remains before expiry and
// deduplicating concurrent refreshes with singleflight.
//
// On ErrCodeASAAuthFailed, MintForASA records State=auth_failed and
// LastErrorCode (debounced at most once per minute per ASA). On
// ErrCodeInvalidScope, MintForASA records LastErrorCode=invalid_scope with the
// same debounce, generation, and checked_at guards while preserving the ASA's
// existing State and MCP status fields (§3.6.1, §3.6.2).
func (m *Minter) MintForASA(ctx context.Context, asaID, accessLevel string) (MintedToken, error) {
	asaID = strings.TrimSpace(asaID)
	if asaID == "" {
		return MintedToken{}, &Error{
			Code:    ErrCodeInvalidConfig,
			Message: "Atlassian service account id is required",
		}
	}
	if _, err := ScopeForAccessLevel(accessLevel); err != nil {
		return MintedToken{}, err
	}
	if m.client == nil || m.credentials == nil {
		return MintedToken{}, &Error{
			Code:    ErrCodeInvalidConfig,
			Message: "jira minter is not configured",
		}
	}

	key := tokenCacheKey{asaID: asaID, accessLevel: accessLevel}
	if tok, ok := m.getCached(key); ok {
		return tok, nil
	}

	startGen := m.generation(asaID)
	sfKey := fmt.Sprintf("%s|%s|%d", asaID, accessLevel, startGen)
	ch := m.sf.DoChan(sfKey, func() (any, error) {
		if tok, ok := m.getCached(key); ok {
			return tok, nil
		}
		flightCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.flightTimeout)
		defer cancel()

		clientID, clientSecret, credErr := m.credentials(flightCtx, asaID)
		if credErr != nil {
			return MintedToken{}, fmt.Errorf("load Atlassian service account credentials: %w", credErr)
		}
		tok, mintErr := m.client.MintToken(flightCtx, clientID, clientSecret, accessLevel)
		if mintErr != nil {
			switch {
			case IsAuthFailure(mintErr):
				_, _ = m.recordMintErrorForGeneration(flightCtx, asaID, ErrorCodeOf(mintErr), true, &startGen)
			case IsInvalidScope(mintErr):
				_, _ = m.recordMintErrorForGeneration(flightCtx, asaID, ErrorCodeOf(mintErr), false, &startGen)
			}
			return MintedToken{}, mintErr
		}
		m.putCachedIfGeneration(key, startGen, tok)
		return tok, nil
	})

	select {
	case <-ctx.Done():
		return MintedToken{}, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return MintedToken{}, res.Err
		}
		return res.Val.(MintedToken), nil
	}
}

// statusGetter is an optional interface that StatusRecorder implementations
// (such as store.Store) may satisfy so RecordAuthFailure can preserve existing
// non-OAuth status fields (mcp_ok, mcp_read_ok, mcp_error_code) when setting
// state=auth_failed.
type statusGetter interface {
	GetJiraServiceAccount(ctx context.Context, id string) (*store.JiraServiceAccount, error)
}

// RecordAuthFailure writes State=auth_failed and LastErrorCode to the ASA's
// status using the store's monotonic checked_at guard while preserving existing
// MCP status fields (mcp_ok, mcp_read_ok, mcp_error_code), debounced in memory
// to at most once per minute per ASA (§3.3 writers table). Returns
// recorded=true when a store write was actually applied, recorded=false when
// debounced or superseded by a newer checked_at in the store.
func (m *Minter) RecordAuthFailure(ctx context.Context, asaID, errorCode string) (recorded bool, err error) {
	return m.recordMintErrorForGeneration(ctx, asaID, errorCode, true, nil)
}

func (m *Minter) recordMintErrorForGeneration(
	ctx context.Context,
	asaID, errorCode string,
	failASA bool,
	expectedGen *uint64,
) (recorded bool, err error) {
	asaID = strings.TrimSpace(asaID)
	if asaID == "" || m.statusStore == nil {
		return false, nil
	}
	if errorCode == "" {
		errorCode = ErrCodeASAAuthFailed
	}

	now := m.nowFn().UTC().Truncate(time.Microsecond)

	m.mu.Lock()
	if expectedGen != nil && m.gen[asaID] != *expectedGen {
		m.mu.Unlock()
		return false, nil
	}
	if prev, ok := m.lastAuthFailWrite[asaID]; ok && now.Sub(prev) < m.debounceWait {
		m.mu.Unlock()
		return false, nil
	}
	// Reserve the slot optimistically so concurrent callers within the same
	// instant don't stampede the store; roll back on error or mid-read
	// invalidation.
	prev, hadPrev := m.lastAuthFailWrite[asaID]
	m.lastAuthFailWrite[asaID] = now
	m.mu.Unlock()

	rollbackDebounce := func() {
		m.mu.Lock()
		if m.lastAuthFailWrite[asaID].Equal(now) {
			if hadPrev {
				m.lastAuthFailWrite[asaID] = prev
			} else {
				delete(m.lastAuthFailWrite, asaID)
			}
		}
		m.mu.Unlock()
	}

	nextStatus := store.JiraServiceAccountStatus{
		LastErrorCode: errorCode,
	}
	if failASA {
		nextStatus.State = store.JiraASAStateAuthFailed
	}
	if getter, ok := m.statusStore.(statusGetter); ok {
		cur, getErr := getter.GetJiraServiceAccount(ctx, asaID)
		if getErr != nil {
			rollbackDebounce()
			return false, getErr
		}
		if cur != nil {
			nextStatus = cloneStatusPreservingMCP(cur.Status, errorCode, failASA)
		}
	}

	if expectedGen != nil {
		m.mu.Lock()
		stale := m.gen[asaID] != *expectedGen
		m.mu.Unlock()
		if stale {
			rollbackDebounce()
			return false, nil
		}
	}

	applied, err := m.statusStore.UpdateJiraServiceAccountStatus(ctx, asaID, store.JiraServiceAccountStatusUpdate{
		Status:    nextStatus,
		CheckedAt: now,
	})
	if err != nil {
		rollbackDebounce()
		return false, err
	}
	return applied, nil
}

func cloneStatusPreservingMCP(existing store.JiraServiceAccountStatus, errorCode string, failASA bool) store.JiraServiceAccountStatus {
	out := existing
	if failASA {
		out.State = store.JiraASAStateAuthFailed
	}
	out.LastErrorCode = errorCode
	if existing.MCPOK != nil {
		v := *existing.MCPOK
		out.MCPOK = &v
	}
	if existing.MCPReadOK != nil {
		v := *existing.MCPReadOK
		out.MCPReadOK = &v
	}
	return out
}

// Invalidate evicts all cached tokens and auth-failure debounce state for asaID.
// Call this on pool writes (update, verify, delete) so rotated credentials take
// effect immediately (§3.6.2).
func (m *Minter) Invalidate(asaID string) {
	asaID = strings.TrimSpace(asaID)
	if asaID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gen[asaID]++
	for k := range m.cache {
		if k.asaID == asaID {
			delete(m.cache, k)
		}
	}
	delete(m.lastAuthFailWrite, asaID)
}

func (m *Minter) generation(asaID string) uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.gen[asaID]
}

func (m *Minter) getCached(key tokenCacheKey) (MintedToken, bool) {
	now := m.nowFn().UTC()
	m.mu.Lock()
	defer m.mu.Unlock()
	tok, ok := m.cache[key]
	if !ok {
		return MintedToken{}, false
	}
	if !tok.ExpiresAt.After(now.Add(m.refreshSkew)) {
		delete(m.cache, key)
		return MintedToken{}, false
	}
	return tok, true
}

func (m *Minter) putCachedIfGeneration(key tokenCacheKey, expectedGen uint64, tok MintedToken) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.gen[key.asaID] != expectedGen {
		return
	}
	m.cache[key] = tok
}
