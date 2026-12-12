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

package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts/remotefetch"
	"github.com/GoogleCloudPlatform/scion/pkg/ghauth"
	"github.com/GoogleCloudPlatform/scion/pkg/githubfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmauth"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

const (
	githubMaxRetries = 4

	// githubRequestTimeout bounds a single metadata HTTP attempt (resolving a
	// commit SHA or listing directory contents), independent of the caller's
	// own ctx deadline.
	githubRequestTimeout = 5 * time.Second

	// githubDownloadRequestTimeout bounds a single raw-file download attempt
	// (up to SkillLimits().MaxFileBytes = 10 MiB).
	githubDownloadRequestTimeout = 20 * time.Second

	// githubResolveBudget bounds a Resolve call when the caller's ctx carries
	// no deadline, leaving slack under the CLI's ~30s create timeout.
	githubResolveBudget = 20 * time.Second

	// githubMaxTreeResponseBytes bounds how much of a git trees API response
	// the transport will read.
	githubMaxTreeResponseBytes = 16 << 20
)

// GitHubSkillResolver resolves skills from GitHub repositories using
// pkg/githubfetch over remotefetch in NetworkSystem mode (honouring
// HTTPS_PROXY while still enforcing HTTPS, host allowlist, redirect cap, and
// hop-0 Authorization).
type GitHubSkillResolver struct {
	doer                 githubfetch.Doer  // Optional override for tests; nil uses remotefetch NetworkSystem (or httpClient if set)
	httpClient           *http.Client      // Optional test seam; adapted to githubfetch.Doer when doer is nil
	token                string            // Default GITHUB_TOKEN for authenticated requests
	installationID       int64             // Optional GitHub App installation ID backing token; keys rate-limit cooldown across mints
	provisionCredentials map[string]string // Per-URI named credentials from ProvisionCredentials
	apiBase              string            // Empty uses githubfetch.DefaultEndpoint(); override in tests
	rawBase              string            // Empty uses githubfetch.DefaultEndpoint(); override in tests
	resolutionCache      *GitHubResolutionCache

	// cooldown holds requests back per credential scope after a GitHub
	// rate-limit response (see githubfetch.Cooldown). Constructors set the
	// process-wide githubfetch.SharedCooldown; a resolver built as a struct
	// literal gets its own tracker on first use (see cooldownTracker).
	cooldown     *githubfetch.Cooldown
	cooldownOnce sync.Once

	defaultDoerMu sync.Mutex
	defaultDoer   githubfetch.Doer

	// Zero values fall back to githubResolveBudget, githubRequestTimeout and
	// githubDownloadRequestTimeout; tests shrink them to run quickly.
	resolveBudget   time.Duration
	requestTimeout  time.Duration
	downloadTimeout time.Duration

	// maxConcurrent bounds the refs one Resolve call resolves at once; zero
	// means githubResolveConcurrency.
	maxConcurrent int

	// maxFileConcurrent bounds concurrent raw-file downloads across this
	// resolver; zero means githubFileFetchConcurrency.
	maxFileConcurrent int
	fileSem           chan struct{}
	fileSemOnce       sync.Once
}

// durationOr returns d, or def when d is unset.
func durationOr(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// endpoint returns the githubfetch.Endpoint for this resolver, defaulting to
// githubfetch.DefaultEndpoint() unless tests overrode apiBase or rawBase.
func (r *GitHubSkillResolver) endpoint() githubfetch.Endpoint {
	ep := githubfetch.DefaultEndpoint()
	if r.apiBase != "" {
		ep.APIBase = r.apiBase
	}
	if r.rawBase != "" {
		ep.RawBase = r.rawBase
	}
	return ep
}

// effectiveDoer returns the githubfetch.Doer used for GitHub requests.
// Production resolvers use remotefetch in NetworkSystem mode (honouring
// HTTPS_PROXY) wrapped with timeoutDoer so attemptTimeout bounds every
// individual attempt (e.g. 5s for metadata, 20s for downloads) while sharing
// one underlying remotefetch connection pool. Tests may inject r.doer or
// r.httpClient.
func (r *GitHubSkillResolver) effectiveDoer(ep githubfetch.Endpoint, attemptTimeout time.Duration) githubfetch.Doer {
	if r.doer != nil {
		return &causeRecordingDoer{inner: r.doer}
	}
	if r.httpClient != nil {
		return &causeRecordingDoer{inner: &httpClientDoer{client: r.httpClient, timeout: attemptTimeout}}
	}
	r.defaultDoerMu.Lock()
	if r.defaultDoer == nil {
		r.defaultDoer = githubfetch.NewDoer(ep, remotefetch.NetworkSystem, githubMaxTreeResponseBytes, durationOr(r.downloadTimeout, githubDownloadRequestTimeout), nil)
	}
	doer := r.defaultDoer
	r.defaultDoerMu.Unlock()
	return &causeRecordingDoer{inner: &timeoutDoer{inner: doer, timeout: attemptTimeout}}
}

// closeIdleConnections closes idle keep-alive connections held by this
// resolver's own lazily-created defaultDoer. Externally supplied doers
// (r.doer, r.httpClient) are left untouched so a shared transport is never
// closed under other callers.
func (r *GitHubSkillResolver) closeIdleConnections() {
	r.defaultDoerMu.Lock()
	doer := r.defaultDoer
	r.defaultDoerMu.Unlock()
	if closer, ok := doer.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

// timeoutDoer wraps a githubfetch.Doer with a per-attempt context deadline
// whose cancel func is tied to the response body's Close().
type timeoutDoer struct {
	inner   githubfetch.Doer
	timeout time.Duration
}

func (d *timeoutDoer) Open(ctx context.Context, r githubfetch.Request) (*githubfetch.Response, error) {
	if d.timeout <= 0 {
		return d.inner.Open(ctx, r)
	}
	reqCtx, cancel := context.WithTimeout(ctx, d.timeout)
	resp, err := d.inner.Open(reqCtx, r)
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = &cancelOnCloseBody{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

// githubClient builds a githubfetch.Client sharing this resolver's endpoint,
// cooldown tracker, and transport.
func (r *GitHubSkillResolver) githubClient(attemptTimeout time.Duration) *githubfetch.Client {
	ep := r.endpoint()
	cd := r.cooldownTracker()
	return githubfetch.New(githubfetch.Options{
		Endpoint:   ep,
		Doer:       r.effectiveDoer(ep, attemptTimeout),
		Cooldown:   cd,
		Clock:      cd.Now,
		MaxRetries: githubMaxRetries,
	})
}

// httpClientDoer adapts an *http.Client (used by tests with httptest.Server)
// to githubfetch.Doer, applying a per-attempt timeout and translating
// transport errors into remotefetch.Error so githubfetch.Client retries and
// classifies them identically to production remotefetch.
type httpClientDoer struct {
	client  *http.Client
	timeout time.Duration
}

func (d *httpClientDoer) Open(ctx context.Context, r githubfetch.Request) (*githubfetch.Response, error) {
	reqCtx := ctx
	var cancel context.CancelFunc
	if d.timeout > 0 {
		reqCtx, cancel = context.WithTimeout(ctx, d.timeout)
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, r.URL, nil)
	if err != nil {
		if cancel != nil {
			cancel()
		}
		return nil, err
	}
	if r.Authorization != "" {
		req.Header.Set("Authorization", r.Authorization)
	}
	for k, vals := range r.Header {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	resp, err := d.client.Do(req)
	if err != nil {
		if cancel != nil {
			cancel()
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, &remotefetch.Error{Reason: remotefetch.ReasonTimeout, Detail: err.Error()}
		}
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			return nil, &remotefetch.Error{Reason: remotefetch.ReasonTimeout, Detail: err.Error()}
		}
		return nil, &remotefetch.Error{Reason: remotefetch.ReasonConnect, Detail: err.Error()}
	}
	body := resp.Body
	if cancel != nil {
		body = &cancelOnCloseBody{ReadCloser: body, cancel: cancel}
	}
	return &githubfetch.Response{
		Status: resp.StatusCode,
		Header: resp.Header,
		Body:   body,
	}, nil
}

// cancelOnCloseBody ties a per-attempt context's cancel func to the lifetime
// of the response body it guards.
type cancelOnCloseBody struct {
	ReadCloser interface {
		Read([]byte) (int, error)
		Close() error
	}
	cancel context.CancelFunc
}

func (b *cancelOnCloseBody) Read(p []byte) (int, error) {
	return b.ReadCloser.Read(p)
}

func (b *cancelOnCloseBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

// causeRecordingDoer records retryable attempt failures on the shared flight
// context (see recordAttemptCause) so waiters whose own deadline expires while
// a shared fetch is retrying can report the latest upstream cause.
type causeRecordingDoer struct {
	inner githubfetch.Doer
}

func (d *causeRecordingDoer) Open(ctx context.Context, r githubfetch.Request) (*githubfetch.Response, error) {
	resp, err := d.inner.Open(ctx, r)
	if err != nil {
		var fe *remotefetch.Error
		if errors.As(err, &fe) {
			switch fe.Reason {
			case remotefetch.ReasonTimeout:
				recordAttemptCause(ctx, &githubResolveError{
					code: SkillErrCodeTimeout,
					msg:  "GitHub request timed out",
				})
			case remotefetch.ReasonConnect:
				recordAttemptCause(ctx, &githubResolveError{
					code: SkillErrCodeUnreachable,
					msg:  "GitHub request got no response",
				})
			case remotefetch.ReasonStatus:
				if fe.Status >= http.StatusInternalServerError {
					var ra string
					if fe.Header != nil {
						ra = fe.Header.Get("Retry-After")
					}
					recordAttemptCause(ctx, &githubResolveError{
						code:       SkillErrCodeUpstreamUnavailable,
						status:     fe.Status,
						retryAfter: ra,
						msg:        fmt.Sprintf("GitHub request failed (status %d)", fe.Status),
					})
				} else {
					recordAttemptCause(ctx, nil)
				}
			}
		}
		return nil, err
	}
	if resp.Status >= http.StatusInternalServerError {
		var ra string
		if resp.Header != nil {
			ra = resp.Header.Get("Retry-After")
		}
		recordAttemptCause(ctx, &githubResolveError{
			code:       SkillErrCodeUpstreamUnavailable,
			status:     resp.Status,
			retryAfter: ra,
			msg:        fmt.Sprintf("GitHub request failed (status %d)", resp.Status),
		})
	} else {
		recordAttemptCause(ctx, nil)
	}
	return resp, nil
}

// NewGitHubSkillResolver creates a resolver for gh:// and GitHub URL skills.
// Reads GITHUB_TOKEN from environment for authenticated API access.
// If a resolution cache directory is available, cached resolution results
// are reused to avoid redundant GitHub API calls.
func NewGitHubSkillResolver() *GitHubSkillResolver {
	return newGitHubSkillResolver(openDefaultResolutionCache())
}

// openDefaultResolutionCache opens the resolution cache in its default
// directory, or returns nil (with a warning) if that is not possible.
func openDefaultResolutionCache() *GitHubResolutionCache {
	cacheDir, cacheDirErr := GitHubResolutionCacheDir()
	if cacheDirErr != nil {
		// Print to stderr unconditionally: without a cache every request hits the
		// GitHub API fresh, directly contributing to rate-limit exhaustion.
		fmt.Fprintf(os.Stderr, "github: WARNING: failed to determine resolution cache dir: %v; proceeding without cache\n", cacheDirErr)
		return nil
	}
	cache, cacheErr := NewGitHubResolutionCache(cacheDir, DefaultResolutionCacheTTL)
	if cacheErr != nil {
		// Same rationale: operators need to see cache failures in production logs.
		fmt.Fprintf(os.Stderr, "github: WARNING: failed to initialize resolution cache at %s: %v (proceeding without cache)\n", cacheDir, cacheErr)
		return nil
	}
	return cache
}

func newGitHubSkillResolver(cache *GitHubResolutionCache) *GitHubSkillResolver {
	return &GitHubSkillResolver{
		token:           os.Getenv("GITHUB_TOKEN"),
		resolutionCache: cache,
		cooldown:        githubfetch.SharedCooldown(),
	}
}

// cooldownTracker returns r.cooldown, creating a tracker private to this
// resolver when none was set, so a resolver built as a struct literal (as
// tests do) never shares cooldown state with any other.
func (r *GitHubSkillResolver) cooldownTracker() *githubfetch.Cooldown {
	r.cooldownOnce.Do(func() {
		if r.cooldown == nil {
			r.cooldown = githubfetch.NewCooldown(nil)
		}
	})
	return r.cooldown
}

// NewGitHubSkillResolverWithCredentials constructs a resolver with an explicit
// default token and a named-credential map for per-URI lookup.
//
// Token resolution order for bare gh:// URIs (no ?token= suffix):
//  1. defaultToken (from req.ResolvedEnv["GITHUB_TOKEN"] — GitHub App or env-type secret).
//  2. GITHUB_TOKEN from the broker process environment (os.Getenv, set by NewGitHubSkillResolver).
//  3. GITHUB_TOKEN from provisionCredentials (project secret of any type).
//  4. No token — unauthenticated calls, subject to GitHub's 60 req/hr per-IP limit.
//
// provisionCredentials maps secret name → value; may be nil.
// If cache is non-nil, it is used as the singleton resolution cache (e.g., from
// the broker server struct) instead of the per-resolver cache created by
// NewGitHubSkillResolver. Pass nil to open the default cache for this resolver.
func NewGitHubSkillResolverWithCredentials(defaultToken string, provisionCredentials map[string]string, cache *GitHubResolutionCache) *GitHubSkillResolver {
	if cache == nil {
		cache = openDefaultResolutionCache()
	}
	r := newGitHubSkillResolver(cache)
	if defaultToken != "" {
		r.token = defaultToken
	} else if r.token == "" {
		if val := provisionCredentials["GITHUB_TOKEN"]; val != "" {
			r.token = val
		}
	}
	r.provisionCredentials = provisionCredentials
	return r
}

// SetInstallationID associates the resolver's default token (r.token) with a
// GitHub App installation ID so rate-limit cooldowns are keyed by installation
// ("app:<id>") rather than by per-mint token fingerprint, allowing cooldowns to
// carry across agent creates for the same installation (ptone/scion#2664).
// Non-positive IDs clear the association. Named credentials (?token= and GH_*
// convention keys) are unaffected and remain keyed by their own fingerprint.
func (r *GitHubSkillResolver) SetInstallationID(installationID int64) {
	if installationID <= 0 {
		r.installationID = 0
		return
	}
	r.installationID = installationID
}

// brokerCredential constructs a githubfetch.Credential for a broker/CLI token
// with scope "env:<sha256(token)[:32]>" (16 bytes hex, matching
// githubfetch.Credential.EffectiveScope and CLI credentials), or anonymous
// scope when token is empty.
func brokerCredential(token string) githubfetch.Credential {
	if token == "" {
		return githubfetch.Credential{
			Scope: githubfetch.AnonScope,
			Kind:  githubfetch.CredAnonymous,
		}
	}
	return githubfetch.Credential{
		Token: token,
		Scope: "env:" + githubfetch.TokenFingerprint(token)[:32],
		Kind:  githubfetch.CredEnv,
	}
}

// tokenForRef returns the appropriate githubfetch.Credential for the given ref.
//
// Resolution precedence:
//  1. Explicit ?token=SECRET_NAME on the URI — looked up in provisionCredentials.
//  2. Repo-specific convention key GH_{OWNER}__{REPO} from provisionCredentials.
//  3. Owner-level convention key GH_{OWNER} from provisionCredentials.
//  4. Default GITHUB_TOKEN cascade (r.token).
//  5. Anonymous — works for public repos.
//
// If ?token= is present but the named secret is missing, an error is returned.
// Missing convention keys are not errors — the resolver silently falls through.
func (r *GitHubSkillResolver) tokenForRef(ref *GitHubSkillRef) (githubfetch.Credential, error) {
	cred, source, err := r.lookupToken(ref)
	if err != nil {
		return githubfetch.Credential{}, err
	}
	switch source {
	case tokenSourceRepoKey:
		util.Debugf("github: using credential %s for %s/%s", ghauth.RepoKey(ref.Owner, ref.Repo), ref.Owner, ref.Repo)
	case tokenSourceOwnerKey:
		util.Debugf("github: using credential %s for %s/%s", ghauth.OwnerKey(ref.Owner), ref.Owner, ref.Repo)
	case tokenSourceDefault:
		util.Debugf("github: no convention credential for %s/%s, using default", ref.Owner, ref.Repo)
	case tokenSourceNone:
		fmt.Fprintf(os.Stderr, "github: WARNING: no credential available for %s/%s, attempting unauthenticated\n", ref.Owner, ref.Repo)
	}
	return cred, nil
}

type tokenSource int

const (
	tokenSourceNone tokenSource = iota
	tokenSourceSecretParam
	tokenSourceRepoKey
	tokenSourceOwnerKey
	tokenSourceDefault
)

// lookupToken is the credential lookup behind tokenForRef, without logging,
// so the install step can repeat it (see CredentialForURI).
func (r *GitHubSkillResolver) lookupToken(ref *GitHubSkillRef) (githubfetch.Credential, tokenSource, error) {
	// Priority 1: Explicit ?token= override.
	if ref.TokenSecretName != "" {
		if foreign, ok := scmauth.ForeignProviderForSecretName(scm.GitHub, ref.TokenSecretName); ok {
			return githubfetch.Credential{}, tokenSourceNone, fmt.Errorf("secret %q belongs to provider %s and cannot be used with %s skill refs", ref.TokenSecretName, foreign, scm.GitHub)
		}
		if val := r.provisionCredentials[ref.TokenSecretName]; val != "" {
			if !strings.HasPrefix(ref.TokenSecretName, scmauth.Prefix(scm.GitHub)) &&
				ref.TokenSecretName != scmauth.DefaultKey(scm.GitHub) &&
				!scmauth.TokenParamAllowed(scm.GitHub, ref.TokenSecretName, val) {
				return githubfetch.Credential{}, tokenSourceNone, fmt.Errorf("secret %q is not a %s credential", ref.TokenSecretName, scm.GitHub)
			}
			return brokerCredential(val), tokenSourceSecretParam, nil
		}
		return githubfetch.Credential{}, tokenSourceNone, fmt.Errorf("secret %q not found in ProvisionCredentials; ensure it is set at project scope", ref.TokenSecretName)
	}

	// Priority 2: Repo-specific convention key (GH_OWNER__REPO).
	if val := r.provisionCredentials[ghauth.RepoKey(ref.Owner, ref.Repo)]; val != "" {
		return brokerCredential(val), tokenSourceRepoKey, nil
	}

	// Priority 3: Owner-level convention key (GH_OWNER).
	if val := r.provisionCredentials[ghauth.OwnerKey(ref.Owner)]; val != "" {
		return brokerCredential(val), tokenSourceOwnerKey, nil
	}

	// Priority 4: Default GITHUB_TOKEN cascade.
	if r.token != "" {
		if r.installationID > 0 {
			return githubfetch.Credential{
				Token: r.token,
				Scope: "app:" + strconv.FormatInt(r.installationID, 10),
				Kind:  githubfetch.CredAppInstallation,
			}, tokenSourceDefault, nil
		}
		return brokerCredential(r.token), tokenSourceDefault, nil
	}

	// Priority 5: No credential available — unauthenticated.
	return brokerCredential(""), tokenSourceNone, nil
}

// CredentialForURI returns the credential this resolver uses for the gh://
// skill URI, by the same lookup as resolution (lookupToken), or "" if the
// URI does not parse, a named secret is unavailable, or no credential
// applies. The broker installs it as the GitHubCredentialLookup for the
// request, for skills this resolver served without file content.
func (r *GitHubSkillResolver) CredentialForURI(uri string) string {
	ghRef, err := ParseGitHubSkillURI(uri)
	if err != nil {
		return ""
	}
	cred, _, err := r.lookupToken(ghRef)
	if err != nil {
		return ""
	}
	return cred.Token
}

// CredentialSourceForURI returns a label naming where CredentialForURI's
// credential for uri comes from: the secret named by ?token=, the GH_*
// convention key that matched (names only, never values), or the default
// GITHUB_TOKEN. It returns "" when CredentialForURI would return "".
func (r *GitHubSkillResolver) CredentialSourceForURI(uri string) string {
	ghRef, err := ParseGitHubSkillURI(uri)
	if err != nil {
		return ""
	}
	_, source, err := r.lookupToken(ghRef)
	if err != nil {
		return ""
	}
	switch source {
	case tokenSourceSecretParam:
		return fmt.Sprintf("the credential %s named by ?token=", ghRef.TokenSecretName)
	case tokenSourceRepoKey:
		return "the credential " + ghauth.RepoKey(ghRef.Owner, ghRef.Repo)
	case tokenSourceOwnerKey:
		return "the credential " + ghauth.OwnerKey(ghRef.Owner)
	case tokenSourceDefault:
		return gitHubCredSourceDefault
	}
	return ""
}

// WithInstallCredentials returns ctx with what the install step needs to
// download files of gh:// skills: this resolver's CredentialForURI as the
// GitHub credential lookup, and defaultToken (when non-empty) as the default
// GitHub token for skills resolved elsewhere, such as by the Hub. Callers
// pass the context returned here to provisioning, which also resolves skills
// with it.
func (r *GitHubSkillResolver) WithInstallCredentials(ctx context.Context, defaultToken string) context.Context {
	if defaultToken != "" {
		ctx = ContextWithGitHubToken(ctx, defaultToken)
	}
	ctx = contextWithGitHubCredentialSourceLookup(ctx, r.CredentialSourceForURI)
	return ContextWithGitHubCredentialLookup(ctx, r.CredentialForURI)
}

// FlushCache writes any resolution cache entries still waiting for their
// delayed write (see GitHubResolutionCache.Flush). Short-lived processes
// call it before exiting so persistence does not depend on the delay.
func (r *GitHubSkillResolver) FlushCache() {
	if r.resolutionCache != nil {
		r.resolutionCache.Flush()
	}
}

// hasAllFileContent reports whether every file of skill carries its
// content, i.e. install needs no download for it.
func hasAllFileContent(skill ResolvedSkill) bool {
	for _, f := range skill.Files {
		if f.Content == nil {
			return false
		}
	}
	return true
}

// skillFilesHaveModes reports whether every file of skill records a mode.
// Resolvers that read GitHub trees set one on every file; an entry cached
// before they did has none, and is treated as absent so the ref is
// resolved again with its modes (ptone/scion#5781).
func skillFilesHaveModes(files []ResolvedFile) bool {
	for _, f := range files {
		if f.Mode == "" {
			return false
		}
	}
	return true
}

func (r *GitHubSkillResolver) ResolverName() string { return "github" }

// PreferFallback implements agent.RouteFilter. It reports whether ref needs a
// credential the Hub cannot hold — an explicit ?token= secret (which lives
// only in the broker's ProvisionCredentials) or a GH_{OWNER} /
// GH_{OWNER}__{REPO} convention credential — so the ref should be routed
// directly to this resolver instead of making a Hub round trip that can only
// fail or fall back.
func (r *GitHubSkillResolver) PreferFallback(ref api.SkillReference) bool {
	ghRef, err := ParseGitHubSkillURI(ref.URI)
	if err != nil {
		return false
	}
	return r.credentialSource(ghRef) != ""
}

func (r *GitHubSkillResolver) Resolve(ctx context.Context, refs []api.SkillReference, opts ResolveOpts) (*ResolveResult, error) {
	defer r.closeIdleConnections()
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, durationOr(r.resolveBudget, githubResolveBudget))
		defer cancel()
	}

	return r.resolveAll(ctx, refs, opts), nil
}

// githubResolveConcurrency bounds how many refs a single Resolve call
// resolves at once.
const githubResolveConcurrency = 4

// githubFileFetchConcurrency bounds the total number of raw-file downloads
// a single GitHubSkillResolver instance runs concurrently across its
// in-flight skill resolutions (per agent provision on the broker, not
// process-wide). Sharing one semaphore per resolver prevents multiplicative
// concurrency (githubResolveConcurrency × per-skill workers) within a
// provision while keeping large skills (50-100+ files) well within
// githubResolveBudget.
const githubFileFetchConcurrency = 8

// refOutcome is the result of resolving one ref: exactly one of skill and
// rerr is set.
type refOutcome struct {
	skill *ResolvedSkill
	rerr  *ResolveError
}

// resolveAll resolves refs with at most r.concurrency() in flight and
// returns the results in input order.
func (r *GitHubSkillResolver) resolveAll(ctx context.Context, refs []api.SkillReference, opts ResolveOpts) *ResolveResult {
	outcomes := make([]refOutcome, len(refs))
	sem := make(chan struct{}, r.concurrency())
	var wg sync.WaitGroup

	for i, ref := range refs {
		ghRef, err := ParseGitHubSkillURI(ref.URI)
		if err != nil {
			outcomes[i].rerr = &ResolveError{
				URI: ref.URI, Code: SkillErrCodeInvalidURI, Message: err.Error(),
			}
			continue
		}

		sem <- struct{}{}
		wg.Add(1)
		go func(i int, ref api.SkillReference, ghRef *GitHubSkillRef) {
			defer wg.Done()
			defer func() { <-sem }()
			defer func() {
				if p := recover(); p != nil {
					outcomes[i] = panicOutcome(ref, p)
				}
			}()
			outcomes[i] = r.resolveRef(ctx, ghRef, ref, opts)
		}(i, ref, ghRef)
	}
	wg.Wait()

	result := &ResolveResult{}
	for _, o := range outcomes {
		if o.rerr != nil {
			result.Errors = append(result.Errors, *o.rerr)
			continue
		}
		result.Resolved = append(result.Resolved, *o.skill)
	}
	return result
}

// concurrency returns the per-Resolve bound on refs in flight.
func (r *GitHubSkillResolver) concurrency() int {
	if r.maxConcurrent > 0 {
		return r.maxConcurrent
	}
	return githubResolveConcurrency
}

// fileConcurrency returns this resolver's bound on concurrent raw-file
// downloads (per agent provision on the broker, not process-wide).
func (r *GitHubSkillResolver) fileConcurrency() int {
	if r.maxFileConcurrent > 0 {
		return r.maxFileConcurrent
	}
	return githubFileFetchConcurrency
}

// fileDownloadSem returns this resolver's semaphore bounding concurrent
// FetchFile calls across its in-flight skill resolutions (per agent
// provision on the broker, not process-wide).
func (r *GitHubSkillResolver) fileDownloadSem() chan struct{} {
	r.fileSemOnce.Do(func() {
		r.fileSem = make(chan struct{}, r.fileConcurrency())
	})
	return r.fileSem
}

// panicOutcome reports a panic recovered while resolving ref.
// Only the redacted ref and the panic type are logged — never the panic value
// or a raw stack trace — so a panic on a path holding tokens or response
// bodies cannot write secret material to logs.
func panicOutcome(ref api.SkillReference, p any) refOutcome {
	slog.Error("github: panic during skill resolution",
		"uri", LoggedSkillRef(ref.URI), "panic_type", fmt.Sprintf("%T", p))
	return refOutcome{rerr: &ResolveError{
		URI: ref.URI, Code: SkillErrCodeResolveFailed,
		Message: "internal error during GitHub skill resolution",
	}}
}

// resolveRef resolves one parsed ref and classifies a failure into the
// ResolveError the caller reports for it.
func (r *GitHubSkillResolver) resolveRef(ctx context.Context, ghRef *GitHubSkillRef, ref api.SkillReference, opts ResolveOpts) refOutcome {
	resolved, err := r.resolveOne(ctx, ghRef, ref, opts.ProjectID, opts.UserID)
	if err == nil {
		return refOutcome{skill: resolved}
	}
	code := SkillErrCodeResolveFailed
	var retryAfter string
	var rerr *githubResolveError
	if errors.As(err, &rerr) {
		code = rerr.code
		retryAfter = rerr.retryAfter
	}
	return refOutcome{rerr: &ResolveError{
		URI: ref.URI, Code: code, Message: err.Error(), RetryAfter: retryAfter,
		Status: upstreamStatus(err),
	}}
}

// resolutionCacheKeyForHost builds the canonical githubfetch.TreeCacheKey for
// ghRef and cred on apiHost. Owner and repo are lowercased; ref and path
// preserve case; an empty ref normalizes to "HEAD".
//
// Note: unlike the Hub's two-level cache (which keys mutable refs under "ref:"
// and immutable commit-pinned trees under "tree:"), the broker cache stores the
// whole resolved skill under a single key keyed by the requested ref (branch,
// tag, HEAD, or SHA) using the "tree:" prefix.
func resolutionCacheKeyForHost(apiHost string, ghRef *GitHubSkillRef, cred githubfetch.Credential) string {
	effectiveRef := ghRef.Ref
	if effectiveRef == "" {
		effectiveRef = "HEAD"
	}
	return githubfetch.TreeCacheKey(apiHost, ghRef.Owner, ghRef.Repo, effectiveRef, ghRef.SkillPath, cred.EffectiveScope())
}

// resolutionCacheKey builds the canonical cache key for ghRef and token using
// the default GitHub API host.
func resolutionCacheKey(ghRef *GitHubSkillRef, token string) string {
	return resolutionCacheKeyForHost(githubfetch.DefaultEndpoint().APIHost(), ghRef, brokerCredential(token))
}

func (r *GitHubSkillResolver) cacheKey(ghRef *GitHubSkillRef, cred githubfetch.Credential) string {
	return resolutionCacheKeyForHost(r.endpoint().APIHost(), ghRef, cred)
}

func (r *GitHubSkillResolver) resolveOne(ctx context.Context, ghRef *GitHubSkillRef, ref api.SkillReference, projectID, userID string) (*ResolvedSkill, error) {
	// Resolve credential first — before cache check.
	// This ensures: (1) missing credentials fail immediately, (2) the credential
	// scope is available for the cache key, isolating cache entries per principal.
	cred, err := r.tokenForRef(ghRef)
	if err != nil {
		return nil, err
	}

	// Isolate broker-side cache entries by token fingerprint even when the
	// default token's cooldown scope is installation-wide ("app:<id>"): two
	// repository-scoped installation tokens for the same installation must not
	// share cached private-repo entries, while still sharing the installation's
	// rate-limit cooldown.
	cacheKey := r.cacheKey(ghRef, brokerCredential(cred.Token))
	cooldownScope := cred.EffectiveScope()

	fetch := func(fctx context.Context) (ResolvedSkill, error) {
		return r.fetchOne(fctx, ghRef, ref, cred)
	}
	// refreshAllowed gates the background refresh of a stale entry: while
	// this credential is in a rate-limit cooldown the stale value is served
	// without starting one.
	refreshAllowed := func() bool {
		_, active := r.cooldownTracker().Active(cooldownScope)
		return !active
	}

	var resolved ResolvedSkill
	if r.resolutionCache != nil {
		effectiveRef := ghRef.Ref
		if effectiveRef == "" {
			effectiveRef = "HEAD"
		}
		isBranchRef := !githubfetch.IsFullCommitSHA(effectiveRef)
		credID := r.flightIdentity(ghRef, projectID, userID, cred.Token)
		flightKey := fmt.Sprintf("gh://%s/%s/%s@%s|%s", ghRef.Owner, ghRef.Repo, ghRef.SkillPath, ghRef.Ref, credID)

		sourceKind := "default"
		if r.credentialSource(ghRef) != "" {
			sourceKind = "named"
		}
		logRef := LoggedSkillRef(ghRef.Raw).String() + " (" + sourceKind + ")"

		usable := func(ResolvedSkill) bool { return true }
		if cred.Token != "" && credentialLookupFromContext(ctx)(ghRef.Raw) != cred.Token {
			usable = hasAllFileContent
			flightKey += "|with-content"
		}
		accept := func(skill ResolvedSkill) bool {
			return usable(skill) && skillFilesHaveModes(skill.Files)
		}

		skill, err := r.resolutionCache.resolveWithFetchAccept(ctx, cacheKey, flightKey, credID, logRef, isBranchRef, refreshAllowed, accept, fetch)
		if err != nil {
			legacy, ok := r.resolutionCache.legacyModelessEntry(cacheKey, isBranchRef)
			if !ok || !usable(legacy) || ctx.Err() != nil {
				return nil, withCallerRef(err, ghRef.Raw)
			}
			fmt.Fprintf(os.Stderr, "github: WARNING: re-resolving %s failed (%s); serving a cached entry from before file modes were recorded, so its files may lack executable bits\n",
				logRef, ResolverReasonForLog(ghRef.Raw, err.Error()))
			skill = legacy
		}
		resolved = skill
	} else {
		skill, err := fetch(ctx)
		if err != nil {
			return nil, err
		}
		resolved = skill
	}

	// Always carry this call's per-ref fields over so a shared cache entry
	// never leaks another caller's URI spelling (e.g. skills/<name> vs <name>,
	// or a different ?token= param) into resolved-skills.json.
	resolved.URI = ghRef.Raw
	resolved.As = ref.As
	resolved.Scope = ref.Scope
	resolved.Optional = ref.Optional

	// A skill loaded from the on-disk cache has no file content, so install
	// downloads its files. Record this call's URI so install looks up the same
	// credential for those downloads (see gitHubDownloadToken).
	resolved.githubCredentialRef = ""
	if !hasAllFileContent(resolved) {
		resolved.githubCredentialRef = ghRef.Raw
	}
	return &resolved, nil
}

// refStageError is a fetchOne failure at one stage (resolving the ref or
// listing the skill directory) for one caller's spelling of a ref.
type refStageError struct {
	stage string
	ref   string
	err   error
}

func (e *refStageError) Error() string { return e.stage + " for " + e.ref + ": " + e.err.Error() }

func (e *refStageError) Unwrap() error { return e.err }

// withCallerRef returns a remembered failure (see rememberedFailure) with
// ref, this caller's own spelling of the ref, put back into the message.
func withCallerRef(err error, ref string) error {
	var rf *rememberedFailure
	if errors.As(err, &rf) && rf.stage != "" {
		return &refStageError{stage: rf.stage, ref: ref, err: rf.err}
	}
	return err
}

// fetchOne performs the actual GitHub API work for ghRef — resolving the
// commit SHA, listing the skill directory, and downloading each file with
// blob-SHA verification via githubfetch.Client.
func (r *GitHubSkillResolver) fetchOne(ctx context.Context, ghRef *GitHubSkillRef, ref api.SkillReference, cred githubfetch.Credential) (ResolvedSkill, error) {
	if cred.IsAnonymous() {
		fmt.Fprintf(os.Stderr, "github: WARNING: no GITHUB_TOKEN configured for %s; "+
			"making unauthenticated GitHub API call (limit: 60 req/hr per IP). "+
			"Set a GITHUB_TOKEN project secret or broker env var to increase the limit.\n", LoggedSkillRef(ghRef.Raw))
	}

	src := ghRef.Source()
	if src.Ref == "" {
		src.Ref = "HEAD"
	}

	metaClient := r.githubClient(durationOr(r.requestTimeout, githubRequestTimeout))
	ep := metaClient.Endpoint()

	resolvedRef, resolvedSrc, err := metaClient.ResolveRef(ctx, src, cred)
	if err != nil {
		return ResolvedSkill{}, &refStageError{
			stage: "failed to resolve ref",
			ref:   ghRef.Raw,
			err:   r.classifyGitHubFetchError(ctx, err, false),
		}
	}
	commitSHA := resolvedRef.CommitSHA

	tree, err := metaClient.ListTree(ctx, resolvedSrc, commitSHA, cred, githubfetch.SkillLimits())
	if err != nil {
		return ResolvedSkill{}, &refStageError{
			stage: "failed to list skill contents",
			ref:   ghRef.Raw,
			err:   r.classifyGitHubFetchError(ctx, err, false),
		}
	}

	if len(tree.Files) == 0 {
		return ResolvedSkill{}, fmt.Errorf("skill %q not found in repo %s/%s (empty directory at %s)",
			ghRef.SkillName, ghRef.Owner, ghRef.Repo, ghRef.SkillPath)
	}

	dlClient := r.githubClient(durationOr(r.downloadTimeout, githubDownloadRequestTimeout))
	resolvedFiles := make([]ResolvedFile, len(tree.Files))
	fileInfos := make([]transfer.FileInfo, len(tree.Files))

	workers := r.fileConcurrency()
	if workers > len(tree.Files) {
		workers = len(tree.Files)
	}
	fileSem := r.fileDownloadSem()

	fetchCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	jobs := make(chan int, len(tree.Files))
	for i := range tree.Files {
		jobs <- i
	}
	close(jobs)

	var (
		errMu    sync.Mutex
		firstErr error
	)
	recordErr := func(repoPath string, err error) {
		errMu.Lock()
		if firstErr == nil {
			// Classify the first error against the parent ctx before canceling
			// sibling workers on fetchCtx.
			firstErr = fmt.Errorf("failed to download %s for skill %s: %w",
				repoPath, ghRef.Raw, r.classifyGitHubFetchError(ctx, err, true))
		}
		errMu.Unlock()
		cancel()
	}

	downloadOne := func(idx int) bool {
		if fetchCtx.Err() != nil {
			return false
		}
		select {
		case fileSem <- struct{}{}:
		case <-fetchCtx.Done():
			return false
		}
		defer func() { <-fileSem }()

		f := tree.Files[idx]
		repoPath := resolvedSrc.Path + "/" + f.Path
		var buf bytes.Buffer
		if err := dlClient.FetchFile(fetchCtx, resolvedSrc, commitSHA, f, cred, &buf); err != nil {
			recordErr(repoPath, err)
			return false
		}

		content := buf.Bytes()
		hash := fmt.Sprintf("sha256:%x", sha256.Sum256(content))
		modeStr := fmt.Sprintf("%04o", f.Mode.Perm())

		resolvedFiles[idx] = ResolvedFile{
			Path:    f.Path,
			URL:     ep.RawURL(resolvedSrc, commitSHA, f.Path),
			Hash:    hash,
			Size:    int64(len(content)),
			Mode:    modeStr,
			Content: content, // Carry bytes so install phase skips unauthenticated re-download.
		}
		fileInfos[idx] = transfer.FileInfo{Path: f.Path, Hash: hash}
		return true
	}

	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			defer func() {
				if p := recover(); p != nil {
					slog.Error("github: panic during skill file download",
						"skill", LoggedSkillRef(ghRef.Raw), "panic_type", fmt.Sprintf("%T", p))
					recordErr("(file)", errors.New("internal error during file download"))
				}
			}()
			for idx := range jobs {
				if !downloadOne(idx) {
					return
				}
			}
		}()
	}
	wg.Wait()

	if firstErr != nil {
		return ResolvedSkill{}, firstErr
	}
	if err := ctx.Err(); err != nil {
		return ResolvedSkill{}, err
	}

	bundleHash := transfer.ComputeContentHashV1(fileInfos)

	return ResolvedSkill{
		Name:     ghRef.SkillName,
		URI:      ghRef.Raw,
		As:       ref.As,
		Version:  commitSHA[:12],
		Hash:     bundleHash,
		Scope:    ref.Scope,
		Files:    resolvedFiles,
		Optional: ref.Optional,
	}, nil
}

// classifyGitHubFetchError maps a *githubfetch.Error into a classified
// *githubResolveError (or *upstreamStatusError) for ResolveError reporting.
func (r *GitHubSkillResolver) classifyGitHubFetchError(ctx context.Context, err error, isFileDownload bool) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}
	var ghe *githubfetch.Error
	if !errors.As(err, &ghe) {
		return err
	}
	switch ghe.Kind {
	case githubfetch.KindNotFound:
		return &githubResolveError{
			code:                    SkillErrCodeNotFound,
			status:                  ghe.Status,
			msg:                     ghe.Error(),
			err:                     ghe,
			fileMissingAfterListing: isFileDownload,
		}
	case githubfetch.KindAuthRejected, githubfetch.KindForbidden:
		return &githubResolveError{
			code:   SkillErrCodeCredentialRejected,
			status: ghe.Status,
			msg:    ghe.Error(),
			err:    ghe,
		}
	case githubfetch.KindRateLimited:
		var retryAfter string
		if ghe.RetryAfter > 0 {
			secs := int64(math.Ceil(ghe.RetryAfter.Seconds()))
			if secs < 1 {
				secs = 1
			}
			retryAfter = strconv.FormatInt(secs, 10)
		}
		return &githubResolveError{
			code:       SkillErrCodeRateLimited,
			status:     ghe.Status,
			retryAfter: retryAfter,
			msg:        ghe.Error(),
			err:        ghe,
		}
	case githubfetch.KindUnsupportedContent, githubfetch.KindTooLarge:
		return &githubResolveError{
			code:   SkillErrCodeUnsupportedContent,
			status: ghe.Status,
			msg:    ghe.Error(),
			err:    ghe,
		}
	case githubfetch.KindTimeout:
		return &githubResolveError{
			code:   SkillErrCodeTimeout,
			status: ghe.Status,
			msg:    ghe.Error(),
			err:    ghe,
		}
	case githubfetch.KindUnreachable:
		return &githubResolveError{
			code:   SkillErrCodeUnreachable,
			status: ghe.Status,
			msg:    ghe.Error(),
			err:    ghe,
		}
	case githubfetch.KindUpstream:
		if ghe.Status >= http.StatusInternalServerError {
			return &githubResolveError{
				code:   SkillErrCodeUpstreamUnavailable,
				status: ghe.Status,
				msg:    ghe.Error(),
				err:    ghe,
			}
		}
		if ghe.Status > 0 {
			return &upstreamStatusError{
				status: ghe.Status,
				msg:    ghe.Error(),
			}
		}
		return ghe
	default:
		return ghe
	}
}

// credentialSource returns the named credential source that would supply
// ghRef's token, mirroring tokenForRef's precedence for its two named
// lookups (an explicit ?token= and the GH_* convention keys).
func (r *GitHubSkillResolver) credentialSource(ghRef *GitHubSkillRef) string {
	if ghRef.TokenSecretName != "" {
		return "token:" + ghRef.TokenSecretName
	}
	repoKey := ghauth.RepoKey(ghRef.Owner, ghRef.Repo)
	if val := r.provisionCredentials[repoKey]; val != "" {
		return "cred:" + repoKey
	}
	ownerKey := ghauth.OwnerKey(ghRef.Owner)
	if val := r.provisionCredentials[ownerKey]; val != "" {
		return "cred:" + ownerKey
	}
	return ""
}

// flightIdentity returns a stable label for the credential actually used to
// fetch ghRef with token. It keys single-flight coalescing and the
// per-credential in-flight cap (GitHubResolutionCache.ResolveWithFetch).
func (r *GitHubSkillResolver) flightIdentity(ghRef *GitHubSkillRef, projectID, userID, token string) string {
	if token == "" {
		return githubfetch.AnonScope
	}
	tokenScope := credentialFingerprint(token)

	if src := r.credentialSource(ghRef); src != "" {
		return scopeOrDefault(projectID, "no-project") + "|" + src + "|" + tokenScope
	}

	return scopeOrDefault(projectID, "no-project") + "|" + scopeOrDefault(userID, "no-user") + "|default|" + tokenScope
}

// scopeOrDefault returns scope, or fallback when scope is empty.
func scopeOrDefault(scope, fallback string) string {
	if scope == "" {
		return fallback
	}
	return scope
}

// credentialFingerprint returns the full hex-encoded SHA-256 digest of a
// credential value. Used by flightIdentity so two different credential values
// never share an in-flight request or per-credential cap slot.
func credentialFingerprint(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

// githubResolveError is a classified GitHub resolution failure, carrying a
// stable cause code (see the SkillErrCode* constants in skill_resolver.go) so
// Resolve can set ResolveError.Code — and provision.go's SkillResolutionError
// can in turn pick an HTTP status — without string-matching msg.
type githubResolveError struct {
	code       string
	msg        string
	retryAfter string
	err        error
	// fileMissingAfterListing marks a not_found for a file download that the
	// directory listing at the same commit named. cacheableFailure does not
	// remember these.
	fileMissingAfterListing bool
	// status is the HTTP status of the GitHub response that failed the
	// resolution, when one is known, else 0.
	status int
}

func (e *githubResolveError) Error() string { return e.msg }

func (e *githubResolveError) upstreamHTTPStatus() int { return e.status }

func (e *githubResolveError) Unwrap() error { return e.err }
