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
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/workspacemigrate"
	"github.com/GoogleCloudPlatform/scion/pkg/provision"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmauth"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/GoogleCloudPlatform/scion/pkg/util/ssrfclient"
)

const (
	workspaceMigrationProbeTimeout   = 15 * time.Second
	workspaceMigrationInspectTimeout = 15 * time.Second
)

// hubWorkspaceMigrationGitProbe implements workspacemigrate.GitProbe using the
// hub's project git credentials (GitHub App installation, project token secret,
// or project SSH key) through util.HostGitRemote (§2).
type hubWorkspaceMigrationGitProbe struct {
	srv          *Server
	lookupIPAddr func(ctx context.Context, host string) ([]net.IPAddr, error)
}

func (p *hubWorkspaceMigrationGitProbe) InspectWorkspace(ctx context.Context, workspaceDir string) (workspacemigrate.WorkspaceGitStatus, error) {
	inspectCtx, cancel := context.WithTimeout(ctx, workspaceMigrationInspectTimeout)
	defer cancel()
	return workspacemigrate.InspectWorkspaceGit(inspectCtx, workspaceDir)
}

func (p *hubWorkspaceMigrationGitProbe) ProbeRemote(ctx context.Context, in workspacemigrate.RemoteProbeInput) (workspacemigrate.RemoteProbeResult, error) {
	probeCtx, cancel := context.WithTimeout(ctx, workspaceMigrationProbeTimeout)
	defer cancel()

	// On non-workstation hubs, validate the target host before any credential
	// lookup or git execution, failing closed on lookup failures or blocked
	// private/local addresses.
	if err := p.vetRemoteHost(probeCtx, in.RemoteURL); err != nil {
		return workspacemigrate.RemoteProbeResult{
			Reachable: false,
			Detail:    "remote unreachable",
		}, nil
	}

	var probeProj store.Project
	if in.Project != nil {
		probeProj = *in.Project
	}
	probeProj.GitRemote = in.NormalizedRemote

	extraConfig := append(provision.HostCloneGitConfig(), "protocol.http.allow=never")
	extraEnv := append(util.HostGitEnv(os.Environ()), "GIT_ALLOW_PROTOCOL="+provision.HostCloneProtocols)

	if isSSHCloneURL(in.RemoteURL) {
		if err := p.srv.refuseSSHCloneURL(probeCtx, &probeProj, in.RemoteURL); err != nil {
			if detail, ok := sshProbeKnownDetail(err); ok {
				return workspacemigrate.RemoteProbeResult{
					Reachable: false,
					Detail:    detail,
				}, nil
			}
			return workspacemigrate.RemoteProbeResult{}, err
		}
		_, h, err := p.srv.resolveHostGitAccess(probeCtx, &probeProj, in.RemoteURL)
		if err != nil {
			if detail, ok := sshProbeKnownDetail(err); ok {
				return workspacemigrate.RemoteProbeResult{
					Reachable: false,
					Detail:    detail,
				}, nil
			}
			return workspacemigrate.RemoteProbeResult{}, err
		}
		remote := util.NewHostGitRemoteSSH(in.RemoteURL, h.SSHIdentity)
		return workspacemigrate.RunLsRemote(probeCtx, remote, in.RemoteURL, in.Branch, extraConfig, extraEnv)
	}

	provider, token, hasProjectCred := p.srv.resolveProjectOnlyGitCredential(probeCtx, &probeProj, in.RemoteURL)
	remote := util.NewHostGitRemoteWithProvider(in.RemoteURL, token, provider)
	res, err := workspacemigrate.RunLsRemote(probeCtx, remote, in.RemoteURL, in.Branch, extraConfig, extraEnv)
	if err != nil {
		return res, err
	}

	// When no project-level credential is configured and anonymous ls-remote
	// fails with an auth/private-repo error (never on timeout, DNS, TLS, or
	// transport failure), check whether a host-allowed user-scoped git secret
	// exists (resolved at agent dispatch time). If so, return
	// credentials_unverified warn rather than blocking (§2).
	classifyText := res.RawStderr
	if classifyText == "" {
		classifyText = res.Detail
	}
	if !res.Reachable && !hasProjectCred && probeCtx.Err() == nil &&
		isLsRemoteAuthOrPrivateRepoError(classifyText) &&
		p.srv.hasUserScopeGitSecret(probeCtx, &probeProj, in.InitiatorID) {
		fallbackBranch := strings.TrimSpace(in.Branch)
		if fallbackBranch == "" && in.Project != nil {
			fallbackBranch = strings.TrimSpace(in.Project.Labels[store.LabelDefaultBranch])
		}
		if fallbackBranch == "" {
			fallbackBranch = workspacemigrate.DefaultBranch
		}
		return workspacemigrate.RemoteProbeResult{
			CredentialsUnverified: true,
			ResolvedBranch:        fallbackBranch,
			Detail:                "remote reachability could not be verified because only a user-scoped git secret is configured (resolved at agent dispatch)",
		}, nil
	}

	return res, nil
}

// isLsRemoteAuthOrPrivateRepoError reports whether an ls-remote failure detail
// indicates missing authentication or an unauthenticated private repository
// (such as HTTP 401/403, terminal prompts disabled, or GitHub's "Repository not
// found" for private repos). Transport, DNS, TLS, connection, and timeout
// errors return false so they block with remote_unreachable.
func isLsRemoteAuthOrPrivateRepoError(detail string) bool {
	lower := strings.ToLower(strings.TrimSpace(detail))
	if lower == "" {
		return false
	}
	for _, needle := range []string{
		"authentication failed",
		"access denied",
		"could not read username",
		"terminal prompts disabled",
		"returned error: 401",
		"returned error: 403",
		"repository not found",
		"permission denied",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

// resolveProjectOnlyGitCredential resolves only project-scoped HTTPS git
// credentials (GitHub App installation token or project-scoped secret), never
// falling back to user-scoped secrets.
func (s *Server) resolveProjectOnlyGitCredential(ctx context.Context, project *store.Project, cloneURL string) (scm.Provider, string, bool) {
	if project == nil || !provision.CloneTokenBound(project.GitRemote, cloneURL) {
		return "", "", false
	}

	if !s.experimentEnabled(experiments.SCMMultiProvider) {
		if project.GitHubInstallationID != nil {
			token, _, err := s.MintGitHubAppTokenForProject(ctx, project)
			if err == nil && token != "" {
				return scm.GitHub, token, true
			}
		}
		if personalTokenHostAllowed(project.GitRemote, s.personalTokenGitHubHost()) {
			if val := s.credentialForImport(ctx, secret.ScopeProject, project.ID, "GITHUB_TOKEN"); val != "" {
				return scm.GitHub, val, true
			}
		}
		return "", "", false
	}

	ghHost := s.personalTokenGitHubHost()
	repo, ok := parseProjectSCMRemote(project.GitRemote, ghHost)
	if !ok {
		return "", "", false
	}
	p := repo.Provider

	if p == scm.GitHub && project.GitHubInstallationID != nil {
		token, _, err := s.MintGitHubAppTokenForProject(ctx, project)
		if err == nil && token != "" {
			return p, token, true
		}
	}

	if val, _ := s.scmConventionCredential(ctx, secret.ScopeProject, project.ID, repo); val != "" {
		return p, val, true
	}

	defaultKey := scmauth.DefaultKey(p)
	if defaultKey == "" {
		return p, "", false
	}
	if val := s.credentialForImport(ctx, secret.ScopeProject, project.ID, defaultKey); val != "" {
		return p, val, true
	}

	return p, "", false
}

// hasUserScopeGitSecret reports whether a user-scoped git token secret exists
// (by metadata only — never reading the secret value) for the migration
// initiator or project creator AND the remote is on a host where personal
// tokens are allowed at dispatch (matching resolveGitCredential and
// withholdTokenRemote).
func (s *Server) hasUserScopeGitSecret(ctx context.Context, project *store.Project, initiatorID string) bool {
	if s.secretBackend == nil || project == nil || project.GitRemote == "" {
		return false
	}
	var userIDs []string
	if initiatorID != "" {
		userIDs = append(userIDs, initiatorID)
	}
	if project.CreatedBy != "" && project.CreatedBy != initiatorID {
		userIDs = append(userIDs, project.CreatedBy)
	}
	if len(userIDs) == 0 {
		return false
	}

	ghHost := s.personalTokenGitHubHost()
	key := "GITHUB_TOKEN"
	if s.experimentEnabled(experiments.SCMMultiProvider) {
		repo, ok := parseProjectSCMRemote(project.GitRemote, ghHost)
		if !ok || !personalTokenHostAllowedForProvider(project.GitRemote, repo.Provider, ghHost) {
			return false
		}
		dk := scmauth.DefaultKey(repo.Provider)
		if dk == "" {
			return false
		}
		key = dk
	} else {
		if !personalTokenHostAllowed(project.GitRemote, ghHost) {
			return false
		}
	}

	for _, uid := range userIDs {
		if meta, err := s.secretBackend.GetMeta(ctx, key, store.ScopeUser, uid); err == nil && meta != nil && isProvisionCredentialSecretType(meta.SecretType) {
			return true
		}
	}
	return false
}

// sshProbeKnownDetail returns the fixed user-facing message for known SSH
// policy/configuration sentinels. Unexpected internal/store errors return
// ("", false) so callers propagate them as scrubbed internal errors rather than
// copying raw store error text into PreflightCheck.Detail.
func sshProbeKnownDetail(err error) (string, bool) {
	var unpinned *sshHostKeyUnpinnedError
	switch {
	case errors.Is(err, errSSHCloneURLUnsupported):
		return errSSHCloneURLUnsupported.Error(), true
	case errors.Is(err, errSSHCloneURLProjectSecretHTTPSOnly):
		return errSSHCloneURLProjectSecretHTTPSOnly.Error(), true
	case errors.Is(err, errSSHCloneURLProjectTokenHTTPSOnly):
		return errSSHCloneURLProjectTokenHTTPSOnly.Error(), true
	case errors.Is(err, errSSHCloneURLNoKey):
		return errSSHCloneURLNoKey.Error(), true
	case errors.Is(err, ErrProjectSSHKeyRotating):
		return ErrProjectSSHKeyRotating.Error(), true
	case errors.As(err, &unpinned):
		return unpinned.Error(), true
	default:
		return "", false
	}
}

// vetRemoteHost resolves the destination host of remoteURL (HTTPS, git, or SSH)
// on non-workstation hubs and rejects lookup failures, empty results, zone-scoped
// addresses, or any IP blocked by ssrfclient.IsBlockedPrivateOrLocal.
// Workstation hubs permit local and private remotes.
func (p *hubWorkspaceMigrationGitProbe) vetRemoteHost(ctx context.Context, remoteURL string) error {
	if p.srv.workstation {
		return nil
	}
	host := extractProbeRemoteHost(remoteURL)
	if host == "" {
		return fmt.Errorf("remote host could not be parsed")
	}
	if strings.Contains(host, "%") {
		return fmt.Errorf("remote host resolves to a blocked address")
	}
	if ip := net.ParseIP(host); ip != nil {
		if ssrfclient.IsBlockedPrivateOrLocal(ip) {
			return fmt.Errorf("remote host resolves to a blocked address")
		}
		return nil
	}
	lookup := p.lookupIPAddr
	if lookup == nil {
		lookup = net.DefaultResolver.LookupIPAddr
	}
	ips, err := lookup(ctx, host)
	if err != nil || len(ips) == 0 {
		return fmt.Errorf("remote host could not be resolved")
	}
	for _, ip := range ips {
		if ip.Zone != "" || ssrfclient.IsBlockedPrivateOrLocal(ip.IP) {
			return fmt.Errorf("remote host resolves to a blocked address")
		}
	}
	return nil
}

func extractProbeRemoteHost(remoteURL string) string {
	trimmed := strings.TrimSpace(remoteURL)
	if isSSHCloneURL(trimmed) {
		if host, _, ok := provision.ParseSSHCloneHostPort(trimmed); ok {
			return host
		}
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	return u.Hostname()
}
