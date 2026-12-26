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
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/githubfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/githubapp"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmauth"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// SecretKeyGitHubScopeKey is the dedicated hub purpose key name used to
// HMAC-key GitHub credential scope identifiers ("secret:<hmac16(token)>") so
// DB/cache rows cannot be used to confirm a guessed PAT offline.
const SecretKeyGitHubScopeKey = "github_scope_hmac_key"

// initGitHubScopeKey loads or creates the dedicated GitHub credential scope
// HMAC key through the Hub's purpose-key mechanism (signing ring in keyring
// mode; ensureSigningKey in legacy mode).
//
// Keyring rotation: in keyring mode, secretCredentialScope derives the HMAC
// from the signing ring's active generation. Rotating the active generation
// therefore changes every "secret:<hmac>" scope and orphans older DB cache rows
// until PurgeExpired sweeps them. Because retiring old generations is the point
// of keyring rotation (no single generation is guaranteed to remain across
// rotations), this one-time cache miss on rotation is accepted as the safe
// direction — it never causes cross-principal collisions or weaker keying.
//
// Fail-closed keying (no unkeyed SHA-256 fallback): because scopes are
// persisted in github_resolution_cache, falling back to unkeyed SHA-256 would
// allow offline PAT confirmation from DB rows. On deployments that require a
// stable signing key (GCP secret backend or RequireStableSigningKey), a missing
// key fails startup. On non-strict deployments (e.g. dev/workstation), an
// ephemeral random 32-byte per-process key is generated (matching
// initPortViewKey): cache entries are still HMAC-keyed and only miss across
// restarts or replicas.
func (s *Server) initGitHubScopeKey(ctx context.Context) error {
	if s.keyringManaged() {
		keys, err := s.managedCapabilityKeys(SecretKeyGitHubScopeKey)
		if err != nil {
			return err
		}
		s.mu.Lock()
		s.githubScopeKeys = keys
		s.mu.Unlock()
		return nil
	}
	key, err := s.ensureSigningKey(ctx, SecretKeyGitHubScopeKey, nil)
	if err == nil && len(key) == 0 {
		err = fmt.Errorf("github scope HMAC key resolved to an empty value")
	}
	if err != nil {
		_, isGCPBackend := s.secretBackend.(*secret.GCPBackend)
		if isGCPBackend || s.config.RequireStableSigningKey {
			return fmt.Errorf("github scope HMAC key: %w", err)
		}
		slog.Warn("GitHub scope HMAC key could not be loaded or persisted; using an ephemeral in-memory key "+
			"(secret-scoped GitHub cache entries will not be shared across replicas or restarts)", "error", err)
		key = make([]byte, 32)
		if _, rerr := rand.Read(key); rerr != nil {
			return fmt.Errorf("generate ephemeral github scope HMAC key: %w", rerr)
		}
		s.recordSigningKeySource(SecretKeyGitHubScopeKey, signingKeySourceEphemeral)
	}
	s.mu.Lock()
	s.githubScopeKeys = fixedCapabilityKeys(key)
	s.mu.Unlock()
	return nil
}

func (s *Server) githubScopeCapabilityKeys() capabilityKeys {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.githubScopeKeys
}

// Minter mints short-lived provider credentials (such as GitHub App
// installation tokens) for a project and target repository. Returning
// (cred, true, nil) selects cred; returning (_, false, nil) means no minted
// credential applies; returning (_, false, err) records a non-secret mint
// failure hint and falls through to the provider default key or anonymous.
type Minter interface {
	Mint(ctx context.Context, project *store.Project, repo scm.Repo) (scmfetch.Credential, bool, error)
}

var errGitHubAppMintFailed = errors.New("GitHub App token could not be minted")

// scmMintFailureHint returns a fixed, caller-safe diagnostic hint when a
// provider Minter fails. Raw mint errors stay in server logs.
func scmMintFailureHint(provider scm.Provider) string {
	if provider == scm.GitHub {
		return "GitHub App token could not be minted"
	}
	return provider.DisplayName() + " token could not be minted"
}

// githubAppMinter is the GitHub App installation token Minter.
type githubAppMinter struct {
	srv             *Server
	appPermissions  *githubapp.TokenPermissions
	allowExtraRepos bool
}

func (m *githubAppMinter) Mint(ctx context.Context, project *store.Project, repo scm.Repo) (scmfetch.Credential, bool, error) {
	if project == nil || project.GitHubInstallationID == nil || repo.Provider != scm.GitHub || len(repo.Path) != 2 {
		return scmfetch.Credential{}, false, nil
	}
	owner, repoName := repo.Path[0], repo.Path[1]
	// Each project's GitHub App token is strictly repository-scoped to the
	// project's associated git remote (grant.Repo). Only mint/use the App
	// credential when the requested owner/repo matches that associated repo
	// (or, when allowExtraRepos is opted in by Hub-side gh:// skill
	// resolution, a valid extra read-only repository of the project), and
	// include the repo slug in the credential scope
	// ("app:<installationID>:<lower(owner/repo)>") so distinct projects on
	// the same installation never share cache rows, denial memos, or
	// cooldowns across different repositories.
	projOwner, projRepo, remoteOK := githubapp.RemoteOwnerRepo(project.GitRemote, m.srv.githubAppWebHost())
	if !remoteOK {
		return scmfetch.Credential{}, false, errGitHubAppMintFailed
	}
	if strings.EqualFold(projOwner, owner) && strings.EqualFold(projRepo, repoName) {
		var (
			token   string
			mintErr error
		)
		if m.appPermissions != nil {
			token, _, mintErr = m.srv.MintGitHubAppTokenWithPermissions(ctx, project, *m.appPermissions)
		} else {
			token, _, mintErr = m.srv.MintGitHubAppTokenForProject(ctx, project)
		}
		if mintErr == nil && token != "" {
			return scmfetch.Credential{
				Token: token,
				Scope: "app:" + strconv.FormatInt(*project.GitHubInstallationID, 10) + ":" +
					strings.ToLower(projOwner) + "/" + strings.ToLower(projRepo),
				Kind: scmfetch.CredAppInstallation,
			}, true, nil
		}
		if mintErr != nil {
			if m.srv.resourceLog != nil {
				m.srv.resourceLog.Warn("GitHub App token mint failed; falling through to fallback credential",
					"projectID", project.ID, "installationID", *project.GitHubInstallationID, "error", mintErr)
			}
			return scmfetch.Credential{}, false, errGitHubAppMintFailed
		}
		return scmfetch.Credential{}, false, nil
	}
	if m.allowExtraRepos && projectHasActiveExtraRepo(project, owner, repoName) {
		token, _, repos, mintErr := m.srv.MintGitHubAppExtraReadToken(ctx, project)
		if mintErr == nil && token != "" && extraReposListContains(repos, owner, repoName) {
			return scmfetch.Credential{
				Token: token,
				Scope: "app:" + strconv.FormatInt(*project.GitHubInstallationID, 10) + ":" +
					strings.ToLower(owner) + "/" + strings.ToLower(repoName),
				Kind: scmfetch.CredAppInstallation,
			}, true, nil
		}
		if mintErr != nil && !errors.Is(mintErr, ErrExtraReposDisabled) && !errors.Is(mintErr, ErrNoExtraRepos) {
			if m.srv.resourceLog != nil {
				m.srv.resourceLog.Warn("GitHub App extra-read token mint failed; falling through to fallback credential",
					"projectID", project.ID, "installationID", *project.GitHubInstallationID, "error", mintErr)
			}
			return scmfetch.Credential{}, false, errGitHubAppMintFailed
		}
	}
	return scmfetch.Credential{}, false, nil
}

func (s *Server) scmMinterFor(provider scm.Provider, r scmCredRequest) Minter {
	switch provider {
	case scm.GitHub:
		return &githubAppMinter{
			srv:             s,
			appPermissions:  r.AppPermissions,
			allowExtraRepos: r.AllowExtraRepos,
		}
	default:
		return nil
	}
}

// scmScopeUserThenHub is an internal scope sentinel for pre-project imports
// (POST /api/v1/projects/import) where no project exists yet. It cascades:
// (1) importing user's secrets (strict principal binding requester == user),
// (2) Hub/global secrets, (3) anonymous.
const scmScopeUserThenHub = "user_then_hub"

// scmCredRequest identifies the resource scope, SCM repository, and caller
// for unified Hub SCM credential resolution.
type scmCredRequest struct {
	Repo            scm.Repo
	Scope           string // store.TemplateScopeProject | store.TemplateScopeGlobal | store.TemplateScopeUser
	ScopeID         string
	Requester       UserIdentity                // optional; defaults to GetUserIdentityFromContext(ctx)
	Quiet           bool                        // log credential selection at Debug instead of Info
	AppPermissions  *githubapp.TokenPermissions // optional; GitHub App minter only
	AllowExtraRepos bool                        // opt-in for Hub-side gh:// skill resolution; GitHub App minter only
}

// scmCredential resolves the SCM credential and principal scope for a Hub fetch
// following the unified precedence for r.Repo.Provider:
//
//   - project: scmauth.Keys(repo) (deepest-first) > Minter (GitHub App only) > scmauth.DefaultKey(provider) > anon
//   - global (hub): hub secret scmauth.Keys(repo) > scmauth.DefaultKey(provider) > anon
//   - user: user secret scmauth.Keys(repo) > scmauth.DefaultKey(provider) > anon (only when requester == user)
//
// Keys are built exclusively from r.Repo.Provider so a credential for one
// provider is never looked up for another.
func (s *Server) scmCredential(ctx context.Context, r scmCredRequest) scmfetch.Credential {
	if !r.Repo.Provider.Valid() || len(r.Repo.Path) < 2 {
		return scmfetch.Credential{Scope: scmfetch.AnonScope, Kind: scmfetch.CredAnonymous}
	}
	for _, seg := range r.Repo.Path {
		if seg == "" {
			return scmfetch.Credential{Scope: scmfetch.AnonScope, Kind: scmfetch.CredAnonymous}
		}
	}

	switch r.Scope {
	case store.TemplateScopeProject:
		if r.ScopeID == "" {
			return scmfetch.Credential{Scope: scmfetch.AnonScope, Kind: scmfetch.CredAnonymous}
		}
		return s.projectSCMCredential(ctx, r)
	case store.TemplateScopeGlobal:
		return s.scopedSCMCredential(ctx, secret.ScopeHub, s.HubID(), r.Repo, r.Quiet)
	case store.TemplateScopeUser:
		user := r.Requester
		if user == nil {
			user = GetUserIdentityFromContext(ctx)
		}
		if r.ScopeID == "" || user == nil || user.ID() != r.ScopeID {
			return scmfetch.Credential{Scope: scmfetch.AnonScope, Kind: scmfetch.CredAnonymous}
		}
		return s.scopedSCMCredential(ctx, secret.ScopeUser, r.ScopeID, r.Repo, r.Quiet)
	case scmScopeUserThenHub:
		return preProjectSCMCredential(s, ctx, r)
	}
	return scmfetch.Credential{Scope: scmfetch.AnonScope, Kind: scmfetch.CredAnonymous}
}

// preProjectSCMCredential implements the user-then-hub credential cascade for
// pre-project imports: importing user's secrets (strict principal binding),
// then Hub/global secrets, then anonymous. Fails closed to anonymous if no
// authenticated user identity is present or if ScopeID does not match the
// requester.
func preProjectSCMCredential(s *Server, ctx context.Context, r scmCredRequest) scmfetch.Credential {
	user := r.Requester
	if user == nil {
		user = GetUserIdentityFromContext(ctx)
	}
	if user == nil || user.ID() == "" || (r.ScopeID != "" && user.ID() != r.ScopeID) {
		return scmfetch.Credential{Scope: scmfetch.AnonScope, Kind: scmfetch.CredAnonymous}
	}
	if cred := s.scopedSCMCredential(ctx, secret.ScopeUser, user.ID(), r.Repo, r.Quiet); cred.Kind != scmfetch.CredAnonymous && cred.Token != "" {
		return cred
	}
	if cred := s.scopedSCMCredential(ctx, secret.ScopeHub, s.HubID(), r.Repo, r.Quiet); cred.Kind != scmfetch.CredAnonymous && cred.Token != "" {
		return cred
	}
	return scmfetch.Credential{Scope: scmfetch.AnonScope, Kind: scmfetch.CredAnonymous}
}

// ghCredRequest identifies the resource scope, GitHub repository, and caller
// for unified Hub GitHub credential resolution.
type ghCredRequest struct {
	Scope           string // store.TemplateScopeProject | store.TemplateScopeGlobal | store.TemplateScopeUser
	ScopeID         string
	Owner           string
	Repo            string
	Requester       UserIdentity                // optional; defaults to GetUserIdentityFromContext(ctx)
	Quiet           bool                        // log credential selection at Debug instead of Info (e.g. per-agent-create drift checks, skill resolution)
	AppPermissions  *githubapp.TokenPermissions // optional; when set, narrows GitHub App installation token permissions
	AllowExtraRepos bool                        // opt-in for Hub-side gh:// skill resolution to use MintGitHubAppExtraReadToken for configured extra repos
}

// githubCredential resolves the GitHub credential and principal scope for a
// Hub fetch via scmCredential.
func (s *Server) githubCredential(ctx context.Context, r ghCredRequest) githubfetch.Credential {
	if r.Owner == "" || r.Repo == "" {
		return githubfetch.Credential{Scope: githubfetch.AnonScope, Kind: githubfetch.CredAnonymous}
	}
	return s.scmCredential(ctx, scmCredRequest{
		Repo: scm.Repo{
			Provider: scm.GitHub,
			Host:     githubfetch.DefaultEndpoint().WebHost,
			Path:     scm.RepoPath{r.Owner, r.Repo},
		},
		Scope:           r.Scope,
		ScopeID:         r.ScopeID,
		Requester:       r.Requester,
		Quiet:           r.Quiet,
		AppPermissions:  r.AppPermissions,
		AllowExtraRepos: r.AllowExtraRepos,
	})
}

func (s *Server) logSCMCredentialSelection(quiet bool, msg string, args ...any) {
	if s.resourceLog == nil {
		return
	}
	if quiet {
		s.resourceLog.Debug(msg, args...)
		return
	}
	s.resourceLog.Info(msg, args...)
}

func (s *Server) scmConventionCredential(ctx context.Context, credScope, scopeID string, repo scm.Repo) (value, name string) {
	return scmauth.LookupConvention(repo, func(key string) string {
		return s.credentialForImport(ctx, credScope, scopeID, key)
	})
}

func (s *Server) projectSCMCredential(ctx context.Context, r scmCredRequest) scmfetch.Credential {
	projectID := r.ScopeID
	if val, key := s.scmConventionCredential(ctx, secret.ScopeProject, projectID, r.Repo); val != "" {
		s.logSCMCredentialSelection(r.Quiet, "using project credential for resource import",
			"provider", r.Repo.Provider, "projectID", projectID, "secret", key)
		return scmfetch.Credential{
			Token: val,
			Scope: s.secretCredentialScopeForProvider(r.Repo.Provider, val),
			Kind:  scmfetch.CredSecret,
		}
	}

	var hint string
	if minter := s.scmMinterFor(r.Repo.Provider, r); minter != nil {
		project, err := s.store.GetProject(ctx, projectID)
		if err == nil && project != nil {
			cred, ok, mintErr := minter.Mint(ctx, project, r.Repo)
			if ok && cred.Token != "" {
				return cred
			}
			if mintErr != nil {
				if !errors.Is(mintErr, errGitHubAppMintFailed) && s.resourceLog != nil {
					s.resourceLog.Warn("SCM credential mint failed; falling through to fallback credential",
						"provider", r.Repo.Provider, "projectID", projectID, "error", mintErr)
				}
				hint = scmMintFailureHint(r.Repo.Provider)
			}
		}
	}

	defaultKey := scmauth.DefaultKey(r.Repo.Provider)
	if defaultKey != "" {
		if val := s.credentialForImport(ctx, secret.ScopeProject, projectID, defaultKey); val != "" {
			s.logSCMCredentialSelection(r.Quiet, "using project credential for resource import",
				"provider", r.Repo.Provider, "projectID", projectID, "secret", defaultKey)
			if hint != "" {
				hint += "; fell back to " + defaultKey
			}
			return scmfetch.Credential{
				Token: val,
				Scope: s.secretCredentialScopeForProvider(r.Repo.Provider, val),
				Kind:  scmfetch.CredSecret,
				Hint:  hint,
			}
		}
	}

	return scmfetch.Credential{
		Scope: scmfetch.AnonScope,
		Kind:  scmfetch.CredAnonymous,
		Hint:  hint,
	}
}

func projectHasActiveExtraRepo(project *store.Project, owner, repo string) bool {
	if project == nil || len(project.GitHubExtraRepos) == 0 {
		return false
	}
	target := owner + "/" + repo
	for _, entry := range project.GitHubExtraRepos {
		if entry.RemovedFromInstallationAt == nil && strings.EqualFold(entry.Repo, target) {
			return true
		}
	}
	return false
}

func extraReposListContains(repos []string, owner, repo string) bool {
	target := owner + "/" + repo
	for _, r := range repos {
		if strings.EqualFold(r, target) {
			return true
		}
	}
	return false
}

func (s *Server) scopedSCMCredential(ctx context.Context, credScope, scopeID string, repo scm.Repo, quiet bool) scmfetch.Credential {
	val, key := s.scmConventionCredential(ctx, credScope, scopeID, repo)
	if val == "" {
		if defaultKey := scmauth.DefaultKey(repo.Provider); defaultKey != "" {
			val, key = s.credentialForImport(ctx, credScope, scopeID, defaultKey), defaultKey
		}
	}
	if val == "" {
		return scmfetch.Credential{Scope: scmfetch.AnonScope, Kind: scmfetch.CredAnonymous}
	}
	s.logSCMCredentialSelection(quiet, "using credential for resource import",
		"provider", repo.Provider, "scope", credScope, "scopeID", scopeID, "secret", key)
	return scmfetch.Credential{
		Token: val,
		Scope: s.secretCredentialScopeForProvider(repo.Provider, val),
		Kind:  scmfetch.CredSecret,
	}
}

// secretCredentialScope returns "secret:<16-byte-hex>" keyed via HMAC-SHA256
// from the Hub's dedicated SecretKeyGitHubScopeKey purpose key.
//
// In keyring mode this uses the active signing generation; rotating the active
// generation changes every "secret:" scope and orphans prior DB cache rows
// until PurgeExpired clears them (accepted as the safe direction).
//
// If the purpose key is unavailable (for example, a minimal unit-test Server
// that skipped initGitHubScopeKey, or a ring whose active generation passed
// sign_until), it lazily generates a per-Server ephemeral random 32-byte key
// rather than falling back to unkeyed SHA-256, so persisted cache keys never
// allow offline PAT confirmation.
func (s *Server) secretCredentialScope(token string) string {
	var mat []byte
	keys := s.githubScopeCapabilityKeys()
	if keys.configured() {
		if k, _, err := keys.issue(); err == nil {
			mat = k.Bytes()
		} else if s.resourceLog != nil && s.githubScopeKeyWarned.CompareAndSwap(false, true) {
			s.resourceLog.Warn("github scope HMAC key issuance unavailable; using ephemeral per-process key", "error", err)
		}
	}
	if len(mat) == 0 {
		mat = s.ephemeralGitHubScopeKey()
	}
	mac := hmac.New(sha256.New, mat)
	_, _ = mac.Write([]byte(token))
	sum := mac.Sum(nil)
	return "secret:" + hex.EncodeToString(sum[:16])
}

// secretCredentialScopeForProvider returns the HMAC-keyed principal scope for
// token on provider. GitHub keeps the unprefixed "secret:<16-byte-hex>" form
// (avoiding github_resolution_cache churn per design Q5); all other providers
// prefix the provider name ("<provider>:secret:<16-byte-hex>") so identical
// tokens on different providers never share a cache or cooldown scope.
func (s *Server) secretCredentialScopeForProvider(provider scm.Provider, token string) string {
	base := s.secretCredentialScope(token)
	if provider == "" || provider == scm.GitHub {
		return base
	}
	return string(provider) + ":" + base
}

func (s *Server) ephemeralGitHubScopeKey() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.githubScopeEphemeralKey) == 0 {
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			panic(fmt.Sprintf("crypto/rand failed generating ephemeral github scope key: %v", err))
		}
		s.githubScopeEphemeralKey = key
	}
	return s.githubScopeEphemeralKey
}
