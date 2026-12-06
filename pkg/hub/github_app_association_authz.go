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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/githubapp"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

// GitHub App installation association authorization.
//
// A project may use a GitHub App installation token only when the
// association between the project and the installation is AUTHORIZED. The
// same check runs when an association is recorded (project create, project
// clone, the installation webhook and discovery) and every time a token is
// minted (mintGitHubAppToken, which every delivery leg reaches), so an
// association recorded before this check existed is re-validated at its next
// mint and yields no token if it is not authorized. Nothing is migrated.
//
// An association is authorized when ALL of these hold:
//
//  1. Host: the project's git remote is on the GitHub host the App is
//     configured for (github.com, or the GHES/GHE.com host derived from
//     the configured API base URL), compared after canonicalization.
//  2. Coverage: the installation exists, is active, and its account is the
//     remote's owner. The installation token is scoped by bare repository
//     name, so without this an installation of orgA could mint orgA/foo
//     for a project whose remote is orgB/foo.
//  3. Proof, one of:
//     a. an admin binding: a hub admin bound this installation to this
//     project's current remote (PUT /projects/{id}/github-installation,
//     admin only) and that admin is still an active hub admin; or
//     b. the project creator's OWN GitHub token (user-scope GITHUB_TOKEN
//     secret) is accepted by GitHub for the repository: GET /repos with
//     that token reports at least pull. Write-capable token permissions
//     need push; a pull-only proof yields a read-only token. The App's
//     own installation token is never used as proof.
//
// Any inconclusive step (a store or secret lookup error, a GitHub error,
// timeout or rate limit) refuses: no association and no token.

// githubInstallationBindingAnnotation is the server-owned project annotation
// recording an admin binding. Only handleProjectGitHubInstallation writes it,
// and only for a hub admin. No generic annotation write path exists for
// projects, and project clone copies an allowlist of annotations that does
// not include it.
const githubInstallationBindingAnnotation = "scion.dev/github-installation-binding"

// githubInstallationBinding is the JSON value of
// githubInstallationBindingAnnotation.
type githubInstallationBinding struct {
	InstallationID int64     `json:"installation_id"`
	Remote         string    `json:"remote"` // util.NormalizeGitRemote of the bound remote
	BoundBy        string    `json:"bound_by"`
	BoundAt        time.Time `json:"bound_at"`
}

// GitHub App status error codes for an association that fails the check.
const (
	// githubAppErrAssociationUnauthorized: the association is not authorized
	// (host, coverage or proof failed definitively).
	githubAppErrAssociationUnauthorized = "association_unauthorized"
	// githubAppErrAssociationCheckFailed: the check could not complete
	// (lookup error, GitHub error, timeout or rate limit); no token is
	// minted until it succeeds.
	githubAppErrAssociationCheckFailed = "association_check_failed"
	// githubAppErrAssociationUnverified: the project GitHub read model could
	// not verify the association right now (for example, missing creator
	// token, lookup failure, or GitHub check unavailable). Distinct from a
	// definitive authorization refusal.
	githubAppErrAssociationUnverified = "association_unverified"
)

var (
	// errGitHubAssociationUnauthorized is a definitive refusal.
	errGitHubAssociationUnauthorized = errors.New("github app installation association is not authorized")
	// errGitHubAssociationCheckFailed is an inconclusive check; it refuses
	// too (fail closed).
	errGitHubAssociationCheckFailed = errors.New("github app installation association check failed")
	// errGitHubCreatorTokenMissing tags an unauthorized error caused solely by
	// the absence of a creator GitHub token (or creator identity / secret
	// backend). Minting still treats it as errGitHubAssociationUnauthorized;
	// the project GitHub read model maps it to association_unverified.
	errGitHubCreatorTokenMissing = errors.New("creator github token missing")
)

type githubCreatorTokenMissingErr struct {
	err error
}

func (e githubCreatorTokenMissingErr) Error() string { return e.err.Error() }
func (e githubCreatorTokenMissingErr) Unwrap() []error {
	return []error{e.err, errGitHubCreatorTokenMissing}
}

// githubAssociationGrant is the result of an authorized association check.
type githubAssociationGrant struct {
	Owner string
	Repo  string
	// WriteAllowed reports whether the proof supports write-capable token
	// permissions (admin binding, or creator push access). When false, the
	// minted token is reduced to read-only permissions.
	WriteAllowed bool
	// Basis names the proof, for logs and the admin report.
	Basis string
}

// Proof basis names.
const (
	githubAssociationBasisAdminBinding = "admin_binding"
	githubAssociationBasisCreatorPush  = "creator_push"
	githubAssociationBasisCreatorPull  = "creator_pull"
)

// githubAppWebHost returns the canonical git host of the configured GitHub
// App (github.com unless an API base URL for GHES/GHE.com is configured).
func (s *Server) githubAppWebHost() string {
	s.mu.RLock()
	apiBase := s.config.GitHubAppConfig.APIBaseURL
	s.mu.RUnlock()
	return githubapp.WebHostForAPIBaseURL(apiBase)
}

// githubAppAPIBase returns the configured GitHub API base URL ("" means
// GitHub.com).
func (s *Server) githubAppAPIBase() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.config.GitHubAppConfig.APIBaseURL
}

// githubOwnerRepo returns "owner/repo" for remote when its host is the
// configured GitHub host, and "" otherwise. Every association and mint path
// parses the remote through this, so a remote on any other host never
// matches an installation.
func (s *Server) githubOwnerRepo(remote string) string {
	owner, repo, ok := githubapp.RemoteOwnerRepo(remote, s.githubAppWebHost())
	if !ok {
		return ""
	}
	return owner + "/" + repo
}

// authorizeGitHubAppAssociation decides whether project may use
// installationID. It returns a grant, or an error wrapping
// errGitHubAssociationUnauthorized (definitive) or
// errGitHubAssociationCheckFailed (inconclusive). Both refuse.
func (s *Server) authorizeGitHubAppAssociation(ctx context.Context, project *store.Project, installationID int64) (githubAssociationGrant, error) {
	if project == nil || installationID == 0 {
		return githubAssociationGrant{}, fmt.Errorf("%w: no project or installation", errGitHubAssociationUnauthorized)
	}

	// 1. Host.
	host := s.githubAppWebHost()
	owner, repo, ok := githubapp.RemoteOwnerRepo(project.GitRemote, host)
	if !ok {
		return githubAssociationGrant{}, fmt.Errorf("%w: the project's git remote is not an owner/repo on the configured GitHub host %q", errGitHubAssociationUnauthorized, host)
	}

	// 2. Coverage.
	inst, err := s.store.GetGitHubInstallation(ctx, installationID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return githubAssociationGrant{}, fmt.Errorf("%w: installation %d not found", errGitHubAssociationUnauthorized, installationID)
		}
		return githubAssociationGrant{}, fmt.Errorf("%w: installation lookup: %w", errGitHubAssociationCheckFailed, err)
	}
	if inst.Status != store.GitHubInstallationStatusActive {
		return githubAssociationGrant{}, fmt.Errorf("%w: installation %d is %s", errGitHubAssociationUnauthorized, installationID, inst.Status)
	}
	if inst.AccountLogin == "" || !strings.EqualFold(inst.AccountLogin, owner) {
		return githubAssociationGrant{}, fmt.Errorf("%w: installation %d belongs to account %q, not the remote owner %q", errGitHubAssociationUnauthorized, installationID, inst.AccountLogin, owner)
	}

	if s.githubAssociationExtraCheck != nil {
		if err := s.githubAssociationExtraCheck(ctx, project, installationID); err != nil {
			return githubAssociationGrant{}, err
		}
	}

	// 3a. Admin binding.
	bound, err := s.githubAdminBindingValid(ctx, project, installationID)
	if err != nil {
		return githubAssociationGrant{}, err
	}
	if bound {
		return githubAssociationGrant{Owner: owner, Repo: repo, WriteAllowed: true, Basis: githubAssociationBasisAdminBinding}, nil
	}

	// 3b. The creator's own GitHub identity.
	access, err := s.githubCreatorRepoAccess(ctx, project, installationID, owner, repo)
	if err != nil {
		return githubAssociationGrant{}, err
	}
	switch {
	case access.Push:
		return githubAssociationGrant{Owner: owner, Repo: repo, WriteAllowed: true, Basis: githubAssociationBasisCreatorPush}, nil
	case access.Pull:
		return githubAssociationGrant{Owner: owner, Repo: repo, WriteAllowed: false, Basis: githubAssociationBasisCreatorPull}, nil
	default:
		return githubAssociationGrant{}, fmt.Errorf("%w: the project creator's GitHub identity has no access to %s/%s", errGitHubAssociationUnauthorized, owner, repo)
	}
}

// githubAdminBindingValid reports whether project carries an admin binding
// for installationID on its current remote, made by a user who is still an
// active hub admin. A malformed binding is not a binding. A user lookup
// error is inconclusive.
func (s *Server) githubAdminBindingValid(ctx context.Context, project *store.Project, installationID int64) (bool, error) {
	raw := project.Annotations[githubInstallationBindingAnnotation]
	if raw == "" {
		return false, nil
	}
	var b githubInstallationBinding
	if err := json.Unmarshal([]byte(raw), &b); err != nil {
		return false, nil
	}
	if b.InstallationID != installationID || b.BoundBy == "" {
		return false, nil
	}
	if b.Remote == "" || b.Remote != util.NormalizeGitRemote(project.GitRemote) {
		return false, nil
	}
	isAdmin, err := s.githubBindingUserIsAdmin(ctx, b.BoundBy)
	if err != nil {
		return false, fmt.Errorf("%w: binding admin lookup: %w", errGitHubAssociationCheckFailed, err)
	}
	return isAdmin, nil
}

// githubBindingUserIsAdmin reports whether userID may still bind
// installations: an active user whom the authorization service grants
// githubInstallationBindPermission, the same decision the binding request
// itself passed (role bindings, not the User.Role field alone). Used at mint
// time, when no request identity exists.
func (s *Server) githubBindingUserIsAdmin(ctx context.Context, userID string) (bool, error) {
	u, err := s.store.GetUser(ctx, userID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && u == nil) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !userAccountActive(u) {
		return false, nil
	}
	if s.authzService == nil {
		return false, nil
	}
	target, evidence, ok := routeGuardTarget(githubInstallationBindPermission)
	if !ok {
		return false, nil
	}
	identity := NewAuthenticatedUser(u.ID, u.Email, u.DisplayName, u.Role, "")
	decision := s.authzService.Decide(ctx, AuthzRequest{
		Principal:      principalContextForIdentity(identity),
		Credential:     credentialContextForIdentity(identity),
		Resource:       target,
		Action:         Action(githubInstallationBindPermission.Action),
		Permission:     githubInstallationBindPermission.Permission,
		TargetEvidence: evidence,
	})
	return decision.Allowed, nil
}

// lookupCreatorGitHubToken returns the project creator's own user-scope
// GITHUB_TOKEN value, used solely for GitHub App association proof/cache-key
// checks and never delivered or logged. It returns ("", false, nil) when no
// creator, secret backend, or non-empty stored token exists, and a non-nil
// error only on a secret-backend failure other than store.ErrNotFound.
func (s *Server) lookupCreatorGitHubToken(ctx context.Context, project *store.Project) (string, bool, error) {
	if project == nil || project.CreatedBy == "" || s.secretBackend == nil {
		return "", false, nil
	}
	sv, err := s.secretBackend.Get(ctx, "GITHUB_TOKEN", "user", project.CreatedBy)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", false, err
	}
	if err != nil || sv == nil || sv.Value == "" {
		return "", false, nil
	}
	return sv.Value, true, nil
}

// githubCreatorRepoAccess asks GitHub, with the project creator's own
// user-scope GITHUB_TOKEN, what the creator may do on owner/repo. No creator,
// no secret backend or no stored token is a definitive refusal; a secret
// lookup error or an inconclusive GitHub answer is a failed check.
func (s *Server) githubCreatorRepoAccess(ctx context.Context, project *store.Project, installationID int64, owner, repo string) (githubapp.RepoAccess, error) {
	if project.CreatedBy == "" || s.secretBackend == nil {
		return githubapp.RepoAccess{}, githubCreatorTokenMissingErr{
			err: fmt.Errorf("%w: no admin binding and no creator GitHub identity to verify", errGitHubAssociationUnauthorized),
		}
	}
	creatorToken, hasToken, err := s.lookupCreatorGitHubToken(ctx, project)
	if err != nil {
		return githubapp.RepoAccess{}, fmt.Errorf("%w: creator GitHub token lookup: %w", errGitHubAssociationCheckFailed, err)
	}
	if !hasToken {
		return githubapp.RepoAccess{}, githubCreatorTokenMissingErr{
			err: fmt.Errorf("%w: no admin binding and the project creator has no GitHub token to verify repository access", errGitHubAssociationUnauthorized),
		}
	}

	apiBase := s.githubAppAPIBase()
	key := githubAccessCacheKey(project.ID, installationID, apiBase, owner, repo, project.CreatedBy, creatorToken)
	if access, denied, ok := s.githubAccessCache.get(key); ok {
		if denied {
			return githubapp.RepoAccess{}, fmt.Errorf("%w: the project creator's GitHub identity has no access to %s/%s", errGitHubAssociationUnauthorized, owner, repo)
		}
		return access, nil
	}

	check := s.githubRepoAccessCheck
	if check == nil {
		check = githubapp.CheckUserRepoAccess
	}
	access, err := check(ctx, apiBase, creatorToken, owner, repo)
	if errors.Is(err, githubapp.ErrRepoAccessDenied) {
		s.githubAccessCache.put(key, project.ID, githubapp.RepoAccess{}, true)
		return githubapp.RepoAccess{}, fmt.Errorf("%w: the project creator's GitHub identity has no access to %s/%s", errGitHubAssociationUnauthorized, owner, repo)
	}
	if err != nil {
		// Inconclusive: not cached, so the next mint asks again.
		return githubapp.RepoAccess{}, fmt.Errorf("%w: %w", errGitHubAssociationCheckFailed, err)
	}
	s.githubAccessCache.put(key, project.ID, access, false)
	return access, nil
}

// githubAccessCacheKey identifies one access check. The token enters only as
// a hash, so the cache never holds credential material, and a changed token,
// creator, remote or installation is a different entry.
func githubAccessCacheKey(projectID string, installationID int64, apiBase, owner, repo, creatorID, token string) string {
	tokenHash := sha256.Sum256([]byte(token))
	h := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%s\x00%s/%s\x00%s\x00%s",
		projectID, installationID, strings.ToLower(apiBase), strings.ToLower(owner), strings.ToLower(repo), creatorID, hex.EncodeToString(tokenHash[:]))))
	return hex.EncodeToString(h[:])
}

// Access-check cache lifetimes: a grant is reused for a few minutes to keep
// GitHub calls bounded (one per project per window on the creator's own rate
// limit); a denial briefly, so a fixed token is picked up soon.
const (
	githubAccessCacheGrantTTL  = 10 * time.Minute
	githubAccessCacheDenialTTL = time.Minute
	// Read-model-only bounds for creator-access checks triggered by
	// GET /api/v1/projects/{id}/github. Minting never uses these.
	githubReadModelInconclusiveTTL     = 45 * time.Second
	githubReadModelCreatorCheckTimeout = 10 * time.Second
)

// githubReadModelInconclusiveCache is a short read-model-only negative cache
// for inconclusive creator-access checks. The zero value is ready to use.
type githubReadModelInconclusiveCache struct {
	mu      sync.Mutex
	entries map[string]githubReadModelInconclusiveEntry
}

type githubReadModelInconclusiveEntry struct {
	projectID string
	expires   time.Time
}

func (c *githubReadModelInconclusiveCache) recent(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return false
	}
	if !timeNow().Before(e.expires) {
		delete(c.entries, key)
		return false
	}
	return true
}

func (c *githubReadModelInconclusiveCache) put(key, projectID string) {
	c.putWithTTL(key, projectID, githubReadModelInconclusiveTTL)
}

func (c *githubReadModelInconclusiveCache) putWithTTL(key, projectID string, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]githubReadModelInconclusiveEntry)
	}
	now := timeNow()
	for k, e := range c.entries {
		if !now.Before(e.expires) {
			delete(c.entries, k)
		}
	}
	c.entries[key] = githubReadModelInconclusiveEntry{
		projectID: projectID,
		expires:   now.Add(ttl),
	}
}

func (c *githubReadModelInconclusiveCache) invalidateProject(projectID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, e := range c.entries {
		if e.projectID == projectID {
			delete(c.entries, k)
		}
	}
}

// githubRepoAccessCache caches access-check outcomes. The zero value is
// ready to use.
type githubRepoAccessCache struct {
	mu      sync.Mutex
	entries map[string]githubAccessCacheEntry
}

type githubAccessCacheEntry struct {
	projectID string
	access    githubapp.RepoAccess
	denied    bool
	expires   time.Time
}

func (c *githubRepoAccessCache) get(key string) (githubapp.RepoAccess, bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return githubapp.RepoAccess{}, false, false
	}
	if !timeNow().Before(e.expires) {
		delete(c.entries, key)
		return githubapp.RepoAccess{}, false, false
	}
	return e.access, e.denied, true
}

func (c *githubRepoAccessCache) put(key, projectID string, access githubapp.RepoAccess, denied bool) {
	ttl := githubAccessCacheGrantTTL
	if denied {
		ttl = githubAccessCacheDenialTTL
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]githubAccessCacheEntry)
	}
	now := timeNow()
	for k, e := range c.entries {
		if !now.Before(e.expires) {
			delete(c.entries, k)
		}
	}
	c.entries[key] = githubAccessCacheEntry{projectID: projectID, access: access, denied: denied, expires: now.Add(ttl)}
}

// invalidateProject drops every cached outcome for projectID. Called when
// the project's association changes.
func (c *githubRepoAccessCache) invalidateProject(projectID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, e := range c.entries {
		if e.projectID == projectID {
			delete(c.entries, k)
		}
	}
}

// hasUsableStoredGitHubPermissions reports whether stored names at least one
// known permission field with a valid level ("read" or "write"; only "write"
// for workflows).
func hasUsableStoredGitHubPermissions(stored *store.GitHubTokenPermissions) bool {
	if stored == nil {
		return false
	}
	for _, v := range []string{
		stored.Contents,
		stored.PullRequests,
		stored.Issues,
		stored.Metadata,
		stored.Checks,
		stored.Actions,
	} {
		if v == "read" || v == "write" {
			return true
		}
	}
	return stored.Workflows == "write"
}

// effectiveGitHubTokenPermissions computes the effective GitHub App
// installation token permissions for project under grant and the App's
// granted permissions. Both token minting (mintGitHubAppTokenInternal) and
// the project GitHub read model (GET /api/v1/projects/{id}/github) call this
// single helper so reported effective permissions never drift from minted
// tokens.
func effectiveGitHubTokenPermissions(
	project *store.Project,
	grant githubAssociationGrant,
	appPerms map[string]string,
) (perms githubapp.TokenPermissions, usedDefaults bool, ok bool) {
	var stored *store.GitHubTokenPermissions
	if project != nil {
		stored = project.GitHubPermissions
	}
	return githubTokenPermissionsForGrant(stored, grant, appPerms)
}

// githubTokenPermissionsForGrant returns the permission set to request for
// a token minted under grant, from the project's stored permissions or (when
// nothing usable is stored) DefaultTokenPermissions intersected with the App's
// granted permissions:
//
//   - Only the seven known fields are ever requested, each as "read" or
//     "write" (workflows only as "write"); any other stored value is dropped.
//   - "write" survives only when grant.WriteAllowed; otherwise it is
//     lowered to "read", except workflows, which has no "read" level and is
//     dropped. Nothing is ever added above the stored value: when usable
//     stored permissions scope to nothing under grant (workflows alone under
//     a read-only grant), ok is false rather than falling back to defaults.
//   - When nothing usable is stored, DefaultTokenPermissions is intersected
//     with appPermissions (and write fields lowered to read for a pull-only
//     grant). If appPermissions is nil/empty or shares no permissions with
//     the defaults, ok is false with an empty TokenPermissions so the caller
//     fails closed rather than minting an empty-permissions token (which
//     GitHub treats as every installation permission) or requesting more than
//     the App was granted.
func githubTokenPermissionsForGrant(
	stored *store.GitHubTokenPermissions,
	grant githubAssociationGrant,
	appPermissions map[string]string,
) (perms githubapp.TokenPermissions, usedDefaults bool, ok bool) {
	level := func(v string) string {
		switch v {
		case "write":
			if grant.WriteAllowed {
				return "write"
			}
			return "read"
		case "read":
			return "read"
		default:
			return ""
		}
	}
	scope := func(p githubapp.TokenPermissions) githubapp.TokenPermissions {
		return githubapp.TokenPermissions{
			Contents:     level(p.Contents),
			PullRequests: level(p.PullRequests),
			Issues:       level(p.Issues),
			Metadata:     level(p.Metadata),
			Checks:       level(p.Checks),
			Actions:      level(p.Actions),
			Workflows:    githubapp.WriteOnlyLevel(level(p.Workflows)),
		}
	}
	if stored != nil {
		perms = scope(githubapp.TokenPermissions{
			Contents:     stored.Contents,
			PullRequests: stored.PullRequests,
			Issues:       stored.Issues,
			Metadata:     stored.Metadata,
			Checks:       stored.Checks,
			Actions:      stored.Actions,
			Workflows:    stored.Workflows,
		})
	}
	if perms != (githubapp.TokenPermissions{}) {
		return perms, false, true
	}
	if hasUsableStoredGitHubPermissions(stored) {
		return githubapp.TokenPermissions{}, false, false
	}
	perms = scope(githubapp.IntersectTokenPermissions(githubapp.DefaultTokenPermissions(), appPermissions))
	if perms == (githubapp.TokenPermissions{}) {
		return githubapp.TokenPermissions{}, true, false
	}
	return perms, true, true
}

// validGitHubTokenPermissionLevel reports whether v may be stored for a
// project GitHub token permission field.
func validGitHubTokenPermissionLevel(v string) bool {
	return v == "" || v == "read" || v == "write"
}

// validateGitHubTokenPermissions checks every field of a project GitHub token
// permission set. For the first invalid field it returns a client-safe
// message naming the field and its accepted levels.
func validateGitHubTokenPermissions(p store.GitHubTokenPermissions) (string, bool) {
	for _, f := range []struct{ name, value string }{
		{"contents", p.Contents},
		{"pull_requests", p.PullRequests},
		{"issues", p.Issues},
		{"metadata", p.Metadata},
		{"checks", p.Checks},
		{"actions", p.Actions},
	} {
		if !validGitHubTokenPermissionLevel(f.value) {
			return fmt.Sprintf("%s must be \"read\", \"write\" or empty", f.name), false
		}
	}
	if p.Workflows != "" && p.Workflows != "write" {
		return "workflows must be \"write\" or empty: GitHub has no read level for workflows", false
	}
	return "", true
}

// githubAssociationErrorCode maps an authorization error to the project
// GitHub App status error code.
func githubAssociationErrorCode(err error) string {
	if errors.Is(err, errGitHubAssociationCheckFailed) {
		return githubAppErrAssociationCheckFailed
	}
	return githubAppErrAssociationUnauthorized
}

// setGitHubInstallationAssociation records installationID on project with
// an unchecked status and drops cached access outcomes for it.
func (s *Server) setGitHubInstallationAssociation(project *store.Project, installationID int64) {
	id := installationID
	project.GitHubInstallationID = &id
	project.GitHubAppStatus = &store.GitHubAppProjectStatus{
		State:       store.GitHubAppStateUnchecked,
		LastChecked: timeNow(),
	}
	s.invalidateGitHubAssociation(project.ID)
}

// errGitHubTokenSourceDenied refuses a github-token-source-project label.
var errGitHubTokenSourceDenied = errors.New("github token source project not authorized for this agent")

// AuthorizeGitHubTokenSourceProject implements GitHubAppTokenMinter. The
// label is free-form agent input, so it is honoured only when the agent's
// authoritative source user (the terminal user of its provenance chain)
// is active and holds agent.create on sourceProject: the same decision a
// direct agent creation there takes, which would already deliver a token
// from that project's installation. Read access is not enough. Any lookup
// failure refuses. The source project's own association is still checked
// by mintGitHubAppToken.
func (s *Server) AuthorizeGitHubTokenSourceProject(ctx context.Context, agent *store.Agent, sourceProject *store.Project) error {
	if agent == nil || sourceProject == nil || agent.ID == "" || sourceProject.ID == "" {
		return fmt.Errorf("%w: no agent or source project", errGitHubTokenSourceDenied)
	}
	if s.authzService == nil {
		return fmt.Errorf("%w: no authorization service", errGitHubTokenSourceDenied)
	}
	source, err := s.authzService.ExecutionSourceResolver().ResolveExecutionSource(ctx, agent)
	if err != nil || source == nil {
		return fmt.Errorf("%w: agent has no authoritative source user: %v", errGitHubTokenSourceDenied, err)
	}
	if !userAccountActive(source) {
		return fmt.Errorf("%w: source user %s is not active", errGitHubTokenSourceDenied, source.ID)
	}
	identity := NewAuthenticatedUser(source.ID, source.Email, source.DisplayName, source.Role, "")
	if decision := s.agentCreateDecision(ctx, identity, sourceProject.ID); !decision.Allowed {
		return fmt.Errorf("%w: source user %s may not create agents in project %s", errGitHubTokenSourceDenied, source.ID, sourceProject.ID)
	}
	return nil
}

// githubAssociationReportPath is the sub-path of the admin-only
// GET /api/v1/github-app/installations/ subtree serving the association
// report.
const githubAssociationReportPath = "association-report"

// githubAssociationReportEntry is one associated project in the report.
type githubAssociationReportEntry struct {
	ProjectID       string `json:"project_id"`
	ProjectName     string `json:"project_name"`
	GitRemote       string `json:"git_remote"`
	InstallationID  int64  `json:"installation_id"`
	Authorized      bool   `json:"authorized"`
	Basis           string `json:"basis,omitempty"`
	WriteAllowed    bool   `json:"write_allowed"`
	ExtraReposCount int    `json:"extra_repos_count"`
	ErrorCode       string `json:"error_code,omitempty"`
	Reason          string `json:"reason,omitempty"`
}

// Admin association report bounds. A full build enumerates every project
// and may ask GitHub once per associated project (on the creator's own rate
// limit, through the access-check cache), so it is never run per request:
//
//   - The report is cached and reused for githubAssociationReportTTL, the
//     lifetime of a cached grant on the mint path.
//   - It is invalidated per project by the same hook as the mint-path
//     cache (invalidateGitHubAssociation): a project whose association
//     changed is re-evaluated alone at the next read, with no enumeration.
//   - Full builds, whether the cache expired or an admin asked for an
//     explicit refresh (?refresh=true), run at most once per
//     githubAssociationReportMinRebuildInterval hub-wide; an explicit
//     refresh inside the interval is refused with 429 and Retry-After.
//     Concurrent reads share one build.
//   - A build pages through at most githubAssociationReportMaxProjects
//     projects and says when more exist past that (truncated).
//
// The report is informational and never authorizes anything: every mint
// re-runs authorizeGitHubAppAssociation live. Inputs that change without an
// association change (an installation suspended, a binding admin demoted,
// a creator storing a new GitHub token) show in the report after the TTL or
// an explicit refresh, as they do on the mint path's cached grants.
const (
	githubAssociationReportTTL                = githubAccessCacheGrantTTL
	githubAssociationReportMinRebuildInterval = time.Minute
	githubAssociationReportMaxProjects        = 10000
	// githubAssociationReportPageSize is the ListProjects page a build
	// reads at a time; the store caps a page at 1000.
	githubAssociationReportPageSize = 500
)

// errGitHubAssociationReportRateLimited refuses a full report build inside
// githubAssociationReportMinRebuildInterval.
var errGitHubAssociationReportRateLimited = errors.New("github app association report rebuild rate limited")

// githubAssociationReport is one served association report.
type githubAssociationReport struct {
	Entries     []githubAssociationReportEntry
	GeneratedAt time.Time
	Truncated   bool
}

// githubAssociationReportCache holds the last association report. The zero
// value is empty and ready to use.
type githubAssociationReportCache struct {
	// buildMu serializes reads that build or update the report, so
	// concurrent reads share one build. It is never held by invalidate,
	// so an association change does not wait for GitHub.
	buildMu sync.Mutex

	mu            sync.Mutex
	valid         bool
	entries       map[string]githubAssociationReportEntry // by project ID
	generatedAt   time.Time
	lastFullBuild time.Time
	truncated     bool
	seq           uint64
	dirty         map[string]uint64 // project ID -> seq of its latest invalidation

	// maxProjects overrides githubAssociationReportMaxProjects when
	// positive (tests).
	maxProjects int
}

// invalidate marks projectID for re-evaluation at the next read.
func (c *githubAssociationReportCache) invalidate(projectID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dirty == nil {
		c.dirty = make(map[string]uint64)
	}
	c.seq++
	c.dirty[projectID] = c.seq
}

// invalidateGitHubAssociation drops every cached association outcome for
// projectID: the mint path's access checks, cached installation tokens, and
// the admin report's entry. Every association change goes through here.
func (s *Server) invalidateGitHubAssociation(projectID string) {
	s.githubAccessCache.invalidateProject(projectID)
	s.githubReadModelInconclusive.invalidateProject(projectID)
	s.githubExtraReposInconclusive.invalidateProject(projectID)
	s.githubTokenCache.invalidateProject(projectID)
	s.githubAssociationReportCache.invalidate(projectID)
	s.githubAssociationRefusalLog.clear(projectID)
}

// githubAssociationReportEntryFor evaluates p against
// authorizeGitHubAppAssociation, without changing anything.
func (s *Server) githubAssociationReportEntryFor(ctx context.Context, p *store.Project) githubAssociationReportEntry {
	e := githubAssociationReportEntry{
		ProjectID:       p.ID,
		ProjectName:     p.Name,
		GitRemote:       p.GitRemote,
		InstallationID:  *p.GitHubInstallationID,
		ExtraReposCount: len(p.GitHubExtraRepos),
	}
	grant, authzErr := s.authorizeGitHubAppAssociation(ctx, p, *p.GitHubInstallationID)
	if authzErr != nil {
		e.ErrorCode = githubAssociationErrorCode(authzErr)
		e.Reason = authzErr.Error()
	} else {
		e.Authorized = true
		e.Basis = grant.Basis
		e.WriteAllowed = grant.WriteAllowed
	}
	return e
}

// githubAssociationReport returns the report of every project associated
// with a GitHub App installation, evaluated against
// authorizeGitHubAppAssociation without changing anything. Admins use it to
// find associations (including ones recorded before the check existed) that
// no longer yield a token, and fix them by an admin binding or the creator
// storing a GitHub token.
//
// It serves the cached report when it is still fresh, re-evaluating only
// projects invalidated since; otherwise, or when refresh is set, it builds
// the report again, subject to the rebuild interval. A refused rebuild
// returns errGitHubAssociationReportRateLimited and the wait.
func (s *Server) githubAssociationReport(ctx context.Context, refresh bool) (githubAssociationReport, time.Duration, error) {
	c := &s.githubAssociationReportCache
	c.buildMu.Lock()
	defer c.buildMu.Unlock()

	now := timeNow()
	c.mu.Lock()
	valid := c.valid
	fresh := valid && now.Before(c.generatedAt.Add(githubAssociationReportTTL))
	nextBuild := c.lastFullBuild.Add(githubAssociationReportMinRebuildInterval)
	limited := !c.lastFullBuild.IsZero() && now.Before(nextBuild)
	startSeq := c.seq
	dirty := make([]string, 0, len(c.dirty))
	for id := range c.dirty {
		dirty = append(dirty, id)
	}
	c.mu.Unlock()

	switch {
	case refresh || !fresh:
		if limited && (refresh || !valid) {
			return githubAssociationReport{}, nextBuild.Sub(now), errGitHubAssociationReportRateLimited
		}
		if !limited {
			if err := s.buildGitHubAssociationReport(ctx, now, startSeq); err != nil {
				return githubAssociationReport{}, 0, err
			}
			break
		}
		// Expired but inside the rebuild interval (the clock moved
		// past the TTL early): serve the last report, updated below.
		fallthrough
	default:
		if err := s.updateGitHubAssociationReport(ctx, dirty, startSeq); err != nil {
			return githubAssociationReport{}, 0, err
		}
	}
	return c.snapshot(), 0, nil
}

// buildGitHubAssociationReport enumerates the associated projects and
// replaces the cached report. Invalidations made during the build stay
// pending, so the next read re-evaluates those projects. A build whose
// context ends commits nothing.
func (s *Server) buildGitHubAssociationReport(ctx context.Context, now time.Time, startSeq uint64) error {
	limit := s.githubAssociationReportCache.maxProjects
	if limit <= 0 {
		limit = githubAssociationReportMaxProjects
	}
	entries := make(map[string]githubAssociationReportEntry)
	listed, truncated, cursor := 0, false, ""
pages:
	for {
		// A cancelled request turns every remaining check into a refusal;
		// commit nothing, so the cache keeps no such entries and the
		// rebuild interval is not used up.
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := s.store.ListProjects(ctx, store.ProjectFilter{}, store.ListOptions{
			Limit:          githubAssociationReportPageSize,
			Cursor:         cursor,
			SkipTotalCount: true,
		})
		if err != nil {
			return err
		}
		for i := range page.Items {
			if listed == limit {
				truncated = true
				break pages
			}
			listed++
			p := &page.Items[i]
			if p.GitHubInstallationID == nil {
				continue
			}
			entries[p.ID] = s.githubAssociationReportEntryFor(ctx, p)
		}
		if page.NextCursor == "" {
			break
		}
		if listed == limit {
			// More projects exist past the cap.
			truncated = true
			break
		}
		cursor = page.NextCursor
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c := &s.githubAssociationReportCache
	c.mu.Lock()
	defer c.mu.Unlock()
	c.valid = true
	c.entries = entries
	c.generatedAt = now
	c.lastFullBuild = now
	c.truncated = truncated
	c.clearDirtyLocked(startSeq)
	return nil
}

// updateGitHubAssociationReport re-evaluates the invalidated projects of
// the cached report: a project that no longer exists or has no
// installation leaves the report, any other is evaluated again.
func (s *Server) updateGitHubAssociationReport(ctx context.Context, dirty []string, startSeq uint64) error {
	if len(dirty) == 0 {
		return nil
	}
	updated := make(map[string]*githubAssociationReportEntry, len(dirty))
	for _, id := range dirty {
		p, err := s.store.GetProject(ctx, id)
		if errors.Is(err, store.ErrNotFound) || (err == nil && (p == nil || p.GitHubInstallationID == nil)) {
			updated[id] = nil
			continue
		}
		if err != nil {
			return err
		}
		e := s.githubAssociationReportEntryFor(ctx, p)
		updated[id] = &e
	}
	// As in a full build: a cancelled request commits nothing and the
	// invalidations stay pending.
	if err := ctx.Err(); err != nil {
		return err
	}
	c := &s.githubAssociationReportCache
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]githubAssociationReportEntry)
	}
	for id, e := range updated {
		if e == nil {
			delete(c.entries, id)
		} else {
			c.entries[id] = *e
		}
	}
	c.clearDirtyLocked(startSeq)
	return nil
}

// clearDirtyLocked drops invalidations made at or before seq. c.mu is held.
func (c *githubAssociationReportCache) clearDirtyLocked(seq uint64) {
	for id, at := range c.dirty {
		if at <= seq {
			delete(c.dirty, id)
		}
	}
}

// snapshot returns the cached report, entries ordered by project name and
// ID.
func (c *githubAssociationReportCache) snapshot() githubAssociationReport {
	c.mu.Lock()
	defer c.mu.Unlock()
	entries := make([]githubAssociationReportEntry, 0, len(c.entries))
	for _, e := range c.entries {
		entries = append(entries, e)
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].ProjectName != entries[j].ProjectName {
			return entries[i].ProjectName < entries[j].ProjectName
		}
		return entries[i].ProjectID < entries[j].ProjectID
	})
	return githubAssociationReport{Entries: entries, GeneratedAt: c.generatedAt, Truncated: c.truncated}
}

// lookupFreshProject returns a fresh, non-dirty cached association report
// entry for projectID and installationID when one is present, without
// triggering a report build.
func (c *githubAssociationReportCache) lookupFreshProject(projectID string, installationID int64, now time.Time) (githubAssociationReportEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.valid || !now.Before(c.generatedAt.Add(githubAssociationReportTTL)) {
		return githubAssociationReportEntry{}, false
	}
	if c.dirty[projectID] != 0 {
		return githubAssociationReportEntry{}, false
	}
	e, ok := c.entries[projectID]
	if !ok || e.InstallationID != installationID {
		return githubAssociationReportEntry{}, false
	}
	return e, true
}

// githubAssociationCachedEval is the outcome of evaluating a project's GitHub
// App association through the shared cached evaluator.
type githubAssociationCachedEval struct {
	InstallationID        *int64
	AccountLogin          string
	Authorized            bool
	Verified              bool
	CreatorAccessUncached bool
	Basis                 string
	WriteAllowed          bool
	ErrorCode             string
	Reason                string
}

// evaluateGitHubAssociationCached is the single cached association evaluator
// shared by trigger authoring (hasAuthorizedGitHubAssociationCached, with
// allowCreatorCheck=false) and the project GitHub read model
// (GET /api/v1/projects/{id}/github, with allowCreatorCheck=true).
//
//  1. Unassociated projects return Authorized=false, Verified=true.
//  2. When githubAssociationReportCache holds a fresh, non-dirty entry for
//     project.ID on its current installation, authorized entries and
//     check_failed entries answer directly; non-authorized entries also answer
//     directly when allowCreatorCheck=false, while allowCreatorCheck=true falls
//     through so unverified no-token states and specific denial reasons do not
//     depend on report-cache warmth.
//  3. With allowCreatorCheck=true, evaluation delegates to
//     evaluateGitHubAssociationReadModel, which runs
//     authorizeGitHubAppAssociation itself inside the singleflight /
//     detached-context / inconclusive negative-cache wrapper (mapping missing
//     creator tokens, inconclusive failures, unexpected errors, panics, and
//     cancelled caller contexts to Verified=false, ErrorCode=association_unverified).
//  4. With allowCreatorCheck=false (trigger authoring), local checks run
//     without any outbound GitHub HTTP call: host, active installation matching
//     owner, admin binding, and in-memory githubAccessCache lookup, returning
//     CreatorAccessUncached=true when cold so trigger authoring can preserve its
//     cold-cache UX guard.
func (s *Server) evaluateGitHubAssociationCached(
	ctx context.Context,
	project *store.Project,
	allowCreatorCheck bool,
) (githubAssociationCachedEval, error) {
	if project == nil || project.GitHubInstallationID == nil || *project.GitHubInstallationID <= 0 {
		return githubAssociationCachedEval{Verified: true}, nil
	}
	instID := *project.GitHubInstallationID
	eval := githubAssociationCachedEval{
		InstallationID: &instID,
	}

	inst, instErr := s.store.GetGitHubInstallation(ctx, instID)
	if instErr == nil && inst != nil {
		eval.AccountLogin = inst.AccountLogin
	}

	if entry, ok := s.githubAssociationReportCache.lookupFreshProject(project.ID, instID, timeNow()); ok {
		if entry.Authorized {
			eval.Authorized = true
			eval.Verified = true
			eval.Basis = entry.Basis
			eval.WriteAllowed = entry.WriteAllowed
			return eval, nil
		}
		if entry.ErrorCode == githubAppErrAssociationCheckFailed {
			eval.Verified = false
			eval.ErrorCode = githubAppErrAssociationUnverified
			eval.Reason = githubAppStatusMessage(githubAppErrAssociationCheckFailed)
			return eval, nil
		}
		if !allowCreatorCheck {
			eval.Verified = true
			eval.ErrorCode = entry.ErrorCode
			if eval.ErrorCode == "" {
				eval.ErrorCode = githubAppErrAssociationUnauthorized
			}
			eval.Reason = githubAppStatusMessage(githubAppErrAssociationUnauthorized)
			return eval, nil
		}
	}

	if allowCreatorCheck {
		return s.evaluateGitHubAssociationReadModel(ctx, project, instID, eval)
	}

	if project.GitHubAppStatus != nil &&
		project.GitHubAppStatus.State == store.GitHubAppStateError &&
		project.GitHubAppStatus.ErrorCode == githubAppErrAssociationUnauthorized {
		eval.Verified = true
		eval.ErrorCode = githubAppErrAssociationUnauthorized
		eval.Reason = githubAppStatusMessage(githubAppErrAssociationUnauthorized)
		return eval, nil
	}

	host := s.githubAppWebHost()
	owner, repo, ok := githubapp.RemoteOwnerRepo(project.GitRemote, host)
	if !ok {
		eval.Verified = true
		eval.ErrorCode = githubAppErrAssociationUnauthorized
		eval.Reason = fmt.Sprintf("the project's git remote is not an owner/repo on the configured GitHub host %q", host)
		return eval, nil
	}

	if instErr != nil {
		if errors.Is(instErr, store.ErrNotFound) {
			eval.Verified = true
			eval.ErrorCode = githubAppErrAssociationUnauthorized
			eval.Reason = fmt.Sprintf("installation %d not found", instID)
			return eval, nil
		}
		eval.Verified = false
		eval.ErrorCode = githubAppErrAssociationUnverified
		eval.Reason = githubAppStatusMessage(githubAppErrAssociationCheckFailed)
		return eval, instErr
	}
	if inst == nil || inst.Status != store.GitHubInstallationStatusActive {
		status := "missing"
		if inst != nil {
			status = inst.Status
		}
		eval.Verified = true
		eval.ErrorCode = githubAppErrAssociationUnauthorized
		eval.Reason = fmt.Sprintf("installation %d is %s", instID, status)
		return eval, nil
	}
	if inst.AccountLogin == "" || !strings.EqualFold(inst.AccountLogin, owner) {
		eval.Verified = true
		eval.ErrorCode = githubAppErrAssociationUnauthorized
		eval.Reason = fmt.Sprintf("installation %d belongs to account %q, not the remote owner %q", instID, inst.AccountLogin, owner)
		return eval, nil
	}

	bound, err := s.githubAdminBindingValid(ctx, project, instID)
	if err != nil {
		eval.Verified = false
		eval.ErrorCode = githubAppErrAssociationUnverified
		eval.Reason = githubAppStatusMessage(githubAppErrAssociationCheckFailed)
		if ctx.Err() != nil {
			return eval, ctx.Err()
		}
		return eval, err
	}
	if bound {
		eval.Authorized = true
		eval.Verified = true
		eval.Basis = githubAssociationBasisAdminBinding
		eval.WriteAllowed = true
		return eval, nil
	}

	creatorToken, hasToken, err := s.lookupCreatorGitHubToken(ctx, project)
	if err != nil {
		eval.Verified = false
		eval.ErrorCode = githubAppErrAssociationUnverified
		eval.Reason = githubAppStatusMessage(githubAppErrAssociationCheckFailed)
		if ctx.Err() != nil {
			return eval, ctx.Err()
		}
		return eval, err
	}
	if !hasToken {
		eval.Verified = false
		eval.ErrorCode = githubAppErrAssociationUnverified
		eval.Reason = "No admin binding and the project creator has no stored GitHub token to verify repository access."
		return eval, nil
	}

	key := githubAccessCacheKey(project.ID, instID, s.githubAppAPIBase(), owner, repo, project.CreatedBy, creatorToken)
	if access, denied, cached := s.githubAccessCache.get(key); cached {
		if denied || (!access.Push && !access.Pull) {
			eval.Verified = true
			eval.ErrorCode = githubAppErrAssociationUnauthorized
			eval.Reason = fmt.Sprintf("the project creator's GitHub identity has no access to %s/%s", owner, repo)
			return eval, nil
		}
		eval.Authorized = true
		eval.Verified = true
		if access.Push {
			eval.Basis = githubAssociationBasisCreatorPush
			eval.WriteAllowed = true
		} else {
			eval.Basis = githubAssociationBasisCreatorPull
			eval.WriteAllowed = false
		}
		return eval, nil
	}

	// Narrow cold-cache creator-proof case for non-calling paths: local checks
	// passed and creator holds a GITHUB_TOKEN, but access is not cached.
	eval.Verified = false
	eval.CreatorAccessUncached = true
	eval.ErrorCode = githubAppErrAssociationUnverified
	return eval, nil
}

// evaluateGitHubAssociationReadModel evaluates a project's GitHub App
// association for GET /api/v1/projects/{id}/github by running
// authorizeGitHubAppAssociation itself inside the read-model singleflight,
// detached-context, and inconclusive negative-cache wrapper. Running the
// authoritative check avoids duplicating association steps while keeping
// read-model requests bounded and non-blocking on caller cancellation.
func (s *Server) evaluateGitHubAssociationReadModel(
	ctx context.Context,
	project *store.Project,
	instID int64,
	eval githubAssociationCachedEval,
) (githubAssociationCachedEval, error) {
	// Pre-check creator token so the singleflight / negative-cache key tracks
	// token changes (rotating a token bypasses any stale negative-cache entry).
	creatorToken, _, _ := s.lookupCreatorGitHubToken(ctx, project)
	owner, repo, _ := githubapp.RemoteOwnerRepo(project.GitRemote, s.githubAppWebHost())
	if owner == "" && repo == "" {
		owner = project.GitRemote
	}
	key := githubAccessCacheKey(project.ID, instID, s.githubAppAPIBase(), owner, repo, project.CreatedBy, creatorToken)
	if s.githubReadModelInconclusive.recent(key) {
		eval.Verified = false
		eval.ErrorCode = githubAppErrAssociationUnverified
		eval.Reason = githubAppStatusMessage(githubAppErrAssociationCheckFailed)
		return eval, nil
	}
	ch := s.githubReadModelSF.DoChan(key, func() (res any, err error) {
		defer func() {
			if r := recover(); r != nil {
				slog.ErrorContext(ctx, "Panic recovered in GitHub App association read-model check",
					"project_id", project.ID, "panic_type", fmt.Sprintf("%T", r))
				s.githubReadModelInconclusive.put(key, project.ID)
				res = githubAssociationGrant{}
				err = fmt.Errorf("%w: internal error", errGitHubAssociationCheckFailed)
			}
		}()
		if s.githubReadModelInconclusive.recent(key) {
			return githubAssociationGrant{}, errGitHubAssociationCheckFailed
		}
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), githubReadModelCreatorCheckTimeout)
		defer cancel()
		grant, err := s.authorizeGitHubAppAssociation(cctx, project, instID)
		if errors.Is(err, errGitHubAssociationCheckFailed) {
			s.githubReadModelInconclusive.put(key, project.ID)
		}
		return grant, err
	})
	var (
		v        any
		authzErr error
	)
	select {
	case res := <-ch:
		v, authzErr = res.Val, res.Err
	case <-ctx.Done():
		eval.Verified = false
		eval.ErrorCode = githubAppErrAssociationUnverified
		eval.Reason = githubAppStatusMessage(githubAppErrAssociationCheckFailed)
		return eval, nil
	}
	if authzErr != nil {
		if errors.Is(authzErr, errGitHubCreatorTokenMissing) {
			eval.Verified = false
			eval.ErrorCode = githubAppErrAssociationUnverified
			eval.Reason = "No admin binding and the project creator has no stored GitHub token to verify repository access."
			return eval, nil
		}
		if errors.Is(authzErr, errGitHubAssociationUnauthorized) {
			eval.Verified = true
			eval.ErrorCode = githubAppErrAssociationUnauthorized
			eval.Reason = strings.TrimPrefix(authzErr.Error(), errGitHubAssociationUnauthorized.Error()+": ")
			return eval, nil
		}
		// errGitHubAssociationCheckFailed or any unexpected error outside both
		// sentinels maps to unverified with fixed safe text (never a verified
		// refusal with raw internal error details).
		eval.Verified = false
		eval.ErrorCode = githubAppErrAssociationUnverified
		eval.Reason = githubAppStatusMessage(githubAppErrAssociationCheckFailed)
		return eval, nil
	}
	grant, _ := v.(githubAssociationGrant)
	eval.Authorized = true
	eval.Verified = true
	eval.Basis = grant.Basis
	eval.WriteAllowed = grant.WriteAllowed
	return eval, nil
}

// hasAuthorizedGitHubAssociationCached evaluates whether project has an
// authorized GitHub App installation association for Stage 3 trigger authoring
// (create, dispatch-affecting PATCH, and resume; design §4.2) WITHOUT making
// any outbound GitHub HTTP call.
func (s *Server) hasAuthorizedGitHubAssociationCached(ctx context.Context, project *store.Project) (bool, error) {
	eval, err := s.evaluateGitHubAssociationCached(ctx, project, false)
	if err != nil {
		return false, err
	}
	if eval.Authorized {
		return true, nil
	}
	// Preserve trigger authoring's cold-cache UX guard: when local checks pass
	// and the creator holds a GITHUB_TOKEN but access is not yet cached, accept
	// without calling GitHub; AuthorizeEventSource re-checks live at fire time.
	if eval.CreatorAccessUncached {
		return true, nil
	}
	return false, nil
}

// clearProjectGitHubAssociationErrorStatus resets project.GitHubAppStatus back
// to ok when a live association check succeeds on a project whose stored status
// still carries an association_* error, matching a successful token mint so a
// stale association_unauthorized no longer blocks cold-cache trigger authoring.
func (s *Server) clearProjectGitHubAssociationErrorStatus(ctx context.Context, project *store.Project) {
	if project == nil || project.GitHubAppStatus == nil {
		return
	}
	if !strings.HasPrefix(project.GitHubAppStatus.ErrorCode, "association_") {
		return
	}
	now := timeNow()
	project.GitHubAppStatus = &store.GitHubAppProjectStatus{
		State:         store.GitHubAppStateOK,
		LastTokenMint: project.GitHubAppStatus.LastTokenMint,
		LastChecked:   now,
	}
	if err := s.store.UpdateProjectGitHubAppStatus(ctx, project.ID, project.GitHubAppStatus); err != nil {
		slog.WarnContext(ctx, "Failed to clear project GitHub App association error status",
			"project_id", project.ID, "error", err)
		return
	}
	if s.events != nil {
		s.events.PublishProjectUpdated(ctx, project)
	}
}

const (
	// githubAssociationRefusalLogMaxEntries caps the number of projects tracked
	// for association-refusal log deduplication so memory stays bounded.
	githubAssociationRefusalLogMaxEntries = 4096
	// githubAssociationRefusalLogTTL prunes refusal state for projects that have
	// stopped polling, preventing unbounded per-project retention.
	githubAssociationRefusalLogTTL = 24 * time.Hour
)

type githubAssociationRefusalEntry struct {
	installationID int64
	reason         string
	lastSeen       time.Time
}

// githubAssociationRefusalLog suppresses repeated identical association-refusal
// warnings for the same (project, installation, reason) while logging on every
// state change (first refusal, changed installation or reason, or re-refusal
// after recovery/invalidation). The zero value is ready to use.
type githubAssociationRefusalLog struct {
	mu      sync.Mutex
	entries map[string]githubAssociationRefusalEntry

	// maxEntries and ttl override the package defaults when positive (tests).
	maxEntries int
	ttl        time.Duration
}

// shouldLog reports whether a refusal warning for (projectID, installationID, reason)
// should be emitted now and updates the tracked state.
func (l *githubAssociationRefusalLog) shouldLog(projectID string, installationID int64, reason string) bool {
	now := timeNow()
	maxEntries := l.maxEntries
	if maxEntries <= 0 {
		maxEntries = githubAssociationRefusalLogMaxEntries
	}
	ttl := l.ttl
	if ttl <= 0 {
		ttl = githubAssociationRefusalLogTTL
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if e, ok := l.entries[projectID]; ok {
		if e.installationID == installationID && e.reason == reason && now.Sub(e.lastSeen) < ttl {
			e.lastSeen = now
			l.entries[projectID] = e
			return false
		}
	}

	if l.entries == nil {
		l.entries = make(map[string]githubAssociationRefusalEntry)
	}

	// Prune idle entries on state-change writes so inactive/deleted projects
	// do not accumulate indefinitely.
	for k, e := range l.entries {
		if now.Sub(e.lastSeen) >= ttl {
			delete(l.entries, k)
		}
	}

	// If still at capacity for a new project key, evict the least-recently-seen entry.
	if _, exists := l.entries[projectID]; !exists && len(l.entries) >= maxEntries {
		var oldestKey string
		var oldestTime time.Time
		first := true
		for k, e := range l.entries {
			if first || e.lastSeen.Before(oldestTime) {
				oldestKey = k
				oldestTime = e.lastSeen
				first = false
			}
		}
		if !first {
			delete(l.entries, oldestKey)
		}
	}

	l.entries[projectID] = githubAssociationRefusalEntry{
		installationID: installationID,
		reason:         reason,
		lastSeen:       now,
	}
	return true
}

// clear removes any tracked refusal state for projectID so a subsequent refusal
// is logged again.
func (l *githubAssociationRefusalLog) clear(projectID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.entries, projectID)
}
