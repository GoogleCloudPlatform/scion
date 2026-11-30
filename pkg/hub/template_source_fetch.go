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
	"log/slog"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts/remotefetch"
	"github.com/GoogleCloudPlatform/scion/pkg/githubfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

var sourceCommitRe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// validateSourceCommit returns raw trimmed if it is a valid 40-character
// lowercase hex git commit SHA; otherwise it returns "" and logs at debug
// level when raw is non-empty.
func validateSourceCommit(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if !sourceCommitRe.MatchString(trimmed) {
		slog.Debug("ignoring invalid template source commit", "raw", trimmed)
		return ""
	}
	return trimmed
}

// errTemplateSourceUnsupported is returned for a source URL reimport does not
// support when scm.multi_provider is disabled. Its message is fixed text and
// never includes the URL.
var errTemplateSourceUnsupported = errors.New(
	"refreshing from source is only supported for templates imported from a GitHub folder URL (https://github.com/<owner>/<repo>/tree/<branch>/<path>)")

// errTemplateSourceUnsupportedMultiProvider is returned for an unsupported
// source URL when scm.multi_provider is enabled. Fixed text, never includes
// the URL.
var errTemplateSourceUnsupportedMultiProvider = errors.New(
	"refreshing from source is only supported for templates imported from a supported SCM folder URL (GitHub or GitLab)")

// reimportFetchError carries a classified scmfetch failure with a
// caller-safe fixed message and optional Retry-After duration for 429s.
type reimportFetchError struct {
	Kind       scmfetch.Kind
	Provider   scm.Provider
	RetryAfter time.Duration
	Message    string
}

func (e *reimportFetchError) Error() string { return e.Message }

// mapTemplateReimportError maps an scmfetch error into a caller-safe fixed
// message. Raw error details, tokens, and redirect URLs stay in server logs.
func mapTemplateReimportError(err error, defaultProvider scm.Provider) error {
	var scme *scmfetch.Error
	hasSCME := errors.As(err, &scme)
	provider := defaultProvider
	if hasSCME && scme.Provider.Valid() {
		provider = scme.Provider
	}
	name := provider.DisplayName()

	if !hasSCME {
		return &reimportFetchError{
			Kind:     scmfetch.KindUnreachable,
			Provider: provider,
			Message:  "could not download the template source",
		}
	}
	switch scme.Kind {
	case scmfetch.KindNotFound:
		msg := fmt.Sprintf("%s repository, ref, or folder was not found, or is private and no repository credential is configured", name)
		if scme.CredKind != scmfetch.CredAnonymous {
			msg = fmt.Sprintf("%s repository, ref, or folder was not found, or the template scope's repository credential cannot read it", name)
		}
		if scme.Hint != "" {
			msg += " (" + scme.Hint + ")"
		}
		return &reimportFetchError{Kind: scme.Kind, Provider: provider, Message: msg}
	case scmfetch.KindAuthRejected:
		msg := fmt.Sprintf("%s rejected the template scope's repository credential (it may be invalid or expired)", name)
		if scme.Hint != "" {
			msg += " (" + scme.Hint + ")"
		}
		return &reimportFetchError{Kind: scme.Kind, Provider: provider, Message: msg}
	case scmfetch.KindForbidden:
		msg := fmt.Sprintf("%s denied access to the template repository", name)
		if scme.Hint != "" {
			msg += " (" + scme.Hint + ")"
		}
		return &reimportFetchError{Kind: scme.Kind, Provider: provider, Message: msg}
	case scmfetch.KindRateLimited:
		return &reimportFetchError{
			Kind:       scme.Kind,
			Provider:   provider,
			RetryAfter: scme.RetryAfter,
			Message:    fmt.Sprintf("%s rate limit exceeded; retry later", name),
		}
	case scmfetch.KindTooLarge:
		return &reimportFetchError{
			Kind:     scme.Kind,
			Provider: provider,
			Message:  "template source exceeds the size or file count limit",
		}
	case scmfetch.KindTimeout:
		return &reimportFetchError{
			Kind:     scme.Kind,
			Provider: provider,
			Message:  "timed out downloading the template source",
		}
	case scmfetch.KindUnsupportedContent:
		return &reimportFetchError{
			Kind:     scme.Kind,
			Provider: provider,
			Message:  "template source contains unsupported content",
		}
	case scmfetch.KindUpstream:
		return &reimportFetchError{
			Kind:     scme.Kind,
			Provider: provider,
			Message:  fmt.Sprintf("%s returned an invalid or inconsistent response", name),
		}
	default:
		return &reimportFetchError{
			Kind:     scme.Kind,
			Provider: provider,
			Message:  "could not download the template source",
		}
	}
}

func (s *Server) templateReimportLimits() githubfetch.Limits {
	if s.workstation {
		return githubfetch.ImportLocalLimits()
	}
	return githubfetch.ImportHostedLimits()
}

func (s *Server) templateReimportNetworkMode() remotefetch.NetworkMode {
	if s.workstation {
		return remotefetch.NetworkSystem
	}
	return remotefetch.NetworkVetted
}

func (s *Server) getTemplateGitHubClient(lim githubfetch.Limits) *githubfetch.Client {
	if s.templateGitHubClient != nil {
		return s.templateGitHubClient
	}
	ep := githubfetch.DefaultEndpoint()
	doer := s.newTemplateGitHubDoer(ep, lim)
	return githubfetch.New(githubfetch.Options{
		Endpoint:   ep,
		Doer:       doer,
		Cooldown:   s.githubCooldown(),
		MaxRetries: 1,
	})
}

func (s *Server) newTemplateGitHubDoer(ep githubfetch.Endpoint, lim githubfetch.Limits) githubfetch.Doer {
	network := s.templateReimportNetworkMode()
	reqTimeout := lim.RequestTimeout
	if reqTimeout <= 0 {
		reqTimeout = lim.Timeout
	}
	return githubfetch.NewDoer(ep, network, lim.MaxDownload, reqTimeout, s.resourceLog)
}

// targetTemplatePersistence is the template persistence used by reimport. It
// always resolves the record to update by the target template's ID, never by
// the slug of the source folder name, it never creates a template, and it
// does not import bundled harness-configs: a refresh writes only into the
// template it was asked to refresh.
type targetTemplatePersistence struct {
	*templatePersistence
	id string
}

func (p *targetTemplatePersistence) GetBySlug(ctx context.Context, _, scope, scopeID string) (*ResourceRecord, error) {
	t, err := p.s.store.GetTemplate(ctx, p.id)
	if err != nil {
		return nil, fmt.Errorf("template to refresh could not be loaded: %w", err)
	}
	if t.Scope != scope || t.ScopeID != scopeID {
		return nil, errors.New("template scope changed during refresh")
	}
	p.model = t
	return templateToRecord(t), nil
}

func (p *targetTemplatePersistence) Create(context.Context, *ResourceRecord, *collectedDir) error {
	return errors.New("refreshing a template never creates a new template")
}

// PostFinalize does nothing: a refresh writes only the target template, so
// harness-configs bundled in the source (a harness-configs/ folder) are not
// created or updated.
func (p *targetTemplatePersistence) PostFinalize(context.Context, *ResourceRecord, *collectedDir) {}

// OnHashMatch does nothing for the same reason.
func (p *targetTemplatePersistence) OnHashMatch(context.Context, *ResourceRecord, *collectedDir) (bool, error) {
	return false, nil
}

// targetTemplateStore returns a ResourceStore that writes only into the
// template with the given ID.
func (s *Server) targetTemplateStore(id string) *ResourceStore {
	return &ResourceStore{
		srv:   s,
		pers:  &targetTemplatePersistence{templatePersistence: &templatePersistence{s: s}, id: id},
		hubID: s.HubID(),
	}
}

// selectTemplateSourceDir picks the one discovered folder that corresponds to
// tmpl: a folder named after the template's name or slug, or whose name
// slugifies to the template's slug. It fails when none or several match.
func selectTemplateSourceDir(dirs []resourceDir, tmpl *store.Template) (resourceDir, error) {
	var matches []resourceDir
	for _, d := range dirs {
		if d.name == tmpl.Name || d.name == tmpl.Slug || (tmpl.Slug != "" && api.Slugify(d.name) == tmpl.Slug) {
			matches = append(matches, d)
		}
	}
	switch len(matches) {
	case 0:
		return resourceDir{}, errors.New("the source does not contain this template")
	case 1:
		return matches[0], nil
	default:
		return resourceDir{}, errors.New("the source contains more than one folder matching this template")
	}
}

// reimportTemplateSourceWithLimits resolves src via fetcher, checks whether the
// upstream folder is unchanged (skipping download and storage write when the
// commit or tree SHA matches, or skipping storage write after fetch when the
// content hash matches for providers without TreeSHA), and otherwise refreshes
// tmpl. sourceURL preserves the original ref (branch, tag, SHA, or slashed
// branch); source_commit records the resolved 40-hex commit SHA.
// templateRefCacheKey returns the canonical github_resolution_cache key for a
// template ref lookup. Multi-segment /tree/<rest> RefAmbiguous URLs use an
// "ambig:<joined>" ref prefix (':' is forbidden in git ref names, so it never
// collides with unambiguous refs or skill ref rows, while still matching
// githubfetch.RepoCacheKeyPrefixes for repo+scope denial purges).
func templateRefCacheKey(apiHost string, src githubfetch.Source, scope string) string {
	refSpec := src.Ref
	if len(src.RefAmbiguous) > 0 {
		refSpec = "ambig:" + strings.Join(src.RefAmbiguous, "/")
	}
	return githubfetch.RefCacheKey(apiHost, src.Owner, src.Repo, refSpec, scope)
}

// disambiguatedSourceFromCache reconstructs a disambiguated githubfetch.Source
// from a cached RefAmbiguous row's BundleHash ("ref:<matchedRef>"). Returns
// (Source{}, false) if the stored ref is missing or is not a valid segment
// prefix of src.RefAmbiguous.
func disambiguatedSourceFromCache(src githubfetch.Source, bundleHash string) (githubfetch.Source, bool) {
	if !strings.HasPrefix(bundleHash, "ref:") {
		return githubfetch.Source{}, false
	}
	refName := strings.TrimPrefix(bundleHash, "ref:")
	if refName == "" {
		return githubfetch.Source{}, false
	}
	refSegs := strings.Split(refName, "/")
	if len(refSegs) > len(src.RefAmbiguous) {
		return githubfetch.Source{}, false
	}
	for i := range refSegs {
		if src.RefAmbiguous[i] != refSegs[i] {
			return githubfetch.Source{}, false
		}
	}
	resolved := src
	resolved.Ref = refName
	resolved.Path = strings.Join(src.RefAmbiguous[len(refSegs):], "/")
	resolved.RefAmbiguous = nil
	return resolved, true
}

// resolveTemplateGitHubRef resolves src using the short-TTL per-repo batch memo
// (singleflight + batch-sibling reuse across templates in the same repo/ref)
// backed by conditional If-None-Match validation against the shared
// github_resolution_cache table (when wired).
// On 304 Not Modified, it retains the cached commit SHA (and disambiguated
// ref/path for RefAmbiguous URLs) and extends the cache TTL without burning
// GitHub REST rate-limit quota. On stale/corrupted cache entries it falls back
// to an unconditional resolve. On authoritative denial (401/403/404) it purges
// cached entries for the principal scope (or only the single ref key on
// anonymous 404 or a synthesized missing-ref 404 where the repo itself was
// readable).
func (s *Server) resolveTemplateGitHubRef(
	ctx context.Context,
	client *githubfetch.Client,
	src githubfetch.Source,
	sourceURL string,
	cred githubfetch.Credential,
) (githubfetch.ResolvedRef, githubfetch.Source, error) {
	if len(src.RefAmbiguous) == 0 && githubfetch.IsFullCommitSHA(src.Ref) {
		return client.ResolveRef(ctx, src, cred)
	}

	ep := client.Endpoint()
	scope := cred.EffectiveScope()
	memoKey := newTemplateBatchRefKey(ep.APIHost(), src, scope)
	callerPath := templateBatchCallerPath(src)

	if entry, hit := s.templateBatch.lookupRefForBatch(memoKey, callerPath, s.ghClockNow()); hit {
		if resolved, resolvedSrc, ok := reconstructBatchRefHit(src, entry); ok {
			return resolved, resolvedSrc, nil
		}
	}

	isLeader := false
	ch := s.templateBatch.refFlight.DoChan(memoKey.flightKey(), func() (any, error) {
		isLeader = true
		flightCtx, cancel := detachedFlightContext(ctx, templateBatchFlightTimeout)
		defer cancel()

		resolved, resolvedSrc, err := s.resolveTemplateGitHubRefUncached(flightCtx, client, src, sourceURL, cred)
		if err != nil {
			return templateBatchRefFlightResult{originPath: callerPath}, err
		}
		if githubfetch.IsFullCommitSHA(resolved.CommitSHA) {
			refName := resolved.Ref
			if resolvedSrc.Ref != "" {
				refName = resolvedSrc.Ref
			}
			s.templateBatch.putRef(memoKey, templateBatchRefEntry{
				key:         memoKey,
				resolvedRef: refName,
				commitSHA:   resolved.CommitSHA,
				kind:        resolved.Kind,
				etag:        resolved.ETag,
			}, callerPath, s.ghClockNow())
		}
		return templateBatchRefFlightResult{
			resolved:    resolved,
			resolvedSrc: resolvedSrc,
			originPath:  callerPath,
		}, nil
	})

	r, waitErr := waitBatchFlight(ctx, ch)
	if waitErr != nil {
		return githubfetch.ResolvedRef{}, src, classifyBatchFlightCtxErr(waitErr, src.RepoSlug(), cred, s.ghClockNow())
	}
	res, _ := r.Val.(templateBatchRefFlightResult)
	if r.Err != nil {
		if !isLeader && ctx.Err() == nil {
			if isBatchFlightTimeoutOrCanceled(r.Err) {
				resolved, resolvedSrc, retryErr := s.resolveTemplateGitHubRefUncached(ctx, client, src, sourceURL, cred)
				if retryErr == nil && githubfetch.IsFullCommitSHA(resolved.CommitSHA) {
					refName := resolved.Ref
					if resolvedSrc.Ref != "" {
						refName = resolvedSrc.Ref
					}
					s.templateBatch.putRef(memoKey, templateBatchRefEntry{
						key:         memoKey,
						resolvedRef: refName,
						commitSHA:   resolved.CommitSHA,
						kind:        resolved.Kind,
						etag:        resolved.ETag,
					}, callerPath, s.ghClockNow())
				}
				return resolved, resolvedSrc, retryErr
			}
			var ghe *githubfetch.Error
			if len(src.RefAmbiguous) > 0 && callerPath != res.originPath &&
				errors.As(r.Err, &ghe) && ghe.Kind == githubfetch.KindNotFound && ghe.RepoAccessible {
				return s.resolveTemplateGitHubRefUncached(ctx, client, src, sourceURL, cred)
			}
		}
		return githubfetch.ResolvedRef{}, src, r.Err
	}
	if callerPath == res.originPath {
		return res.resolved, res.resolvedSrc, nil
	}
	refName := res.resolved.Ref
	if res.resolvedSrc.Ref != "" {
		refName = res.resolvedSrc.Ref
	}
	if resolved, resolvedSrc, ok := reconstructBatchRefHit(src, templateBatchRefEntry{
		resolvedRef: refName,
		commitSHA:   res.resolved.CommitSHA,
		kind:        res.resolved.Kind,
		etag:        res.resolved.ETag,
	}); ok {
		s.templateBatch.markRefSeenPath(memoKey, callerPath)
		return resolved, resolvedSrc, nil
	}
	// Coalesced onto a different slashed branch sharing firstSeg (e.g.
	// release/v1 vs release/v2): resolve this caller's exact ref directly.
	return s.resolveTemplateGitHubRefUncached(ctx, client, src, sourceURL, cred)
}

func reconstructBatchRefHit(src githubfetch.Source, entry templateBatchRefEntry) (githubfetch.ResolvedRef, githubfetch.Source, bool) {
	if !githubfetch.IsFullCommitSHA(entry.commitSHA) {
		return githubfetch.ResolvedRef{}, src, false
	}
	resolved := githubfetch.ResolvedRef{
		CommitSHA: entry.commitSHA,
		Ref:       entry.resolvedRef,
		Kind:      entry.kind,
		ETag:      entry.etag,
	}
	if len(src.RefAmbiguous) > 0 {
		// Reuse across different ambiguous callers only when the memoized entry
		// is a branch: git's D/F rule forbids branch "rel" alongside "rel/...",
		// whereas a shorter tag "rel" can coexist with a longer branch "rel/y"
		// that disambiguateRef (heads before tags) would pick.
		if entry.kind != githubfetch.RefBranch {
			return githubfetch.ResolvedRef{}, src, false
		}
		disambig, ok := disambiguatedSourceFromCache(src, "ref:"+entry.resolvedRef)
		if !ok {
			return githubfetch.ResolvedRef{}, src, false
		}
		resolved.Ref = disambig.Ref
		return resolved, disambig, true
	}
	outSrc := src
	if outSrc.Ref == "" && entry.resolvedRef != "" {
		outSrc.Ref = entry.resolvedRef
	}
	return resolved, outSrc, true
}

func (s *Server) resolveTemplateGitHubRefUncached(
	ctx context.Context,
	client *githubfetch.Client,
	src githubfetch.Source,
	sourceURL string,
	cred githubfetch.Credential,
) (githubfetch.ResolvedRef, githubfetch.Source, error) {
	ep := client.Endpoint()
	scope := cred.EffectiveScope()
	refKey := templateRefCacheKey(ep.APIHost(), src, scope)

	var (
		prevETag          string
		cachedSHA         string
		cachedDisambigSrc githubfetch.Source
		hasCachedDisambig bool
	)
	if s.ghResolutionStore != nil {
		if row, err := s.ghResolutionStore.load(ctx, refKey); err != nil {
			slog.WarnContext(ctx, "github_resolution_cache: failed to load template ref entry",
				"owner", src.Owner, "repo", src.Repo, "error", err)
		} else if row != nil {
			cachedSHA = validateSourceCommit(row.CommitSHA)
			if len(src.RefAmbiguous) > 0 {
				cachedDisambigSrc, hasCachedDisambig = disambiguatedSourceFromCache(src, row.BundleHash)
			}
			if cachedSHA != "" && row.ETag != "" && (len(src.RefAmbiguous) == 0 || hasCachedDisambig) {
				prevETag = row.ETag
			}
		}
	}

	resolved, resolvedSrc, notMod, err := client.ResolveRefConditional(ctx, src, cred, prevETag)
	if err != nil {
		if isGHAuthoritativeDenial(err) {
			var ghe *githubfetch.Error
			if errors.As(err, &ghe) && ghe.Kind == githubfetch.KindNotFound && (scope == githubfetch.AnonScope || ghe.RepoAccessible) {
				s.templateBatch.deleteRefIfMatches(newTemplateBatchRefKey(ep.APIHost(), src, scope), src)
				if s.ghResolutionStore != nil {
					if derr := s.ghResolutionStore.Delete(ctx, refKey); derr != nil {
						slog.WarnContext(ctx, "github_resolution_cache: failed to delete template ref entry on not_found",
							"owner", src.Owner, "repo", src.Repo, "error", derr)
					}
				}
			} else {
				s.deleteGHRepoScopeCache(ctx, ep, src.Owner, src.Repo, scope)
			}
		}
		return githubfetch.ResolvedRef{}, src, err
	}

	if notMod {
		if cachedSHA == "" || (len(src.RefAmbiguous) > 0 && !hasCachedDisambig) {
			resolved, resolvedSrc, err = client.ResolveRef(ctx, src, cred)
			if err != nil {
				return githubfetch.ResolvedRef{}, src, err
			}
		} else {
			resolved.CommitSHA = cachedSHA
			if len(src.RefAmbiguous) > 0 {
				resolvedSrc = cachedDisambigSrc
				resolved.Ref = cachedDisambigSrc.Ref
			} else if src.Ref != "" {
				resolvedSrc = src
				resolved.Ref = src.Ref
			}
		}
	}

	if s.ghResolutionStore != nil && githubfetch.IsFullCommitSHA(resolved.CommitSHA) {
		bundleHash := "ref:" + resolved.CommitSHA
		if len(src.RefAmbiguous) > 0 && resolvedSrc.Ref != "" {
			bundleHash = "ref:" + resolvedSrc.Ref
		}
		origURI := strings.TrimSpace(sourceURL)
		if origURI == "" {
			origURI = fmt.Sprintf("https://github.com/%s/%s", src.Owner, src.Repo)
		}
		entry := GitHubCacheEntry{
			CommitSHA:   resolved.CommitSHA,
			BundleHash:  bundleHash,
			TokenScope:  scope,
			ETag:        resolved.ETag,
			ExpiresAt:   s.ghClockNow().Add(agent.JitteredTTL(agent.DefaultResolutionCacheTTL, s.ghRand())),
			OriginalURI: origURI,
		}
		if err := s.ghResolutionStore.Put(ctx, refKey, entry); err != nil {
			slog.WarnContext(ctx, "github_resolution_cache: failed to store template ref entry",
				"owner", src.Owner, "repo", src.Repo, "error", err)
		}
	}

	return resolved, resolvedSrc, nil
}

func scmToGitHubSource(src scmfetch.Source) (githubfetch.Source, bool) {
	if len(src.Repo.Path) != 2 {
		return githubfetch.Source{}, false
	}
	return githubfetch.Source{
		Owner:        src.Repo.Path[0],
		Repo:         src.Repo.Path[1],
		Ref:          src.Ref,
		Path:         src.Path,
		RefAmbiguous: src.RefAmbiguous,
	}, true
}

func (s *Server) resolveTemplateSCMRef(ctx context.Context, fetcher scmfetch.Fetcher, src scmfetch.Source, sourceURL string, cred scmfetch.Credential) (scmfetch.ResolvedRef, scmfetch.Source, error) {
	if ghf, ok := fetcher.(*githubfetch.Fetcher); ok {
		if ghSrc, ok := scmToGitHubSource(src); ok {
			resolved, resolvedGH, err := s.resolveTemplateGitHubRef(ctx, ghf.Client, ghSrc, sourceURL, cred)
			if err != nil {
				return scmfetch.ResolvedRef{}, src, err
			}
			out := src
			out.Ref = resolvedGH.Ref
			out.Path = resolvedGH.Path
			out.RefAmbiguous = resolvedGH.RefAmbiguous
			return resolved, out, nil
		}
	}
	return fetcher.ResolveRef(ctx, src, cred)
}

func (s *Server) listTemplateSCMTree(ctx context.Context, fetcher scmfetch.Fetcher, src scmfetch.Source, commitSHA string, cred scmfetch.Credential, lim scmfetch.Limits) (scmfetch.Tree, error) {
	if ghf, ok := fetcher.(*githubfetch.Fetcher); ok {
		if ghSrc, ok := scmToGitHubSource(src); ok {
			return s.listTemplateGitHubTree(ctx, ghf.Client, ghSrc, commitSHA, cred, lim)
		}
	}
	return fetcher.ListTree(ctx, src, commitSHA, cred, lim)
}

func (s *Server) reimportTemplateSourceWithLimits(ctx context.Context, fetcher scmfetch.Fetcher, src scmfetch.Source, sourceURL string, tmpl *store.Template, progress importProgressFunc, lim scmfetch.Limits) ([]string, error) {
	kind := s.templateImportKind()
	if s.GetStorage() == nil {
		return nil, fmt.Errorf("%s storage is not configured", kind.noun)
	}

	// Bound the entire reimport (ref resolution, tree listing, and folder
	// download/extraction) by a single total deadline.
	if lim.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, lim.Timeout)
		defer cancel()
	}

	cred := s.scmCredential(ctx, scmCredRequest{
		Repo:    src.Repo,
		Scope:   tmpl.Scope,
		ScopeID: tmpl.ScopeID,
	})

	resolved, resolvedSrc, err := s.resolveTemplateSCMRef(ctx, fetcher, src, sourceURL, cred)
	if err != nil {
		s.resourceLog.Warn("template reimport: ref resolution failed",
			"provider", src.Repo.Provider, "repo", src.Repo.Canonical(), "error", err)
		return nil, mapTemplateReimportError(err, src.Repo.Provider)
	}

	// Skip tree listing, download, and storage write when the template already
	// has stored content for this exact sourceURL at the exact same commit SHA.
	prevCommit := validateSourceCommit(tmpl.SourceCommit)
	if prevCommit != "" && tmpl.SourceURL == sourceURL && tmpl.ContentHash != "" && resolved.CommitSHA == prevCommit {
		emit(progress, ResourceImportEvent{Type: ImportEventDiscovered, Total: 1, Names: []string{tmpl.Name}})
		emit(progress, ResourceImportEvent{Type: ImportEventStarted, Name: tmpl.Name})
		emit(progress, ResourceImportEvent{Type: ImportEventCompleted, Name: tmpl.Name, Completed: 1, Total: 1})
		emit(progress, ResourceImportEvent{Type: ImportEventDone, Imported: []string{tmpl.Name}})
		return []string{tmpl.Name}, nil
	}

	tree, err := s.listTemplateSCMTree(ctx, fetcher, resolvedSrc, resolved.CommitSHA, cred, lim)
	if err != nil {
		s.resourceLog.Warn("template reimport: tree listing failed",
			"provider", src.Repo.Provider, "repo", src.Repo.Canonical(), "commit", resolved.CommitSHA, "error", err)
		return nil, mapTemplateReimportError(err, src.Repo.Provider)
	}

	// Skip download and storage write when the template already has stored
	// content for this exact sourceURL and (where the provider populates
	// Tree.TreeSHA) a newer commit has an identical upstream folder tree SHA.
	if prevCommit != "" && tmpl.SourceURL == sourceURL && tmpl.ContentHash != "" && tree.TreeSHA != "" {
		if prevTree, prevErr := s.listTemplateSCMTree(ctx, fetcher, resolvedSrc, prevCommit, cred, lim); prevErr == nil && prevTree.TreeSHA != "" && prevTree.TreeSHA == tree.TreeSHA {
			precond := store.TemplateContentPrecondition{
				ContentHash: tmpl.ContentHash,
				Layout:      tmpl.Layout,
			}
			tmpl.SourceCommit = resolved.CommitSHA
			if err := s.store.UpdateTemplateContent(ctx, tmpl, precond); err != nil {
				return nil, err
			}
			emit(progress, ResourceImportEvent{Type: ImportEventDiscovered, Total: 1, Names: []string{tmpl.Name}})
			emit(progress, ResourceImportEvent{Type: ImportEventStarted, Name: tmpl.Name})
			emit(progress, ResourceImportEvent{Type: ImportEventCompleted, Name: tmpl.Name, Completed: 1, Total: 1})
			emit(progress, ResourceImportEvent{Type: ImportEventDone, Imported: []string{tmpl.Name}})
			return []string{tmpl.Name}, nil
		}
	}

	dir, err := os.MkdirTemp("", "scion-template-reimport-*")
	if err != nil {
		return nil, fmt.Errorf("failed to create working directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("failed to open working directory root: %w", err)
	}
	var (
		res      scmfetch.FolderResult
		fetchErr error
	)
	if ghf, ok := fetcher.(*githubfetch.Fetcher); ok && len(resolvedSrc.Repo.Path) == 2 {
		ghSrc := githubfetch.Source{
			Owner: resolvedSrc.Repo.Path[0],
			Repo:  resolvedSrc.Repo.Path[1],
			Ref:   resolvedSrc.Ref,
			Path:  resolvedSrc.Path,
		}
		res, fetchErr = ghf.Client.FetchFolderResolved(ctx, ghSrc, resolved.CommitSHA, &tree, cred, root, lim)
	} else {
		fetchSrc := resolvedSrc
		fetchSrc.Ref = resolved.CommitSHA
		fetchSrc.RefAmbiguous = nil
		res, fetchErr = fetcher.FetchFolder(ctx, fetchSrc, cred, root, lim)
	}
	_ = root.Close()
	if fetchErr != nil {
		s.resourceLog.Warn("template reimport: source download failed",
			"provider", src.Repo.Provider, "repo", src.Repo.Canonical(), "commit", resolved.CommitSHA, "error", fetchErr)
		return nil, mapTemplateReimportError(fetchErr, src.Repo.Provider)
	}

	dirs, _, err := discoverResourceDirs(dir, sourceURL, kind)
	if err != nil {
		return nil, err
	}
	if len(dirs) == 0 {
		return nil, fmt.Errorf("no scion %s found at the source", kind.noun)
	}
	selected, err := selectTemplateSourceDir(dirs, tmpl)
	if err != nil {
		return nil, err
	}

	// For providers without a populated Tree.TreeSHA (e.g. GitLab), compare
	// the collected content hash after fetch so unchanged folder content on a
	// newer commit skips storage writes and only advances SourceCommit.
	if tree.TreeSHA == "" && prevCommit != "" && tmpl.SourceURL == sourceURL && tmpl.ContentHash != "" {
		rs := s.targetTemplateStore(tmpl.ID)
		if cd, collectErr := rs.normalizeAndCollect(selected.path); collectErr == nil {
			newHash := s.computeContentHash(toResourceFiles(cd.files))
			_ = cd.root.Close()
			if newHash == tmpl.ContentHash {
				if res.CommitSHA != "" && res.CommitSHA != prevCommit {
					precond := store.TemplateContentPrecondition{
						ContentHash: tmpl.ContentHash,
						Layout:      tmpl.Layout,
					}
					tmpl.SourceCommit = res.CommitSHA
					if err := s.store.UpdateTemplateContent(ctx, tmpl, precond); err != nil {
						return nil, err
					}
				}
				emit(progress, ResourceImportEvent{Type: ImportEventDiscovered, Total: 1, Names: []string{tmpl.Name}})
				emit(progress, ResourceImportEvent{Type: ImportEventStarted, Name: tmpl.Name})
				emit(progress, ResourceImportEvent{Type: ImportEventCompleted, Name: tmpl.Name, Completed: 1, Total: 1})
				emit(progress, ResourceImportEvent{Type: ImportEventDone, Imported: []string{tmpl.Name}})
				return []string{tmpl.Name}, nil
			}
		}
	}

	// Report and write under the target's own name; the store resolves the
	// record by tmpl.ID regardless of the folder name.
	selected.name = tmpl.Name
	selected.sourceCommit = res.CommitSHA
	kind.newStore = func(string) (*ResourceStore, error) { return s.targetTemplateStore(tmpl.ID), nil }
	return s.importResourceDirs(ctx, []resourceDir{selected}, nil, tmpl.Scope, tmpl.ScopeID, kind, progress), nil
}
