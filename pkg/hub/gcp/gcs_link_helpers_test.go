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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/storage"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/googleapi"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/gcpclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtest"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Golden untrusted-content header values matching pkg/hub/project_workspace_handlers.go
// and pinned on the live adapter in pkg/hub/deps_gcp_test.go.
const (
	gcsUntrustedContentSandboxCSP = "sandbox allow-scripts allow-popups allow-popups-to-escape-sandbox allow-downloads allow-modals; frame-ancestors 'none'"

	gcsUntrustedContentPermissionsPolicy = "accelerometer=(), gyroscope=(), magnetometer=(), " +
		"camera=(), microphone=(), geolocation=(), display-capture=(), " +
		"usb=(), serial=(), hid=(), bluetooth=(), payment=(), " +
		"publickey-credentials-get=(), publickey-credentials-create=(), clipboard-read=()"
)

const gcsExpected404Body = `{"error":{"code":"not_found","message":"Object not found"}}`

// goroutineLeakTolerance is added to a test's recorded baseline before
// requireNoGoroutineLeak compares against it.
const goroutineLeakTolerance = 1

// gcsAuditRecorder captures every GCSLinkFetchEvent for assertions and
// optionally writes structured log lines to a buffer (mirroring
// LogAuditLogger.LogGCSLinkFetchEvent) for tests asserting audit log output.
type gcsAuditRecorder struct {
	mu     sync.Mutex
	events []*GCSLinkFetchEvent
	log    *slog.Logger
}

var _ GCPAuditSink = (*gcsAuditRecorder)(nil)

func newGCSAuditRecorder() *gcsAuditRecorder {
	return &gcsAuditRecorder{}
}

func (r *gcsAuditRecorder) LogGCPTokenEvent(context.Context, *GCPTokenEvent) error { return nil }

func (r *gcsAuditRecorder) LogGCPServiceAccountEvent(context.Context, *GCPServiceAccountAuditEvent) error {
	return nil
}

func (r *gcsAuditRecorder) LogGCSLinkFetchEvent(_ context.Context, e *GCSLinkFetchEvent) error {
	r.mu.Lock()
	r.events = append(r.events, e)
	l := r.log
	r.mu.Unlock()
	if l != nil && e != nil {
		l.Info("gcs link fetch",
			"decision", e.Decision,
			"reason", string(e.Reason),
			"status", e.Status,
			"viewer_user_id", e.ViewerUserID,
			"message_id", e.MessageID,
			"conversation_id", e.ConversationID,
			"sender_agent_id", e.SenderAgentID,
			"sa_email", e.SAEmail,
			"bucket", e.Bucket,
			"object", e.Object,
			"bytes", e.Bytes,
			"generation", e.Generation,
			"duration_ms", e.DurationMS,
		)
	}
	return nil
}

func (r *gcsAuditRecorder) all() []*GCSLinkFetchEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*GCSLinkFetchEvent, len(r.events))
	copy(out, r.events)
	return out
}

// gcsFixture bundles a D5=C fakeDeps + Service with the gs:// link fakes wired
// in place of the real GCP token generator and storage client.
type gcsFixture struct {
	deps   *fakeDeps
	svc    *Service
	store  store.Store // unwrapped store for setup writes
	az     *authz.AuthzService
	gen    *fakeGCSTokenGenerator
	source *fakeGCSSource
	audit  *gcsAuditRecorder
}

func newGCSFixture(t *testing.T, opts ...hubtest.Option) *gcsFixture {
	t.Helper()
	return newGCSFixtureWithRawStore(t, opts...)
}

func newGCSFixtureWithRawStore(t *testing.T, opts ...hubtest.Option) *gcsFixture {
	t.Helper()
	deps := newTestDeps(t, opts...)
	// Unwrap HookStore (if installed via hubtest.WithStoreFault) so fixture
	// setup writes bypass armed fault hooks, matching testServerWithStoreFault.
	rawStore := deps.Store()
	if hs, ok := rawStore.(*hubstorefakes.HookStore); ok {
		rawStore = hs.Store
	}
	ensureGCSLinkRoles(t, rawStore)
	// Match pkg/hub.testServer: clear the backfill marker written by
	// OpenMigratedTestStore so agents seeded directly without delegation edges
	// are admitted unless a test explicitly calls gcsSetBackfillCompleted.
	_ = rawStore.DeleteHubSetting(context.Background(), "migration_delegation_edge_backfill_v1")

	az := authz.NewAuthzServiceWithSeams(
		deps.Store(),
		slog.Default(),
		authz.AuthzSeams{
			Classifier: nativeIdentityClassifier{},
			Attestor:   gcsTestAttestor{},
			Callers:    deps.Callers(),
			Identities: gcsAgentIdentities{},
		},
		authz.AuthzWiring{
			SAIAMCheckMode: deps.SAAssignCheckMode,
		},
	)
	deps.authz = az

	gen := &fakeGCSTokenGenerator{}
	source := newFakeGCSSource()
	audit := newGCSAuditRecorder()

	deps.tokenGenerator = gen
	deps.audit = audit
	deps.gcsLink = GCSLinkRuntime{
		BaseTransport: NewGCSLinkBaseTransport(),
		RateLimiter:   NewGCPTokenRateLimiter(float64(GcsLinkRateLimitPerMinute)/60.0, GcsLinkRateLimitPerMinute),
		Sem:           make(chan struct{}, GcsLinkGlobalConcurrency),
		SourceFactory: newFakeGCSSourceFactory(gen, source),
	}
	deps.setUntrustedContentHdrsFn = func(w http.ResponseWriter) {
		if w == nil {
			return
		}
		h := w.Header()
		h.Set("Content-Security-Policy", gcsUntrustedContentSandboxCSP)
		h.Set("Permissions-Policy", gcsUntrustedContentPermissionsPolicy)
		h.Set("Referrer-Policy", "no-referrer")
	}
	deps.canUserReadMessageFn = func(ctx context.Context, user principal.Identity, msg *store.Message) bool {
		return gcsCanUserReadMessage(ctx, deps.Store(), az, user, msg)
	}
	deps.agentStandingFn = func(ctx context.Context, agentID string) error {
		return gcsAgentStanding(ctx, deps.Store(), agentID)
	}

	svc := New(deps)
	return &gcsFixture{
		deps:   deps,
		svc:    &svc,
		store:  rawStore,
		az:     az,
		gen:    gen,
		source: source,
		audit:  audit,
	}
}

// ensureGCSLinkRoles updates the seeded project-member role in st to include
// gcp_service_account.assign (matching pkg/hub/seed.go) and ensures the
// hub-members group has the hub-member system role binding.
func ensureGCSLinkRoles(t testing.TB, st store.Store) {
	t.Helper()
	ctx := context.Background()
	if rd, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject); err == nil && rd != nil {
		hasAssign := false
		for _, p := range rd.Permissions {
			if p == "gcp_service_account.assign" {
				hasAssign = true
				break
			}
		}
		if !hasAssign {
			rd.Permissions = append(rd.Permissions, "gcp_service_account.assign")
			_, err := st.UpdateRoleDefinition(ctx, rd)
			require.NoError(t, err)
		}
	}
	if _, err := st.GetRoleDefinitionByName(ctx, store.SystemRoleHubMember, store.RoleScopeSystem); err != nil {
		rd, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
			ID:          api.NewUUID(),
			Name:        store.SystemRoleHubMember,
			ScopeType:   store.RoleScopeSystem,
			Permissions: []string{"gcp_service_account.read", "gcp_service_account.list"},
		})
		if err != nil && !errors.Is(err, store.ErrAlreadyExists) {
			require.NoError(t, err)
		}
		if rd != nil {
			if g, gErr := st.GetGroupBySlug(ctx, "hub-members"); gErr == nil && g != nil {
				_, rbErr := st.CreateRoleBinding(ctx, &store.RoleBinding{
					RoleDefinitionID: rd.ID,
					PrincipalType:    store.RoleBindingPrincipalGroup,
					PrincipalID:      g.ID,
					ScopeType:        store.RoleScopeSystem,
					CreatedBy:        "test",
				})
				if rbErr != nil && !errors.Is(rbErr, store.ErrAlreadyExists) {
					require.NoError(t, rbErr)
				}
			}
		}
	}
}

// gcsCanUserReadMessage mirrors production (*Server).canUserReadMessage using
// the real SQLite store and real *authz.AuthzService (without webChatStore,
// which is tested in pkg/hub/gcs_link_wiring_test.go).
func gcsCanUserReadMessage(ctx context.Context, st store.Store, az *authz.AuthzService, user principal.Identity, msg *store.Message) bool {
	if st == nil || user == nil || msg == nil || msg.ConversationID == "" {
		return false
	}
	conv, err := st.GetConversation(ctx, msg.ConversationID)
	if err != nil || conv == nil {
		return false
	}
	if conv.Kind == "direct" {
		kindA, idA, kindB, idB, parseErr := messages.ParseDMKey(conv.ExternalRef)
		if parseErr != nil {
			return false
		}
		uKind := user.Type()
		uID := user.ID()
		return (kindA == uKind && idA == uID) || (kindB == uKind && idB == uID)
	}
	if conv.ProjectID == nil || *conv.ProjectID == "" {
		participants, pErr := st.ListParticipants(ctx, conv.ID)
		if pErr != nil {
			return false
		}
		for _, p := range participants {
			if p.PrincipalKind == user.Type() && p.PrincipalID == user.ID() {
				return true
			}
		}
		return false
	}
	project, err := st.GetProject(ctx, *conv.ProjectID)
	if err != nil || project == nil || az == nil {
		return false
	}
	return az.CheckAccess(ctx, user, authz.ProjectResource(project), authzkernel.ActionRead).Allowed
}

// gcsAgentStanding mirrors production (*Server).agentStanding for GCS link
// sender-standing tests: fails closed if the agent is missing, has an active
// hold, or has a suspended/non-active creator root user.
func gcsAgentStanding(ctx context.Context, st store.Store, agentID string) error {
	if st == nil || agentID == "" {
		return errors.New("agent standing: missing store or agent ID")
	}
	agent, err := st.GetAgent(ctx, agentID)
	if err != nil || agent == nil {
		return fmt.Errorf("%w: agent_missing", authz.ErrAgentNotInStanding)
	}
	held, err := st.HasActiveAgentHold(ctx, agentID)
	if err != nil {
		return fmt.Errorf("agent standing: hold lookup: %w", err)
	}
	if held {
		return fmt.Errorf("%w: agent_held", authz.ErrAgentNotInStanding)
	}
	if agent.CreatedBy != "" {
		u, err := st.GetUser(ctx, agent.CreatedBy)
		if err != nil || u == nil {
			return fmt.Errorf("%w: root_missing", authz.ErrAgentNotInStanding)
		}
		if u.Status != "active" {
			return fmt.Errorf("%w: root_inactive", authz.ErrAgentNotInStanding)
		}
	}
	return nil
}

// gcsHandler returns an http.Handler serving /api/v1/gcs/object directly to
// f.svc, authenticating requests via the test caller identity in context.
func (f *gcsFixture) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/gcs/object" {
			f.svc.HandleGCSObject(w, r)
			return
		}
		http.NotFound(w, r)
	})
}

func (f *gcsFixture) doAsUser(t testing.TB, u *store.User, method, target string) *httptest.ResponseRecorder {
	t.Helper()
	req := f.deps.env.Request(method, target, nil, userIdentityFor(u))
	return hubtest.Serve(t, f.handler(), req)
}

func (f *gcsFixture) doAsIdentity(t testing.TB, id principal.Identity, method, target string) *httptest.ResponseRecorder {
	t.Helper()
	req := f.deps.env.Request(method, target, nil, id)
	return hubtest.Serve(t, f.handler(), req)
}

// gcsStoredAgentIdentity mirrors pkg/hub.storedAgentIdentity so
// AuthzService.DecideStoredAgentServiceAccountUse evaluates the stored sender
// with production fidelity (hub-attested ancestry, project ID, and ID).
type gcsStoredAgentIdentity struct {
	agent *store.Agent
}

var _ principal.AgentIdentity = (*gcsStoredAgentIdentity)(nil)

func (a *gcsStoredAgentIdentity) ID() string {
	if a == nil || a.agent == nil {
		return ""
	}
	return a.agent.ID
}
func (*gcsStoredAgentIdentity) Type() string { return "agent" }
func (a *gcsStoredAgentIdentity) ProjectID() string {
	if a == nil || a.agent == nil {
		return ""
	}
	return a.agent.ProjectID
}
func (*gcsStoredAgentIdentity) Scopes() []principal.AgentTokenScope     { return nil }
func (*gcsStoredAgentIdentity) HasScope(principal.AgentTokenScope) bool { return false }
func (a *gcsStoredAgentIdentity) Ancestry() []string {
	if a == nil || a.agent == nil {
		return nil
	}
	return a.agent.Ancestry
}
func (a *gcsStoredAgentIdentity) OriginUserID() string {
	if a == nil || a.agent == nil {
		return ""
	}
	return a.agent.CreatedBy
}
func (*gcsStoredAgentIdentity) TokenID() string { return "" }

type gcsAgentIdentities struct{}

var _ hubdeps.AgentIdentities = gcsAgentIdentities{}

func (gcsAgentIdentities) StoredAgent(a *store.Agent) principal.AgentIdentity {
	if a == nil {
		return nil
	}
	return &gcsStoredAgentIdentity{agent: a}
}

func (gcsAgentIdentities) AgentToken(subject, projectID string, ancestry []string, scopes []principal.AgentTokenScope) principal.AgentIdentity {
	return &fakeAgentIdentity{
		id:        subject,
		projectID: projectID,
		ancestry:  ancestry,
		scopes:    scopes,
	}
}

type gcsTestAttestor struct{}

var _ hubdeps.Attestor = gcsTestAttestor{}

func (gcsTestAttestor) AncestryIsHubAttested(id principal.Identity) bool {
	if id == nil {
		return false
	}
	switch id.(type) {
	case *gcsStoredAgentIdentity, *fakeAgentIdentity:
		return true
	default:
		return false
	}
}

// gcsTestProject creates a project and its members group in f.store.
func gcsTestProject(t *testing.T, f *gcsFixture, seed string) *store.Project {
	t.Helper()
	ctx := context.Background()
	p := &store.Project{ID: hubtestutil.TID(seed), Name: seed, Slug: seed}
	require.NoError(t, f.store.CreateProject(ctx, p))
	g := &store.Group{
		ID:        api.NewUUID(),
		Name:      "Project " + seed + " Members",
		Slug:      "project:" + seed + ":members",
		GroupType: store.GroupTypeExplicit,
		ProjectID: p.ID,
	}
	err := f.store.CreateGroup(ctx, g)
	if err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		require.NoError(t, err)
	}
	return p
}

func gcsTestUser(t *testing.T, s store.Store, seed string) *store.User {
	t.Helper()
	u := &store.User{ID: hubtestutil.TID(seed), Email: seed + "@test.com", DisplayName: seed, Role: store.UserRoleMember, Status: "active"}
	require.NoError(t, s.CreateUser(context.Background(), u))
	return u
}

func gcsStandingRootID(seed string) string {
	return hubtestutil.TID(seed + "-standing-root")
}

func gcsAssignerID(agent *store.Agent) string {
	return hubtestutil.TID(agent.Slug + "-assigner")
}

func gcsEnsureStandingRoot(t *testing.T, s store.Store, projectID, rootID string) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.GetUser(ctx, rootID); err != nil {
		require.NoError(t, s.CreateUser(ctx, &store.User{
			ID: rootID, Email: rootID + "@test.com", DisplayName: rootID, Role: store.UserRoleMember, Status: "active",
		}))
	}
	rd, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      rootID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        "test",
	})
	if err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		require.NoError(t, err)
	}
}

func gcsCreateDCUser(t *testing.T, s store.Store, userID, email, projectID, roleName string) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.GetUser(ctx, userID); err != nil {
		require.NoError(t, s.CreateUser(ctx, &store.User{
			ID: userID, Email: email, DisplayName: email, Role: "member", Status: "active",
		}))
	}
	rd, err := s.GetRoleDefinitionByName(ctx, roleName, store.RoleScopeProject)
	require.NoError(t, err, "role definition %q not found", roleName)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        "test",
	})
	if err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		require.NoError(t, err)
	}
}

func gcsSeedAssignment(t *testing.T, s store.Store, agent *store.Agent, delegatorID, saID string) *store.AgentServiceAccountAssignment {
	t.Helper()
	a := &store.AgentServiceAccountAssignment{
		AgentID:          agent.ID,
		ProjectID:        agent.ProjectID,
		ServiceAccountID: saID,
		Origin:           store.SAAssignmentOriginUpdate,
		AuthorityProvenance: store.AuthorityProvenance{
			ProvenanceVersion:    1,
			SourcePrincipalKind:  store.DelegationPrincipalUser,
			SourcePrincipalID:    delegatorID,
			SourceCredentialKind: store.SourceCredentialSession,
		},
		EffectCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
	}
	require.NoError(t, s.ReplaceAgentServiceAccountAssignment(context.Background(), a))
	return a
}

func gcsRecordAssignment(t *testing.T, s store.Store, agent *store.Agent, saID string) {
	t.Helper()
	assigner := gcsAssignerID(agent)
	if _, err := s.GetUser(context.Background(), assigner); err != nil {
		gcsCreateDCUser(t, s, assigner, agent.Slug+"-assigner@test.com", agent.ProjectID, store.ProjectRoleMember)
		ensureGCPHubMember(t, s, assigner)
	}
	gcsSeedAssignment(t, s, agent, assigner, saID)
}

func gcsTestAgent(t *testing.T, s store.Store, project *store.Project, seed string, gcpIdentity *store.GCPIdentityConfig) *store.Agent {
	t.Helper()
	root := gcsStandingRootID(seed)
	gcsEnsureStandingRoot(t, s, project.ID, root)
	a := &store.Agent{ID: hubtestutil.TID(seed), Slug: seed, Name: seed, ProjectID: project.ID, Phase: "running", CreatedBy: root}
	if gcpIdentity != nil {
		a.AppliedConfig = &store.AgentAppliedConfig{GCPIdentity: gcpIdentity}
	}
	require.NoError(t, s.CreateAgent(context.Background(), a))
	if gcpIdentity != nil && gcpIdentity.MetadataMode == store.GCPMetadataModeAssign && gcpIdentity.ServiceAccountID != "" {
		gcsRecordAssignment(t, s, a, gcpIdentity.ServiceAccountID)
	}
	return a
}

func gcsTestSA(t *testing.T, s store.Store, project *store.Project, seed, email string) *store.GCPServiceAccount {
	t.Helper()
	return gcsTestSAWith(t, s, project, seed, email, nil)
}

func gcsTestSAWith(t *testing.T, s store.Store, project *store.Project, seed, email string, adjust func(*store.GCPServiceAccount)) *store.GCPServiceAccount {
	t.Helper()
	sa := &store.GCPServiceAccount{
		ID: hubtestutil.TID(seed), Scope: store.ScopeProject, ScopeID: project.ID, Email: email,
		ProjectID: project.ID, CreatedAt: time.Now(),
		Verified: true, VerificationStatus: store.GCPVerificationVerified,
	}
	if adjust != nil {
		adjust(sa)
	}
	require.NoError(t, s.CreateGCPServiceAccount(context.Background(), sa))
	return sa
}

func gcsTestTopic(t *testing.T, s store.Store, project *store.Project, seed string) *store.Conversation {
	t.Helper()
	now := time.Now().UTC()
	conv := &store.Conversation{
		ID: hubtestutil.TID(seed), ProjectID: &project.ID, Kind: "group", Surface: "native",
		DisplayName: seed, DriftState: "active", LastActivityAt: now, CreatedAt: now,
	}
	require.NoError(t, s.CreateConversation(context.Background(), conv))
	return conv
}

func gcsTestDM(t *testing.T, s store.Store, seed, externalRef string) *store.Conversation {
	t.Helper()
	now := time.Now().UTC()
	conv := &store.Conversation{
		ID: hubtestutil.TID(seed), Kind: "direct", Surface: "native", ExternalRef: externalRef,
		DriftState: "active", LastActivityAt: now, CreatedAt: now,
	}
	require.NoError(t, s.CreateConversation(context.Background(), conv))
	return conv
}

type gcsMessageSpec struct {
	seed           string
	projectID      string
	sender         string
	senderID       string
	body           string
	agentID        string
	conversationID string
}

func gcsTestMessage(t *testing.T, s store.Store, spec gcsMessageSpec) *store.Message {
	t.Helper()
	msg := &store.Message{
		ID: hubtestutil.TID(spec.seed), ProjectID: spec.projectID, Sender: spec.sender, SenderID: spec.senderID,
		Recipient: "user:nobody", Msg: spec.body, Type: "instruction", AgentID: spec.agentID,
		ConversationID: spec.conversationID, CreatedAt: time.Now(),
	}
	require.NoError(t, s.CreateMessage(context.Background(), msg))
	return msg
}

func gcsRequestPath(messageID, bucket, object string) string {
	v := url.Values{"message": {messageID}, "bucket": {bucket}, "object": {object}}
	return "/api/v1/gcs/object?" + v.Encode()
}

func gcsAssignedIdentity(sa *store.GCPServiceAccount) *store.GCPIdentityConfig {
	return &store.GCPIdentityConfig{
		MetadataMode:        store.GCPMetadataModeAssign,
		ServiceAccountID:    sa.ID,
		ServiceAccountEmail: sa.Email,
	}
}

func gcsHappyPathFixture(t *testing.T, f *gcsFixture, seed, uri string) (viewer *store.User, msg *store.Message) {
	t.Helper()
	project := gcsTestProject(t, f, seed+"-project")
	sa := gcsTestSA(t, f.store, project, seed+"-sa-a", "sa-a-"+seed+"@test.iam.gserviceaccount.com")
	agent := gcsTestAgent(t, f.store, project, seed+"-agent", gcsAssignedIdentity(sa))
	conv := gcsTestTopic(t, f.store, project, seed+"-topic")
	msg = gcsTestMessage(t, f.store, gcsMessageSpec{
		seed: seed + "-msg", projectID: project.ID, sender: "agent:" + agent.Slug, senderID: agent.ID,
		body: "see " + uri, agentID: agent.ID, conversationID: conv.ID,
	})
	viewer = gcsTestUser(t, f.store, seed+"-viewer")
	hubtestutil.AddProjectMemberWithRole(t, f.store, project, viewer.ID, store.GroupMemberRoleMember)
	return viewer, msg
}

// --- Delegation / standing / decision-audit helpers for SA-use tests ---

func gcsCreateDelegatorWithoutAssign(t *testing.T, s store.Store, userID, email, projectID string) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: userID, Email: email, DisplayName: email, Role: "member", Status: "active",
	}))
	rd, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:        "sca-no-assign-" + userID,
		Description: "Project role without gcp_service_account.assign, for ceiling tests",
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"project.read"},
	})
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        "test",
	})
	require.NoError(t, err)
}

func gcsSetBackfillCompleted(t *testing.T, s store.Store) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.GetHubSetting(ctx, "migration_delegation_edge_backfill_v1"); err == nil {
		return
	}
	_, err := s.UpsertHubSetting(ctx, "migration_delegation_edge_backfill_v1",
		json.RawMessage(`{"schema_version":1,"completed":true}`), "migration", 0, "seeded")
	require.NoError(t, err, "failed to set backfill marker")
}

func gcsCreateDCEdge(t *testing.T, s store.Store, delegatorType, delegatorID, delegateType, delegateID, scopeType, scopeID, role string) {
	t.Helper()
	require.NoError(t, s.CreateDelegationEdge(context.Background(), &store.DelegationEdge{
		DelegatorType: delegatorType,
		DelegatorID:   delegatorID,
		DelegateType:  delegateType,
		DelegateID:    delegateID,
		ScopeType:     scopeType,
		ScopeID:       scopeID,
		Role:          role,
		Active:        true,
	}))
}

func gcsSeedRecordedDelegationEdge(t *testing.T, s store.Store, delegatorType, delegatorID, delegateType, delegateID, scopeType, scopeID, role string) {
	t.Helper()
	require.NoError(t, s.CreateDelegationEdge(context.Background(), &store.DelegationEdge{
		DelegatorType: delegatorType,
		DelegatorID:   delegatorID,
		DelegateType:  delegateType,
		DelegateID:    delegateID,
		ScopeType:     scopeType,
		ScopeID:       scopeID,
		Role:          role,
		Active:        true,
		AuthorityProvenance: store.AuthorityProvenance{
			ProvenanceVersion:    1,
			SourcePrincipalKind:  delegatorType,
			SourcePrincipalID:    delegatorID,
			SourceCredentialKind: store.SourceCredentialSession,
		},
		EffectCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
	}))
}

func gcsHoldAgentFor(t *testing.T, s store.Store, agentID, projectID, rootID string) {
	t.Helper()
	_, err := s.CreateAgentHolds(context.Background(), []*store.AgentHold{{
		AgentID: agentID, ProjectID: projectID, Cause: store.AgentHoldCauseOwnerAccessEnded,
		RootPrincipalType: store.AgentHoldRootUser, RootPrincipalID: rootID,
		Trigger: store.MembershipLossTriggerMemberRemove, ActorKind: "system", ActorID: "hub", CorrelationID: "test",
	}})
	require.NoError(t, err)
}

func gcsRequireUseDeniedWithCause(t *testing.T, d authz.Decision, cause authz.DenyCause) {
	t.Helper()
	require.False(t, d.Allowed, "the use decision allows: reason %q", d.Reason)
	require.Equal(t, authz.DeniedByDelegationCeiling, d.DeniedBy, "cause=%q reason=%q", d.DenyCause, d.Reason)
	require.Equal(t, cause, d.DenyCause, "reason %q", d.Reason)
}

type gcsRecordingDecisionAuditEmitter struct {
	mu      sync.Mutex
	records []*store.DecisionAuditRecord
}

var _ authz.DecisionAuditEmitter = (*gcsRecordingDecisionAuditEmitter)(nil)

func (e *gcsRecordingDecisionAuditEmitter) EmitDecisionAudit(_ context.Context, r *store.DecisionAuditRecord) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.records = append(e.records, r)
}

// --- Goroutine leak check helpers ---

func goroutineBaseline() int {
	n := runtime.NumGoroutine()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		m := runtime.NumGoroutine()
		if m >= n {
			break
		}
		n = m
	}
	return n
}

func requireNoGoroutineLeak(t *testing.T, before int) {
	t.Helper()
	require.Eventually(t, func() bool {
		return runtime.NumGoroutine() <= before+goroutineLeakTolerance
	}, 2*time.Second, 10*time.Millisecond,
		"goroutine count did not settle back within tolerance of the baseline (%d, +%d): a wait site may have leaked a goroutine", before, goroutineLeakTolerance)
}

// --- Fake GCS JSON server, token generators, and in-memory object source ---

type fakeGCSJSONServer struct {
	mu       sync.Mutex
	requests []*http.Request

	name            string
	size            int64
	generation      int64
	contentType     string
	contentEncoding string
	body            []byte

	denyMetadataStatus int
	denyMediaStatus    int

	metadataBlock chan struct{}
	mediaBlock    chan struct{}
}

func (f *fakeGCSJSONServer) lastAuthHeader() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) == 0 {
		return ""
	}
	return f.requests[len(f.requests)-1].Header.Get("Authorization")
}

func (f *fakeGCSJSONServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, r.Clone(context.Background()))
	f.mu.Unlock()

	writeGoogleAPIError := func(status int) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `{"error":{"code":%d,"message":"denied"}}`, status)
	}

	if idx := strings.Index(r.URL.Path, "/b/"); idx != -1 {
		rest := r.URL.Path[idx+len("/b/"):]
		if parts := strings.SplitN(rest, "/o/", 2); len(parts) == 2 {
			if f.metadataBlock != nil {
				<-f.metadataBlock
			}
			if f.denyMetadataStatus != 0 {
				writeGoogleAPIError(f.denyMetadataStatus)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, `{"name":%q,"size":"%d","generation":"%d","contentType":%q,"contentEncoding":%q}`,
				f.name, f.size, f.generation, f.contentType, f.contentEncoding)
			return
		}
	}

	if f.mediaBlock != nil {
		<-f.mediaBlock
	}
	if f.denyMediaStatus != 0 {
		writeGoogleAPIError(f.denyMediaStatus)
		return
	}
	if ig := r.Header.Get("x-goog-if-generation-match"); ig != "" {
		want, _ := strconv.ParseInt(ig, 10, 64)
		if want != f.generation {
			writeGoogleAPIError(http.StatusPreconditionFailed)
			return
		}
	}
	if f.contentEncoding != "" {
		w.Header().Set("Content-Encoding", f.contentEncoding)
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(f.body)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(f.body)
}

type fakeGCSMintCall struct {
	email  string
	scopes []string
}

type fakeGCSTokenGenerator struct {
	mu       sync.Mutex
	calls    []fakeGCSMintCall
	failMint bool
}

var _ gcpclient.GCPTokenGenerator = (*fakeGCSTokenGenerator)(nil)

func (f *fakeGCSTokenGenerator) GenerateAccessToken(_ context.Context, email string, scopes []string) (*gcpclient.GCPAccessToken, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fakeGCSMintCall{email: email, scopes: append([]string(nil), scopes...)})
	if f.failMint {
		return nil, errors.New("fake gcs token generator: forced mint failure")
	}
	return &gcpclient.GCPAccessToken{AccessToken: "fake-token-for-" + email, ExpiresIn: 3600, TokenType: "Bearer"}, nil
}

func (f *fakeGCSTokenGenerator) GenerateIDToken(context.Context, string, string) (*gcpclient.GCPIDToken, error) {
	return &gcpclient.GCPIDToken{Token: "fake-id-token"}, nil
}

func (f *fakeGCSTokenGenerator) VerifyImpersonation(context.Context, string) error { return nil }

func (f *fakeGCSTokenGenerator) ServiceAccountEmail() string {
	return "hub-sa@test-hub-project.iam.gserviceaccount.com"
}

func (f *fakeGCSTokenGenerator) mintCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeGCSTokenGenerator) lastCall() (fakeGCSMintCall, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		return fakeGCSMintCall{}, false
	}
	return f.calls[len(f.calls)-1], true
}

type fakeGCSStoredObject struct {
	attrs *storage.ObjectAttrs
	body  []byte
}

type fakeGCSSource struct {
	mu                     sync.Mutex
	objects                map[string]fakeGCSStoredObject
	attrsCalls             int
	openCalls              int
	attrsErr               error
	openErr                error
	attrsBlock             chan struct{}
	openRequiredGeneration *int64
	openStreamFailErr      error
}

func newFakeGCSSource() *fakeGCSSource {
	return &fakeGCSSource{objects: make(map[string]fakeGCSStoredObject)}
}

func newFakeGCSSourceFactory(gen gcpclient.GCPTokenGenerator, source *fakeGCSSource) GcsSourceFactory {
	return func(ctx context.Context, saEmail string) (GcsObjectSource, func(), error) {
		if _, err := gen.GenerateAccessToken(ctx, saEmail, []string{GcsLinkReadOnlyScope}); err != nil {
			return nil, func() {}, err
		}
		return source, func() {}, nil
	}
}

func gcsFakeObjectKey(bucket, object string) string { return bucket + "/" + object }

func (f *fakeGCSSource) putObject(bucket, object string, attrs *storage.ObjectAttrs, body []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[gcsFakeObjectKey(bucket, object)] = fakeGCSStoredObject{attrs: attrs, body: body}
}

func (f *fakeGCSSource) Attrs(_ context.Context, bucket, object string) (*storage.ObjectAttrs, error) {
	f.mu.Lock()
	f.attrsCalls++
	err := f.attrsErr
	block := f.attrsBlock
	obj, ok := f.objects[gcsFakeObjectKey(bucket, object)]
	f.mu.Unlock()

	if block != nil {
		<-block
	}
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, storage.ErrObjectNotExist
	}
	return obj.attrs, nil
}

func (f *fakeGCSSource) Open(_ context.Context, bucket, object string, generation int64) (io.ReadCloser, error) {
	f.mu.Lock()
	f.openCalls++
	err := f.openErr
	obj, ok := f.objects[gcsFakeObjectKey(bucket, object)]
	required := int64(0)
	if ok {
		required = obj.attrs.Generation
	}
	if f.openRequiredGeneration != nil {
		required = *f.openRequiredGeneration
	}
	f.mu.Unlock()

	if err != nil {
		return nil, err
	}
	if !ok || required != generation {
		return nil, &googleapi.Error{Code: http.StatusPreconditionFailed, Message: "generation mismatch"}
	}
	if f.openStreamFailErr != nil {
		return io.NopCloser(&failingAfterReader{r: bytes.NewReader(obj.body), err: f.openStreamFailErr}), nil
	}
	return io.NopCloser(bytes.NewReader(obj.body)), nil
}

func (f *fakeGCSSource) counts() (attrsCalls, openCalls int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.attrsCalls, f.openCalls
}

type failingAfterReader struct {
	r   io.Reader
	err error
}

func (f *failingAfterReader) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	if err == io.EOF {
		return n, f.err
	}
	return n, err
}
