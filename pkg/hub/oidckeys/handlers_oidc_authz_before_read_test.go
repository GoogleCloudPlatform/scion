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

package oidckeys

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type oidcCountingReader struct {
	r         *bytes.Reader
	bytesRead atomic.Int64
}

func newOIDCCountingReader(b []byte) *oidcCountingReader {
	return &oidcCountingReader{r: bytes.NewReader(b)}
}

func (c *oidcCountingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.bytesRead.Add(int64(n))
	return n, err
}

func (c *oidcCountingReader) Close() error { return nil }

type oidcFakeAgentReader struct {
	agents map[string]*store.Agent
}

func (f *oidcFakeAgentReader) GetAgent(_ context.Context, id string) (*store.Agent, error) {
	if a, ok := f.agents[id]; ok {
		return a, nil
	}
	return nil, store.ErrNotFound
}

type oidcFakeRateLimiter struct {
	allow bool
}

func (f *oidcFakeRateLimiter) Allow(string) bool { return f.allow }

type oidcFakeDeps struct {
	km              *OIDCKeyManager
	jwksBaseURL     string
	caller          OIDCCallerAgent
	hasCaller       bool
	rateLimiter     OIDCRateLimiter
	agents          OIDCAgentReader
	standingForbid  bool
	standingChecked bool
}

func (d *oidcFakeDeps) KeyManager() *OIDCKeyManager       { return d.km }
func (d *oidcFakeDeps) IssuerURL() string                 { return "https://hub.example.test" }
func (d *oidcFakeDeps) JWKSBaseURL() string               { return d.jwksBaseURL }
func (d *oidcFakeDeps) TokenLifetime() time.Duration      { return 5 * time.Minute }
func (d *oidcFakeDeps) TokenRateLimiter() OIDCRateLimiter { return d.rateLimiter }
func (d *oidcFakeDeps) Agents() OIDCAgentReader           { return d.agents }
func (d *oidcFakeDeps) CallerAgent(context.Context) (OIDCCallerAgent, bool) {
	return d.caller, d.hasCaller
}
func (d *oidcFakeDeps) AgentStandingForbidden(_ context.Context, w http.ResponseWriter, _ string) bool {
	d.standingChecked = true
	if d.standingForbid {
		apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden, "agent not in standing", nil)
		return true
	}
	return false
}

func TestHandleAgentIdentityToken_AuthzBeforeRead(t *testing.T) {
	km, err := NewOIDCKeyManager(context.Background(), OIDCKeyManagerConfig{
		Backend:     newOIDCMockSecretBackend(),
		HubID:       "test-hub",
		IssuerURL:   "https://hub.example.test",
		ValueCipher: secret.NewLegacyValueCipher(""),
	})
	require.NoError(t, err)

	const agentID = "agent-oidc-abr-1"
	validAgent := &store.Agent{
		ID:        agentID,
		Slug:      "oidc-abr-agent",
		Name:      "oidc-abr-agent",
		ProjectID: "proj-1",
	}

	malformedBody := []byte("{not-json")

	t.Run("unauthenticated gets 401 and reads 0 bytes", func(t *testing.T) {
		deps := &oidcFakeDeps{
			km:        km,
			hasCaller: false,
			agents:    &oidcFakeAgentReader{agents: map[string]*store.Agent{agentID: validAgent}},
		}
		body := newOIDCCountingReader(malformedBody)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agent/identity-token", body)
		rec := httptest.NewRecorder()
		NewOIDCHandlers(deps).HandleAgentIdentityToken(rec, req)
		assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
		assert.Zero(t, body.bytesRead.Load(), "body must not be read for unauthenticated caller")
	})

	t.Run("missing identity-token scope gets 403 and reads 0 bytes", func(t *testing.T) {
		deps := &oidcFakeDeps{
			km:        km,
			hasCaller: true,
			caller: OIDCCallerAgent{
				Subject:                 agentID,
				ProjectID:               "proj-1",
				CanRequestIdentityToken: false,
			},
			agents: &oidcFakeAgentReader{agents: map[string]*store.Agent{agentID: validAgent}},
		}
		body := newOIDCCountingReader(malformedBody)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agent/identity-token", body)
		rec := httptest.NewRecorder()
		NewOIDCHandlers(deps).HandleAgentIdentityToken(rec, req)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Zero(t, body.bytesRead.Load(), "body must not be read when scope is missing")
	})

	t.Run("unknown agent gets 404 and reads 0 bytes", func(t *testing.T) {
		deps := &oidcFakeDeps{
			km:        km,
			hasCaller: true,
			caller: OIDCCallerAgent{
				Subject:                 "missing-agent",
				ProjectID:               "proj-1",
				CanRequestIdentityToken: true,
			},
			agents: &oidcFakeAgentReader{agents: map[string]*store.Agent{agentID: validAgent}},
		}
		body := newOIDCCountingReader(malformedBody)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agent/identity-token", body)
		rec := httptest.NewRecorder()
		NewOIDCHandlers(deps).HandleAgentIdentityToken(rec, req)
		assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
		assert.Zero(t, body.bytesRead.Load(), "body must not be read when agent does not exist")
	})

	t.Run("agent not in standing gets 403 and reads 0 bytes", func(t *testing.T) {
		deps := &oidcFakeDeps{
			km:        km,
			hasCaller: true,
			caller: OIDCCallerAgent{
				Subject:                 agentID,
				ProjectID:               "proj-1",
				CanRequestIdentityToken: true,
			},
			agents:         &oidcFakeAgentReader{agents: map[string]*store.Agent{agentID: validAgent}},
			standingForbid: true,
		}
		body := newOIDCCountingReader(malformedBody)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agent/identity-token", body)
		rec := httptest.NewRecorder()
		NewOIDCHandlers(deps).HandleAgentIdentityToken(rec, req)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.True(t, deps.standingChecked)
		assert.Zero(t, body.bytesRead.Load(), "body must not be read when agent standing is forbidden")
	})

	t.Run("rate limit runs before standing and reads 0 bytes", func(t *testing.T) {
		deps := &oidcFakeDeps{
			km:          km,
			hasCaller:   true,
			rateLimiter: &oidcFakeRateLimiter{allow: false},
			caller: OIDCCallerAgent{
				Subject:                 agentID,
				ProjectID:               "proj-1",
				CanRequestIdentityToken: true,
			},
			agents:         &oidcFakeAgentReader{agents: map[string]*store.Agent{agentID: validAgent}},
			standingForbid: true,
		}
		body := newOIDCCountingReader(malformedBody)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agent/identity-token", body)
		rec := httptest.NewRecorder()
		NewOIDCHandlers(deps).HandleAgentIdentityToken(rec, req)
		assert.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
		assert.False(t, deps.standingChecked, "rate limit must run before standing")
		assert.Zero(t, body.bytesRead.Load())
	})

	t.Run("authorized agent with malformed body gets 400", func(t *testing.T) {
		deps := &oidcFakeDeps{
			km:        km,
			hasCaller: true,
			caller: OIDCCallerAgent{
				Subject:                 agentID,
				ProjectID:               "proj-1",
				CanRequestIdentityToken: true,
			},
			agents: &oidcFakeAgentReader{agents: map[string]*store.Agent{agentID: validAgent}},
		}
		body := newOIDCCountingReader(malformedBody)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agent/identity-token", body)
		rec := httptest.NewRecorder()
		NewOIDCHandlers(deps).HandleAgentIdentityToken(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Positive(t, body.bytesRead.Load())
	})

	t.Run("authorized agent with valid body gets 200", func(t *testing.T) {
		deps := &oidcFakeDeps{
			km:        km,
			hasCaller: true,
			caller: OIDCCallerAgent{
				Subject:                 agentID,
				ProjectID:               "proj-1",
				CanRequestIdentityToken: true,
			},
			agents: &oidcFakeAgentReader{agents: map[string]*store.Agent{agentID: validAgent}},
		}
		body := newOIDCCountingReader([]byte(`{"audience":"https://api.example.com"}`))
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agent/identity-token", body)
		rec := httptest.NewRecorder()
		NewOIDCHandlers(deps).HandleAgentIdentityToken(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Positive(t, body.bytesRead.Load())
	})
}
