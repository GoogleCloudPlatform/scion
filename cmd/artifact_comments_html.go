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

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
)

type htmlCommentsFlags struct {
	html           bool
	comments       []string
	threadID       string
	replyToID      string
	bodyFile       string
	operationID    string
	checkedAgainst int
}

var artifactCommentsHTMLFlags htmlCommentsFlags

func init() {
	f := artifactCommentsCmd.Flags()
	f.BoolVar(&artifactCommentsHTMLFlags.html, "html", false, "Read or reply to HTML artifact discussion comments (requires a pinned scion://artifact/<id>@<seq> reference)")
	f.StringSliceVar(&artifactCommentsHTMLFlags.comments, "comment", nil, "Comment ID to retrieve in --html mode (repeatable)")
	f.StringVar(&artifactCommentsHTMLFlags.threadID, "thread", "", "Thread ID to retrieve or reply to in --html mode")
	f.StringVar(&artifactCommentsHTMLFlags.replyToID, "reply-to", "", "Comment ID being answered when replying in --html mode")
	f.StringVar(&artifactCommentsHTMLFlags.bodyFile, "body-file", "", "Path to plain-text reply body file (reply mode in --html)")
	f.StringVar(&artifactCommentsHTMLFlags.operationID, "operation-id", "", "UUID for idempotent reply submission in --html mode")
	f.IntVar(&artifactCommentsHTMLFlags.checkedAgainst, "checked-against", 0, "Current publication sequence when replying to an earlier version in --html mode")
}

func (fl htmlCommentsFlags) hasHTMLOnlyFlags() bool {
	return len(fl.comments) > 0 || fl.threadID != "" || fl.replyToID != "" || fl.bodyFile != "" || fl.operationID != "" || fl.checkedAgainst > 0
}

func runHTMLComments(ctx context.Context, svc hubclient.ArtifactService, stdout io.Writer, ref string, fl htmlCommentsFlags, asJSON bool) error {
	id, seq, err := artifacts.ParseRef(ref)
	if err != nil {
		return err
	}
	if seq <= 0 {
		return fmt.Errorf("--html requires a pinned artifact reference (scion://artifact/%s@<seq>)", id)
	}

	isReply := fl.bodyFile != ""
	if isReply {
		if len(fl.comments) > 0 {
			return fmt.Errorf("--body-file (reply mode) and --comment (read mode) are mutually exclusive")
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
			return enc.Encode(map[string]any{
				"artifactId": id,
				"viewedSeq":  sub.ViewedSeq,
				"threadId":   fl.threadID,
				"commentId":  postedID,
				"revision":   sub.Revision,
				"delivery":   sub.Delivery,
				"replayed":   sub.Replayed,
			})
		}
		_, err = fmt.Fprintf(stdout, "Posted reply %s on thread %s (%s, rev %d)\n",
			postedID, fl.threadID, artifacts.FormatRef(id, sub.ViewedSeq), sub.Revision)
		return err
	}

	// Read mode.
	if fl.replyToID != "" || fl.operationID != "" || fl.checkedAgainst > 0 {
		return fmt.Errorf("--reply-to, --operation-id, and --checked-against require --body-file")
	}
	if len(fl.comments) > 0 && fl.threadID != "" {
		return fmt.Errorf("--comment and --thread are mutually exclusive in read mode")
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

	resp, err := svc.GetHTMLDiscussion(ctx, id, seq)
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
