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
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	mathrand "math/rand/v2"
	"net"
	"net/http"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/artifactapps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/artifacthtml"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/artifactsse"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/linkcipher"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

// artifactStoreState tracks the startup lifecycle of the server's artifact
// store so /readyz and artifact HTTP routes can distinguish "still
// initializing at startup" from "not configured" or "initialization failed"
// (ptone/scion#5712).
type artifactStoreState int

const (
	// artifactStoreUnconfigured is the zero value: no store has been
	// installed and startup has not committed to initializing one.
	artifactStoreUnconfigured artifactStoreState = iota
	// artifactStoreInitializing means startup has committed to initializing
	// the artifact store (ExpectArtifactStore) and SetArtifactStore has not
	// completed yet.
	artifactStoreInitializing
	// artifactStoreReady means SetArtifactStore installed a non-nil store.
	artifactStoreReady
	// artifactStoreFailed means startup attempted to initialize the artifact
	// store and Init failed (ArtifactStoreInitFailed).
	artifactStoreFailed
)

// ExpectArtifactStore records that this server will initialize an artifact
// store during startup (after the HTTP listener binds). Until SetArtifactStore
// or ArtifactStoreInitFailed runs, /readyz returns 503 when artifacts are
// enabled and artifact HTTP routes answer 503 with a starting-up message and
// Retry-After (ptone/scion#5712).
func (s *Server) ExpectArtifactStore() {
	s.mu.Lock()
	if s.artifactStore == nil {
		s.artifactStoreState = artifactStoreInitializing
	}
	s.mu.Unlock()
}

// ArtifactStoreInitFailed records that startup failed to initialize the
// expected artifact store. Artifact HTTP routes stop reporting "starting up"
// (no Retry-After), while /readyz remains 503 when artifacts are enabled.
func (s *Server) ArtifactStoreInitFailed() {
	s.mu.Lock()
	if s.artifactStore == nil {
		s.artifactStoreState = artifactStoreFailed
	}
	s.mu.Unlock()
}

// SetArtifactStore installs the artifact service's store. The store owns the
// artifact_* tables, created by its Init outside the Ent migration graph
// (design D3). Until a store is set the artifact routes answer 503.
func (s *Server) SetArtifactStore(st artifacts.Store) {
	s.mu.Lock()
	s.artifactStore = st
	if st != nil {
		s.artifactStoreState = artifactStoreReady
	} else {
		s.artifactStoreState = artifactStoreUnconfigured
	}
	s.mu.Unlock()
}

// artifactStoreNotReadyReason returns the /readyz reason when this server
// expects an artifact store and the store is not yet ready. Returns "" when
// /readyz should not be blocked on the artifact store.
func (s *Server) artifactStoreNotReadyReason() string {
	s.mu.RLock()
	st := s.artifactStoreState
	s.mu.RUnlock()
	switch st {
	case artifactStoreInitializing:
		return "artifact store initializing"
	case artifactStoreFailed:
		return "artifact store not available"
	default:
		return ""
	}
}

// ArtifactStore returns the artifact store, or nil when none is set.
func (s *Server) ArtifactStore() artifacts.Store {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.artifactStore
}

// artifactsConfig is the resolved artifacts settings section: the
// operational settings when the hub has them (Postgres mode), otherwise the
// compiled defaults.
func (s *Server) artifactsConfig() opsettings.ArtifactsConfig {
	if ops := s.GetOperationalSettings(); ops != nil {
		return ops.Artifacts()
	}
	return opsettings.DefaultArtifactsConfig()
}

// artifactLimits feeds the artifacts settings section to the service on
// every write, so a limit change applies without a restart.
func (s *Server) artifactLimits(context.Context) artifacts.Limits {
	c := s.artifactsConfig()
	e := s.HubEndpoints()
	return artifacts.Limits{
		MaxFileBytes: c.MaxFileBytes, MaxBundleBytes: c.MaxBundleBytes, MaxFiles: c.MaxFiles,
		LinkDefaultTTL:   time.Duration(c.LinkDefaultTTLHours) * time.Hour,
		LinkMaxTTL:       time.Duration(c.LinkMaxTTLHours) * time.Hour,
		DefaultRetention: time.Duration(c.DefaultRetentionDays) * 24 * time.Hour,
		RemoteImages: artifacts.RemoteImageLimits{
			Enabled:      c.RemoteImagesEnabled,
			MaxCount:     c.RemoteImageMaxCount,
			MaxBytes:     c.RemoteImageMaxBytes,
			FetchTimeout: time.Duration(c.RemoteImageFetchTimeoutS) * time.Second,
			TotalBudget:  time.Duration(c.RemoteImageTotalBudgetS) * time.Second,
		},
		ContentURL:   e.Content,
		PublicOrigin: e.Public,
	}
}

// artifactsHandler returns the artifact service's handler, built over this
// server's artifacts.Host.
//
// The service asks the server for its store, resource storage and hub id on
// each request: they are set after the routes are registered (the database,
// storage and hub id come later in startup, and tests set them in any
// order). Blobs live in the hub's resource storage under
// hubs/{hub-id}/artifacts/.
func (s *Server) artifactsHandler() http.Handler {
	svc := artifacts.NewService(newArtifactHost(s))
	svc.SetLimits(s.artifactLimits)
	svc.SetBackendProvider(s.artifactBackend)
	svc.SetReviewNotifier(s.notifyArtifactReview)
	svc.SetReviewWakeOfferer(s.offerArtifactReviewWake)
	svc.SetReviewDeliveryNotifier(s.notifyArtifactReviewWithDelivery)
	svc.SetTransferNotifier(s.notifyArtifactTransfer)
	svc.SetMentionsChecker(func(ctx context.Context, in artifacts.MentionsCheckInput) artifacts.MentionsCheckResponse {
		return checkArtifactMentions(ctx, s, svc, in)
	})
	svc.SetSameProjectTargetChecker(func(ctx context.Context, projectID, kind, ref string) (bool, error) {
		return isSameProjectMentionTarget(ctx, s, projectID, kind, ref)
	})
	sseMaxAge := func() time.Duration {
		base := s.config.SSEMaxConnectionAge
		if base <= 0 {
			base = config.SSEDefaultMaxConnectionAge
		}
		u := s.config.SSEMaxAgeJitter
		if u == nil {
			u = mathrand.Float64
		}
		return config.JitterLifetime(base, 1, u())
	}
	sseHub := artifactsse.NewHub(sseMaxAge)
	htmlCoord := artifacthtml.NewCoordinator(artifacthtml.NoticeDeps{
		ArtifactStore:    s.ArtifactStore,
		FeatureEnabled:   func() bool { return s.experimentEnabled(experiments.ArtifactsHTMLReviews) },
		CanRecipientRead: svc.PrincipalCanRead,
		ActorLabel:       s.reviewerLabel,
		DeliverUserNotice: func(ctx context.Context, p artifacthtml.OwnerNoticePayload) error {
			return deliverHTMLOwnerUserNotice(ctx, s, p)
		},
		DeliverAgentNotice: func(ctx context.Context, p artifacthtml.OwnerNoticePayload) error {
			return deliverHTMLOwnerAgentNotice(ctx, s, p)
		},
		MaxConnectionAge: sseMaxAge,
		SSEHub:           sseHub,
	})
	svc.SetHTMLChangesHandler(func(w http.ResponseWriter, r *http.Request, req artifacts.HTMLChangesStreamRequest) {
		baseReauth := req.Reauthorize
		req.Reauthorize = func(ctx context.Context) (bool, error) {
			if !s.bearerStillValid(ctx) {
				return false, nil
			}
			if baseReauth == nil {
				return false, nil
			}
			return baseReauth(ctx)
		}
		htmlCoord.ServeChanges(w, r, req)
	})
	svc.SetHTMLDiscussionCommitHook(htmlCoord.OnCommit)
	svc.SetArtifactChangesHandler(func(w http.ResponseWriter, r *http.Request, req artifacts.ArtifactChangesStreamRequest) {
		baseReauth := req.Reauthorize
		reauth := func(ctx context.Context) (bool, error) {
			if !s.bearerStillValid(ctx) {
				return false, nil
			}
			if baseReauth == nil {
				return false, nil
			}
			return baseReauth(ctx)
		}
		sseHub.ServeVersionChanges(w, r, artifactsse.VersionStreamRequest{
			ArtifactID:     req.Artifact.ID,
			PrincipalKey:   req.PrincipalKey,
			AfterSeq:       req.AfterSeq,
			InitialSeq:     req.InitialSeq,
			Reauthorize:    reauth,
			ReadCurrentSeq: req.ReadCurrentSeq,
		})
	})
	svc.SetVersionFinalizedHook(func(_ context.Context, ev artifacts.VersionFinalizedEvent) {
		sseHub.NotifyArtifact(ev.ArtifactID)
	})
	appDisp := artifactapps.NewDispatcher(artifactapps.Deps{
		ArtifactStore:  s.ArtifactStore,
		FeatureEnabled: func() bool { return s.experimentEnabled(experiments.ArtifactsApps) },
		Transport:      newArtifactAppTransport(s),
		ExecTransport:  newArtifactAppExecTransport(s),
		RevalidateViewer: func(ctx context.Context, projectID, ownerAgentID string, snap artifacts.AppAuthoritySnapshot) (bool, error) {
			return revalidateDeferredAppViewer(ctx, s, projectID, ownerAgentID, snap)
		},
		EvaluatePolicy: func(ctx context.Context, projectID, ownerAgentID, action, canonicalInputJSON string, snap artifacts.AppAuthoritySnapshot) error {
			targetAgent, err := s.store.GetAgent(ctx, ownerAgentID)
			if err != nil {
				return artifacts.ErrAppPolicyDenied
			}
			return evaluateAppInputMessagePolicies(ctx, s, projectID, snap.PrincipalID, ownerAgentID, targetAgent.Slug, action, canonicalInputJSON)
		},
		OnRequestChanged: svc.NotifyAppRequestChanged,
		Logger:           s.artifactLog(),
	})
	svc.SetAppHost(newArtifactAppHost(s))
	s.mu.Lock()
	s.artifactHTMLCoord = htmlCoord
	s.artifactAppDisp = appDisp
	s.mu.Unlock()
	svc.SetLogger(s.artifactLog)
	// Share-link reads are rate limited per client, read through the
	// hub's trusted proxies the same way as its other pre-auth limits.
	svc.SetClientKey(func(r *http.Request) string { return shareLinkClientKey(r, s.clientIPTrustedNets) })
	return svc.Handler()
}

// artifactRefResolver returns the artifact service for resolving message
// references (resolveArtifactRefs, artifactRecipientWarning) and the inbox
// summary reviews category (inboxReviewsCategory). Like artifactsHandler it is
// built over this server's artifacts.Host; every caller is pinned by
// TestArtifactRefResolverReachableOnlyFromRequestContexts to check
// requestCredentialBindsIdentity(ctx), so the host still sees only identities
// derived from request credentials.
func (s *Server) artifactRefResolver() *artifacts.Service {
	svc := artifacts.NewService(newArtifactHost(s))
	svc.SetBackendProvider(s.artifactBackend)
	return svc
}

// artifactLog returns the artifact decision logger set with
// SetArtifactLogger, or nil (entries discarded) when none is set.
func (s *Server) artifactLog() *slog.Logger {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.artifactDecisionLog
}

// attachmentService returns the artifact service over this server's
// artifacts.Host, for the attachment paths. Like artifactRefResolver it
// asks the server for its store and storage on each call; the chat routes
// that use it admit only request-authenticated users, so the host sees
// only identities derived from request credentials.
func (s *Server) attachmentService() *artifacts.Service {
	svc := artifacts.NewService(newArtifactHost(s))
	svc.SetLimits(s.artifactLimits)
	svc.SetBackendProvider(s.artifactBackend)
	return svc
}

// artifactBackend reports the server's current artifact store, resource
// storage and hub id.
func (s *Server) artifactBackend() artifacts.Backend {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return artifacts.Backend{
		Store:           s.artifactStore,
		Blobs:           s.storage,
		HubID:           s.hubID,
		ViewKeys:        s.artifactViewKeys.viewKeys(),
		LinkTokenCipher: s.artifactLinkCipher,
		Initializing:    s.artifactStoreState == artifactStoreInitializing,
	}
}

// artifactReapInterval is how often the hub reaps abandoned pending
// artifact versions.
const artifactReapInterval = 10 * time.Minute

// artifactReapBatch caps the versions one reap pass handles.
const artifactReapBatch = 500

// startArtifactReaper runs the artifact maintenance pass
// (reapArtifactVersions) every artifactReapInterval until ctx ends. It
// runs whether or not the experiment is on: it only retires abandoned
// uploads and expired artifacts, deletes idle review session rows and
// reclaims unreferenced blobs.
func (s *Server) startArtifactReaper(ctx context.Context) {
	if coord := getArtifactHTMLCoord(s); coord != nil {
		coord.StartNoticeWorker(ctx, artifacthtml.DefaultNoticeDrainInterval)
	}
	if disp := s.ArtifactAppDispatcher(); disp != nil {
		go disp.Run(ctx)
	}
	go func() {
		// The sponsor backfill runs once at start, so artifacts of agents
		// that are live at upgrade time get their delegating user recorded
		// before an agent can be purged; each pass retries it until done.
		if st := s.ArtifactStore(); st != nil {
			s.backfillArtifactSponsors(ctx, st)
		}
		ticker := time.NewTicker(artifactReapInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.reapArtifactVersions(ctx)
			}
		}
	}()
}

// artifactSponsorBatch is how many agents one page of the sponsor
// backfill resolves.
const artifactSponsorBatch = 200

// backfillArtifactSponsors runs the sponsor backfill (ptone/scion#6028)
// unless the artifact ledger records it as done: the delegating user of
// every live agent that owns project artifacts with none recorded is
// recorded on them, resolved by artifactHost.DelegatingUser. A lookup
// fault stops the pass without recording it done, and the next pass
// retries; agents that resolve to no one keep nothing recorded. After it
// is done each call is one ledger read.
func (s *Server) backfillArtifactSponsors(ctx context.Context, st artifacts.Store) {
	res, err := artifacts.BackfillSponsors(ctx, st, newArtifactHost(s).DelegatingUser, artifactSponsorBatch, time.Now())
	if err != nil {
		slog.WarnContext(ctx, "artifacts: sponsor backfill stopped; it will be retried", "error", err,
			"agents", res.Agents, "resolved", res.Resolved, "artifacts", res.Artifacts)
		return
	}
	if res.Done {
		slog.InfoContext(ctx, "artifacts: sponsor backfill done",
			"agents", res.Agents, "resolved", res.Resolved, "artifacts", res.Artifacts)
	}
}

// reapArtifactVersions runs one maintenance pass, in the order the blob
// sweep relies on: abandoned pending versions are reaped and expired
// artifacts deleted first, so their files stop counting as references,
// then one blob sweep pass runs. Between the reap and the expiry sweep,
// the sponsor backfill runs until it is done (backfillArtifactSponsors),
// the owner liveness reconciler marks the artifacts of deleted agents and
// users (and clears the mark of restored ones), and unsent uploads and the
// attachments of messages that are gone are retired. Before them, review
// session rows idle past ReviewSessionRetention are deleted. A failure in
// any of them is logged once and does not stop the rest of the pass.
func (s *Server) reapArtifactVersions(ctx context.Context) {
	// Attachment retention (scratchpad projections, legacy blobs) does not
	// depend on the artifact store; it paces itself to once an hour.
	s.sweepAttachmentRetention(ctx, time.Now())
	st := s.ArtifactStore()
	if st == nil {
		return
	}
	now := time.Now()
	n, err := st.ReapPending(ctx, now.Add(-artifacts.PendingVersionTTL), artifactReapBatch)
	if err != nil {
		slog.WarnContext(ctx, "artifacts: reaping pending versions failed", "error", err)
		return
	}
	if n > 0 {
		slog.InfoContext(ctx, "artifacts: reaped abandoned pending versions", "count", n)
	}
	// Review sessions and review drafts are reaped whether or not their
	// experiments are on, so turning an experiment off never leaves rows
	// behind.
	if n, err := st.ReapReviewSessions(ctx, now.Add(-artifacts.ReviewSessionRetention), artifactReapBatch); err != nil {
		slog.WarnContext(ctx, "artifacts: reaping review sessions failed", "error", err)
	} else if n > 0 {
		slog.InfoContext(ctx, "artifacts: reaped idle review sessions", "count", n)
	}
	host := newArtifactHost(s)
	if n, err := artifacts.ReapReviewDrafts(ctx, st, host, now, artifactReapBatch, s.artifactLog()); err != nil {
		slog.WarnContext(ctx, "artifacts: reaping review drafts failed", "error", err)
	} else if n > 0 {
		slog.InfoContext(ctx, "artifacts: reaped expired review drafts", "count", n)
	}
	if res, err := artifacts.ReapLostAccessReviewDrafts(ctx, st, host, host, now, artifactReapBatch, s.artifactLog()); err != nil {
		slog.WarnContext(ctx, "artifacts: reaping review drafts without access failed", "error", err,
			"checked", res.Checked, "deleted", res.Deleted, "errors", res.Errors)
	} else if res.Deleted > 0 {
		slog.InfoContext(ctx, "artifacts: reaped review drafts without access",
			"checked", res.Checked, "deleted", res.Deleted)
	}
	if res, err := artifacts.ReapReviewRequests(ctx, st, newArtifactHost(s), now, artifactReapBatch, s.artifactLog()); err != nil {
		slog.WarnContext(ctx, "artifacts: reaping review requests failed", "error", err,
			"checked", res.Checked, "expired", res.Expired, "purged", res.Purged, "errors", res.Errors)
	} else if res.Expired > 0 || res.Purged > 0 {
		slog.InfoContext(ctx, "artifacts: reaped review requests",
			"checked", res.Checked, "expired", res.Expired, "purged", res.Purged)
	}
	if n, err := artifacts.ReapExpiredLinks(ctx, st, now, artifactReapBatch, s.artifactLog()); err != nil {
		slog.WarnContext(ctx, "artifacts: reaping expired share links failed", "error", err)
	} else if n > 0 {
		slog.InfoContext(ctx, "artifacts: reaped expired share links", "count", n)
	}
	if n, err := st.ReapExpiredHTMLDiscussion(ctx, now); err != nil {
		slog.WarnContext(ctx, "artifacts: reaping expired html discussion rows failed", "error", err)
	} else if n > 0 {
		slog.InfoContext(ctx, "artifacts: reaped expired html discussion rows", "count", n)
	}
	if coord := getArtifactHTMLCoord(s); coord != nil {
		coord.DrainNotices(ctx)
	}
	s.backfillArtifactSponsors(ctx, st)
	s.reconcileArtifactOwners(ctx, st, now)
	s.retireArtifactAttachments(ctx, st, now)
	s.sweepDeliveryRedemptions(ctx)
	n, err = artifacts.SweepExpired(ctx, st, host, now, artifactReapBatch, s.artifactLog())
	if err != nil {
		slog.WarnContext(ctx, "artifacts: deleting expired artifacts failed", "error", err)
		return
	}
	if n > 0 {
		slog.InfoContext(ctx, "artifacts: deleted expired artifacts", "count", n)
	}
	b := s.artifactBackend()
	if b.Blobs == nil || b.HubID == "" {
		return
	}
	grace := time.Duration(s.artifactsConfig().GCGraceHours) * time.Hour
	listed, deleted, err := s.artifactBlobSweeper.Sweep(ctx, st, b.Blobs, b.HubID, grace, now)
	if err != nil {
		slog.WarnContext(ctx, "artifacts: blob sweep failed", "error", err, "listed", listed, "deleted", deleted)
		return
	}
	if deleted > 0 {
		slog.InfoContext(ctx, "artifacts: deleted unreferenced blobs", "count", deleted)
	}
}

// reconcileArtifactOwners runs one owner liveness pass
// (artifacts.ReconcileOwners) with this server's artifacts.Host as the
// principal checker. It reads the hub's agent and user tables only through
// the host's string interface, so it works after every way an agent or
// user stops existing, including PurgeDeletedAgents and the project
// cascade, which run no lifecycle hooks. A checker error is logged once
// with the number of owners left unprocessed; the next pass retries.
func (s *Server) reconcileArtifactOwners(ctx context.Context, st artifacts.Store, now time.Time) {
	res, err := artifacts.ReconcileOwners(ctx, st, newArtifactHost(s), now, s.artifactLog())
	var cerr *artifacts.CheckerError
	switch {
	case errors.As(err, &cerr):
		slog.WarnContext(ctx, "artifacts: owner liveness check failed; pass stopped",
			"error", cerr.Err, "owners_checked", res.Owners, "owners_unprocessed", cerr.Unprocessed)
	case err != nil:
		slog.WarnContext(ctx, "artifacts: owner liveness pass failed", "error", err, "owners_checked", res.Owners)
	}
	if res.Orphaned > 0 || res.Unorphaned > 0 || res.Transferred > 0 || res.SuccessionErrors > 0 {
		slog.InfoContext(ctx, "artifacts: owner liveness marks changed",
			"orphaned", res.Orphaned, "unorphaned", res.Unorphaned,
			"transferred", res.Transferred, "succession_errors", res.SuccessionErrors,
			"owners_checked", res.Owners)
	}
}

// retireArtifactAttachments runs one attachment maintenance pass
// (artifacts.AttachmentRetirer) with this server's artifacts.Host as the
// scope checker: uploads not sent within artifacts.UploadTTL are retired,
// and so are the attachments of messages that are gone, including those
// removed without the delete hook, checking a bounded number of messages
// per pass from where the last pass stopped. A failure is logged once and
// the rest of the pass goes on; the next pass retries. Only the
// maintenance loop calls it, one pass at a time.
func (s *Server) retireArtifactAttachments(ctx context.Context, st artifacts.Store, now time.Time) {
	res, err := s.artifactAttachmentRetirer.Retire(ctx, st, newArtifactHost(s), now)
	if err != nil {
		slog.WarnContext(ctx, "artifacts: attachment retirement failed", "error", err,
			"unsent", res.Unsent, "orphaned", res.Orphaned)
	}
	if res.Unsent > 0 || res.Orphaned > 0 {
		slog.InfoContext(ctx, "artifacts: retired attachments", "unsent", res.Unsent, "orphaned", res.Orphaned)
	}
}

// succeedAgentArtifacts transfers live artifacts owned by child in
// child.ProjectID to its nearest live eligible ancestor agent
// (ptone/scion#9846). Built here so newArtifactHost(s) remains confined to
// artifacts_store.go (TestArtifactServiceReachableOnlyThroughHTTPAuth).
// Errors are logged and swallowed; the caller's agent deletion is never
// rolled back.
func (s *Server) succeedAgentArtifacts(ctx context.Context, child *store.Agent, trigger string) {
	if s == nil || child == nil || child.ID == "" || child.ProjectID == "" {
		return
	}
	st := s.ArtifactStore()
	if st == nil {
		return
	}
	newArtifactHost(s).succeedAgentArtifacts(ctx, st, child, trigger)
}

// agentCanCreateAttachment reports whether the calling agent in ctx is admitted
// by the artifact service to create a chat attachment (ptone/scion#7366).
// Built here so newArtifactHost(s) remains confined to artifacts_store.go
// (TestArtifactServiceReachableOnlyThroughHTTPAuth).
func agentCanCreateAttachment(ctx context.Context, s *Server) bool {
	return newArtifactHost(s).agentCanCreateAttachment(ctx)
}

// SecretKeyArtifactViewKey is the secret key name of the key that signs
// artifact view capabilities. It is separate from every other hub key.
const SecretKeyArtifactViewKey = "artifact_view_signing_key"

// SecretKeyArtifactAppBindingKey is the secret key name of the dedicated key
// that signs short-lived interactive artifact app adapter bindings
// (ptone/scion#12159). It is separate from SecretKeyArtifactViewKey and every
// other hub signing key.
const SecretKeyArtifactAppBindingKey = "artifact_app_binding_signing_key"

// initArtifactAppBindingKey loads or creates the dedicated interactive app
// binding signing key under Hub key management (keyring mode or secret
// backend). It refuses missing keys on deployments that require stable keys
// and records its source in the signing-key census.
func initArtifactAppBindingKey(ctx context.Context, s *Server) error {
	if s.keyringManaged() {
		keys, err := s.managedCapabilityKeys(SecretKeyArtifactAppBindingKey)
		if err != nil {
			return err
		}
		s.mu.Lock()
		s.artifactAppBindingKeys = keys
		s.mu.Unlock()
		return nil
	}
	key, err := s.ensureSigningKey(ctx, SecretKeyArtifactAppBindingKey, nil)
	if err == nil && len(key) == 0 {
		err = fmt.Errorf("artifact app binding key resolved to an empty value")
	}
	if err != nil {
		_, isGCPBackend := s.secretBackend.(*secret.GCPBackend)
		if isGCPBackend || s.config.RequireStableSigningKey {
			return fmt.Errorf("artifact app binding key: %w", err)
		}
		slog.Warn("Artifact app binding key could not be loaded or persisted; using an ephemeral in-memory key "+
			"(app bindings will not verify on other replicas or after restart)", "error", err)
		key = make([]byte, 32)
		if _, rerr := rand.Read(key); rerr != nil {
			return fmt.Errorf("generate ephemeral artifact app binding key: %w", rerr)
		}
		s.recordSigningKeySource(SecretKeyArtifactAppBindingKey, signingKeySourceEphemeral)
	}
	s.mu.Lock()
	s.artifactAppBindingKeys = fixedCapabilityKeys(key)
	s.mu.Unlock()
	return nil
}

// initArtifactViewKey loads or creates the artifact view capability key,
// with the same stable-key policy as the download signing key: required
// on deployments that need stable keys, otherwise an in-memory key, since
// losing it only ends views within artifacts.ViewTTL.
//
// In keyring mode the keys come from the signing ring instead (see
// capability_keys.go) and nothing is read from the secret backend.
func (s *Server) initArtifactViewKey(ctx context.Context) error {
	if s.keyringManaged() {
		keys, err := s.managedCapabilityKeys(SecretKeyArtifactViewKey)
		if err != nil {
			return err
		}
		s.mu.Lock()
		s.artifactViewKeys = keys
		s.mu.Unlock()
		return nil
	}
	key, err := s.ensureSigningKey(ctx, SecretKeyArtifactViewKey, nil)
	if err == nil && len(key) == 0 {
		err = fmt.Errorf("artifact view key resolved to an empty value")
	}
	if err != nil {
		_, isGCPBackend := s.secretBackend.(*secret.GCPBackend)
		if isGCPBackend || s.config.RequireStableSigningKey {
			return fmt.Errorf("artifact view key: %w", err)
		}
		slog.Warn("Artifact view key could not be loaded or persisted; using an ephemeral in-memory key "+
			"(artifact views will not load on other replicas or after restart)", "error", err)
		key = make([]byte, 32)
		if _, rerr := rand.Read(key); rerr != nil {
			return fmt.Errorf("generate ephemeral artifact view key: %w", rerr)
		}
		s.recordSigningKeySource(SecretKeyArtifactViewKey, signingKeySourceEphemeral)
	}
	s.mu.Lock()
	s.artifactViewKeys = fixedCapabilityKeys(key)
	s.mu.Unlock()
	return nil
}

// SecretKeyArtifactLinkTokenKEK is the hub-internal secret key name of the
// dedicated Key Encryption Key (KEK) used to envelope-encrypt share-link
// capability tokens. It is never derived from SharedSigningSecret, SigningRing,
// or ValueCipher.
const SecretKeyArtifactLinkTokenKEK = "artifact_link_token_kek"

// initArtifactLinkTokenCipher loads or atomically creates the dedicated KEK
// used to envelope-encrypt share-link tokens and installs the resulting
// LinkTokenCipher on s. It is a package-level function to keep (*Server)
// method count unchanged.
func initArtifactLinkTokenCipher(ctx context.Context, s *Server) error {
	switch b := s.secretBackend.(type) {
	case nil:
		if s.config.RequireStableSigningKey {
			return fmt.Errorf("artifact link token KEK: no secret backend configured")
		}
		return nil
	case *secret.LocalBackend:
		if b.Cipher() == nil || !b.Cipher().Enabled() {
			if s.config.RequireStableSigningKey {
				return fmt.Errorf("artifact link token KEK: local secret backend encryption is disabled")
			}
			slog.Warn("artifact share-link re-copy disabled: local secret backend encryption is disabled")
			return nil
		}
		c, err := linkcipher.LoadOrCreateKEK(ctx, b, s.hubID, SecretKeyArtifactLinkTokenKEK)
		if err != nil {
			if s.config.RequireStableSigningKey {
				return fmt.Errorf("artifact link token KEK: %w", err)
			}
			slog.Error("artifact share-link re-copy disabled: failed to load or create KEK", "error", err)
			return nil
		}
		s.mu.Lock()
		s.artifactLinkCipher = c
		s.mu.Unlock()
		return nil
	default: // *secret.GCPBackend and any future external SecretBackend
		c, err := linkcipher.LoadOrCreateKEK(ctx, b, s.hubID, SecretKeyArtifactLinkTokenKEK)
		if err != nil {
			return fmt.Errorf("artifact link token KEK: %w", err)
		}
		s.mu.Lock()
		s.artifactLinkCipher = c
		s.mu.Unlock()
		return nil
	}
}

// shareLinkClientKey is the client a share-link read is charged to: the
// client address as trustedClientIP reads it through trusted proxies,
// with an IPv6 address keyed on its /64 prefix (the usual allocation to
// one network interface) and an IPv4 address keyed as is. A larger IPv6
// allocation still spans many /64 prefixes; the service's limit across all
// clients bounds those.
func shareLinkClientKey(r *http.Request, trusted []*net.IPNet) string {
	key := trustedClientIP(r, trusted)
	ip := net.ParseIP(key)
	if ip == nil || ip.To4() != nil {
		return key
	}
	return ip.Mask(net.CIDRMask(64, 128)).String() + "/64"
}

func getArtifactHTMLCoord(s *Server) *artifacthtml.Coordinator {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.artifactHTMLCoord
}

func deliverHTMLOwnerUserNotice(ctx context.Context, s *Server, p artifacthtml.OwnerNoticePayload) error {
	if s == nil || s.store == nil || p.RecipientRef == "" {
		return artifacthtml.ErrNoticeSuppressed
	}
	owner, err := s.store.GetUser(ctx, p.RecipientRef)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return artifacthtml.ErrNoticeSuppressed
		}
		return err
	}
	if owner == nil || (owner.Status != "" && owner.Status != "active") {
		return artifacthtml.ErrNoticeSuppressed
	}
	projectID := uuid.Nil.String()
	if id, err := uuid.Parse(p.ProjectID); err == nil && id.String() == p.ProjectID {
		projectID = p.ProjectID
	}
	notifKind := store.NotificationKindArtifactReviewSummary
	if !p.IsOwner {
		notifKind = store.NotificationKindArtifactReviewMention
	}
	notif := &store.Notification{
		ID:             uuid.NewString(),
		SubscriptionID: store.CreatorFallbackSubscriptionID,
		AgentID:        uuid.Nil.String(),
		ProjectID:      projectID,
		SubscriberType: store.SubscriberTypeUser,
		SubscriberID:   owner.ID,
		Status:         store.NotificationStatusArtifactReviewSubmitted,
		Kind:           notifKind,
		ResourceType:   store.NotificationResourceArtifact,
		ResourceID:     p.ArtifactID,
		Message:        p.MessageText,
		CreatedAt:      time.Now().UTC(),
	}
	if err := s.store.CreateNotification(ctx, notif); err != nil {
		return err
	}
	if s.events != nil {
		s.events.PublishUserNotification(ctx, notif)
	}
	return nil
}

func deliverHTMLOwnerAgentNotice(ctx context.Context, s *Server, p artifacthtml.OwnerNoticePayload) error {
	if s == nil || s.store == nil || p.RecipientRef == "" {
		return artifacthtml.ErrNoticeSuppressed
	}
	agent, err := s.store.GetAgent(ctx, p.RecipientRef)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return artifacthtml.ErrNoticeSuppressed
		}
		return err
	}
	if agent == nil || !agent.DeletedAt.IsZero() || reincarnationInFlight(agent) {
		return artifacthtml.ErrNoticeSuppressed
	}
	if heldNoticeWithheld(ctx, s.store, s.recordLog(), agent, heldNoticeArtifactReview) {
		return artifacthtml.ErrNoticeSuppressed
	}
	// SEC-4: Only eligible system-suspended owner agents may auto-wake via
	// canAutoWakeActionAsker. Never wake user-suspended or merely mentioned
	// agents.
	if p.IsOwner && s.canAutoWakeActionAsker(ctx, agent) {
		if s.queueAutoWake(agent, artifactNoticeAutoWakeItem(s, p.ArtifactID, agent.ID, p.MessageText, nil, "HTML discussion notice", nil)) {
			return nil
		}
		return errors.New("hub shutting down; could not wake agent")
	}
	if state.Phase(store.EffectiveRestingPhase(agent)) == state.PhaseSuspended {
		return artifacthtml.ErrNoticeSuppressed
	}
	_, storeMsg, err := s.dispatchReviewRequestDismissNotice(ctx, agent, p.MessageText, nil, nil, false)
	if err != nil {
		if storeMsg != nil {
			fctx, fcancel := finalizationContext(ctx)
			_ = s.markFailed(fctx, storeMsg.ID, err.Error())
			fcancel()
		}
		return err
	}
	return nil
}
