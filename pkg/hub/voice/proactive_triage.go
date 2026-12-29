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

package voice

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

const (
	defaultUnreadCountPageLimit = maxUpdatesPageLimit
	defaultUnreadCountMaxPages  = 20
)

// HubProactiveTriagerConfig configures a session-scoped HubProactiveTriager.
type HubProactiveTriagerConfig struct {
	Store          ProactiveStore
	Deps           Deps
	Snapshot       func() AuthSnapshot
	UserID         string
	VerifyAccess   func(ctx context.Context, snap AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error)
	PublishWake    func(ctx context.Context, userID string, evt ProactiveWakeEvent)
	Clock          func() time.Time
	CountPageLimit int
	CountMaxPages  int
}

// HubProactiveTriager implements voiceproto.ProactiveTriager against Hub
// durable records: live source visibility re-verification, #12544 ReadRecall
// for linked source messages/reports, and revision-checked later/dismiss.
// It never approves decisions, never writes #12551 memory, and never sends.
type HubProactiveTriager struct {
	store          ProactiveStore
	deps           Deps
	snapshot       func() AuthSnapshot
	userID         string
	verifyAccess   func(ctx context.Context, snap AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error)
	publishWake    func(ctx context.Context, userID string, evt ProactiveWakeEvent)
	clock          func() time.Time
	countPageLimit int
	countMaxPages  int
}

// NewHubProactiveTriager constructs a HubProactiveTriager for a live session.
func NewHubProactiveTriager(cfg HubProactiveTriagerConfig) *HubProactiveTriager {
	clk := cfg.Clock
	if clk == nil {
		clk = time.Now
	}
	pageLimit := cfg.CountPageLimit
	if pageLimit <= 0 || pageLimit > maxUpdatesPageLimit {
		pageLimit = defaultUnreadCountPageLimit
	}
	maxPages := cfg.CountMaxPages
	if maxPages <= 0 {
		maxPages = defaultUnreadCountMaxPages
	}
	return &HubProactiveTriager{
		store:          cfg.Store,
		deps:           cfg.Deps,
		snapshot:       cfg.Snapshot,
		userID:         cfg.UserID,
		verifyAccess:   cfg.VerifyAccess,
		publishWake:    cfg.PublishWake,
		clock:          clk,
		countPageLimit: pageLimit,
		countMaxPages:  maxPages,
	}
}

func (t *HubProactiveTriager) now() time.Time {
	return t.clock().UTC()
}

func (t *HubProactiveTriager) currentSnap() AuthSnapshot {
	if t.snapshot != nil {
		return t.snapshot()
	}
	return AuthSnapshot{UserID: t.userID}
}

func (t *HubProactiveTriager) checkAccess(ctx context.Context, snap AuthSnapshot, row *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
	if t.verifyAccess == nil {
		return SourceAccessResult{
			Allowed:         true,
			SenderAgentSlug: row.SenderAgentSlug,
			ProjectSlug:     row.ProjectSlug,
		}, nil
	}
	return t.verifyAccess(ctx, snap, row)
}

// CheckAndReadUpdate re-verifies live source visibility & membership and reads
// the linked source message/report via #12544's Deps.ReadRecall path.
// Zero sends, zero approvals.
func (t *HubProactiveTriager) CheckAndReadUpdate(ctx context.Context, ref voiceproto.ProactiveUpdateRef) (voiceproto.ProactiveSourceDetail, error) {
	return t.checkAndReadUpdate(ctx, ref, true)
}

// CheckUpdateSummary re-verifies live source visibility, expiry, and
// sensitivity for summary-only callers (such as digest highlight acceptance)
// without fetching quoted detail via Deps.ReadRecall.
func (t *HubProactiveTriager) CheckUpdateSummary(ctx context.Context, ref voiceproto.ProactiveUpdateRef) (voiceproto.ProactiveSourceDetail, error) {
	return t.checkAndReadUpdate(ctx, ref, false)
}

func (t *HubProactiveTriager) checkAndReadUpdate(ctx context.Context, ref voiceproto.ProactiveUpdateRef, includeRecall bool) (voiceproto.ProactiveSourceDetail, error) {
	if t == nil || t.store == nil || strings.TrimSpace(ref.UpdateID) == "" {
		return voiceproto.ProactiveSourceDetail{Allowed: false}, nil
	}
	row, err := t.store.GetUpdate(ctx, t.userID, ref.UpdateID)
	if err != nil || row == nil {
		return voiceproto.ProactiveSourceDetail{Allowed: false}, err
	}
	if !row.ExpiresAt.IsZero() && t.now().After(row.ExpiresAt) {
		return voiceproto.ProactiveSourceDetail{Allowed: false}, nil
	}
	snap := t.currentSnap()
	acc, err := t.checkAccess(ctx, snap, row)
	if err != nil || !acc.Allowed {
		return voiceproto.ProactiveSourceDetail{Allowed: false}, err
	}

	sender := acc.SenderAgentSlug
	if sender == "" {
		sender = row.SenderAgentSlug
	}
	project := acc.ProjectSlug
	if project == "" {
		project = row.ProjectSlug
	}

	sensitive := ref.Sensitive || acc.Sensitive
	detail := voiceproto.ProactiveSourceDetail{
		Allowed:         true,
		Sender:          sender,
		Project:         project,
		Category:        row.Category,
		DecisionPending: row.Category == store.VoiceProactiveCategoryDecision && acc.DecisionStatus == "pending",
		Sensitive:       sensitive,
	}
	if sensitive {
		return detail, nil
	}
	detail.Summary = row.Summary
	if !includeRecall {
		return detail, nil
	}

	// Retrieve linked source message/report via #12544's verified read path.
	if t.deps != nil {
		q := recall.Query{
			Requests: []recall.FactRequest{{
				Kind:        recall.KindReplies,
				TargetHint:  sender,
				ProjectHint: project,
				Limit:       1,
			}},
			SourceRef: &recall.SourceRef{
				Kind:      recall.FactReply,
				AgentID:   row.SenderAgentID,
				MessageID: row.SourceMessageID,
			},
		}
		facts, rErr := t.deps.ReadRecall(ctx, snap, q)

		// Re-verify live source access after ReadRecall before returning any
		// quoted detail or cached preview so mid-lookup revocation, error, or
		// sensitivity drift fails closed.
		postAcc, postErr := t.checkAccess(ctx, t.currentSnap(), row)
		if postErr != nil || !postAcc.Allowed {
			return voiceproto.ProactiveSourceDetail{Allowed: false}, postErr
		}
		if postAcc.Sensitive {
			detail.Sensitive = true
			detail.Summary = ""
			detail.DetailText = ""
			detail.LacksDetail = false
			return detail, nil
		}
		if postAcc.SenderAgentSlug != "" {
			detail.Sender = postAcc.SenderAgentSlug
		}
		if postAcc.ProjectSlug != "" {
			detail.Project = postAcc.ProjectSlug
		}
		detail.DecisionPending = row.Category == store.VoiceProactiveCategoryDecision && postAcc.DecisionStatus == "pending"

		if rErr == nil && facts.Status == recall.StatusOK && len(facts.Facts) > 0 {
			for _, f := range facts.Facts {
				if f.MessageID == row.SourceMessageID && strings.TrimSpace(f.QuotedText) != "" {
					detail.DetailText = strings.TrimSpace(f.QuotedText)
					break
				}
			}
		}
	}

	// Detect when the report lacks concrete detail (e.g. only repeats a generic
	// blocker headline without naming the failing test or error).
	if strings.TrimSpace(detail.DetailText) == "" || strings.EqualFold(strings.TrimSpace(detail.DetailText), strings.TrimSpace(row.Summary)) {
		if row.Category == store.VoiceProactiveCategoryBlocker && !mentionsSpecificFailure(detail.DetailText, row.Summary) {
			detail.LacksDetail = true
		}
	}
	if strings.TrimSpace(detail.DetailText) == "" {
		detail.DetailText = row.Summary
	}
	return detail, nil
}

// ReadExactSource performs an explicit exact full-body readback strictly from
// the reauthorized original source DM for ref. Separated from ordinary triage
// CheckAndReadUpdate so ordinary triage never reads the whole DM, and never
// substitutes a different fact or labels a preview as exact. Requires live
// access plus positive FullBodyAuthorized && !Sensitive.
func (t *HubProactiveTriager) ReadExactSource(ctx context.Context, ref voiceproto.ProactiveUpdateRef) (voiceproto.ProactiveSourceDetail, error) {
	if t == nil || t.store == nil || strings.TrimSpace(ref.UpdateID) == "" {
		return voiceproto.ProactiveSourceDetail{Allowed: false}, nil
	}
	row, err := t.store.GetUpdate(ctx, t.userID, ref.UpdateID)
	if err != nil || row == nil {
		return voiceproto.ProactiveSourceDetail{Allowed: false}, err
	}
	if !row.ExpiresAt.IsZero() && t.now().After(row.ExpiresAt) {
		return voiceproto.ProactiveSourceDetail{Allowed: false}, nil
	}
	snap := t.currentSnap()
	acc, err := t.checkAccess(ctx, snap, row)
	if err != nil || !acc.Allowed {
		return voiceproto.ProactiveSourceDetail{Allowed: false}, err
	}

	sender := acc.SenderAgentSlug
	if sender == "" {
		sender = row.SenderAgentSlug
	}
	project := acc.ProjectSlug
	if project == "" {
		project = row.ProjectSlug
	}

	sensitive := ref.Sensitive || acc.Sensitive
	detail := voiceproto.ProactiveSourceDetail{
		Allowed:         true,
		Sender:          sender,
		Project:         project,
		Category:        row.Category,
		DecisionPending: row.Category == store.VoiceProactiveCategoryDecision && acc.DecisionStatus == "pending",
		Sensitive:       sensitive,
	}
	if sensitive || !acc.FullBodyAuthorized {
		return detail, nil
	}
	if body := strings.TrimSpace(acc.SourceMessageBody); body != "" {
		detail.DetailText = body
	}
	return detail, nil
}

func mentionsSpecificFailure(detailText, summary string) bool {
	combined := strings.ToLower(strings.TrimSpace(detailText))
	if combined == "" {
		combined = strings.ToLower(strings.TrimSpace(summary))
	}
	if combined == "" {
		return false
	}
	// If the report only says "a failing test" / "failing test" without naming
	// a specific test or suite, treat it as lacking detail so Voice offers to
	// ask the sender without sending.
	if strings.Contains(combined, "a failing test") ||
		strings.HasSuffix(combined, "failing test.") ||
		strings.HasSuffix(combined, "failing test") {
		return false
	}
	return true
}

// DeferUpdate applies "later" (default "next_session" or "1h") with live
// revision check via UpdateItemCAS. Never approves decisions or sends.
func (t *HubProactiveTriager) DeferUpdate(ctx context.Context, updateID string, expectedRevision int64, mode string) error {
	return t.applyAction(ctx, updateID, expectedRevision, "later", mode)
}

// DismissUpdate applies "dismiss" with live revision check via UpdateItemCAS.
// Never approves decisions or resolves agent tasks.
func (t *HubProactiveTriager) DismissUpdate(ctx context.Context, updateID string, expectedRevision int64) error {
	return t.applyAction(ctx, updateID, expectedRevision, "dismiss", "")
}

func (t *HubProactiveTriager) applyAction(ctx context.Context, updateID string, expectedRevision int64, action, laterMode string) error {
	if t == nil || t.store == nil || strings.TrimSpace(updateID) == "" {
		return errors.New("proactive store unavailable")
	}
	existing, err := t.store.GetUpdate(ctx, t.userID, updateID)
	if err != nil {
		return err
	}
	if existing == nil {
		return errors.New("proactive update not found")
	}
	if expectedRevision > 0 && existing.Revision != expectedRevision {
		return voiceproto.ErrProactiveRevisionConflict
	}
	snap := t.currentSnap()
	acc, err := t.checkAccess(ctx, snap, existing)
	if err != nil || !acc.Allowed {
		return errors.New("proactive update source no longer accessible")
	}
	next, err := ApplyProactiveUpdateAction(existing, action, laterMode, t.now())
	if err != nil {
		if errors.Is(err, ErrProactiveActionConflict) {
			return voiceproto.ErrProactiveRevisionConflict
		}
		return err
	}
	rev := expectedRevision
	if rev <= 0 {
		rev = existing.Revision
	}
	saved, err := t.store.UpdateItemCAS(ctx, next, rev)
	if err != nil {
		if errors.Is(err, store.ErrRevisionConflict) {
			return voiceproto.ErrProactiveRevisionConflict
		}
		return err
	}
	if t.publishWake != nil && saved != nil {
		t.publishWake(ctx, t.userID, ProactiveWakeEvent{
			Kind:       "update_changed",
			CursorSeq:  saved.CursorSeq,
			TopicState: saved.TopicState,
		})
	}
	return nil
}

// CountUnreadUpdates performs a live, read-only, cursor-paginated count of
// authorized unread proactive updates for the session owner using the exact
// same unread definition as the Updates badge (GET /api/v1/voice/updates):
// strictly future expiry, open-topic, unseen (SeenAt == nil), and in an unread
// delivery status (pending, card_only, or catch_up), filtered by live
// VerifyAccess on the current AuthSnapshot (never cached across calls, and
// failing closed if VerifyAccess is nil, the snapshot owner does not match, or
// the live AuthSnapshot changes mid-verification), and reconciled across pages
// by UpdateID / SourceMessageID so the newest (Revision, CursorSeq) wins while
// two distinct updates from the same sender count twice.
//
// Callers may state an exact count only when complete == true && err == nil.
// When paging hits the bounded page cap while rows may remain, or when live
// authorization changes mid-verification, CountUnreadUpdates returns
// complete == false (and count == 0 on auth uncertainty). On store/access
// lookup errors, missing verifier, or owner mismatch, it returns (0, false, err)
// so callers never infer 0 on failure.
func (t *HubProactiveTriager) CountUnreadUpdates(ctx context.Context) (int, bool, error) {
	if t == nil || t.store == nil {
		return 0, false, errors.New("proactive store unavailable")
	}
	if t.verifyAccess == nil {
		return 0, false, errors.New("proactive access verifier unavailable")
	}
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}

	startSnap := t.currentSnap()
	ownerID := strings.TrimSpace(startSnap.UserID)
	if ownerID == "" || (strings.TrimSpace(t.userID) != "" && ownerID != strings.TrimSpace(t.userID)) {
		return 0, false, errors.New("proactive auth snapshot owner unavailable")
	}
	now := t.now()

	pageLimit := t.countPageLimit
	if pageLimit <= 0 || pageLimit > maxUpdatesPageLimit {
		pageLimit = defaultUnreadCountPageLimit
	}
	maxPages := t.countMaxPages
	if maxPages <= 0 {
		maxPages = defaultUnreadCountMaxPages
	}

	// Phase 1: page and reconcile rows by UpdateID so a newer revision/cursor
	// appearing on a later page supersedes an earlier page's stale snapshot.
	byID := make(map[string]*store.VoiceProactiveUpdate)
	var idOrder []string
	var cursor int64
	pageComplete := false
	anonIdx := 0

	for page := 0; page < maxPages; page++ {
		if err := ctx.Err(); err != nil {
			return 0, false, err
		}
		rows, err := t.store.ListUpdates(ctx, ownerID, store.VoiceProactiveUpdateListOptions{
			Cursor:          cursor,
			Limit:           pageLimit,
			IncludeArchived: false,
		})
		if err != nil {
			return 0, false, err
		}
		if len(rows) == 0 {
			pageComplete = true
			break
		}

		nextCursor := cursor
		for _, row := range rows {
			if row == nil {
				continue
			}
			if row.CursorSeq > nextCursor {
				nextCursor = row.CursorSeq
			}
			if row.OwnerUserID != "" && row.OwnerUserID != ownerID {
				continue
			}
			key := strings.TrimSpace(row.ID)
			if key == "" {
				if msgID := strings.TrimSpace(row.SourceMessageID); msgID != "" {
					key = "msg:" + msgID
				} else {
					anonIdx++
					key = "anon:" + strconv.Itoa(anonIdx)
				}
			}
			prev, exists := byID[key]
			if !exists {
				idOrder = append(idOrder, key)
				byID[key] = row
			} else if isNewerProactiveRow(row, prev) {
				byID[key] = row
			}
		}

		if len(rows) < pageLimit {
			pageComplete = true
			break
		}
		if nextCursor <= cursor {
			return 0, false, errors.New("proactive update cursor did not advance")
		}
		cursor = nextCursor
	}

	// Reconcile any distinct UpdateIDs sharing a non-empty SourceMessageID so
	// the newest (Revision, CursorSeq) wins per SourceMessageID as well.
	latestByMsgID := make(map[string]string)
	for _, key := range idOrder {
		row := byID[key]
		msgID := strings.TrimSpace(row.SourceMessageID)
		if msgID == "" {
			continue
		}
		prevKey, exists := latestByMsgID[msgID]
		if !exists || isNewerProactiveRow(row, byID[prevKey]) {
			latestByMsgID[msgID] = key
		}
	}

	// Phase 2: apply the badge predicate and live authorization to reconciled
	// rows, checking snapshot stability before and after verification so auth
	// transitions (e.g. mid-verification lock) never expose a stale count.
	count := 0
	for _, key := range idOrder {
		row := byID[key]
		if msgID := strings.TrimSpace(row.SourceMessageID); msgID != "" && latestByMsgID[msgID] != key {
			continue
		}
		if !isUnreadProactiveBadgeRow(row, now) {
			continue
		}
		liveSnap := t.currentSnap()
		if !authSnapshotsEqual(startSnap, liveSnap) {
			return 0, false, nil
		}
		acc, err := t.verifyAccess(ctx, liveSnap, row)
		if err != nil {
			return 0, false, err
		}
		if !acc.Allowed {
			continue
		}
		count++
	}

	if !authSnapshotsEqual(startSnap, t.currentSnap()) {
		return 0, false, nil
	}
	if !pageComplete {
		return count, false, nil
	}
	return count, true, nil
}

// unreadUpdatesCounterFor adapts (*HubProactiveTriager).CountUnreadUpdates to
// voiceproto.UnreadUpdatesCounter while preserving incomplete and error
// results distinct from confirmed zero.
func unreadUpdatesCounterFor(triager *HubProactiveTriager) voiceproto.UnreadUpdatesCounter {
	if triager == nil {
		return nil
	}
	return func(ctx context.Context) (voiceproto.UnreadUpdatesCount, error) {
		count, complete, err := triager.CountUnreadUpdates(ctx)
		if err != nil {
			return voiceproto.UnreadUpdatesCount{}, err
		}
		return voiceproto.UnreadUpdatesCount{Count: count, Complete: complete}, nil
	}
}

func isNewerProactiveRow(cand, prev *store.VoiceProactiveUpdate) bool {
	if prev == nil {
		return true
	}
	if cand.Revision != prev.Revision {
		return cand.Revision > prev.Revision
	}
	return cand.CursorSeq >= prev.CursorSeq
}

func authSnapshotsEqual(a, b AuthSnapshot) bool {
	if a.UserID != b.UserID ||
		a.CredentialKind != b.CredentialKind ||
		a.IsDevUser != b.IsDevUser ||
		a.HasSessionGeneration != b.HasSessionGeneration ||
		a.SessionGeneration != b.SessionGeneration ||
		a.HasTokenExpiry != b.HasTokenExpiry ||
		!a.TokenExpiry.Equal(b.TokenExpiry) {
		return false
	}
	return reflect.DeepEqual(a.Identity, b.Identity)
}
