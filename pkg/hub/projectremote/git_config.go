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

package projectremote

import (
	"errors"
	"fmt"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/githubapp"
	"github.com/GoogleCloudPlatform/scion/pkg/provision"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

// DerivedGitConfig holds the normalized remote and synchronized git labels
// derived from a raw user-entered git remote URL.
type DerivedGitConfig struct {
	GitRemote string
	CloneURL  string
	SourceURL string
	Transport string
}

// ValidationFailure describes a 400 validation error without echoing secrets.
type ValidationFailure struct {
	Field   string
	Message string
}

func (e *ValidationFailure) Error() string {
	return e.Message
}

// IsRawSSHRemote reports whether raw is an explicit SSH remote URL (ssh://,
// git+ssh://, ssh+git://) or an SCP-style login@host:path address. Schemeless
// canonical remotes with a port (e.g. git.example.com:8443/org/repo) return false.
func IsRawSSHRemote(raw string) bool {
	u := strings.TrimSpace(raw)
	if scheme, _, ok := strings.Cut(u, "://"); ok {
		switch strings.ToLower(scheme) {
		case "ssh", "git+ssh", "ssh+git":
			return true
		}
		return false
	}
	return isSCPRemote(u)
}

// NormalizeRawSSHScheme lowercases an explicit scheme prefix (e.g. SSH:// -> ssh://),
// maps git+ssh:// and ssh+git:// to ssh://, and leaves SCP-style addresses unchanged.
func NormalizeRawSSHScheme(raw string) string {
	if scheme, rest, ok := strings.Cut(raw, "://"); ok {
		lower := strings.ToLower(scheme)
		if lower == "git+ssh" || lower == "ssh+git" {
			lower = "ssh"
		}
		return lower + "://" + rest
	}
	return raw
}

func isSCPRemote(remote string) bool {
	if strings.Contains(remote, "://") {
		return false
	}
	login, rest, found := strings.Cut(remote, "@")
	if !found || login == "" {
		return false
	}
	host, path, found := strings.Cut(rest, ":")
	if !found || host == "" || path == "" || strings.Contains(host, "/") {
		return false
	}
	return true
}

// DeriveGitConfigLenient derives normalized remote, clone URL, and source URL
// without refusing legacy/workspace-migration inputs that may carry credentials
// stripped by StripGitURLCredentials. Used by workspace migration to stay in
// lockstep with #469 URL derivation.
func DeriveGitConfigLenient(rawRemote string) DerivedGitConfig {
	strippedRaw := util.StripGitURLCredentials(strings.TrimSpace(rawRemote))
	normRemote := util.NormalizeGitRemote(strippedRaw)
	var cloneURL, transport string
	if IsRawSSHRemote(strippedRaw) {
		cloneURL = NormalizeRawSSHScheme(strippedRaw)
		transport = TransportSSH
	} else {
		cloneURL = util.StripADOCloneURLGitSuffix(util.ToHTTPSCloneURL(normRemote))
		transport = TransportHTTPS
	}
	sourceURL := util.SanitizeGitSourceURL(strippedRaw)
	if sourceURL == "" {
		sourceURL = util.SanitizeGitSourceURL(normRemote)
	}
	return DerivedGitConfig{
		GitRemote: normRemote,
		CloneURL:  cloneURL,
		SourceURL: sourceURL,
		Transport: transport,
	}
}

// ValidateAndDeriveGitConfig validates a raw user-entered git remote URL and
// derives its normalized GitRemote, CloneURL, SourceURL, and Transport.
// Error messages never echo the raw input so embedded credentials are never reflected.
func ValidateAndDeriveGitConfig(rawRemote string) (DerivedGitConfig, *ValidationFailure) {
	trimmed := strings.TrimSpace(rawRemote)
	if trimmed == "" {
		return DerivedGitConfig{}, &ValidationFailure{
			Field:   "gitRemote",
			Message: "gitRemote is required and cannot be cleared",
		}
	}
	if len(trimmed) > MaxURLLabelLen {
		return DerivedGitConfig{}, &ValidationFailure{
			Field:   "gitRemote",
			Message: fmt.Sprintf("gitRemote exceeds maximum length of %d characters", MaxURLLabelLen),
		}
	}

	// Refuse local paths, option-like strings, and remote-helper syntax (e.g. ext::)
	// before normalization could convert them into host/path forms.
	if strings.HasPrefix(trimmed, "/") ||
		strings.HasPrefix(trimmed, "./") ||
		strings.HasPrefix(trimmed, "../") ||
		strings.HasPrefix(trimmed, "~/") ||
		strings.HasPrefix(trimmed, "-") ||
		strings.Contains(trimmed, "::") {
		return DerivedGitConfig{}, &ValidationFailure{
			Field:   "gitRemote",
			Message: "gitRemote must be a valid HTTPS or SSH repository URL (local paths and remote helpers are not allowed)",
		}
	}

	// Refuse disallowed schemes (e.g. file://, http://, ftp://) explicitly.
	if scheme, _, hasScheme := strings.Cut(trimmed, "://"); hasScheme {
		switch strings.ToLower(scheme) {
		case "https", "ssh", "git", "git+ssh", "ssh+git":
		default:
			return DerivedGitConfig{}, &ValidationFailure{
				Field:   "gitRemote",
				Message: "gitRemote scheme is not allowed; use https://, ssh://, git://, or SCP-style git@host:owner/repo",
			}
		}
	}

	// Refuse embedded credentials/userinfo, query strings, fragments, and control chars.
	validateInput := trimmed
	if IsRawSSHRemote(trimmed) {
		validateInput = NormalizeRawSSHScheme(trimmed)
	}
	if err := util.ValidateCloneURLLabel(validateInput); err != nil {
		return DerivedGitConfig{}, &ValidationFailure{
			Field:   "gitRemote",
			Message: cloneURLValidationMessage(err),
		}
	}

	rest, ok := util.CutQueryAndFragment(validateInput)
	if !ok {
		return DerivedGitConfig{}, &ValidationFailure{
			Field:   "gitRemote",
			Message: cloneURLValidationMessage(util.ErrCloneURLUserinfo),
		}
	}

	normRemote := util.NormalizeGitRemote(rest)
	if normRemote == "" || !strings.Contains(normRemote, "/") {
		return DerivedGitConfig{}, &ValidationFailure{
			Field:   "gitRemote",
			Message: "gitRemote must include a host and repository path",
		}
	}
	if strings.Contains(normRemote, "@") {
		return DerivedGitConfig{}, &ValidationFailure{
			Field:   "gitRemote",
			Message: cloneURLValidationMessage(util.ErrCloneURLUserinfo),
		}
	}

	var cloneURL, transport string
	if IsRawSSHRemote(rest) {
		cloneURL = NormalizeRawSSHScheme(rest)
		transport = TransportSSH
	} else {
		cloneURL = util.StripADOCloneURLGitSuffix(util.ToHTTPSCloneURL(normRemote))
		transport = TransportHTTPS
	}

	if len(cloneURL) > MaxURLLabelLen {
		return DerivedGitConfig{}, &ValidationFailure{
			Field:   "gitRemote",
			Message: fmt.Sprintf("derived clone URL exceeds maximum length of %d characters", MaxURLLabelLen),
		}
	}
	if err := util.ValidateCloneURLLabel(cloneURL); err != nil {
		return DerivedGitConfig{}, &ValidationFailure{
			Field:   "gitRemote",
			Message: cloneURLValidationMessage(err),
		}
	}
	if err := provision.CheckHostCloneURL(cloneURL); err != nil {
		return DerivedGitConfig{}, &ValidationFailure{
			Field:   "gitRemote",
			Message: "gitRemote is not a permitted repository clone URL",
		}
	}

	sourceURL := util.SanitizeGitSourceURL(rest)
	if sourceURL == "" {
		sourceURL = util.SanitizeGitSourceURL(normRemote)
	}

	return DerivedGitConfig{
		GitRemote: normRemote,
		CloneURL:  cloneURL,
		SourceURL: sourceURL,
		Transport: transport,
	}, nil
}

func cloneURLValidationMessage(err error) string {
	switch {
	case errors.Is(err, util.ErrCloneURLUserinfo):
		return "Invalid gitRemote: must not contain a username, password or token; configure clone authentication with project secrets or the GitHub App instead"
	case errors.Is(err, util.ErrCloneURLQuery):
		return "Invalid gitRemote: must not contain a query string"
	case errors.Is(err, util.ErrCloneURLFragment):
		return "Invalid gitRemote: must not contain a fragment"
	default:
		return "Invalid gitRemote: use a plain repository URL without whitespace or control characters"
	}
}

// ParseSCMRemote resolves a git remote (normalized host/path or full URL) into
// a known scm.Repo, honoring a configured GHES / GHE.com gitHubHost.
func ParseSCMRemote(gitRemote, gitHubHost string) (scm.Repo, bool) {
	s := strings.TrimSpace(gitRemote)
	if s == "" {
		return scm.Repo{}, false
	}
	if gitHubHost != "" && !strings.EqualFold(gitHubHost, "github.com") {
		if owner, repoName, ok := githubapp.RemoteOwnerRepo(s, gitHubHost); ok {
			return scm.Repo{
				Provider: scm.GitHub,
				Host:     githubapp.CanonicalHost(gitHubHost),
				Path:     scm.RepoPath{owner, repoName},
			}, true
		}
	}
	if repo, err := scm.ParseRemote(s, nil); err == nil && repo.Provider.Valid() {
		return repo, true
	}
	if !strings.Contains(s, "://") && !strings.HasPrefix(s, "/") && !strings.HasPrefix(s, ".") {
		if slash := strings.Index(s, "/"); slash > 0 && !strings.Contains(s[:slash], ":") {
			if repo, err := scm.ParseRemote("https://"+s, nil); err == nil && repo.Provider.Valid() {
				return repo, true
			}
		}
	}
	return scm.Repo{}, false
}

// TransportForCloneURL returns TransportSSH for SSH clone URLs and TransportHTTPS otherwise.
func TransportForCloneURL(cloneURL string) string {
	u := strings.TrimSpace(cloneURL)
	if scheme, _, ok := strings.Cut(u, "://"); ok {
		switch strings.ToLower(scheme) {
		case "ssh", "git+ssh", "ssh+git":
			return TransportSSH
		}
		return TransportHTTPS
	}
	if strings.Contains(u, ":") && !strings.HasPrefix(u, "/") {
		return TransportSSH
	}
	return TransportHTTPS
}

// ClassifyChange classifies the transition from prev to next.
func ClassifyChange(prev, next RemoteSnapshot, gitHubHost string) string {
	oldNorm := util.NormalizeGitRemote(prev.GitRemote)
	newNorm := util.NormalizeGitRemote(next.GitRemote)
	if oldNorm == newNorm {
		if prev.CloneURL == next.CloneURL && prev.DefaultBranch == next.DefaultBranch {
			return ChangeKindUnchanged
		}
		return ChangeKindTransportOnly
	}

	if prev.Provider != next.Provider {
		return ChangeKindProviderChanged
	}

	oldHost, oldOwner := splitHostOwner(oldNorm, gitHubHost)
	newHost, newOwner := splitHostOwner(newNorm, gitHubHost)
	if oldHost != "" && strings.EqualFold(oldHost, newHost) &&
		oldOwner != "" && strings.EqualFold(oldOwner, newOwner) {
		return ChangeKindSameOwner
	}
	return ChangeKindSameProvider
}

func splitHostOwner(normRemote, gitHubHost string) (host, owner string) {
	if repo, ok := ParseSCMRemote(normRemote, gitHubHost); ok {
		host = repo.Host
		if len(repo.Path) >= 2 {
			owner = strings.Join(repo.Path[:len(repo.Path)-1], "/")
		}
		return host, owner
	}
	h, rest, ok := strings.Cut(normRemote, "/")
	if !ok {
		return "", ""
	}
	o, _, hasRepo := strings.Cut(rest, "/")
	if !hasRepo {
		return h, ""
	}
	return h, o
}
