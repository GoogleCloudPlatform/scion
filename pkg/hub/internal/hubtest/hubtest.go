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

// Package hubtest provides a minimal test harness for pkg/hub area packages.
// It is declared testsupport in hack/areadag/dag.txt and may be imported only
// by _test.go files.
//
// Under -tags no_sqlite, New(t) without WithStore skips the calling test;
// pass WithStore (for example WithStore(nil)) when a test does not need the
// default migrated SQLite store.
package hubtest

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Env holds the test doubles and backing store for an area-package test.
type Env struct {
	Store    store.Store   // real migrated SQLite (hubtestutil.OpenMigratedTestStore) unless WithStore/WithStoreFault
	Callers  *FakeCallers  // reads a hubtest-private context key; never calls principal setters
	Attestor *FakeAttestor // attests nothing unless WithAttested

	t          testing.TB
	storeSet   bool
	hook       *hubstorefakes.HookStore // named field, never embedded
	faultHooks []func(*hubstorefakes.HookStore)
}

// Option configures an Env constructed by New.
type Option func(*Env)

// New constructs an Env with a real migrated SQLite store (unless WithStore is
// passed), a FakeCallers using a hubtest-private context key, and a
// FakeAttestor that attests nothing by default.
func New(t testing.TB, opts ...Option) *Env {
	t.Helper()
	e := &Env{
		t:        t,
		Callers:  &FakeCallers{},
		Attestor: &FakeAttestor{},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}
	if !e.storeSet {
		e.Store = openDefaultStore(t)
	}
	if len(e.faultHooks) > 0 {
		e.hook = &hubstorefakes.HookStore{Store: e.Store}
		for _, fn := range e.faultHooks {
			if fn != nil {
				fn(e.hook)
			}
		}
		e.Store = e.hook
	}
	return e
}

// WithStore replaces Env.Store with s instead of opening the default migrated
// SQLite test store.
func WithStore(s store.Store) Option {
	return func(e *Env) {
		e.Store = s
		e.storeSet = true
	}
}

// WithStoreFault wraps Env.Store in a hubstorefakes.HookStore (held as a named
// field on Env, never embedded) and runs configure against it.
func WithStoreFault(configure func(h *hubstorefakes.HookStore)) Option {
	return func(e *Env) {
		e.faultHooks = append(e.faultHooks, configure)
	}
}

// WithAttested marks the given identity IDs as hub-attested in Env.Attestor.
// FakeAttestor attests purely by Identity.ID() and does not model the real
// attestor's (AncestryIsHubAttested) federated or foreign-type rejection.
func WithAttested(identityIDs ...string) Option {
	return func(e *Env) {
		if e.Attestor.attested == nil {
			e.Attestor.attested = make(map[string]bool, len(identityIDs))
		}
		for _, id := range identityIDs {
			e.Attestor.attested[id] = true
		}
	}
}

// Request constructs an *http.Request for method and target with an optional
// body (nil, io.Reader, []byte, string, or JSON-encoded value) and attaches as
// to the request context under hubtest's private caller key.
func (e *Env) Request(method, target string, body any, as principal.Identity) *http.Request {
	if e.t != nil {
		e.t.Helper()
	}
	var (
		reader      io.Reader
		contentType string
	)
	switch v := body.(type) {
	case nil:
		reader = nil
	case io.Reader:
		reader = v
	case []byte:
		reader = bytes.NewReader(v)
	case string:
		reader = strings.NewReader(v)
	default:
		data, err := json.Marshal(v)
		if err != nil {
			if e.t != nil {
				e.t.Fatalf("hubtest.Env.Request: marshal body: %v", err)
			}
			panic("hubtest.Env.Request: marshal body: " + err.Error())
		}
		reader = bytes.NewReader(data)
		contentType = "application/json"
	}

	req := httptest.NewRequest(method, target, reader)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if !principal.IsNilIdentity(as) {
		req = req.WithContext(e.Callers.WithContext(req.Context(), as))
	}
	return req
}

// Serve dispatches r to h and returns the recorded response.
func Serve(t testing.TB, h http.Handler, r *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

// callerKey is hubtest's private context key for FakeCallers. Keeping it
// separate from internal/principal's context setters ensures hubtest never
// touches principalContextSetterFiles.
type callerKey struct{}

// FakeCallers implements hubdeps.Callers using a hubtest-private context key.
type FakeCallers struct{}

// WithContext returns a derived context carrying as under hubtest's private
// caller key. Nil and typed-nil identities are ignored so Identity/User return
// an untyped nil interface.
func (*FakeCallers) WithContext(ctx context.Context, as principal.Identity) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if principal.IsNilIdentity(as) {
		return ctx
	}
	return context.WithValue(ctx, callerKey{}, as)
}

// Identity returns the identity attached under hubtest's private caller key,
// or an untyped nil interface if absent or typed-nil.
func (*FakeCallers) Identity(ctx context.Context) principal.Identity {
	if ctx == nil {
		return nil
	}
	id, ok := ctx.Value(callerKey{}).(principal.Identity)
	if !ok || principal.IsNilIdentity(id) {
		return nil
	}
	return id
}

// User returns the UserIdentity attached under hubtest's private caller key,
// or an untyped nil interface if absent, typed-nil, or not a UserIdentity.
func (f *FakeCallers) User(ctx context.Context) principal.UserIdentity {
	id := f.Identity(ctx)
	if id == nil {
		return nil
	}
	u, ok := id.(principal.UserIdentity)
	if !ok {
		return nil
	}
	return u
}

// Broker returns the BrokerIdentity attached under hubtest's private caller
// key, or an untyped nil interface if absent, typed-nil, or not a BrokerIdentity.
func (f *FakeCallers) Broker(ctx context.Context) principal.BrokerIdentity {
	id := f.Identity(ctx)
	if id == nil {
		return nil
	}
	b, ok := id.(principal.BrokerIdentity)
	if !ok {
		return nil
	}
	return b
}

// ViewAsMember reports no view-as-member clamping by default.
func (*FakeCallers) ViewAsMember(context.Context) (string, bool) { return "", false }

// Route returns an empty route name by default.
func (*FakeCallers) Route(context.Context) string { return "" }

// FakeAttestor implements hubdeps.Attestor. By default it attests nothing
// (fail closed); pass WithAttested to New to opt specific identity IDs in.
// Because it matches by Identity.ID() only, it does not model the real
// attestor's (AncestryIsHubAttested) federated or foreign-type rejection.
type FakeAttestor struct {
	attested map[string]bool
}

// AncestryIsHubAttested reports whether id's ID was opted in via WithAttested.
func (f *FakeAttestor) AncestryIsHubAttested(id principal.Identity) bool {
	if f == nil || principal.IsNilIdentity(id) || len(f.attested) == 0 {
		return false
	}
	return f.attested[id.ID()]
}

var (
	_ hubdeps.Callers  = (*FakeCallers)(nil)
	_ hubdeps.Attestor = (*FakeAttestor)(nil)
)
