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

package gcp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtest"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGCPVerificationResult_PersistFailureSurfaces covers all four
// verify/auto-verify sites (project create, hub-scoped create, nested
// verify, flat by-id verify) for both verification outcomes, with the
// persist succeeding and failing. A persist failure must answer 500 and
// never report a verification outcome the store does not hold.
func TestGCPVerificationResult_PersistFailureSurfaces(t *testing.T) {
	type siteArgs struct {
		deps        *fakeDeps
		svc         *Service
		admin       *store.User
		adminIdent  principal.Identity
		failUpdate  *atomic.Bool
		failPersist bool
	}

	createProject := func(t *testing.T, a siteArgs) (int, string, string) {
		p := seedGCPProject(t, a.deps.Store(), hubtestutil.TID("adm-proj-create-"+t.Name()), "Adm Proj", "adm-proj-"+hubtestutil.TIDSlugSafe(t.Name()), a.admin.ID)
		a.failUpdate.Store(a.failPersist)
		rec := doGCPRequest(t, a.deps, a.svc, a.adminIdent, http.MethodPost,
			fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts", p.ID),
			map[string]string{"email": "agent@my-project.iam.gserviceaccount.com", "projectId": "my-project"})
		return rec.Code, rec.Body.String(), ""
	}
	createHub := func(t *testing.T, a siteArgs) (int, string, string) {
		a.failUpdate.Store(a.failPersist)
		rec := doGCPRequest(t, a.deps, a.svc, a.adminIdent, http.MethodPost,
			"/api/v1/gcp-service-accounts?scope=hub",
			map[string]string{"email": "hubsa@my-project.iam.gserviceaccount.com", "projectId": "my-project"})
		return rec.Code, rec.Body.String(), ""
	}
	verifyNested := func(t *testing.T, a siteArgs) (int, string, string) {
		p := seedGCPProject(t, a.deps.Store(), hubtestutil.TID("adm-proj-nested-"+t.Name()), "Adm Nested", "adm-nested-"+hubtestutil.TIDSlugSafe(t.Name()), a.admin.ID)
		sa := mkSA(t, a.deps.Store(), "sa-adm-nested", "nested@p.iam.gserviceaccount.com", store.ScopeProject, p.ID, a.admin.ID)
		a.failUpdate.Store(a.failPersist)
		rec := doGCPRequest(t, a.deps, a.svc, a.adminIdent, http.MethodPost,
			fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/%s/verify", p.ID, sa.ID), nil)
		return rec.Code, rec.Body.String(), sa.ID
	}
	verifyFlat := func(t *testing.T, a siteArgs) (int, string, string) {
		sa := mkSA(t, a.deps.Store(), "sa-adm-flat", "flat@p.iam.gserviceaccount.com", store.ScopeHub, a.deps.HubID(), a.admin.ID)
		a.failUpdate.Store(a.failPersist)
		rec := doGCPRequest(t, a.deps, a.svc, a.adminIdent, http.MethodPost,
			flatSAPath+sa.ID+"/verify", nil)
		return rec.Code, rec.Body.String(), sa.ID
	}

	sites := []struct {
		name               string
		run                func(*testing.T, siteArgs) (int, string, string)
		okCode, okFailCode int
	}{
		{"project create", createProject, http.StatusCreated, http.StatusCreated},
		{"hub create", createHub, http.StatusCreated, http.StatusCreated},
		{"nested verify", verifyNested, http.StatusOK, http.StatusBadGateway},
		{"flat verify", verifyFlat, http.StatusOK, http.StatusBadGateway},
	}

	for _, st := range sites {
		for _, verifyFails := range []bool{false, true} {
			for _, persistFails := range []bool{false, true} {
				name := fmt.Sprintf("%s/verifyFails=%v/persistFails=%v", st.name, verifyFails, persistFails)
				t.Run(name, func(t *testing.T) {
					var failUpdate atomic.Bool
					var updates atomic.Int32
					deps := newTestDeps(t, hubtest.WithStoreFault(func(h *hubstorefakes.HookStore) {
						h.OnUpdateGCPServiceAccount = func(ctx context.Context, sa *store.GCPServiceAccount) error {
							updates.Add(1)
							if failUpdate.Load() {
								return errors.New("injected update failure")
							}
							return h.Store.UpdateGCPServiceAccount(ctx, sa)
						}
					}))
					if verifyFails {
						deps.tokenGenerator = &mockGCPTokenGeneratorVerifyFail{
							email:     "hub@test.iam.gserviceaccount.com",
							verifyErr: errors.New("cannot impersonate"),
						}
					} else {
						deps.tokenGenerator = &mockGCPTokenGenerator{email: "hub@test.iam.gserviceaccount.com"}
					}
					svc := New(deps)
					admin, adminIdent := seedGCPAdminUser(t, deps.Store())

					code, body, saID := st.run(t, siteArgs{
						deps:        deps,
						svc:         &svc,
						admin:       admin,
						adminIdent:  adminIdent,
						failUpdate:  &failUpdate,
						failPersist: persistFails,
					})
					assert.Positive(t, updates.Load(), "the verification result must be written")

					if persistFails {
						require.Equal(t, http.StatusInternalServerError, code, body)
						assert.Contains(t, body, apierr.ErrCodeInternalError)
						assert.NotContains(t, body, `"verificationStatus"`, "no outcome reported when it was not stored")
						assert.Contains(t, body, `"serviceAccountId"`, "the existing account is named so it can be re-verified")
						assert.Contains(t, body, "re-run verification on the existing account")
						if saID != "" {
							stored, err := deps.Store().GetGCPServiceAccount(context.Background(), saID)
							require.NoError(t, err)
							assert.False(t, authz.GcpServiceAccountVerified(stored), "stored row is unchanged")
						}
						return
					}

					want := st.okCode
					if verifyFails {
						want = st.okFailCode
					}
					require.Equal(t, want, code, body)
					if saID != "" {
						stored, err := deps.Store().GetGCPServiceAccount(context.Background(), saID)
						require.NoError(t, err)
						assert.Equal(t, !verifyFails, authz.GcpServiceAccountVerified(stored))
						if verifyFails {
							assert.Equal(t, store.GCPVerificationFailed, stored.VerificationStatus)
						}
					} else if verifyFails {
						assert.Contains(t, body, `"verificationStatus":"failed"`)
					} else {
						assert.Contains(t, body, `"verificationStatus":"verified"`)
					}
				})
			}
		}
	}
}

func TestGCPServiceAccountVerified(t *testing.T) {
	assert.False(t, authz.GcpServiceAccountVerified(nil))
	assert.True(t, authz.GcpServiceAccountVerified(&store.GCPServiceAccount{Verified: true, VerificationStatus: store.GCPVerificationVerified}))
	assert.False(t, authz.GcpServiceAccountVerified(&store.GCPServiceAccount{Verified: true, VerificationStatus: store.GCPVerificationFailed}))
	assert.False(t, authz.GcpServiceAccountVerified(&store.GCPServiceAccount{Verified: false, VerificationStatus: store.GCPVerificationVerified}))
	assert.False(t, authz.GcpServiceAccountVerified(&store.GCPServiceAccount{Verified: false, VerificationStatus: store.GCPVerificationUnverified}))
}
