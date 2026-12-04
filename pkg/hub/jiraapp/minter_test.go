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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type fakeStatusRecorder struct {
	mu      sync.Mutex
	calls   []store.JiraServiceAccountStatusUpdate
	stored  *time.Time
	current *store.JiraServiceAccount
	retErr  error
}

func (f *fakeStatusRecorder) GetJiraServiceAccount(_ context.Context, id string) (*store.JiraServiceAccount, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.current == nil {
		return &store.JiraServiceAccount{ID: id}, nil
	}
	copied := *f.current
	return &copied, nil
}

func (f *fakeStatusRecorder) UpdateJiraServiceAccountStatus(_ context.Context, _ string, upd store.JiraServiceAccountStatusUpdate) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.retErr != nil {
		return false, f.retErr
	}
	f.calls = append(f.calls, upd)
	if f.stored != nil && !upd.CheckedAt.After(*f.stored) {
		return false, nil
	}
	t := upd.CheckedAt
	f.stored = &t
	return true, nil
}

func (f *fakeStatusRecorder) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func TestMinter_CacheSingleflightAndInvalidate(t *testing.T) {
	var nowMu sync.Mutex
	curNow := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		defer nowMu.Unlock()
		curNow = curNow.Add(d)
	}

	var mintCalls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := mintCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "tok-" + string(rune('0'+n)),
			"expires_in":   3600,
			"scope":        ReadScopes,
		})
	}))
	defer ts.Close()

	client := NewClient(ClientConfig{
		Endpoints:                  Endpoints{AuthURL: ts.URL},
		HTTPClient:                 ts.Client(),
		Now:                        getNow,
		AllowNonAtlassianEndpoints: true,
	})
	minter := NewMinter(MinterConfig{
		Client: client,
		Credentials: func(_ context.Context, _ string) (string, string, error) {
			return "cid", "csec", nil
		},
		Now: getNow,
	})

	// First mint hits upstream.
	tok1, err := minter.MintForASA(context.Background(), "asa-1", AccessLevelRead)
	require.NoError(t, err)
	assert.Equal(t, int32(1), mintCalls.Load())

	// Second mint within validity window serves from cache.
	tok2, err := minter.MintForASA(context.Background(), "asa-1", AccessLevelRead)
	require.NoError(t, err)
	assert.Equal(t, tok1.AccessToken, tok2.AccessToken)
	assert.Equal(t, int32(1), mintCalls.Load())

	// Different access level uses a separate cache slot.
	_, err = minter.MintForASA(context.Background(), "asa-1", AccessLevelReadWrite)
	require.NoError(t, err)
	assert.Equal(t, int32(2), mintCalls.Load())

	// Advance to within 5 minutes of expiry -> refreshes.
	advance(56 * time.Minute)
	tok3, err := minter.MintForASA(context.Background(), "asa-1", AccessLevelRead)
	require.NoError(t, err)
	assert.NotEqual(t, tok1.AccessToken, tok3.AccessToken)
	assert.Equal(t, int32(3), mintCalls.Load())

	// Invalidate evicts cached tokens.
	minter.Invalidate("asa-1")
	_, err = minter.MintForASA(context.Background(), "asa-1", AccessLevelRead)
	require.NoError(t, err)
	assert.Equal(t, int32(4), mintCalls.Load())
}

func TestMinter_AuthFailureDebounceAndInvalidScopeIsolation(t *testing.T) {
	curNow := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	getNow := func() time.Time { return curNow }

	var responseStatus atomic.Int32
	var responseBody atomic.Value
	responseStatus.Store(http.StatusUnauthorized)
	responseBody.Store(`{"error":"invalid_client"}`)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(int(responseStatus.Load()))
		_, _ = w.Write([]byte(responseBody.Load().(string)))
	}))
	defer ts.Close()

	rec := &fakeStatusRecorder{}
	client := NewClient(ClientConfig{
		Endpoints:                  Endpoints{AuthURL: ts.URL},
		HTTPClient:                 ts.Client(),
		Now:                        getNow,
		AllowNonAtlassianEndpoints: true,
	})
	minter := NewMinter(MinterConfig{
		Client: client,
		Credentials: func(_ context.Context, _ string) (string, string, error) {
			return "cid", "bad-secret", nil
		},
		StatusRecorder: rec,
		Now:            getNow,
	})

	// First auth failure writes auth_failed status.
	_, err := minter.MintForASA(context.Background(), "asa-1", AccessLevelRead)
	require.Error(t, err)
	assert.True(t, IsAuthFailure(err))
	assert.Equal(t, 1, rec.callCount())
	assert.Equal(t, store.JiraASAStateAuthFailed, rec.calls[0].Status.State)
	assert.Equal(t, ErrCodeASAAuthFailed, rec.calls[0].Status.LastErrorCode)

	// Second auth failure 30 seconds later is debounced (no second store write).
	curNow = curNow.Add(30 * time.Second)
	_, err = minter.MintForASA(context.Background(), "asa-1", AccessLevelRead)
	require.Error(t, err)
	assert.Equal(t, 1, rec.callCount(), "auth_failed write must be debounced within 1 minute")

	// After 1 minute, auth failure writes again.
	curNow = curNow.Add(31 * time.Second)
	_, err = minter.MintForASA(context.Background(), "asa-1", AccessLevelRead)
	require.Error(t, err)
	assert.Equal(t, 2, rec.callCount())

	// invalid_scope records last_error_code=invalid_scope without failing the
	// whole ASA (§3.6.1, §3.6.2). Reset current state to ok first to prove it
	// is preserved.
	rec.mu.Lock()
	rec.current = &store.JiraServiceAccount{
		ID:     "asa-1",
		Status: store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
	}
	rec.mu.Unlock()
	curNow = curNow.Add(2 * time.Minute)
	responseBody.Store(`{"error":"invalid_scope"}`)
	_, err = minter.MintForASA(context.Background(), "asa-1", AccessLevelRead)
	require.Error(t, err)
	assert.True(t, IsInvalidScope(err))
	require.Equal(t, 3, rec.callCount(), "invalid_scope must record last_error_code")
	assert.Equal(t, store.JiraASAStateOK, rec.calls[2].Status.State, "invalid_scope must preserve existing ASA state")
	assert.Equal(t, ErrCodeInvalidScope, rec.calls[2].Status.LastErrorCode)
}

func TestMinter_InvalidateMidFlightDoesNotRepopulateCache(t *testing.T) {
	fixedNow := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)

	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var calls atomic.Int32

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			close(firstEntered)
			<-releaseFirst
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "tok-" + string(rune('0'+n)),
			"expires_in":   3600,
			"scope":        ReadScopes,
		})
	}))
	defer ts.Close()

	client := NewClient(ClientConfig{
		Endpoints:                  Endpoints{AuthURL: ts.URL},
		HTTPClient:                 ts.Client(),
		Now:                        func() time.Time { return fixedNow },
		AllowNonAtlassianEndpoints: true,
	})
	minter := NewMinter(MinterConfig{
		Client: client,
		Credentials: func(_ context.Context, _ string) (string, string, error) {
			return "cid", "csec", nil
		},
		Now: func() time.Time { return fixedNow },
	})

	type mintResult struct {
		tok MintedToken
		err error
	}
	firstDone := make(chan mintResult, 1)
	go func() {
		tok, err := minter.MintForASA(context.Background(), "asa-1", AccessLevelRead)
		firstDone <- mintResult{tok: tok, err: err}
	}()

	<-firstEntered
	// Invalidate while the first mint is in flight.
	minter.Invalidate("asa-1")
	close(releaseFirst)

	res1 := <-firstDone
	require.NoError(t, res1.err)
	assert.Equal(t, "tok-1", res1.tok.AccessToken)

	// Next MintForASA must re-mint rather than returning the stale pre-invalidation token.
	tok2, err := minter.MintForASA(context.Background(), "asa-1", AccessLevelRead)
	require.NoError(t, err)
	assert.Equal(t, "tok-2", tok2.AccessToken)
	assert.Equal(t, int32(2), calls.Load())
}

func TestMinter_FirstCallerCancelDoesNotFailWaiter(t *testing.T) {
	fixedNow := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)

	reqEntered := make(chan struct{})
	releaseReq := make(chan struct{})
	var calls atomic.Int32

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			close(reqEntered)
			<-releaseReq
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "shared-tok",
			"expires_in":   3600,
			"scope":        ReadScopes,
		})
	}))
	defer ts.Close()

	client := NewClient(ClientConfig{
		Endpoints:                  Endpoints{AuthURL: ts.URL},
		HTTPClient:                 ts.Client(),
		Now:                        func() time.Time { return fixedNow },
		AllowNonAtlassianEndpoints: true,
	})
	minter := NewMinter(MinterConfig{
		Client: client,
		Credentials: func(_ context.Context, _ string) (string, string, error) {
			return "cid", "csec", nil
		},
		Now: func() time.Time { return fixedNow },
	})

	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()

	err1Ch := make(chan error, 1)
	go func() {
		_, err := minter.MintForASA(ctx1, "asa-1", AccessLevelRead)
		err1Ch <- err
	}()

	<-reqEntered

	type mintResult struct {
		tok MintedToken
		err error
	}
	res2Ch := make(chan mintResult, 1)
	go func() {
		tok, err := minter.MintForASA(context.Background(), "asa-1", AccessLevelRead)
		res2Ch <- mintResult{tok: tok, err: err}
	}()

	// Give the second caller a moment to join the in-flight singleflight group,
	// then cancel the first caller before releasing the upstream response.
	time.Sleep(25 * time.Millisecond)
	cancel1()

	err1 := <-err1Ch
	assert.ErrorIs(t, err1, context.Canceled)

	close(releaseReq)
	res2 := <-res2Ch
	require.NoError(t, res2.err)
	assert.Equal(t, "shared-tok", res2.tok.AccessToken)
	assert.Equal(t, int32(1), calls.Load(), "both callers should share the single in-flight mint")
}

func TestMinter_RecordAuthFailurePreservesMCPStatusFields(t *testing.T) {
	fixedNow := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	mcpOK := true
	mcpReadOK := false
	rec := &fakeStatusRecorder{
		current: &store.JiraServiceAccount{
			ID: "asa-mcp",
			Status: store.JiraServiceAccountStatus{
				State:        store.JiraASAStateOK,
				MCPOK:        &mcpOK,
				MCPReadOK:    &mcpReadOK,
				MCPErrorCode: ErrCodeMCPAuthFailed,
			},
		},
	}

	minter := NewMinter(MinterConfig{
		StatusRecorder: rec,
		Now:            func() time.Time { return fixedNow },
	})

	recorded, err := minter.RecordAuthFailure(context.Background(), "asa-mcp", ErrCodeASAAuthFailed)
	require.NoError(t, err)
	assert.True(t, recorded)
	require.Equal(t, 1, rec.callCount())

	got := rec.calls[0].Status
	assert.Equal(t, store.JiraASAStateAuthFailed, got.State)
	assert.Equal(t, ErrCodeASAAuthFailed, got.LastErrorCode)
	require.NotNil(t, got.MCPOK)
	assert.True(t, *got.MCPOK, "mcp_ok must be preserved")
	require.NotNil(t, got.MCPReadOK)
	assert.False(t, *got.MCPReadOK, "mcp_read_ok must be preserved")
	assert.Equal(t, ErrCodeMCPAuthFailed, got.MCPErrorCode, "mcp_error_code must be preserved")
}

func TestMinter_InvalidateMidFlightPreventsStaleAuthFailed(t *testing.T) {
	fixedNow := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)

	reqEntered := make(chan struct{})
	releaseReq := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(reqEntered)
		<-releaseReq
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
	}))
	defer ts.Close()

	rec := &fakeStatusRecorder{}
	client := NewClient(ClientConfig{
		Endpoints:                  Endpoints{AuthURL: ts.URL},
		HTTPClient:                 ts.Client(),
		Now:                        func() time.Time { return fixedNow },
		AllowNonAtlassianEndpoints: true,
	})
	minter := NewMinter(MinterConfig{
		Client: client,
		Credentials: func(_ context.Context, _ string) (string, string, error) {
			return "cid", "old-secret", nil
		},
		StatusRecorder: rec,
		Now:            func() time.Time { return fixedNow },
	})

	errCh := make(chan error, 1)
	go func() {
		_, err := minter.MintForASA(context.Background(), "asa-1", AccessLevelRead)
		errCh <- err
	}()

	<-reqEntered
	// Simulate rotation invalidating the ASA before the old mint fails.
	minter.Invalidate("asa-1")
	close(releaseReq)

	err := <-errCh
	require.Error(t, err)
	assert.True(t, IsAuthFailure(err))
	assert.Equal(t, 0, rec.callCount(), "stale pre-invalidation flight must not write auth_failed")
}

func TestMinter_InvalidScopeRecordsErrorWithoutFailingASA(t *testing.T) {
	curNow := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	getNow := func() time.Time { return curNow }

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid_scope"}`))
	}))
	defer ts.Close()

	mcpOK := true
	mcpReadOK := false
	rec := &fakeStatusRecorder{
		current: &store.JiraServiceAccount{
			ID: "asa-scope",
			Status: store.JiraServiceAccountStatus{
				State:        store.JiraASAStateOK,
				MCPOK:        &mcpOK,
				MCPReadOK:    &mcpReadOK,
				MCPErrorCode: ErrCodeMCPAuthFailed,
			},
		},
	}

	client := NewClient(ClientConfig{
		Endpoints:                  Endpoints{AuthURL: ts.URL},
		HTTPClient:                 ts.Client(),
		Now:                        getNow,
		AllowNonAtlassianEndpoints: true,
	})
	minter := NewMinter(MinterConfig{
		Client: client,
		Credentials: func(_ context.Context, _ string) (string, string, error) {
			return "cid", "csec", nil
		},
		StatusRecorder: rec,
		Now:            getNow,
	})

	_, err := minter.MintForASA(context.Background(), "asa-scope", AccessLevelRead)
	require.Error(t, err)
	assert.True(t, IsInvalidScope(err))
	require.Equal(t, 1, rec.callCount())

	got := rec.calls[0].Status
	assert.Equal(t, store.JiraASAStateOK, got.State, "state must stay ok (not auth_failed)")
	assert.Equal(t, ErrCodeInvalidScope, got.LastErrorCode)
	require.NotNil(t, got.MCPOK)
	assert.True(t, *got.MCPOK, "mcp_ok must be preserved")
	require.NotNil(t, got.MCPReadOK)
	assert.False(t, *got.MCPReadOK, "mcp_read_ok must be preserved")
	assert.Equal(t, ErrCodeMCPAuthFailed, got.MCPErrorCode, "mcp_error_code must be preserved")

	// Debounced within 1 minute.
	curNow = curNow.Add(30 * time.Second)
	_, err = minter.MintForASA(context.Background(), "asa-scope", AccessLevelRead)
	require.Error(t, err)
	assert.True(t, IsInvalidScope(err))
	assert.Equal(t, 1, rec.callCount(), "invalid_scope write must be debounced within 1 minute")
}

func TestMinter_InvalidateMidFlightPreventsStaleInvalidScope(t *testing.T) {
	fixedNow := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)

	reqEntered := make(chan struct{})
	releaseReq := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(reqEntered)
		<-releaseReq
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid_scope"}`))
	}))
	defer ts.Close()

	rec := &fakeStatusRecorder{
		current: &store.JiraServiceAccount{
			ID:     "asa-1",
			Status: store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
		},
	}
	client := NewClient(ClientConfig{
		Endpoints:                  Endpoints{AuthURL: ts.URL},
		HTTPClient:                 ts.Client(),
		Now:                        func() time.Time { return fixedNow },
		AllowNonAtlassianEndpoints: true,
	})
	minter := NewMinter(MinterConfig{
		Client: client,
		Credentials: func(_ context.Context, _ string) (string, string, error) {
			return "cid", "old-secret", nil
		},
		StatusRecorder: rec,
		Now:            func() time.Time { return fixedNow },
	})

	errCh := make(chan error, 1)
	go func() {
		_, err := minter.MintForASA(context.Background(), "asa-1", AccessLevelRead)
		errCh <- err
	}()

	<-reqEntered
	minter.Invalidate("asa-1")
	close(releaseReq)

	err := <-errCh
	require.Error(t, err)
	assert.True(t, IsInvalidScope(err))
	assert.Equal(t, 0, rec.callCount(), "stale pre-invalidation flight must not record invalid_scope")
}
