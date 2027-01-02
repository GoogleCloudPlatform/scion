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
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/jiraapp"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	trigjira "github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/jira"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

// Jira Cloud webhook ingress limits, audit event names, and cache bounds (§3.4).
const (
	JiraWebhookMaxBodyBytes       int64 = 1 * 1024 * 1024 // 1 MiB
	JiraWebhookVerifiedRatePerSec       = 50.0
	JiraWebhookVerifiedBurst            = 250

	JiraAuditEventRejected            = "trigger.jira.rejected"
	JiraAuditRejectReasonSiteMismatch = "site_mismatch"

	jiraSelfActorCacheTTL         = 60 * time.Second
	jiraSigFailureAuditInterval   = time.Minute
	jiraSiteMismatchAuditInterval = time.Minute
	maxJiraSigFailureAuditIPs     = 4096
)

type jiraSigFailureWindow struct {
	lastAudit  time.Time
	suppressed int
}

// jiraWebhookIngressState holds the per-Server verified token bucket,
// per-IP rate-limited signature-failure audit map, rate-limited site-mismatch
// audit window, 60 s ASA self-actor account-ID cache, and last-delivery
// readiness summary for POST /api/v1/webhooks/jira. Zero value is ready to use.
type jiraWebhookIngressState struct {
	mu sync.Mutex

	bucketInit      bool
	bucketTokens    float64
	bucketLastCheck time.Time
	bucketRate      float64
	bucketBurst     int

	sigFailureAuditByIP map[string]jiraSigFailureWindow

	lastSiteMismatchAudit    time.Time
	suppressedSiteMismatches int

	selfActors          map[string]struct{}
	selfActorsExpiresAt time.Time
	selfActorsValid     bool
	selfActorsGen       uint64

	lastDeliveryAt     *time.Time
	lastDeliveryResult string

	nowFn       func() time.Time
	auditLogger *slog.Logger
}

func (st *jiraWebhookIngressState) now() time.Time {
	st.mu.Lock()
	fn := st.nowFn
	st.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return timeNow()
}

func (st *jiraWebhookIngressState) auditLog() *slog.Logger {
	st.mu.Lock()
	l := st.auditLogger
	st.mu.Unlock()
	if l != nil {
		return l
	}
	return logging.Subsystem("hub.audit")
}

func (st *jiraWebhookIngressState) allowVerified(now time.Time) bool {
	st.mu.Lock()
	defer st.mu.Unlock()

	rate := st.bucketRate
	if rate <= 0 {
		rate = JiraWebhookVerifiedRatePerSec
	}
	burst := st.bucketBurst
	if burst == 0 {
		burst = JiraWebhookVerifiedBurst
	}
	if burst < 0 {
		return false
	}

	if !st.bucketInit {
		st.bucketInit = true
		st.bucketTokens = float64(burst) - 1
		st.bucketLastCheck = now
		return true
	}

	elapsed := now.Sub(st.bucketLastCheck).Seconds()
	if elapsed > 0 {
		st.bucketTokens += elapsed * rate
		if st.bucketTokens > float64(burst) {
			st.bucketTokens = float64(burst)
		}
		st.bucketLastCheck = now
	}
	if st.bucketTokens >= 1 {
		st.bucketTokens--
		return true
	}
	return false
}

func (st *jiraWebhookIngressState) recordSignatureFailureAudit(ctx context.Context, now time.Time, sourceIP, reason string) {
	reason = trigger.NormalizeSignatureFailureReason(reason)
	if reason == "" {
		reason = trigger.SignatureFailureReasonMismatch
	}
	ipKey := strings.TrimSpace(sourceIP)
	if ipKey == "" {
		ipKey = "unknown"
	}

	st.mu.Lock()
	if st.sigFailureAuditByIP == nil {
		st.sigFailureAuditByIP = make(map[string]jiraSigFailureWindow)
	}
	if win, ok := st.sigFailureAuditByIP[ipKey]; ok && !win.lastAudit.IsZero() && now.Sub(win.lastAudit) < jiraSigFailureAuditInterval {
		win.suppressed++
		st.sigFailureAuditByIP[ipKey] = win
		st.mu.Unlock()
		return
	}
	if len(st.sigFailureAuditByIP) >= maxJiraSigFailureAuditIPs {
		var oldestKey string
		var oldestTime time.Time
		hasOldest := false
		for k, w := range st.sigFailureAuditByIP {
			if now.Sub(w.lastAudit) >= jiraSigFailureAuditInterval {
				delete(st.sigFailureAuditByIP, k)
				continue
			}
			if !hasOldest || w.lastAudit.Before(oldestTime) {
				oldestKey = k
				oldestTime = w.lastAudit
				hasOldest = true
			}
		}
		if len(st.sigFailureAuditByIP) >= maxJiraSigFailureAuditIPs && hasOldest {
			delete(st.sigFailureAuditByIP, oldestKey)
		}
	}
	suppressed := st.sigFailureAuditByIP[ipKey].suppressed
	st.sigFailureAuditByIP[ipKey] = jiraSigFailureWindow{lastAudit: now}
	l := st.auditLogger
	st.mu.Unlock()

	if l == nil {
		l = logging.Subsystem("hub.audit")
	}
	attrs := []slog.Attr{
		slog.String("event_type", trigger.AuditEventSignatureFailed),
		slog.String("source_kind", store.TriggerSourceKindJira),
		slog.String("reason", reason),
		slog.String("source_ip", ipKey),
	}
	if suppressed > 0 {
		attrs = append(attrs, slog.Int("suppressed_count", suppressed))
	}
	if reqID := logging.RequestIDFromContext(ctx); reqID != "" {
		attrs = append(attrs, slog.String(logging.AttrRequestID, reqID))
	}
	l.LogAttrs(ctx, slog.LevelWarn, trigger.AuditEventSignatureFailed, attrs...)
}

func (st *jiraWebhookIngressState) recordSiteMismatchAudit(ctx context.Context, now time.Time, missingIssueSelf bool) {
	st.mu.Lock()
	if !st.lastSiteMismatchAudit.IsZero() && now.Sub(st.lastSiteMismatchAudit) < jiraSiteMismatchAuditInterval {
		st.suppressedSiteMismatches++
		st.mu.Unlock()
		return
	}
	suppressed := st.suppressedSiteMismatches
	st.suppressedSiteMismatches = 0
	st.lastSiteMismatchAudit = now
	l := st.auditLogger
	st.mu.Unlock()

	if l == nil {
		l = logging.Subsystem("hub.audit")
	}
	detail := "issue.self host does not match configured Jira Cloud site"
	if missingIssueSelf {
		detail = "missing or non-https issue.self reported as site_mismatch"
	}
	attrs := []slog.Attr{
		slog.String("event_type", JiraAuditEventRejected),
		slog.String("source_kind", store.TriggerSourceKindJira),
		slog.String("reason", JiraAuditRejectReasonSiteMismatch),
		slog.String("detail", detail),
	}
	if suppressed > 0 {
		attrs = append(attrs, slog.Int("suppressed_count", suppressed))
	}
	if reqID := logging.RequestIDFromContext(ctx); reqID != "" {
		attrs = append(attrs, slog.String(logging.AttrRequestID, reqID))
	}
	l.LogAttrs(ctx, slog.LevelWarn, JiraAuditEventRejected, attrs...)
}

func (st *jiraWebhookIngressState) recordReceiptAudit(ctx context.Context, rec source.ReceiptAuditRecord) {
	l := st.auditLog()
	attrs := []slog.Attr{
		slog.String("event_type", trigger.AuditEventReceived),
		slog.String("source_kind", store.TriggerSourceKindJira),
		slog.String("delivery", rec.Delivery),
		slog.String("event", rec.Event),
		slog.Int("payload_bytes", rec.PayloadBytes),
		slog.String("result", rec.Result),
	}
	if rec.Action != "" {
		attrs = append(attrs, slog.String("action", rec.Action))
	}
	if rec.InstallationID != "" {
		attrs = append(attrs, slog.String("cloud_id", rec.InstallationID))
	}
	if rec.Resource != "" {
		attrs = append(attrs, slog.String("jira_project", rec.Resource))
	}
	if len(rec.ProjectIDs) > 0 {
		attrs = append(attrs, slog.Any("project_ids", rec.ProjectIDs))
	}
	if len(rec.Events) > 0 {
		attrs = append(attrs, slog.Any("events", rec.Events))
	}
	if len(rec.SkippedProjects) > 0 {
		attrs = append(attrs, slog.Any("skipped_projects", rec.SkippedProjects))
	}
	if reqID := logging.RequestIDFromContext(ctx); reqID != "" {
		attrs = append(attrs, slog.String(logging.AttrRequestID, reqID))
	}
	l.LogAttrs(ctx, slog.LevelInfo, trigger.AuditEventReceived, attrs...)
}

func (st *jiraWebhookIngressState) recordLastDelivery(now time.Time, result string) {
	t := now.UTC()
	st.mu.Lock()
	st.lastDeliveryAt = &t
	st.lastDeliveryResult = result
	st.mu.Unlock()
}

func (st *jiraWebhookIngressState) lastDelivery() (*time.Time, string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.lastDeliveryAt == nil {
		return nil, ""
	}
	t := *st.lastDeliveryAt
	return &t, st.lastDeliveryResult
}

func (st *jiraWebhookIngressState) invalidateSelfActors() {
	st.mu.Lock()
	st.selfActorsGen++
	st.selfActorsValid = false
	st.selfActors = nil
	st.selfActorsExpiresAt = time.Time{}
	st.mu.Unlock()
}

// invalidateJiraSelfActorCache clears the cached pool Atlassian service account
// account-ID set used by the webhook self-actor loop guard. Called after every
// ASA pool write (create, update, delete, force delete).
func (s *Server) invalidateJiraSelfActorCache() {
	if s == nil {
		return
	}
	s.jiraWebhookIngress.invalidateSelfActors()
}

func (s *Server) jiraSelfActorAccountIDs(ctx context.Context) (map[string]struct{}, error) {
	if s == nil || s.store == nil {
		return nil, source.ErrUnavailable
	}
	now := s.jiraWebhookIngress.now().UTC()
	s.jiraWebhookIngress.mu.Lock()
	if s.jiraWebhookIngress.selfActorsValid && now.Before(s.jiraWebhookIngress.selfActorsExpiresAt) {
		cached := s.jiraWebhookIngress.selfActors
		s.jiraWebhookIngress.mu.Unlock()
		return cached, nil
	}
	gen := s.jiraWebhookIngress.selfActorsGen
	s.jiraWebhookIngress.mu.Unlock()

	accounts, err := s.store.ListJiraServiceAccounts(ctx)
	if err != nil {
		return nil, err
	}
	set := make(map[string]struct{}, len(accounts))
	for _, sa := range accounts {
		if id := strings.TrimSpace(sa.AccountID); id != "" {
			set[id] = struct{}{}
		}
	}

	s.jiraWebhookIngress.mu.Lock()
	if s.jiraWebhookIngress.selfActorsGen == gen {
		s.jiraWebhookIngress.selfActors = set
		s.jiraWebhookIngress.selfActorsExpiresAt = now.Add(jiraSelfActorCacheTTL)
		s.jiraWebhookIngress.selfActorsValid = true
	}
	s.jiraWebhookIngress.mu.Unlock()
	return set, nil
}

func (s *Server) jiraWebhookSecretSet(ctx context.Context) (trigjira.SecretSet, error) {
	cur, err := s.loadJiraHubSecret(ctx, JiraSecretWebhookSecret)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return trigjira.SecretSet{}, trigjira.ErrSecretNotConfigured
		}
		return trigjira.SecretSet{}, err
	}
	if cur == "" {
		return trigjira.SecretSet{}, trigjira.ErrSecretNotConfigured
	}

	set := trigjira.SecretSet{Current: cur}
	prevExp, hasPrev, prevMetaErr := s.jiraPreviousSecretExpiryRaw(ctx)
	if prevMetaErr != nil {
		return trigjira.SecretSet{}, prevMetaErr
	}
	now := s.jiraWebhookIngress.now().UTC()
	if hasPrev && !prevExp.IsZero() && now.Before(prevExp) {
		prev, prevErr := s.loadJiraHubSecret(ctx, JiraSecretWebhookSecretPrevious)
		if prevErr != nil && !errors.Is(prevErr, store.ErrNotFound) {
			return trigjira.SecretSet{}, prevErr
		}
		if prevErr == nil && prev != "" {
			set.Previous = prev
			set.PreviousExpiresAt = prevExp
		}
	}
	return set, nil
}

// jiraPreviousSecretExpiryRaw parses the expiry timestamp on
// JIRA_WEBHOOK_SECRET_PREVIOUS without comparing against s.jiraNow() so
// trigjira.VerifySignature evaluates expiry using the delivery's own clock.
// Transient backend/store errors are returned so callers answer 500 (retryable)
// instead of falsely dropping a valid previous-secret delivery.
func (s *Server) jiraPreviousSecretExpiryRaw(ctx context.Context) (time.Time, bool, error) {
	var desc string
	if s.secretBackend != nil {
		meta, err := s.secretBackend.GetMeta(ctx, JiraSecretWebhookSecretPrevious, store.ScopeHub, s.hubID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return time.Time{}, false, nil
			}
			return time.Time{}, false, err
		}
		if meta == nil || meta.SecretType != store.SecretTypeInternal {
			return time.Time{}, false, nil
		}
		desc = meta.Description
	} else if s.store != nil {
		sec, err := s.store.GetSecret(ctx, JiraSecretWebhookSecretPrevious, store.ScopeHub, s.hubID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return time.Time{}, false, nil
			}
			return time.Time{}, false, err
		}
		if sec == nil || sec.SecretType != store.SecretTypeInternal {
			return time.Time{}, false, nil
		}
		desc = sec.Description
	} else {
		return time.Time{}, false, nil
	}
	exp, ok := parseJiraPreviousSecretExpiresAt(desc)
	return exp, ok, nil
}

type jiraRouteLimiter struct {
	st *jiraWebhookIngressState
}

func (l jiraRouteLimiter) Allow(now time.Time) bool {
	return l.st.allowVerified(now)
}

type jiraRouteAudit struct {
	st       *jiraWebhookIngressState
	sourceIP string
}

func (a jiraRouteAudit) RecordReceipt(ctx context.Context, rec source.ReceiptAuditRecord) {
	a.st.recordLastDelivery(a.st.now(), rec.Result)
	a.st.recordReceiptAudit(ctx, rec)
}

func (a jiraRouteAudit) RecordSignatureFailure(ctx context.Context, now time.Time, reason string) {
	a.st.recordSignatureFailureAudit(ctx, now, a.sourceIP, reason)
}

func (a jiraRouteAudit) RecordTargetMismatch(ctx context.Context, now time.Time) {
	a.st.recordSiteMismatchAudit(ctx, now, false)
}

func (a jiraRouteAudit) RecordSelfIgnored(_ context.Context) {
	a.st.recordLastDelivery(a.st.now(), "ignored_self")
}

// jiraWebhookRequestState holds per-delivery routing metadata shared between
// the Jira normalizer and installation resolver within one ServeHTTP call.
type jiraWebhookRequestState struct {
	jiraProjectID          string
	jiraProjectKey         string
	projectNeedsResolution bool
	resolvedJiraProjectID  string
}

type jiraSourceNormalizer struct {
	srv      *Server
	cfg      JiraServerConfig
	reqState *jiraWebhookRequestState
}

var (
	_ source.Normalizer           = (*jiraSourceNormalizer)(nil)
	_ source.FinalizingNormalizer = (*jiraSourceNormalizer)(nil)
)

func (n *jiraSourceNormalizer) Normalize(ctx context.Context, d source.Delivery, payload any, _ source.Target) (source.Event, error) {
	raw, ok := payload.([]byte)
	if !ok {
		return source.Event{}, trigjira.ErrUnsupportedPayload
	}
	now := d.ReceivedAt
	if now.IsZero() {
		now = n.srv.jiraWebhookIngress.now().UTC()
	}
	retry := ""
	if d.Headers != nil {
		retry = d.Headers[trigjira.HeaderWebhookRetry]
	}

	res, err := trigjira.Normalize(raw, trigjira.Options{
		Now:              now,
		ExpectedSiteHost: n.cfg.SiteURL,
		CloudID:          n.cfg.CloudID,
		DeliveryID:       d.ID,
		Retry:            retry,
		Headers:          d.Headers,
	})
	if err != nil {
		return source.Event{}, err
	}

	if !res.Handled {
		// res.Event.SourceID is guaranteed empty by trigjira.Normalize for every
		// !Handled result, so RouteDeps.ServeHTTP short-circuits at step 4 with
		// HTTP 202 skipped without touching the DB.
		switch res.IgnoredReason {
		case trigjira.IgnoreReasonSiteMismatch:
			n.srv.jiraWebhookIngress.recordSiteMismatchAudit(ctx, now, res.SiteHost == "")
			return res.Event, trigjira.ErrSiteMismatch
		case trigjira.IgnoreReasonUnsupportedEvent:
			return res.Event, trigjira.ErrUnsupportedEvent
		default:
			return res.Event, source.ErrSkip{Reason: res.IgnoredReason}
		}
	}

	n.reqState.jiraProjectID = res.JiraProjectID
	n.reqState.jiraProjectKey = res.JiraProjectKey
	n.reqState.projectNeedsResolution = res.ProjectIDNeedsResolution
	return res.Event, nil
}

func (n *jiraSourceNormalizer) Finalize(_ context.Context, _ source.Delivery, _ any, ev source.Event) (source.Event, error) {
	if n.reqState.projectNeedsResolution && n.reqState.resolvedJiraProjectID != "" {
		if ev.Attributes == nil {
			ev.Attributes = make(map[string]string)
		}
		if strings.TrimSpace(ev.Attributes["project_id"]) == "" {
			ev.Attributes["project_id"] = n.reqState.resolvedJiraProjectID
		}
	}
	return ev, nil
}

type jiraInstallationResolver struct {
	srv      *Server
	cfg      JiraServerConfig
	reqState *jiraWebhookRequestState
}

var _ source.InstallationResolver = (*jiraInstallationResolver)(nil)

func (r *jiraInstallationResolver) OnLifecycle(_ context.Context, _ source.Delivery, _ any) (bool, error) {
	return false, nil
}

func (r *jiraInstallationResolver) Installation(ctx context.Context, _ source.Delivery, _ any) (source.Installation, error) {
	cloudID := strings.TrimSpace(r.cfg.CloudID)
	if cloudID == "" {
		return source.Installation{}, source.ErrInstallationNotFound
	}
	// Warm/refresh the self-actor cache before IsSelf runs so a transient
	// ASA-pool store error surfaces as a retryable 500 here rather than
	// falling through to IsSelf's fail-closed 202 ignored/self.
	if _, err := r.srv.jiraSelfActorAccountIDs(ctx); err != nil {
		return source.Installation{}, fmt.Errorf("load jira self-actor pool: %w", err)
	}
	return source.Installation{
		ID:     cloudID,
		Active: true,
	}, nil
}

func (r *jiraInstallationResolver) Targets(ctx context.Context, inst source.Installation, _ any) ([]source.Target, error) {
	if r.srv == nil || r.srv.store == nil {
		return nil, fmt.Errorf("%w: trigger store is not available", source.ErrUnavailable)
	}
	currentCloudID := strings.TrimSpace(inst.ID)
	if currentCloudID == "" {
		return nil, nil
	}

	var bindings []store.JiraProjectBinding
	if r.reqState.projectNeedsResolution {
		key := strings.TrimSpace(r.reqState.jiraProjectKey)
		if key == "" {
			return nil, nil
		}
		allCloudBindings, err := r.srv.store.ListJiraProjectBindingsByCloud(ctx, currentCloudID)
		if err != nil {
			return nil, err
		}
		for _, b := range allCloudBindings {
			if strings.EqualFold(strings.TrimSpace(b.JiraProjectKey), key) {
				bindings = append(bindings, b)
			}
		}
	} else {
		jiraProjectID := strings.TrimSpace(r.reqState.jiraProjectID)
		if jiraProjectID == "" {
			return nil, nil
		}
		var err error
		bindings, err = r.srv.store.ListJiraProjectBindingsForJiraProject(ctx, currentCloudID, jiraProjectID)
		if err != nil {
			return nil, err
		}
	}

	if len(bindings) == 0 {
		return nil, nil
	}

	seenProjects := make(map[string]struct{}, len(bindings))
	asaCache := make(map[string]*store.JiraServiceAccount)
	var targets []source.Target

	for _, b := range bindings {
		if _, dup := seenProjects[b.ProjectID]; dup {
			continue
		}

		link, err := r.srv.store.GetJiraProjectLink(ctx, b.ProjectID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			return nil, err
		}
		if link == nil {
			continue
		}

		asa, cached := asaCache[link.ServiceAccountID]
		if !cached {
			asa, err = r.srv.store.GetJiraServiceAccount(ctx, link.ServiceAccountID)
			if err != nil {
				if errors.Is(err, store.ErrNotFound) {
					asaCache[link.ServiceAccountID] = nil
					continue
				}
				return nil, err
			}
			asaCache[link.ServiceAccountID] = asa
		}
		if !isJiraBindingEligibleForTriggers(b, link, asa, currentCloudID) {
			continue
		}
		seenProjects[b.ProjectID] = struct{}{}

		if r.reqState.resolvedJiraProjectID == "" && b.JiraProjectID != "" {
			r.reqState.resolvedJiraProjectID = b.JiraProjectID
		}
		targets = append(targets, source.Target{
			ProjectID:      b.ProjectID,
			InstallationID: currentCloudID,
			Resource:       b.JiraProjectKey,
		})
	}

	sort.Slice(targets, func(i, j int) bool {
		return targets[i].ProjectID < targets[j].ProjectID
	})
	return targets, nil
}

func (s *Server) jiraSourceRouteDeps(r *http.Request, cfg JiraServerConfig) source.RouteDeps {
	reqState := &jiraWebhookRequestState{}
	sourceIP := ""
	if r != nil {
		sourceIP = trustedClientIP(r, s.clientIPTrustedNets)
	}
	return source.RouteDeps{
		Kind: store.TriggerSourceKindJira,
		Verifier: &trigjira.WireVerifier{
			SecretsFn: s.jiraWebhookSecretSet,
			Now:       s.jiraWebhookIngress.now,
		},
		Resolver: &jiraInstallationResolver{
			srv:      s,
			cfg:      cfg,
			reqState: reqState,
		},
		Normalizer: &jiraSourceNormalizer{
			srv:      s,
			cfg:      cfg,
			reqState: reqState,
		},
		Actor: &trigjira.ActorIdentity{
			Resolve: s.jiraSelfActorAccountIDs,
		},
		Sink:    &triggerSourceEventSink{srv: s, now: s.jiraWebhookIngress.now},
		Limiter: jiraRouteLimiter{st: &s.jiraWebhookIngress},
		Audit:   jiraRouteAudit{st: &s.jiraWebhookIngress, sourceIP: sourceIP},
		Metrics: serverTriggerMetrics{srv: s},
		MaxBody: JiraWebhookMaxBodyBytes,
		Now:     s.jiraWebhookIngress.now,
		ContentEnabled: func(context.Context) bool {
			return s.jiraTriggersEnabled()
		},
		OnSecretNotConfigured: func() {
			s.jiraWebhookNoSecretWarnOnce.Do(func() {
				slog.Warn("Jira webhook received but no webhook secret is configured; rejecting")
			})
		},
		SecretNotConfiguredMessage: "Jira webhook is not configured",
		PersistErrorMessage:        "failed to persist jira trigger event",
		WriteError: func(w http.ResponseWriter, status int, code, message string) {
			writeError(w, status, code, message, nil)
		},
	}
}

// handleJiraWebhook handles POST /api/v1/webhooks/jira.
// SECURITY-GATE: webhook signature — unauthenticated route gated by
// hub.jira_integration; RouteDeps.ServeHTTP verifies the webhook secret and
// HMAC-SHA256 signature via trigjira.WireVerifier before parsing or routing.
func (s *Server) handleJiraWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed", nil)
		return
	}

	ctx := r.Context()
	cfg, _, cfgErr := s.authoritativeJiraConfigWithRevision(ctx)
	if cfgErr != nil {
		slog.WarnContext(ctx, "Jira webhook rejected due to transient site config lookup failure", "error", cfgErr)
		serverTriggerMetrics{srv: s}.RecordDelivery(store.TriggerSourceKindJira, "error")
		writeError(w, http.StatusInternalServerError, "internal_error", "internal server error", nil)
		return
	}
	if strings.TrimSpace(cfg.SiteURL) == "" ||
		strings.TrimSpace(cfg.CloudID) == "" ||
		!cfg.WebhooksEnabled {
		serverTriggerMetrics{srv: s}.RecordDelivery(store.TriggerSourceKindJira, "error")
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Jira webhook is not configured", nil)
		return
	}
	hasSecret, secErr := s.hasStoredJiraSecretChecked(ctx, JiraSecretWebhookSecret)
	if secErr != nil {
		slog.WarnContext(ctx, "Jira webhook rejected due to transient secret lookup failure", "error", secErr)
		serverTriggerMetrics{srv: s}.RecordDelivery(store.TriggerSourceKindJira, "error")
		writeError(w, http.StatusInternalServerError, "internal_error", "internal server error", nil)
		return
	}
	if !hasSecret {
		s.jiraWebhookNoSecretWarnOnce.Do(func() {
			slog.Warn("Jira webhook received but no webhook secret is configured; rejecting")
		})
		serverTriggerMetrics{srv: s}.RecordDelivery(store.TriggerSourceKindJira, "error")
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Jira webhook is not configured", nil)
		return
	}

	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || !strings.EqualFold(mediaType, "application/json") {
		serverTriggerMetrics{srv: s}.RecordDelivery(store.TriggerSourceKindJira, "error")
		writeError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json", nil)
		return
	}

	s.jiraSourceRouteDeps(r, cfg).ServeHTTP(w, r)
}

func newJiraPresetProvider() *TriggerSourcePresetProvider {
	return &TriggerSourcePresetProvider{
		Catalog:       &trigjira.PresetCatalog{},
		Compile:       compileJiraTriggerPreset,
		ResolveFields: resolveJiraTriggerPresetFields,
	}
}

func newJiraTesterProvider() *TriggerSourceTesterProvider {
	return &TriggerSourceTesterProvider{
		Tester:          trigjira.JiraTester{},
		ResolveInstance: resolveJiraSimulateInstance,
		MapError:        mapJiraSimulateError,
	}
}

// resolveJiraSimulateInstance resolves a read-only source.Instance for dry-run
// Jira synthetic simulate using real project state (never defaulting SiteHost
// to acme.atlassian.net). Site/link/ASA/binding readiness is checked before
// comparing non-empty sourceID against currentCloudID so unlinked projects
// return content-free 409 jira_not_linked without disclosing hub site config.
func resolveJiraSimulateInstance(
	ctx context.Context,
	srv *Server,
	roStore store.Store,
	projectID, sourceID string,
) (source.Instance, *TriggerSourceSimulateError, error) {
	if srv == nil || !srv.jiraTriggersEnabled() {
		return source.Instance{}, &TriggerSourceSimulateError{
			Status:  http.StatusBadRequest,
			Code:    ErrCodeExperimentDisabled,
			Message: "Jira triggers require the hub.jira_triggers experiment to be enabled",
		}, nil
	}
	if roStore == nil || strings.TrimSpace(projectID) == "" {
		return source.Instance{}, &TriggerSourceSimulateError{
			Status:  http.StatusConflict,
			Code:    ErrCodeJiraNotLinked,
			Message: "project does not have an active Jira project link",
		}, nil
	}

	cfg, _, err := srv.authoritativeJiraConfigWithRevision(ctx)
	if err != nil {
		return source.Instance{}, nil, err
	}
	currentCloudID := strings.TrimSpace(cfg.CloudID)
	siteURL := strings.TrimSpace(cfg.SiteURL)
	if currentCloudID == "" || siteURL == "" {
		return source.Instance{}, &TriggerSourceSimulateError{
			Status:  http.StatusConflict,
			Code:    ErrCodeJiraNotLinked,
			Message: "Jira Cloud site is not configured",
		}, nil
	}

	link, err := roStore.GetJiraProjectLink(ctx, projectID)
	if err != nil {
		if ctx.Err() != nil {
			return source.Instance{}, nil, ctx.Err()
		}
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			return source.Instance{}, &TriggerSourceSimulateError{
				Status:  http.StatusConflict,
				Code:    ErrCodeJiraNotLinked,
				Message: "project does not have an active Jira project link",
			}, nil
		}
		return source.Instance{}, nil, err
	}
	if link == nil {
		return source.Instance{}, &TriggerSourceSimulateError{
			Status:  http.StatusConflict,
			Code:    ErrCodeJiraNotLinked,
			Message: "project does not have an active Jira project link",
		}, nil
	}

	asa, err := roStore.GetJiraServiceAccount(ctx, link.ServiceAccountID)
	if err != nil {
		if ctx.Err() != nil {
			return source.Instance{}, nil, ctx.Err()
		}
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			return source.Instance{}, &TriggerSourceSimulateError{
				Status:  http.StatusConflict,
				Code:    ErrCodeJiraNotLinked,
				Message: "project's assigned Atlassian service account is not available",
			}, nil
		}
		return source.Instance{}, nil, err
	}
	if asa == nil || asa.Status.State != store.JiraASAStateOK {
		return source.Instance{}, &TriggerSourceSimulateError{
			Status:  http.StatusConflict,
			Code:    ErrCodeJiraNotLinked,
			Message: "project's assigned Atlassian service account is not in ok state",
		}, nil
	}

	bindings, err := roStore.ListJiraProjectBindings(ctx, projectID)
	if err != nil {
		if ctx.Err() != nil {
			return source.Instance{}, nil, ctx.Err()
		}
		return source.Instance{}, nil, err
	}
	hasOKBinding := false
	for _, b := range bindings {
		if jiraapp.DeriveBindingState(b, link.ServiceAccountID, currentCloudID) == jiraapp.DerivedBindingStateOK {
			hasOKBinding = true
			break
		}
	}
	if !hasOKBinding {
		return source.Instance{}, &TriggerSourceSimulateError{
			Status:  http.StatusConflict,
			Code:    ErrCodeJiraNotLinked,
			Message: "project has no verified Jira project binding for the current site",
		}, nil
	}

	if trimmedID := strings.TrimSpace(sourceID); trimmedID != "" && trimmedID != currentCloudID {
		return source.Instance{}, &TriggerSourceSimulateError{
			Status:  http.StatusBadRequest,
			Code:    ErrCodeValidationError,
			Message: "source.id must be empty or match the project's configured Jira site",
			Field:   "source.id",
		}, nil
	}

	return source.Instance{
		ProjectID:    projectID,
		Kind:         store.TriggerSourceKindJira,
		ID:           currentCloudID,
		MaxBodyBytes: trigger.MaxPayloadBytes,
		Config: trigjira.TesterConfig{
			SiteHost: siteURL,
			CloudID:  currentCloudID,
		},
	}, nil, nil
}

// mapJiraSimulateError classifies JiraTester.Synthesize errors into fixed,
// content-free HTTP errors (never echoing err.Error(), sample names, or
// untrusted payload fragments).
func mapJiraSimulateError(err error) *TriggerSourceSimulateError {
	switch {
	case errors.Is(err, trigjira.ErrPayloadTooLarge):
		return &TriggerSourceSimulateError{
			Status:  http.StatusRequestEntityTooLarge,
			Code:    ErrCodeInvalidRequest,
			Message: fmt.Sprintf("payload exceeds maximum size of %d bytes", trigger.MaxPayloadBytes),
		}
	case errors.Is(err, trigjira.ErrUnknownSample):
		return &TriggerSourceSimulateError{
			Status:  http.StatusBadRequest,
			Code:    ErrCodeValidationError,
			Message: "unknown sample for Jira source",
			Field:   "sample",
		}
	case errors.Is(err, trigjira.ErrInvalidPayload):
		return &TriggerSourceSimulateError{
			Status:  http.StatusBadRequest,
			Code:    "invalid_payload",
			Message: "payload must be a valid JSON object",
		}
	case errors.Is(err, trigjira.ErrMissingWebhookEvent):
		return &TriggerSourceSimulateError{
			Status:  http.StatusBadRequest,
			Code:    ErrCodeValidationError,
			Message: "payload is missing required webhookEvent field",
			Field:   "payload",
		}
	case errors.Is(err, trigjira.ErrMissingTimestamp):
		return &TriggerSourceSimulateError{
			Status:  http.StatusBadRequest,
			Code:    ErrCodeValidationError,
			Message: "payload is missing a valid millisecond timestamp",
			Field:   "payload",
		}
	case errors.Is(err, trigjira.ErrStaleTimestamp):
		return &TriggerSourceSimulateError{
			Status:  http.StatusBadRequest,
			Code:    ErrCodeValidationError,
			Message: "payload timestamp is outside the allowed freshness window",
			Field:   "payload",
		}
	case errors.Is(err, trigjira.ErrMissingIssueID), errors.Is(err, trigjira.ErrInvalidIssueID):
		return &TriggerSourceSimulateError{
			Status:  http.StatusBadRequest,
			Code:    ErrCodeValidationError,
			Message: "payload is missing a valid issue.id",
			Field:   "payload",
		}
	case errors.Is(err, trigjira.ErrSiteMismatch):
		return &TriggerSourceSimulateError{
			Status:  http.StatusBadRequest,
			Code:    ErrCodeValidationError,
			Message: "payload issue.self host does not match the configured Jira Cloud site",
			Field:   "payload",
		}
	case errors.Is(err, trigjira.ErrUnsupportedEvent):
		return &TriggerSourceSimulateError{
			Status:  http.StatusBadRequest,
			Code:    ErrCodeValidationError,
			Message: "payload webhookEvent is not a supported Jira trigger event",
			Field:   "payload",
		}
	case errors.Is(err, trigjira.ErrAttributesCeilingExceeded):
		return &TriggerSourceSimulateError{
			Status:  http.StatusBadRequest,
			Code:    ErrCodeValidationError,
			Message: "normalized Jira event attributes exceed maximum size",
			Field:   "payload",
		}
	case errors.Is(err, trigjira.ErrListsCeilingExceeded):
		return &TriggerSourceSimulateError{
			Status:  http.StatusBadRequest,
			Code:    ErrCodeValidationError,
			Message: "normalized Jira event lists exceed maximum size",
			Field:   "payload",
		}
	case errors.Is(err, trigjira.ErrPayloadCeilingExceeded):
		return &TriggerSourceSimulateError{
			Status:  http.StatusBadRequest,
			Code:    ErrCodeValidationError,
			Message: "projected Jira event payload exceeds maximum size",
			Field:   "payload",
		}
	default:
		return &TriggerSourceSimulateError{
			Status:  http.StatusBadRequest,
			Code:    ErrCodeValidationError,
			Message: "failed to synthesize Jira trigger event",
		}
	}
}

func compileJiraTriggerPreset(presetID string, fields map[string]any) (any, *TriggerPresetCompileError) {
	compiled, err := trigjira.CompilePreset(trigjira.CompilePresetRequest{
		Preset: presetID,
		Fields: fields,
	})
	if err != nil {
		var cErr *trigjira.PresetCompileError
		if errors.As(err, &cErr) {
			fieldErrs := make([]TriggerPresetFieldError, len(cErr.Fields))
			for i, f := range cErr.Fields {
				fieldErrs[i] = TriggerPresetFieldError{
					Field:   f.Field,
					Code:    f.Code,
					Message: f.Message,
				}
			}
			return nil, &TriggerPresetCompileError{
				Message: cErr.Message,
				Fields:  fieldErrs,
			}
		}
		return nil, &TriggerPresetCompileError{
			Message: "preset compilation failed",
		}
	}
	return compiled, nil
}

// resolveJiraTriggerPresetFields resolves project-scoped defaults for Jira
// presets before pure compilation. For jira.asa_mentioned, when account_id is
// omitted and projectID is provided, it resolves the project's linked
// Atlassian service account ID without mutating the caller's fields map.
func resolveJiraTriggerPresetFields(
	ctx context.Context,
	srv *Server,
	projectID, presetID string,
	fields map[string]any,
) (map[string]any, *TriggerPresetCompileError, error) {
	if presetID != trigjira.PresetASAMentioned || projectID == "" {
		return fields, nil, nil
	}
	if fields != nil {
		if raw, exists := fields["account_id"]; exists && raw != nil {
			if s, isStr := raw.(string); !isStr || strings.TrimSpace(s) != "" {
				return fields, nil, nil
			}
		}
	}
	accountErr := func(code, msg string) (map[string]any, *TriggerPresetCompileError, error) {
		return nil, &TriggerPresetCompileError{
			Message: "preset field validation failed",
			Fields:  []TriggerPresetFieldError{{Field: "account_id", Code: code, Message: msg}},
		}, nil
	}
	const (
		notLinkedMsg   = "project does not have a linked Atlassian service account"
		unavailableMsg = "project's assigned Atlassian service account is unavailable"
	)
	if srv == nil || srv.store == nil {
		return accountErr("jira_not_linked", notLinkedMsg)
	}

	// Only infrastructure failures are returned as errors (5xx); a missing
	// link or service account is a business state reported as a 400.
	link, err := srv.store.GetJiraProjectLink(ctx, projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return accountErr("jira_not_linked", notLinkedMsg)
		}
		return nil, nil, fmt.Errorf("resolve jira project link: %w", err)
	}
	if link == nil {
		return accountErr("jira_not_linked", notLinkedMsg)
	}
	asa, err := srv.store.GetJiraServiceAccount(ctx, link.ServiceAccountID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return accountErr("jira_asa_unavailable", unavailableMsg)
		}
		return nil, nil, fmt.Errorf("resolve jira service account: %w", err)
	}
	if asa == nil || strings.TrimSpace(asa.AccountID) == "" {
		return accountErr("jira_asa_unavailable", unavailableMsg)
	}

	resolved := make(map[string]any, len(fields)+1)
	for k, v := range fields {
		resolved[k] = v
	}
	resolved["account_id"] = strings.TrimSpace(asa.AccountID)
	return resolved, nil, nil
}

// collectJiraStaleMentionWarnings performs a strictly read-only scan of the
// project's Jira triggers to surface warnings when any jira.asa_mentioned
// trigger still targets an account_id different from the project's currently
// assigned Atlassian service account. Triggers are never rewritten.
func (s *Server) collectJiraStaleMentionWarnings(ctx context.Context, projectID string, link *store.JiraProjectLink) []string {
	if s == nil || s.store == nil || link == nil {
		return nil
	}
	asa, err := s.store.GetJiraServiceAccount(ctx, link.ServiceAccountID)
	if err != nil || asa == nil {
		return nil
	}
	currentAccountID := strings.TrimSpace(asa.AccountID)
	if currentAccountID == "" {
		return nil
	}

	var warnings []string
	cursor := ""
	for page := 0; page < 10; page++ {
		res, lErr := s.store.ListTriggers(ctx, store.TriggerFilter{
			ProjectID:  projectID,
			SourceKind: store.TriggerSourceKindJira,
		}, store.ListOptions{
			Limit:  200,
			Cursor: cursor,
		})
		if lErr != nil || res == nil {
			break
		}
		for _, tr := range res.Items {
			if strings.TrimSpace(tr.MatchForm) == "" {
				continue
			}
			var form struct {
				Preset string         `json:"preset"`
				Fields map[string]any `json:"fields"`
			}
			if err := json.Unmarshal([]byte(tr.MatchForm), &form); err != nil {
				continue
			}
			if form.Preset != trigjira.PresetASAMentioned {
				continue
			}
			recorded, _ := form.Fields["account_id"].(string)
			recorded = strings.TrimSpace(recorded)
			if recorded != "" && recorded != currentAccountID {
				label := strings.TrimSpace(tr.Name)
				if label == "" {
					label = tr.ID
				}
				warnings = append(warnings, fmt.Sprintf(
					"trigger %q uses preset %s with a previous Atlassian service account; recompile preset to match the current assigned Atlassian service account",
					label, trigjira.PresetASAMentioned,
				))
			}
		}
		if res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}
	return warnings
}
