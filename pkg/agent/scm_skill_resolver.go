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
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/adofetch"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts/remotefetch"
	"github.com/GoogleCloudPlatform/scion/pkg/bitbucketfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/gitlabfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmauth"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

const (
	scmResolveConcurrency   = 4
	scmFileFetchConcurrency = 8
	scmResolveBudget        = 20 * time.Second
)

// SCMSkillResolver resolves gl://, ado://, and bb:// skill URIs (and their
// full provider web URLs) directly on the broker using registered
// scmfetch.Fetcher implementations (ResolveRef + ListTree + FetchFile with
// scmfetch.SkillLimits()).
type SCMSkillResolver struct {
	registry             *scmfetch.Registry
	resolvedEnv          map[string]string
	provisionCredentials map[string]string
	envLookup            func(string) string
	resolutionCache      *GitHubResolutionCache

	resolveBudget     time.Duration
	maxConcurrent     int
	maxFileConcurrent int
	fileSem           chan struct{}
	fileSemOnce       sync.Once
}

// DefaultSCMSkillRegistry constructs an scmfetch.Registry populated with the
// default GitLab, Azure DevOps, and Bitbucket fetchers configured for skill
// resolution (scmfetch.SkillLimits(), remotefetch.NetworkSystem).
func DefaultSCMSkillRegistry() *scmfetch.Registry {
	lim := scmfetch.SkillLimits()
	reqTimeout := lim.RequestTimeout
	if reqTimeout <= 0 {
		reqTimeout = lim.Timeout
	}

	reg := scmfetch.NewRegistry(scm.DefaultHostTable())

	glEP := gitlabfetch.DefaultEndpoint()
	glDoer := scmfetch.NewDoer(glEP.AllowedHosts(), remotefetch.NetworkSystem, lim.MaxDownload, reqTimeout, slog.Default())
	reg.Register(gitlabfetch.NewFetcher(gitlabfetch.New(gitlabfetch.Options{
		Endpoint:   glEP,
		Doer:       glDoer,
		MaxRetries: 3,
	})))

	adoEP := adofetch.DefaultEndpoint()
	adoDoer := scmfetch.NewNoRedirectDoer(adoEP.AllowedHosts(), remotefetch.NetworkSystem, lim.MaxDownload, reqTimeout, slog.Default())
	reg.Register(adofetch.NewFetcher(adofetch.New(adofetch.Options{
		Endpoint:   adoEP,
		Doer:       adoDoer,
		MaxRetries: 3,
	})))

	bbEP := bitbucketfetch.DefaultEndpoint()
	bbDoer := scmfetch.NewDoer(bbEP.AllowedHosts(), remotefetch.NetworkSystem, lim.MaxDownload, reqTimeout, slog.Default())
	reg.Register(bitbucketfetch.NewFetcher(bitbucketfetch.New(bitbucketfetch.Options{
		Endpoint:   bbEP,
		Doer:       bbDoer,
		MaxRetries: 3,
	})))

	return reg
}

// NewSCMSkillResolver constructs an SCMSkillResolver for gl://, ado://, and
// bb:// skills. If registry is nil, DefaultSCMSkillRegistry() is used.
// resolvedEnv and provisionCredentials carry the credentials already delivered
// to the broker; either may be nil. cache is an optional resolution cache
// whose keys are isolated by provider, host, repo, ref, path, and credential
// scope.
func NewSCMSkillResolver(
	registry *scmfetch.Registry,
	resolvedEnv map[string]string,
	provisionCredentials map[string]string,
	cache *GitHubResolutionCache,
) *SCMSkillResolver {
	if registry == nil {
		registry = DefaultSCMSkillRegistry()
	}
	return &SCMSkillResolver{
		registry:             registry,
		resolvedEnv:          resolvedEnv,
		provisionCredentials: provisionCredentials,
		envLookup:            os.Getenv,
		resolutionCache:      cache,
	}
}

func (r *SCMSkillResolver) ResolverName() string { return "scm" }

func (r *SCMSkillResolver) lookupEnv(key string) string {
	if r.envLookup != nil {
		return r.envLookup(key)
	}
	return os.Getenv(key)
}

func (r *SCMSkillResolver) hostTable() *scm.HostTable {
	if r.registry != nil {
		return r.registry.HostTable()
	}
	return scm.DefaultHostTable()
}

func (r *SCMSkillResolver) concurrency() int {
	if r.maxConcurrent > 0 {
		return r.maxConcurrent
	}
	return scmResolveConcurrency
}

func (r *SCMSkillResolver) fileConcurrency() int {
	if r.maxFileConcurrent > 0 {
		return r.maxFileConcurrent
	}
	return scmFileFetchConcurrency
}

func (r *SCMSkillResolver) fileDownloadSem() chan struct{} {
	r.fileSemOnce.Do(func() {
		r.fileSem = make(chan struct{}, r.fileConcurrency())
	})
	return r.fileSem
}

type scmTokenSource int

const (
	scmTokenSourceNone scmTokenSource = iota
	scmTokenSourceSecretParam
	scmTokenSourceConvention
	scmTokenSourceDefault
)

func scmBrokerCredential(provider scm.Provider, token string) scmfetch.Credential {
	if token == "" {
		return scmfetch.Credential{
			Scope: scmfetch.AnonScope,
			Kind:  scmfetch.CredAnonymous,
		}
	}
	return scmfetch.Credential{
		Token: token,
		Scope: string(provider) + ":env:" + scmfetch.TokenFingerprint(token)[:32],
		Kind:  scmfetch.CredEnv,
	}
}

var allSCMProviders = []scm.Provider{
	scm.GitHub,
	scm.GitLab,
	scm.AzureDevOps,
	scm.Bitbucket,
}

// foreignProviderForSecretName reports whether secretName carries another SCM
// provider's convention prefix (GH_, GL_, ADO_, BB_) or default key
// (GITHUB_TOKEN, GITLAB_TOKEN, AZURE_DEVOPS_EXT_PAT, BITBUCKET_TOKEN).
func foreignProviderForSecretName(target scm.Provider, secretName string) (scm.Provider, bool) {
	for _, p := range allSCMProviders {
		if p == target {
			continue
		}
		if def := scmauth.DefaultKey(p); def != "" && secretName == def {
			return p, true
		}
		if prefix := scmauth.Prefix(p); prefix != "" && strings.HasPrefix(secretName, prefix) {
			return p, true
		}
	}
	return "", false
}

// lookupToken resolves the credential for ref using the precedence:
//  1. Explicit ?token=NAME from provisionCredentials (error if missing or
//     carrying another provider's convention prefix or default key).
//  2. Deepest-first scmauth.Keys(ref.Repo) from provisionCredentials (own provider only).
//  3. Provider default key scmauth.DefaultKey(ref.Provider) from resolvedEnv,
//     broker process env, or provisionCredentials (own provider only).
//  4. Anonymous.
func (r *SCMSkillResolver) lookupToken(ref *SCMSkillRef) (scmfetch.Credential, scmTokenSource, string, error) {
	// Priority 1: Explicit ?token= override.
	if ref.TokenSecretName != "" {
		if foreign, ok := foreignProviderForSecretName(ref.Provider, ref.TokenSecretName); ok {
			return scmfetch.Credential{}, scmTokenSourceNone, "", fmt.Errorf("secret %q belongs to provider %s and cannot be used with %s skill refs", ref.TokenSecretName, foreign, ref.Provider)
		}
		if val := r.provisionCredentials[ref.TokenSecretName]; val != "" {
			return scmBrokerCredential(ref.Provider, val), scmTokenSourceSecretParam, ref.TokenSecretName, nil
		}
		return scmfetch.Credential{}, scmTokenSourceNone, "", fmt.Errorf("secret %q not found in ProvisionCredentials; ensure it is set at project scope", ref.TokenSecretName)
	}

	// Priority 2: Provider convention keys (deepest-first, own provider only).
	for _, key := range scmauth.Keys(ref.Repo) {
		if val := r.provisionCredentials[key]; val != "" {
			return scmBrokerCredential(ref.Provider, val), scmTokenSourceConvention, key, nil
		}
	}

	// Priority 3: Provider default key cascade (resolvedEnv -> process env -> provisionCredentials).
	if defKey := scmauth.DefaultKey(ref.Provider); defKey != "" {
		if val := r.resolvedEnv[defKey]; val != "" {
			return scmBrokerCredential(ref.Provider, val), scmTokenSourceDefault, defKey, nil
		}
		if val := r.lookupEnv(defKey); val != "" {
			return scmBrokerCredential(ref.Provider, val), scmTokenSourceDefault, defKey, nil
		}
		if val := r.provisionCredentials[defKey]; val != "" {
			return scmBrokerCredential(ref.Provider, val), scmTokenSourceDefault, defKey, nil
		}
	}

	// Priority 4: Anonymous.
	return scmBrokerCredential(ref.Provider, ""), scmTokenSourceNone, "", nil
}

// CacheKey returns the canonical cache key for ref and cred, including
// provider, canonical host and repo path, ref, skill path, and credential scope.
func (r *SCMSkillResolver) CacheKey(ref *SCMSkillRef, cred scmfetch.Credential) string {
	effectiveRef := ref.Ref
	if effectiveRef == "" {
		effectiveRef = "HEAD"
	}
	return scmfetch.TreeCacheKey(ref.Repo, effectiveRef, ref.SkillPath, cred.EffectiveScope())
}

func (r *SCMSkillResolver) Resolve(ctx context.Context, refs []api.SkillReference, opts ResolveOpts) (*ResolveResult, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, durationOr(r.resolveBudget, scmResolveBudget))
		defer cancel()
	}

	outcomes := make([]refOutcome, len(refs))
	sem := make(chan struct{}, r.concurrency())
	var wg sync.WaitGroup

	for i, ref := range refs {
		scmRef, err := parseSCMSkillURIWithTable(ref.URI, r.hostTable())
		if err != nil {
			outcomes[i].rerr = &ResolveError{
				URI:     ref.URI,
				Code:    SkillErrCodeInvalidURI,
				Message: err.Error(),
			}
			continue
		}

		sem <- struct{}{}
		wg.Add(1)
		go func(i int, ref api.SkillReference, scmRef *SCMSkillRef) {
			defer wg.Done()
			defer func() { <-sem }()
			defer func() {
				if p := recover(); p != nil {
					slog.Error("scm: panic during skill resolution",
						"uri", LoggedSkillRef(ref.URI), "panic_type", fmt.Sprintf("%T", p))
					outcomes[i] = refOutcome{rerr: &ResolveError{
						URI:     ref.URI,
						Code:    SkillErrCodeResolveFailed,
						Message: "internal error during SCM skill resolution",
					}}
				}
			}()
			outcomes[i] = r.resolveRef(ctx, scmRef, ref, opts)
		}(i, ref, scmRef)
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
	return result, nil
}

func (r *SCMSkillResolver) resolveRef(ctx context.Context, scmRef *SCMSkillRef, ref api.SkillReference, opts ResolveOpts) refOutcome {
	resolved, err := r.resolveOne(ctx, scmRef, ref, opts.ProjectID, opts.UserID)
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
		URI:        ref.URI,
		Code:       code,
		Message:    err.Error(),
		RetryAfter: retryAfter,
		Status:     upstreamStatus(err),
	}}
}

func (r *SCMSkillResolver) resolveOne(ctx context.Context, scmRef *SCMSkillRef, ref api.SkillReference, projectID, userID string) (*ResolvedSkill, error) {
	fetcher, ok := r.registry.Fetcher(scmRef.Provider)
	if !ok {
		return nil, &githubResolveError{
			code: SkillErrCodeResolveFailed,
			msg:  fmt.Sprintf("no fetcher registered for SCM provider %q", scmRef.Provider),
		}
	}

	cred, source, keyName, err := r.lookupToken(scmRef)
	if err != nil {
		return nil, err
	}
	switch source {
	case scmTokenSourceConvention:
		util.Debugf("scm(%s): using credential %s for %s", scmRef.Provider, keyName, scmRef.Repo.Canonical())
	case scmTokenSourceDefault:
		util.Debugf("scm(%s): no convention credential for %s, using %s", scmRef.Provider, scmRef.Repo.Canonical(), keyName)
	case scmTokenSourceNone:
		util.Debugf("scm(%s): no credential available for %s, attempting unauthenticated", scmRef.Provider, scmRef.Repo.Canonical())
	}

	fetch := func(fctx context.Context) (ResolvedSkill, error) {
		return r.fetchOne(fctx, fetcher, scmRef, ref, cred)
	}

	var resolved ResolvedSkill
	if r.resolutionCache != nil {
		cacheKey := r.CacheKey(scmRef, cred)
		effectiveRef := scmRef.Ref
		if effectiveRef == "" {
			effectiveRef = "HEAD"
		}
		isBranchRef := !scmfetch.IsFullCommitSHA(effectiveRef)
		credID := r.flightIdentity(scmRef, source, keyName, projectID, userID, cred.Token)
		flightKey := fmt.Sprintf("%s://%s/%s@%s|%s|with-content",
			scmRef.Provider.SkillScheme(), scmRef.Repo.Canonical(), scmRef.SkillPath, scmRef.Ref, credID)
		logRef := LoggedSkillRef(scmRef.Raw).String()

		// SCM skills always carry file content bytes so installOneSkill writes
		// them directly without a provider-specific install-phase HTTP download.
		accept := func(skill ResolvedSkill) bool {
			return hasAllFileContent(skill) && skillFilesHaveModes(skill.Files)
		}
		refreshAllowed := func() bool { return true }

		skill, err := r.resolutionCache.resolveWithFetchAccept(ctx, cacheKey, flightKey, credID, logRef, isBranchRef, refreshAllowed, accept, fetch)
		if err != nil {
			return nil, withCallerRef(err, scmRef.Raw)
		}
		resolved = skill
	} else {
		skill, err := fetch(ctx)
		if err != nil {
			return nil, err
		}
		resolved = skill
	}

	resolved.As = ref.As
	resolved.Scope = ref.Scope
	resolved.Optional = ref.Optional
	return &resolved, nil
}

func (r *SCMSkillResolver) flightIdentity(scmRef *SCMSkillRef, source scmTokenSource, keyName, projectID, userID, token string) string {
	if token == "" {
		return string(scmRef.Provider) + ":" + scmfetch.AnonScope
	}
	tokenScope := credentialFingerprint(token)
	switch source {
	case scmTokenSourceSecretParam:
		return string(scmRef.Provider) + "|" + scopeOrDefault(projectID, "no-project") + "|token:" + keyName + "|" + tokenScope
	case scmTokenSourceConvention:
		return string(scmRef.Provider) + "|" + scopeOrDefault(projectID, "no-project") + "|cred:" + keyName + "|" + tokenScope
	default:
		return string(scmRef.Provider) + "|" + scopeOrDefault(projectID, "no-project") + "|" + scopeOrDefault(userID, "no-user") + "|default|" + tokenScope
	}
}

func (r *SCMSkillResolver) fetchOne(ctx context.Context, fetcher scmfetch.Fetcher, scmRef *SCMSkillRef, ref api.SkillReference, cred scmfetch.Credential) (ResolvedSkill, error) {
	src := scmRef.Source()

	resolvedRef, resolvedSrc, err := fetcher.ResolveRef(ctx, src, cred)
	if err != nil {
		return ResolvedSkill{}, &refStageError{
			stage: "failed to resolve ref",
			ref:   scmRef.Raw,
			err:   classifySCMFetchError(ctx, err, false),
		}
	}
	commitSHA := resolvedRef.CommitSHA

	tree, err := fetcher.ListTree(ctx, resolvedSrc, commitSHA, cred, scmfetch.SkillLimits())
	if err != nil {
		return ResolvedSkill{}, &refStageError{
			stage: "failed to list skill contents",
			ref:   scmRef.Raw,
			err:   classifySCMFetchError(ctx, err, false),
		}
	}

	if len(tree.Files) == 0 {
		return ResolvedSkill{}, &githubResolveError{
			code: SkillErrCodeNotFound,
			msg: fmt.Sprintf("skill %q not found in repo %s (empty directory at %s)",
				scmRef.SkillName, scmRef.Repo.Canonical(), resolvedSrc.Path),
		}
	}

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
			firstErr = fmt.Errorf("failed to download %s for skill %s: %w",
				repoPath, scmRef.Raw, classifySCMFetchError(ctx, err, true))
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
		if err := fetcher.FetchFile(fetchCtx, resolvedSrc, commitSHA, f, cred, &buf); err != nil {
			recordErr(repoPath, err)
			return false
		}

		content := buf.Bytes()
		hash := fmt.Sprintf("sha256:%x", sha256.Sum256(content))
		modeStr := fmt.Sprintf("%04o", f.Mode.Perm())

		resolvedFiles[idx] = ResolvedFile{
			Path:    f.Path,
			Hash:    hash,
			Size:    int64(len(content)),
			Mode:    modeStr,
			Content: content,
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
					slog.Error("scm: panic during skill file download",
						"skill", LoggedSkillRef(scmRef.Raw), "panic_type", fmt.Sprintf("%T", p))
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
	version := commitSHA
	if len(version) > 12 {
		version = version[:12]
	}

	return ResolvedSkill{
		Name:     scmRef.SkillName,
		URI:      scmRef.Raw,
		As:       ref.As,
		Version:  version,
		Hash:     bundleHash,
		Scope:    ref.Scope,
		Files:    resolvedFiles,
		Optional: ref.Optional,
	}, nil
}

func classifySCMFetchError(ctx context.Context, err error, isFileDownload bool) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}
	var se *scmfetch.Error
	if !errors.As(err, &se) {
		return err
	}
	switch se.Kind {
	case scmfetch.KindNotFound:
		return &githubResolveError{
			code:                    SkillErrCodeNotFound,
			status:                  se.Status,
			msg:                     se.Error(),
			err:                     se,
			fileMissingAfterListing: isFileDownload,
		}
	case scmfetch.KindAuthRejected, scmfetch.KindForbidden:
		return &githubResolveError{
			code:   SkillErrCodeCredentialRejected,
			status: se.Status,
			msg:    se.Error(),
			err:    se,
		}
	case scmfetch.KindRateLimited:
		var retryAfter string
		if se.RetryAfter > 0 {
			secs := int64(math.Ceil(se.RetryAfter.Seconds()))
			if secs < 1 {
				secs = 1
			}
			retryAfter = strconv.FormatInt(secs, 10)
		}
		return &githubResolveError{
			code:       SkillErrCodeRateLimited,
			status:     se.Status,
			retryAfter: retryAfter,
			msg:        se.Error(),
			err:        se,
		}
	case scmfetch.KindUnsupportedContent, scmfetch.KindTooLarge:
		return &githubResolveError{
			code:   SkillErrCodeUnsupportedContent,
			status: se.Status,
			msg:    se.Error(),
			err:    se,
		}
	case scmfetch.KindTimeout:
		return &githubResolveError{
			code:   SkillErrCodeTimeout,
			status: se.Status,
			msg:    se.Error(),
			err:    se,
		}
	case scmfetch.KindUnreachable:
		return &githubResolveError{
			code:   SkillErrCodeUnreachable,
			status: se.Status,
			msg:    se.Error(),
			err:    se,
		}
	case scmfetch.KindInvalidSource:
		return &githubResolveError{
			code:   SkillErrCodeInvalidURI,
			status: se.Status,
			msg:    se.Error(),
			err:    se,
		}
	case scmfetch.KindUpstream:
		if se.Status >= http.StatusInternalServerError {
			return &githubResolveError{
				code:   SkillErrCodeUpstreamUnavailable,
				status: se.Status,
				msg:    se.Error(),
				err:    se,
			}
		}
		if se.Status > 0 {
			return &upstreamStatusError{
				status: se.Status,
				msg:    se.Error(),
			}
		}
		return se
	default:
		return se
	}
}
