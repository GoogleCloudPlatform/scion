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

package artifacts

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/google/uuid"
)

// Route patterns the service serves, in net/http ServeMux syntax.
const (
	// RouteCollection serves the artifact collection.
	RouteCollection = "/api/v1/artifacts"
	// RouteByID serves everything under an artifact.
	RouteByID = "/api/v1/artifacts/"
	// RouteShared serves share links. Its requests authenticate by link
	// token only, so the host must mount it without requiring a session.
	RouteShared = "/api/v1/artifacts/shared/"
	// RouteView serves the files of one version to a sandboxed frame,
	// authenticated by a view capability in the path only, so the host
	// must mount it without requiring a session.
	RouteView = "/api/v1/artifacts/view/"
)

// RoutePatterns returns every pattern RegisterRoutes mounts.
func RoutePatterns() []string {
	return []string{RouteCollection, RouteByID, RouteShared, RouteView}
}

// Mux is the subset of *http.ServeMux that RegisterRoutes needs.
type Mux interface {
	Handle(pattern string, handler http.Handler)
}

// Guard wraps the handler for pattern with the host's authentication and
// feature gating before it is mounted. The host decides what the guard does
// for each pattern; RouteShared must not require a session.
type Guard func(pattern string, handler http.Handler) http.Handler

// Service is the artifact service.
//
// A Service is built with NewService and configured either with a backend
// provider (SetBackendProvider), which it asks on each request, or with
// SetStore and SetBlobStorage; limits come from SetLimits. Either may run
// after the routes are mounted (the hub opens its database after it builds
// its router). Until a store and blob storage are available, data routes
// answer 503.
type Service struct {
	host Host

	mu              sync.RWMutex
	store           Store
	blobs           storage.Storage
	hubID           string
	viewKeys        ViewKeys
	linkTokenCipher LinkTokenCipher
	limits          func(context.Context) Limits
	provider        func() Backend
	// reviewNotifier is told about each finalized review version.
	reviewNotifier func(context.Context, ReviewNotice)
	// reviewDeliveryNotifier, when set, replaces reviewNotifier and returns
	// optional delivery/wake metadata for the finalize response.
	reviewDeliveryNotifier func(context.Context, http.ResponseWriter, ReviewNotice) *ReviewDeliveryInfo
	// reviewWakeOfferer, when set, checks before finalizing a review whether
	// a user-suspended owning agent should trigger a wake-confirm offer.
	reviewWakeOfferer func(context.Context, *Artifact) *ReviewWakeOffer
	// transferNotifier, when set, sends best-effort system messages to the
	// new owner (and a live former owner) after an ownership transfer.
	transferNotifier func(context.Context, TransferNotice) TransferNoticeResult
	// mentionsChecker, when set, serves POST /api/v1/artifacts/{id}/mentions/check.
	mentionsChecker func(context.Context, MentionsCheckInput) MentionsCheckResponse
	// sameProjectTargetChecker, when set, verifies whether a grant-at-submit
	// target is caller-readable, active/non-deleted, and belongs to projectID.
	sameProjectTargetChecker func(ctx context.Context, projectID, kind, ref string) (bool, error)
	// htmlDiscussionCommitHook, when set, is notified after a non-replayed
	// HTML discussion submit commits.
	htmlDiscussionCommitHook func(context.Context, HTMLDiscussionCommitEvent)
	// htmlChangesHandler, when set, serves GET /api/v1/artifacts/{id}/html-discussion/changes.
	htmlChangesHandler func(http.ResponseWriter, *http.Request, HTMLChangesStreamRequest)
	// versionFinalizedHook, when set, is notified after a version commit
	// advances artifact.current_seq on an existing artifact.
	versionFinalizedHook func(context.Context, VersionFinalizedEvent)
	// artifactChangesHandler, when set, serves GET /api/v1/artifacts/{id}/changes.
	artifactChangesHandler func(http.ResponseWriter, *http.Request, ArtifactChangesStreamRequest)
	// htmlIndexCache caches validated scion-review.json indices by immutable version ID.
	htmlIndexCache *htmlIndexCache

	// htmlNotice remembers, by entry digest, whether an HTML entry
	// references remote images (see entryHasRemoteImages).
	noticeMu   sync.Mutex
	htmlNotice map[string]bool

	// limiter rate-limits the share-link route; clientKeyFn names the
	// client a shared read is charged to (remoteHost when nil).
	limiterOnce sync.Once
	limiter     *rateLimiter
	clientKeyFn func(*http.Request) string

	// notifyLimiter rate-limits the notifications of grants with notify
	// (Ask for review), per requester and in all (notifyLimiterFor).
	notifyLimiterOnce sync.Once
	notifyLimiter     *rateLimiter

	// principalLimiter rate-limits authenticated routes per principal and
	// route family (principal_limiter.go).
	principalLimOnce sync.Once
	principalLimiter *principalLimiter

	fetcherFactory func(RemoteImageLimits) ImageFetcher
	// fetchFloor overrides the fetch floor in tests; zero means the
	// fetcher's connect timeout.
	fetchFloor time.Duration

	// logFn yields the decision logger (SetLogger; auditlog.go).
	logFn func() *slog.Logger

	// archiveSlots caps concurrent archives, and archiveNow overrides the
	// archive clock in tests (archive.go).
	archiveOnce  sync.Once
	archiveSlots *archiveSlots
	archiveNow   func() time.Time

	// mdRenderOnce lazily initializes mdRenderSem, which bounds concurrent
	// server-side Markdown renders on RouteView (markdown_view.go).
	mdRenderOnce sync.Once
	mdRenderSem  chan struct{}

	// nowFn overrides time.Now in tests; nil means time.Now.
	nowFn func() time.Time

	// viewIssuanceClosedWarned makes the view issuance-closed warning
	// appear once (warnViewIssuanceClosed).
	viewIssuanceClosedWarned atomic.Bool

	// sponsorReviewSkips counts automatic review grants the policy refused
	// or could not decide (SponsorReviewSkips; sponsor_review.go).
	sponsorReviewSkips atomic.Int64

	// appHost provides Hub-owned interactive artifact app hooks (apps.go).
	appHost  AppHost
	appWaits *appWaitTracker

	// appSelfTestMu guards appSelfTestErrors, an ephemeral map recording
	// response schema-validation errors for in-flight owner self-test
	// requests (apps_handlers.go).
	appSelfTestMu     sync.Mutex
	appSelfTestErrors map[string]appSelfTestError
}

// SetAppHost wires the Hub-owned interactive artifact app host hooks.
func (s *Service) SetAppHost(h AppHost) {
	s.appHost = h
	if s.appWaits == nil {
		s.appWaits = newAppWaitTracker()
	}
}

// Backend is what a request needs from the service's environment: the
// metadata store, the blob storage, the hub id that namespaces blobs and
// the key that signs view capabilities.
type Backend struct {
	Store Store
	Blobs storage.Storage
	HubID string
	// ViewKeys sign and check view capabilities (see RouteView). Without
	// them (the zero ViewKeys), HTML entries cannot be viewed.
	ViewKeys ViewKeys
	// LinkTokenCipher seals and opens share-link tokens for re-copy. When nil,
	// newly created links are hash-only and reveal returns 409.
	LinkTokenCipher LinkTokenCipher
	// Initializing is true while the host is still initializing the artifact
	// store at startup. When Store is nil and Initializing is true, HTTP
	// routes answer 503 with a starting-up message and a Retry-After header
	// instead of reporting that storage is not configured.
	Initializing bool
}

// Limits are the size limits the service enforces.
type Limits struct {
	// MaxFileBytes caps the size of one file.
	MaxFileBytes int64
	// MaxBundleBytes caps the total size of the files of one version.
	MaxBundleBytes int64
	// MaxFiles caps the number of files of one version.
	MaxFiles int
	// LinkDefaultTTL is the lifetime of a share link created without one,
	// and LinkMaxTTL the longest one may be given (design D19). Zero or
	// negative values take DefaultLinkTTL and DefaultLinkMaxTTL; a default
	// above the maximum is lowered to it.
	LinkDefaultTTL time.Duration
	LinkMaxTTL     time.Duration
	// DefaultRetention is how long a new artifact is kept: a positive
	// value sets its expiry at creation; zero or negative keeps it until
	// it is deleted (design D12).
	DefaultRetention time.Duration
	// RemoteImages bound the remote images fetched at publish time. A host
	// that sets a limits getter must fill them in: incomplete or invalid
	// values turn remote images off.
	RemoteImages RemoteImageLimits
	// ContentURL is the hub's content host for share links
	// (server.hub.content_url, normalized scheme://host[:port]), or "" for
	// none. When set, a created link also carries ShareURL on it.
	ContentURL string
	// PublicOrigin is the hub's configured public URL. The view CSP names
	// its host on every request that is not on ContentURL; the request's
	// own Host is never used.
	PublicOrigin string
}

// Default limits, used when no limits getter is set or it yields a
// non-positive value (design D19).
const (
	DefaultMaxFileBytes   int64 = 32 << 20
	DefaultMaxBundleBytes int64 = 256 << 20
	DefaultMaxFiles             = 200
)

// NewService returns a service that identifies and authorizes callers
// through host.
func NewService(host Host) *Service {
	return &Service{
		host:           host,
		htmlIndexCache: newHTMLIndexCache(),
	}
}

// ReviewNotice describes a review version that was just finalized, for the
// host to tell the artifact's owner (design §8.2). It carries ids and the
// review's summary note; the host addresses the owner as itself, never as
// the reviewer.
type ReviewNotice struct {
	ArtifactID string
	Seq        int
	// BaseSeq is the version sequence this review was checked against (0 when
	// unknown). Used by the host to diff new/changed CriticMarkup comments.
	BaseSeq   int
	ScopeKind string
	ScopeRef  string
	OwnerKind string
	OwnerRef  string
	// SponsorRef is the artifact's recorded delegating user (Artifact.SponsorRef,
	// ptone/scion#6028), passed so the hub can route review notices to the
	// steward when an owning agent has been deleted (ptone/scion#7135).
	SponsorRef   string
	ReviewerKind string
	ReviewerRef  string
	// Note is the review version's summary note as the reviewer wrote it
	// (at most maxNoteRunes runes). It is the reviewer's text: the host
	// must clean it before showing it anywhere.
	Note string
	// SubmitAuthorized is true when the finalize request that made the
	// review current admitted the reviewer to append a review version
	// (writeAccess.allowsKind: a review, write or admin grant), decided by
	// that request itself, and the reviewer is not the owner
	// (ptone/scion#6853).
	SubmitAuthorized bool
	// Wake is true when the caller explicitly requested waking a suspended
	// owning agent (after confirming a wake offer) on review finalize.
	Wake bool
	// SuppressMentionNotifications is true when the reviewer chose "Send
	// without notifying" on review finalize. Mention notifications are
	// suppressed while the artifact owner still receives the normal review
	// summary/notice.
	SuppressMentionNotifications bool
}

// ReviewWakeOffer describes a user-suspended owning agent that the caller is
// authorized to wake, returned before finalizing a review when OfferWake is set.
type ReviewWakeOffer struct {
	AgentID   string
	AgentSlug string
	Phase     string
}

// Ref is the notice's versioned reference.
func (n ReviewNotice) Ref() string { return FormatRef(n.ArtifactID, n.Seq) }

// SetReviewNotifier sets the function told about each finalized review. It
// runs after the review is recorded, on a context detached from the request
// (it must not block the response for long; the hub dispatches in the
// background). A review the owner wrote itself is not announced.
func (s *Service) SetReviewNotifier(fn func(context.Context, ReviewNotice)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reviewNotifier = fn
}

// SetReviewDeliveryNotifier sets a review notifier that also returns optional
// delivery/wake metadata for ArtifactResponse.ReviewDelivery. When set, it
// takes precedence over SetReviewNotifier.
func (s *Service) SetReviewDeliveryNotifier(fn func(context.Context, http.ResponseWriter, ReviewNotice) *ReviewDeliveryInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reviewDeliveryNotifier = fn
}

// SetReviewWakeOfferer sets the pre-finalize check that determines whether a
// review of a user-suspended agent should return a 409 wake offer.
func (s *Service) SetReviewWakeOfferer(fn func(context.Context, *Artifact) *ReviewWakeOffer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reviewWakeOfferer = fn
}

// offerReviewWake asks the host whether finalizing a review of a should prompt
// the caller to confirm waking a user-suspended owning agent.
func (s *Service) offerReviewWake(ctx context.Context, a *Artifact, v *Version) *ReviewWakeOffer {
	s.mu.RLock()
	fn := s.reviewWakeOfferer
	s.mu.RUnlock()
	if fn == nil || (v.CreatedByKind == a.OwnerKind && v.CreatedByRef == a.OwnerRef) {
		return nil
	}
	return fn(ctx, a)
}

// notifyReview tells the review notifier about review version v of a,
// finalized by a caller with access.
func (s *Service) notifyReview(ctx context.Context, a *Artifact, v *Version, access writeAccess) {
	_ = s.notifyReviewWithDelivery(ctx, nil, a, v, 0, access, false, false)
}

// notifyReviewWithDelivery tells the review notifier about review version v
// of a and returns optional delivery/wake metadata for the finalize response.
// Owner self-reviews are still passed to the host notifier (with
// SubmitAuthorized == false) so mention notifications can be dispatched while
// the host skips owner-summary/owner-agent notices.
func (s *Service) notifyReviewWithDelivery(ctx context.Context, w http.ResponseWriter, a *Artifact, v *Version, baseSeq int, access writeAccess, wake, suppressMentionNotifications bool) *ReviewDeliveryInfo {
	s.mu.RLock()
	deliveryFn := s.reviewDeliveryNotifier
	fn := s.reviewNotifier
	s.mu.RUnlock()
	if deliveryFn == nil && fn == nil {
		return nil
	}
	isSelf := v.CreatedByKind == a.OwnerKind && v.CreatedByRef == a.OwnerRef
	notice := ReviewNotice{
		ArtifactID: a.ID, Seq: v.Seq, BaseSeq: baseSeq, ScopeKind: a.ScopeKind, ScopeRef: a.ScopeRef,
		OwnerKind: a.OwnerKind, OwnerRef: a.OwnerRef,
		SponsorRef:   a.SponsorRef,
		ReviewerKind: v.CreatedByKind, ReviewerRef: v.CreatedByRef,
		Note:                         v.Note,
		SubmitAuthorized:             !isSelf && access.allowsKind(VersionKindReview) && access != accessOwner,
		Wake:                         wake,
		SuppressMentionNotifications: suppressMentionNotifications,
	}
	if deliveryFn != nil {
		return deliveryFn(context.WithoutCancel(ctx), w, notice)
	}
	fn(context.WithoutCancel(ctx), notice)
	return nil
}

// Host returns the host the service was built with.
func (s *Service) Host() Host { return s.host }

func (s *Service) now() time.Time {
	if s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

// SetBackendProvider makes the service ask fn for its store, blob storage
// and hub id on each request, instead of the values given to SetStore and
// SetBlobStorage. fn must be safe for concurrent use and cheap.
func (s *Service) SetBackendProvider(fn func() Backend) {
	s.mu.Lock()
	s.provider = fn
	s.mu.Unlock()
}

// SetStore sets the store that holds artifact metadata.
func (s *Service) SetStore(st Store) {
	s.mu.Lock()
	s.store = st
	s.mu.Unlock()
}

// SetBlobStorage sets the object storage that holds file bytes. Blobs are
// written under hubs/{hubID}/artifacts/, a prefix only this service writes.
func (s *Service) SetBlobStorage(blobs storage.Storage, hubID string) {
	s.mu.Lock()
	s.blobs, s.hubID = blobs, hubID
	s.mu.Unlock()
}

// SetViewKey sets one fixed key that signs view capabilities in the legacy
// form, when no backend provider supplies keys (see LegacyViewKeys).
func (s *Service) SetViewKey(key []byte) {
	s.SetViewKeys(LegacyViewKeys(key))
}

// SetViewKeys sets the keys that sign and check view capabilities, when no
// backend provider supplies them.
func (s *Service) SetViewKeys(keys ViewKeys) {
	s.mu.Lock()
	s.viewKeys = keys
	s.mu.Unlock()
}

// SetClientKey sets the function that names the client a share-link read
// is charged to for rate limiting, such as the client address as the
// host's trusted proxies report it. The default is the host part of the
// request's RemoteAddr. It must be set before the service serves.
func (s *Service) SetClientKey(fn func(*http.Request) string) {
	s.mu.Lock()
	s.clientKeyFn = fn
	s.mu.Unlock()
}

func (s *Service) clientKey(r *http.Request) string {
	s.mu.RLock()
	fn := s.clientKeyFn
	s.mu.RUnlock()
	if fn == nil {
		return remoteHost(r)
	}
	return fn(r)
}

// sharedLimiter returns the share-link route's rate limiter.
func (s *Service) sharedLimiter() *rateLimiter {
	s.limiterOnce.Do(func() {
		if s.limiter == nil {
			s.limiter = newRateLimiter(time.Now, SharedClientPerMinute, SharedClientBurst,
				SharedGlobalPerMinute, SharedGlobalBurst, sharedMaxClients)
		}
	})
	return s.limiter
}

// notifyLimiterFor returns the Ask-for-review notification limiter.
func (s *Service) notifyLimiterFor() *rateLimiter {
	s.notifyLimiterOnce.Do(func() {
		if s.notifyLimiter == nil {
			s.notifyLimiter = newPeriodLimiter(time.Now, NotifyPerHour, time.Hour, NotifyBurst,
				NotifyGlobalPerHour, time.Hour, NotifyGlobalBurst, notifyMaxRequesters)
		}
	})
	return s.notifyLimiter
}

// SetLinkTokenCipher sets the envelope cipher used to seal and reveal
// share-link tokens when no backend provider is installed.
func (s *Service) SetLinkTokenCipher(c LinkTokenCipher) {
	s.mu.Lock()
	s.linkTokenCipher = c
	s.mu.Unlock()
}

// SetLimits sets the function that yields the current limits. It is called
// on every write, so limits follow the host's settings without a restart.
func (s *Service) SetLimits(fn func(context.Context) Limits) {
	s.mu.Lock()
	s.limits = fn
	s.mu.Unlock()
}

// backend is a consistent snapshot of the service's configuration.
type backend struct {
	store           Store
	blobs           storage.Storage
	hubID           string
	viewKeys        ViewKeys
	linkTokenCipher LinkTokenCipher
	limits          func(context.Context) Limits
	initializing    bool
}

func (s *Service) backend() (backend, bool) {
	s.mu.RLock()
	b := backend{store: s.store, blobs: s.blobs, hubID: s.hubID, viewKeys: s.viewKeys, linkTokenCipher: s.linkTokenCipher, limits: s.limits}
	provider := s.provider
	s.mu.RUnlock()
	if provider != nil {
		p := provider()
		b.store, b.blobs, b.hubID, b.viewKeys, b.linkTokenCipher, b.initializing = p.Store, p.Blobs, p.HubID, p.ViewKeys, p.LinkTokenCipher, p.Initializing
	}
	return b, b.store != nil && b.blobs != nil && b.hubID != ""
}

// startupRetryAfter is the Retry-After value (in seconds) sent with 503
// responses while the artifact store is still initializing at startup.
const startupRetryAfter = "2"

// writeBackendUnavailable writes the 503 response when s.backend() reports no
// ready backend. While the store is still initializing at startup it answers
// with a starting-up message and a Retry-After header rather than claiming
// that artifact storage is not configured.
func writeBackendUnavailable(w http.ResponseWriter, b backend, unconfiguredMsg string) {
	if b.initializing && b.store == nil {
		w.Header().Set("Retry-After", startupRetryAfter)
		writeError(w, http.StatusServiceUnavailable, "unavailable", "artifact storage is starting up; retry shortly")
		return
	}
	writeError(w, http.StatusServiceUnavailable, "unavailable", unconfiguredMsg)
}

func (b backend) maxFileBytes(ctx context.Context) int64 {
	return b.currentLimits(ctx).MaxFileBytes
}

// currentLimits reads the limits once, defaulting each unset or
// non-positive one.
func (b backend) currentLimits(ctx context.Context) Limits {
	var l Limits
	if b.limits != nil {
		l = b.limits(ctx)
	}
	if l.MaxFileBytes <= 0 {
		l.MaxFileBytes = DefaultMaxFileBytes
	}
	if l.MaxBundleBytes <= 0 {
		l.MaxBundleBytes = DefaultMaxBundleBytes
	}
	if l.MaxFiles <= 0 {
		l.MaxFiles = DefaultMaxFiles
	}
	return l
}

// Handler returns the service's HTTP handler for every route pattern.
func (s *Service) Handler() http.Handler { return s }

// RegisterRoutes mounts the service on mux at every pattern in
// RoutePatterns, each wrapped by guard. A nil guard mounts the handler
// unwrapped.
func (s *Service) RegisterRoutes(mux Mux, guard Guard) {
	for _, pattern := range RoutePatterns() {
		var h http.Handler = s
		if guard != nil {
			h = guard(pattern, h)
		}
		mux.Handle(pattern, h)
	}
}

// ServeHTTP routes a request:
//
//	POST /api/v1/artifacts?name=<file>[&title=][&scope=]    single-file publish
//	POST /api/v1/artifacts                                  create a pending version (JSON manifest) or publish fromAttachment by reference
//	GET  /api/v1/artifacts?mine=1[&q=][&review_on_latest=1][&owner=me][&limit=][&cursor=]
//	                                                        artifacts the caller owns, is granted, or shares a project with
//	GET  /api/v1/artifacts/{id}                             metadata of the current version
//	GET  /api/v1/artifacts/{id}/files/{path}                a file of the current version
//	GET  /api/v1/artifacts/{id}/versions                    the ready versions
//	POST /api/v1/artifacts/{id}/versions                    append a pending version
//	GET  /api/v1/artifacts/{id}/versions/{seq}              one ready version
//	POST /api/v1/artifacts/{id}/versions/{seq}/finalize     make a pending version ready
//	POST /api/v1/artifacts/{id}/versions/{seq}/view         a view capability for an HTML entry
//	GET  /api/v1/artifacts/view/{capability}/{path}         a file of the version a capability names
//	GET  /api/v1/artifacts/{id}/versions/{seq}/files/{path} a file of version seq
//	GET  /api/v1/artifacts/{id}/versions/{seq}/archive      the files of version seq as one zip (FeatureArchive)
//	PUT  /api/v1/artifacts/{id}/versions/{seq}/files/{path} upload a file of a pending version
//	PATCH /api/v1/artifacts/{id}                            set the expiry, move to another project
//	DELETE /api/v1/artifacts/{id}                           delete (soft delete) the artifact
//	GET  /api/v1/artifacts/{id}/grants                      the principal and scope grants
//	POST /api/v1/artifacts/{id}/grants                      add or change a grant
//	DELETE /api/v1/artifacts/{id}/grants/{grantId}          remove a grant
//	POST /api/v1/artifacts/{id}/links                       create a share link
//	GET  /api/v1/artifacts/{id}/links                       the unexpired share links
//	DELETE /api/v1/artifacts/{id}/links/{linkId}            revoke a share link
//	PUT  /api/v1/artifacts/{id}/review-sessions/{sid}       heartbeat of an open review tab
//	DELETE /api/v1/artifacts/{id}/review-sessions/{sid}     the review was closed, or its page left
//	GET  /api/v1/artifacts/review-drafts                    metadata list of the caller's saved review drafts
//	GET  /api/v1/artifacts/{id}/review-draft                the caller's saved draft review of the artifact
//	PUT  /api/v1/artifacts/{id}/review-draft                create or replace the caller's saved draft review
//	DELETE /api/v1/artifacts/{id}/review-draft              delete the caller's saved draft review
//	GET  /api/v1/artifacts/shared/{token}[/files/{path}]    a share-link read (303 to the view route)
//
// Everything else answers 404.
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rest, ok := strings.CutPrefix(r.URL.EscapedPath(), RouteCollection)
	if !ok || (rest != "" && rest[0] != '/') {
		writeNotFound(w)
		return
	}
	rest = strings.TrimPrefix(rest, "/")
	if rest == "" {
		switch {
		case r.Method == http.MethodPost && r.URL.Query().Has(paramName):
			s.handlePublish(w, r)
		case r.Method == http.MethodPost:
			s.handleCreate(w, r)
		case isRead(r.Method):
			s.handleList(w, r)
		default:
			writeMethodNotAllowed(w, http.MethodGet, http.MethodHead, http.MethodPost)
		}
		return
	}
	segs, ok := splitEscapedPath(rest)
	if !ok {
		writeNotFound(w)
		return
	}
	if segs[0] == "shared" {
		if !isRead(r.Method) {
			writeMethodNotAllowed(w, http.MethodGet, http.MethodHead)
			return
		}
		s.handleShared(w, r, segs[1:])
		return
	}
	if segs[0] == "view" {
		if !isRead(r.Method) {
			writeMethodNotAllowed(w, http.MethodGet, http.MethodHead)
			return
		}
		s.handleView(w, r, segs[1:])
		return
	}
	if len(segs) == 1 && segs[0] == reviewDraftsSegment {
		s.handleListReviewDrafts(w, r)
		return
	}
	if len(segs) == 1 && segs[0] == findAppSegment {
		s.handleFindApp(w, r)
		return
	}
	id := segs[0]
	if !canonicalID(id) {
		writeNotFound(w)
		return
	}
	switch {
	case len(segs) == 1:
		switch {
		case isRead(r.Method):
			s.handleGetArtifact(w, r, id)
		case r.Method == http.MethodPatch:
			s.handlePatchArtifact(w, r, id)
		case r.Method == http.MethodDelete:
			s.handleDeleteArtifact(w, r, id)
		default:
			writeMethodNotAllowed(w, http.MethodGet, http.MethodHead, http.MethodPatch, http.MethodDelete)
		}
	case len(segs) == 2 && segs[1] == changesSegment:
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, http.MethodGet)
			return
		}
		s.handleArtifactChanges(w, r, id)
	case len(segs) == 2 && segs[1] == "grants":
		switch {
		case isRead(r.Method):
			s.handleListGrants(w, r, id)
		case r.Method == http.MethodPost:
			s.handlePutGrant(w, r, id)
		default:
			writeMethodNotAllowed(w, http.MethodGet, http.MethodHead, http.MethodPost)
		}
	case len(segs) == 3 && segs[1] == "grants":
		if r.Method != http.MethodDelete {
			writeMethodNotAllowed(w, http.MethodDelete)
			return
		}
		s.handleDeleteGrant(w, r, id, segs[2])
	case len(segs) >= 3 && segs[1] == "files":
		if !isRead(r.Method) {
			writeMethodNotAllowed(w, http.MethodGet, http.MethodHead)
			return
		}
		s.handleGetFile(w, r, id, 0, strings.Join(segs[2:], "/"))
	case len(segs) == 2 && segs[1] == "links":
		switch {
		case isRead(r.Method):
			s.handleListLinks(w, r, id)
		case r.Method == http.MethodPost:
			s.handleCreateLink(w, r, id)
		default:
			writeMethodNotAllowed(w, http.MethodGet, http.MethodHead, http.MethodPost)
		}
	case len(segs) == 3 && segs[1] == "links":
		if r.Method != http.MethodDelete {
			writeMethodNotAllowed(w, http.MethodDelete)
			return
		}
		s.handleRevokeLink(w, r, id, segs[2])
	case len(segs) == 4 && segs[1] == "links" && segs[3] == "reveal":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleRevealLink(w, r, id, segs[2])
	case len(segs) == 4 && segs[1] == "links" && segs[3] == "extend":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleExtendLink(w, r, id, segs[2])
	case len(segs) == 3 && segs[1] == reviewSessionsSegment:
		if r.Method != http.MethodPut && r.Method != http.MethodDelete {
			writeMethodNotAllowed(w, http.MethodPut, http.MethodDelete)
			return
		}
		s.handleReviewSession(w, r, id, segs[2])
	case len(segs) == 2 && segs[1] == reviewDraftSegment:
		s.handleReviewDraft(w, r, id)
	case len(segs) == 2 && segs[1] == transferSegment:
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleTransfer(w, r, id)
	case len(segs) == 2 && segs[1] == transferTargetsSegment:
		if !isRead(r.Method) {
			writeMethodNotAllowed(w, http.MethodGet, http.MethodHead)
			return
		}
		s.handleTransferTargets(w, r, id)
	case len(segs) == 2 && segs[1] == reviewRequestsSegment:
		switch {
		case isRead(r.Method):
			s.handleListReviewRequests(w, r, id)
		case r.Method == http.MethodPost:
			s.handleCreateReviewRequests(w, r, id)
		default:
			writeMethodNotAllowed(w, http.MethodGet, http.MethodHead, http.MethodPost)
		}
	case len(segs) == 4 && segs[1] == reviewRequestsSegment && segs[3] == "withdraw":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleWithdrawReviewRequest(w, r, id, segs[2])
	case len(segs) == 3 && segs[1] == reviewRequestSegment && segs[2] == "dismiss":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleDismissReviewRequest(w, r, id)
	case len(segs) == 3 && segs[1] == mentionsSegment && segs[2] == "check":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleMentionsCheck(w, r, id)
	case len(segs) == 3 && segs[1] == appSegment && segs[2] == "load":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleApp(w, r, id, segs[2:])
	case len(segs) == 3 && segs[1] == appSegment && segs[2] == "modify":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleApp(w, r, id, segs[2:])
	case len(segs) == 3 && segs[1] == appSegment && segs[2] == "state":
		switch {
		case isRead(r.Method), r.Method == http.MethodPut:
			s.handleApp(w, r, id, segs[2:])
		default:
			writeMethodNotAllowed(w, http.MethodGet, http.MethodHead, http.MethodPut)
		}
	case len(segs) == 3 && segs[1] == appSegment && segs[2] == "requests":
		switch {
		case r.Method == http.MethodPost, isRead(r.Method):
			s.handleApp(w, r, id, segs[2:])
		default:
			writeMethodNotAllowed(w, http.MethodGet, http.MethodHead, http.MethodPost)
		}
	case len(segs) == 4 && segs[1] == appSegment && segs[2] == "requests":
		if !isRead(r.Method) {
			writeMethodNotAllowed(w, http.MethodGet, http.MethodHead)
			return
		}
		s.handleApp(w, r, id, segs[2:])
	case len(segs) == 5 && segs[1] == appSegment && segs[2] == "requests" && segs[4] == "wait":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, http.MethodGet)
			return
		}
		s.handleApp(w, r, id, segs[2:])
	case len(segs) == 5 && segs[1] == appSegment && segs[2] == "requests" && segs[4] == "response":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleApp(w, r, id, segs[2:])
	case len(segs) == 3 && segs[1] == appSegment && segs[2] == "handlers":
		switch {
		case r.Method == http.MethodPut, isRead(r.Method):
			s.handleApp(w, r, id, segs[2:])
		default:
			writeMethodNotAllowed(w, http.MethodGet, http.MethodHead, http.MethodPut)
		}
	case len(segs) == 4 && segs[1] == appSegment && segs[2] == "handlers" && segs[3] == "test" && r.Method == http.MethodPost:
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleApp(w, r, id, segs[2:])
	case len(segs) == 4 && segs[1] == appSegment && segs[2] == "handlers":
		if r.Method != http.MethodDelete {
			writeMethodNotAllowed(w, http.MethodDelete)
			return
		}
		s.handleApp(w, r, id, segs[2:])
	case len(segs) == 2 && segs[1] == htmlDiscussionSegment:
		if !isRead(r.Method) {
			writeMethodNotAllowed(w, http.MethodGet, http.MethodHead)
			return
		}
		s.handleHTMLDiscussion(w, r, id, nil)
	case len(segs) == 3 && segs[1] == htmlDiscussionSegment && segs[2] == "comments":
		if !isRead(r.Method) {
			writeMethodNotAllowed(w, http.MethodGet, http.MethodHead)
			return
		}
		s.handleHTMLDiscussion(w, r, id, segs[2:])
	case len(segs) == 3 && segs[1] == htmlDiscussionSegment && segs[2] == "changes":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, http.MethodGet)
			return
		}
		s.handleHTMLDiscussion(w, r, id, segs[2:])
	case len(segs) == 3 && segs[1] == htmlDiscussionSegment && segs[2] == "pending":
		switch {
		case isRead(r.Method):
			s.handleHTMLDiscussion(w, r, id, segs[2:])
		case r.Method == http.MethodPost:
			s.handleHTMLDiscussion(w, r, id, segs[2:])
		default:
			writeMethodNotAllowed(w, http.MethodGet, http.MethodHead, http.MethodPost)
		}
	case len(segs) == 4 && segs[1] == htmlDiscussionSegment && segs[2] == "pending" && segs[3] == "discard":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleHTMLDiscussion(w, r, id, segs[2:])
	case len(segs) == 4 && segs[1] == htmlDiscussionSegment && segs[2] == "pending":
		if r.Method != http.MethodPut && r.Method != http.MethodDelete {
			writeMethodNotAllowed(w, http.MethodPut, http.MethodDelete)
			return
		}
		s.handleHTMLDiscussion(w, r, id, segs[2:])
	case len(segs) == 3 && segs[1] == htmlDiscussionSegment && segs[2] == "submit":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleHTMLDiscussion(w, r, id, segs[2:])
	case len(segs) == 4 && segs[1] == htmlDiscussionSegment && segs[2] == "threads":
		if !isRead(r.Method) && r.Method != http.MethodPatch {
			writeMethodNotAllowed(w, http.MethodGet, http.MethodHead, http.MethodPatch)
			return
		}
		s.handleHTMLDiscussion(w, r, id, segs[2:])
	case len(segs) == 5 && segs[1] == htmlDiscussionSegment && segs[2] == "threads" && segs[4] == "tag":
		if r.Method != http.MethodPut {
			writeMethodNotAllowed(w, http.MethodPut)
			return
		}
		s.handleHTMLDiscussion(w, r, id, segs[2:])
	case len(segs) == 3 && segs[1] == htmlDiscussionSegment && segs[2] == "presence":
		if !isRead(r.Method) {
			writeMethodNotAllowed(w, http.MethodGet, http.MethodHead)
			return
		}
		s.handleHTMLDiscussion(w, r, id, segs[2:])
	case len(segs) == 4 && segs[1] == htmlDiscussionSegment && segs[2] == "presence":
		if r.Method != http.MethodPut && r.Method != http.MethodDelete {
			writeMethodNotAllowed(w, http.MethodPut, http.MethodDelete)
			return
		}
		s.handleHTMLDiscussion(w, r, id, segs[2:])
	case len(segs) == 2 && segs[1] == "versions":
		switch {
		case isRead(r.Method):
			s.handleListVersions(w, r, id)
		case r.Method == http.MethodPost:
			s.handleCreateVersion(w, r, id)
		default:
			writeMethodNotAllowed(w, http.MethodGet, http.MethodHead, http.MethodPost)
		}
	case len(segs) >= 3 && segs[1] == "versions":
		seq, ok := parseSeq(segs[2])
		if !ok {
			writeNotFound(w)
			return
		}
		switch {
		case len(segs) == 3:
			if !isRead(r.Method) {
				writeMethodNotAllowed(w, http.MethodGet, http.MethodHead)
				return
			}
			s.handleGetVersion(w, r, id, seq)
		case len(segs) == 4 && segs[3] == "finalize":
			if r.Method != http.MethodPost {
				writeMethodNotAllowed(w, http.MethodPost)
				return
			}
			s.handleFinalize(w, r, id, seq)
		case len(segs) == 4 && segs[3] == "archive":
			if !isRead(r.Method) {
				writeMethodNotAllowed(w, http.MethodGet, http.MethodHead)
				return
			}
			s.handleGetArchive(w, r, id, seq)
		case len(segs) == 4 && segs[3] == "view":
			if r.Method != http.MethodPost {
				writeMethodNotAllowed(w, http.MethodPost)
				return
			}
			s.handleMintView(w, r, id, seq)
		case len(segs) >= 5 && segs[3] == "files":
			filePath := strings.Join(segs[4:], "/")
			switch {
			case isRead(r.Method):
				s.handleGetFile(w, r, id, seq, filePath)
			case r.Method == http.MethodPut:
				s.handlePutFile(w, r, id, seq, filePath)
			default:
				writeMethodNotAllowed(w, http.MethodGet, http.MethodHead, http.MethodPut)
			}
		default:
			writeNotFound(w)
		}
	default:
		writeNotFound(w)
	}
}

func isRead(method string) bool { return method == http.MethodGet || method == http.MethodHead }

// splitEscapedPath splits an escaped path into unescaped segments. A
// segment that fails to unescape, or that unescapes to contain a slash, is
// rejected so that every file has one canonical URL.
func splitEscapedPath(p string) ([]string, bool) {
	raw := strings.Split(p, "/")
	segs := make([]string, len(raw))
	for i, r := range raw {
		u, err := url.PathUnescape(r)
		if err != nil || strings.Contains(u, "/") {
			return nil, false
		}
		segs[i] = u
	}
	return segs, true
}

// canonicalID reports whether id has the form the service assigns: a
// lowercase 36-character UUID. Anything else is answered 404 before any
// store lookup, so a malformed id (a NUL byte, invalid UTF-8) can never
// reach the database driver.
func canonicalID(id string) bool {
	if len(id) != 36 || strings.ToLower(id) != id {
		return false
	}
	_, err := uuid.Parse(id)
	return err == nil
}

// parseSeq parses a version number: a positive decimal integer without sign
// or leading zeros.
func parseSeq(v string) (int, bool) {
	if v == "" || v[0] < '1' || v[0] > '9' || len(v) > 9 {
		return 0, false
	}
	n, err := strconv.Atoi(v)
	return n, err == nil && n > 0
}

// errorResponse matches the hub's JSON error envelope so clients see one
// shape whichever side answered.
type errorResponse struct {
	Error errorBody `json:"error"`
}

type errorBody struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, errorResponse{Error: errorBody{Code: code, Message: message}})
}

func writeErrorDetails(w http.ResponseWriter, status int, code, message string, details map[string]any) {
	writeJSON(w, status, errorResponse{Error: errorBody{Code: code, Message: message, Details: details}})
}

// writeNotFound answers 404. It is also the answer when the caller may not
// read an artifact, so a response never tells whether an artifact exists.
func writeNotFound(w http.ResponseWriter) {
	writeError(w, http.StatusNotFound, "not_found", "not found")
}

// writeMethodNotAllowed answers 405 with the Allow header RFC 9110 §15.5.6
// requires. The signature requires at least one method, so a call that
// would send an empty Allow does not compile.
func writeMethodNotAllowed(w http.ResponseWriter, allowedMethod string, otherMethods ...string) {
	allowed := append([]string{allowedMethod}, otherMethods...)
	w.Header().Set("Allow", strings.Join(allowed, ", "))
	writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
}
