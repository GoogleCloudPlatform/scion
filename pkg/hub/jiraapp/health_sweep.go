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

package jiraapp

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	// DefaultHealthSweepIntervalMinutes is the 6-hour cadence for the periodic
	// Jira Cloud health sweep (§3.7).
	DefaultHealthSweepIntervalMinutes = 360

	// DefaultHealthSweepPaceInterval paces outbound Atlassian API calls to at
	// most 2 requests per second (500ms minimum spacing, zero burst, §3.7).
	DefaultHealthSweepPaceInterval = 500 * time.Millisecond

	// DefaultOrphanSecretGraceWindow is the minimum age a hub-internal
	// jira.asa.<id>.* secret without a corresponding ASA row must reach before
	// the health sweep removes it (rev2-O2). This exceeds the bounded create
	// commit timeout so in-flight ASA registrations are never reaped.
	DefaultOrphanSecretGraceWindow = 10 * time.Minute

	// errCodeAccountIDMismatch matches the hub ASA verify error code when
	// /rest/api/3/myself returns a different Atlassian accountId than stored.
	errCodeAccountIDMismatch = "account_id_mismatch"
)

// Pacer paces outbound Atlassian API calls during a health sweep.
// Wait blocks until the next call is permitted or ctx is canceled.
type Pacer interface {
	Wait(ctx context.Context) error
}

// NoopPacer permits calls immediately unless ctx is canceled. Intended for tests.
type NoopPacer struct{}

// Wait implements Pacer.
func (NoopPacer) Wait(ctx context.Context) error {
	return ctx.Err()
}

// intervalPacer enforces a strict minimum spacing between consecutive Wait
// calls (zero burst) so Atlassian calls never exceed 1/interval req/s.
type intervalPacer struct {
	interval time.Duration
	nowFn    func() time.Time

	mu     sync.Mutex
	nextAt time.Time
}

// NewIntervalPacer returns a Pacer enforcing at least interval between
// consecutive calls. If interval <= 0, DefaultHealthSweepPaceInterval is used.
func NewIntervalPacer(interval time.Duration, nowFn func() time.Time) Pacer {
	if interval <= 0 {
		interval = DefaultHealthSweepPaceInterval
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	return &intervalPacer{
		interval: interval,
		nowFn:    nowFn,
	}
}

func (p *intervalPacer) Wait(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.mu.Lock()
	now := p.nowFn()
	var wait time.Duration
	if !p.nextAt.IsZero() && p.nextAt.After(now) {
		wait = p.nextAt.Sub(now)
		p.nextAt = p.nextAt.Add(p.interval)
	} else {
		p.nextAt = now.Add(p.interval)
	}
	p.mu.Unlock()

	if wait <= 0 {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// HealthSweepStore is the store subset required by HealthSweeper.
type HealthSweepStore interface {
	ListJiraServiceAccounts(ctx context.Context) ([]store.JiraServiceAccount, error)
	GetJiraServiceAccount(ctx context.Context, id string) (*store.JiraServiceAccount, error)
	UpdateJiraServiceAccountStatus(ctx context.Context, id string, update store.JiraServiceAccountStatusUpdate) (bool, error)
	ListJiraProjectLinksByASA(ctx context.Context, serviceAccountID string) ([]store.JiraProjectLink, error)
	ListJiraProjectBindings(ctx context.Context, projectID string) ([]store.JiraProjectBinding, error)
	MutateJiraProjectLink(ctx context.Context, projectID string, op store.JiraProjectLinkMutation) (*store.JiraProjectLinkMutationResult, error)
}

// OrphanSecretMeta describes a hub-internal jira.asa.<id>.<field> secret
// candidate for orphan reconciliation (rev2-O2). Never contains secret values.
type OrphanSecretMeta struct {
	Name    string
	ASAID   string
	Field   string
	Created time.Time
	Updated time.Time
}

// OrphanSecretStore lists and deletes hub-internal jira.asa.<id>.<field>
// secrets for orphan reconciliation during the health sweep.
type OrphanSecretStore interface {
	ListJiraASASecrets(ctx context.Context) ([]OrphanSecretMeta, error)
	DeleteJiraASASecret(ctx context.Context, asaID, field string) error
}

// HealthSweeperConfig configures a HealthSweeper.
type HealthSweeperConfig struct {
	Store             HealthSweepStore
	Client            *Client
	Credentials       CredentialLookup
	SiteConfigFunc    func(ctx context.Context) SiteConfig
	EnabledFunc       func() bool
	OrphanSecrets     OrphanSecretStore
	OrphanGraceWindow time.Duration
	Pacer             Pacer
	Now               func() time.Time
	Logger            *slog.Logger
}

// HealthSweepSummary records observable counts for one RunOnce execution.
type HealthSweepSummary struct {
	Skipped                    bool
	SkipReason                 string
	AbortedSiteChanged         bool
	ASAsChecked                int
	ASAsOK                     int
	ASAsAuthFailed             int
	ASAsTransientError         int
	ASAsStaleSkipped           int
	BindingsChecked            int
	BindingsOK                 int
	BindingsFailed             int
	BindingsSkippedOldCloud    int
	BindingsStaleSkipped       int
	BindingsTransientError     int
	OrphanSecretsDeleted       int
	OrphanSecretsSkippedRecent int
	OrphanSecretErrors         int
}

// HealthSweeper executes the periodic Jira Cloud health sweep (§3.7):
//   - For each pool ASA: mints an unscoped token, calls GET /rest/api/3/myself,
//     and refreshes granted_scopes, display_name, and ASA status under the
//     store's monotonic checked_at guard (stamped with proof-start time).
//   - For each current-cloud binding of each link assigned to that ASA: calls
//     GET /rest/api/3/project/{id} and commits the per-row proof stamp (and any
//     renamed jira_project_key) through MutateJiraProjectLink with the proving
//     ASA. Old-cloud bindings are skipped untouched so derived site_mismatch
//     stands (§3.3).
//   - Reconciles orphan hub-internal jira.asa.<id>.* secrets whose ASA row is
//     absent and whose age exceeds OrphanGraceWindow (rev2-O2).
//
// Outbound Atlassian calls are paced at ≤ 2 req/s via Pacer. Errors on one ASA
// or binding never abort the rest of the sweep, and no tokens or secrets are
// ever logged.
type HealthSweeper struct {
	store             HealthSweepStore
	client            *Client
	credentials       CredentialLookup
	siteConfigFunc    func(ctx context.Context) SiteConfig
	enabledFunc       func() bool
	orphanSecrets     OrphanSecretStore
	orphanGraceWindow time.Duration
	pacer             Pacer
	nowFn             func() time.Time
	log               *slog.Logger
}

// NewHealthSweeper constructs a new HealthSweeper.
func NewHealthSweeper(cfg HealthSweeperConfig) *HealthSweeper {
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	pacer := cfg.Pacer
	if pacer == nil {
		pacer = NewIntervalPacer(DefaultHealthSweepPaceInterval, nowFn)
	}
	grace := cfg.OrphanGraceWindow
	if grace <= 0 {
		grace = DefaultOrphanSecretGraceWindow
	}
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	return &HealthSweeper{
		store:             cfg.Store,
		client:            cfg.Client,
		credentials:       cfg.Credentials,
		siteConfigFunc:    cfg.SiteConfigFunc,
		enabledFunc:       cfg.EnabledFunc,
		orphanSecrets:     cfg.OrphanSecrets,
		orphanGraceWindow: grace,
		pacer:             pacer,
		nowFn:             nowFn,
		log:               log,
	}
}

func (h *HealthSweeper) now() time.Time {
	return h.nowFn().UTC().Truncate(time.Microsecond)
}

func (h *HealthSweeper) siteConfig(ctx context.Context) SiteConfig {
	if h.siteConfigFunc == nil {
		return SiteConfig{}
	}
	return h.siteConfigFunc(ctx)
}

// RunOnce executes a single pass of the Jira Cloud health sweep.
// It is a no-op when hub.jira_integration is disabled or no Jira site with a
// resolved cloud_id is configured.
func (h *HealthSweeper) RunOnce(ctx context.Context) HealthSweepSummary {
	var summary HealthSweepSummary
	if h.enabledFunc != nil && !h.enabledFunc() {
		summary.Skipped = true
		summary.SkipReason = "experiment_disabled"
		return summary
	}
	if h.store == nil || h.client == nil || h.credentials == nil {
		summary.Skipped = true
		summary.SkipReason = "unconfigured"
		return summary
	}

	site := h.siteConfig(ctx)
	capturedSite := strings.TrimSpace(site.SiteURL)
	capturedCloud := strings.TrimSpace(site.CloudID)
	if capturedSite == "" || capturedCloud == "" {
		summary.Skipped = true
		summary.SkipReason = "site_not_configured"
		return summary
	}

	asas, err := h.store.ListJiraServiceAccounts(ctx)
	if err != nil {
		h.log.Warn("Jira health sweep: failed to list Atlassian service accounts", "error", err)
		return summary
	}

	liveASAIDs := make(map[string]struct{}, len(asas))
	for _, a := range asas {
		liveASAIDs[a.ID] = struct{}{}
	}

	for _, asa := range asas {
		if ctx.Err() != nil {
			return summary
		}
		if strings.TrimSpace(h.siteConfig(ctx).CloudID) != capturedCloud {
			summary.AbortedSiteChanged = true
			return summary
		}
		if aborted := h.sweepASA(ctx, asa, capturedCloud, &summary); aborted {
			return summary
		}
	}

	if h.orphanSecrets != nil && ctx.Err() == nil {
		h.reconcileOrphanSecrets(ctx, liveASAIDs, &summary)
	}

	// Re-check persisted site cloud_id after the ASA loop and orphan secret
	// reconciliation (including when the pool has 0 ASAs) so a site change
	// landing near the end of RunOnce is observed as AbortedSiteChanged.
	if ctx.Err() == nil && strings.TrimSpace(h.siteConfig(ctx).CloudID) != capturedCloud {
		summary.AbortedSiteChanged = true
	}

	return summary
}

func (h *HealthSweeper) sweepASA(
	ctx context.Context,
	asa store.JiraServiceAccount,
	capturedCloud string,
	summary *HealthSweepSummary,
) (aborted bool) {
	summary.ASAsChecked++

	// Stamp checked_at with proof-start time BEFORE any external call so a
	// slow sweep cannot overwrite a newer interactive PUT/verify status write.
	asaProofStart := h.now()

	clientID, clientSecret, credErr := h.credentials(ctx, asa.ID)
	if credErr != nil {
		if errors.Is(credErr, store.ErrNotFound) {
			h.recordASAStatus(ctx, asa.ID, asaProofStart, store.JiraASAStateAuthFailed, false, ErrCodeASAAuthFailed, nil, nil, summary)
			return false
		}
		h.log.Warn("Jira health sweep: failed to load ASA credentials; skipping ASA",
			"asa_id", asa.ID, "error", credErr)
		summary.ASAsTransientError++
		return false
	}

	if err := h.pacer.Wait(ctx); err != nil {
		return true
	}
	minted, err := h.client.MintToken(ctx, clientID, clientSecret, AccessLevelRegistration)
	if err != nil {
		switch {
		case IsAuthFailure(err):
			h.recordASAStatus(ctx, asa.ID, asaProofStart, store.JiraASAStateAuthFailed, false, ErrorCodeOf(err), nil, nil, summary)
		case IsInvalidScope(err):
			// Preserve the live row's State while recording invalid_scope,
			// matching Minter's contract (§3.6.1).
			h.recordASAStatus(ctx, asa.ID, asaProofStart, "", true, ErrorCodeOf(err), nil, nil, summary)
		default:
			h.log.Warn("Jira health sweep: transient error minting ASA token; skipping ASA",
				"asa_id", asa.ID, "error_code", ErrorCodeOf(err))
			summary.ASAsTransientError++
		}
		return false
	}

	if err := h.pacer.Wait(ctx); err != nil {
		return true
	}
	myself, err := h.client.GetMyself(ctx, capturedCloud, minted.AccessToken)
	if err != nil {
		if IsAuthFailure(err) {
			h.recordASAStatus(ctx, asa.ID, asaProofStart, store.JiraASAStateAuthFailed, false, ErrorCodeOf(err), nil, nil, summary)
		} else {
			h.log.Warn("Jira health sweep: transient error calling /myself; skipping ASA",
				"asa_id", asa.ID, "error_code", ErrorCodeOf(err))
			summary.ASAsTransientError++
		}
		return false
	}

	if strings.TrimSpace(h.siteConfig(ctx).CloudID) != capturedCloud {
		summary.AbortedSiteChanged = true
		return true
	}

	if myself.AccountID != asa.AccountID {
		h.recordASAStatus(ctx, asa.ID, asaProofStart, store.JiraASAStateAuthFailed, false, errCodeAccountIDMismatch, nil, nil, summary)
		return false
	}

	dn := myself.DisplayName
	scopes := append([]string(nil), minted.GrantedScopes...)
	h.recordASAStatus(ctx, asa.ID, asaProofStart, store.JiraASAStateOK, false, "", &dn, &scopes, summary)

	// Step 2: check current-cloud bindings for every link assigned to this ASA.
	links, err := h.store.ListJiraProjectLinksByASA(ctx, asa.ID)
	if err != nil {
		h.log.Warn("Jira health sweep: failed to list project links for ASA",
			"asa_id", asa.ID, "error", err)
		return false
	}

	for _, link := range links {
		if ctx.Err() != nil {
			return true
		}
		bindings, bErr := h.store.ListJiraProjectBindings(ctx, link.ProjectID)
		if bErr != nil {
			h.log.Warn("Jira health sweep: failed to list bindings for project link",
				"asa_id", asa.ID, "project_id", link.ProjectID, "error", bErr)
			continue
		}
		for _, b := range bindings {
			if ctx.Err() != nil {
				return true
			}
			// Never re-prove or touch old-cloud bindings; derived site_mismatch
			// must remain intact (§3.3).
			if b.CloudID != capturedCloud {
				summary.BindingsSkippedOldCloud++
				continue
			}
			if strings.TrimSpace(h.siteConfig(ctx).CloudID) != capturedCloud {
				summary.AbortedSiteChanged = true
				return true
			}

			summary.BindingsChecked++
			bindingProofStart := h.now()
			if err := h.pacer.Wait(ctx); err != nil {
				return true
			}

			jp, err := h.client.GetProject(ctx, capturedCloud, minted.AccessToken, b.JiraProjectID)
			var proof store.JiraBindingProofResult
			if err != nil {
				if ErrorCodeOf(err) == ErrCodeProjectNotVisible {
					proof = store.JiraBindingProofResult{
						JiraProjectID: b.JiraProjectID,
						CloudID:       capturedCloud,
						Succeeded:     false,
						LastErrorCode: ErrCodeProjectNotVisible,
					}
				} else {
					h.log.Warn("Jira health sweep: transient error verifying Jira project binding",
						"asa_id", asa.ID, "project_id", link.ProjectID,
						"jira_project_id", b.JiraProjectID, "error_code", ErrorCodeOf(err))
					summary.BindingsTransientError++
					continue
				}
			} else {
				proof = store.JiraBindingProofResult{
					JiraProjectID:  b.JiraProjectID,
					CloudID:        capturedCloud,
					Succeeded:      true,
					JiraProjectKey: jp.Key,
				}
			}

			if strings.TrimSpace(h.siteConfig(ctx).CloudID) != capturedCloud {
				summary.AbortedSiteChanged = true
				return true
			}

			_, mutErr := h.store.MutateJiraProjectLink(ctx, link.ProjectID, store.JiraProjectLinkMutation{
				Kind:                     store.JiraLinkMutationVerify,
				ExpectedServiceAccountID: asa.ID,
				ProofServiceAccountID:    asa.ID,
				CheckBindingSet:          false,
				BindingProofs:            []store.JiraBindingProofResult{proof},
				CheckedAt:                bindingProofStart,
			})
			if mutErr != nil {
				if errors.Is(mutErr, store.ErrJiraLinkServiceAccountChanged) || errors.Is(mutErr, store.ErrNotFound) {
					// Link was reassigned to a different ASA or unlinked while
					// we were checking it; drop stale proof and stop on this link.
					summary.BindingsStaleSkipped++
					break
				}
				if errors.Is(mutErr, store.ErrVersionConflict) {
					// A newer check (verify/bind/assign) already updated this row.
					summary.BindingsStaleSkipped++
					continue
				}
				h.log.Warn("Jira health sweep: failed to commit binding proof",
					"asa_id", asa.ID, "project_id", link.ProjectID,
					"jira_project_id", b.JiraProjectID, "error", mutErr)
				summary.BindingsTransientError++
				continue
			}

			if proof.Succeeded {
				summary.BindingsOK++
			} else {
				summary.BindingsFailed++
			}
		}
	}

	return false
}

func (h *HealthSweeper) recordASAStatus(
	ctx context.Context,
	asaID string,
	checkedAt time.Time,
	state string,
	preserveState bool,
	errorCode string,
	displayName *string,
	grantedScopes *[]string,
	summary *HealthSweepSummary,
) {
	nextStatus := store.JiraServiceAccountStatus{
		State:         state,
		LastErrorCode: errorCode,
		CheckedAt:     &checkedAt,
	}

	applied, err := h.store.UpdateJiraServiceAccountStatus(ctx, asaID, store.JiraServiceAccountStatusUpdate{
		Status:            nextStatus,
		CheckedAt:         checkedAt,
		DisplayName:       displayName,
		GrantedScopes:     grantedScopes,
		PreserveMCPStatus: true,
		PreserveState:     preserveState,
	})
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			h.log.Warn("Jira health sweep: failed to update ASA status",
				"asa_id", asaID, "error", err)
		}
		summary.ASAsTransientError++
		return
	}
	if !applied {
		summary.ASAsStaleSkipped++
		return
	}
	switch state {
	case store.JiraASAStateOK:
		summary.ASAsOK++
	case store.JiraASAStateAuthFailed:
		summary.ASAsAuthFailed++
	}
}

func (h *HealthSweeper) reconcileOrphanSecrets(
	ctx context.Context,
	liveASAIDs map[string]struct{},
	summary *HealthSweepSummary,
) {
	candidates, err := h.orphanSecrets.ListJiraASASecrets(ctx)
	if err != nil {
		h.log.Warn("Jira health sweep: failed to list hub ASA secrets for orphan reconcile", "error", err)
		summary.OrphanSecretErrors++
		return
	}

	now := h.now()
	for _, sec := range candidates {
		if ctx.Err() != nil {
			return
		}
		if _, live := liveASAIDs[sec.ASAID]; live {
			continue
		}
		ts := sec.Updated
		if ts.IsZero() {
			ts = sec.Created
		}
		if ts.IsZero() || now.Sub(ts) < h.orphanGraceWindow {
			summary.OrphanSecretsSkippedRecent++
			continue
		}

		// Re-check store before deleting in case an ASA row was inserted
		// between ListJiraServiceAccounts and now.
		if _, getErr := h.store.GetJiraServiceAccount(ctx, sec.ASAID); getErr == nil {
			liveASAIDs[sec.ASAID] = struct{}{}
			continue
		} else if !errors.Is(getErr, store.ErrNotFound) {
			h.log.Warn("Jira health sweep: failed to verify ASA absence before orphan secret delete",
				"asa_id", sec.ASAID, "field", sec.Field, "error", getErr)
			summary.OrphanSecretErrors++
			continue
		}

		if delErr := h.orphanSecrets.DeleteJiraASASecret(ctx, sec.ASAID, sec.Field); delErr != nil {
			h.log.Warn("Jira health sweep: failed to delete orphan ASA secret",
				"asa_id", sec.ASAID, "field", sec.Field, "error", delErr)
			summary.OrphanSecretErrors++
			continue
		}
		h.log.Info("Jira health sweep: deleted orphan ASA secret",
			"asa_id", sec.ASAID, "field", sec.Field)
		summary.OrphanSecretsDeleted++
	}
}
