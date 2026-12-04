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
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Derived per-binding states (never stored, §3.3). First match wins:
// site_mismatch > reproof_required > proof_failed > ok.
const (
	DerivedBindingStateSiteMismatch    = "site_mismatch"
	DerivedBindingStateReproofRequired = "reproof_required"
	DerivedBindingStateProofFailed     = "proof_failed"
	DerivedBindingStateOK              = "ok"
)

// Derived link states (never stored, §3.3).
// no_bindings when a link has no bindings; ok when at least one binding is ok;
// otherwise the most severe binding state (site_mismatch > reproof_required > proof_failed).
const (
	DerivedLinkStateNoBindings      = "no_bindings"
	DerivedLinkStateOK              = "ok"
	DerivedLinkStateProofFailed     = "proof_failed"
	DerivedLinkStateReproofRequired = "reproof_required"
	DerivedLinkStateSiteMismatch    = "site_mismatch"
)

// ErrSiteHasLinks is returned by LinkService.DisconnectSite when Jira project
// links still exist and force is false (mapped to HTTP 409 jira_site_has_links).
var ErrSiteHasLinks = errors.New("jira site still has linked Scion projects")

// LinkStore is the subset of store.Store required by LinkService.
type LinkStore interface {
	store.JiraServiceAccountStore
	store.JiraProjectLinkStore
	GetProject(ctx context.Context, id string) (*store.Project, error)
	ListProjects(ctx context.Context, filter store.ProjectFilter, opts store.ListOptions) (*store.ListResult[store.Project], error)
}

// TokenMinter is the minimal minter interface required by LinkService.
type TokenMinter interface {
	MintForASA(ctx context.Context, asaID, accessLevel string) (MintedToken, error)
}

// ProjectProber is the minimal Atlassian REST client interface required by LinkService.
type ProjectProber interface {
	GetProject(ctx context.Context, cloudID, accessToken, keyOrID string) (JiraProject, error)
}

// SiteConfig is the non-secret Hub Jira site configuration snapshot consumed by LinkService.
type SiteConfig struct {
	SiteURL    string
	CloudID    string
	MCPEnabled bool
}

// LinkServiceConfig configures a LinkService.
type LinkServiceConfig struct {
	Store  LinkStore
	Minter TokenMinter
	Client ProjectProber
	// SiteConfigFunc returns the authoritative Jira site configuration for the
	// request (reading persisted operational settings when DB-backed, or the
	// in-memory config in YAML mode).
	SiteConfigFunc func(ctx context.Context) SiteConfig
	Now            func() time.Time
}

// LinkService implements Phase A3 Jira project link, binding, access-proof,
// verification, and read-model logic with injected dependencies so HTTP
// handlers in pkg/hub stay thin.
type LinkService struct {
	store      LinkStore
	minter     TokenMinter
	client     ProjectProber
	siteConfig func(ctx context.Context) SiteConfig
	nowFn      func() time.Time
}

// NewLinkService constructs a LinkService.
func NewLinkService(cfg LinkServiceConfig) *LinkService {
	siteFn := cfg.SiteConfigFunc
	if siteFn == nil {
		siteFn = func(context.Context) SiteConfig { return SiteConfig{} }
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &LinkService{
		store:      cfg.Store,
		minter:     cfg.Minter,
		client:     cfg.Client,
		siteConfig: siteFn,
		nowFn:      nowFn,
	}
}

func (s *LinkService) now() time.Time {
	return s.nowFn().UTC().Truncate(time.Microsecond)
}

// AssignLinkInput is the input to LinkService.AssignLink.
type AssignLinkInput struct {
	ProjectID        string
	ServiceAccountID string
	AccessLevel      string
	CreatedBy        string
	// ExpectedUpdated enforces optimistic concurrency when updating an existing
	// link. When nil on an existing link, the service uses the loaded row's
	// Updated timestamp so concurrent edits during binding re-proof still
	// produce store.ErrVersionConflict.
	ExpectedUpdated *time.Time
}

// BindProjectInput is the input to LinkService.BindProject.
type BindProjectInput struct {
	ProjectID      string
	JiraProjectKey string
	CreatedBy      string
}

// BindProjectResult is returned by LinkService.BindProject.
type BindProjectResult struct {
	Binding       *store.JiraProjectBinding
	Created       bool
	Updated       bool
	Link          *store.JiraProjectLink
	DerivedStatus store.JiraProjectLinkStatus
}

// VerifyProjectResult is returned by LinkService.VerifyProject.
type VerifyProjectResult struct {
	Link     *store.JiraProjectLink
	Bindings []store.JiraProjectBinding
}

// AssignedProjectRef identifies a Scion project assigned to a pool ASA.
type AssignedProjectRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// AssignedASASummary is the non-secret ASA metadata exposed on project-scoped
// Jira read models (§3.7: name, display_name, account_id; never client_id or secrets).
type AssignedASASummary struct {
	ID          string                         `json:"id"`
	Name        string                         `json:"name"`
	DisplayName string                         `json:"display_name"`
	AccountID   string                         `json:"account_id"`
	Status      store.JiraServiceAccountStatus `json:"status"`
}

// ProjectBindingView is a binding enriched with its derived per-binding state
// (site_mismatch > reproof_required > proof_failed > ok), last_error_code, and
// proof stamp metadata for API read models (§3.3).
type ProjectBindingView struct {
	ID                       string     `json:"id"`
	CloudID                  string     `json:"cloud_id"`
	JiraProjectID            string     `json:"jira_project_id"`
	JiraProjectKey           string     `json:"jira_project_key"`
	VerifiedAt               time.Time  `json:"verified_at"`
	VerifiedServiceAccountID string     `json:"verified_service_account_id,omitempty"`
	CheckedAt                *time.Time `json:"checked_at,omitempty"`
	State                    string     `json:"state"`
	LastErrorCode            string     `json:"last_error_code,omitempty"`
	ErrorCode                string     `json:"error_code,omitempty"`
	SiteMismatch             bool       `json:"site_mismatch,omitempty"`
}

// ProjectReadModelOptions supplies caller-specific authorization decisions to
// LinkService.BuildProjectJiraReadModel.
type ProjectReadModelOptions struct {
	// CanReadProject reports whether the caller may see the name of another
	// Scion project that shares the same ASA. Nil treats all other projects as
	// unreadable (counted in SharedWithHiddenCount only).
	CanReadProject func(projectID string) bool
	CanBind        bool
	CanAssign      bool
}

// ProjectJiraReadModel is the unified read model for GET /api/v1/projects/{id}/jira (§3.7).
type ProjectJiraReadModel struct {
	SiteConfigured  bool                         `json:"site_configured"`
	CloudIDResolved bool                         `json:"cloud_id_resolved"`
	SiteURL         string                       `json:"site_url,omitempty"`
	CloudID         string                       `json:"cloud_id,omitempty"`
	Linked          bool                         `json:"linked"`
	ServiceAccount  *AssignedASASummary          `json:"service_account,omitempty"`
	AccessLevel     string                       `json:"access_level,omitempty"`
	MCPAvailable    bool                         `json:"mcp_available"`
	TriggersEnabled bool                         `json:"triggers_enabled"`
	Status          *store.JiraProjectLinkStatus `json:"status,omitempty"`
	// EffectiveReady reports delivery/configuration readiness: true when the
	// site is configured, ASA state is ok, and either at least one binding is
	// ok or no bindings exist yet (not webhook fan-out readiness, which
	// requires at least one ok binding).
	EffectiveReady        bool                 `json:"effective_ready"`
	Bindings              []ProjectBindingView `json:"bindings"`
	SharedWith            []string             `json:"shared_with"`
	SharedWithHiddenCount int                  `json:"shared_with_hidden_count"`
	CanBind               bool                 `json:"can_bind"`
	CanAssign             bool                 `json:"can_assign"`
	Updated               *time.Time           `json:"updated,omitempty"`
}

// AdminLinkSummary is one row in the GET /api/v1/jira/links admin overview (§3.7).
type AdminLinkSummary struct {
	ProjectID                 string                      `json:"project_id"`
	ProjectName               string                      `json:"project_name"`
	ProjectSlug               string                      `json:"project_slug,omitempty"`
	ServiceAccountID          string                      `json:"service_account_id"`
	ServiceAccountName        string                      `json:"service_account_name"`
	ServiceAccountDisplayName string                      `json:"service_account_display_name"`
	ServiceAccountAccountID   string                      `json:"service_account_account_id"`
	ServiceAccountState       string                      `json:"service_account_state"`
	AccessLevel               string                      `json:"access_level"`
	TriggersEnabled           bool                        `json:"triggers_enabled"`
	Status                    store.JiraProjectLinkStatus `json:"status"`
	// EffectiveReady reports delivery/configuration readiness (see ProjectJiraReadModel.EffectiveReady).
	EffectiveReady bool                 `json:"effective_ready"`
	Bindings       []ProjectBindingView `json:"bindings"`
	Created        time.Time            `json:"created"`
	Updated        time.Time            `json:"updated"`
}

// AdminLinksOverview is the response model for GET /api/v1/jira/links (§3.7).
type AdminLinksOverview struct {
	Links []AdminLinkSummary `json:"links"`
	Total int                `json:"total"`
}

// ProveProjectAccess mints a read-scoped token for asaID and calls
// GET /ex/jira/{cloud_id}/rest/api/3/project/{keyOrId} via the SSRF-safe
// Atlassian client to prove that the ASA can see the Jira project (§3.7).
func (s *LinkService) ProveProjectAccess(ctx context.Context, asaID, keyOrID string) (JiraProject, error) {
	return s.proveProjectAccessOnCloud(ctx, asaID, strings.TrimSpace(s.siteConfig(ctx).CloudID), keyOrID)
}

func (s *LinkService) proveProjectAccessOnCloud(ctx context.Context, asaID, cloudID, keyOrID string) (JiraProject, error) {
	if s.minter == nil || s.client == nil {
		return JiraProject{}, &Error{
			Code:    ErrCodeInvalidConfig,
			Message: "jira access proof client is not configured",
		}
	}
	cloudID = strings.TrimSpace(cloudID)
	if cloudID == "" {
		return JiraProject{}, &Error{
			Code:    ErrCodeSiteNotConfigured,
			Message: "Jira Cloud site must be configured with a resolved cloud_id before verifying Jira project access",
		}
	}
	validated, err := ValidateJiraProjectKeyOrID(keyOrID)
	if err != nil {
		return JiraProject{}, err
	}
	tok, err := s.minter.MintForASA(ctx, asaID, AccessLevelRead)
	if err != nil {
		return JiraProject{}, err
	}
	return s.client.GetProject(ctx, cloudID, tok.AccessToken, validated)
}

// AssignLink assigns or reassigns a pool ASA and access level to a Scion
// project (PUT /api/v1/projects/{id}/jira, §3.3, §3.7).
//
// Validates that access_level=read_write is permitted by the ASA's
// granted_scopes (contains write:jira-work; otherwise returns
// ErrCodeAccessLevelNotAllowed for HTTP 422), and re-checks the required scope
// on the FOR UPDATE-locked ASA row inside the Assign mutation. When reassigning
// an existing link to a different ASA, re-proves current-cloud bindings with
// the new ASA: passing rows are stamped with the new ASA and cleared of errors;
// failing rows record per-row last_error_code while keeping the prior ASA stamp
// (deriving reproof_required at read time); old-cloud rows are left untouched.
func (s *LinkService) AssignLink(ctx context.Context, input AssignLinkInput) (*store.JiraProjectLink, error) {
	if s.store == nil {
		return nil, &Error{Code: ErrCodeInvalidConfig, Message: "store unavailable"}
	}
	projectID := strings.TrimSpace(input.ProjectID)
	asaID := strings.TrimSpace(input.ServiceAccountID)
	accessLevel := strings.TrimSpace(input.AccessLevel)
	if projectID == "" || asaID == "" {
		return nil, &Error{Code: ErrCodeInvalidConfig, Message: "project_id and service_account_id are required"}
	}
	if accessLevel != store.JiraAccessLevelRead && accessLevel != store.JiraAccessLevelReadWrite {
		return nil, &Error{
			Code:    ErrCodeInvalidConfig,
			Message: fmt.Sprintf("access_level must be %q or %q", store.JiraAccessLevelRead, store.JiraAccessLevelReadWrite),
		}
	}

	asa, err := s.store.GetJiraServiceAccount(ctx, asaID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, &Error{
				Code:    ErrCodeASANotFound,
				Message: fmt.Sprintf("Atlassian service account %q not found", asaID),
			}
		}
		return nil, err
	}
	if accessLevel == store.JiraAccessLevelReadWrite && !slices.Contains(asa.GrantedScopes, WriteScopeRequired) {
		return nil, &Error{
			Code:    ErrCodeAccessLevelNotAllowed,
			Message: fmt.Sprintf("Atlassian service account %q does not have %s in granted_scopes; choose read access or grant write:jira-work and re-verify the service account", asa.Name, WriteScopeRequired),
		}
	}

	existing, err := s.store.GetJiraProjectLink(ctx, projectID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}

	// Create path.
	if errors.Is(err, store.ErrNotFound) || existing == nil {
		if _, pErr := s.store.GetProject(ctx, projectID); pErr != nil {
			return nil, pErr
		}
		now := s.now()
		t := now
		requiredScope := ""
		if accessLevel == store.JiraAccessLevelReadWrite {
			requiredScope = WriteScopeRequired
		}
		link := &store.JiraProjectLink{
			ProjectID:        projectID,
			ServiceAccountID: asa.ID,
			AccessLevel:      accessLevel,
			TriggersEnabled:  false,
			Status: store.JiraProjectLinkStatus{
				CheckedAt: &t,
			},
			CreatedBy:     input.CreatedBy,
			Created:       now,
			Updated:       now,
			RequiredScope: requiredScope,
		}
		if err := s.store.CreateJiraProjectLink(ctx, link); err != nil {
			if errors.Is(err, store.ErrJiraAccessLevelNotAllowed) {
				return nil, &Error{
					Code:    ErrCodeAccessLevelNotAllowed,
					Message: fmt.Sprintf("Atlassian service account %q does not have %s in granted_scopes; choose read access or grant write:jira-work and re-verify the service account", asa.Name, WriteScopeRequired),
				}
			}
			return nil, err
		}
		return link, nil
	}

	// Update / reassign path.
	expectedUpdated := existing.Updated.UTC().Truncate(time.Microsecond)
	if input.ExpectedUpdated != nil && !input.ExpectedUpdated.IsZero() {
		expectedUpdated = input.ExpectedUpdated.UTC().Truncate(time.Microsecond)
		if !expectedUpdated.Equal(existing.Updated.UTC().Truncate(time.Microsecond)) {
			return nil, store.ErrVersionConflict
		}
	}

	asaChanged := existing.ServiceAccountID != asa.ID
	var (
		bindingProofs []store.JiraBindingProofResult
		bindingIDs    []string
		capturedCloud string
		proofStart    time.Time
	)
	if asaChanged {
		bindings, bErr := s.store.ListJiraProjectBindings(ctx, projectID)
		if bErr != nil {
			return nil, bErr
		}
		bindingIDs = make([]string, 0, len(bindings))
		for _, b := range bindings {
			bindingIDs = append(bindingIDs, b.JiraProjectID)
		}
		if len(bindings) > 0 {
			capturedCloud = strings.TrimSpace(s.siteConfig(ctx).CloudID)
			if capturedCloud != "" {
				// Capture proof-start timestamp BEFORE the first external proof
				// (rev4-R3) so a slow reassign proof never overwrites a newer error.
				proofStart = s.now()
				proofs, evalErr := s.evaluateBindingsWithASAOnCloud(ctx, asa.ID, capturedCloud, bindings)
				if evalErr != nil {
					return nil, evalErr
				}
				if strings.TrimSpace(s.siteConfig(ctx).CloudID) != capturedCloud {
					return nil, store.ErrVersionConflict
				}
				bindingProofs = proofs
			}
			// With no site configured (capturedCloud == ""), re-prove nothing;
			// old-cloud rows stay untouched and derive site_mismatch (and
			// reproof_required if the old site later returns).
		}
	}

	if proofStart.IsZero() {
		proofStart = s.now()
	}

	// Commit reassignment, binding-set check (including empty sets!), OCC,
	// locked-ASA scope check (rev5-O4), and per-row binding proof results
	// atomically under the locked ASA + link rows.
	requiredScope := ""
	if accessLevel == store.JiraAccessLevelReadWrite {
		requiredScope = WriteScopeRequired
	}
	res, err := s.store.MutateJiraProjectLink(ctx, projectID, store.JiraProjectLinkMutation{
		Kind:               store.JiraLinkMutationAssign,
		ServiceAccountID:   asa.ID,
		AccessLevel:        accessLevel,
		RequiredScope:      requiredScope,
		ExpectedUpdated:    expectedUpdated,
		CheckBindingSet:    asaChanged,
		ExpectedBindingIDs: bindingIDs,
		BindingProofs:      bindingProofs,
		CheckedAt:          proofStart,
	})
	if err != nil {
		if errors.Is(err, store.ErrJiraAccessLevelNotAllowed) {
			return nil, &Error{
				Code:    ErrCodeAccessLevelNotAllowed,
				Message: fmt.Sprintf("Atlassian service account %q does not have %s in granted_scopes; choose read access or grant write:jira-work and re-verify the service account", asa.Name, WriteScopeRequired),
			}
		}
		return nil, err
	}

	return res.Link, nil
}

// UnassignLink removes a Scion project's Jira link (and its bindings via FK
// cascade). The assigned ASA stays in the pool (§3.7).
func (s *LinkService) UnassignLink(ctx context.Context, projectID string) error {
	if s.store == nil {
		return &Error{Code: ErrCodeInvalidConfig, Message: "store unavailable"}
	}
	return s.store.DeleteJiraProjectLink(ctx, projectID)
}

// BindProject proves that the project's assigned ASA can see jiraProjectKey on
// the current site, then inserts the binding or updates an existing row in
// place (stamping cloud_id, verified_service_account_id, verified_at,
// checked_at, and clearing last_error_code) under the locked link row (§3.3,
// §3.7). An existing old-cloud row with a different key is rejected with
// store.JiraPreviousSiteBindingConflictError (HTTP 409) without overwriting.
func (s *LinkService) BindProject(ctx context.Context, input BindProjectInput) (*BindProjectResult, error) {
	if s.store == nil {
		return nil, &Error{Code: ErrCodeInvalidConfig, Message: "store unavailable"}
	}
	projectID := strings.TrimSpace(input.ProjectID)
	if projectID == "" {
		return nil, &Error{Code: ErrCodeInvalidConfig, Message: "project_id is required"}
	}
	key, err := ValidateJiraProjectKey(input.JiraProjectKey)
	if err != nil {
		return nil, err
	}
	site := s.siteConfig(ctx)
	cloudID := strings.TrimSpace(site.CloudID)
	if cloudID == "" {
		return nil, &Error{
			Code:    ErrCodeSiteNotConfigured,
			Message: "Jira Cloud site must be configured with a resolved cloud_id before binding a Jira project",
		}
	}

	link, err := s.store.GetJiraProjectLink(ctx, projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, &Error{
				Code:    ErrCodeLinkNotAssigned,
				Message: "project must have an assigned Atlassian service account before binding Jira projects",
			}
		}
		return nil, err
	}

	// Capture proof-start timestamp BEFORE the external access proof (rev4-R3)
	// so a slow bind proof cannot clear a newer error recorded after proofStart.
	proofStart := s.now()

	// Security-critical access proof with a read-scoped token from the assigned
	// ASA against the captured cloudID (never re-reading site config).
	jp, err := s.proveProjectAccessOnCloud(ctx, link.ServiceAccountID, cloudID, key)
	if err != nil {
		return nil, err
	}

	// Abort with retryable 409 site_changed if the site's cloud_id changed
	// while the proof was in flight (covers YAML mode; the DB-backed store
	// also checks the persisted "jira" opsettings row inside the tx).
	if strings.TrimSpace(s.siteConfig(ctx).CloudID) != cloudID {
		return nil, store.ErrJiraSiteChanged
	}

	res, err := s.store.MutateJiraProjectLink(ctx, projectID, store.JiraProjectLinkMutation{
		Kind:                     store.JiraLinkMutationBind,
		ExpectedServiceAccountID: link.ServiceAccountID,
		ExpectedCloudID:          cloudID,
		Binding: &store.JiraProjectBinding{
			ProjectID:                projectID,
			CloudID:                  cloudID,
			JiraProjectID:            jp.ID,
			JiraProjectKey:           jp.Key,
			VerifiedAt:               proofStart,
			VerifiedServiceAccountID: link.ServiceAccountID,
			CreatedBy:                input.CreatedBy,
			Created:                  proofStart,
		},
		CheckedAt: proofStart,
	})
	if err != nil {
		return nil, err
	}

	bindings, _ := s.store.ListJiraProjectBindings(ctx, projectID)
	derivedStatus := DeriveLinkStatus(*res.Link, bindings, strings.TrimSpace(s.siteConfig(ctx).CloudID))
	return &BindProjectResult{
		Binding:       res.Binding,
		Created:       res.Created,
		Updated:       res.Updated,
		Link:          res.Link,
		DerivedStatus: derivedStatus,
	}, nil
}

// UnbindProject removes one binding from a Scion project and recomputes its
// link status from the locked link row in a single store transaction (§3.7).
func (s *LinkService) UnbindProject(ctx context.Context, projectID, jiraProjectID string) (*store.JiraProjectLink, error) {
	if s.store == nil {
		return nil, &Error{Code: ErrCodeInvalidConfig, Message: "store unavailable"}
	}
	projectID = strings.TrimSpace(projectID)
	jiraProjectID = strings.TrimSpace(jiraProjectID)
	res, err := s.store.MutateJiraProjectLink(ctx, projectID, store.JiraProjectLinkMutation{
		Kind:          store.JiraLinkMutationUnbind,
		JiraProjectID: jiraProjectID,
		CheckedAt:     s.now(),
	})
	if err != nil {
		return nil, err
	}
	return res.Link, nil
}

// VerifyProject re-proves all bindings of a Scion project using its assigned
// ASA (without re-verifying the ASA itself) and writes the resulting link
// status under the locked link row iff ASA, binding set, site cloud_id, and
// monotonic checked_at all match (§3.7).
func (s *LinkService) VerifyProject(ctx context.Context, projectID string) (*VerifyProjectResult, error) {
	if s.store == nil {
		return nil, &Error{Code: ErrCodeInvalidConfig, Message: "store unavailable"}
	}
	projectID = strings.TrimSpace(projectID)
	link, err := s.store.GetJiraProjectLink(ctx, projectID)
	if err != nil {
		return nil, err
	}
	cloudID := strings.TrimSpace(s.siteConfig(ctx).CloudID)
	if cloudID == "" {
		return nil, &Error{
			Code:    ErrCodeSiteNotConfigured,
			Message: "Jira Cloud site must be configured with a resolved cloud_id before verifying bindings",
		}
	}

	bindings, err := s.store.ListJiraProjectBindings(ctx, projectID)
	if err != nil {
		return nil, err
	}
	bindingIDs := make([]string, 0, len(bindings))
	for _, b := range bindings {
		bindingIDs = append(bindingIDs, b.JiraProjectID)
	}

	// Capture proof-start timestamp BEFORE the first external proof (rev4-R3)
	// and write it raw as each row's checked_at so a stale verify whose proof
	// ran before a newer failure is rejected by the per-row monotonic guard.
	proofStart := s.now()
	proofs, err := s.evaluateBindingsWithASAOnCloud(ctx, link.ServiceAccountID, cloudID, bindings)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(s.siteConfig(ctx).CloudID) != cloudID {
		return nil, store.ErrVersionConflict
	}

	res, err := s.store.MutateJiraProjectLink(ctx, projectID, store.JiraProjectLinkMutation{
		Kind:                     store.JiraLinkMutationVerify,
		ExpectedServiceAccountID: link.ServiceAccountID,
		ProofServiceAccountID:    link.ServiceAccountID,
		CheckBindingSet:          true,
		ExpectedBindingIDs:       bindingIDs,
		BindingProofs:            proofs,
		CheckedAt:                proofStart,
	})
	if err != nil {
		return nil, err
	}
	reloadedBindings, _ := s.store.ListJiraProjectBindings(ctx, projectID)
	if reloadedBindings != nil {
		bindings = reloadedBindings
	}
	return &VerifyProjectResult{
		Link:     res.Link,
		Bindings: bindings,
	}, nil
}

func (s *LinkService) evaluateBindingsWithASAOnCloud(
	ctx context.Context,
	asaID string,
	cloudID string,
	bindings []store.JiraProjectBinding,
) ([]store.JiraBindingProofResult, error) {
	cloudID = strings.TrimSpace(cloudID)
	if cloudID == "" {
		return nil, &Error{
			Code:    ErrCodeSiteNotConfigured,
			Message: "Jira Cloud site must be configured with a resolved cloud_id before verifying bindings",
		}
	}
	proofs := make([]store.JiraBindingProofResult, 0, len(bindings))

	for _, b := range bindings {
		// Never re-prove a binding from a different Jira site against the new
		// site's numeric IDs, and never touch its stored row; site_mismatch and
		// reproof_required are derived at read time (§3.3).
		if b.CloudID != cloudID {
			continue
		}
		jp, err := s.proveProjectAccessOnCloud(ctx, asaID, cloudID, b.JiraProjectID)
		if err != nil {
			// Only definitive per-binding invisibility (403/404) marks a binding
			// proof_failed (O1). Transient or ASA-level errors (5xx, timeout,
			// network, asa_auth_failed, invalid_scope) return as request errors
			// without setting a binding error.
			if ErrorCodeOf(err) == ErrCodeProjectNotVisible {
				proofs = append(proofs, store.JiraBindingProofResult{
					JiraProjectID: b.JiraProjectID,
					CloudID:       cloudID,
					Succeeded:     false,
					LastErrorCode: ErrCodeProjectNotVisible,
				})
				continue
			}
			return nil, err
		}
		proofs = append(proofs, store.JiraBindingProofResult{
			JiraProjectID:  b.JiraProjectID,
			CloudID:        cloudID,
			Succeeded:      true,
			JiraProjectKey: jp.Key,
		})
	}

	return proofs, nil
}

// BuildProjectJiraReadModel builds the unified read model for
// GET /api/v1/projects/{id}/jira (§3.7).
func (s *LinkService) BuildProjectJiraReadModel(
	ctx context.Context,
	projectID string,
	opts ProjectReadModelOptions,
) (*ProjectJiraReadModel, error) {
	if s.store == nil {
		return nil, &Error{Code: ErrCodeInvalidConfig, Message: "store unavailable"}
	}
	site := s.siteConfig(ctx)
	currentCloudID := strings.TrimSpace(site.CloudID)
	model := &ProjectJiraReadModel{
		SiteConfigured:  strings.TrimSpace(site.SiteURL) != "",
		CloudIDResolved: currentCloudID != "",
		SiteURL:         site.SiteURL,
		CloudID:         currentCloudID,
		Bindings:        []ProjectBindingView{},
		SharedWith:      []string{},
		CanBind:         opts.CanBind,
		CanAssign:       opts.CanAssign,
	}

	link, err := s.store.GetJiraProjectLink(ctx, projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return model, nil
		}
		return nil, err
	}

	asa, err := s.store.GetJiraServiceAccount(ctx, link.ServiceAccountID)
	if err != nil {
		return nil, err
	}

	bindings, err := s.store.ListJiraProjectBindings(ctx, projectID)
	if err != nil {
		return nil, err
	}

	sharingLinks, err := s.store.ListJiraProjectLinksByASA(ctx, link.ServiceAccountID)
	if err != nil {
		return nil, err
	}

	sharedNames := make([]string, 0)
	hiddenCount := 0
	for _, other := range sharingLinks {
		if other.ProjectID == projectID {
			continue
		}
		if opts.CanReadProject != nil && opts.CanReadProject(other.ProjectID) {
			name := other.ProjectID
			if proj, pErr := s.store.GetProject(ctx, other.ProjectID); pErr == nil && proj != nil && proj.Name != "" {
				name = proj.Name
			}
			sharedNames = append(sharedNames, name)
		} else {
			hiddenCount++
		}
	}
	sort.Strings(sharedNames)

	bindingViews := buildBindingViews(bindings, link.ServiceAccountID, currentCloudID)
	derivedStatus := DeriveLinkStatus(*link, bindings, currentCloudID)
	updatedCopy := link.Updated

	mcpAvailable := false
	if site.MCPEnabled {
		switch link.AccessLevel {
		case store.JiraAccessLevelReadWrite:
			mcpAvailable = asa.MCPKeyPresent
		case store.JiraAccessLevelRead:
			mcpAvailable = asa.MCPReadKeyPresent
		}
	}

	siteReady := model.SiteConfigured && model.CloudIDResolved
	model.Linked = true
	model.ServiceAccount = &AssignedASASummary{
		ID:          asa.ID,
		Name:        asa.Name,
		DisplayName: asa.DisplayName,
		AccountID:   asa.AccountID,
		Status:      asa.Status,
	}
	model.AccessLevel = link.AccessLevel
	model.MCPAvailable = mcpAvailable
	model.TriggersEnabled = link.TriggersEnabled
	model.Status = &derivedStatus
	model.EffectiveReady = computeEffectiveReady(siteReady, asa.Status.State, link.ServiceAccountID, bindings, currentCloudID)
	model.Bindings = bindingViews
	model.SharedWith = sharedNames
	model.SharedWithHiddenCount = hiddenCount
	model.Updated = &updatedCopy
	return model, nil
}

// BuildAdminLinksOverview builds the hub-admin overview of all Jira-linked
// Scion projects for GET /api/v1/jira/links (§3.7).
func (s *LinkService) BuildAdminLinksOverview(ctx context.Context) (*AdminLinksOverview, error) {
	if s.store == nil {
		return nil, &Error{Code: ErrCodeInvalidConfig, Message: "store unavailable"}
	}
	links, err := s.store.ListJiraProjectLinks(ctx)
	if err != nil {
		return nil, err
	}
	if len(links) == 0 {
		return &AdminLinksOverview{Links: []AdminLinkSummary{}, Total: 0}, nil
	}

	asas, err := s.store.ListJiraServiceAccounts(ctx)
	if err != nil {
		return nil, err
	}
	asaByID := make(map[string]store.JiraServiceAccount, len(asas))
	for _, a := range asas {
		asaByID[a.ID] = a
	}

	allBindings, err := s.store.ListAllJiraProjectBindings(ctx)
	if err != nil {
		return nil, err
	}
	bindingsByProj := make(map[string][]store.JiraProjectBinding)
	for _, b := range allBindings {
		bindingsByProj[b.ProjectID] = append(bindingsByProj[b.ProjectID], b)
	}

	projectMap := s.loadProjectMapForLinks(ctx, links)
	site := s.siteConfig(ctx)
	currentCloudID := strings.TrimSpace(site.CloudID)
	siteReady := strings.TrimSpace(site.SiteURL) != "" && currentCloudID != ""

	out := make([]AdminLinkSummary, 0, len(links))
	for _, l := range links {
		projName := l.ProjectID
		projSlug := ""
		if p, ok := projectMap[l.ProjectID]; ok {
			if p.Name != "" {
				projName = p.Name
			}
			projSlug = p.Slug
		}
		asa := asaByID[l.ServiceAccountID]
		projBindings := bindingsByProj[l.ProjectID]
		derivedStatus := DeriveLinkStatus(l, projBindings, currentCloudID)
		out = append(out, AdminLinkSummary{
			ProjectID:                 l.ProjectID,
			ProjectName:               projName,
			ProjectSlug:               projSlug,
			ServiceAccountID:          l.ServiceAccountID,
			ServiceAccountName:        asa.Name,
			ServiceAccountDisplayName: asa.DisplayName,
			ServiceAccountAccountID:   asa.AccountID,
			ServiceAccountState:       asa.Status.State,
			AccessLevel:               l.AccessLevel,
			TriggersEnabled:           l.TriggersEnabled,
			Status:                    derivedStatus,
			EffectiveReady:            computeEffectiveReady(siteReady, asa.Status.State, l.ServiceAccountID, projBindings, currentCloudID),
			Bindings:                  buildBindingViews(projBindings, l.ServiceAccountID, currentCloudID),
			Created:                   l.Created,
			Updated:                   l.Updated,
		})
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].ProjectName != out[j].ProjectName {
			return out[i].ProjectName < out[j].ProjectName
		}
		return out[i].ProjectID < out[j].ProjectID
	})

	return &AdminLinksOverview{
		Links: out,
		Total: len(out),
	}, nil
}

// ListAssignedProjectsByASA returns a map of asaID -> sorted assigned Scion
// projects (for populating assigned_projects / assigned_project_count on ASA
// list responses).
func (s *LinkService) ListAssignedProjectsByASA(ctx context.Context) (map[string][]AssignedProjectRef, error) {
	if s.store == nil {
		return nil, &Error{Code: ErrCodeInvalidConfig, Message: "store unavailable"}
	}
	links, err := s.store.ListJiraProjectLinks(ctx)
	if err != nil {
		return nil, err
	}
	result := make(map[string][]AssignedProjectRef)
	if len(links) == 0 {
		return result, nil
	}
	projMap := s.loadProjectMapForLinks(ctx, links)
	for _, l := range links {
		name := l.ProjectID
		if p, ok := projMap[l.ProjectID]; ok && p.Name != "" {
			name = p.Name
		}
		result[l.ServiceAccountID] = append(result[l.ServiceAccountID], AssignedProjectRef{
			ID:   l.ProjectID,
			Name: name,
		})
	}
	for asaID := range result {
		sortAssignedProjectRefs(result[asaID])
	}
	return result, nil
}

// ListAssignedProjectsForASA returns the sorted Scion projects currently
// assigned to asaID (used for ASA show/PUT/verify responses and DELETE 409).
func (s *LinkService) ListAssignedProjectsForASA(ctx context.Context, asaID string) ([]AssignedProjectRef, error) {
	if s.store == nil {
		return nil, &Error{Code: ErrCodeInvalidConfig, Message: "store unavailable"}
	}
	links, err := s.store.ListJiraProjectLinksByASA(ctx, asaID)
	if err != nil {
		return nil, err
	}
	if len(links) == 0 {
		return []AssignedProjectRef{}, nil
	}
	projMap := s.loadProjectMapForLinks(ctx, links)
	out := make([]AssignedProjectRef, 0, len(links))
	for _, l := range links {
		name := l.ProjectID
		if p, ok := projMap[l.ProjectID]; ok && p.Name != "" {
			name = p.Name
		}
		out = append(out, AssignedProjectRef{
			ID:   l.ProjectID,
			Name: name,
		})
	}
	sortAssignedProjectRefs(out)
	return out, nil
}

func (s *LinkService) loadProjectMapForLinks(ctx context.Context, links []store.JiraProjectLink) map[string]store.Project {
	out := make(map[string]store.Project, len(links))
	seen := make(map[string]struct{}, len(links))
	for _, l := range links {
		if _, dup := seen[l.ProjectID]; dup {
			continue
		}
		seen[l.ProjectID] = struct{}{}
		if p, err := s.store.GetProject(ctx, l.ProjectID); err == nil && p != nil {
			out[l.ProjectID] = *p
		}
	}
	return out
}

func sortAssignedProjectRefs(refs []AssignedProjectRef) {
	slices.SortFunc(refs, func(a, b AssignedProjectRef) int {
		if c := cmp.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
}

// ListAllLinkedProjects returns every Scion project that currently holds a
// JiraProjectLink, sorted by project name ascending then ID ascending.
func (s *LinkService) ListAllLinkedProjects(ctx context.Context) ([]AssignedProjectRef, error) {
	if s.store == nil {
		return nil, nil
	}
	byASA, err := s.ListAssignedProjectsByASA(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]AssignedProjectRef, 0)
	for _, refs := range byASA {
		out = append(out, refs...)
	}
	sortAssignedProjectRefs(out)
	return out, nil
}

// DisconnectSite enforces the 409/force policy for disconnecting the Hub's Jira
// site (DELETE /api/v1/jira). When links exist and force is false, returns
// (linkedProjects, ErrSiteHasLinks) without invoking persistDisconnected.
// When allowed, acquires the health-check lock via withHealthLock (if provided)
// and persists the disconnected site config only — writing no link or binding
// state because site_mismatch is derived at read time (§3.2, §3.3).
func (s *LinkService) DisconnectSite(
	ctx context.Context,
	force bool,
	withHealthLock func(ctx context.Context, fn func(context.Context) error) error,
	persistDisconnected func(ctx context.Context) error,
) ([]AssignedProjectRef, error) {
	linkedProjects, err := s.ListAllLinkedProjects(ctx)
	if err != nil {
		return nil, err
	}
	if len(linkedProjects) > 0 && !force {
		return linkedProjects, ErrSiteHasLinks
	}

	run := func(lockCtx context.Context) error {
		if persistDisconnected != nil {
			return persistDisconnected(lockCtx)
		}
		return nil
	}

	if withHealthLock != nil {
		if err := withHealthLock(ctx, run); err != nil {
			return nil, err
		}
	} else if err := run(ctx); err != nil {
		return nil, err
	}
	return nil, nil
}

// DeriveBindingState computes the derived state of a single binding row
// (never stored, §3.3). First match wins:
//  1. cloud mismatch or no site configured -> site_mismatch
//  2. verified_service_account_id != linkASAID -> reproof_required
//  3. last_error_code is set -> proof_failed
//  4. otherwise -> ok
func DeriveBindingState(b store.JiraProjectBinding, linkASAID, currentCloudID string) string {
	currentCloudID = strings.TrimSpace(currentCloudID)
	if currentCloudID == "" || b.CloudID != currentCloudID {
		return DerivedBindingStateSiteMismatch
	}
	if b.VerifiedServiceAccountID != strings.TrimSpace(linkASAID) {
		return DerivedBindingStateReproofRequired
	}
	if strings.TrimSpace(b.LastErrorCode) != "" {
		return DerivedBindingStateProofFailed
	}
	return DerivedBindingStateOK
}

func bindingStateSeverity(state string) int {
	switch state {
	case DerivedBindingStateSiteMismatch:
		return 3
	case DerivedBindingStateReproofRequired:
		return 2
	case DerivedBindingStateProofFailed:
		return 1
	default:
		return 0
	}
}

// DeriveLinkStatus derives the read-model link status from per-row binding
// proof stamps compared against link.ServiceAccountID and the authoritative
// persisted currentCloudID (§3.3). Never stored:
//   - no_bindings when len(bindings) == 0;
//   - ok when at least one binding derives ok;
//   - otherwise the most severe binding state (site_mismatch > reproof_required > proof_failed).
func DeriveLinkStatus(link store.JiraProjectLink, bindings []store.JiraProjectBinding, currentCloudID string) store.JiraProjectLinkStatus {
	var out store.JiraProjectLinkStatus
	if link.Status.CheckedAt != nil {
		t := link.Status.CheckedAt.UTC()
		out.CheckedAt = &t
	}
	if len(bindings) == 0 {
		out.State = DerivedLinkStateNoBindings
		return out
	}

	hasOK := false
	worstState := DerivedBindingStateOK
	worstSev := -1
	var errMap map[string]string

	for i := range bindings {
		b := bindings[i]
		if b.CheckedAt != nil {
			if out.CheckedAt == nil || b.CheckedAt.After(*out.CheckedAt) {
				t := b.CheckedAt.UTC()
				out.CheckedAt = &t
			}
		}
		if b.LastErrorCode != "" {
			if errMap == nil {
				errMap = make(map[string]string)
			}
			errMap[b.JiraProjectID] = b.LastErrorCode
		}
		st := DeriveBindingState(b, link.ServiceAccountID, currentCloudID)
		if st == DerivedBindingStateOK {
			hasOK = true
		} else if sev := bindingStateSeverity(st); sev > worstSev {
			worstSev = sev
			worstState = st
		}
	}
	out.Bindings = errMap
	if hasOK {
		out.State = DerivedLinkStateOK
	} else {
		out.State = worstState
	}
	return out
}

func computeEffectiveReady(
	siteReady bool,
	asaState string,
	linkASAID string,
	bindings []store.JiraProjectBinding,
	currentCloudID string,
) bool {
	if !siteReady || asaState != store.JiraASAStateOK {
		return false
	}
	if len(bindings) == 0 {
		return true
	}
	for _, b := range bindings {
		if DeriveBindingState(b, linkASAID, currentCloudID) == DerivedBindingStateOK {
			return true
		}
	}
	return false
}

func buildBindingViews(bindings []store.JiraProjectBinding, linkASAID, currentCloudID string) []ProjectBindingView {
	views := make([]ProjectBindingView, 0, len(bindings))
	for _, b := range bindings {
		st := DeriveBindingState(b, linkASAID, currentCloudID)
		views = append(views, ProjectBindingView{
			ID:                       b.ID,
			CloudID:                  b.CloudID,
			JiraProjectID:            b.JiraProjectID,
			JiraProjectKey:           b.JiraProjectKey,
			VerifiedAt:               b.VerifiedAt,
			VerifiedServiceAccountID: b.VerifiedServiceAccountID,
			CheckedAt:                b.CheckedAt,
			State:                    st,
			LastErrorCode:            b.LastErrorCode,
			ErrorCode:                b.LastErrorCode,
			SiteMismatch:             st == DerivedBindingStateSiteMismatch,
		})
	}
	return views
}
