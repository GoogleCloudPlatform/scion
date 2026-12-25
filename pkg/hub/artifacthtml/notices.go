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

package artifacthtml

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/artifactsse"
	"github.com/GoogleCloudPlatform/scion/pkg/util/plaintext"
)

const (
	noticeLeaseDuration = 30 * time.Second
	noticeMaxAttempts   = 5
	noticeClaimBatch    = 20
)

// ErrNoticeSuppressed is returned by a delivery callback when the recipient is
// permanently unavailable (deleted, held, or ineligible) and should not be
// retried.
var ErrNoticeSuppressed = errors.New("artifacthtml: notice recipient suppressed")

// OwnerNoticePayload carries the metadata for delivering one HTML discussion
// owner or mentioned-recipient notice. It intentionally carries no free-form
// comment text.
type OwnerNoticePayload struct {
	DeliveryID    string
	ArtifactID    string
	ProjectID     string
	ViewedSeq     int
	ActorKind     string
	ActorRef      string
	ActorLabel    string
	RecipientKind string
	RecipientRef  string
	IsOwner       bool
	CommentIDs    []string
	MessageText   string
}

// NoticeDeps supplies Hub callbacks without importing pkg/hub.
type NoticeDeps struct {
	ArtifactStore      func() artifacts.Store
	FeatureEnabled     func() bool
	CanRecipientRead   func(ctx context.Context, artifactID, recipientKind, recipientRef string) (bool, error)
	ActorLabel         func(ctx context.Context, kind, ref string) string
	DeliverUserNotice  func(ctx context.Context, p OwnerNoticePayload) error
	DeliverAgentNotice func(ctx context.Context, p OwnerNoticePayload) error
	// MaxConnectionAge returns the jittered maximum lifetime for one new SSE
	// stream, drawn fresh per connection. When nil, Coordinator uses
	// config.SSEDefaultMaxConnectionAge with +/-20% jitter.
	MaxConnectionAge func() time.Duration
	// SSEHub, when non-nil, shares the local watcher and per-principal
	// connection cap pool with other artifact SSE endpoints.
	SSEHub *artifactsse.Hub
}

// FormatOwnerNoticeText builds the privileged owner notification text for an
// HTML discussion submission. It never claims a new review version was
// published and never embeds free-form comment text.
func FormatOwnerNoticeText(artifactID string, viewedSeq int, commentIDs []string, actorLabel string, forAgent bool) string {
	return FormatNoticeText(artifactID, viewedSeq, commentIDs, actorLabel, forAgent, true)
}

// FormatNoticeText builds the privileged notification text for an HTML
// discussion owner (isOwner=true) or explicitly mentioned recipient
// (isOwner=false). It never claims a new review version was published and
// never embeds free-form comment text.
func FormatNoticeText(artifactID string, viewedSeq int, commentIDs []string, actorLabel string, forAgent, isOwner bool) string {
	who := plaintext.Clean(actorLabel, 64)
	if who == "" {
		who = "A reviewer"
	}
	count := len(commentIDs)
	noun := "comment"
	if count != 1 {
		noun = "comments"
	}
	verb := fmt.Sprintf("posted %d %s", count, noun)
	if !isOwner {
		verb = fmt.Sprintf("mentioned you in %d %s", count, noun)
	}
	if !forAgent {
		return fmt.Sprintf("%s %s on HTML artifact %s (v%d).", who, verb, artifactID, viewedSeq)
	}
	var cmdFlags strings.Builder
	for _, cid := range commentIDs {
		cmdFlags.WriteString(" --comment ")
		cmdFlags.WriteString(cid)
	}
	return fmt.Sprintf(
		"%s %s on HTML artifact scion://artifact/%s@%d (no new version was published).\n"+
			"Retrieve with: scion artifact comments --html scion://artifact/%s@%d%s",
		who, verb, artifactID, viewedSeq, artifactID, viewedSeq, cmdFlags.String(),
	)
}

// StartNoticeWorker runs one startup drain immediately and then polls for due
// or lease-expired notices every interval until ctx is cancelled. The returned
// channel closes when the worker goroutine exits.
func (c *Coordinator) StartNoticeWorker(ctx context.Context, interval time.Duration) <-chan struct{} {
	if interval <= 0 {
		interval = DefaultNoticeDrainInterval
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.DrainNotices(ctx)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				c.DrainNotices(ctx)
			}
		}
	}()
	return done
}

// DrainNotices claims and delivers due HTML discussion owner notices.
func (c *Coordinator) DrainNotices(ctx context.Context) {
	if c.deps.ArtifactStore == nil || c.deps.FeatureEnabled == nil {
		return
	}
	if !c.deps.FeatureEnabled() {
		return
	}
	st := c.deps.ArtifactStore()
	if st == nil {
		return
	}

	now := c.now()
	notices, err := st.ClaimDueHTMLNotices(ctx, now, noticeLeaseDuration, noticeClaimBatch)
	if err != nil {
		slog.WarnContext(ctx, "artifacthtml: claim due notices failed", "error", err)
		return
	}

	for _, n := range notices {
		c.deliverOne(ctx, st, n, now)
	}
}

func (c *Coordinator) deliverOne(ctx context.Context, st artifacts.Store, n artifacts.HTMLNotice, now time.Time) {
	// Never self-notify.
	if n.RecipientKind == n.ActorKind && n.RecipientRef == n.ActorRef {
		_ = st.CompleteHTMLNotice(ctx, n.DeliveryID, n.LeaseToken, artifacts.HTMLNoticeStateSuppressed, nil)
		return
	}
	// Re-check feature enablement before dispatching.
	if !c.deps.FeatureEnabled() {
		next := now.Add(time.Minute)
		_ = st.CompleteHTMLNotice(ctx, n.DeliveryID, n.LeaseToken, artifacts.HTMLNoticeStatePending, &next)
		return
	}
	art, aerr := st.GetArtifact(ctx, n.ArtifactID)
	if aerr != nil || art == nil || art.DeletedAt != nil {
		_ = st.CompleteHTMLNotice(ctx, n.DeliveryID, n.LeaseToken, artifacts.HTMLNoticeStateSuppressed, nil)
		return
	}
	if c.deps.CanRecipientRead != nil {
		canRead, rerr := c.deps.CanRecipientRead(ctx, n.ArtifactID, n.RecipientKind, n.RecipientRef)
		if rerr != nil {
			next := now.Add(15 * time.Second)
			_ = st.CompleteHTMLNotice(ctx, n.DeliveryID, n.LeaseToken, artifacts.HTMLNoticeStatePending, &next)
			return
		}
		if !canRead {
			_ = st.CompleteHTMLNotice(ctx, n.DeliveryID, n.LeaseToken, artifacts.HTMLNoticeStateSuppressed, nil)
			return
		}
	}

	actorLabel := ""
	if c.deps.ActorLabel != nil {
		actorLabel = c.deps.ActorLabel(ctx, n.ActorKind, n.ActorRef)
	}
	projectID := ""
	if art.ScopeKind == artifacts.ScopeKindProject {
		projectID = art.ScopeRef
	}
	forAgent := n.RecipientKind == artifacts.PrincipalKindAgent
	isOwner := art.OwnerKind == n.RecipientKind && art.OwnerRef == n.RecipientRef
	payload := OwnerNoticePayload{
		DeliveryID:    n.DeliveryID,
		ArtifactID:    n.ArtifactID,
		ProjectID:     projectID,
		ViewedSeq:     n.ViewedSeq,
		ActorKind:     n.ActorKind,
		ActorRef:      n.ActorRef,
		ActorLabel:    plaintext.Clean(actorLabel, 64),
		RecipientKind: n.RecipientKind,
		RecipientRef:  n.RecipientRef,
		IsOwner:       isOwner,
		CommentIDs:    n.CommentIDs,
		MessageText:   FormatNoticeText(n.ArtifactID, n.ViewedSeq, n.CommentIDs, actorLabel, forAgent, isOwner),
	}

	var err error
	switch n.RecipientKind {
	case artifacts.PrincipalKindUser:
		if c.deps.DeliverUserNotice == nil {
			err = ErrNoticeSuppressed
		} else {
			err = c.deps.DeliverUserNotice(ctx, payload)
		}
	case artifacts.PrincipalKindAgent:
		if c.deps.DeliverAgentNotice == nil {
			err = ErrNoticeSuppressed
		} else {
			err = c.deps.DeliverAgentNotice(ctx, payload)
		}
	default:
		err = ErrNoticeSuppressed
	}

	if err == nil {
		_ = st.CompleteHTMLNotice(ctx, n.DeliveryID, n.LeaseToken, artifacts.HTMLNoticeStateDelivered, nil)
		return
	}
	if errors.Is(err, ErrNoticeSuppressed) {
		_ = st.CompleteHTMLNotice(ctx, n.DeliveryID, n.LeaseToken, artifacts.HTMLNoticeStateSuppressed, nil)
		return
	}
	if n.AttemptCount >= noticeMaxAttempts || now.Sub(n.CreatedAt) >= time.Hour {
		slog.WarnContext(ctx, "artifacthtml: notice delivery failed permanently",
			"delivery_id", n.DeliveryID, "artifact_id", n.ArtifactID, "attempts", n.AttemptCount, "error", err)
		_ = st.CompleteHTMLNotice(ctx, n.DeliveryID, n.LeaseToken, artifacts.HTMLNoticeStateFailed, nil)
		return
	}
	backoff := time.Duration(1<<uint(n.AttemptCount)) * 5 * time.Second
	next := now.Add(backoff)
	_ = st.CompleteHTMLNotice(ctx, n.DeliveryID, n.LeaseToken, artifacts.HTMLNoticeStatePending, &next)
}
