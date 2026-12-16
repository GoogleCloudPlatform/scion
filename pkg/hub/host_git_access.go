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
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/provision"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

// hostGitAccess returns the token and the hardening for a git clone or
// fetch the hub runs on its own host against cloneURL, a project's clone
// URL (already accepted by provision.CheckHostCloneURL).
//
// The transport is limited to https, ssh and git (provision.HostCloneGitConfig,
// plus protocol.http.allow=never over the fetch's network allow-list, and
// GIT_ALLOW_PROTOCOL); the hub's own clones and fetches refuse an ssh URL
// before this is reached (sshCloneURLRefused). The project's token is
// offered only when cloneURL resolves to the project's recorded git remote
// over https (provision.CloneTokenBound); it is not even resolved
// otherwise, and the creator's personal token is resolved only when the remote
// matches that provider's allowed host (resolveGitCredential /
// personalTokenHostAllowedForProvider). Whenever no project credential is
// offered (any other URL, or the recorded remote itself with none
// resolved), git runs anonymously (util.HostGitHardening.NoCredentialHelpers).
// On every clone and fetch, with or without a token, git offers no
// credential of the hub host's own (util.HostGitRemoteEnv).
func (s *Server) hostGitAccess(ctx context.Context, project *store.Project, cloneURL string) (string, util.HostGitHardening) {
	h := util.HostGitHardening{
		Config: append(provision.HostCloneGitConfig(), "protocol.http.allow=never"),
		Env:    []string{"GIT_ALLOW_PROTOCOL=" + provision.HostCloneProtocols},
	}
	if !provision.CloneTokenBound(project.GitRemote, cloneURL) {
		h.NoCredentialHelpers = true
		return "", h
	}
	provider, token := s.resolveGitCredential(ctx, project)
	if token == "" {
		// No project credential: the fetch runs anonymously.
		h.NoCredentialHelpers = true
	} else {
		h.Provider = provider
	}
	return token, h
}

// errSSHCloneURLUnsupported refuses a hub-host clone or fetch of an ssh
// repository URL when the project has no git credential and the
// git.project_ssh_key experiment is disabled. Over ssh, git would authenticate
// with the hub host's own ssh identity (its agent and keys), and hub-host git
// operations use no host credentials. The text names no URL.
var errSSHCloneURLUnsupported = errors.New("an ssh repository URL is not supported for hub-side git; use an https repository URL")

// errSSHCloneURLProjectSecretHTTPSOnly refuses a hub-host clone or fetch of
// an ssh repository URL when the project has a git credential and the
// git.project_ssh_key experiment is disabled (byte-identical to upstream).
var errSSHCloneURLProjectSecretHTTPSOnly = errors.New("a project git secret authenticates https only; use an https repository URL")

// errSSHCloneURLProjectTokenHTTPSOnly refuses a hub-host clone or fetch of an
// ssh repository URL when the git.project_ssh_key experiment is enabled, the
// project has an HTTPS git token, and no project SSH key is configured
// (design §3.9.3).
var errSSHCloneURLProjectTokenHTTPSOnly = errors.New("a project git token authenticates https only; add a project ssh key or use an https URL")

// errSSHCloneURLNoKey refuses a hub-host clone or fetch of an ssh repository
// URL when the git.project_ssh_key experiment is enabled and the project has
// no bound SSH key for the clone URL (design §3.9.3).
var errSSHCloneURLNoKey = errors.New("an ssh repository URL needs a project ssh key")

// errSSHHostKeyUnpinned is the sentinel matched by errors.Is for an SSH host
// that has neither a project-pinned host key nor a bundled SaaS host key.
var errSSHHostKeyUnpinned = errors.New("no pinned host key")

// sshHostKeyUnpinnedError carries the hostname of an admitted SSH remote that
// has no pinned or bundled host key. Never includes path, userinfo, or key
// material.
type sshHostKeyUnpinnedError struct {
	host string
}

func (e *sshHostKeyUnpinnedError) Error() string {
	return fmt.Sprintf("no pinned host key for %s; pin one in project git settings", e.host)
}

func (e *sshHostKeyUnpinnedError) Is(target error) bool {
	return target == errSSHHostKeyUnpinned
}

// isSSHCloneURL reports whether cloneURL uses the ssh transport: an ssh://
// URL or one of the scheme aliases git also runs over ssh (git+ssh://,
// ssh+git://), in any letter case, or an scp-style [user@]host:path address
// (the only scheme-less form provision.CheckHostCloneURL accepts). Other
// forms git could reach a remote with (ext::, file://, local paths) are
// refused by CheckHostCloneURL before this is consulted.
func isSSHCloneURL(cloneURL string) bool {
	u := strings.TrimSpace(cloneURL)
	if scheme, _, ok := strings.Cut(u, "://"); ok {
		switch strings.ToLower(scheme) {
		case "ssh", "git+ssh", "ssh+git":
			return true
		}
		return false
	}
	return strings.Contains(u, ":")
}

// sshCloneURLRefused refuses every ssh clone URL on a hub-host git path when
// project SSH keys are disabled: with errSSHCloneURLProjectSecretHTTPSOnly when
// the project has a git credential (haveCredential), errSSHCloneURLUnsupported
// otherwise. It returns nil for any other URL.
func sshCloneURLRefused(cloneURL string, haveCredential bool) error {
	if !isSSHCloneURL(cloneURL) {
		return nil
	}
	if haveCredential {
		return errSSHCloneURLProjectSecretHTTPSOnly
	}
	return errSSHCloneURLUnsupported
}

// resolveSSHKnownHosts returns the OpenSSH known_hosts bytes for (host, port):
// if rowKnownHosts is non-empty, it returns only lines matching (host, port)
// (failing closed if the pin is for a different host/port); if rowKnownHosts
// is empty, it falls back to scm.BundledKnownHosts(host, port).
func resolveSSHKnownHosts(rowKnownHosts, host string, port int) ([]byte, bool) {
	if port == 0 {
		port = 22
	}
	expectedHost := strings.ToLower(host)
	if port != 22 {
		expectedHost = fmt.Sprintf("[%s]:%d", expectedHost, port)
	}
	if strings.TrimSpace(rowKnownHosts) != "" {
		var matched []string
		for _, line := range strings.Split(strings.ReplaceAll(rowKnownHosts, "\r\n", "\n"), "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue
			}
			fields := strings.Fields(trimmed)
			if len(fields) < 3 {
				continue
			}
			norm, err := normalizeKnownHostToken(fields[0])
			if err != nil {
				continue
			}
			if norm == expectedHost {
				matched = append(matched, trimmed)
			}
		}
		if len(matched) == 0 {
			return nil, false
		}
		return []byte(strings.Join(matched, "\n") + "\n"), true
	}
	lines, ok := scm.BundledKnownHosts(host, port)
	if !ok || len(lines) == 0 {
		return nil, false
	}
	return []byte(strings.Join(lines, "\n") + "\n"), true
}

// refuseSSHCloneURL checks whether a hub-host clone or fetch of project from
// cloneURL is permitted (design §3.9.3):
//   - Non-SSH URLs return nil immediately.
//   - When experiment git.project_ssh_key is disabled, behaviour is byte-identical
//     to sshCloneURLRefused (upstream behaviour).
//   - When enabled, an SSH URL is allowed only when ALL hold: the project has a
//     key row, provision.CloneSSHKeyBound(project.GitRemote, cloneURL) is true,
//     and host keys are available for the URL's host:port (row known_hosts if
//     set, else scm.BundledKnownHosts).
func (s *Server) refuseSSHCloneURL(ctx context.Context, project *store.Project, cloneURL string) error {
	return refuseSSHCloneURLWithTokenCheck(ctx, s, project, cloneURL, func() bool {
		_, tok := s.resolveGitCredential(ctx, project)
		return tok != ""
	})
}

// refuseSSHCloneURLWithTokenCheck implements refuseSSHCloneURL using a caller-
// supplied HTTPS-token existence predicate so read-only/project-only callers
// (such as workspace migration probes) avoid user-scoped credential lookups
// and persistent GitHub App status writes during dry runs.
func refuseSSHCloneURLWithTokenCheck(ctx context.Context, s *Server, project *store.Project, cloneURL string, hasHTTPSToken func() bool) error {
	if !isSSHCloneURL(cloneURL) {
		return nil
	}
	if hasHTTPSToken == nil {
		hasHTTPSToken = func() bool { return false }
	}
	if !s.experimentEnabled(experiments.ProjectSSHKey) {
		return sshCloneURLRefused(cloneURL, hasHTTPSToken())
	}
	if s.store == nil || project == nil {
		if hasHTTPSToken() {
			return errSSHCloneURLProjectTokenHTTPSOnly
		}
		return errSSHCloneURLNoKey
	}
	row, err := s.store.GetProjectGitSSHKey(ctx, project.ID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			if hasHTTPSToken() {
				return errSSHCloneURLProjectTokenHTTPSOnly
			}
			return errSSHCloneURLNoKey
		}
		return err
	}
	if !provision.CloneSSHKeyBound(project.GitRemote, cloneURL) {
		return errSSHCloneURLNoKey
	}
	host, port, ok := provision.ParseSSHCloneHostPort(cloneURL)
	if !ok {
		return errSSHCloneURLNoKey
	}
	if _, ok := resolveSSHKnownHosts(row.KnownHosts, host, port); !ok {
		return &sshHostKeyUnpinnedError{host: host}
	}
	return nil
}

// resolveHostGitAccess returns the credential and hardening for a hub-host git
// clone or fetch of project from cloneURL, enforcing D11 transport separation:
//   - Non-SSH URLs delegate to hostGitAccess and never load the project SSH key.
//   - SSH URLs never resolve or return the HTTPS token; instead they load and
//     verify the project SSH identity via loadProjectSSHIdentity (returning
//     ErrProjectSSHKeyRotating on a torn rotation read) and populate
//     hardening.SSHIdentity.
func (s *Server) resolveHostGitAccess(ctx context.Context, project *store.Project, cloneURL string) (string, util.HostGitHardening, error) {
	if !isSSHCloneURL(cloneURL) {
		token, h := s.hostGitAccess(ctx, project, cloneURL)
		return token, h, nil
	}
	h := util.HostGitHardening{
		Config:              append(provision.HostCloneGitConfig(), "protocol.http.allow=never"),
		Env:                 []string{"GIT_ALLOW_PROTOCOL=" + provision.HostCloneProtocols},
		NoCredentialHelpers: true,
	}
	if !s.experimentEnabled(experiments.ProjectSSHKey) || project == nil {
		return "", h, errSSHCloneURLNoKey
	}
	if !provision.CloneSSHKeyBound(project.GitRemote, cloneURL) {
		return "", h, errSSHCloneURLNoKey
	}
	host, port, ok := provision.ParseSSHCloneHostPort(cloneURL)
	if !ok {
		return "", h, errSSHCloneURLNoKey
	}
	keyBytes, rowKnownHosts, _, err := s.loadProjectSSHIdentity(ctx, project.ID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return "", h, errSSHCloneURLNoKey
		}
		return "", h, err
	}
	khBytes, ok := resolveSSHKnownHosts(rowKnownHosts, host, port)
	if !ok {
		return "", h, &sshHostKeyUnpinnedError{host: host}
	}
	h.SSHIdentity = &util.SSHIdentity{
		PrivateKey: keyBytes,
		KnownHosts: khBytes,
	}
	return "", h, nil
}
