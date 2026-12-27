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
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/adofetch"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts/remotefetch"
	"github.com/GoogleCloudPlatform/scion/pkg/bitbucketfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/githubfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/gitlabfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
)

// Limits of one hosted server-side non-GitHub import source fetch (allowlisted
// archive URLs and Cloud Storage). GitHub folder imports use
// githubfetch.ImportHostedLimits() on hosted Hubs and
// githubfetch.ImportLocalLimits() on workstation Hubs.
const (
	// importFetchTimeout bounds the whole non-GitHub fetch: download,
	// extraction, and Cloud Storage copies.
	importFetchTimeout = 5 * time.Minute
	// importDownloadTimeout bounds one non-GitHub HTTP download.
	importDownloadTimeout = 2 * time.Minute
	// importMaxDownloadBytes caps one non-GitHub HTTP archive download.
	importMaxDownloadBytes int64 = 64 << 20
	// importMaxUnpackedBytes caps the decompressed bytes read from a
	// non-GitHub archive in each pass over it.
	importMaxUnpackedBytes int64 = 512 << 20
	// importMaxTreeBytes caps the file bytes written for one non-GitHub fetch.
	importMaxTreeBytes int64 = 256 << 20
	// importMaxTreeFiles caps the files and directories written for one
	// non-GitHub fetch.
	importMaxTreeFiles = 20000
	// importGitHubArchiveMaxRedirects bounds redirects when following
	// https://github.com/... archive URLs to codeload.github.com.
	importGitHubArchiveMaxRedirects = 3
)

// githubArchiveHosts is the host allowlist for hosted Hub downloads of
// user-supplied https://github.com/... archive URLs (which redirect to
// codeload.github.com).
var githubArchiveHosts = []string{"github.com", "codeload.github.com"}

// importDownloadOverride, when set, replaces the SSRF-safe downloader for
// hosted server-side non-GitHub archive fetches. It exists for the pkg/hub
// tests, whose sources are served by test servers on loopback; production code
// never sets it.
var importDownloadOverride config.RemoteDownloadFunc

// importGitHubClientOverride, when set, constructs the default
// githubfetch.Client for Hub GitHub import/discover/reimport fetches when
// s.templateGitHubClient is nil. It exists for pkg/hub tests; production code
// never sets it.
var importGitHubClientOverride func(s *Server) *githubfetch.Client

// githubDoerTestWrapper, when set, wraps production githubfetch.Doer instances
// created by pkg/hub (for skill resolution, template reimport, and drift
// checks). It exists for pkg/hub tests to block accidental non-loopback
// outbound GitHub requests; production code never sets it.
var githubDoerTestWrapper func(githubfetch.Endpoint, githubfetch.Doer) githubfetch.Doer

// sharedGitLabCooldown is the process-wide GitLab rate-limit cooldown tracker
// (kept separate from GitHub's cooldown so anonymous GitLab rate limits never
// throttle GitHub fetches).
var sharedGitLabCooldown = scmfetch.NewCooldown(nil)

// sharedBitbucketCooldown is the process-wide Bitbucket rate-limit cooldown
// tracker (kept separate from GitHub and GitLab cooldowns).
var sharedBitbucketCooldown = scmfetch.NewCooldown(nil)

// sharedADOCooldown is the process-wide Azure DevOps rate-limit cooldown
// tracker (kept separate from GitHub, GitLab, and Bitbucket cooldowns).
var sharedADOCooldown = scmfetch.NewCooldown(nil)

// checkImportSource returns the URI to fetch for sourceURL, or an error
// (wrapping config.ErrImportSourceNotAllowed, without the URL) when a hosted
// Hub may not fetch it.
//
// A workstation Hub is exempt and accepts every remote URI as before.
func (s *Server) checkImportSource(sourceURL string) (string, error) {
	if s.workstation {
		return sourceURL, nil
	}
	return config.CheckHubImportSourceWithOptions(sourceURL, s.config.AllowedImportSources, config.ImportSourcePolicyOptions{
		MultiProviderSCM: s.experimentEnabled(experiments.SCMMultiProvider),
	})
}

// refuseImportSource writes a 400 invalid_request answer and returns true when
// checkImportSource refuses sourceURL. Handlers call it before fetching, so the
// refusal also reaches streaming (NDJSON) callers as a plain error answer.
func (s *Server) refuseImportSource(w http.ResponseWriter, sourceURL string) bool {
	_, err := s.checkImportSource(sourceURL)
	if err == nil {
		return false
	}
	msg := config.ErrImportSourceNotAllowed.Error()
	if errors.Is(err, config.ErrImportSourceNotAllowed) {
		msg = err.Error()
	}
	writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, msg, nil)
	return true
}

// importFetchError carries a classified scmfetch failure with a caller-safe
// fixed message and optional Retry-After duration for 429 responses.
type importFetchError struct {
	Kind       scmfetch.Kind
	RetryAfter time.Duration
	Message    string
	wrapped    error
}

func (e *importFetchError) Error() string { return e.Message }
func (e *importFetchError) Unwrap() error { return e.wrapped }

// mapSCMImportError maps an scmfetch error (from GitHub, GitLab, or an
// unregistered SCM provider) into a caller-safe fixed message. Raw error
// details, tokens, and redirect URLs stay in server logs.
func mapSCMImportError(err error, defaultProvider scm.Provider) error {
	var scme *scmfetch.Error
	hasSCME := errors.As(err, &scme)
	provider := defaultProvider
	if hasSCME && scme.Provider.Valid() {
		provider = scme.Provider
	}
	name := provider.DisplayName()

	if !hasSCME {
		return &importFetchError{
			Kind:    scmfetch.KindUnreachable,
			Message: fmt.Sprintf("could not download the %s source", name),
		}
	}
	switch scme.Kind {
	case scmfetch.KindNotFound:
		msg := fmt.Sprintf("%s repository, ref, or folder was not found, or is private and no repository credential is configured", name)
		if scme.CredKind != scmfetch.CredAnonymous {
			msg = fmt.Sprintf("%s repository, ref, or folder was not found, or the configured repository credential cannot read it", name)
		}
		if scme.Hint != "" {
			msg += " (" + scme.Hint + ")"
		}
		return &importFetchError{Kind: scme.Kind, Message: msg}
	case scmfetch.KindAuthRejected:
		msg := fmt.Sprintf("%s rejected the configured repository credential (it may be invalid or expired)", name)
		if scme.CredKind == scmfetch.CredAnonymous && provider != scm.GitHub {
			msg = fmt.Sprintf("%s requires authentication and no credential is configured for this repository", name)
		}
		if scme.Hint != "" {
			msg += " (" + scme.Hint + ")"
		}
		return &importFetchError{Kind: scme.Kind, Message: msg}
	case scmfetch.KindForbidden:
		msg := fmt.Sprintf("%s denied access to the repository", name)
		if scme.Hint != "" {
			msg += " (" + scme.Hint + ")"
		}
		return &importFetchError{Kind: scme.Kind, Message: msg}
	case scmfetch.KindRateLimited:
		return &importFetchError{
			Kind:       scme.Kind,
			RetryAfter: scme.RetryAfter,
			Message:    fmt.Sprintf("%s rate limit exceeded; retry later", name),
		}
	case scmfetch.KindTooLarge:
		return &importFetchError{
			Kind:    scme.Kind,
			Message: fmt.Sprintf("%s source exceeds the size or file count limit", name),
			wrapped: config.ErrRemoteFetchLimit,
		}
	case scmfetch.KindTimeout:
		return &importFetchError{
			Kind:    scme.Kind,
			Message: fmt.Sprintf("timed out downloading the %s source", name),
			wrapped: config.ErrRemoteDownloadTimeout,
		}
	case scmfetch.KindUnsupportedContent:
		return &importFetchError{
			Kind:    scme.Kind,
			Message: fmt.Sprintf("%s source contains unsupported content", name),
		}
	case scmfetch.KindUpstream:
		return &importFetchError{
			Kind:    scme.Kind,
			Message: fmt.Sprintf("%s returned an invalid or inconsistent archive", name),
		}
	case scmfetch.KindInvalidSource:
		if errors.Is(err, scmfetch.ErrProviderNotRegistered) {
			return &importFetchError{
				Kind:    scme.Kind,
				Message: fmt.Sprintf("%s source imports are not yet supported", name),
			}
		}
		msg := fmt.Sprintf("invalid %s source URL", name)
		if scme.Hint == "source URL must not include a username or password" {
			msg = scme.Hint
		}
		return &importFetchError{Kind: scme.Kind, Message: msg}
	default:
		return &importFetchError{
			Kind:    scme.Kind,
			Message: fmt.Sprintf("could not download the %s source", name),
		}
	}
}

// mapTemplateURIFetchError maps a GitHub fetch error for a templates[].uri
// entry through mapSCMImportError and prefixes the caller-safe message with
// the failing template slug and normalized URI (never echoing tokens or query
// strings).
func mapTemplateURIFetchError(slug, normalizedURI string, err error) error {
	mapped := mapSCMImportError(err, scm.GitHub)
	var ife *importFetchError
	if errors.As(mapped, &ife) {
		return &importFetchError{
			Kind:       ife.Kind,
			RetryAfter: ife.RetryAfter,
			Message:    fmt.Sprintf("template %q (%s): %s", slug, normalizedURI, ife.Message),
			wrapped:    ife.wrapped,
		}
	}
	return fmt.Errorf("template %q (%s): %w", slug, normalizedURI, mapped)
}

// writeImportRateLimitError writes a 429 rate_limited response with Retry-After
// and returns true when err is a rate-limited GitHub fetch error.
func writeImportRateLimitError(w http.ResponseWriter, err error) bool {
	var retryAfter time.Duration
	var msg string
	var ife *importFetchError
	if errors.As(err, &ife) && ife.Kind == githubfetch.KindRateLimited {
		retryAfter = ife.RetryAfter
		msg = ife.Message
	} else {
		var rfe *reimportFetchError
		if errors.As(err, &rfe) && rfe.Kind == githubfetch.KindRateLimited {
			retryAfter = rfe.RetryAfter
			msg = rfe.Message
		} else {
			return false
		}
	}
	secs := int64(math.Ceil(retryAfter.Seconds()))
	if secs < 1 {
		secs = int64(githubfetch.CooldownDefault / time.Second)
	}
	w.Header().Set("Retry-After", strconv.FormatInt(secs, 10))
	writeError(w, http.StatusTooManyRequests, "rate_limited", msg, nil)
	return true
}

// importFetchErrorMessage returns the clean caller-safe fixed message when err
// wraps a classified importFetchError, or err.Error() otherwise.
func importFetchErrorMessage(err error) string {
	var ibe *importFetchBusyError
	if errors.As(err, &ibe) {
		return ibe.Error()
	}
	var ife *importFetchError
	if errors.As(err, &ife) {
		return ife.Message
	}
	return err.Error()
}

// fetchRemoteForImport fetches a remote source URL to a private per-call
// staging directory, authenticating against GitHub with the credential
// githubCredential selects for the import's scope ("global", "project" or
// "user") and scopeID. It applies to both resource kinds (templates and
// harness-configs) and to skill directory discovery. The caller owns the
// returned cache path and must remove it.
//
// GitHub folder sources always go through pkg/githubfetch: hosted Hubs use
// remotefetch.NetworkVetted + githubfetch.ImportHostedLimits(); workstation
// Hubs use remotefetch.NetworkSystem + githubfetch.ImportLocalLimits().
// Non-GitHub sources (archive URLs, rclone, allowed_import_sources HTTPS) keep
// their existing pkg/config fetchers.
func (s *Server) fetchRemoteForImport(ctx context.Context, scope, scopeID, sourceURL string) (string, error) {
	res, err := s.fetchRemoteForImportWithResult(ctx, scope, scopeID, sourceURL)
	if err != nil {
		return "", err
	}
	return res.Path, nil
}

func (s *Server) fetchRemoteForImportWithResult(ctx context.Context, scope, scopeID, sourceURL string) (*config.RemoteFetchResult, error) {
	fetchURI := sourceURL
	if !s.workstation {
		var err error
		fetchURI, err = s.checkImportSource(sourceURL)
		if err != nil {
			return nil, err
		}
	}

	release, err := s.importFetchGateFor().tryAcquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	if s.isSCMImportURL(fetchURI) {
		return s.fetchSCMForImport(ctx, scope, scopeID, fetchURI)
	}

	if s.workstation {
		return config.FetchRemoteTemplateWithResult(ctx, fetchURI, config.FetchOptions{
			PrivateCacheDir: true,
			SCMRegistry:     s.getImportSCMRegistry(s.templateReimportLimits()),
		})
	}

	ctx, cancel := context.WithTimeout(ctx, importFetchTimeout)
	defer cancel()
	res, err := config.FetchRemoteTemplateWithResult(ctx, fetchURI, config.FetchOptions{
		Download:         s.importDownloader(),
		MaxBytes:         importMaxTreeBytes,
		MaxFiles:         importMaxTreeFiles,
		MaxUnpackedBytes: importMaxUnpackedBytes,
		PrivateCacheDir:  true,
		SCMRegistry:      s.getImportSCMRegistry(s.templateReimportLimits()),
	})
	if err != nil && strings.HasPrefix(fetchURI, ":gcs:") && !errors.Is(err, config.ErrRemoteFetchLimit) {
		// Cloud Storage errors can name the Hub's service account and
		// project; keep them in the Hub log.
		if s.resourceLog != nil {
			s.resourceLog.Warn("import fetch from cloud storage failed", "source", fetchURI, "error", err)
		}
		return nil, errImportGCSFetchFailed
	}
	return res, err
}

// isSCMImportURL reports whether fetchURI should dispatch through
// fetchSCMForImport (scmfetch.Registry + scmCredential). With scm.multi_provider
// disabled, only non-archive GitHub URLs match (identical to main). With
// scm.multi_provider enabled, non-archive GitLab, Bitbucket, and Azure DevOps
// web URLs route here (archive URLs on GitHub, GitLab, Bitbucket, and Azure
// DevOps stay on the generic archive path with no credential).
func (s *Server) isSCMImportURL(fetchURI string) bool {
	if typ, prov := config.DetectRemoteSource(fetchURI); typ == config.RemoteTypeSCM && prov == scm.GitHub {
		return true
	}
	if !s.experimentEnabled(experiments.SCMMultiProvider) {
		return false
	}
	u, err := url.Parse(fetchURI)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Opaque != "" {
		return false
	}
	provider, ok := config.DefaultAllowedSCMWebHost(u.Hostname(), true)
	if !ok {
		return false
	}
	if (provider == scm.GitHub || provider == scm.GitLab || provider == scm.Bitbucket || provider == scm.AzureDevOps) &&
		(config.DetectRemoteType(fetchURI) == config.RemoteTypeArchive ||
			(provider == scm.AzureDevOps && hasADOZipFormatQuery(u.Query()))) {
		return false
	}
	return true
}

func hasADOZipFormatQuery(q url.Values) bool {
	for k, vals := range q {
		if strings.EqualFold(k, "$format") {
			for _, v := range vals {
				if strings.EqualFold(v, "zip") {
					return true
				}
			}
		}
	}
	return false
}

func (s *Server) fetchSCMForImport(ctx context.Context, scope, scopeID, fetchURI string) (*config.RemoteFetchResult, error) {
	lim := s.templateReimportLimits()
	if lim.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, lim.Timeout)
		defer cancel()
	}

	defaultProvider := scm.Provider("")
	if typ, prov := config.DetectRemoteSource(fetchURI); typ == config.RemoteTypeSCM {
		defaultProvider = prov
	}

	reg := s.getImportSCMRegistry(lim)
	fetcher, src, err := reg.ForURL(fetchURI)
	if err != nil {
		return nil, mapSCMImportError(err, defaultProvider)
	}

	cred := s.scmCredential(ctx, scmCredRequest{
		Repo:    src.Repo,
		Scope:   scope,
		ScopeID: scopeID,
	})

	stagingDir, err := createSCMImportStagingDir(fetchURI)
	if err != nil {
		if s.resourceLog != nil {
			s.resourceLog.Warn("SCM import failed to create staging directory",
				"provider", src.Repo.Provider, "repo", src.Repo.Canonical(), "error", err)
		}
		return nil, mapSCMImportError(err, src.Repo.Provider)
	}
	root, err := os.OpenRoot(stagingDir)
	if err != nil {
		_ = os.RemoveAll(stagingDir)
		if s.resourceLog != nil {
			s.resourceLog.Warn("SCM import failed to open staging directory",
				"provider", src.Repo.Provider, "repo", src.Repo.Canonical(), "error", err)
		}
		return nil, mapSCMImportError(err, src.Repo.Provider)
	}

	res, fetchErr := fetcher.FetchFolder(ctx, src, cred, root, lim)
	closeErr := root.Close()
	if fetchErr != nil {
		_ = os.RemoveAll(stagingDir)
		kind := ""
		var scme *scmfetch.Error
		if errors.As(fetchErr, &scme) {
			kind = string(scme.Kind)
		}
		if s.resourceLog != nil {
			s.resourceLog.Warn("SCM import fetch failed",
				"provider", src.Repo.Provider, "repo", src.Repo.Canonical(), "kind", kind, "error", fetchErr)
		}
		return nil, mapSCMImportError(fetchErr, src.Repo.Provider)
	}
	if closeErr != nil {
		_ = os.RemoveAll(stagingDir)
		if s.resourceLog != nil {
			s.resourceLog.Warn("SCM import failed to close staging directory",
				"provider", src.Repo.Provider, "repo", src.Repo.Canonical(), "error", closeErr)
		}
		return nil, mapSCMImportError(closeErr, src.Repo.Provider)
	}

	resolvedRef := res.Ref
	if resolvedRef == "" {
		resolvedRef = src.Ref
	}

	return &config.RemoteFetchResult{
		Path:   stagingDir,
		Commit: res.CommitSHA,
		Ref:    resolvedRef,
	}, nil
}

// fetchSCMForAppUpgrade fetches an app upgrade target from bindingURL pinned
// explicitly to targetRef without ambiguous ref/path splitting. The repository
// and subpath are derived from bindingURL + oldRef so a crafted targetRef
// (such as "v0.2.0/other-subpath") can never redirect the subpath, while
// slash-containing branch refs (such as "release/v1") resolve cleanly.
func (s *Server) fetchSCMForAppUpgrade(ctx context.Context, scope, scopeID, bindingURL, oldRef, targetRef, rewrittenURI string) (*config.RemoteFetchResult, error) {
	if !s.isSCMImportURL(rewrittenURI) {
		// Fall back to standard remote fetch path (already validated by withSourceURLRef).
		return s.fetchRemoteForImportWithResult(ctx, scope, scopeID, rewrittenURI)
	}

	if !s.workstation {
		if _, err := s.checkImportSource(rewrittenURI); err != nil {
			return nil, err
		}
	}

	release, err := s.importFetchGateFor().tryAcquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	lim := s.templateReimportLimits()
	if lim.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, lim.Timeout)
		defer cancel()
	}

	defaultProvider := scm.Provider("")
	if typ, prov := config.DetectRemoteSource(bindingURL); typ == config.RemoteTypeSCM {
		defaultProvider = prov
	}

	reg := s.getImportSCMRegistry(lim)
	fetcher, src, err := reg.ForURL(bindingURL)
	if err != nil {
		return nil, mapSCMImportError(err, defaultProvider)
	}

	// Derive the exact bound subpath from bindingURL + oldRef so slash-containing
	// oldRef values (e.g. "release/v1") don't leak trailing ref segments into src.Path.
	boundPath := src.Path
	if oldRef != "" && len(src.RefAmbiguous) > 0 {
		oldSegs := strings.Split(strings.Trim(oldRef, "/"), "/")
		if len(src.RefAmbiguous) >= len(oldSegs) {
			match := true
			for i := range oldSegs {
				if src.RefAmbiguous[i] != oldSegs[i] {
					match = false
					break
				}
			}
			if match {
				boundPath = strings.Join(src.RefAmbiguous[len(oldSegs):], "/")
			}
		}
	}
	src.Path = boundPath
	if targetRef != "" {
		src.Ref = targetRef
	}
	// Clear RefAmbiguous so the fetcher resolves targetRef verbatim and never
	// splits targetRef into a shorter ref + injected subpath.
	src.RefAmbiguous = nil

	cred := s.scmCredential(ctx, scmCredRequest{
		Repo:    src.Repo,
		Scope:   scope,
		ScopeID: scopeID,
	})

	stagingDir, err := createSCMImportStagingDir(rewrittenURI)
	if err != nil {
		return nil, mapSCMImportError(err, src.Repo.Provider)
	}
	root, err := os.OpenRoot(stagingDir)
	if err != nil {
		_ = os.RemoveAll(stagingDir)
		return nil, mapSCMImportError(err, src.Repo.Provider)
	}

	res, fetchErr := fetcher.FetchFolder(ctx, src, cred, root, lim)
	closeErr := root.Close()
	if fetchErr != nil {
		_ = os.RemoveAll(stagingDir)
		return nil, mapSCMImportError(fetchErr, src.Repo.Provider)
	}
	if closeErr != nil {
		_ = os.RemoveAll(stagingDir)
		return nil, mapSCMImportError(closeErr, src.Repo.Provider)
	}

	return &config.RemoteFetchResult{
		Path:   stagingDir,
		Commit: res.CommitSHA,
	}, nil
}

func createSCMImportStagingDir(fetchURI string) (string, error) {
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		return "", fmt.Errorf("failed to get cache directory: %w", err)
	}
	cacheDir := filepath.Join(globalDir, "cache", "remote-templates")
	if _, err := config.EnsurePrivateStateDir(cacheDir, 0o755); err != nil {
		return "", fmt.Errorf("failed to create cache directory: %w", err)
	}
	hash := sha256.Sum256([]byte(fetchURI))
	return os.MkdirTemp(cacheDir, fmt.Sprintf("%x-*", hash[:8]))
}

func (s *Server) getImportSCMRegistry(lim scmfetch.Limits) *scmfetch.Registry {
	reg := scmfetch.NewRegistry(nil)
	reg.Register(githubfetch.NewFetcher(s.getImportGitHubClient(lim)))
	if s.experimentEnabled(experiments.SCMMultiProvider) {
		gitlabfetch.Register(reg, s.getImportGitLabClient(lim))
		bitbucketfetch.Register(reg, s.getImportBitbucketClient(lim))
		adofetch.Register(reg, s.getImportADOClient(lim))
	}
	return reg
}

func (s *Server) getImportGitHubClient(lim githubfetch.Limits) *githubfetch.Client {
	if s.templateGitHubClient == nil && importGitHubClientOverride != nil {
		return importGitHubClientOverride(s)
	}
	return s.getTemplateGitHubClient(lim)
}

func (s *Server) gitlabCooldown() *scmfetch.Cooldown {
	if s.glCooldown != nil {
		return s.glCooldown
	}
	return sharedGitLabCooldown
}

func (s *Server) getImportGitLabClient(lim scmfetch.Limits) *gitlabfetch.Client {
	if s.templateGitLabClient != nil {
		return s.templateGitLabClient
	}
	ep := gitlabfetch.DefaultEndpoint()
	doer := s.newImportGitLabDoer(ep, lim)
	return gitlabfetch.New(gitlabfetch.Options{
		Endpoint:   ep,
		Doer:       doer,
		Cooldown:   s.gitlabCooldown(),
		MaxRetries: 2,
	})
}

func (s *Server) newImportGitLabDoer(ep gitlabfetch.Endpoint, lim scmfetch.Limits) scmfetch.Doer {
	network := s.templateReimportNetworkMode()
	reqTimeout := lim.RequestTimeout
	if reqTimeout <= 0 {
		reqTimeout = lim.Timeout
	}
	return scmfetch.NewDoer(ep.AllowedHosts(), network, lim.MaxDownload, reqTimeout, s.resourceLog)
}

func (s *Server) bitbucketCooldown() *scmfetch.Cooldown {
	if s.bbCooldown != nil {
		return s.bbCooldown
	}
	return sharedBitbucketCooldown
}

func (s *Server) getImportBitbucketClient(lim scmfetch.Limits) *bitbucketfetch.Client {
	if s.templateBitbucketClient != nil {
		return s.templateBitbucketClient
	}
	ep := bitbucketfetch.DefaultEndpoint()
	doer := s.newImportBitbucketDoer(ep, lim)
	return bitbucketfetch.New(bitbucketfetch.Options{
		Endpoint:   ep,
		Doer:       doer,
		Cooldown:   s.bitbucketCooldown(),
		MaxRetries: 2,
	})
}

func (s *Server) newImportBitbucketDoer(ep bitbucketfetch.Endpoint, lim scmfetch.Limits) scmfetch.Doer {
	network := s.templateReimportNetworkMode()
	reqTimeout := lim.RequestTimeout
	if reqTimeout <= 0 {
		reqTimeout = lim.Timeout
	}
	return scmfetch.NewDoer(ep.AllowedHosts(), network, lim.MaxDownload, reqTimeout, s.resourceLog)
}

func (s *Server) adoCooldownTracker() *scmfetch.Cooldown {
	if s.adoCooldown != nil {
		return s.adoCooldown
	}
	return sharedADOCooldown
}

func (s *Server) getImportADOClient(lim scmfetch.Limits) *adofetch.Client {
	if s.templateADOClient != nil {
		return s.templateADOClient
	}
	ep := adofetch.DefaultEndpoint()
	doer := s.newImportADODoer(ep, lim)
	return adofetch.New(adofetch.Options{
		Endpoint:   ep,
		Doer:       doer,
		Cooldown:   s.adoCooldownTracker(),
		MaxRetries: 2,
	})
}

func (s *Server) newImportADODoer(ep adofetch.Endpoint, lim scmfetch.Limits) scmfetch.Doer {
	network := s.templateReimportNetworkMode()
	reqTimeout := lim.RequestTimeout
	if reqTimeout <= 0 {
		reqTimeout = lim.Timeout
	}
	return scmfetch.NewNoRedirectDoer(ep.AllowedHosts(), network, lim.MaxDownload, reqTimeout, s.resourceLog)
}

// errImportGCSFetchFailed is the caller-facing error for a failed Cloud
// Storage fetch.
var errImportGCSFetchFailed = errors.New("the Cloud Storage source could not be read; check the path and that the Hub has access to it")

// importDownloader returns the download hook for hosted server-side non-GitHub
// archive fetches.
func (s *Server) importDownloader() config.RemoteDownloadFunc {
	if importDownloadOverride != nil {
		return importDownloadOverride
	}
	return newImportDownloader(s.resourceLog)
}

type importBytesFetcher interface {
	FetchBytes(ctx context.Context, rawURL string) (*remotefetch.Result, error)
}

// githubArchiveFetchConfig returns the remotefetch.Config used by hosted Hubs
// for user-supplied https://github.com/... archive downloads (redirects are
// restricted to github.com and codeload.github.com, up to 3 hops, vetted
// network, no Authorization).
func githubArchiveFetchConfig(logger *slog.Logger) remotefetch.Config {
	if logger == nil {
		logger = slog.Default()
	}
	return remotefetch.Config{
		MaxBytes:     importMaxDownloadBytes,
		Timeout:      importDownloadTimeout,
		MaxRedirects: importGitHubArchiveMaxRedirects,
		AllowedHosts: githubArchiveHosts,
		Network:      remotefetch.NetworkVetted,
		Logger:       logger,
	}
}

// newImportDownloader returns the SSRF-safe download hook for hosted Hubs
// fetching archive sources. User-supplied https://github.com/... archive
// downloads follow redirects only within githubArchiveHosts (github.com and
// codeload.github.com, up to 3 hops, NetworkVetted, never sending
// Authorization). Allowlisted non-GitHub HTTPS archive downloads block all
// redirects.
func newImportDownloader(logger *slog.Logger) config.RemoteDownloadFunc {
	if logger == nil {
		logger = slog.Default()
	}
	direct := remotefetch.New(remotefetch.Config{
		MaxBytes:         importMaxDownloadBytes,
		Timeout:          importDownloadTimeout,
		DisableRedirects: true,
		Logger:           logger,
	})
	githubArchive := remotefetch.New(githubArchiveFetchConfig(logger))
	return newImportDownloaderWithFetchers(direct, githubArchive)
}

func newImportDownloaderWithFetchers(direct, githubArchive importBytesFetcher) config.RemoteDownloadFunc {
	return func(ctx context.Context, rawURL, _ string) ([]byte, error) {
		var (
			res *remotefetch.Result
			err error
		)
		if isGitHubArchiveDownloadURL(rawURL) {
			res, err = githubArchive.FetchBytes(ctx, rawURL)
		} else {
			res, err = direct.FetchBytes(ctx, rawURL)
		}
		if err != nil {
			return nil, importDownloadError(err)
		}
		return res.Body, nil
	}
}

// isGitHubArchiveDownloadURL reports whether rawURL targets github.com over
// https (for example https://github.com/<owner>/<repo>/archive/<ref>.tar.gz).
func isGitHubArchiveDownloadURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Scheme, "https") && strings.EqualFold(u.Hostname(), "github.com")
}

// errImportDownloadFailed is the caller-facing error for a failed non-GitHub
// archive download. remotefetch logs the reason and detail server-side; the
// caller never learns whether an address was refused, a status code, or a body.
var errImportDownloadFailed = errors.New("the source could not be downloaded; check the URL and that the source is public or a repository credential is set")

// importDownloadError maps a remotefetch error on a non-GitHub archive
// download to a fixed message.
func importDownloadError(err error) error {
	var fe *remotefetch.Error
	if errors.As(err, &fe) {
		switch fe.Reason {
		case remotefetch.ReasonTooLarge:
			return fmt.Errorf("%w (the download is larger than %d MiB)", config.ErrRemoteFetchLimit, importMaxDownloadBytes>>20)
		case remotefetch.ReasonTimeout:
			return config.ErrRemoteDownloadTimeout
		}
	}
	return errImportDownloadFailed
}
