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

package hub

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/require"
)

// Store fault injection without reassigning Server.store mid-test.
//
// The race this prevents: many tests inject a store failure by writing
// srv.store = &someFailingStore{Store: s} after their setup. But setup that
// goes through the Server (seedProjectCreatorMembership ->
// createProjectOwnerRoleBinding, HTTP agent creates, group/schedule/settings
// mutations, ...) calls emitMutationAudit, which starts a fire-and-forget
// goroutine that reads s.store. The later plain field write races that read
// (ptone/scion#2099, ptone/scion#2577, follow-up ptone/scion#3184).
//
// The fix is to install the failing wrapper once, right after the Server is
// constructed and before any audited setup, and to keep it transparent
// until the test needs the fault:
//
//	srv, s := testServer(t)
//	failing, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *myFailingStore {
//		return &myFailingStore{Store: inner, fault: f}
//	})
//	// ... audited setup, through srv or the raw store s ...
//	fault.Arm() // where the test used to assign srv.store
//
// and in the wrapper, delegate while the switch is not active:
//
//	func (w *myFailingStore) GetThing(ctx context.Context, id string) (*store.Thing, error) {
//		if !w.fault.Active() {
//			return w.Store.GetThing(ctx, id)
//		}
//		return nil, errInjected
//	}
//
// testServerWithStoreFault bundles testServer and installStoreFault. Fixtures
// that build their own server can call installStoreFault themselves, as long
// as they do it before their first audited step. The wrapper is installed
// on srv.store only; it is deliberately not passed to New(), because New()
// relies on optional interfaces of the raw store (e.g. DB() for the
// membership index) and the services it builds keep the raw store, which
// matches what the old post-setup reassignment did.
//
// Caveat: "transparent until armed" covers store.Store methods only. A
// wrapper that embeds store.Store hides the raw store's OPTIONAL interfaces
// (DB() *sql.DB, Dialect() string, ...) from the moment it is installed,
// armed or not, so Server code that type-asserts srv.store takes its
// fallback path for the rest of the test, setup included. If the code under
// test type-asserts srv.store, forward those methods in the wrapper. Server
// call sites that type-assert srv.store:
//   - handleHealthSummary (handlers_health_summary.go): DB(), pool stats
//   - storeDB (utc_timestamp_normalize.go): DB() + Dialect(); used by the
//     UTC timestamp normalization in the same file and by
//     admin_maintenance.go
//   - StartBackgroundServices (server.go): DB(), only if the test starts
//     background services after installing the wrapper
//
// (runMembershipMigration also asserts DB(), but it runs inside New(),
// before the wrapper exists.)

// installStoreFault wraps srv's current store with wrap, installs the
// wrapper as srv.store, and returns it together with its (disarmed) switch.
// Beyond fault injection, it can also pin store.DBNow via
// hubstorefakes.HookStore.OnDBNow so handler tests that read the database
// clock stay deterministic across UTC midnight boundaries.
// Call it right after constructing srv and before any setup that can reach
// emitMutationAudit or otherwise start goroutines reading srv.store; never
// call it on a server whose setup has already run. New() itself starts the
// startup sweep of user-scope data, which reads srv.store in the
// background; testServer, testServerWithStore and bypassAgentsServer wait
// for it to end before they return. For a server built by calling New()
// directly, call waitUserScopedDataSweep first.
func installStoreFault[W any](t testing.TB, srv *Server, wrap func(inner store.Store, fault *storeFaultSwitch) W) (W, *storeFaultSwitch) {
	t.Helper()
	fault := &storeFaultSwitch{}
	wrapped := wrap(srv.store, fault)
	var st store.Store
	switch s := any(wrapped).(type) {
	case store.Store:
		st = s
	case interface{ asStore() store.Store }:
		st = s.asStore()
	default:
		t.Fatalf("installStoreFault: wrapper %T must implement store.Store or asStore() store.Store", wrapped)
	}
	srv.store = st
	return wrapped, fault
}

// testServerWithStoreFault is testServer followed immediately by
// installStoreFault. It returns the unwrapped store, so setup that writes
// through it bypasses the wrapper, plus the wrapper and its switch.
func testServerWithStoreFault[W any](t *testing.T, wrap func(inner store.Store, fault *storeFaultSwitch) W) (*Server, store.Store, W, *storeFaultSwitch) {
	t.Helper()
	srv, s := testServer(t)
	wrapped, fault := installStoreFault(t, srv, wrap)
	return srv, s, wrapped, fault
}

// errProbeFault is returned by newProbeFaultStore while its switch is active.
var errProbeFault = errors.New("injected probe fault")

// newProbeFaultStore returns a minimal switch-gated HookStore used to pin the
// store-fault helper semantics below.
func newProbeFaultStore(inner store.Store, fault *storeFaultSwitch) *hubstorefakes.HookStore {
	return &hubstorefakes.HookStore{
		Store: inner,
		Fault: fault,
		OnGetUser: func(_ context.Context, _ string) (*store.User, error) {
			return nil, errProbeFault
		},
	}
}

// newFaultProbeInnerStore answers GetUser without a database; any other method
// would panic on the nil embedded store, which these tests never call.
func newFaultProbeInnerStore() *hubstorefakes.HookStore {
	return &hubstorefakes.HookStore{
		OnGetUser: func(_ context.Context, id string) (*store.User, error) {
			return &store.User{ID: id}, nil
		},
	}
}

// TestStoreFaultSwitch pins the switch semantics that wrappers rely on,
// through the wrappers themselves. In particular a nil switch must stay
// always-active: wrappers built without a switch depend on it to keep
// failing unconditionally, e.g. the
// srv.authConfig.CredentialStore = newErroringCredentialStore(...)
// assignments in agent_credential_status_test.go
// (TestAgentAuthStoreErrorReturns503, TestAgentAuthNilCredentialNilErrorReturns503).
func TestStoreFaultSwitch(t *testing.T) {
	ctx := context.Background()
	getUser := func(w *hubstorefakes.HookStore) error {
		t.Helper()
		u, err := w.GetUser(ctx, "probe-user")
		if err == nil && (u == nil || u.ID != "probe-user") {
			t.Fatalf("delegated GetUser returned %+v", u)
		}
		return err
	}

	switchless := newProbeFaultStore(newFaultProbeInnerStore(), nil)
	if err := getUser(switchless); !errors.Is(err, errProbeFault) {
		t.Fatalf("wrapper with nil switch: err = %v, want errProbeFault (nil switch must be always active)", err)
	}

	fault := &storeFaultSwitch{}
	a := newProbeFaultStore(newFaultProbeInnerStore(), fault)
	b := newProbeFaultStore(newFaultProbeInnerStore(), fault)
	for name, w := range map[string]*hubstorefakes.HookStore{"a": a, "b": b} {
		if err := getUser(w); err != nil {
			t.Fatalf("wrapper %s before Arm: err = %v, want delegation to the inner store", name, err)
		}
	}
	fault.Arm()
	fault.Arm() // idempotent
	for name, w := range map[string]*hubstorefakes.HookStore{"a": a, "b": b} {
		if err := getUser(w); !errors.Is(err, errProbeFault) {
			t.Fatalf("wrapper %s after Arm: err = %v, want errProbeFault (Arm must activate every wrapper sharing the switch)", name, err)
		}
	}

	other := newProbeFaultStore(newFaultProbeInnerStore(), &storeFaultSwitch{})
	if err := getUser(other); err != nil {
		t.Fatalf("wrapper with a separate switch: err = %v, want delegation (switches must not be shared implicitly)", err)
	}
}

// TestInstallStoreFault pins installStoreFault / testServerWithStoreFault:
// the returned wrapper is the one installed as srv.store, it delegates until
// armed and fails afterwards, and the returned raw store bypasses it.
func TestInstallStoreFault(t *testing.T) {
	srv, s, wrapped, fault := testServerWithStoreFault(t, newProbeFaultStore)
	if got, ok := srv.store.(*hubstorefakes.HookStore); !ok || got != wrapped {
		t.Fatalf("srv.store = %T (%p), want the returned wrapper %p", srv.store, srv.store, wrapped)
	}
	if wrapped.Store != s || wrapped.Fault != fault {
		t.Fatal("wrapper must wrap the raw store returned to the caller and share the returned switch")
	}

	ctx := context.Background()
	user := &store.User{
		ID:          tid("user-store-fault-probe"),
		Email:       "store-fault-probe@example.com",
		DisplayName: "Probe",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now(),
	}
	if err := s.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.store.GetUser(ctx, user.ID); err != nil {
		t.Fatalf("disarmed wrapper must delegate: %v", err)
	}
	fault.Arm()
	if _, err := srv.store.GetUser(ctx, user.ID); !errors.Is(err, errProbeFault) {
		t.Fatalf("armed wrapper: err = %v, want errProbeFault", err)
	}
	if _, err := s.GetUser(ctx, user.ID); err != nil {
		t.Fatalf("raw store must bypass the wrapper: %v", err)
	}

	// installStoreFault on its own wraps whatever srv.store currently is.
	srv2, _ := testServer(t)
	before := srv2.store
	w2, f2 := installStoreFault(t, srv2, newProbeFaultStore)
	if srv2.store != store.Store(w2) || w2.Store != before || f2 == nil || f2.Active() {
		t.Fatal("installStoreFault must install a wrapper around the previous srv.store with a fresh, disarmed switch")
	}
}

// assertStoreErrorResponse asserts that rr carries an API error JSON body with
// the expected status, code, and message and an empty requestId (catching
// handlers that pass a resource name to writeErrorFromErr instead of calling
// writeStoreErr; ptone/scion#11249, ptone/scion#11267).
func assertStoreErrorResponse(t *testing.T, rr *httptest.ResponseRecorder, wantStatus int, wantCode, wantMessage string) {
	t.Helper()
	require.Equal(t, wantStatus, rr.Code, "body: %s", rr.Body.String())
	var resp ErrorResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp), "body: %s", rr.Body.String())
	require.Equal(t, wantCode, resp.Error.Code)
	require.Equal(t, wantMessage, resp.Error.Message)
	require.Empty(t, resp.Error.RequestID, "requestId must be empty, not a resource name; body: %s", rr.Body.String())
}
