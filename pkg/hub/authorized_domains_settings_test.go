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

package hub

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/knadh/koanf/v2"
)

// Tests for ptone/scion#6000: a saved server.auth.authorized_domains is
// applied, a SCION_SERVER_* variable pins it on a node, an empty saved list
// falls back to the startup value, the startup drift warning, and the
// save-time check that a list does not refuse the saving account.

// newDomainsDBServer returns a DB-backed test hub whose startup authorized
// domains are startup. bootK and envK default to empty.
func newDomainsDBServer(t *testing.T, startup []string, bootK, envK *koanf.Koanf) (*Server, *fakeHubSettingStore, *OperationalSettings) {
	t.Helper()
	if bootK == nil {
		bootK = emptyKoanf()
	}
	if envK == nil {
		envK = emptyKoanf()
	}
	fakeStore := newFakeHubSettingStore()
	ops := NewOperationalSettings(fakeStore, bootK, envK)
	srv := &Server{dbDriver: "postgres", maintenance: NewMaintenanceState(false, "")}
	srv.config.AuthorizedDomains = startup
	srv.recordStartupLayer1Values()
	srv.SetOperationalSettings(ops)
	return srv, fakeStore, ops
}

// pinnedDomainsKoanfs returns a bootstrap and an env koanf in which
// SCION_SERVER_AUTH_AUTHORIZEDDOMAINS sets the list (the env layer is the
// top of the bootstrap merge).
func pinnedDomainsKoanfs(t *testing.T, domains ...string) (bootK, envK *koanf.Koanf) {
	t.Helper()
	v := make([]any, len(domains))
	for i, d := range domains {
		v[i] = d
	}
	return newFileKoanf(t, map[string]any{authorizedDomainsKey: v}), newEnvKoanf(t, map[string]any{authorizedDomainsKey: v})
}

func saveAccess(t *testing.T, ops *OperationalSettings, doc string) {
	t.Helper()
	if _, err := ops.Update(context.Background(), "access", json.RawMessage(doc), "test", -1, "managed"); err != nil {
		t.Fatalf("saving access %s: %v", doc, err)
	}
}

func applyOps(srv *Server, ops *OperationalSettings) map[string]interface{} {
	return ApplySnapshot(srv, ops.Snapshot())
}

func appliedKeys(res map[string]interface{}) []string {
	keys, _ := res["applied"].([]string)
	return keys
}

func TestAuthorizedDomainsForSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name string
		snap Layer1Snapshot
		want []string
	}{
		{"db saved list applies", Layer1Snapshot{FromOperationalSettings: true, AuthorizedDomains: []string{"saved.example"}}, []string{"saved.example"}},
		{"db empty list stays empty", Layer1Snapshot{FromOperationalSettings: true}, nil},
		{"db explicit empty list stays empty", Layer1Snapshot{FromOperationalSettings: true, AuthorizedDomains: []string{}}, []string{}},
		{"db ignores env overrides", Layer1Snapshot{FromOperationalSettings: true, AuthorizedDomains: []string{"saved.example"}, EnvOverrides: []string{authorizedDomainsKey}}, []string{"saved.example"}},
		{"file list applies", Layer1Snapshot{AuthorizedDomains: []string{"file.example"}}, []string{"file.example"}},
		{"file empty list applies as loaded", Layer1Snapshot{}, nil},
		// A blank entry is kept: dropping it would turn a list that
		// matches nothing into an empty one, which allows every domain.
		{"blank entry kept", Layer1Snapshot{FromOperationalSettings: true, AuthorizedDomains: []string{" "}}, []string{" "}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := authorizedDomainsForSnapshot(tc.snap)
			if !slices.Equal(got, tc.want) {
				t.Errorf("authorizedDomainsForSnapshot = %v, want %v", got, tc.want)
			}
		})
	}
}

// A saved list is applied to the running hub and enforced at sign-in; clearing
// the list in the DB row clears the running list (no startup fallback on DB tier).
func TestApplySnapshot_AuthorizedDomainsSavedAppliesLive(t *testing.T) {
	bootK := newFileKoanf(t, map[string]any{authorizedDomainsKey: []any{"startup.example"}})
	srv, _, ops := newDomainsDBServer(t, []string{"startup.example"}, bootK, nil)
	ctx := context.Background()

	applyOps(srv, ops)
	if got := srv.AuthorizedDomains(); !slices.Equal(got, []string{"startup.example"}) {
		t.Fatalf("no row: running = %v, want the seed bootstrap list", got)
	}

	saveAccess(t, ops, `{"authorized_domains":["saved.example"]}`)
	res := applyOps(srv, ops)
	if got := srv.AuthorizedDomains(); !slices.Equal(got, []string{"saved.example"}) {
		t.Fatalf("saved: running = %v, want [saved.example]", got)
	}
	if !slices.Contains(appliedKeys(res), "authorized_domains") {
		t.Errorf("applied = %v, want authorized_domains", appliedKeys(res))
	}
	if d := checkSignInDenial(ctx, "user@startup.example", srv.AuthorizedDomains(), nil, "", nil); d != signInDeniedDomain {
		t.Errorf("sign-in from a domain only the startup list allows: denial %q, want %q", d, signInDeniedDomain)
	}
	if d := checkSignInDenial(ctx, "user@saved.example", srv.AuthorizedDomains(), nil, "", nil); d != "" {
		t.Errorf("sign-in from the saved domain: denial %q, want allowed", d)
	}

	// Applying the same snapshot again reports no change.
	if res := applyOps(srv, ops); slices.Contains(appliedKeys(res), "authorized_domains") {
		t.Errorf("unchanged apply reported authorized_domains: %v", appliedKeys(res))
	}

	// A managed row without authorized_domains clears the list on DB tier
	// (no startup fallback).
	saveAccess(t, ops, `{"admin_emails":["a@saved.example"]}`)
	applyOps(srv, ops)
	if got := srv.AuthorizedDomains(); len(got) != 0 {
		t.Errorf("cleared: running = %v, want empty", got)
	}
}

// Layer-1 SCION_SERVER_* does not pin authorized_domains: the saved DB list
// takes effect and is not reported skipped.
func TestApplySnapshot_AuthorizedDomainsEnvPinWins(t *testing.T) {
	bootK, envK := pinnedDomainsKoanfs(t, "env.example")
	srv, _, ops := newDomainsDBServer(t, []string{"env.example"}, bootK, envK)

	saveAccess(t, ops, `{"authorized_domains":["saved.example"]}`)
	res := applyOps(srv, ops)
	if got := srv.AuthorizedDomains(); !slices.Equal(got, []string{"saved.example"}) {
		t.Fatalf("running = %v, want saved [saved.example]", got)
	}
	if !slices.Contains(appliedKeys(res), "authorized_domains") {
		t.Errorf("applied = %v, want authorized_domains applied", appliedKeys(res))
	}
	skips := srv.layer1ApplySkips()
	if skips.AuthorizedDomainsPinned {
		t.Fatal("layer1ApplySkips: AuthorizedDomainsPinned = true, want false")
	}
}

// Without a pin, the report keeps the key under applied.
func TestSavedKeysReport_AuthorizedDomainsAppliedWithoutPin(t *testing.T) {
	srv, _, _ := newDomainsDBServer(t, nil, nil, nil)
	r := savedKeysReport{Applied: []string{authorizedDomainsKey}}.withSkipped(srv.layer1ApplySkips())
	if !slices.Equal(r.Applied, []string{authorizedDomainsKey}) || len(r.Skipped) != 0 {
		t.Errorf("report = %+v, want authorized_domains applied", r)
	}
}

// A file snapshot (file mode reload) applies the loaded list.
func TestApplySnapshot_AuthorizedDomainsFileSnapshot(t *testing.T) {
	srv := &Server{maintenance: NewMaintenanceState(false, "")}
	srv.config.AuthorizedDomains = []string{"startup.example"}
	srv.recordStartupLayer1Values()

	gc := &config.GlobalConfig{}
	gc.Auth.AuthorizedDomains = []string{"file.example"}
	ApplySnapshot(srv, BuildLayer1SnapshotFromFile(gc))
	if got := srv.AuthorizedDomains(); !slices.Equal(got, []string{"file.example"}) {
		t.Errorf("running = %v, want [file.example]", got)
	}
}

func TestWarnAuthorizedDomainsDrift(t *testing.T) {
	const msg = "authorized_domains: the saved value differs from the deployment value"
	t.Run("saved differs", func(t *testing.T) {
		srv, _, ops := newDomainsDBServer(t, []string{"startup.example"}, nil, nil)
		saveAccess(t, ops, `{"authorized_domains":["saved.example","second.example"]}`)
		logs := captureWarnLogs(t)
		srv.WarnAuthorizedDomainsDrift(ops.Snapshot())
		out := logs.String()
		if !strings.Contains(out, msg) || !strings.Contains(out, "in_effect=saved") ||
			!strings.Contains(out, "saved_count=2") || !strings.Contains(out, "deployment_count=1") {
			t.Errorf("warning = %q", out)
		}
		for _, v := range []string{"saved.example", "second.example", "startup.example"} {
			if strings.Contains(out, v) {
				t.Errorf("warning names the domain %q: %q", v, out)
			}
		}
	})
	t.Run("saved differs with ignored Layer-1 env", func(t *testing.T) {
		bootK, envK := pinnedDomainsKoanfs(t, "env.example")
		srv, _, ops := newDomainsDBServer(t, []string{"env.example"}, bootK, envK)
		saveAccess(t, ops, `{"authorized_domains":["saved.example"]}`)
		logs := captureWarnLogs(t)
		srv.WarnAuthorizedDomainsDrift(ops.Snapshot())
		if out := logs.String(); !strings.Contains(out, msg) || !strings.Contains(out, "in_effect=saved") {
			t.Errorf("warning = %q", out)
		}
	})
	for _, tc := range []struct {
		name, doc string
	}{
		{"same set in another order and case", `{"authorized_domains":["B.example","a.example"]}`},
		{"no saved list", `{"admin_emails":["a@a.example"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, ops := newDomainsDBServer(t, []string{"a.example", "b.example"}, nil, nil)
			saveAccess(t, ops, tc.doc)
			logs := captureWarnLogs(t)
			srv.WarnAuthorizedDomainsDrift(ops.Snapshot())
			if out := logs.String(); out != "" {
				t.Errorf("unexpected warning: %q", out)
			}
		})
	}
	t.Run("file snapshot", func(t *testing.T) {
		srv := &Server{}
		srv.config.AuthorizedDomains = []string{"a.example"}
		srv.recordStartupLayer1Values()
		logs := captureWarnLogs(t)
		srv.WarnAuthorizedDomainsDrift(Layer1Snapshot{AuthorizedDomains: []string{"b.example"}})
		if out := logs.String(); out != "" {
			t.Errorf("unexpected warning: %q", out)
		}
	})
}

func TestAuthorizedDomainsLockout(t *testing.T) {
	for _, tc := range []struct {
		name    string
		email   string
		domains []string
		admins  []string
		want    bool
	}{
		{"outside the list", "admin@example.com", []string{"other.example"}, nil, true},
		{"domain matches", "admin@example.com", []string{"other.example", "example.com"}, nil, false},
		{"domain matches case-insensitively", "Admin@Example.COM", []string{"EXAMPLE.com"}, nil, false},
		{"wildcard matches a subdomain", "admin@corp.example.com", []string{"*.example.com"}, nil, false},
		{"wildcard does not match the apex", "admin@example.com", []string{"*.example.com"}, nil, true},
		{"admin email allows", "admin@example.com", []string{"other.example"}, []string{" ADMIN@example.com "}, false},
		{"another admin does not allow", "admin@example.com", []string{"other.example"}, []string{"root@example.com"}, true},
		{"empty list allows every domain", "admin@example.com", nil, nil, false},
		{"no email is not refused", "", []string{"other.example"}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := authorizedDomainsLockout(tc.email, tc.domains, tc.admins); got != tc.want {
				t.Errorf("authorizedDomainsLockout(%q, %v, %v) = %v, want %v", tc.email, tc.domains, tc.admins, got, tc.want)
			}
		})
	}
}

// Test identity clamp: for an admin-kind test identity admin_emails grants
// no bypass in the lockout rule, so a test admin never counts as a real
// admin. With the test admin tier on and no store, the kind lookup fails
// and the caller is treated as admin-kind (fail closed).
func TestRejectAuthorizedDomainsLockout_TestIdentityClamp(t *testing.T) {
	const email = "admin@example.com"
	ctx := contextWithIdentity(context.Background(), NewAuthenticatedUser("u-ta", email, "Test Admin", "admin", "api"))
	for _, tc := range []struct {
		name    string
		tierOn  bool
		domains []string
		refused bool
	}{
		{"tier off: admin_emails allows", false, []string{"other.example"}, false},
		{"tier on, test identity: admin_emails does not allow", true, []string{"other.example"}, true},
		{"tier on, test identity: a matching domain still allows", true, []string{"example.com"}, false},
		{"tier on, test identity: an empty list still allows", true, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := &Server{}
			if tc.tierOn {
				srv.testAdminGate = testAdminGate{hubAdmin: true}
			}
			rr := httptest.NewRecorder()
			got := srv.rejectAuthorizedDomainsLockout(ctx, rr, email, tc.domains, []string{email})
			if got != tc.refused {
				t.Fatalf("refused = %v, want %v (%d %s)", got, tc.refused, rr.Code, rr.Body.String())
			}
			if tc.refused {
				assertLockoutRefusal(t, rr, tc.domains...)
			}
		})
	}
}

// assertLockoutRefusal checks a 422 in the settings error envelope, naming
// the field and no domain or email.
func assertLockoutRefusal(t *testing.T, rr *httptest.ResponseRecorder, hidden ...string) {
	t.Helper()
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422: %s", rr.Code, rr.Body.String())
	}
	var body struct {
		Error struct {
			Code    string         `json:"code"`
			Message string         `json:"message"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %s: %v", rr.Body.String(), err)
	}
	if body.Error.Code != ErrCodeValidationError || body.Error.Details["field"] != authorizedDomainsKey ||
		body.Error.Message != authorizedDomainsLockoutMessage {
		t.Errorf("refusal = %+v", body.Error)
	}
	for _, h := range append(hidden, "admin@example.com") {
		if strings.Contains(rr.Body.String(), h) {
			t.Errorf("refusal echoes %q: %s", h, rr.Body.String())
		}
	}
}

func accessRowAbsent(t *testing.T, fakeStore *fakeHubSettingStore) bool {
	t.Helper()
	_, err := fakeStore.GetHubSetting(context.Background(), "access")
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("reading access row: %v", err)
	}
	return errors.Is(err, store.ErrNotFound)
}

// The saving admin is admin@example.com (adminRequest).
func TestPutServerConfigDB_AuthorizedDomainsLockout(t *testing.T) {
	t.Run("list without the admin's domain is refused, nothing written", func(t *testing.T) {
		srv, fakeStore, ops := newDomainsDBServer(t, nil, nil, nil)
		rr := putServerConfigDB(t, srv, ops, `{"server":{"auth":{"authorized_domains":["other.example"]}}}`)
		assertLockoutRefusal(t, rr, "other.example")
		if !accessRowAbsent(t, fakeStore) {
			t.Error("access row written on refusal")
		}
	})
	t.Run("refused save keeps the stored row", func(t *testing.T) {
		srv, fakeStore, ops := newDomainsDBServer(t, nil, nil, nil)
		saveAccess(t, ops, `{"authorized_domains":["example.com"]}`)
		before, _ := fakeStore.GetHubSetting(context.Background(), "access")
		rr := putServerConfigDB(t, srv, ops, `{"server":{"auth":{"authorized_domains":["other.example"]}}}`)
		assertLockoutRefusal(t, rr, "other.example")
		after, _ := fakeStore.GetHubSetting(context.Background(), "access")
		if after.Revision != before.Revision || string(after.Value) != string(before.Value) {
			t.Errorf("access row changed on refusal: %s rev %d -> %s rev %d", before.Value, before.Revision, after.Value, after.Revision)
		}
	})
	for _, tc := range []struct {
		name, seed, body string
	}{
		{"list with the admin's domain", "", `{"server":{"auth":{"authorized_domains":["other.example","example.com"]}}}`},
		{"wildcard list matching the admin", "", `{"server":{"auth":{"authorized_domains":["*.com"]}}}`},
		{"admin_emails in the same body", "", `{"server":{"hub":{"admin_emails":["admin@example.com"]},"auth":{"authorized_domains":["other.example"]}}}`},
		{"admin_emails kept from the row", `{"admin_emails":["Admin@Example.com"]}`, `{"server":{"auth":{"authorized_domains":["other.example"]}}}`},
		{"cleared list with no startup list", `{"authorized_domains":["other.example"],"admin_emails":["admin@example.com"]}`, `{"server":{"auth":{"authorized_domains":[]}}}`},
		{"unrelated access key", `{"authorized_domains":["other.example"]}`, `{"server":{"auth":{"user_access_mode":"open"}}}`},
	} {
		t.Run("allowed: "+tc.name, func(t *testing.T) {
			srv, _, ops := newDomainsDBServer(t, nil, nil, nil)
			if tc.seed != "" {
				saveAccess(t, ops, tc.seed)
				applyOps(srv, ops)
			}
			if rr := putServerConfigDB(t, srv, ops, tc.body); rr.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", rr.Code, rr.Body.String())
			}
		})
	}
	t.Run("removing the admin from admin_emails is refused", func(t *testing.T) {
		srv, _, ops := newDomainsDBServer(t, nil, nil, nil)
		saveAccess(t, ops, `{"admin_emails":["admin@example.com"],"authorized_domains":["other.example"]}`)
		applyOps(srv, ops)
		rr := putServerConfigDB(t, srv, ops, `{"server":{"hub":{"admin_emails":["root@other.example"]}}}`)
		assertLockoutRefusal(t, rr, "other.example")
	})
	t.Run("clearing authorized_domains on DB tier succeeds without startup fallback", func(t *testing.T) {
		srv, _, ops := newDomainsDBServer(t, []string{"startup.example"}, nil, nil)
		saveAccess(t, ops, `{"authorized_domains":["example.com"]}`)
		applyOps(srv, ops)
		rr := putServerConfigDB(t, srv, ops, `{"server":{"auth":{"authorized_domains":[]}}}`)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", rr.Code, rr.Body.String())
		}
		applyOps(srv, ops)
		if got := srv.AuthorizedDomains(); len(got) != 0 {
			t.Errorf("running = %v, want empty", got)
		}
	})
	t.Run("non-matching saved list is refused", func(t *testing.T) {
		bootK, envK := pinnedDomainsKoanfs(t, "env.example")
		srv, fakeStore, ops := newDomainsDBServer(t, []string{"env.example"}, bootK, envK)
		rr := putServerConfigDB(t, srv, ops, `{"server":{"auth":{"authorized_domains":["other.example"]}}}`)
		assertLockoutRefusal(t, rr, "other.example", "env.example")
		if !accessRowAbsent(t, fakeStore) {
			t.Error("access row written on refusal")
		}
	})
	t.Run("allowed saved list is stored and applied (Layer-1 env does not pin)", func(t *testing.T) {
		bootK, envK := pinnedDomainsKoanfs(t, "env.example")
		srv, fakeStore, ops := newDomainsDBServer(t, []string{"env.example"}, bootK, envK)
		rr := putServerConfigDB(t, srv, ops, `{"server":{"auth":{"authorized_domains":["example.com"]}}}`)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", rr.Code, rr.Body.String())
		}
		if strings.Contains(rr.Body.String(), authorizedDomainsPinnedReason) {
			t.Errorf("response must not report key pinned: %s", rr.Body.String())
		}
		applyOps(srv, ops)
		if got := srv.AuthorizedDomains(); !slices.Equal(got, []string{"example.com"}) {
			t.Errorf("running = %v, want [example.com]", got)
		}
		access, _ := readAccessRow(t, fakeStore)
		if !slices.Equal(access.AuthorizedDomains, []string{"example.com"}) {
			t.Errorf("stored authorized_domains = %v, want [example.com]", access.AuthorizedDomains)
		}
	})
	t.Run("principal without an email is not checked", func(t *testing.T) {
		srv, _, ops := newDomainsDBServer(t, nil, nil, nil)
		r := httptest.NewRequest(http.MethodPut, "/api/v1/admin/server-config",
			strings.NewReader(`{"server":{"auth":{"authorized_domains":["other.example"]}}}`))
		r.Header.Set("Content-Type", "application/json")
		u := NewAuthenticatedUser("u-noemail", "", "No Email", "admin", "cli")
		r = r.WithContext(contextWithCredentialContext(contextWithIdentity(r.Context(), u), CredentialContext{Kind: CredentialKindInteractive}))
		rr := httptest.NewRecorder()
		srv.handlePutServerConfigDB(rr, r, ops)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", rr.Code, rr.Body.String())
		}
	})
}

// GET shows the seed bootstrap list while no DB row exists; saving a list
// that excludes the caller is refused by the lockout check (422), while saving
// a list that includes the caller succeeds.
func TestServerConfigDB_AuthorizedDomainsUnsetShowsRunningValue(t *testing.T) {
	bootK := newFileKoanf(t, map[string]any{authorizedDomainsKey: []any{"startup.example"}})
	srv, fakeStore, ops := newDomainsDBServer(t, []string{"startup.example"}, bootK, nil)
	applyOps(srv, ops)

	resp := getServerConfigDB(t, srv, ops)
	if resp.Server == nil || resp.Server.Auth == nil || !slices.Equal(resp.Server.Auth.AuthorizedDomains, []string{"startup.example"}) {
		t.Fatalf("GET authorized_domains = %+v, want the seed bootstrap [startup.example]", resp.Server)
	}

	// admin@example.com is outside startup.example: saving it is refused (422).
	rr := putServerConfigDB(t, srv, ops, `{"server":{"auth":{"authorized_domains":["startup.example"]}}}`)
	assertLockoutRefusal(t, rr, "startup.example")
	if !accessRowAbsent(t, fakeStore) {
		t.Errorf("refused PUT wrote an access row")
	}

	// Saving a list that includes admin@example.com succeeds.
	rr = putServerConfigDB(t, srv, ops, `{"server":{"auth":{"authorized_domains":["example.com"]}}}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("allowed PUT status = %d, want 200: %s", rr.Code, rr.Body.String())
	}
	access, _ := readAccessRow(t, fakeStore)
	if !slices.Equal(access.AuthorizedDomains, []string{"example.com"}) {
		t.Errorf("stored authorized_domains = %v, want [example.com]", access.AuthorizedDomains)
	}
}

// With no pin, a saved list that differs from settings.yaml is reported as
// superseding it; a row without a list supersedes nothing (the startup
// value applies).
func TestServerConfigDB_AuthorizedDomainsSuperseded(t *testing.T) {
	bootK := newFileKoanf(t, map[string]any{authorizedDomainsKey: []any{"file.example"}})
	superseded := func(srv *Server, ops *OperationalSettings) bool {
		for _, sk := range getServerConfigDB(t, srv, ops).SupersededKeys["access"] {
			if sk.Key == authorizedDomainsKey {
				return true
			}
		}
		return false
	}

	srv, fakeStore, ops := newDomainsDBServer(t, []string{"file.example"}, bootK, nil)
	fakeStore.seedWithOrigin("access", json.RawMessage(`{"authorized_domains":["saved.example"]}`), "managed")
	if _, err := ops.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !superseded(srv, ops) {
		t.Error("a saved list differing from settings.yaml is not reported superseded")
	}

	srv, fakeStore, ops = newDomainsDBServer(t, []string{"file.example"}, bootK, nil)
	fakeStore.seedWithOrigin("access", json.RawMessage(`{"admin_emails":["a@file.example"]}`), "managed")
	if _, err := ops.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if superseded(srv, ops) {
		t.Error("a row without a list is reported superseding the settings.yaml list")
	}
}

// newDomainsFileServer returns a file-mode hub (no OperationalSettings)
// with a settings.yaml under a temporary HOME.
func newDomainsFileServer(t *testing.T, startup []string) (*Server, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, name := range []string{"SCION_SERVER_AUTH_AUTHORIZEDDOMAINS", "SCION_SERVER_HUB_ADMINEMAILS"} {
		t.Setenv(name, "")
	}
	dir := filepath.Join(home, ".scion")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "settings.yaml")
	if err := os.WriteFile(path, []byte("schema_version: \"1\"\nserver:\n  hub:\n    port: 9810\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := &Server{dbDriver: "sqlite", maintenance: NewMaintenanceState(false, "")}
	srv.config.AuthorizedDomains = startup
	srv.recordStartupLayer1Values()
	return srv, path
}

func TestPutServerConfigFile_AuthorizedDomains(t *testing.T) {
	t.Run("refused, settings.yaml untouched", func(t *testing.T) {
		srv, path := newDomainsFileServer(t, nil)
		before, _ := os.ReadFile(path)
		rr := putServerConfigFile(t, srv, `{"server":{"auth":{"authorized_domains":["other.example"]}}}`)
		assertLockoutRefusal(t, rr, "other.example")
		if after, _ := os.ReadFile(path); string(after) != string(before) {
			t.Errorf("settings.yaml changed on refusal:\n%s", after)
		}
	})
	t.Run("allowed list applies without a restart", func(t *testing.T) {
		srv, _ := newDomainsFileServer(t, nil)
		rr := putServerConfigFile(t, srv, `{"server":{"auth":{"authorized_domains":["example.com"]}}}`)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rr.Code, rr.Body.String())
		}
		if got := srv.AuthorizedDomains(); !slices.Equal(got, []string{"example.com"}) {
			t.Errorf("running = %v, want [example.com]", got)
		}
	})
	t.Run("admin_emails in the same body allows", func(t *testing.T) {
		srv, _ := newDomainsFileServer(t, nil)
		rr := putServerConfigFile(t, srv, `{"server":{"hub":{"admin_emails":["admin@example.com"]},"auth":{"authorized_domains":["other.example"]}}}`)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rr.Code, rr.Body.String())
		}
	})
	t.Run("Layer-1 env does not pin; lockout check still refuses", func(t *testing.T) {
		srv, _ := newDomainsFileServer(t, []string{"env.example"})
		t.Setenv("SCION_SERVER_AUTH_AUTHORIZEDDOMAINS", "env.example")
		rr := putServerConfigFile(t, srv, `{"server":{"auth":{"authorized_domains":["other.example"]}}}`)
		assertLockoutRefusal(t, rr, "other.example", "env.example")
	})
}

func resetAccessSection(srv *Server) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	srv.handleAdminServerConfigSectionReset(rr, adminRequest(http.MethodDelete, "/api/v1/admin/server-config/sections/access", ""))
	return rr
}

// A reset of the access section returns it to the bootstrap values; like a
// save, it may not leave access settings that refuse sign-in for the
// account making it (scr3 F-1). The saving admin is admin@example.com.
func TestResetAccessSection_AuthorizedDomainsLockout(t *testing.T) {
	t.Run("refused when the seed bootstrap list excludes the admin; row kept", func(t *testing.T) {
		bootK := newFileKoanf(t, map[string]any{authorizedDomainsKey: []any{"startup.example"}})
		srv, fakeStore, ops := newDomainsDBServer(t, []string{"startup.example"}, bootK, nil)
		saveAccess(t, ops, `{"authorized_domains":["example.com"]}`)
		applyOps(srv, ops)
		rr := resetAccessSection(srv)
		assertLockoutRefusal(t, rr, "startup.example", "example.com")
		if accessRowAbsent(t, fakeStore) {
			t.Fatal("access row deleted on refusal")
		}
		if got := srv.AuthorizedDomains(); !slices.Equal(got, []string{"example.com"}) {
			t.Errorf("running = %v, want the saved [example.com]", got)
		}
	})
	for _, tc := range []struct {
		name string
		boot map[string]any
	}{
		{"bootstrap list includes the admin's domain", map[string]any{authorizedDomainsKey: []any{"example.com"}}},
		{"admin in bootstrap admin_emails", map[string]any{"server.hub.admin_emails": []any{"admin@example.com"}}},
	} {
		t.Run("allowed: "+tc.name, func(t *testing.T) {
			srv, fakeStore, ops := newDomainsDBServer(t, []string{"startup.example"}, newFileKoanf(t, tc.boot), nil)
			saveAccess(t, ops, `{"authorized_domains":["example.com"]}`)
			applyOps(srv, ops)
			rr := resetAccessSection(srv)
			if rr.Code != http.StatusOK && rr.Code != http.StatusNoContent {
				t.Fatalf("status = %d, want success: %s", rr.Code, rr.Body.String())
			}
			if !accessRowAbsent(t, fakeStore) {
				t.Error("access row not deleted")
			}
		})
	}
	t.Run("allowed: no domain list anywhere", func(t *testing.T) {
		srv, fakeStore, ops := newDomainsDBServer(t, nil, nil, nil)
		saveAccess(t, ops, `{"authorized_domains":["example.com"]}`)
		applyOps(srv, ops)
		if rr := resetAccessSection(srv); rr.Code != http.StatusOK && rr.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want success: %s", rr.Code, rr.Body.String())
		}
		if !accessRowAbsent(t, fakeStore) {
			t.Error("access row not deleted")
		}
	})
	t.Run("refused when bootstrap domains exclude the admin and bootstrap admin_emails is empty", func(t *testing.T) {
		bootK := newFileKoanf(t, map[string]any{authorizedDomainsKey: []any{"env.example"}})
		srv, fakeStore, ops := newDomainsDBServer(t, []string{"env.example"}, bootK, nil)
		saveAccess(t, ops, `{"admin_emails":["admin@example.com"]}`)
		applyOps(srv, ops)
		// On DB tier, reset drops the managed admin_emails row too (no startup
		// admin_emails fallback), so resetting to bootstrap domains that exclude
		// admin@example.com must be refused.
		rr := resetAccessSection(srv)
		assertLockoutRefusal(t, rr, "env.example")
		if accessRowAbsent(t, fakeStore) {
			t.Error("access row deleted on refusal")
		}
	})
}

// A nil OperationalSettings refuses the access reset (fail closed) rather
// than skipping the check. The reset handler already refuses such a hub
// before the check (handleAdminServerConfigSectionReset), so this pins the
// helper on its own.
func TestRejectAccessResetLockout_NilOpsRefuses(t *testing.T) {
	srv := &Server{}
	ctx := contextWithIdentity(context.Background(), NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli"))
	rr := httptest.NewRecorder()
	if !srv.rejectAccessResetLockout(ctx, rr, nil) {
		t.Fatal("rejectAccessResetLockout(nil ops) = false, want a refusal")
	}
	if rr.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400: %s", rr.Code, rr.Body.String())
	}
}

// assertDomainRestrictedEmptyRefusal checks a 422 naming
// server.auth.authorized_domains when user_access_mode is domain_restricted
// with an empty domain allow-list (ptone/scion#6798).
func assertDomainRestrictedEmptyRefusal(t *testing.T, rr *httptest.ResponseRecorder) {
	t.Helper()
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422: %s", rr.Code, rr.Body.String())
	}
	var body struct {
		Error struct {
			Code    string         `json:"code"`
			Message string         `json:"message"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %s: %v", rr.Body.String(), err)
	}
	if body.Error.Code != ErrCodeValidationError ||
		body.Error.Details["field"] != authorizedDomainsKey ||
		body.Error.Message != domainRestrictedEmptyDomainsMessage {
		t.Errorf("refusal = %+v", body.Error)
	}
	if !strings.Contains(body.Error.Message, authorizedDomainsKey) {
		t.Errorf("message %q does not name %q", body.Error.Message, authorizedDomainsKey)
	}
}

func TestIsDomainRestrictedWithoutDomains(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mode    string
		domains []string
		want    bool
	}{
		{"domain_restricted with nil domains", "domain_restricted", nil, true},
		{"domain_restricted with empty domains", "domain_restricted", []string{}, true},
		{"domain_restricted with blank-only domains", "domain_restricted", []string{"", "  "}, true},
		{"domain_restricted with a domain", "domain_restricted", []string{"example.com"}, false},
		{"open with nil domains", "open", nil, false},
		{"invite_only with nil domains", "invite_only", nil, false},
		{"empty mode with nil domains", "", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isDomainRestrictedWithoutDomains(tc.mode, tc.domains); got != tc.want {
				t.Errorf("isDomainRestrictedWithoutDomains(%q, %v) = %v, want %v", tc.mode, tc.domains, got, tc.want)
			}
		})
	}
}

func TestPutServerConfigDB_DomainRestrictedEmptyDomains(t *testing.T) {
	t.Run("setting domain_restricted without authorized_domains is refused, nothing written", func(t *testing.T) {
		srv, fakeStore, ops := newDomainsDBServer(t, nil, nil, nil)
		rr := putServerConfigDB(t, srv, ops, `{"server":{"auth":{"user_access_mode":"domain_restricted"}}}`)
		assertDomainRestrictedEmptyRefusal(t, rr)
		if !accessRowAbsent(t, fakeStore) {
			t.Error("access row written on refusal")
		}
	})
	t.Run("setting domain_restricted with empty authorized_domains is refused even when caller is in admin_emails", func(t *testing.T) {
		srv, fakeStore, ops := newDomainsDBServer(t, nil, nil, nil)
		rr := putServerConfigDB(t, srv, ops, `{"server":{"hub":{"admin_emails":["admin@example.com"]},"auth":{"user_access_mode":"domain_restricted","authorized_domains":[]}}}`)
		assertDomainRestrictedEmptyRefusal(t, rr)
		if !accessRowAbsent(t, fakeStore) {
			t.Error("access row written on refusal")
		}
	})
	t.Run("setting domain_restricted with blank-only authorized_domains is refused", func(t *testing.T) {
		srv, fakeStore, ops := newDomainsDBServer(t, nil, nil, nil)
		rr := putServerConfigDB(t, srv, ops, `{"server":{"auth":{"user_access_mode":"domain_restricted","authorized_domains":["  "]}}}`)
		assertDomainRestrictedEmptyRefusal(t, rr)
		if !accessRowAbsent(t, fakeStore) {
			t.Error("access row written on refusal")
		}
	})
	t.Run("clearing authorized_domains while stored mode is domain_restricted is refused, row kept", func(t *testing.T) {
		srv, fakeStore, ops := newDomainsDBServer(t, nil, nil, nil)
		saveAccess(t, ops, `{"user_access_mode":"domain_restricted","authorized_domains":["example.com"]}`)
		applyOps(srv, ops)
		before, _ := fakeStore.GetHubSetting(context.Background(), "access")
		rr := putServerConfigDB(t, srv, ops, `{"server":{"auth":{"authorized_domains":[]}}}`)
		assertDomainRestrictedEmptyRefusal(t, rr)
		after, _ := fakeStore.GetHubSetting(context.Background(), "access")
		if after.Revision != before.Revision || string(after.Value) != string(before.Value) {
			t.Errorf("access row changed on refusal: %s rev %d -> %s rev %d", before.Value, before.Revision, after.Value, after.Revision)
		}
	})
	for _, tc := range []struct {
		name, seed, body string
	}{
		{"domain_restricted with non-empty authorized_domains", "", `{"server":{"auth":{"user_access_mode":"domain_restricted","authorized_domains":["example.com"]}}}`},
		{"domain_restricted keeping stored authorized_domains", `{"authorized_domains":["example.com"]}`, `{"server":{"auth":{"user_access_mode":"domain_restricted"}}}`},
		{"switching to open while clearing authorized_domains", `{"user_access_mode":"domain_restricted","authorized_domains":["example.com"]}`, `{"server":{"auth":{"user_access_mode":"open","authorized_domains":[]}}}`},
		{"unrelated admin_emails update on legacy empty domain_restricted row", `{"user_access_mode":"domain_restricted"}`, `{"server":{"hub":{"admin_emails":["admin@example.com"]}}}`},
	} {
		t.Run("allowed: "+tc.name, func(t *testing.T) {
			srv, _, ops := newDomainsDBServer(t, nil, nil, nil)
			if tc.seed != "" {
				saveAccess(t, ops, tc.seed)
				applyOps(srv, ops)
			}
			rr := putServerConfigDB(t, srv, ops, tc.body)
			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", rr.Code, rr.Body.String())
			}
			var resp map[string]any
			if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if _, hasWarnings := resp["warnings"]; hasWarnings {
				t.Errorf("unexpected warnings on normal save: %v", resp["warnings"])
			}
		})
	}
}

func TestPutServerConfigFile_DomainRestrictedEmptyDomains(t *testing.T) {
	t.Run("setting domain_restricted without authorized_domains is refused, settings.yaml untouched", func(t *testing.T) {
		srv, path := newDomainsFileServer(t, nil)
		before, _ := os.ReadFile(path)
		rr := putServerConfigFile(t, srv, `{"server":{"auth":{"user_access_mode":"domain_restricted"}}}`)
		assertDomainRestrictedEmptyRefusal(t, rr)
		if after, _ := os.ReadFile(path); string(after) != string(before) {
			t.Errorf("settings.yaml changed on refusal:\n%s", after)
		}
	})
	t.Run("clearing authorized_domains while running mode is domain_restricted is refused", func(t *testing.T) {
		srv, path := newDomainsFileServer(t, []string{"example.com"})
		srv.config.UserAccessMode = "domain_restricted"
		before, _ := os.ReadFile(path)
		rr := putServerConfigFile(t, srv, `{"server":{"auth":{"authorized_domains":[]}}}`)
		assertDomainRestrictedEmptyRefusal(t, rr)
		if after, _ := os.ReadFile(path); string(after) != string(before) {
			t.Errorf("settings.yaml changed on refusal:\n%s", after)
		}
	})
	t.Run("domain_restricted with non-empty authorized_domains saves normally", func(t *testing.T) {
		srv, _ := newDomainsFileServer(t, nil)
		rr := putServerConfigFile(t, srv, `{"server":{"auth":{"user_access_mode":"domain_restricted","authorized_domains":["example.com"]}}}`)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", rr.Code, rr.Body.String())
		}
	})
}

func TestResetAccessSection_DomainRestrictedEmptyDomains(t *testing.T) {
	bootK := newFileKoanf(t, map[string]any{"server.auth.user_access_mode": "domain_restricted"})
	srv, fakeStore, ops := newDomainsDBServer(t, nil, bootK, nil)
	saveAccess(t, ops, `{"user_access_mode":"domain_restricted","authorized_domains":["example.com"]}`)
	applyOps(srv, ops)
	rr := resetAccessSection(srv)
	assertDomainRestrictedEmptyRefusal(t, rr)
	if accessRowAbsent(t, fakeStore) {
		t.Fatal("access row deleted on refusal")
	}
}

func assertServiceAccountAdminEmailRefusal(t *testing.T, rr *httptest.ResponseRecorder) {
	t.Helper()
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422: %s", rr.Code, rr.Body.String())
	}
	var body struct {
		Error struct {
			Code    string         `json:"code"`
			Message string         `json:"message"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %s: %v", rr.Body.String(), err)
	}
	if body.Error.Code != ErrCodeValidationError ||
		body.Error.Details["field"] != "server.hub.admin_emails" {
		t.Errorf("refusal = %+v", body.Error)
	}
	if !strings.Contains(body.Error.Message, "server.hub.admin_emails") {
		t.Errorf("message %q does not name server.hub.admin_emails", body.Error.Message)
	}
	if !strings.Contains(body.Error.Message, "gserviceaccount.com") {
		t.Errorf("message %q does not explain service account exclusion", body.Error.Message)
	}
}

func TestHasServiceAccountAdminEmail(t *testing.T) {
	for _, tc := range []struct {
		name   string
		admins []string
		want   bool
	}{
		{"nil list", nil, false},
		{"empty list", []string{}, false},
		{"human emails only", []string{"admin@example.com", "co-admin@example.org"}, false},
		{"user-managed iam SA", []string{"sa@example.iam.gserviceaccount.com"}, true},
		{"mixed case and whitespace SA", []string{"  Admin@Example.com ", " SA@Example.IAM.GServiceAccount.COM  "}, true},
		{"appspot SA", []string{"my-proj@appspot.gserviceaccount.com"}, true},
		{"developer SA", []string{"123456-compute@developer.gserviceaccount.com"}, true},
		{"system SA", []string{"service@system.gserviceaccount.com"}, true},
		{"cloudbuild SA", []string{"123456@cloudbuild.gserviceaccount.com"}, true},
		{"cloudservices SA", []string{"123456@cloudservices.gserviceaccount.com"}, true},
		{"bare gserviceaccount.com", []string{"sa@gserviceaccount.com"}, true},
		{"iam SA with trailing dot", []string{"sa@example.iam.gserviceaccount.com."}, true},
		{"cloudbuild SA with mixed case whitespace and trailing dot", []string{"  SA@CloudBuild.GServiceAccount.COM.  "}, true},
		{"bare domain with trailing dot", []string{"sa@gserviceaccount.com."}, true},
		{"human lookalike suffix domain", []string{"admin@notgserviceaccount.com"}, false},
		{"human lookalike prefix domain", []string{"admin@gserviceaccount.com.example.com"}, false},
		{"human lookalike local part", []string{"sa.gserviceaccount.com@example.com"}, false},
		{"human lookalike domain with trailing dot", []string{"admin@notgserviceaccount.com."}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasServiceAccountAdminEmail(tc.admins); got != tc.want {
				t.Errorf("hasServiceAccountAdminEmail(%v) = %v, want %v", tc.admins, got, tc.want)
			}
		})
	}
}

func TestPutServerConfigDB_ServiceAccountAdminEmails(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"single iam service account", `{"server":{"hub":{"admin_emails":["sa@example.iam.gserviceaccount.com"]}}}`},
		{"mixed human and service account", `{"server":{"hub":{"admin_emails":["admin@example.com","sa@example.iam.gserviceaccount.com"]}}}`},
		{"mixed case and padded service account", `{"server":{"hub":{"admin_emails":["  SA@Example.IAM.GServiceAccount.COM  "]}}}`},
		{"compute default service account", `{"server":{"hub":{"admin_emails":["123456-compute@developer.gserviceaccount.com"]}}}`},
		{"cloudbuild service account", `{"server":{"hub":{"admin_emails":["123456@cloudbuild.gserviceaccount.com"]}}}`},
		{"cloudservices service account", `{"server":{"hub":{"admin_emails":["123456@cloudservices.gserviceaccount.com"]}}}`},
		{"trailing-dot mixed-case service account", `{"server":{"hub":{"admin_emails":["  SA@Example.IAM.GServiceAccount.COM.  "]}}}`},
	} {
		t.Run("refused: "+tc.name, func(t *testing.T) {
			srv, fakeStore, ops := newDomainsDBServer(t, nil, nil, nil)
			rr := putServerConfigDB(t, srv, ops, tc.body)
			assertServiceAccountAdminEmailRefusal(t, rr)
			if !accessRowAbsent(t, fakeStore) {
				t.Error("access row written on refusal")
			}
		})
	}
	t.Run("allowed: human admin_emails saves normally", func(t *testing.T) {
		srv, _, ops := newDomainsDBServer(t, nil, nil, nil)
		rr := putServerConfigDB(t, srv, ops, `{"server":{"hub":{"admin_emails":["admin@example.com"]}}}`)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", rr.Code, rr.Body.String())
		}
	})
	t.Run("allowed: human lookalike domains are not excluded", func(t *testing.T) {
		srv, _, ops := newDomainsDBServer(t, nil, nil, nil)
		rr := putServerConfigDB(t, srv, ops, `{"server":{"hub":{"admin_emails":["admin@notgserviceaccount.com","admin@gserviceaccount.com.example.com","sa.gserviceaccount.com@example.com"]}}}`)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", rr.Code, rr.Body.String())
		}
	})
	t.Run("allowed: unrelated access update on legacy row with SA is not blocked", func(t *testing.T) {
		srv, _, ops := newDomainsDBServer(t, nil, nil, nil)
		saveAccess(t, ops, `{"admin_emails":["sa@example.iam.gserviceaccount.com"]}`)
		applyOps(srv, ops)
		rr := putServerConfigDB(t, srv, ops, `{"server":{"auth":{"user_access_mode":"open"}}}`)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", rr.Code, rr.Body.String())
		}
	})
}

func TestPutServerConfigFile_ServiceAccountAdminEmails(t *testing.T) {
	t.Run("service account in admin_emails is refused, settings.yaml untouched", func(t *testing.T) {
		srv, path := newDomainsFileServer(t, nil)
		before, _ := os.ReadFile(path)
		rr := putServerConfigFile(t, srv, `{"server":{"hub":{"admin_emails":["admin@example.com","sa@example.iam.gserviceaccount.com"]}}}`)
		assertServiceAccountAdminEmailRefusal(t, rr)
		if after, _ := os.ReadFile(path); string(after) != string(before) {
			t.Errorf("settings.yaml changed on refusal:\n%s", after)
		}
	})
	t.Run("human admin_emails saves normally", func(t *testing.T) {
		srv, _ := newDomainsFileServer(t, nil)
		rr := putServerConfigFile(t, srv, `{"server":{"hub":{"admin_emails":["admin@example.com"]}}}`)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", rr.Code, rr.Body.String())
		}
	})
}

func TestResetAccessSection_ServiceAccountAdminEmails(t *testing.T) {
	bootK := newFileKoanf(t, map[string]any{"server.hub.admin_emails": []string{"sa@example.iam.gserviceaccount.com"}})
	srv, fakeStore, ops := newDomainsDBServer(t, nil, bootK, nil)
	saveAccess(t, ops, `{"admin_emails":["admin@example.com"]}`)
	applyOps(srv, ops)
	rr := resetAccessSection(srv)
	assertServiceAccountAdminEmailRefusal(t, rr)
	if accessRowAbsent(t, fakeStore) {
		t.Fatal("access row deleted on refusal")
	}
}

func TestDetermineUserRole_ServiceAccountDomainVariants(t *testing.T) {
	for _, tc := range []struct {
		name        string
		email       string
		adminEmails []string
		wantRole    string
	}{
		{
			name:        "cloudbuild subdomain excluded",
			email:       "123456@cloudbuild.gserviceaccount.com",
			adminEmails: []string{"123456@cloudbuild.gserviceaccount.com"},
			wantRole:    "member",
		},
		{
			name:        "cloudservices subdomain excluded",
			email:       "123456@cloudservices.gserviceaccount.com",
			adminEmails: []string{"123456@cloudservices.gserviceaccount.com"},
			wantRole:    "member",
		},
		{
			name:        "bare gserviceaccount.com excluded",
			email:       "sa@gserviceaccount.com",
			adminEmails: []string{"sa@gserviceaccount.com"},
			wantRole:    "member",
		},
		{
			name:        "trailing dot iam SA excluded",
			email:       "sa@example.iam.gserviceaccount.com.",
			adminEmails: []string{"sa@example.iam.gserviceaccount.com."},
			wantRole:    "member",
		},
		{
			name:        "mixed case whitespace trailing dot cloudbuild SA excluded",
			email:       "  SA@CloudBuild.GServiceAccount.COM.  ",
			adminEmails: []string{"  sa@cloudbuild.gserviceaccount.com.  "},
			wantRole:    "member",
		},
		{
			name:        "human lookalike suffix domain promoted",
			email:       "admin@notgserviceaccount.com",
			adminEmails: []string{"admin@notgserviceaccount.com"},
			wantRole:    "admin",
		},
		{
			name:        "human lookalike prefix domain promoted",
			email:       "admin@gserviceaccount.com.example.com",
			adminEmails: []string{"admin@gserviceaccount.com.example.com"},
			wantRole:    "admin",
		},
		{
			name:        "human lookalike local part promoted",
			email:       "sa.gserviceaccount.com@example.com",
			adminEmails: []string{"sa.gserviceaccount.com@example.com"},
			wantRole:    "admin",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := determineUserRole(tc.email, tc.adminEmails, "", true, false, "member"); got != tc.wantRole {
				t.Errorf("determineUserRole(%q) = %q, want %q", tc.email, got, tc.wantRole)
			}
			if got := determineUserRoleForEmails([]string{tc.email}, tc.adminEmails, "", true, false, "member"); got != tc.wantRole {
				t.Errorf("determineUserRoleForEmails(%q) = %q, want %q", tc.email, got, tc.wantRole)
			}
		})
	}
}
