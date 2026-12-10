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

package triggerhandlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz/authztest"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtest"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	triggithub "github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/github"
	trigjira "github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/jira"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone"
	_ "github.com/GoogleCloudPlatform/scion/pkg/systemone/provider/jevwire"
	systemoneruntime "github.com/GoogleCloudPlatform/scion/pkg/systemone/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
	"github.com/GoogleCloudPlatform/scion/pkg/triggertemplate"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	defaultTriggerTestListPageSize = 50
	maxTriggerTestJSONBodyBytes    = 1 << 20
)

// fakeDeps implements Deps for pkg/hub/triggerhandlers tests under D5=C rules:
//   - real migrated SQLite store via hubtest.New (hubtestutil.OpenMigratedTestStore);
//   - real *authz.AuthzService via authztest.RealDecider(st, logger);
//   - store faults via hubtest.WithStoreFault (hubstorefakes.HookStore as a named field,
//     never embedding store.Store);
//   - fail-closed defaults on unset hooks.
type fakeDeps struct {
	env   *hubtest.Env
	store store.Store // optional override for store-less unit tests (never embedded)
	authz *authztest.RealAuthzService

	experiments map[string]bool
	ruleEngine  *ruleengine.Engine
	trigRules   *triggerrule.Rules
	storage     storage.Storage
	events      TriggerEventPublisher
	logger      *slog.Logger
	nowFn       func() time.Time

	// Preset provider hooks (default to real github + jira catalogs/compilers).
	presetKinds       []string
	presetCatalogs    map[string]source.Presets
	compilePresetFn   func(ctx context.Context, kind, projectID, presetID string, fields map[string]any) (any, *TriggerPresetCompileErrorView, bool, error)
	resolveJiraHookFn func(ctx context.Context, projectID, presetID string, fields map[string]any) (map[string]any, *TriggerPresetCompileErrorView, error)
	compileJiraHookFn func(presetID string, fields map[string]any) (any, *TriggerPresetCompileErrorView)

	// Optional overrides for specific tests.
	readinessFn          func(ctx context.Context) firepayload.GitHubTriggersProjectReadiness
	ownerRepoFn          func(remote string) string
	isCandidateFn        func(installationID int64, proj *store.Project, repo string) bool
	applyRoutingFn       func(candidates []store.Project, routing map[string]store.GitHubTriggerRoute, repo string) ([]store.Project, []string, string, bool)
	authorizeSrcCreateFn func(w http.ResponseWriter, r *http.Request, sourceKind string, project *store.Project, reqSourceID string) (string, bool)
	ruleProposalsEnabled bool
}

var _ Deps = (*fakeDeps)(nil)

// newTestDeps constructs a D5=C fakeDeps backed by a real migrated SQLite store
// (via hubtest.New), a real *authz.AuthzService (via authztest.RealDecider),
// real trigger CEL rules, and real GitHub/Jira preset catalogs and compilers.
func newTestDeps(t testing.TB, opts ...hubtest.Option) *fakeDeps {
	t.Helper()
	registerTriggerTestSourceKinds(t)

	env := hubtest.New(t, opts...)

	d := &fakeDeps{
		env:         env,
		experiments: map[string]bool{},
		presetKinds: []string{store.TriggerSourceKindGitHub, store.TriggerSourceKindJira},
		presetCatalogs: map[string]source.Presets{
			store.TriggerSourceKindGitHub: &triggithub.PresetCatalog{},
			store.TriggerSourceKindJira:   &trigjira.PresetCatalog{},
		},
	}
	re, trRules := newTestTriggerRuleEngine(t, d.Store, func() bool {
		return d.ExperimentEnabled(experiments.SystemOne)
	})
	d.ruleEngine = re
	d.trigRules = trRules
	if env.Store != nil {
		seedTriggerTestRoles(t, env.Store)
		d.authz = authztest.RealDecider(env.Store, slog.Default())
	}
	return d
}

// registerTriggerTestSourceKinds registers the github and jira SourceKindPolicy
// entries in pkg/hub/trigger for the lifetime of t (mirroring
// pkg/hub/{github,jira}_source_registration.go init()).
func registerTriggerTestSourceKinds(t testing.TB) {
	t.Helper()
	trigger.RegisterTestSourceKind(t, store.TriggerSourceKindGitHub, trigger.SourceKindPolicy{
		DisplayName:             "GitHub",
		RequiredExperiments:     []string{experiments.Triggers, experiments.GitHubTriggers},
		RequiresAssociationAuth: true,
		AuthoringSupported:      true,
	})
	trigger.RegisterTestSourceKind(t, store.TriggerSourceKindJira, trigger.SourceKindPolicy{
		DisplayName:             "Jira",
		RequiredExperiments:     []string{experiments.Triggers, experiments.JiraIntegration, experiments.JiraTriggers},
		RequiresAssociationAuth: true,
		AuthoringSupported:      true,
	})
}

type testSystemOneStoreAdapter struct {
	storeFn func() store.Store
}

func (a testSystemOneStoreAdapter) AllowedInstances(ctx context.Context, projectID string) ([]string, error) {
	st := a.storeFn()
	if st == nil {
		return nil, errors.New("system_one: project store not configured")
	}
	allowed, err := st.GetProjectSystemOneInstances(ctx, projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return allowed, nil
}

func (a testSystemOneStoreAdapter) GetInstance(ctx context.Context, name string) (systemoneruntime.Instance, bool, error) {
	st := a.storeFn()
	if st == nil {
		return systemoneruntime.Instance{}, false, errors.New("system_one: instance store not configured")
	}
	inst, err := st.GetSystemOneInstanceByName(ctx, name)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return systemoneruntime.Instance{}, false, nil
		}
		return systemoneruntime.Instance{}, false, err
	}
	return systemoneruntime.Instance{
		Name:     inst.Name,
		Adapter:  inst.Adapter,
		Model:    inst.Model,
		Endpoint: inst.Endpoint,
		Enabled:  inst.Enabled,
	}, true, nil
}

func (a testSystemOneStoreAdapter) ListInstances(ctx context.Context) ([]systemoneruntime.Instance, error) {
	st := a.storeFn()
	if st == nil {
		return nil, errors.New("system_one: instance store not configured")
	}
	rows, err := st.ListSystemOneInstances(ctx, store.SystemOneInstanceFilter{}, store.ListOptions{})
	if err != nil {
		return nil, err
	}
	out := make([]systemoneruntime.Instance, 0, len(rows.Items))
	for i := range rows.Items {
		out = append(out, systemoneruntime.Instance{
			Name:     rows.Items[i].Name,
			Adapter:  rows.Items[i].Adapter,
			Model:    rows.Items[i].Model,
			Endpoint: rows.Items[i].Endpoint,
			Enabled:  rows.Items[i].Enabled,
		})
	}
	return out, nil
}

func newTestTriggerRuleEngine(t testing.TB, storeFn func() store.Store, systemOneEnabled func() bool) (*ruleengine.Engine, *triggerrule.Rules) {
	t.Helper()
	re := ruleengine.NewEngine()
	cd, err := ruleengine.NewCELDialect()
	require.NoError(t, err)
	require.NoError(t, re.Register(cd))
	if systemOneEnabled != nil {
		adapter := testSystemOneStoreAdapter{storeFn: storeFn}
		rt := systemoneruntime.New(systemoneruntime.Config{
			Instances:        adapter,
			ProjectAllowlist: adapter,
		})
		require.NoError(t, re.Register(systemone.NewDialect(systemone.DialectConfig{
			RuntimeFunc: func() *systemoneruntime.Runtime { return rt },
			Enabled:     systemOneEnabled,
		})))
	}
	celEng, err := celengine.New(
		triggerrule.Env(),
		triggerrule.Stage1Limits(),
		triggerrule.Stage1CacheConfig(),
	)
	require.NoError(t, err)
	require.NoError(t, cd.RegisterEnvironment(celEng))
	grants := []ruleengine.DialectGrant{ruleengine.Grant(ruleengine.DialectCEL)}
	if systemOneEnabled != nil {
		grants = append(grants, ruleengine.GrantIO(systemone.DialectName))
	}
	require.NoError(t, re.AllowConsumerDialects(triggerrule.ConsumerName, grants...))
	if systemOneEnabled != nil {
		require.NoError(t, systemone.RegisterConsumerEnvironment(
			re,
			triggerrule.ConsumerName,
			trigger.SystemOneContentEnv(),
		))
	}
	trRules, err := triggerrule.New(re)
	require.NoError(t, err)
	return re, trRules
}

func newBareTestRuleEngine(t testing.TB) *ruleengine.Engine {
	t.Helper()
	re := ruleengine.NewEngine()
	cd, err := ruleengine.NewCELDialect()
	require.NoError(t, err)
	require.NoError(t, re.Register(cd))
	return re
}

func (d *fakeDeps) Store() store.Store {
	if d == nil {
		return nil
	}
	if d.env != nil && d.env.Store != nil {
		return d.env.Store
	}
	return d.store
}

type triggerTestAuthz struct {
	real *authztest.RealAuthzService
}

func (a triggerTestAuthz) CheckAccess(ctx context.Context, identity principal.Identity, resource authzkernel.Resource, action authzkernel.Action) authz.Decision {
	if ag, ok := identity.(*fakeAgentIdentity); ok && ag != nil {
		if resource.Type == "project" && action == authzkernel.ActionRead {
			if ag.ProjectID() == resource.ID && ag.HasScope(principal.ScopeProjectRead) {
				return authz.Decision{Allowed: true, Reason: "same-project agent with project:read"}
			}
			return authz.Decision{Allowed: false, Reason: "agent lacks project:read on target project"}
		}
	}
	return a.real.CheckAccess(ctx, identity, resource, action)
}

func (a triggerTestAuthz) ComputeCapabilities(ctx context.Context, identity principal.Identity, resource authzkernel.Resource) *authz.Capabilities {
	return a.real.ComputeCapabilities(ctx, identity, resource)
}

func (a triggerTestAuthz) ComputeScopeCapabilities(ctx context.Context, identity principal.Identity, scopeType, scopeID, resourceType string) *authz.Capabilities {
	return a.real.ComputeScopeCapabilities(ctx, identity, scopeType, scopeID, resourceType)
}

func (d *fakeDeps) Authz() TriggerAuthz {
	if d == nil || d.authz == nil {
		return nil
	}
	return triggerTestAuthz{real: d.authz}
}

func (d *fakeDeps) Callers() hubdeps.Callers {
	if d != nil && d.env != nil && d.env.Callers != nil {
		return d.env.Callers
	}
	return &hubtest.FakeCallers{}
}

func (d *fakeDeps) Storage() storage.Storage {
	if d == nil {
		return nil
	}
	return d.storage
}

func (d *fakeDeps) ExperimentEnabled(name string) bool {
	if d == nil || d.experiments == nil {
		return false
	}
	return d.experiments[name]
}

func (d *fakeDeps) setGitHubTriggersExperiment(on bool) {
	if d.experiments == nil {
		d.experiments = map[string]bool{}
	}
	d.experiments[experiments.Triggers] = on
	d.experiments[experiments.GitHubTriggers] = on
}

func (d *fakeDeps) setJiraTriggersExperiments(githubOn, jiraOn bool) {
	if d.experiments == nil {
		d.experiments = map[string]bool{}
	}
	d.experiments[experiments.Triggers] = githubOn || jiraOn
	d.experiments[experiments.GitHubTriggers] = githubOn
	d.experiments[experiments.JiraIntegration] = jiraOn
	d.experiments[experiments.JiraTriggers] = jiraOn
}

func (d *fakeDeps) ListOptionsFromQuery(query url.Values) store.ListOptions {
	limit := defaultTriggerTestListPageSize
	if parsed, err := strconv.Atoi(query.Get("limit")); err == nil && parsed > 0 {
		limit = parsed
	}
	return store.ListOptions{
		Limit:  limit,
		Cursor: query.Get("cursor"),
	}
}

func (d *fakeDeps) RefuseVisitor(w http.ResponseWriter, identity principal.Identity) bool {
	if identity != nil && identity.Type() == "visitor" {
		if w != nil {
			apierr.Forbidden(w)
		}
		return true
	}
	return false
}

func (d *fakeDeps) SourceKindPolicyEnabled(_ context.Context, policy trigger.SourceKindPolicy) bool {
	if d == nil {
		return false
	}
	return policy.CheckExperiments(d.ExperimentEnabled)
}

func (d *fakeDeps) RegisteredTriggerSourcePresetKinds() []string {
	if d == nil {
		return nil
	}
	return d.presetKinds
}

func (d *fakeDeps) LookupTriggerPresetCatalog(kind string) source.Presets {
	if d == nil || d.presetCatalogs == nil {
		return nil
	}
	return d.presetCatalogs[kind]
}

func (d *fakeDeps) CompileTriggerPreset(ctx context.Context, kind, projectID, presetID string, fields map[string]any) (any, *TriggerPresetCompileErrorView, bool, error) {
	if d == nil {
		return nil, nil, false, nil
	}
	if d.compilePresetFn != nil {
		return d.compilePresetFn(ctx, kind, projectID, presetID, fields)
	}
	switch kind {
	case store.TriggerSourceKindGitHub:
		compiled, err := triggithub.CompilePreset(triggithub.CompilePresetRequest{
			Preset: presetID,
			Fields: fields,
		})
		if err != nil {
			var cErr *triggithub.PresetCompileError
			if errors.As(err, &cErr) {
				return nil, convertGitHubCompileErr(cErr), true, nil
			}
			return nil, &TriggerPresetCompileErrorView{Message: "preset compilation failed"}, true, nil
		}
		return compiled, nil, true, nil

	case store.TriggerSourceKindJira:
		resolved := fields
		if projectID != "" {
			var cErr *TriggerPresetCompileErrorView
			var rErr error
			if d.resolveJiraHookFn != nil {
				resolved, cErr, rErr = d.resolveJiraHookFn(ctx, projectID, presetID, fields)
			} else {
				resolved, cErr, rErr = d.defaultResolveJiraPresetFields(ctx, projectID, presetID, fields)
			}
			if rErr != nil {
				return nil, nil, true, rErr
			}
			if cErr != nil {
				return nil, cErr, true, nil
			}
		}
		if d.compileJiraHookFn != nil {
			compiled, cErr := d.compileJiraHookFn(presetID, resolved)
			return compiled, cErr, true, nil
		}
		compiled, err := trigjira.CompilePreset(trigjira.CompilePresetRequest{
			Preset: presetID,
			Fields: resolved,
		})
		if err != nil {
			var cErr *trigjira.PresetCompileError
			if errors.As(err, &cErr) {
				return nil, convertJiraCompileErr(cErr), true, nil
			}
			return nil, &TriggerPresetCompileErrorView{Message: "preset compilation failed"}, true, nil
		}
		return compiled, nil, true, nil

	default:
		return nil, nil, false, nil
	}
}

func convertGitHubCompileErr(cErr *triggithub.PresetCompileError) *TriggerPresetCompileErrorView {
	fields := make([]TriggerPresetFieldErrorView, len(cErr.Fields))
	for i, f := range cErr.Fields {
		fields[i] = TriggerPresetFieldErrorView{Field: f.Field, Code: f.Code, Message: f.Message}
	}
	return &TriggerPresetCompileErrorView{Message: cErr.Message, Fields: fields}
}

func convertJiraCompileErr(cErr *trigjira.PresetCompileError) *TriggerPresetCompileErrorView {
	fields := make([]TriggerPresetFieldErrorView, len(cErr.Fields))
	for i, f := range cErr.Fields {
		fields[i] = TriggerPresetFieldErrorView{Field: f.Field, Code: f.Code, Message: f.Message}
	}
	return &TriggerPresetCompileErrorView{Message: cErr.Message, Fields: fields}
}

func (d *fakeDeps) defaultResolveJiraPresetFields(ctx context.Context, projectID, presetID string, fields map[string]any) (map[string]any, *TriggerPresetCompileErrorView, error) {
	if presetID != trigjira.PresetASAMentioned || projectID == "" {
		return fields, nil, nil
	}
	if fields != nil {
		if raw, exists := fields["account_id"]; exists && raw != nil {
			if s, isStr := raw.(string); !isStr || strings.TrimSpace(s) != "" {
				return fields, nil, nil
			}
		}
	}
	accountErr := func(code, msg string) (map[string]any, *TriggerPresetCompileErrorView, error) {
		return nil, &TriggerPresetCompileErrorView{
			Message: "preset field validation failed",
			Fields:  []TriggerPresetFieldErrorView{{Field: "account_id", Code: code, Message: msg}},
		}, nil
	}
	st := d.Store()
	if st == nil {
		return nil, nil, errors.New("store unavailable")
	}
	link, err := st.GetJiraProjectLink(ctx, projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return accountErr("jira_not_linked", "project is not linked to a Jira service account")
		}
		return nil, nil, err
	}
	if link == nil || !link.TriggersEnabled || link.ServiceAccountID == "" {
		return accountErr("jira_not_linked", "project Jira triggers are not enabled")
	}
	asa, err := st.GetJiraServiceAccount(ctx, link.ServiceAccountID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return accountErr("jira_not_linked", "linked Jira service account not found")
		}
		return nil, nil, err
	}
	if asa == nil || strings.TrimSpace(asa.AccountID) == "" {
		return accountErr("jira_not_linked", "linked Jira service account has no account_id")
	}
	out := make(map[string]any, len(fields)+1)
	for k, v := range fields {
		out[k] = v
	}
	out["account_id"] = asa.AccountID
	return out, nil, nil
}

// --- Authz helpers matching pkg/hub/trigger_authz.go backed by real authz.AuthzService ---

func triggerRes(projectID string) authzkernel.Resource {
	return authzkernel.Resource{
		Type:       "trigger",
		ParentType: "project",
		ParentID:   projectID,
	}
}

func webhookEndpointRes(projectID string) authzkernel.Resource {
	return authzkernel.Resource{
		Type:       "webhook_endpoint",
		ParentType: "project",
		ParentID:   projectID,
	}
}

func (d *fakeDeps) decideUser(ctx context.Context, userIdent principal.UserIdentity, res authzkernel.Resource, action authzkernel.Action, permID string) authz.Decision {
	if d == nil || d.authz == nil {
		return authz.Decision{Allowed: false, Reason: "authorization service is uninitialized"}
	}
	return d.authz.Decide(ctx, authz.AuthzRequest{
		Principal:  authz.ClassifyPrincipal(userIdent, nil),
		Credential: authz.ClassifyCredential(userIdent, nil),
		Resource:   res,
		Action:     action,
		Permission: permID,
	})
}

func (d *fakeDeps) agentHoldsRow(identity principal.Identity, attr store.InitiatorAttribution) bool {
	init := d.ScheduledInitiator(attr)
	return !init.LegacyUnknown && init.PrincipalKind == store.DelegationPrincipalAgent && init.PrincipalID != "" && init.PrincipalID == identity.ID()
}

func (d *fakeDeps) AuthorizeTriggerAccess(w http.ResponseWriter, r *http.Request, projectID string, action authzkernel.Action) bool {
	return d.authorizeTriggerRowInternal(w, r, projectID, action, nil, false)
}

func (d *fakeDeps) AuthorizeTriggerRow(w http.ResponseWriter, r *http.Request, projectID string, action authzkernel.Action, tr *store.Trigger) bool {
	return d.authorizeTriggerRowInternal(w, r, projectID, action, tr, false)
}

func (d *fakeDeps) AuthorizeTriggerEditRow(w http.ResponseWriter, r *http.Request, projectID string, action authzkernel.Action, tr *store.Trigger) bool {
	return d.authorizeTriggerRowInternal(w, r, projectID, action, tr, true)
}

func (d *fakeDeps) AuthorizeTriggerTargetRead(w http.ResponseWriter, r *http.Request, projectID string, tr *store.Trigger) bool {
	return d.authorizeTriggerRowInternal(w, r, projectID, authzkernel.ActionRead, tr, false)
}

func (d *fakeDeps) authorizeTriggerRowInternal(w http.ResponseWriter, r *http.Request, projectID string, action authzkernel.Action, tr *store.Trigger, edit bool) bool {
	identity := d.Callers().Identity(r.Context())
	if principal.IsNilIdentity(identity) {
		apierr.Unauthorized(w)
		return false
	}
	if tr != nil && identity.Type() != "agent" {
		return true
	}
	switch identity.Type() {
	case "agent":
		ag, ok := identity.(principal.AgentIdentity)
		if !ok || ag.ProjectID() != projectID {
			apierr.Forbidden(w)
			return false
		}
		if tr == nil || action == authzkernel.ActionCreate {
			return true
		}
		if edit {
			apierr.Forbidden(w)
			return false
		}
		if !d.agentHoldsRow(identity, tr.InitiatorAttribution) {
			apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden,
				"Trigger is not visible to this agent (agent callers can only access triggers they hold)", nil)
			return false
		}
		return true
	case "user", "dev", "federated_user":
		userIdent, ok := identity.(principal.UserIdentity)
		if !ok {
			apierr.Forbidden(w)
			return false
		}
		dec := d.decideUser(r.Context(), userIdent, triggerRes(projectID), action, "trigger."+string(action))
		if !dec.Allowed {
			apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden,
				"You don't have permission to access triggers in this project", nil)
			return false
		}
		return true
	default:
		apierr.Forbidden(w)
		return false
	}
}

func (d *fakeDeps) TriggerAccessDecision(ctx context.Context, projectID string, action authzkernel.Action, tr *store.Trigger) bool {
	identity := d.Callers().Identity(ctx)
	if principal.IsNilIdentity(identity) {
		return false
	}
	switch identity.Type() {
	case "agent":
		ag, ok := identity.(principal.AgentIdentity)
		if !ok || ag.ProjectID() != projectID {
			return false
		}
		if tr == nil || action == authzkernel.ActionCreate {
			return true
		}
		return d.agentHoldsRow(identity, tr.InitiatorAttribution)
	case "user", "dev", "federated_user":
		userIdent, ok := identity.(principal.UserIdentity)
		if !ok {
			return false
		}
		return d.decideUser(ctx, userIdent, triggerRes(projectID), action, "trigger."+string(action)).Allowed
	default:
		return false
	}
}

func (d *fakeDeps) WebhookEndpointAccessDecision(ctx context.Context, projectID string, action authzkernel.Action, ep *store.WebhookEndpoint) bool {
	identity := d.Callers().Identity(ctx)
	if principal.IsNilIdentity(identity) {
		return false
	}
	switch identity.Type() {
	case "agent":
		if ep == nil || action == authzkernel.ActionCreate {
			return true
		}
		if ep.OwnerPrincipalKind == store.DelegationPrincipalAgent && ep.OwnerPrincipalID != "" && ep.OwnerPrincipalID == identity.ID() {
			return true
		}
		if ep.BoundAgentID != "" && ep.BoundAgentID == identity.ID() && action == authzkernel.ActionRead {
			return true
		}
		return false
	case "user", "dev", "federated_user":
		userIdent, ok := identity.(principal.UserIdentity)
		if !ok {
			return false
		}
		return d.decideUser(ctx, userIdent, webhookEndpointRes(projectID), action, "webhook_endpoint."+string(action)).Allowed
	default:
		return false
	}
}

func (d *fakeDeps) triggerEventAccessInternal(ctx context.Context, projectID string, action authzkernel.Action, ev *store.TriggerEvent) (allowed, notVisibleToAgent, wrongProject, byPolicy bool, storeErr error) {
	identity := d.Callers().Identity(ctx)
	if principal.IsNilIdentity(identity) {
		return false, false, false, false, nil
	}
	switch identity.Type() {
	case "agent":
		if action != authzkernel.ActionList && action != authzkernel.ActionRead {
			return false, false, false, false, nil
		}
		if ev == nil {
			return true, false, false, false, nil
		}
		if ev.ProjectID != projectID {
			return false, true, false, false, nil
		}
		if ev.SourceKind == store.TriggerSourceKindWebhook && ev.SourceID != "" {
			ep, err := d.Store().GetWebhookEndpoint(ctx, ev.SourceID)
			if err != nil && !errors.Is(err, store.ErrNotFound) && !errors.Is(err, store.ErrInvalidInput) {
				return false, false, false, false, err
			}
			if err == nil && ep != nil && ep.ProjectID == projectID {
				if d.WebhookEndpointAccessDecision(ctx, projectID, authzkernel.ActionRead, ep) {
					return true, false, false, false, nil
				}
			}
		}
		fired, err := d.Store().AgentHasFiredTriggerForEvent(ctx, ev.ID, identity.ID())
		if err != nil && !errors.Is(err, store.ErrInvalidInput) {
			return false, false, false, false, err
		}
		if fired {
			return true, false, false, false, nil
		}
		dispatched, err := d.Store().EventHasTriggerFireForResultRef(ctx, ev.ID, identity.ID())
		if err != nil && !errors.Is(err, store.ErrInvalidInput) {
			return false, false, false, false, err
		}
		if dispatched {
			return true, false, false, false, nil
		}
		return false, true, false, false, nil

	case "user", "dev", "federated_user":
		userIdent, ok := identity.(principal.UserIdentity)
		if !ok {
			return false, false, false, false, nil
		}
		dec := d.decideUser(ctx, userIdent, triggerRes(projectID), action, "trigger."+string(action))
		if !dec.Allowed {
			return false, false, false, true, nil
		}
		if ev != nil && ev.ProjectID != projectID {
			return false, false, true, false, nil
		}
		return true, false, false, false, nil

	default:
		return false, false, false, false, nil
	}
}

func (d *fakeDeps) AuthorizeTriggerEventAccess(w http.ResponseWriter, r *http.Request, projectID string, action authzkernel.Action) bool {
	return d.AuthorizeTriggerEventRow(w, r, projectID, action, nil)
}

func (d *fakeDeps) AuthorizeTriggerEventRow(w http.ResponseWriter, r *http.Request, projectID string, action authzkernel.Action, ev *store.TriggerEvent) bool {
	identity := d.Callers().Identity(r.Context())
	if principal.IsNilIdentity(identity) {
		apierr.Unauthorized(w)
		return false
	}
	if ev != nil && ev.ProjectID != projectID {
		apierr.NotFound(w, "Trigger event")
		return false
	}
	if ev != nil && identity.Type() != "agent" {
		return true
	}
	allowed, notVisibleToAgent, wrongProject, byPolicy, storeErr := d.triggerEventAccessInternal(r.Context(), projectID, action, ev)
	if allowed {
		return true
	}
	if storeErr != nil {
		apierr.InternalError(w)
		return false
	}
	if notVisibleToAgent || wrongProject {
		apierr.NotFound(w, "Trigger event")
	} else if byPolicy {
		apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden,
			"You don't have permission to access triggers in this project", nil)
	} else {
		apierr.Forbidden(w)
	}
	return false
}

func (d *fakeDeps) TriggerEventAccessDecision(ctx context.Context, projectID string, action authzkernel.Action, ev *store.TriggerEvent) bool {
	allowed, _, _, _, _ := d.triggerEventAccessInternal(ctx, projectID, action, ev)
	return allowed
}

func (d *fakeDeps) NewTriggerRevealer(_ context.Context) TriggerRevealer {
	return NoOpTriggerRevealer{}
}

func (d *fakeDeps) Logger() *slog.Logger {
	if d != nil && d.logger != nil {
		return d.logger
	}
	return slog.Default()
}

func (d *fakeDeps) ScheduledInitiator(attr store.InitiatorAttribution) firepayload.ScheduledInitiator {
	if attr.InitiatorPrincipalKind == "" || attr.InitiatorPrincipalID == "" {
		return firepayload.ScheduledInitiator{
			CredentialKind: store.InitiatorCredentialKindLegacyUnknown,
			LegacyUnknown:  true,
		}
	}
	return firepayload.ScheduledInitiator{
		PrincipalKind:  attr.InitiatorPrincipalKind,
		PrincipalID:    attr.InitiatorPrincipalID,
		CredentialKind: attr.InitiatorCredentialKind,
	}
}

func (d *fakeDeps) TriggerRules() *triggerrule.Rules {
	if d == nil {
		return nil
	}
	return d.trigRules
}

func (d *fakeDeps) RuleEngine() *ruleengine.Engine {
	if d == nil {
		return nil
	}
	return d.ruleEngine
}

func (d *fakeDeps) RuleProposalsEnabled() bool {
	if d == nil {
		return false
	}
	return d.ruleProposalsEnabled
}

func (d *fakeDeps) AgentHoldsDirectRuleAuthoring(context.Context, string, string) bool {
	return false
}

func (d *fakeDeps) ReattributeInitiator(ctx context.Context, prev store.InitiatorAttribution) store.InitiatorAttribution {
	next := d.NewInitiatorAttribution(ctx)
	next.AuthorizationRevision = prev.AuthorizationRevision + 1
	return next
}

func (d *fakeDeps) AgentAuthoringFlip(http.ResponseWriter, *http.Request, AgentAuthoringFlipRequest) AgentAuthoringFlipOutcome {
	return AgentAuthoringFlipContinue
}

// --- P2b methods ---

func (d *fakeDeps) BuildDispatchTemplateVars(hubfire.FireRequest, string, string, string) triggertemplate.Vars {
	return nil
}

func (d *fakeDeps) BuildDispatchFrameContext(string, string, string, string, bool) triggertemplate.FrameContext {
	return triggertemplate.FrameContext{}
}

func (d *fakeDeps) BuildGitHubCommentTemplateVars(*hubfire.FireEvent, *store.Project) triggertemplate.Vars {
	return nil
}

func (d *fakeDeps) ResolveEffectiveDispatchGitHubToken(stored, sourceKind string) string {
	return NoOpTriggerRevealer{}.ResolveEffectiveDispatchGitHubToken(stored, sourceKind)
}

func (d *fakeDeps) ResolveEffectiveDispatchRole(_ *store.Project, payload firepayload.DispatchAgentEventPayload, _ string) (string, string, string) {
	return payload.AgentRole, payload.AgentRole, payload.AgentRoleSource
}

func (d *fakeDeps) HasProjectGitHubMintInstallation(*store.Project) bool { return false }
func (d *fakeDeps) SetTriggerSimulateAuditSink(trigger.SimulateAuditSink) {
}
func (d *fakeDeps) TriggerSimulateAudit() trigger.SimulateAuditSink {
	return trigger.NewSlogAuditSink(trigger.SlogAuditConfig{})
}
func (d *fakeDeps) SetTriggerSimulateRateWindow(time.Duration)    {}
func (d *fakeDeps) AllowTriggerSimulate(string) bool              { return true }
func (d *fakeDeps) TriggerPreFireRefuser() trigger.PreFireRefuser { return nil }
func (d *fakeDeps) AuthorizeEventSource(context.Context, *store.TriggerEvent) (bool, error) {
	return false, errors.New("not configured")
}
func (d *fakeDeps) NeedsTriggerEventEnrichment(*hubfire.FireEvent) bool { return false }
func (d *fakeDeps) EnrichTriggerEvent(context.Context, *hubfire.FireEvent) (map[string]string, map[string][]string, error) {
	return nil, nil, nil
}
func (d *fakeDeps) CheckTriggerRecordedAuthority(context.Context, *store.Trigger) (string, error) {
	return "", nil
}
func (d *fakeDeps) PreviewFireAction(context.Context, hubfire.FireRequest) FireActionPreview {
	return FireActionPreview{Validate: "ok", Authority: "ok"}
}
func (d *fakeDeps) CountLiveAgentsMatching(context.Context, store.AgentFilter) (int, error) {
	return 0, nil
}
func (d *fakeDeps) Now() time.Time {
	if d != nil && d.nowFn != nil {
		return d.nowFn()
	}
	return time.Now().UTC()
}

func (d *fakeDeps) Authorize(w http.ResponseWriter, r *http.Request, resource authzkernel.Resource, action authzkernel.Action) bool {
	if d == nil || d.authz == nil {
		apierr.Forbidden(w)
		return false
	}
	identity := d.Callers().Identity(r.Context())
	if principal.IsNilIdentity(identity) {
		apierr.Unauthorized(w)
		return false
	}
	dec := d.authz.CheckAccess(r.Context(), identity, resource, action)
	if !dec.Allowed {
		apierr.Forbidden(w)
		return false
	}
	return true
}

func (d *fakeDeps) AuditActorPrincipal(ctx context.Context) (string, string) {
	if d == nil {
		return "", ""
	}
	id := d.Callers().Identity(ctx)
	if principal.IsNilIdentity(id) {
		return "", ""
	}
	switch id.(type) {
	case principal.UserIdentity:
		return store.DelegationPrincipalUser, id.ID()
	case principal.AgentIdentity:
		return store.DelegationPrincipalAgent, id.ID()
	default:
		return id.Type(), id.ID()
	}
}

func (d *fakeDeps) ApplyAuditActor(ctx context.Context, rec *store.MutationAuditRecord) {
	if rec == nil {
		return
	}
	kind, id := d.AuditActorPrincipal(ctx)
	rec.ActorPrincipalKind = kind
	rec.ActorPrincipalID = id
	if caller := d.Callers().Identity(ctx); !principal.IsNilIdentity(caller) {
		switch caller.(type) {
		case principal.AgentIdentity:
			rec.ActorCredentialType = "agent_token"
		case *principal.ScopedUserIdentity:
			rec.ActorCredentialType = "uat"
		case principal.UserIdentity:
			rec.ActorCredentialType = "session"
		}
	}
}

func (d *fakeDeps) Events() TriggerEventPublisher {
	if d == nil {
		return nil
	}
	return d.events
}

func (d *fakeDeps) GitHubTriggersProjectReadiness(ctx context.Context) firepayload.GitHubTriggersProjectReadiness {
	if d != nil && d.readinessFn != nil {
		return d.readinessFn(ctx)
	}
	return firepayload.GitHubTriggersProjectReadiness{}
}

func (d *fakeDeps) GitHubOwnerRepo(remote string) string {
	if d != nil && d.ownerRepoFn != nil {
		return d.ownerRepoFn(remote)
	}
	return ""
}

func (d *fakeDeps) IsGitHubTriggerCandidate(installationID int64, proj *store.Project, repo string) bool {
	if d != nil && d.isCandidateFn != nil {
		return d.isCandidateFn(installationID, proj, repo)
	}
	return false
}

func (d *fakeDeps) ApplyGitHubPrimaryRouting(candidates []store.Project, routing map[string]store.GitHubTriggerRoute, repo string) ([]store.Project, []string, string, bool) {
	if d != nil && d.applyRoutingFn != nil {
		return d.applyRoutingFn(candidates, routing, repo)
	}
	return nil, nil, "", false
}

// --- P2d methods ---

func (d *fakeDeps) IsRuleProposalAgentCaller(context.Context) bool { return false }

func (d *fakeDeps) CheckAgentAuthoringFloor(w http.ResponseWriter, r *http.Request) bool {
	if id := d.Callers().Identity(r.Context()); !principal.IsNilIdentity(id) {
		if ag, ok := id.(principal.AgentIdentity); ok {
			if !ag.HasScope(principal.ScopeProjectRead) {
				apierr.Forbidden(w)
				return false
			}
		}
	}
	return true
}

func (d *fakeDeps) AuthorizeDeferredAuthoringCredential(w http.ResponseWriter, r *http.Request) bool {
	if principal.IsNilIdentity(d.Callers().Identity(r.Context())) {
		apierr.Unauthorized(w)
		return false
	}
	return true
}

func (d *fakeDeps) ReadRawTriggerRequestJSON(w http.ResponseWriter, r *http.Request, v any) ([]byte, bool) {
	if r.Body == nil {
		apierr.ValidationError(w, "request body is required", nil)
		return nil, false
	}
	limited := io.LimitReader(r.Body, maxTriggerTestJSONBodyBytes+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		apierr.ValidationError(w, "failed to read request body", nil)
		return nil, false
	}
	if len(raw) > maxTriggerTestJSONBodyBytes {
		apierr.WriteError(w, http.StatusRequestEntityTooLarge, apierr.ErrCodeInvalidRequest, "request body too large", nil)
		return nil, false
	}
	if err := json.Unmarshal(raw, v); err != nil {
		apierr.ValidationError(w, "invalid JSON request body", nil)
		return nil, false
	}
	return raw, true
}

func (d *fakeDeps) TriggerRevisionAuthorityCeiling(w http.ResponseWriter, r *http.Request, _ string, _ authzkernel.Action) (store.EffectCeiling, store.AuthorityProvenance, bool) {
	identity := d.Callers().Identity(r.Context())
	if principal.IsNilIdentity(identity) {
		apierr.Unauthorized(w)
		return store.EffectCeiling{}, store.AuthorityProvenance{}, false
	}
	if _, isAgent := identity.(principal.AgentIdentity); isAgent {
		return store.EffectCeiling{
			Kind:    store.EffectCeilingBounded,
			Version: permissions.CeilingVersionV1,
		}, store.AuthorityProvenance{}, true
	}
	if d.authz == nil {
		apierr.InternalError(w)
		return store.EffectCeiling{}, store.AuthorityProvenance{}, false
	}
	c, prov, err := d.authz.SourceEffectCeiling(r.Context(), identity)
	if err != nil {
		apierr.Forbidden(w)
		return store.EffectCeiling{}, store.AuthorityProvenance{}, false
	}
	return c, prov, true
}

func (d *fakeDeps) ResolveTriggerWebhookSource(w http.ResponseWriter, r *http.Request, projectID, idOrName string) (*store.WebhookEndpoint, bool) {
	st := d.Store()
	if st == nil {
		apierr.InternalError(w)
		return nil, false
	}
	ep, err := st.GetWebhookEndpoint(r.Context(), idOrName)
	if err != nil {
		ep, err = st.GetWebhookEndpointByName(r.Context(), projectID, idOrName)
	}
	if err != nil || ep == nil || ep.ProjectID != projectID {
		apierr.NotFound(w, "Webhook endpoint")
		return nil, false
	}
	if !d.WebhookEndpointAccessDecision(r.Context(), projectID, authzkernel.ActionRead, ep) {
		apierr.NotFound(w, "Webhook endpoint")
		return nil, false
	}
	return ep, true
}

func (d *fakeDeps) AuthorizeTriggerNotifyAuthoring(http.ResponseWriter, *http.Request, string, string, *TriggerNotifySpec) (*store.TriggerNotifyPolicy, bool) {
	return nil, true
}

func (d *fakeDeps) AuthorizeStoredExecTargetForUpdate(http.ResponseWriter, *http.Request, string, string) (bool, bool) {
	return true, true
}

func (d *fakeDeps) PairDispatchActions(http.ResponseWriter, []store.TriggerAction, []TriggerActionSpec) (map[int]TriggerDispatchActionPairing, bool) {
	return map[int]TriggerDispatchActionPairing{}, true
}

func (d *fakeDeps) AuthorizeTriggerMessageAuthoring(
	w http.ResponseWriter,
	r *http.Request,
	projectID, _, _ string,
	_ *store.WebhookEndpoint,
	spec *TriggerActionSpec,
	_ store.EffectCeiling,
	_ store.AuthorityProvenance,
	_ *firepayload.DispatchAgentEventPayload,
	_ int,
) (string, bool, string, bool) {
	if spec == nil {
		apierr.BadRequest(w, "message action spec is required")
		return "", false, "", false
	}
	identity := d.Callers().Identity(r.Context())
	if principal.IsNilIdentity(identity) {
		apierr.Unauthorized(w)
		return "", false, "", false
	}
	st := d.Store()
	if st == nil {
		apierr.InternalError(w)
		return "", false, "", false
	}
	var target *store.Agent
	var err error
	if spec.AgentID != "" {
		target, err = st.GetAgent(r.Context(), spec.AgentID)
	} else if spec.AgentName != "" {
		target, err = st.GetAgentBySlug(r.Context(), projectID, spec.AgentName)
	} else {
		apierr.ValidationError(w, "action.agentId or action.agentName is required for message actions", nil)
		return "", false, "", false
	}
	if err != nil || target == nil || target.ProjectID != projectID {
		apierr.NotFound(w, "Agent")
		return "", false, "", false
	}
	switch id := identity.(type) {
	case principal.UserIdentity:
		agentRes := authzkernel.Resource{
			Type:       "agent",
			ID:         target.ID,
			OwnerID:    target.OwnerID,
			ParentType: "project",
			ParentID:   projectID,
		}
		if !d.decideUser(r.Context(), id, agentRes, authzkernel.ActionMessage, "agent.message").Allowed {
			apierr.Forbidden(w)
			return "", false, "", false
		}
	case principal.AgentIdentity:
		if id.ProjectID() != projectID {
			apierr.Forbidden(w)
			return "", false, "", false
		}
	default:
		apierr.Forbidden(w)
		return "", false, "", false
	}
	payload := firepayload.MessageEventPayload{
		AgentID:         target.ID,
		AgentName:       target.Slug,
		Message:         spec.Message,
		Interrupt:       spec.Interrupt,
		Plain:           spec.Plain,
		Wake:            spec.Wake,
		Offline:         spec.Offline,
		QueueTTLSeconds: spec.QueueTTLSeconds,
		Template:        spec.Template,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		apierr.InternalError(w)
		return "", false, "", false
	}
	return string(raw), false, "", true
}

func (d *fakeDeps) AuthorizeTriggerDispatchAgentAuthoring(
	w http.ResponseWriter, _ *http.Request, _, _, _ string, _ *store.WebhookEndpoint, _ *TriggerActionSpec,
	_ store.EffectCeiling, _ store.AuthorityProvenance, _ *firepayload.DispatchAgentEventPayload, _ int,
) (string, bool, string, bool) {
	apierr.Forbidden(w)
	return "", false, "", false
}

func (d *fakeDeps) AuthorizeTriggerExecAuthoring(
	w http.ResponseWriter, _ *http.Request, _, _ string, _ *store.WebhookEndpoint, _ string, _ *TriggerActionSpec,
	_ store.EffectCeiling, _ store.AuthorityProvenance,
) (string, string, bool) {
	apierr.Forbidden(w)
	return "", "", false
}

func (d *fakeDeps) AuthorizeTriggerGitHubCommentAuthoring(
	w http.ResponseWriter, _ *http.Request, _, _ string, _ []string, _ *TriggerActionSpec,
) (string, bool) {
	apierr.Forbidden(w)
	return "", false
}

func (d *fakeDeps) EmitTriggerAgentRoleChangeAudits(context.Context, string, string, []store.TriggerAction, []TriggerDispatchRoleChangeRecord) {
}

func (d *fakeDeps) ValidateTriggerSourceCreate(http.ResponseWriter, *http.Request, string, string) bool {
	return true
}

func (d *fakeDeps) AuthorizeTriggerSourceCreate(w http.ResponseWriter, r *http.Request, sourceKind string, project *store.Project, reqSourceID string) (string, bool) {
	if d != nil && d.authorizeSrcCreateFn != nil {
		return d.authorizeSrcCreateFn(w, r, sourceKind, project, reqSourceID)
	}
	return reqSourceID, true
}

func (d *fakeDeps) ValidateAndAuthorizeTriggerSourceUpdate(_ http.ResponseWriter, _ *http.Request, _, _, _, reqSourceID string, _ bool) (string, bool) {
	return reqSourceID, true
}

func (d *fakeDeps) ReauthorizeStoredTriggerSource(http.ResponseWriter, *http.Request, string, string, *store.Trigger) bool {
	return true
}

func (d *fakeDeps) ValidateTriggerSourceChangeWithoutActions(http.ResponseWriter, *http.Request, string, string, *store.Trigger, []store.TriggerAction) bool {
	return true
}

func (d *fakeDeps) AuthorizeTriggerSourceResume(http.ResponseWriter, *http.Request, string, string, *store.Trigger) bool {
	return true
}

func (d *fakeDeps) TriggerSourceLimitMessage(sourceKind string) string {
	return "trigger limit exceeded for source " + sourceKind
}

func (d *fakeDeps) NewInitiatorAttribution(ctx context.Context) store.InitiatorAttribution {
	id := d.Callers().Identity(ctx)
	if principal.IsNilIdentity(id) {
		return store.InitiatorAttribution{}
	}
	kind := store.DelegationPrincipalUser
	credKind := store.InitiatorCredentialKindSession
	switch id.(type) {
	case principal.AgentIdentity:
		kind = store.DelegationPrincipalAgent
		credKind = store.InitiatorCredentialKindAgent
	case *principal.ScopedUserIdentity:
		credKind = store.InitiatorCredentialKindUAT
	}
	return store.InitiatorAttribution{
		InitiatorPrincipalKind:  kind,
		InitiatorPrincipalID:    id.ID(),
		InitiatorCredentialKind: credKind,
		AttributionVersion:      1,
		AuthorizationRevision:   1,
	}
}

func (d *fakeDeps) NewTriggerAudit(ctx context.Context, mutationType, triggerID string) *store.MutationAuditRecord {
	rec := &store.MutationAuditRecord{
		MutationType: mutationType,
		TargetType:   "trigger",
		TargetID:     triggerID,
		Timestamp:    d.Now(),
	}
	d.ApplyAuditActor(ctx, rec)
	return rec
}

func (d *fakeDeps) InvalidateTriggerRuleCache(string, string, int64) {}

func (d *fakeDeps) StampTrigger(context.Context, store.Store, *store.Trigger) error { return nil }

func (d *fakeDeps) WriteFixtureRootError(http.ResponseWriter, error) bool { return false }

func (d *fakeDeps) CheckTriggerExecCapsInTx(context.Context, store.Store, string, []store.TriggerAction, string) error {
	return nil
}

// --- HTTP router & test helpers ---

// newTriggerTestHandler dispatches trigger preset, project trigger CRUD,
// trigger events, trigger fires, and GitHub trigger settings routes to svc,
// mirroring pkg/hub/server.go and pkg/hub/trigger_source_registry.go.
func newTriggerTestHandler(deps *fakeDeps, svc Service) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case p == "/api/v1/trigger-presets" || p == "/api/v1/trigger-presets/compile":
			if principal.IsNilIdentity(deps.Callers().Identity(r.Context())) {
				apierr.Unauthorized(w)
				return
			}
			anyEnabled := false
			for _, kind := range deps.RegisteredTriggerSourcePresetKinds() {
				if policy, ok := trigger.LookupSourceKind(kind); ok && deps.SourceKindPolicyEnabled(r.Context(), policy) {
					anyEnabled = true
					break
				}
			}
			if !anyEnabled {
				apierr.NotFound(w, "route")
				return
			}
			if p == "/api/v1/trigger-presets" {
				svc.HandleListTriggerPresets(w, r)
			} else {
				svc.HandleCompileTriggerPreset(w, r)
			}

		case strings.HasPrefix(p, "/api/v1/projects/"):
			rest := strings.TrimPrefix(p, "/api/v1/projects/")
			idx := strings.IndexByte(rest, '/')
			if idx < 0 {
				http.NotFound(w, r)
				return
			}
			projectID := rest[:idx]
			sub := rest[idx+1:]
			switch {
			case sub == "triggers":
				svc.HandleTriggers(w, r, projectID, "")
			case strings.HasPrefix(sub, "triggers/"):
				svc.HandleTriggers(w, r, projectID, strings.TrimPrefix(sub, "triggers/"))
			case sub == "trigger-events":
				svc.HandleTriggerEvents(w, r, projectID, "")
			case strings.HasPrefix(sub, "trigger-events/"):
				svc.HandleTriggerEvents(w, r, projectID, strings.TrimPrefix(sub, "trigger-events/"))
			case sub == "trigger-fires":
				svc.HandleTriggerFires(w, r, projectID, "")
			case strings.HasPrefix(sub, "trigger-fires/"):
				svc.HandleTriggerFires(w, r, projectID, strings.TrimPrefix(sub, "trigger-fires/"))
			case sub == "trigger-sources" || strings.HasPrefix(sub, "trigger-sources/"):
				if !deps.ExperimentEnabled(experiments.Triggers) {
					apierr.NotFound(w, "route")
					return
				}
				kind, hasKind := strings.CutPrefix(sub, "trigger-sources/")
				if !hasKind || kind == "" {
					apierr.NotFound(w, "Trigger source")
					return
				}
				if kind == store.TriggerSourceKindGitHub {
					if !deps.ExperimentEnabled(experiments.GitHubTriggers) {
						apierr.NotFound(w, "route")
						return
					}
					svc.HandleProjectGitHubTriggerSettings(w, r, projectID)
					return
				}
				apierr.NotFound(w, "Trigger source")
			default:
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	})
}

func doTriggerReq(t testing.TB, deps *fakeDeps, svc Service, as principal.Identity, method, target string, body any) *httptest.ResponseRecorder {
	t.Helper()
	req := deps.env.Request(method, target, body, as)
	return hubtest.Serve(t, newTriggerTestHandler(deps, svc), req)
}

func doTriggerRawReq(t testing.TB, deps *fakeDeps, svc Service, as principal.Identity, method, target string, rawBody []byte) *httptest.ResponseRecorder {
	t.Helper()
	var rdr io.Reader
	if rawBody != nil {
		rdr = bytes.NewReader(rawBody)
	}
	req := httptest.NewRequest(method, target, rdr)
	if rawBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if !principal.IsNilIdentity(as) {
		req = req.WithContext(deps.env.Callers.WithContext(req.Context(), as))
	}
	return hubtest.Serve(t, newTriggerTestHandler(deps, svc), req)
}

func userIdentityFor(u *store.User) *principal.AuthenticatedUser {
	return principal.NewAuthenticatedUser(u.ID, u.Email, u.DisplayName, u.Role, "api")
}

// fakeAgentIdentity implements principal.AgentIdentity for triggerhandlers tests.
type fakeAgentIdentity struct {
	id           string
	projectID    string
	scopes       []principal.AgentTokenScope
	ancestry     []string
	originUserID string
	tokenID      string
}

var _ principal.AgentIdentity = (*fakeAgentIdentity)(nil)

func (a *fakeAgentIdentity) ID() string                          { return a.id }
func (a *fakeAgentIdentity) Type() string                        { return "agent" }
func (a *fakeAgentIdentity) ProjectID() string                   { return a.projectID }
func (a *fakeAgentIdentity) Scopes() []principal.AgentTokenScope { return a.scopes }
func (a *fakeAgentIdentity) HasScope(scope principal.AgentTokenScope) bool {
	for _, s := range a.scopes {
		if s == scope {
			return true
		}
	}
	return false
}
func (a *fakeAgentIdentity) Ancestry() []string   { return a.ancestry }
func (a *fakeAgentIdentity) OriginUserID() string { return a.originUserID }
func (a *fakeAgentIdentity) TokenID() string      { return a.tokenID }

func triggerTestUAT(t testing.TB, user principal.UserIdentity, boundary principal.TokenBoundary, scopes ...string) *principal.ScopedUserIdentity {
	t.Helper()
	ceiling, ok := permissions.BuildCeilingFromSelectors(scopes)
	require.True(t, ok, "selectors must resolve: %v", scopes)
	return principal.NewScopedUserIdentityWithBoundaryAndDecoration(user, boundary, scopes, "", ceiling, nil)
}

// seedTriggerTestRoles seeds built-in system and project roles and the
// hub-members group into a freshly migrated test store.
func seedTriggerTestRoles(t testing.TB, st store.Store) {
	t.Helper()
	ctx := context.Background()
	allPerms := hubtestutil.AllRegistryIDs()

	ensureRole := func(name, scopeType string, perms []string) {
		if _, err := st.GetRoleDefinitionByName(ctx, name, scopeType); err == nil {
			return
		}
		_, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
			ID:          api.NewUUID(),
			Name:        name,
			ScopeType:   scopeType,
			Permissions: perms,
		})
		if err != nil && !errors.Is(err, store.ErrAlreadyExists) {
			require.NoError(t, err)
		}
	}
	ensureRole(store.SystemRoleSuperAdmin, store.RoleScopeSystem, allPerms)
	ensureRole(store.SystemRoleHubAdmin, store.RoleScopeSystem, allPerms)
	ensureRole(store.ProjectRoleOwner, store.RoleScopeProject, allPerms)
	ensureRole(store.ProjectRoleAdmin, store.RoleScopeProject, allPerms)
	ensureRole(store.ProjectRoleMember, store.RoleScopeProject, []string{
		"project.read",
		"agent.read",
		"agent.message",
		"trigger.list",
		"trigger.read",
		"trigger.create",
		"trigger.update",
		"trigger.delete",
		"webhook_endpoint.list",
		"webhook_endpoint.read",
		"webhook_endpoint.create",
		"webhook_endpoint.update",
		"webhook_endpoint.delete",
		"github_trigger.comment",
	})
	ensureRole(store.ProjectRoleViewer, store.RoleScopeProject, []string{
		"project.read",
		"agent.read",
	})

	if _, err := st.GetGroupBySlug(ctx, "hub-members"); errors.Is(err, store.ErrNotFound) {
		err = st.CreateGroup(ctx, &store.Group{
			ID:        api.NewUUID(),
			Name:      "Hub Members",
			Slug:      "hub-members",
			GroupType: store.GroupTypeExplicit,
		})
		if err != nil && !errors.Is(err, store.ErrAlreadyExists) {
			require.NoError(t, err)
		}
	}
}

func ensureTriggerHubMember(t testing.TB, st store.Store, userID string) {
	t.Helper()
	ctx := context.Background()
	g, err := st.GetGroupBySlug(ctx, "hub-members")
	require.NoError(t, err)
	err = st.AddGroupMember(ctx, &store.GroupMember{
		GroupID:    g.ID,
		MemberType: store.GroupMemberTypeUser,
		MemberID:   userID,
		Role:       store.GroupMemberRoleMember,
	})
	if err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		require.NoError(t, err)
	}
}

func bindProjectRoleForTriggerTest(t testing.TB, st store.Store, projectID, userID, roleName string) {
	t.Helper()
	ctx := context.Background()
	rd, err := st.GetRoleDefinitionByName(ctx, roleName, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        "test",
	})
	require.NoError(t, err)
}

func bindSystemRoleForTriggerTest(t testing.TB, st store.Store, userID, roleName string) {
	t.Helper()
	ctx := context.Background()
	rd, err := st.GetRoleDefinitionByName(ctx, roleName, store.RoleScopeSystem)
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeSystem,
		ScopeID:          "",
		CreatedBy:        "test",
	})
	require.NoError(t, err)
}

func createUserForTriggerTest(t testing.TB, st store.Store, prefix, legacyRole string) (*store.User, *principal.AuthenticatedUser) {
	t.Helper()
	id := hubtestutil.TID(prefix)
	u := &store.User{
		ID:          id,
		Email:       id + "@example.com",
		DisplayName: prefix,
		Role:        legacyRole,
		Status:      store.UserStatusActive,
		Created:     time.Now().UTC(),
	}
	require.NoError(t, st.CreateUser(context.Background(), u))
	ensureTriggerHubMember(t, st, u.ID)
	return u, userIdentityFor(u)
}

// triggersTestFixture mirrors pkg/hub's setupTriggersTestFixture using D5=C
// fakeDeps + Service backed by a real migrated store and real AuthzService.
type triggersTestFixture struct {
	deps         *fakeDeps
	svc          Service
	store        store.Store
	projectID    string
	otherProjID  string
	owner        *store.User
	ownerAuth    *principal.AuthenticatedUser
	admin        *store.User
	adminAuth    *principal.AuthenticatedUser
	memberAuth   *principal.AuthenticatedUser
	viewerAuth   *principal.AuthenticatedUser
	targetAgent  *store.Agent
	agentA       *store.Agent
	agentB       *store.Agent
	agentAAuth   *fakeAgentIdentity
	agentBAuth   *fakeAgentIdentity
	agentNoneJWT *fakeAgentIdentity
}

func setupTriggersTestFixture(t *testing.T, opts ...hubtest.Option) *triggersTestFixture {
	t.Helper()
	deps := newTestDeps(t, opts...)
	deps.experiments[experiments.Triggers] = true
	svc := New(deps)
	st := deps.Store()
	ctx := context.Background()

	owner, ownerAuth := createUserForTriggerTest(t, st, "trig-owner", store.UserRoleMember)
	admin, adminAuth := createUserForTriggerTest(t, st, "trig-admin", store.UserRoleMember)
	member, memberAuth := createUserForTriggerTest(t, st, "trig-member", store.UserRoleMember)
	viewer, viewerAuth := createUserForTriggerTest(t, st, "trig-viewer", store.UserRoleMember)

	projID := hubtestutil.TID("trig-proj")
	require.NoError(t, st.CreateProject(ctx, &store.Project{
		ID: projID, Name: "trig-proj", Slug: "trig-proj", OwnerID: owner.ID, CreatedBy: owner.ID,
		Created: time.Now().UTC(), Updated: time.Now().UTC(),
	}))
	bindProjectRoleForTriggerTest(t, st, projID, owner.ID, store.ProjectRoleOwner)
	bindProjectRoleForTriggerTest(t, st, projID, admin.ID, store.ProjectRoleAdmin)
	bindProjectRoleForTriggerTest(t, st, projID, member.ID, store.ProjectRoleMember)
	bindProjectRoleForTriggerTest(t, st, projID, viewer.ID, store.ProjectRoleViewer)

	otherProjID := hubtestutil.TID("trig-other-proj")
	require.NoError(t, st.CreateProject(ctx, &store.Project{
		ID: otherProjID, Name: "trig-other-proj", Slug: "trig-other-proj", OwnerID: owner.ID, CreatedBy: owner.ID,
		Created: time.Now().UTC(), Updated: time.Now().UTC(),
	}))
	bindProjectRoleForTriggerTest(t, st, otherProjID, owner.ID, store.ProjectRoleOwner)

	mkAgent := func(prefix, slug string) *store.Agent {
		ag := &store.Agent{
			ID:        hubtestutil.TID(prefix),
			Slug:      slug,
			Name:      slug,
			ProjectID: projID,
			Phase:     "running",
			OwnerID:   owner.ID,
			CreatedBy: owner.ID,
		}
		require.NoError(t, st.CreateAgent(ctx, ag))
		return ag
	}
	targetAgent := mkAgent("trig-target-agent", "target-agent")
	agentA := mkAgent("trig-agent-a", "agent-a")
	agentB := mkAgent("trig-agent-b", "agent-b")

	return &triggersTestFixture{
		deps:        deps,
		svc:         svc,
		store:       st,
		projectID:   projID,
		otherProjID: otherProjID,
		owner:       owner,
		ownerAuth:   ownerAuth,
		admin:       admin,
		adminAuth:   adminAuth,
		memberAuth:  memberAuth,
		viewerAuth:  viewerAuth,
		targetAgent: targetAgent,
		agentA:      agentA,
		agentB:      agentB,
		agentAAuth: &fakeAgentIdentity{
			id:        agentA.ID,
			projectID: projID,
			scopes:    []principal.AgentTokenScope{principal.ScopeProjectRead, principal.ScopeAgentStatusUpdate},
		},
		agentBAuth: &fakeAgentIdentity{
			id:        agentB.ID,
			projectID: projID,
			scopes:    []principal.AgentTokenScope{principal.ScopeProjectRead, principal.ScopeAgentStatusUpdate},
		},
		agentNoneJWT: &fakeAgentIdentity{
			id:        hubtestutil.TID("trig-agent-none"),
			projectID: projID,
			scopes:    nil,
		},
	}
}

func (f *triggersTestFixture) seedWebhookEndpoint(t testing.TB, owner principal.Identity, name string) *store.WebhookEndpoint {
	t.Helper()
	ownerKind := store.DelegationPrincipalUser
	ownerCredKind := store.InitiatorCredentialKindSession
	if _, isAgent := owner.(principal.AgentIdentity); isAgent {
		ownerKind = store.DelegationPrincipalAgent
		ownerCredKind = store.InitiatorCredentialKindAgent
	}
	ep := &store.WebhookEndpoint{
		ID:                  api.NewUUID(),
		ProjectID:           f.projectID,
		Name:                name,
		Status:              store.WebhookEndpointStatusActive,
		SignatureMode:       store.WebhookSignatureModeScionV1,
		SecretVersion:       1,
		OwnerPrincipalKind:  ownerKind,
		OwnerPrincipalID:    owner.ID(),
		OwnerCredentialKind: ownerCredKind,
		CreatedBy:           owner.ID(),
		CreatedAt:           time.Now().UTC(),
		UpdatedAt:           time.Now().UTC(),
	}
	require.NoError(t, f.store.CreateWebhookEndpoint(context.Background(), ep))
	return ep
}

func (f *triggersTestFixture) doTrigger(t testing.TB, auth principal.Identity, subPath, method string, body any) *httptest.ResponseRecorder {
	t.Helper()
	target := "/api/v1/projects/" + f.projectID + "/triggers"
	if subPath != "" {
		if strings.HasPrefix(subPath, "?") {
			target += subPath
		} else {
			target += "/" + subPath
		}
	}
	return doTriggerReq(t, f.deps, f.svc, auth, method, target, body)
}

func (f *triggersTestFixture) doTriggerEvents(t testing.TB, auth principal.Identity, subPath, method string, body any) *httptest.ResponseRecorder {
	t.Helper()
	target := "/api/v1/projects/" + f.projectID + "/trigger-events"
	if subPath != "" {
		if strings.HasPrefix(subPath, "?") {
			target += subPath
		} else {
			target += "/" + subPath
		}
	}
	return doTriggerReq(t, f.deps, f.svc, auth, method, target, body)
}

func (f *triggersTestFixture) doTriggerWithHeaders(t testing.TB, auth principal.Identity, subPath, method string, body any, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	target := "/api/v1/projects/" + f.projectID + "/triggers"
	if subPath != "" {
		if strings.HasPrefix(subPath, "?") {
			target += subPath
		} else {
			target += "/" + subPath
		}
	}
	req := f.deps.env.Request(method, target, body, auth)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return hubtest.Serve(t, newTriggerTestHandler(f.deps, f.svc), req)
}

func (f *triggersTestFixture) doTriggerFires(t testing.TB, auth principal.Identity, subPath, method string, body any) *httptest.ResponseRecorder {
	t.Helper()
	target := "/api/v1/projects/" + f.projectID + "/trigger-fires"
	if subPath != "" {
		if strings.HasPrefix(subPath, "?") {
			target += subPath
		} else {
			target += "/" + subPath
		}
	}
	return doTriggerReq(t, f.deps, f.svc, auth, method, target, body)
}

type triggerRuleErrorBody struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details"`
}

func decodeTriggerRuleError(t testing.TB, rec *httptest.ResponseRecorder) triggerRuleErrorBody {
	t.Helper()
	var env struct {
		Error triggerRuleErrorBody `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env), "body=%s", rec.Body.String())
	return env.Error
}

func decodeRevisionConflictDetails(t testing.TB, body []byte) (code string, currentRevision int64, hasCurrent bool) {
	t.Helper()
	var env struct {
		Error struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(body, &env), "body=%s", string(body))
	if env.Error.Details != nil {
		if raw, ok := env.Error.Details["currentRevision"]; ok {
			if f, ok := raw.(float64); ok {
				return env.Error.Code, int64(f), true
			}
		}
	}
	return env.Error.Code, 0, false
}

func assertClosedTriggerDialectShape(t testing.TB, raw []byte) []TriggerDialectCapability {
	t.Helper()
	var rawItems []map[string]any
	require.NoError(t, json.Unmarshal(raw, &rawItems), "response must be a JSON array of objects: %s", string(raw))
	allowedReasons := map[string]bool{
		TriggerDialectReasonNotGranted:       true,
		TriggerDialectReasonExperimentOff:    true,
		TriggerDialectReasonNoUsableInstance: true,
	}
	for i, item := range rawItems {
		for k := range item {
			assert.Contains(t, []string{"dialect", "admitted", "reason"}, k, "unexpected key %q on element %d", k, i)
		}
		admitted, ok := item["admitted"].(bool)
		require.True(t, ok, "element %d admitted must be bool", i)
		dialect, ok := item["dialect"].(string)
		require.True(t, ok && dialect != "", "element %d dialect must be non-empty string", i)
		if admitted {
			_, hasReason := item["reason"]
			assert.False(t, hasReason, "admitted element %d (%s) must omit reason", i, dialect)
		} else {
			reason, ok := item["reason"].(string)
			require.True(t, ok && allowedReasons[reason], "non-admitted element %d (%s) has invalid reason %v", i, dialect, item["reason"])
		}
	}
	var caps []TriggerDialectCapability
	require.NoError(t, json.Unmarshal(raw, &caps))
	return caps
}
