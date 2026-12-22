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

package artifactmentions

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/util/plaintext"
)

const (
	// userExcerptMaxRunes caps the cleaned comment excerpt stored on user tray
	// notifications (matching reviewExcerptMaxRunes in pkg/hub).
	userExcerptMaxRunes = 240
	// agentExcerptMaxRunes caps the cleaned comment excerpt included in agent
	// artifact.review event-class messages.
	agentExcerptMaxRunes = 500
)

// UserMentionNotification carries the hub-authored fields for one user tray
// notification (store.NotificationKindArtifactReviewMention).
type UserMentionNotification struct {
	SubscriberUserID string
	ArtifactID       string
	ProjectID        string
	Message          string
	Excerpt          string
	VersionSeq       int
	CommentIndex     int
}

// AgentMentionMessage carries the hub-authored fields for one agent
// artifact.review mention event message.
type AgentMentionMessage struct {
	ArtifactID     string
	AgentID        string
	Body           string
	VersionSeq     int
	ReviewerKind   string
	ReviewerRef    string
	CommentIndexes []int
}

// Deps supplies the Hub operations needed to resolve, authorize, and deliver
// artifact review mention notifications without importing pkg/hub.
type Deps interface {
	// ListReadableUsers returns active and invited users that the reviewer is
	// authorized to read.
	ListReadableUsers(ctx context.Context, reviewerKind, reviewerRef, homeScope string) ([]UserCandidate, error)
	// ListReadableAgents returns non-deleted agents that the reviewer is
	// authorized to read.
	ListReadableAgents(ctx context.Context, reviewerKind, reviewerRef, homeScope string) ([]AgentCandidate, error)
	// CanPrincipalRead checks non-access-granting artifact read access via
	// artifacts.RecipientAuthority.
	CanPrincipalRead(ctx context.Context, artifactID, kind, ref string) (bool, error)
	// ReviewerLabel returns the cleaned display label for the reviewer.
	ReviewerLabel(ctx context.Context, kind, ref string) string
	// SendUserMentionNotification stores and publishes one tray notification.
	SendUserMentionNotification(ctx context.Context, req UserMentionNotification) error
	// SendAgentMentionMessage dispatches an artifact.review event-class message
	// to req.AgentID (auto-waking system-suspended agents; skipping
	// user-suspended, held, deleted, and reincarnating agents).
	SendAgentMentionMessage(ctx context.Context, req AgentMentionMessage)
}

// DispatchInput configures one post-finalize mention dispatch.
type DispatchInput struct {
	Notice           artifacts.ReviewNotice
	Comments         []CommentExcerpt
	CodeSpanMentions bool
	// OwnerNotified, when true, deduplicates mentions of the artifact owner so
	// they receive only the standard owner review notice rather than two.
	OwnerNotified bool
	// SkipPrincipals lists any additional principals already notified for this
	// finalize (for example, a steward notified when the owning agent was deleted).
	SkipPrincipals []Principal
}

// DispatchResult summarizes best-effort mention delivery for logging and tests.
type DispatchResult struct {
	UsersNotified  int
	AgentsNotified int
	DroppedNoRead  int
	Truncated      bool
}

// Dispatch extracts @mentions from in.Comments, resolves caller-visible
// principals, re-verifies non-access-granting read access via RecipientAuthority,
// and delivers deduplicated user tray notifications and agent event messages.
//
// Dispatch is strictly best-effort and never grants access.
func Dispatch(ctx context.Context, deps Deps, in DispatchInput) DispatchResult {
	var res DispatchResult
	if deps == nil || len(in.Comments) == 0 || in.Notice.ArtifactID == "" || in.Notice.Seq <= 0 {
		return res
	}

	opts := messages.MentionOptions{CodeSpanMentions: in.CodeSpanMentions}
	handles, _ := ExtractCommentMentions(in.Comments, opts)
	if len(handles) == 0 {
		return res
	}

	homeScope := ""
	if in.Notice.ScopeKind == artifacts.ScopeKindProject {
		homeScope = in.Notice.ScopeRef
	}

	users, err := deps.ListReadableUsers(ctx, in.Notice.ReviewerKind, in.Notice.ReviewerRef, homeScope)
	if err != nil {
		slog.WarnContext(ctx, "artifactmentions: list readable users failed",
			"artifact_id", in.Notice.ArtifactID, "seq", in.Notice.Seq, "error", err)
	}
	agents, err := deps.ListReadableAgents(ctx, in.Notice.ReviewerKind, in.Notice.ReviewerRef, homeScope)
	if err != nil {
		slog.WarnContext(ctx, "artifactmentions: list readable agents failed",
			"artifact_id", in.Notice.ArtifactID, "seq", in.Notice.Seq, "error", err)
	}

	skip := append([]Principal(nil), in.SkipPrincipals...)
	if in.OwnerNotified && in.Notice.OwnerKind != "" && in.Notice.OwnerRef != "" {
		skip = append(skip, Principal{Kind: in.Notice.OwnerKind, Ref: in.Notice.OwnerRef})
	}

	targets, truncated := ResolveCommentTargets(
		in.Comments, opts, users, agents, homeScope,
		in.Notice.ReviewerKind, in.Notice.ReviewerRef, skip,
	)
	res.Truncated = truncated
	if len(targets) == 0 {
		return res
	}

	reviewerLabel := deps.ReviewerLabel(ctx, in.Notice.ReviewerKind, in.Notice.ReviewerRef)
	if reviewerLabel == "" {
		reviewerLabel = "a reviewer"
	}

	for _, target := range targets {
		delivered, dropped, err := DeliverEligibleRecipient(
			ctx,
			deps.CanPrincipalRead,
			in.Notice.ArtifactID,
			target.Principal.Kind,
			target.Principal.Ref,
			func(ctx context.Context) error {
				req := buildUserMentionNotification(in.Notice, homeScope, reviewerLabel, target)
				return deps.SendUserMentionNotification(ctx, req)
			},
			func(ctx context.Context) error {
				body := buildAgentMentionBody(in.Notice, reviewerLabel, target)
				deps.SendAgentMentionMessage(ctx, AgentMentionMessage{
					ArtifactID:     in.Notice.ArtifactID,
					AgentID:        target.Principal.Ref,
					Body:           body,
					VersionSeq:     in.Notice.Seq,
					ReviewerKind:   in.Notice.ReviewerKind,
					ReviewerRef:    in.Notice.ReviewerRef,
					CommentIndexes: mentionCommentIndexes(target.Comments),
				})
				return nil
			},
		)
		if dropped {
			res.DroppedNoRead++
			continue
		}
		if err != nil {
			slog.WarnContext(ctx, "artifactmentions: recipient notification failed",
				"artifact_id", in.Notice.ArtifactID, "seq", in.Notice.Seq,
				"kind", target.Principal.Kind, "ref", target.Principal.Ref, "error", err)
			continue
		}
		if delivered {
			switch target.Principal.Kind {
			case artifacts.PrincipalKindUser:
				res.UsersNotified++
			case artifacts.PrincipalKindAgent:
				res.AgentsNotified++
			}
		}
	}

	return res
}

// DeliverEligibleRecipient re-verifies non-access-granting read access for one
// principal (kind, ref) on artifactID and dispatches to the matching user or
// agent delivery callback for Markdown review mention notifications. HTML
// discussion notice delivery enforces its own read-access check in
// artifacthtml.Coordinator.deliverOne.
func DeliverEligibleRecipient(
	ctx context.Context,
	canPrincipalRead func(ctx context.Context, artifactID, kind, ref string) (bool, error),
	artifactID, kind, ref string,
	deliverUser func(context.Context) error,
	deliverAgent func(context.Context) error,
) (delivered bool, droppedNoRead bool, err error) {
	if canPrincipalRead != nil {
		canRead, rerr := canPrincipalRead(ctx, artifactID, kind, ref)
		if rerr != nil {
			slog.WarnContext(ctx, "artifactmentions: read-access check failed; dropping mention",
				"artifact_id", artifactID, "kind", kind, "ref", ref, "error", rerr)
			return false, true, nil
		}
		if !canRead {
			return false, true, nil
		}
	}
	switch kind {
	case artifacts.PrincipalKindUser:
		if deliverUser == nil {
			return false, false, nil
		}
		if derr := deliverUser(ctx); derr != nil {
			return false, false, derr
		}
		return true, false, nil
	case artifacts.PrincipalKindAgent:
		if deliverAgent == nil {
			return false, false, nil
		}
		if derr := deliverAgent(ctx); derr != nil {
			return false, false, derr
		}
		return true, false, nil
	default:
		return false, false, nil
	}
}

func buildUserMentionNotification(n artifacts.ReviewNotice, projectID, reviewerLabel string, target MentionTarget) UserMentionNotification {
	count := len(target.Comments)
	var message string
	if count == 1 {
		message = fmt.Sprintf("%s mentioned you in a review comment (v%d):", reviewerLabel, n.Seq)
	} else {
		message = fmt.Sprintf("%s mentioned you in %d review comments (v%d):", reviewerLabel, count, n.Seq)
	}
	var excerpt string
	var commentIndex int
	if count > 0 {
		excerpt = plaintext.Clean(target.Comments[0].Text, userExcerptMaxRunes)
		commentIndex = target.Comments[0].Index
	}
	return UserMentionNotification{
		SubscriberUserID: target.Principal.Ref,
		ArtifactID:       n.ArtifactID,
		ProjectID:        projectID,
		Message:          message,
		Excerpt:          excerpt,
		VersionSeq:       n.Seq,
		CommentIndex:     commentIndex,
	}
}

func buildAgentMentionBody(n artifacts.ReviewNotice, reviewerLabel string, target MentionTarget) string {
	ref := n.Ref()
	var b strings.Builder
	fmt.Fprintf(&b, "You were mentioned in a review (v%d, by %s) of an artifact.\n", n.Seq, reviewerLabel)
	fmt.Fprintf(&b, "Artifact: v%d - scion artifact get %s\n", n.Seq, ref)
	fmt.Fprintf(&b, "Comments: scion artifact comments %s", ref)
	if len(target.Comments) > 0 {
		excerpt := plaintext.Clean(target.Comments[0].Text, agentExcerptMaxRunes)
		if excerpt != "" {
			if len(target.Comments) == 1 {
				fmt.Fprintf(&b, "\n\nMentioned comment (untrusted review text):\n> %s", excerpt)
			} else {
				fmt.Fprintf(&b, "\n\nMentioned in %d comments (showing first, untrusted review text):\n> %s", len(target.Comments), excerpt)
			}
		}
	}
	return b.String()
}

func mentionCommentIndexes(comments []CommentExcerpt) []int {
	if len(comments) == 0 {
		return nil
	}
	seen := make(map[int]bool, len(comments))
	out := make([]int, 0, len(comments))
	for _, c := range comments {
		if c.Index <= 0 || seen[c.Index] {
			continue
		}
		seen[c.Index] = true
		out = append(out, c.Index)
	}
	slices.Sort(out)
	return out
}
