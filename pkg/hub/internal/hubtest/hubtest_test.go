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

package hubtest_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtest"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stubNonUserIdentity is a test-local Identity declared outside pkg/hub.
// The real attestor (AncestryIsHubAttested) would reject it as a foreign type;
// TestFakeAttestor_DefaultAndWithAttested uses it to exercise FakeAttestor's
// ID-based opt-in semantics.
type stubNonUserIdentity struct {
	id string
}

func (s *stubNonUserIdentity) ID() string   { return s.id }
func (s *stubNonUserIdentity) Type() string { return "stub" }

func TestFakeAttestor_DefaultAndWithAttested(t *testing.T) {
	u1 := principal.NewAuthenticatedUser("user-1", "u1@example.com", "U1", "member", "cli")
	u2 := principal.NewAuthenticatedUser("user-2", "u2@example.com", "U2", "member", "cli")

	envDefault := hubtest.New(t, hubtest.WithStore(nil))
	assert.False(t, envDefault.Attestor.AncestryIsHubAttested(nil))
	assert.False(t, envDefault.Attestor.AncestryIsHubAttested((*principal.AuthenticatedUser)(nil)))
	assert.False(t, envDefault.Attestor.AncestryIsHubAttested(u1))
	assert.False(t, envDefault.Attestor.AncestryIsHubAttested(u2))

	envOpted := hubtest.New(t, hubtest.WithStore(nil), hubtest.WithAttested("user-1"), hubtest.WithAttested("agent-1"))
	assert.True(t, envOpted.Attestor.AncestryIsHubAttested(u1))
	assert.False(t, envOpted.Attestor.AncestryIsHubAttested(u2))
	assert.True(t, envOpted.Attestor.AncestryIsHubAttested(&stubNonUserIdentity{id: "agent-1"}))
	assert.False(t, envOpted.Attestor.AncestryIsHubAttested(nil))
	assert.False(t, envOpted.Attestor.AncestryIsHubAttested((*principal.ScopedUserIdentity)(nil)))
}

func TestFakeCallers_RequestAndServe(t *testing.T) {
	env := hubtest.New(t, hubtest.WithStore(nil))
	user := principal.NewAuthenticatedUser("user-1", "u1@example.com", "U1", "member", "cli")
	nonUser := &stubNonUserIdentity{id: "stub-1"}

	t.Run("user identity on request", func(t *testing.T) {
		req := env.Request(http.MethodPost, "/api/v1/test", map[string]string{"k": "v"}, user)
		assert.Equal(t, "application/json", req.Header.Get("Content-Type"))

		var gotBody string
		rec := hubtest.Serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, user, env.Callers.Identity(r.Context()))
			assert.Equal(t, user, env.Callers.User(r.Context()))
			// FakeCallers must use its own private context key, never principal's.
			_, hasPrincipal := principal.IdentityFrom(r.Context())
			assert.False(t, hasPrincipal, "FakeCallers must not populate principal context key")
			b, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			gotBody = string(b)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte("ok"))
		}), req)

		assert.Equal(t, http.StatusCreated, rec.Code)
		assert.Equal(t, "ok", rec.Body.String())
		assert.JSONEq(t, `{"k":"v"}`, gotBody)
	})

	t.Run("non-user identity returns nil User", func(t *testing.T) {
		req := env.Request(http.MethodGet, "/api/v1/test", nil, nonUser)
		assert.Equal(t, nonUser, env.Callers.Identity(req.Context()))
		gotUser := env.Callers.User(req.Context())
		assert.True(t, gotUser == nil, "User must return untyped nil for non-UserIdentity")
	})

	t.Run("nil and typed-nil identities return untyped nil", func(t *testing.T) {
		for _, id := range []principal.Identity{
			nil,
			(*principal.AuthenticatedUser)(nil),
			(*principal.ScopedUserIdentity)(nil),
		} {
			req := env.Request(http.MethodGet, "/api/v1/test", nil, id)
			gotID := env.Callers.Identity(req.Context())
			gotUser := env.Callers.User(req.Context())
			assert.True(t, gotID == nil, "Identity must return untyped nil")
			assert.True(t, gotUser == nil, "User must return untyped nil")
		}
		assert.True(t, env.Callers.Identity(context.Background()) == nil)
		assert.True(t, env.Callers.User(context.Background()) == nil)
	})

	t.Run("body variants", func(t *testing.T) {
		reqBytes := env.Request(http.MethodPost, "/bytes", []byte("abc"), nil)
		b, err := io.ReadAll(reqBytes.Body)
		require.NoError(t, err)
		assert.Equal(t, "abc", string(b))

		reqStr := env.Request(http.MethodPost, "/str", "def", nil)
		b, err = io.ReadAll(reqStr.Body)
		require.NoError(t, err)
		assert.Equal(t, "def", string(b))

		reqReader := env.Request(http.MethodPost, "/reader", strings.NewReader("ghi"), nil)
		b, err = io.ReadAll(reqReader.Body)
		require.NoError(t, err)
		assert.Equal(t, "ghi", string(b))
	})
}

func TestWithStoreFault_WrapsStoreAndComposes(t *testing.T) {
	wantErr := errors.New("injected ping fault")
	env := hubtest.New(t,
		hubtest.WithStoreFault(func(h *hubstorefakes.HookStore) {
			h.OnPing = func(context.Context) error { return wantErr }
		}),
		hubtest.WithStore(nil),
	)
	require.NotNil(t, env.Store)
	_, isHook := env.Store.(*hubstorefakes.HookStore)
	assert.True(t, isHook, "Env.Store should be wrapped in *hubstorefakes.HookStore")
	assert.ErrorIs(t, env.Store.Ping(context.Background()), wantErr)
}
