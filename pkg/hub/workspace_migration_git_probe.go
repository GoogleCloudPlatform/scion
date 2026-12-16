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
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/workspacemigrate"
	"github.com/GoogleCloudPlatform/scion/pkg/provision"
	"github.com/GoogleCloudPlatform/scion/pkg/scmauth"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/GoogleCloudPlatform/scion/pkg/util/ssrfclient"
)

const (
	workspaceMigrationProbeTimeout       = 15 * time.Second
	workspaceMigrationInspectTimeout     = 15 * time.Second
	hostedWorkspaceMigrationGitProtocols = "https:ssh"
)

// hubWorkspaceMigrationGitProbe implements workspacemigrate.GitProbe using the
// hub's project git credentials (GitHub App installation, project token secret,
// or project SSH key) through util.HostGitRemote (§2).
type hubWorkspaceMigrationGitProbe struct {
	srv          *Server
	lookupIPAddr func(ctx context.Context, host string) ([]net.IPAddr, error)
	dialContext  func(ctx context.Context, network, addr string) (net.Conn, error)
}

type vettedRemoteTarget struct {
	host string
	port string
	ip   netip.Addr
}

func (p *hubWorkspaceMigrationGitProbe) InspectWorkspace(ctx context.Context, workspaceDir string) (workspacemigrate.WorkspaceGitStatus, error) {
	inspectCtx, cancel := context.WithTimeout(ctx, workspaceMigrationInspectTimeout)
	defer cancel()
	return workspacemigrate.InspectWorkspaceGit(inspectCtx, workspaceDir)
}

func (p *hubWorkspaceMigrationGitProbe) ProbeRemote(ctx context.Context, in workspacemigrate.RemoteProbeInput) (workspacemigrate.RemoteProbeResult, error) {
	probeCtx, cancel := context.WithTimeout(ctx, workspaceMigrationProbeTimeout)
	defer cancel()

	// Enforce the operator clone-host allow-list before any DNS, network, or
	// credential work.
	if len(p.srv.config.AllowedCloneHosts) > 0 {
		if err := checkHubProjectCloneURL(in.RemoteURL, p.srv.config.AllowedCloneHosts); err != nil {
			return workspacemigrate.RemoteProbeResult{
				Reachable: false,
				Detail:    err.Error(),
			}, nil
		}
	}

	// On non-workstation hubs, validate the target host and scheme before any
	// credential lookup or git execution, failing closed on disallowed schemes,
	// lookup failures, or blocked private/local addresses.
	vetted, err := p.vetRemoteHost(probeCtx, in.RemoteURL)
	if err != nil {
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
	allowProtocols := provision.HostCloneProtocols
	if !p.srv.workstation {
		// Disallow cleartext git:// on hosted probes (no TLS/SSH host verification
		// and bypasses HTTP CONNECT proxy pinning).
		extraConfig = append(extraConfig, "protocol.git.allow=never")
		allowProtocols = hostedWorkspaceMigrationGitProtocols
	}
	extraEnv := append(util.HostGitEnv(os.Environ()), "GIT_ALLOW_PROTOCOL="+allowProtocols)

	if isSSHCloneURL(in.RemoteURL) {
		hasProjectHTTPSToken := func() bool {
			if probeProj.GitRemote == "" {
				return false
			}
			_, _, ok := p.srv.resolveProjectOnlyGitCredential(probeCtx, &probeProj, "https://"+probeProj.GitRemote, in.DryRun)
			return ok
		}
		if err := refuseSSHCloneURLWithTokenCheck(probeCtx, p.srv, &probeProj, in.RemoteURL, hasProjectHTTPSToken); err != nil {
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
		ident := h.SSHIdentity
		if !p.srv.workstation && ident != nil && vetted.ip.IsValid() && net.ParseIP(vetted.host) == nil {
			pinnedIdent := *ident
			pinnedIdent.PinnedHost = vetted.host
			pinnedIdent.PinnedIP = vetted.ip
			if portNum, pErr := strconv.Atoi(vetted.port); pErr == nil && portNum > 0 && portNum <= 65535 {
				pinnedIdent.PinnedPort = portNum
			}
			ident = &pinnedIdent
		}
		remote := util.NewHostGitRemoteSSH(in.RemoteURL, ident)
		return workspacemigrate.RunLsRemote(probeCtx, remote, in.RemoteURL, in.Branch, extraConfig, extraEnv)
	}

	if !p.srv.workstation {
		proxy, proxyErr := workspacemigrate.StartPinnedConnectProxy(probeCtx, workspacemigrate.PinnedConnectProxyConfig{
			ExpectedHost: vetted.host,
			ExpectedPort: vetted.port,
			PinnedIP:     vetted.ip,
			DialContext:  p.dialContext,
		})
		if proxyErr != nil {
			return workspacemigrate.RemoteProbeResult{
				Reachable: false,
				Detail:    "remote unreachable",
			}, nil
		}
		defer func() { _ = proxy.Close() }()
		extraConfig = append(extraConfig, "http.proxy="+proxy.ProxyURL())
		extraEnv = stripProxyEnvVars(extraEnv)
	}

	provider, token, hasProjectCred := p.srv.resolveProjectOnlyGitCredential(probeCtx, &probeProj, in.RemoteURL, in.DryRun)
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

// hasUserScopeGitSecret reports whether a user-scoped git token secret exists
// (by metadata only — never reading the secret value) for the migration
// initiator only (never checking project.CreatedBy, to avoid exposing a
// cross-user secret-existence metadata oracle) AND the remote is on a host
// where personal tokens are allowed at dispatch (matching resolveGitCredential
// and withholdTokenRemote).
func (s *Server) hasUserScopeGitSecret(ctx context.Context, project *store.Project, initiatorID string) bool {
	if s.secretBackend == nil || project == nil || project.GitRemote == "" || initiatorID == "" {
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

	if meta, err := s.secretBackend.GetMeta(ctx, key, store.ScopeUser, initiatorID); err == nil && meta != nil && isProvisionCredentialSecretType(meta.SecretType) {
		return true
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

// vetRemoteHost resolves the destination host of remoteURL (HTTPS or SSH) on
// non-workstation hubs, rejects disallowed schemes (such as git:// or http://),
// lookup failures, empty results, zone-scoped addresses, or any IP blocked by
// ssrfclient.IsBlockedPrivateOrLocal, and returns the first vetted IP along
// with the parsed host and port for pinned dialing.
// Workstation hubs permit local and private remotes.
func (p *hubWorkspaceMigrationGitProbe) vetRemoteHost(ctx context.Context, remoteURL string) (vettedRemoteTarget, error) {
	if p.srv.workstation {
		return vettedRemoteTarget{}, nil
	}
	host, port, err := extractHostedProbeRemoteHostPort(remoteURL)
	if err != nil {
		return vettedRemoteTarget{}, err
	}
	if strings.Contains(host, "%") {
		return vettedRemoteTarget{}, fmt.Errorf("remote host resolves to a blocked address")
	}
	if ip := net.ParseIP(host); ip != nil {
		if ssrfclient.IsBlockedPrivateOrLocal(ip) {
			return vettedRemoteTarget{}, fmt.Errorf("remote host resolves to a blocked address")
		}
		addr, ok := netip.AddrFromSlice(ip)
		if !ok || !addr.IsValid() || addr.Zone() != "" {
			return vettedRemoteTarget{}, fmt.Errorf("remote host resolves to a blocked address")
		}
		return vettedRemoteTarget{host: host, port: port, ip: addr.Unmap()}, nil
	}
	lookup := p.lookupIPAddr
	if lookup == nil {
		lookup = net.DefaultResolver.LookupIPAddr
	}
	ips, err := lookup(ctx, host)
	if err != nil || len(ips) == 0 {
		return vettedRemoteTarget{}, fmt.Errorf("remote host could not be resolved")
	}
	var firstIP netip.Addr
	for _, ip := range ips {
		if ip.Zone != "" || ssrfclient.IsBlockedPrivateOrLocal(ip.IP) {
			return vettedRemoteTarget{}, fmt.Errorf("remote host resolves to a blocked address")
		}
		addr, ok := netip.AddrFromSlice(ip.IP)
		if !ok || !addr.IsValid() || addr.Zone() != "" {
			return vettedRemoteTarget{}, fmt.Errorf("remote host resolves to a blocked address")
		}
		if !firstIP.IsValid() {
			firstIP = addr.Unmap()
		}
	}
	if !firstIP.IsValid() {
		return vettedRemoteTarget{}, fmt.Errorf("remote host could not be resolved")
	}
	return vettedRemoteTarget{host: host, port: port, ip: firstIP}, nil
}

func extractHostedProbeRemoteHostPort(remoteURL string) (string, string, error) {
	trimmed := strings.TrimSpace(remoteURL)
	if isSSHCloneURL(trimmed) {
		host, port, ok := provision.ParseSSHCloneHostPort(trimmed)
		if !ok || host == "" || port <= 0 || port > 65535 {
			return "", "", fmt.Errorf("remote host could not be parsed")
		}
		return host, strconv.Itoa(port), nil
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Hostname() == "" {
		return "", "", fmt.Errorf("remote host could not be parsed")
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return "", "", fmt.Errorf("remote scheme %q is not allowed on hosted hubs", u.Scheme)
	}
	port := u.Port()
	if port == "" {
		port = "443"
	} else {
		p, err := strconv.Atoi(port)
		if err != nil || p <= 0 || p > 65535 {
			return "", "", fmt.Errorf("remote port could not be parsed")
		}
	}
	return u.Hostname(), port, nil
}

// stripProxyEnvVars removes inherited HTTP/HTTPS/ALL/NO proxy environment
// variables so host proxy configuration (especially NO_PROXY) cannot bypass
// the per-probe pinned loopback CONNECT proxy.
func stripProxyEnvVars(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(k) {
		case "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY":
			continue
		default:
			out = append(out, kv)
		}
	}
	return out
}
