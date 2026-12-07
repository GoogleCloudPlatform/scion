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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/gcp"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/gcpclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubGCPIAMAdminForDepsTest struct{}

func (*stubGCPIAMAdminForDepsTest) CreateServiceAccount(context.Context, string, string, string, string) (string, string, error) {
	return "", "", nil
}

func (*stubGCPIAMAdminForDepsTest) DeleteServiceAccount(context.Context, string) error {
	return nil
}

func (*stubGCPIAMAdminForDepsTest) SetIAMPolicy(context.Context, string, string, string) error {
	return nil
}

func (*stubGCPIAMAdminForDepsTest) AddRoleMembers(context.Context, string, string, []string) error {
	return nil
}

func (*stubGCPIAMAdminForDepsTest) RoleMembers(context.Context, string, string) ([]string, error) {
	return nil, nil
}

type stubGCPTokenGenForDepsTest struct {
	email string
}

func (g *stubGCPTokenGenForDepsTest) GenerateAccessToken(context.Context, string, []string) (*gcpclient.GCPAccessToken, error) {
	return nil, nil
}

func (g *stubGCPTokenGenForDepsTest) GenerateIDToken(context.Context, string, string) (*gcpclient.GCPIDToken, error) {
	return nil, nil
}

func (g *stubGCPTokenGenForDepsTest) VerifyImpersonation(context.Context, string) error {
	return nil
}

func (g *stubGCPTokenGenForDepsTest) ServiceAccountEmail() string {
	return g.email
}

func TestGCPDeps_LiveAdapterAndZeroAllocs(t *testing.T) {
	ctx := context.Background()
	srv := &Server{}
	deps := gcpDeps{s: srv}

	// Nil *Server and unset fields must return untyped nil interfaces (never typed nil)
	// and zero-value config/views.
	nilDeps := gcpDeps{s: nil}
	assert.True(t, nilDeps.Store() == nil, "nil *Server Store() must be untyped nil")
	assert.True(t, nilDeps.Authz() == nil, "nil *Server Authz() must be untyped nil")
	assert.Equal(t, baseDeps{}, nilDeps.Callers())
	assert.Equal(t, baseDeps{}, nilDeps.Classifier())
	assert.Equal(t, "", nilDeps.HubID())
	assert.True(t, nilDeps.IAMAdmin() == nil, "nil *Server IAMAdmin() must be untyped nil")
	assert.True(t, nilDeps.TokenGenerator() == nil, "nil *Server TokenGenerator() must be untyped nil")
	assert.True(t, nilDeps.TokenMetrics() == nil, "nil *Server TokenMetrics() must be untyped nil")
	assert.Nil(t, nilDeps.TokenRateLimiter())
	assert.Equal(t, GCPConfig{}, nilDeps.Config())
	assert.False(t, nilDeps.ExperimentEnabled(experiments.K8sWorkloadIdentitySetup))
	_, hasClaims := nilDeps.AgentClaims(ctx)
	assert.False(t, hasClaims)
	assert.True(t, nilDeps.Audit() == nil, "nil *Server Audit() must be untyped nil")
	assert.Equal(t, GCPAuditActor{}, nilDeps.AuditActor(ctx))
	assert.True(t, nilDeps.SAAssignmentAudit() == nil, "nil *Server SAAssignmentAudit() must be untyped nil")
	assert.Equal(t, "", nilDeps.HubSAEmail())
	assert.Equal(t, "", nilDeps.SAAssignCheckMode())
	assert.True(t, nilDeps.SAAssignChecker() == nil, "nil *Server SAAssignChecker() must be untyped nil")
	assert.Equal(t, EmbeddedBrokerView{}, nilDeps.EmbeddedBrokerSnapshot())
	assert.Equal(t, EmbeddedBrokerView{}, nilDeps.WaitForEmbeddedBroker(ctx))
	assert.Equal(t, opsettings.AgentDefaultsSettings{}, nilDeps.HubAgentDefaults())
	assert.Nil(t, nilDeps.WIRoleMembers())
	assert.Nil(t, nilDeps.HubSAMappingCache())
	assert.Equal(t, GCSLinkRuntime{}, nilDeps.GCSLink())
	assert.False(t, nilDeps.CanUserReadMessage(ctx, nil, &store.Message{ID: "m1", ConversationID: "c1"}))

	_, errNative := nilDeps.AgentCloudRunNativelyAssigned(ctx, &store.Agent{ID: "a1"})
	require.Error(t, errNative)

	// Safe no-op on nil ResponseWriter.
	nilDeps.SetUntrustedContentHeaders(nil)

	// Nil *Server fail-closed helpers.
	wNilAuth := httptest.NewRecorder()
	assert.False(t, nilDeps.Authorize(wNilAuth, httptest.NewRequest(http.MethodGet, "/", nil), Resource{Type: "project", ID: "p1"}, ActionRead))
	assert.Equal(t, http.StatusForbidden, wNilAuth.Code)

	wNilAuthEv := httptest.NewRecorder()
	assert.False(t, nilDeps.AuthorizeWithEvidence(wNilAuthEv, httptest.NewRequest(http.MethodGet, "/", nil), Resource{Type: "gcp_service_account"}, ActionList, hubCollectionEvidence("gcp_service_account.list")))
	assert.Equal(t, http.StatusForbidden, wNilAuthEv.Code)

	require.Error(t, nilDeps.AgentStanding(ctx, "agent-1"))
	wNilStanding := httptest.NewRecorder()
	assert.True(t, nilDeps.AgentStandingForbidden(ctx, wNilStanding, "agent-1"))
	assert.Equal(t, http.StatusForbidden, wNilStanding.Code)
	assert.Equal(t, standingReason(gcp.ErrGCPServiceUnavailable), nilDeps.StandingReason(gcp.ErrGCPServiceUnavailable))

	wNilCR := httptest.NewRecorder()
	assert.True(t, nilDeps.RefuseCloudRunNativeMint(ctx, wNilCR, &store.Agent{ID: "agent-1"}))
	assert.Equal(t, http.StatusServiceUnavailable, wNilCR.Code)

	inWarnings := []string{"existing-warning"}
	assert.Equal(t, inWarnings, nilDeps.WithSAProjectAccessWarning(ctx, inWarnings, &store.GCPServiceAccount{ID: "sa-1"}))

	_, err := nilDeps.ReadableAgentRows(ctx, nil, nil)
	require.Error(t, err)

	id, b, err, ok := nilDeps.MatchProjectProviderBroker(ctx, nil, "b1")
	assert.Empty(t, id)
	assert.Nil(t, b)
	assert.NoError(t, err)
	assert.False(t, ok)

	nilOutcome := nilDeps.EvaluateSAAssignment(ctx, nil, &store.GCPServiceAccount{ID: "sa-1"}, "p1", SurfaceProjectDefault)
	assert.False(t, nilOutcome.Allowed, "nil *Server EvaluateSAAssignment must fail closed")
	assert.Equal(t, http.StatusForbidden, nilOutcome.StatusCode)
	assert.Equal(t, ErrCodeIdentityAssignDenied, nilOutcome.Code)

	nilPTAllowed, nilPTMsg := nilDeps.EvaluatePassthroughIdentity(ctx, nil, &store.RuntimeBroker{ID: "b1"}, "p1", SurfacePassthroughProjectDefault)
	assert.False(t, nilPTAllowed, "nil *Server EvaluatePassthroughIdentity must fail closed")
	assert.NotEmpty(t, nilPTMsg)

	// Safe no-ops on nil *Server.
	nilDeps.PublishProjectUpdated(ctx, &store.Project{ID: "p1"})
	nilDeps.InvalidateActAsCache("sa@proj.iam.gserviceaccount.com")

	// Unset fields on a non-nil *Server must also return untyped nil interfaces.
	assert.True(t, deps.Store() == nil, "unset Server.store must return untyped nil")
	assert.True(t, deps.Authz() == nil, "unset Server.authzService must return untyped nil")
	assert.True(t, deps.TokenGenerator() == nil, "unset Server.gcpTokenGenerator must return untyped nil")
	assert.True(t, deps.IAMAdmin() == nil, "unset Server.gcpIAMAdmin must return untyped nil")
	assert.True(t, deps.TokenGenerator() == nil, "unset Server.gcpTokenGenerator must return untyped nil")
	assert.True(t, deps.TokenMetrics() == nil, "unset Server.gcpTokenMetrics must return untyped nil")
	assert.Nil(t, deps.TokenRateLimiter())
	assert.True(t, deps.Audit() == nil, "unset Server.auditLogger must return untyped nil")
	assert.True(t, deps.SAAssignmentAudit() == nil, "unset Server.auditLogger SAAssignmentAudit() must return untyped nil")
	assert.Equal(t, GCPConfig{}, deps.Config())
	assert.Equal(t, GCSLinkRuntime{}, deps.GCSLink())
	assert.Same(t, &srv.wiRoleMembersCache, deps.WIRoleMembers())
	assert.Same(t, &srv.hubSAMappingCache, deps.HubSAMappingCache())

	// Store() reads Server.store without snapshotting; verify distinct stores
	// without reassigning srv.store (check-hub-store-reassign).
	st1 := &hubstorefakes.HookStore{}
	st2 := &hubstorefakes.HookStore{}
	assert.Same(t, st1, gcpDeps{s: &Server{store: st1}}.Store())
	assert.Same(t, st2, gcpDeps{s: &Server{store: st2}}.Store())

	// Live read-after-set: Authz().
	az1 := NewAuthzService(st1, nil)
	az2 := NewAuthzService(st2, nil)
	srv.authzService = az1
	assert.Same(t, az1, deps.Authz())
	srv.authzService = az2
	assert.Same(t, az2, deps.Authz())
	srv.authzService = nil
	assert.True(t, deps.Authz() == nil, "clearing authzService must return untyped nil")
	srv.authzService = az1

	// Live read-after-set: Audit() and SAAssignmentAudit().
	log1 := NewLogAuditLogger("[Test1]", false)
	srv.SetAuditLogger(log1)
	require.True(t, deps.Audit() != nil)
	assert.Same(t, log1, deps.SAAssignmentAudit())
	srv.SetAuditLogger(nil)
	assert.True(t, deps.Audit() == nil, "clearing auditLogger must return untyped nil")
	assert.True(t, deps.SAAssignmentAudit() == nil, "clearing auditLogger SAAssignmentAudit() must return untyped nil")
	srv.SetAuditLogger(log1)

	// Live read-after-set: IAMAdmin().
	admin1 := &stubGCPIAMAdminForDepsTest{}
	admin2 := &stubGCPIAMAdminForDepsTest{}
	srv.SetGCPServiceAccountAdmin(admin1)
	assert.Same(t, admin1, deps.IAMAdmin())
	srv.SetGCPServiceAccountAdmin(admin2)
	assert.Same(t, admin2, deps.IAMAdmin())
	srv.SetGCPServiceAccountAdmin(nil)
	assert.True(t, deps.IAMAdmin() == nil, "clearing gcpIAMAdmin must return untyped nil")
	srv.SetGCPServiceAccountAdmin(admin1)

	// Live read-after-set: TokenGenerator(), TokenMetrics(), TokenRateLimiter().
	gen1 := &stubGCPTokenGenForDepsTest{email: "hub-a@proj.iam.gserviceaccount.com"}
	gen2 := &stubGCPTokenGenForDepsTest{email: "hub-b@proj.iam.gserviceaccount.com"}
	srv.SetGCPTokenGenerator(gen1)
	assert.Same(t, gen1, deps.TokenGenerator())
	srv.SetGCPTokenGenerator(gen2)
	assert.Same(t, gen2, deps.TokenGenerator())
	srv.SetGCPTokenGenerator(nil)
	assert.True(t, deps.TokenGenerator() == nil, "clearing gcpTokenGenerator must return untyped nil")
	srv.SetGCPTokenGenerator(gen2)

	metrics1 := NewGCPTokenMetrics()
	metrics2 := NewGCPTokenMetrics()
	srv.SetGCPTokenMetrics(metrics1)
	assert.Same(t, metrics1, deps.TokenMetrics())
	srv.SetGCPTokenMetrics(metrics2)
	assert.Same(t, metrics2, deps.TokenMetrics())
	srv.SetGCPTokenMetrics(nil)
	assert.True(t, deps.TokenMetrics() == nil, "clearing gcpTokenMetrics must return untyped nil")
	srv.SetGCPTokenMetrics(metrics1)

	tokRL1 := NewGCPTokenRateLimiter(1, 5)
	tokRL2 := NewGCPTokenRateLimiter(2, 10)
	srv.gcpTokenRateLimiter = tokRL1
	assert.Same(t, tokRL1, deps.TokenRateLimiter())
	srv.gcpTokenRateLimiter = tokRL2
	assert.Same(t, tokRL2, deps.TokenRateLimiter())
	srv.gcpTokenRateLimiter = nil
	assert.Nil(t, deps.TokenRateLimiter())
	srv.gcpTokenRateLimiter = tokRL1

	// Live read-after-set: HubID() and Config().
	srv.SetHubID("hub-id-1")
	assert.Equal(t, "hub-id-1", deps.HubID())
	srv.SetHubID("hub-id-2")
	assert.Equal(t, "hub-id-2", deps.HubID())

	srv.config.GCPProjectID = "proj-one"
	srv.config.GCPMintCapGlobal = 42
	srv.config.GCPMintCapPerProject = 7
	srv.config.GCPMintCapPerHub = 3
	srv.config.HubID = "cfg-hub-1"
	assert.Equal(t, GCPConfig{
		GCPProjectID:         "proj-one",
		GCPMintCapGlobal:     42,
		GCPMintCapPerProject: 7,
		GCPMintCapPerHub:     3,
		HubID:                "cfg-hub-1",
	}, deps.Config())

	srv.config.GCPProjectID = "proj-two"
	srv.config.GCPMintCapGlobal = 100
	srv.config.GCPMintCapPerProject = 15
	srv.config.GCPMintCapPerHub = 9
	srv.config.HubID = "cfg-hub-2"
	assert.Equal(t, GCPConfig{
		GCPProjectID:         "proj-two",
		GCPMintCapGlobal:     100,
		GCPMintCapPerProject: 15,
		GCPMintCapPerHub:     9,
		HubID:                "cfg-hub-2",
	}, deps.Config())

	// Live read-after-set: AgentClaims().
	agentCtx := context.WithValue(ctx, agentContextKey{}, &AgentTokenClaims{
		Claims: jwt.Claims{Subject: "agent-42"},
		Scopes: []AgentTokenScope{GCPTokenScopeForSA("sa-99")},
	})
	claimsView, ok := deps.AgentClaims(agentCtx)
	require.True(t, ok)
	assert.Equal(t, "agent-42", claimsView.Subject)
	assert.True(t, claimsView.HasScope(GCPTokenScopeForSA("sa-99")))
	assert.False(t, claimsView.HasScope(GCPTokenScopeForSA("sa-other")))

	// Live read-after-set: HubSAEmail(), SAAssignCheckMode(), SAAssignChecker(), HubAgentDefaults().
	assert.Equal(t, "hub-b@proj.iam.gserviceaccount.com", deps.HubSAEmail())

	// Live read-after-set: GCSLink() (all six fields, including channel sharing and overrides).
	tr1 := &http.Transport{}
	tr2 := &http.Transport{}
	rl1 := NewGCPTokenRateLimiter(10, 10)
	rl2 := NewGCPTokenRateLimiter(20, 20)
	sem1 := make(chan struct{}, 2)
	sem2 := make(chan struct{}, 4)
	factoryCalled := 0
	fac1 := gcsSourceFactory(func(context.Context, string) (gcsObjectSource, func(), error) {
		factoryCalled = 1
		return nil, func() {}, nil
	})
	fac2 := gcsSourceFactory(func(context.Context, string) (gcsObjectSource, func(), error) {
		factoryCalled = 2
		return nil, func() {}, nil
	})
	srv.gcsLinkBaseTransport = tr1
	srv.gcsLinkRateLimiter = rl1
	srv.gcsLinkSem = sem1
	srv.gcsLinkSourceFactory = fac1
	srv.gcsLinkRequestDeadlineOverride = 5 * time.Second
	srv.gcsLinkEndpointOverride = "http://127.0.0.1:9001"

	rt1 := deps.GCSLink()
	assert.Same(t, tr1, rt1.BaseTransport)
	assert.Same(t, rl1, rt1.RateLimiter)
	require.NotNil(t, rt1.Sem)
	rt1.Sem <- struct{}{}
	assert.Len(t, sem1, 1, "GCSLink().Sem must share the underlying semaphore channel")
	<-sem1
	require.NotNil(t, rt1.SourceFactory)
	_, _, _ = rt1.SourceFactory(ctx, "sa@proj.iam.gserviceaccount.com")
	assert.Equal(t, 1, factoryCalled)
	assert.Equal(t, 5*time.Second, rt1.RequestDeadlineOverride)
	assert.Equal(t, "http://127.0.0.1:9001", rt1.EndpointOverride)

	srv.gcsLinkBaseTransport = tr2
	srv.gcsLinkRateLimiter = rl2
	srv.gcsLinkSem = sem2
	srv.gcsLinkSourceFactory = fac2
	srv.gcsLinkRequestDeadlineOverride = 12 * time.Second
	srv.gcsLinkEndpointOverride = "http://127.0.0.1:9002"

	rt2 := deps.GCSLink()
	assert.Same(t, tr2, rt2.BaseTransport)
	assert.Same(t, rl2, rt2.RateLimiter)
	assert.Equal(t, cap(sem2), cap(rt2.Sem))
	require.NotNil(t, rt2.SourceFactory)
	_, _, _ = rt2.SourceFactory(ctx, "sa@proj.iam.gserviceaccount.com")
	assert.Equal(t, 2, factoryCalled)
	assert.Equal(t, 12*time.Second, rt2.RequestDeadlineOverride)
	assert.Equal(t, "http://127.0.0.1:9002", rt2.EndpointOverride)

	srv.saAssignCheckMode = SAAssignCheckOff
	assert.Equal(t, SAAssignCheckOff, deps.SAAssignCheckMode())
	assert.NotNil(t, deps.SAAssignChecker())
	srv.saAssignCheckMode = SAAssignCheckEnforce
	assert.Equal(t, SAAssignCheckEnforce, deps.SAAssignCheckMode())
	assert.True(t, deps.SAAssignChecker() == nil, "enforce mode with token generator and unset saAssignChecker must return untyped nil")
	checker := store.NewDisabledCallerPermissionChecker()
	srv.saAssignChecker = checker
	assert.Equal(t, checker, deps.SAAssignChecker())

	srv.config.AgentDefaults.DefaultRuntimeBroker = "broker-a"
	assert.Equal(t, "broker-a", deps.HubAgentDefaults().DefaultRuntimeBroker)
	srv.config.AgentDefaults.DefaultRuntimeBroker = "broker-b"
	assert.Equal(t, "broker-b", deps.HubAgentDefaults().DefaultRuntimeBroker)

	// Live read-after-set: EmbeddedBrokerSnapshot() and WaitForEmbeddedBroker().
	assert.False(t, deps.EmbeddedBrokerSnapshot().Has("emb-1"))
	assert.False(t, deps.WaitForEmbeddedBroker(ctx).Has("emb-1"))
	srv.SetEmbeddedBrokerID("emb-1")
	snap := deps.EmbeddedBrokerSnapshot()
	assert.True(t, snap.Has("emb-1"))
	assert.False(t, snap.Has("other"))
	waited := deps.WaitForEmbeddedBroker(ctx)
	assert.True(t, waited.Has("emb-1"))
	assert.False(t, waited.Has("other"))
	assert.Equal(t, embeddedBrokerWaitTimeout, waited.WaitTimeout)
	srv.SetEmbeddedBrokerID("")
	assert.False(t, deps.EmbeddedBrokerSnapshot().Has("emb-1"))
	assert.False(t, deps.WaitForEmbeddedBroker(ctx).Has("emb-1"))

	// F4: zero allocations on gcpDeps getters and (*Server).gcpSvc().
	// (ExperimentEnabled delegates to Server.experimentEnabled ->
	// Server.experimentsSnapshot, which allocates an empty Overrides map when
	// operationalSettings is unset; all pure field/pointer/value forwarders
	// below must be strictly 0 allocs.)
	var (
		gotStore      store.Store
		gotAuthz      gcpAuthz
		gotCallers    hubdeps.Callers
		gotClassifier hubdeps.IdentityClassifier
		gotHubID      string
		gotAdmin      gcpclient.GCPServiceAccountAdmin
		gotTokenGen   gcpclient.GCPTokenGenerator
		gotMetrics    GCPTokenMetricsRecorder
		gotRL         *GCPTokenRateLimiter
		gotCfg        GCPConfig
		gotClaims     AgentClaimsView
		gotClaimsOK   bool
		gotAudit      GCPAuditSink
		gotActor      GCPAuditActor
		gotSAAudit    store.SAAssignmentAuditSink
		gotHubSA      string
		gotMode       string
		gotChecker    store.CallerPermissionChecker
		gotEmb        EmbeddedBrokerView
		gotWaitEmb    EmbeddedBrokerView
		gotDef        opsettings.AgentDefaultsSettings
		gotWI         *wiRoleMembersCache
		gotMap        *hubSAMappingViewCache
		gotGCSLink    GCSLinkRuntime
		gotSvc        gcpService
	)
	allocs := testing.AllocsPerRun(100, func() {
		gotStore = deps.Store()
		gotAuthz = deps.Authz()
		gotCallers = deps.Callers()
		gotClassifier = deps.Classifier()
		gotHubID = deps.HubID()
		gotAdmin = deps.IAMAdmin()
		gotTokenGen = deps.TokenGenerator()
		gotMetrics = deps.TokenMetrics()
		gotRL = deps.TokenRateLimiter()
		gotCfg = deps.Config()
		gotClaims, gotClaimsOK = deps.AgentClaims(agentCtx)
		gotAudit = deps.Audit()
		gotActor = deps.AuditActor(ctx)
		gotSAAudit = deps.SAAssignmentAudit()
		gotHubSA = deps.HubSAEmail()
		gotMode = deps.SAAssignCheckMode()
		gotChecker = deps.SAAssignChecker()
		gotEmb = deps.EmbeddedBrokerSnapshot()
		gotWaitEmb = deps.WaitForEmbeddedBroker(ctx)
		gotDef = deps.HubAgentDefaults()
		gotWI = deps.WIRoleMembers()
		gotMap = deps.HubSAMappingCache()
		gotGCSLink = deps.GCSLink()
		gotSvc = srv.gcpSvc()
	})
	assert.Equal(t, float64(0), allocs, "gcpDeps forwarders and gcpSvc() must be zero-alloc")
	_ = gotStore
	_ = gotAuthz
	_ = gotCallers
	_ = gotClassifier
	_ = gotHubID
	_ = gotAdmin
	_ = gotTokenGen
	_ = gotMetrics
	_ = gotRL
	_ = gotCfg
	_ = gotClaims
	_ = gotClaimsOK
	_ = gotAudit
	_ = gotActor
	_ = gotSAAudit
	_ = gotHubSA
	_ = gotMode
	_ = gotChecker
	_ = gotEmb
	_ = gotWaitEmb
	_ = gotDef
	_ = gotWI
	_ = gotMap
	_ = gotGCSLink
	_ = gotSvc
}

func TestGCPService_NilFailClosed(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/gcp-quota", nil)

	// Positive control: a properly configured server with a store returns 200 OK
	// with minting_configured=false when IAMAdmin is unset.
	ctrlSrv := &Server{
		store: &hubstorefakes.HookStore{},
		config: ServerConfig{
			GCPProjectID:         "ctrl-proj",
			GCPMintCapGlobal:     25,
			GCPMintCapPerProject: 5,
		},
	}
	wCtrl := httptest.NewRecorder()
	ctrlSrv.handleAdminGCPQuota(wCtrl, req)
	require.Equal(t, http.StatusOK, wCtrl.Code, "positive control must return 200 OK")

	var ctrlResp GCPQuotaResponse
	require.NoError(t, json.Unmarshal(wCtrl.Body.Bytes(), &ctrlResp))
	assert.False(t, ctrlResp.MintingConfigured)
	assert.Equal(t, "ctrl-proj", ctrlResp.GCPProjectID)
	assert.Equal(t, 25, ctrlResp.GlobalCap)
	assert.Equal(t, 5, ctrlResp.PerProjectCap)

	// Method-not-allowed check still holds for non-GET on initialized server.
	wMethod := httptest.NewRecorder()
	ctrlSrv.handleAdminGCPQuota(wMethod, httptest.NewRequest(http.MethodPost, "/api/v1/admin/gcp-quota", nil))
	assert.Equal(t, http.StatusMethodNotAllowed, wMethod.Code)

	// Nil receiver, nil deps, nil *Server, and uninitialized *Server (nil store)
	// must all fail closed with 503 Service Unavailable.
	nilDepsSvc := newGCPService(nil)
	var nilSrv *Server
	uninitSrv := &Server{}

	for _, tc := range []struct {
		name string
		call func(w http.ResponseWriter, r *http.Request)
	}{
		{
			name: "nil_receiver",
			call: func(w http.ResponseWriter, r *http.Request) {
				(*gcpService)(nil).HandleAdminGCPQuota(w, r)
			},
		},
		{
			name: "nil_deps",
			call: func(w http.ResponseWriter, r *http.Request) {
				nilDepsSvc.HandleAdminGCPQuota(w, r)
			},
		},
		{
			name: "nil_server_forwarder",
			call: func(w http.ResponseWriter, r *http.Request) {
				nilSrv.handleAdminGCPQuota(w, r)
			},
		},
		{
			name: "uninitialized_server_nil_store",
			call: func(w http.ResponseWriter, r *http.Request) {
				uninitSrv.handleAdminGCPQuota(w, r)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			tc.call(w, req)
			assert.Equal(t, http.StatusServiceUnavailable, w.Code, "expected fail-closed 503")
			var errResp ErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &errResp))
			assert.Equal(t, ErrCodeUnavailable, errResp.Error.Code)
		})
	}

	// P2a SA lifecycle/status methods must also fail closed on nil receiver /
	// nil deps / nil *Server.
	ctx := context.Background()
	sa := &store.GCPServiceAccount{ID: "sa-1", Email: "worker@proj.iam.gserviceaccount.com"}

	t.Run("p2a_reserved_and_resolve_fail_closed", func(t *testing.T) {
		_, _, _, err := (*gcpService)(nil).GcpServiceAccountEmailRefusal(ctx, sa.Email)
		require.Error(t, err)
		_, _, _, err = nilDepsSvc.GcpServiceAccountRefusal(ctx, sa)
		require.Error(t, err)
		_, err = (*gcpService)(nil).ScanReservedGCPServiceAccounts(ctx)
		require.Error(t, err)
		_, err = nilSrv.resolveGCPServiceAccountRef(ctx, "p1", "sa-1")
		require.Error(t, err)

		wHook := httptest.NewRecorder()
		assert.True(t, nilSrv.refuseReservedHookExecutionIdentity(wHook, ctx, "sa-1"))
		assert.Equal(t, http.StatusServiceUnavailable, wHook.Code)
	})

	t.Run("p2a_status_remove_assign_fail_closed", func(t *testing.T) {
		wStatus := httptest.NewRecorder()
		(*gcpService)(nil).GetGCPServiceAccountStatus(wStatus, req, "p1", "sa-1")
		assert.Equal(t, http.StatusServiceUnavailable, wStatus.Code)

		wRemove := httptest.NewRecorder()
		nilDepsSvc.RemoveGCPServiceAccount(wRemove, req, sa)
		assert.Equal(t, http.StatusServiceUnavailable, wRemove.Code)

		wAssign := httptest.NewRecorder()
		assert.False(t, (*gcpService)(nil).AuthorizeAssignStatus(wAssign, req, "p1"))
		assert.Equal(t, http.StatusServiceUnavailable, wAssign.Code)

		agents := (*gcpService)(nil).GcpServiceAccountAgents(ctx, "p1", "sa-1")
		assert.Empty(t, agents.Names)
		assert.Zero(t, agents.Count)
	})

	t.Run("p2c_default_identity_fail_closed", func(t *testing.T) {
		prof, saID := (*gcpService)(nil).ProjectProfileDefaultSA(ctx, "b1", &store.Project{ID: "p1"}, "dev")
		assert.Empty(t, prof)
		assert.Empty(t, saID)

		_, err := (*gcpService)(nil).ResolveDefaultSAAssignmentCore(ctx, req, "p1", "sa-1", SurfaceProjectDefault, gcp.DefaultTierProject)
		require.Error(t, err)
		_, err = nilDepsSvc.ResolveDefaultSAAssignmentCore(ctx, req, "p1", "sa-1", SurfaceProjectDefault, gcp.DefaultTierProject)
		require.Error(t, err)

		wResolve := httptest.NewRecorder()
		cfg, ok := (*gcpService)(nil).ResolveDefaultSAAssignment(ctx, wResolve, req, "p1", "sa-1", SurfaceProjectDefault, gcp.DefaultTierProject)
		assert.Nil(t, cfg)
		assert.False(t, ok)
		assert.Equal(t, http.StatusServiceUnavailable, wResolve.Code)

		allowed, p := (*gcpService)(nil).HubDefaultPassthroughAllowed(ctx, "b1", "p1", "a1", "dev")
		assert.False(t, allowed)
		assert.Empty(t, p)

		allowed, p = nilSrv.hubDefaultPassthroughAllowed(ctx, "b1", "p1", "a1", "dev")
		assert.False(t, allowed)
		assert.Empty(t, p)

		allowed, p = (*gcpService)(nil).ProjectDefaultPassthroughAllowed(ctx, req, "b1", "p1", "a1", "dev")
		assert.False(t, allowed)
		assert.Empty(t, p)

		allowed, p = nilSrv.projectDefaultPassthroughAllowed(ctx, req, "b1", "p1", "a1", "dev")
		assert.False(t, allowed)
		assert.Empty(t, p)

		allowed, p = (*gcpService)(nil).HubDefaultRuntimeAllowed(ctx, "b1", "dev", "a1", "p1")
		assert.False(t, allowed)
		assert.Empty(t, p)
	})

	t.Run("p2d_gcs_link_fail_closed", func(t *testing.T) {
		gcsReq := httptest.NewRequest(http.MethodGet, "/api/v1/gcs/object?message=00000000-0000-0000-0000-000000000001&bucket=my-bucket&object=file.txt", nil)
		for _, tc := range []struct {
			name string
			call func(w http.ResponseWriter, r *http.Request)
		}{
			{
				name: "nil_receiver",
				call: func(w http.ResponseWriter, r *http.Request) {
					(*gcpService)(nil).HandleGCSObject(w, r)
				},
			},
			{
				name: "nil_deps",
				call: func(w http.ResponseWriter, r *http.Request) {
					nilDepsSvc.HandleGCSObject(w, r)
				},
			},
			{
				name: "nil_server_forwarder",
				call: func(w http.ResponseWriter, r *http.Request) {
					nilSrv.handleGCSObject(w, r)
				},
			},
			{
				name: "uninitialized_server",
				call: func(w http.ResponseWriter, r *http.Request) {
					uninitSrv.handleGCSObject(w, r)
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				w := httptest.NewRecorder()
				tc.call(w, gcsReq)
				assert.Equal(t, http.StatusNotFound, w.Code)
				var errResp ErrorResponse
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &errResp))
				assert.Equal(t, ErrCodeNotFound, errResp.Error.Code)
				assert.Equal(t, gcsObjectNotFoundBody, errResp.Error.Message)
			})
		}

		assert.Nil(t, (*gcpService)(nil).ResolveSenderAgent(ctx, &store.Message{Sender: "agent:a", SenderID: "a1"}))
		assert.Nil(t, nilDepsSvc.ResolveSenderAgent(ctx, &store.Message{Sender: "agent:a", SenderID: "a1"}))

		gotSA, reason := (*gcpService)(nil).ResolveCurrentSA(ctx, &store.Agent{ID: "a1"})
		assert.Nil(t, gotSA)
		assert.Equal(t, GCSLinkReasonSALookupFailed, reason)

		gotSA, reason = nilDepsSvc.ResolveCurrentSA(ctx, &store.Agent{ID: "a1"})
		assert.Nil(t, gotSA)
		assert.Equal(t, GCSLinkReasonSALookupFailed, reason)

		_, rel, err := (*gcpService)(nil).GcsObjectSourceFor(ctx, "sa@proj.iam.gserviceaccount.com")
		require.ErrorIs(t, err, gcp.ErrGCSLinkNoTokenGenerator)
		rel()

		_, rel, err = nilDepsSvc.GcsObjectSourceFor(ctx, "sa@proj.iam.gserviceaccount.com")
		require.ErrorIs(t, err, gcp.ErrGCSLinkNoTokenGenerator)
		rel()
	})

	t.Run("p2b_handlers_and_mint_authority_fail_closed", func(t *testing.T) {
		agent := &store.Agent{ID: "agent-1", ProjectID: "p1"}
		gcpID := &store.GCPIdentityConfig{MetadataMode: store.GCPMetadataModeAssign, ServiceAccountID: sa.ID, ServiceAccountEmail: sa.Email}

		assert.False(t, (*gcpService)(nil).AuthorizeAgentGCPMint(ctx, agent, gcpID))
		assert.False(t, nilDepsSvc.AuthorizeAgentGCPMint(ctx, agent, gcpID))
		assert.False(t, (*gcpService)(nil).AuthorizeGCSLinkServiceAccountUse(ctx, agent, sa))
		assert.False(t, nilDepsSvc.AuthorizeGCSLinkServiceAccountUse(ctx, agent, sa))
		assert.False(t, (*gcpService)(nil).ParentSourceActAsAllows(ctx, Decision{Allowed: true}, agent.ID, sa, SurfaceAgentGCPTokenMint))
		_, err := (*gcpService)(nil).ParentSourceActAsPrincipal(ctx, ProvenancePrincipal{Kind: store.DelegationPrincipalUser, ID: "u1"})
		require.Error(t, err)
		_, err = (*gcpService)(nil).AdmissibleGCPServiceAccount(ctx, gcpID, "p1", "b1")
		require.Error(t, err)
		_, err = nilDepsSvc.AdmissibleGCPServiceAccount(ctx, gcpID, "p1", "b1")
		require.Error(t, err)

		postTokenReq := httptest.NewRequest(http.MethodPost, "/api/v1/agent/gcp-token", nil)
		wTok := httptest.NewRecorder()
		(*gcpService)(nil).HandleAgentGCPToken(wTok, postTokenReq)
		assert.Equal(t, http.StatusServiceUnavailable, wTok.Code)

		postIDTokReq := httptest.NewRequest(http.MethodPost, "/api/v1/agent/gcp-identity-token", nil)
		wIDTok := httptest.NewRecorder()
		nilDepsSvc.HandleAgentGCPIdentityToken(wIDTok, postIDTokReq)
		assert.Equal(t, http.StatusServiceUnavailable, wIDTok.Code)

		wList := httptest.NewRecorder()
		nilSrv.handleGCPServiceAccounts(wList, httptest.NewRequest(http.MethodGet, "/api/v1/gcp-service-accounts?scope=hub", nil))
		assert.Equal(t, http.StatusServiceUnavailable, wList.Code)

		wProj := httptest.NewRecorder()
		nilSrv.handleProjectGCPServiceAccounts(wProj, httptest.NewRequest(http.MethodGet, "/api/v1/projects/p1/gcp-service-accounts", nil), "p1")
		assert.Equal(t, http.StatusServiceUnavailable, wProj.Code)
	})
}

// TestSAAssignOutcome_ByteIdenticalToDenialWrite is the C5 golden test
// (r2-gcp-design.md §3.3.2 & §10) proving that SAAssignOutcome.Write produces
// byte-identical HTTP status code, headers, and JSON response body — and
// identical Error() text — to saAssignDenial.write across every denial kind
// and edge case.
func TestSAAssignOutcome_ByteIdenticalToDenialWrite(t *testing.T) {
	t.Run("nil_denial_is_allowed", func(t *testing.T) {
		out := saAssignOutcomeFromDenial(nil)
		assert.True(t, out.Allowed)
		assert.Empty(t, out.Error())
		assert.NoError(t, out.Unwrap())
		rec := httptest.NewRecorder()
		out.Write(rec)
		assert.Empty(t, rec.Body.Bytes())
	})

	t.Run("zero_value_outcome_fails_closed", func(t *testing.T) {
		var out SAAssignOutcome
		assert.False(t, out.Allowed)
		assert.Equal(t, "service-account assignment denied: insufficient permissions", out.Error())
		rec := httptest.NewRecorder()
		out.Write(rec)
		assert.Equal(t, http.StatusForbidden, rec.Code)
		var resp ErrorResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, ErrCodeIdentityAssignDenied, resp.Error.Code)
		assert.Equal(t, "Insufficient permissions", resp.Error.Message)
	})

	cases := []struct {
		name   string
		denial *saAssignDenial
	}{
		{
			name:   "unauthorized",
			denial: &saAssignDenial{kind: saAssignDenyUnauthorized},
		},
		{
			name:   "forbidden_default_empty_msg",
			denial: &saAssignDenial{kind: saAssignDenyForbidden},
		},
		{
			name:   "forbidden_custom_msg_hub_mode",
			denial: &saAssignDenial{kind: saAssignDenyForbidden, msg: saAssignHubModeDeniedMsg},
		},
		{
			name:   "forbidden_structured_empty_msg_empty_resource",
			denial: &saAssignDenial{kind: saAssignDenyForbiddenStructured},
		},
		{
			name: "forbidden_structured_with_resource_and_msg",
			denial: &saAssignDenial{
				kind:         saAssignDenyForbiddenStructured,
				msg:          "policy denied",
				resourceType: "gcp_service_account",
			},
		},
		{
			name: "forbidden_structured_ceiling_unrecorded",
			denial: &saAssignDenial{
				kind:         saAssignDenyForbiddenStructured,
				msg:          "delegation provenance unrecorded",
				resourceType: "gcp_service_account",
				cause:        DenyCauseCeilingUnrecorded,
			},
		},
		{
			name: "forbidden_structured_ceiling_orphaned",
			denial: &saAssignDenial{
				kind:         saAssignDenyForbiddenStructured,
				msg:          "delegation chain orphaned",
				resourceType: "gcp_service_account",
				cause:        DenyCauseCeilingOrphaned,
			},
		},
		{
			name: "validation_default_code",
			denial: &saAssignDenial{
				kind: saAssignDenyValidation,
				msg:  msgSANotAvailableInProject,
			},
		},
		{
			name: "validation_custom_code",
			denial: &saAssignDenial{
				kind: saAssignDenyValidation,
				code: ErrCodeIdentityNotVerified,
				msg:  "service account is not verified",
			},
		},
		{
			name: "validation_empty_msg",
			denial: &saAssignDenial{
				kind: saAssignDenyValidation,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recDenial := httptest.NewRecorder()
			tc.denial.write(recDenial)

			outcome := saAssignOutcomeFromDenial(tc.denial)
			require.False(t, outcome.Allowed)

			recOutcome := httptest.NewRecorder()
			outcome.Write(recOutcome)

			assert.Equal(t, recDenial.Code, recOutcome.Code, "HTTP status code must be identical")
			assert.Equal(t, recDenial.Header(), recOutcome.Header(), "HTTP headers must be identical")
			assert.Equal(t, recDenial.Body.Bytes(), recOutcome.Body.Bytes(), "JSON response bytes must be byte-identical")
			assert.Equal(t, tc.denial.Error(), outcome.Error(), "Error() text must be identical")

			var unwrapped *saAssignDenial
			require.True(t, errors.As(&outcome, &unwrapped), "errors.As must still unwrap *saAssignDenial")
			assert.Same(t, tc.denial, unwrapped)
		})
	}
}

// TestGCPDeps_SetUntrustedContentHeaders_MatchesDirectGolden is the C5 golden
// test (design §3.3.2 & §10) proving that SetUntrustedContentHeaders via
// gcpDeps emits byte-identical HTTP headers (including Content-Security-Policy
// / untrustedContentSandboxCSP, Permissions-Policy, and Referrer-Policy) as
// calling setUntrustedContentHeaders directly.
func TestGCPDeps_SetUntrustedContentHeaders_MatchesDirectGolden(t *testing.T) {
	direct := httptest.NewRecorder()
	setUntrustedContentHeaders(direct.Header(), untrustedContentSandboxCSP)

	var directBytes bytes.Buffer
	require.NoError(t, direct.Header().Write(&directBytes))
	require.NotEmpty(t, directBytes.Bytes())

	for _, tc := range []struct {
		name string
		deps gcpDeps
	}{
		{name: "non_nil_server", deps: gcpDeps{s: &Server{}}},
		{name: "nil_server", deps: gcpDeps{s: nil}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			viaDeps := httptest.NewRecorder()
			tc.deps.SetUntrustedContentHeaders(viaDeps)

			var depsBytes bytes.Buffer
			require.NoError(t, viaDeps.Header().Write(&depsBytes))

			assert.Equal(t, directBytes.Bytes(), depsBytes.Bytes(),
				"SetUntrustedContentHeaders via gcpDeps must be byte-identical to setUntrustedContentHeaders")
			assert.Equal(t, untrustedContentSandboxCSP, viaDeps.Header().Get("Content-Security-Policy"))
			assert.Equal(t, untrustedContentPermissionsPolicy, viaDeps.Header().Get("Permissions-Policy"))
			assert.Equal(t, "no-referrer", viaDeps.Header().Get("Referrer-Policy"))
			assert.Equal(t, direct.Header(), viaDeps.Header())
		})
	}
}

func TestGCPDefaultIdentityAnnotationKeysMatchRegistry(t *testing.T) {
	assert.Equal(t, projectSettingDefaultGCPIdentityMode, gcpAnnotationDefaultIdentityMode)
	assert.Equal(t, projectSettingDefaultGCPIdentitySAID, gcpAnnotationDefaultIdentitySAID)
	assert.Equal(t, projectSettingDefaultGCPIdentitySAIDByProfile, gcpAnnotationDefaultIdentitySAIDByProfile)
	assert.Equal(t, projectSettingDefaultGCPIdentitySAIDByBroker, gcpAnnotationDefaultIdentitySAIDByBroker)
}
