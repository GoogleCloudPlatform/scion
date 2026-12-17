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

package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
)

type htmlCommentsFlags struct {
	html             bool
	comments         []string
	threadID         string
	replyToID        string
	bodyFile         string
	operationID      string
	checkedAgainst   int
	associateTag     string
	file             string
	expectedRevision int
	closed           bool
	detached         bool
	mentions         []string
	mentionAuthor    bool
	previewMentions  bool
}

var artifactCommentsHTMLFlags htmlCommentsFlags

func init() {
	f := artifactCommentsCmd.Flags()
	f.BoolVar(&artifactCommentsHTMLFlags.html, "html", false, "Read, reply, or associate a durable tag on HTML artifact discussion threads (requires a pinned scion://artifact/<id>@<seq> reference)")
	f.StringSliceVar(&artifactCommentsHTMLFlags.comments, "comment", nil, "Comment ID to retrieve in --html mode (repeatable)")
	f.StringVar(&artifactCommentsHTMLFlags.threadID, "thread", "", "Thread ID to retrieve, reply to, or associate a tag on in --html mode")
	f.StringVar(&artifactCommentsHTMLFlags.replyToID, "reply-to", "", "Comment ID being answered when replying in --html mode")
	f.StringVar(&artifactCommentsHTMLFlags.bodyFile, "body-file", "", "Path to plain-text reply body file (reply mode in --html)")
	f.StringVar(&artifactCommentsHTMLFlags.operationID, "operation-id", "", "UUID for idempotent reply submission in --html mode")
	f.IntVar(&artifactCommentsHTMLFlags.checkedAgainst, "checked-against", 0, "Current publication sequence when replying to an earlier version in --html mode")
	f.StringVar(&artifactCommentsHTMLFlags.associateTag, "associate-tag", "", "Durable data-review-id tag to associate one-time with an untagged element thread (tag association mode in --html)")
	f.StringVar(&artifactCommentsHTMLFlags.file, "file", "", "Bundle HTML file path containing --associate-tag (tag association mode in --html)")
	f.IntVar(&artifactCommentsHTMLFlags.expectedRevision, "expected-revision", 0, "Expected current revision of --thread when using --associate-tag in --html mode")
	f.BoolVar(&artifactCommentsHTMLFlags.closed, "closed", false, "Include closed threads instead of open threads in --html read mode")
	f.BoolVar(&artifactCommentsHTMLFlags.detached, "detached", false, "Show only detached threads in --html read mode")
	f.StringSliceVar(&artifactCommentsHTMLFlags.mentions, "mention", nil, "Typed principal to mention in --html reply mode (<user|agent>:<id>, repeatable)")
	f.BoolVar(&artifactCommentsHTMLFlags.mentionAuthor, "mention-author", false, "Opt-in shortcut to explicitly mention the author of the --reply-to comment in --html reply mode")
	f.BoolVar(&artifactCommentsHTMLFlags.previewMentions, "preview-mentions", false, "Read-only preview of who will be notified (and exclusions) for --mention/--mention-author without posting")
}

func (fl htmlCommentsFlags) hasHTMLOnlyFlags() bool {
	return len(fl.comments) > 0 || fl.threadID != "" || fl.replyToID != "" || fl.bodyFile != "" ||
		fl.operationID != "" || fl.checkedAgainst > 0 || fl.associateTag != "" || fl.file != "" || fl.expectedRevision > 0 ||
		fl.closed || fl.detached || len(fl.mentions) > 0 || fl.mentionAuthor || fl.previewMentions
}

func runHTMLComments(ctx context.Context, svc hubclient.ArtifactService, stdout io.Writer, ref string, fl htmlCommentsFlags, asJSON bool) error {
	id, seq, err := artifacts.ParseRef(ref)
	if err != nil {
		return err
	}
	if seq <= 0 {
		return fmt.Errorf("--html requires a pinned artifact reference (scion://artifact/%s@<seq>)", id)
	}

	if fl.previewMentions {
		if fl.closed || fl.detached || len(fl.comments) > 0 || fl.associateTag != "" || fl.file != "" || fl.expectedRevision > 0 {
			return fmt.Errorf("--preview-mentions cannot be combined with --closed, --detached, --comment, or --associate-tag")
		}
		plan, err := resolveHTMLCLIMentions(ctx, svc, id, seq, fl)
		if err != nil {
			return err
		}
		return printHTMLMentionPreview(stdout, plan, asJSON)
	}

	isReply := fl.bodyFile != ""
	isAssociate := fl.associateTag != ""
	if isReply && isAssociate {
		return fmt.Errorf("--body-file (reply mode) and --associate-tag (tag association mode) are mutually exclusive")
	}

	if isAssociate {
		if len(fl.comments) > 0 || fl.replyToID != "" || fl.operationID != "" || fl.checkedAgainst > 0 ||
			fl.closed || fl.detached || len(fl.mentions) > 0 || fl.mentionAuthor {
			return fmt.Errorf("--associate-tag is mutually exclusive with --comment, --closed, --detached, --reply-to, --operation-id, --checked-against, --mention, and --mention-author")
		}
		if fl.threadID == "" {
			return fmt.Errorf("--thread is required with --associate-tag")
		}
		if !artifacts.ValidHTMLReviewTag(fl.associateTag) {
			return fmt.Errorf("--associate-tag must match [A-Za-z][A-Za-z0-9_-]{0,63}")
		}
		if strings.TrimSpace(fl.file) == "" {
			return fmt.Errorf("--file is required with --associate-tag")
		}
		if fl.expectedRevision <= 0 {
			return fmt.Errorf("--expected-revision must be a positive integer")
		}

		resp, err := svc.AssociateHTMLThreadTag(ctx, id, fl.threadID, &hubclient.AssociateHTMLThreadTagRequest{
			TargetSeq:   seq,
			File:        fl.file,
			Tag:         fl.associateTag,
			ExpectedRev: fl.expectedRevision,
		})
		if err != nil {
			return fmt.Errorf("associate tag on thread %s: %w", fl.threadID, err)
		}
		if asJSON {
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(resp)
		}
		_, err = fmt.Fprintf(stdout, "Associated thread %s with tag #%s since v%d (rev %d, discussion rev %d)\n",
			safeText(resp.ID), safeText(resp.FollowingTag), resp.FollowingFromSeq, resp.Rev, resp.Revision)
		return err
	}

	if isReply {
		if fl.file != "" || fl.expectedRevision > 0 {
			return fmt.Errorf("--file and --expected-revision require --associate-tag")
		}
		if len(fl.comments) > 0 || fl.closed || fl.detached {
			return fmt.Errorf("--body-file (reply mode) and --comment/--closed/--detached (read mode) are mutually exclusive")
		}
		if fl.threadID == "" {
			return fmt.Errorf("--thread is required when replying with --body-file")
		}
		opUUID, err := uuid.Parse(fl.operationID)
		if err != nil {
			return fmt.Errorf("--operation-id must be a valid UUID")
		}
		bodyBytes, err := os.ReadFile(fl.bodyFile)
		if err != nil {
			return fmt.Errorf("read --body-file: %w", err)
		}
		body := strings.TrimRight(string(bodyBytes), "\r\n")
		if strings.TrimSpace(body) == "" {
			return fmt.Errorf("reply body file is empty")
		}

		// Phase 4 (MR-01): Explicit typed mentions + opt-in --mention-author shortcut.
		var composedMentions []artifacts.HTMLMention
		var mentionPlan *htmlCLIMentionPlan
		if len(fl.mentions) > 0 || fl.mentionAuthor {
			plan, merr := resolveHTMLCLIMentions(ctx, svc, id, seq, fl)
			if merr != nil {
				return merr
			}
			if plan.Truncated {
				return fmt.Errorf("too many mentioned recipients (maximum %d)", artifacts.MaxHTMLMentionRecipients)
			}
			var blockers []string
			for _, ex := range plan.Excluded {
				if ex.Reason == "self" {
					continue
				}
				blockers = append(blockers, fmt.Sprintf("%s:%s (%s)", ex.Kind, ex.Ref, ex.Reason))
			}
			if len(blockers) > 0 {
				return fmt.Errorf("cannot post reply with ineligible mentions: %s", strings.Join(blockers, ", "))
			}
			body, composedMentions, merr = prependHTMLCLIMentions(body, plan.Eligible)
			if merr != nil {
				return merr
			}
			mentionPlan = plan
		}

		// Derive two distinct deterministic operation keys from --operation-id
		// so retries of create and submit are independently idempotent.
		createOpID := uuid.NewSHA1(opUUID, []byte("scion:html-reply:create")).String()
		submitOpID := uuid.NewSHA1(opUUID, []byte("scion:html-reply:submit")).String()

		disc, err := svc.GetHTMLDiscussion(ctx, id, seq)
		if err != nil {
			return fmt.Errorf("load html discussion: %w", err)
		}
		expectedCurrent := disc.CurrentSeq
		var checkedAgainst *int
		if seq != expectedCurrent {
			if fl.checkedAgainst != expectedCurrent {
				return fmt.Errorf("target version v%d is behind current publication v%d; pass --checked-against %d to confirm", seq, expectedCurrent, expectedCurrent)
			}
			ca := fl.checkedAgainst
			checkedAgainst = &ca
		}

		pending, err := svc.CreateHTMLPending(ctx, id, &hubclient.CreateHTMLPendingRequest{
			OperationID: createOpID,
			ViewedSeq:   seq,
			ThreadID:    fl.threadID,
			ReplyToID:   fl.replyToID,
			Body:        body,
			Mentions:    composedMentions,
		})
		if err != nil {
			return fmt.Errorf("create pending reply: %w", err)
		}

		rev := pending.Rev
		if rev <= 0 {
			rev = 1
		}
		sub, err := svc.SubmitHTMLDiscussion(ctx, id, &hubclient.SubmitHTMLDiscussionRequest{
			OperationID:        submitOpID,
			ViewedSeq:          seq,
			ExpectedCurrentSeq: expectedCurrent,
			Items: []artifacts.HTMLSubmitItemSpec{{
				ID:                pending.ID,
				ExpectedRev:       rev,
				CheckedAgainstSeq: checkedAgainst,
			}},
		})
		if err != nil {
			return fmt.Errorf("submit reply (pending item %s preserved): %w", pending.ID, err)
		}

		postedID := pending.ID
		if len(sub.CommentIDs) > 0 {
			postedID = sub.CommentIDs[0]
		}
		if asJSON {
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			payload := map[string]any{
				"artifactId": id,
				"viewedSeq":  sub.ViewedSeq,
				"threadId":   fl.threadID,
				"commentId":  postedID,
				"revision":   sub.Revision,
				"delivery":   sub.Delivery,
				"replayed":   sub.Replayed,
			}
			if mentionPlan != nil {
				payload["mentioned"] = mentionPlan.Eligible
				payload["excludedMentions"] = mentionPlan.Excluded
			}
			return enc.Encode(payload)
		}
		if mentionPlan != nil && len(mentionPlan.Eligible) > 0 {
			names := make([]string, len(mentionPlan.Eligible))
			for i, r := range mentionPlan.Eligible {
				names[i] = safeText(r.DisplayName)
			}
			_, err = fmt.Fprintf(stdout, "Posted reply %s on thread %s (%s, rev %d; notified: %s)\n",
				postedID, fl.threadID, artifacts.FormatRef(id, sub.ViewedSeq), sub.Revision, strings.Join(names, ", "))
			return err
		}
		_, err = fmt.Fprintf(stdout, "Posted reply %s on thread %s (%s, rev %d)\n",
			postedID, fl.threadID, artifacts.FormatRef(id, sub.ViewedSeq), sub.Revision)
		return err
	}

	// Read mode.
	if fl.replyToID != "" || fl.operationID != "" || fl.checkedAgainst > 0 || len(fl.mentions) > 0 || fl.mentionAuthor {
		return fmt.Errorf("--reply-to, --operation-id, --checked-against, --mention, and --mention-author require --body-file (or --preview-mentions)")
	}
	if fl.file != "" || fl.expectedRevision > 0 {
		return fmt.Errorf("--file and --expected-revision require --associate-tag")
	}
	if len(fl.comments) > 0 && fl.threadID != "" {
		return fmt.Errorf("--comment and --thread are mutually exclusive in read mode")
	}
	if (fl.closed || fl.detached) && (len(fl.comments) > 0 || fl.threadID != "") {
		return fmt.Errorf("--closed and --detached apply only when listing threads (cannot be combined with --comment or --thread)")
	}

	if len(fl.comments) > 0 {
		resp, err := svc.GetHTMLCommentsByIDs(ctx, id, seq, fl.comments)
		if err != nil {
			return fmt.Errorf("fetch html comments: %w", err)
		}
		if asJSON {
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(resp)
		}
		return printHTMLCommentsLookup(stdout, resp)
	}

	if fl.threadID != "" {
		resp, err := svc.GetHTMLThread(ctx, id, fl.threadID, seq)
		if err != nil {
			return fmt.Errorf("fetch html thread: %w", err)
		}
		if asJSON {
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(resp)
		}
		return printHTMLThreadDetail(stdout, resp)
	}

	listOpts := hubclient.HTMLDiscussionListOptions{}
	if fl.closed {
		listOpts.State = artifacts.HTMLThreadStateClosed
	}
	if fl.detached {
		listOpts.Location = "detached"
	}
	resp, err := svc.GetHTMLDiscussionFiltered(ctx, id, seq, listOpts)
	if err != nil {
		return fmt.Errorf("fetch html discussion: %w", err)
	}
	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(resp)
	}
	return printHTMLDiscussionSummary(stdout, resp)
}

type htmlCLIMentionExclusion struct {
	Kind   string `json:"kind"`
	Ref    string `json:"ref"`
	Reason string `json:"reason"`
}

type htmlCLIMentionPlan struct {
	Eligible  []artifacts.MentionsCheckRecipient `json:"eligible"`
	Excluded  []htmlCLIMentionExclusion          `json:"excluded"`
	Truncated bool                               `json:"truncated,omitempty"`
}

func parseTypedMentionFlag(raw string) (artifacts.MentionPrincipalRef, error) {
	raw = strings.TrimSpace(raw)
	kind, ref, ok := strings.Cut(raw, ":")
	kind = strings.TrimSpace(kind)
	ref = strings.TrimSpace(ref)
	if !ok || (kind != artifacts.PrincipalKindUser && kind != artifacts.PrincipalKindAgent) || ref == "" {
		return artifacts.MentionPrincipalRef{}, fmt.Errorf("invalid --mention %q: expected <user|agent>:<id>", raw)
	}
	return artifacts.MentionPrincipalRef{Kind: kind, Ref: ref}, nil
}

func resolveHTMLCLIMentions(ctx context.Context, svc hubclient.ArtifactService, artifactID string, seq int, fl htmlCommentsFlags) (*htmlCLIMentionPlan, error) {
	seen := make(map[string]bool)
	principals := make([]artifacts.MentionPrincipalRef, 0, len(fl.mentions)+1)
	addPrincipal := func(p artifacts.MentionPrincipalRef) {
		k := artifacts.PrincipalRef(p.Kind, p.Ref)
		if seen[k] {
			return
		}
		seen[k] = true
		principals = append(principals, p)
	}

	if fl.mentionAuthor {
		if fl.threadID == "" || fl.replyToID == "" {
			return nil, fmt.Errorf("--mention-author requires --thread and --reply-to naming the specific comment being answered")
		}
		th, err := svc.GetHTMLThread(ctx, artifactID, fl.threadID, seq)
		if err != nil {
			return nil, fmt.Errorf("fetch thread for --mention-author: %w", err)
		}
		var target *hubclient.HTMLCommentDTO
		for i := range th.Comments {
			if th.Comments[i].ID == fl.replyToID {
				target = &th.Comments[i]
				break
			}
		}
		if target == nil {
			return nil, fmt.Errorf("--reply-to comment %s not found in thread %s", fl.replyToID, fl.threadID)
		}
		addPrincipal(artifacts.MentionPrincipalRef{Kind: target.AuthorKind, Ref: target.AuthorRef})
	}

	for _, raw := range fl.mentions {
		p, err := parseTypedMentionFlag(raw)
		if err != nil {
			return nil, err
		}
		addPrincipal(p)
	}

	plan := &htmlCLIMentionPlan{
		Eligible: []artifacts.MentionsCheckRecipient{},
		Excluded: []htmlCLIMentionExclusion{},
	}
	if len(principals) == 0 {
		return plan, nil
	}
	if len(principals) > artifacts.MaxHTMLMentionRecipients {
		plan.Truncated = true
		return plan, nil
	}

	checkResp, err := svc.CheckArtifactMentions(ctx, artifactID, principals)
	if err != nil {
		return nil, fmt.Errorf("check mentions: %w", err)
	}
	plan.Truncated = checkResp.Truncated

	unresolvedSet := make(map[string]bool, len(checkResp.Unresolved))
	for _, u := range checkResp.Unresolved {
		unresolvedSet[strings.ToLower(strings.TrimSpace(u))] = true
	}
	byKey := make(map[string]artifacts.MentionsCheckRecipient, len(checkResp.Recipients))
	for _, r := range checkResp.Recipients {
		byKey[artifacts.PrincipalRef(r.Kind, r.Ref)] = r
	}

	for _, p := range principals {
		key := artifacts.PrincipalRef(p.Kind, p.Ref)
		if unresolvedSet[strings.ToLower(key)] {
			plan.Excluded = append(plan.Excluded, htmlCLIMentionExclusion{Kind: p.Kind, Ref: p.Ref, Reason: "unresolved"})
			continue
		}
		rec, ok := byKey[key]
		if !ok {
			// CheckArtifactMentions omits self from both Recipients and Unresolved.
			plan.Excluded = append(plan.Excluded, htmlCLIMentionExclusion{Kind: p.Kind, Ref: p.Ref, Reason: "self"})
			continue
		}
		if rec.AccountStatus != "" && rec.AccountStatus != "active" {
			plan.Excluded = append(plan.Excluded, htmlCLIMentionExclusion{Kind: p.Kind, Ref: p.Ref, Reason: "inactive"})
			continue
		}
		if !rec.CanRead || rec.Status != "will_notify" {
			plan.Excluded = append(plan.Excluded, htmlCLIMentionExclusion{Kind: p.Kind, Ref: p.Ref, Reason: "no_access"})
			continue
		}
		plan.Eligible = append(plan.Eligible, rec)
	}
	return plan, nil
}

func prependHTMLCLIMentions(body string, eligible []artifacts.MentionsCheckRecipient) (string, []artifacts.HTMLMention, error) {
	if len(eligible) == 0 {
		return body, nil, nil
	}
	var prefix strings.Builder
	spans := make([]artifacts.HTMLMention, 0, len(eligible))
	runeOffset := 0
	for i, r := range eligible {
		if i > 0 {
			prefix.WriteByte(' ')
			runeOffset++
		}
		label := strings.TrimSpace(safeText(r.DisplayName))
		if label == "" || strings.Contains(label, "@") {
			if r.Kind == artifacts.PrincipalKindAgent {
				label = "agent"
			} else {
				label = "user"
			}
		}
		token := "@" + label
		start := runeOffset
		end := start + utf8.RuneCountInString(token)
		prefix.WriteString(token)
		spans = append(spans, artifacts.HTMLMention{
			Kind:  r.Kind,
			Ref:   r.Ref,
			Start: start,
			End:   end,
		})
		runeOffset = end
	}
	composed := prefix.String() + "\n" + body
	if utf8.RuneCountInString(composed) > artifacts.MaxHTMLCommentBodyRunes {
		return "", nil, fmt.Errorf("reply body with mentions exceeds maximum length of %d characters", artifacts.MaxHTMLCommentBodyRunes)
	}
	return composed, spans, nil
}

func printHTMLMentionPreview(out io.Writer, plan *htmlCLIMentionPlan, asJSON bool) error {
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(plan)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Eligible recipients (%d):\n", len(plan.Eligible))
	for _, r := range plan.Eligible {
		fmt.Fprintf(&b, "  - %s (%s:%s)\n", safeText(r.DisplayName), safeText(r.Kind), safeText(r.Ref))
	}
	if len(plan.Excluded) > 0 {
		fmt.Fprintf(&b, "Excluded (%d):\n", len(plan.Excluded))
		for _, ex := range plan.Excluded {
			fmt.Fprintf(&b, "  - %s:%s (%s)\n", safeText(ex.Kind), safeText(ex.Ref), safeText(ex.Reason))
		}
	}
	if plan.Truncated {
		b.WriteString("Warning: mention list truncated (maximum 10 distinct recipients).\n")
	}
	_, err := io.WriteString(out, b.String())
	return err
}

func htmlAuthorLabel(kind, ref, displayName string) string {
	if displayName != "" {
		return displayName
	}
	if ref != "" {
		return kind + ":" + ref
	}
	return kind
}

func printHTMLCommentsLookup(out io.Writer, resp *hubclient.HTMLCommentsLookupResponse) error {
	var b strings.Builder
	fmt.Fprintf(&b, "%s  (%d %s)\n",
		safeText(artifacts.FormatRef(resp.ArtifactID, resp.ViewedSeq)),
		len(resp.Comments), pluralWord(len(resp.Comments), "comment"))
	if len(resp.Comments) == 0 {
		b.WriteString("\nNo matching comments.\n")
		_, err := io.WriteString(out, b.String())
		return err
	}
	// Group by thread preserving first-seen order.
	order := []string{}
	grouped := map[string][]hubclient.HTMLCommentLookupDTO{}
	for _, c := range resp.Comments {
		if _, ok := grouped[c.ThreadID]; !ok {
			order = append(order, c.ThreadID)
		}
		grouped[c.ThreadID] = append(grouped[c.ThreadID], c)
	}
	for _, tid := range order {
		items := grouped[tid]
		first := items[0]
		target := safeText(first.File)
		if first.Tag != "" {
			target += " #" + safeText(first.Tag)
		}
		fmt.Fprintf(&b, "\nThread %s  (%s, v%d, %s)\n", safeText(tid), target, first.OriginalSeq, safeText(first.State))
		for _, c := range items {
			who := htmlAuthorLabel(c.AuthorKind, c.AuthorRef, c.AuthorDisplayName)
			fmt.Fprintf(&b, "  [%d] %s  by %s, %s\n", c.Ordinal, safeText(c.CommentID), safeText(who), clitime.Format(c.PostedAt, clitime.Minute))
			fmt.Fprintf(&b, "      %s\n", commentText(c.Body, "      "))
		}
	}
	_, err := io.WriteString(out, b.String())
	return err
}

func printHTMLThreadDetail(out io.Writer, resp *hubclient.HTMLThreadDetailResponse) error {
	var b strings.Builder
	target := safeText(resp.Anchor.File)
	if resp.FollowingTag != "" {
		target += " #" + safeText(resp.FollowingTag)
	}
	fmt.Fprintf(&b, "Thread %s  (%s, v%d, %s, %s)\n",
		safeText(resp.ID), target, resp.OriginalSeq, safeText(resp.State), safeText(resp.Attachment))
	for _, c := range resp.Comments {
		who := htmlAuthorLabel(c.AuthorKind, c.AuthorRef, c.AuthorDisplayName)
		fmt.Fprintf(&b, "\n  [%d] %s  by %s, %s\n", c.Ordinal, safeText(c.ID), safeText(who), clitime.Format(c.PostedAt, clitime.Minute))
		if c.ReplyToID != "" {
			fmt.Fprintf(&b, "      reply to %s\n", safeText(c.ReplyToID))
		}
		fmt.Fprintf(&b, "      %s\n", commentText(c.Body, "      "))
	}
	_, err := io.WriteString(out, b.String())
	return err
}

func printHTMLDiscussionSummary(out io.Writer, resp *hubclient.HTMLDiscussionResponse) error {
	var b strings.Builder
	fmt.Fprintf(&b, "%s  HTML discussion (rev %d, %d %s)\n",
		safeText(artifacts.FormatRef(resp.ArtifactID, resp.ViewedSeq)),
		resp.Revision, len(resp.Threads), pluralWord(len(resp.Threads), "thread"))
	if len(resp.Threads) == 0 {
		b.WriteString("\nNo threads.\n")
		_, err := io.WriteString(out, b.String())
		return err
	}
	for _, t := range resp.Threads {
		who := htmlAuthorLabel(t.Root.AuthorKind, t.Root.AuthorRef, t.Root.AuthorDisplayName)
		target := safeText(t.Anchor.File)
		if t.FollowingTag != "" {
			target += " #" + safeText(t.FollowingTag)
		}
		fmt.Fprintf(&b, "\nThread %s  (%s, %s, %d replies)\n", safeText(t.ID), target, safeText(t.Attachment), t.ReplyCount)
		fmt.Fprintf(&b, "  %s  by %s, %s\n", safeText(t.Root.ID), safeText(who), clitime.Format(t.Root.PostedAt, clitime.Minute))
		fmt.Fprintf(&b, "  %s\n", commentText(t.Root.Body, "  "))
	}
	_, err := io.WriteString(out, b.String())
	return err
}

func pluralWord(n int, singular string) string {
	if n == 1 {
		return singular
	}
	return singular + "s"
}
