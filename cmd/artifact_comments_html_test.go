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
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
)

type stubHTMLArtifactService struct {
	hubclient.ArtifactService
	disc         *hubclient.HTMLDiscussionResponse
	lastListOpts hubclient.HTMLDiscussionListOptions
	thread       *hubclient.HTMLThreadDetailResponse
	lookup       *hubclient.HTMLCommentsLookupResponse
	checkResp    *artifacts.MentionsCheckResponse
	checkedRefs  []artifacts.MentionPrincipalRef
	createReq    *hubclient.CreateHTMLPendingRequest
	submitReq    *hubclient.SubmitHTMLDiscussionRequest
	associateReq *hubclient.AssociateHTMLThreadTagRequest
	associateTID string
	pendingID    string
}

func (s *stubHTMLArtifactService) GetHTMLDiscussion(_ context.Context, _ string, _ int) (*hubclient.HTMLDiscussionResponse, error) {
	return s.disc, nil
}

func (s *stubHTMLArtifactService) GetHTMLDiscussionFiltered(_ context.Context, _ string, _ int, opts hubclient.HTMLDiscussionListOptions) (*hubclient.HTMLDiscussionResponse, error) {
	s.lastListOpts = opts
	return s.disc, nil
}

func (s *stubHTMLArtifactService) CheckArtifactMentions(_ context.Context, _ string, principals []artifacts.MentionPrincipalRef) (*artifacts.MentionsCheckResponse, error) {
	s.checkedRefs = principals
	if s.checkResp != nil {
		return s.checkResp, nil
	}
	return &artifacts.MentionsCheckResponse{
		Recipients: []artifacts.MentionsCheckRecipient{},
		Unresolved: []string{},
	}, nil
}

func (s *stubHTMLArtifactService) GetHTMLThread(_ context.Context, _, _ string, _ int) (*hubclient.HTMLThreadDetailResponse, error) {
	return s.thread, nil
}

func (s *stubHTMLArtifactService) GetHTMLCommentsByIDs(_ context.Context, _ string, _ int, _ []string) (*hubclient.HTMLCommentsLookupResponse, error) {
	return s.lookup, nil
}

func (s *stubHTMLArtifactService) CreateHTMLPending(_ context.Context, _ string, req *hubclient.CreateHTMLPendingRequest) (*hubclient.HTMLPendingItem, error) {
	s.createReq = req
	return &hubclient.HTMLPendingItem{
		ID:        s.pendingID,
		ViewedSeq: req.ViewedSeq,
		Rev:       1,
		ThreadID:  req.ThreadID,
		ReplyToID: req.ReplyToID,
		Body:      req.Body,
	}, nil
}

func (s *stubHTMLArtifactService) SubmitHTMLDiscussion(_ context.Context, _ string, req *hubclient.SubmitHTMLDiscussionRequest) (*hubclient.SubmitHTMLDiscussionResponse, error) {
	s.submitReq = req
	return &hubclient.SubmitHTMLDiscussionResponse{
		CommentIDs: []string{s.pendingID},
		ThreadIDs:  []string{s.createReq.ThreadID},
		Revision:   4,
		ViewedSeq:  req.ViewedSeq,
		Delivery:   "none",
	}, nil
}

func (s *stubHTMLArtifactService) AssociateHTMLThreadTag(_ context.Context, artID, threadID string, req *hubclient.AssociateHTMLThreadTagRequest) (*hubclient.AssociateHTMLThreadTagResponse, error) {
	s.associateTID = threadID
	s.associateReq = req
	return &hubclient.AssociateHTMLThreadTagResponse{
		ArtifactID:       artID,
		Revision:         5,
		CurrentSeq:       req.TargetSeq,
		ViewedSeq:        req.TargetSeq,
		ID:               threadID,
		OriginalSeq:      1,
		FollowingTag:     req.Tag,
		FollowingFromSeq: req.TargetSeq,
		State:            "open",
		Attachment:       "attached",
		Rev:              req.ExpectedRev + 1,
	}, nil
}

func TestRunHTMLCommentsReadAndReply(t *testing.T) {
	artID := uuid.NewString()
	threadID := uuid.NewString()
	rootID := uuid.NewString()
	replyID := uuid.NewString()
	ref := "scion://artifact/" + artID + "@1"

	stub := &stubHTMLArtifactService{
		pendingID: replyID,
		disc: &hubclient.HTMLDiscussionResponse{
			ArtifactID: artID,
			Revision:   1,
			CurrentSeq: 1,
			ViewedSeq:  1,
		},
		lookup: &hubclient.HTMLCommentsLookupResponse{
			ArtifactID: artID,
			ViewedSeq:  1,
			Comments: []hubclient.HTMLCommentLookupDTO{{
				CommentID:         rootID,
				ThreadID:          threadID,
				OriginalSeq:       1,
				ViewedSeq:         1,
				Ordinal:           1,
				State:             "open",
				File:              "index.html",
				Tag:               "pricing-annual",
				AuthorKind:        "user",
				AuthorRef:         "u1",
				AuthorDisplayName: "Ada",
				Body:              "Show the renewal date here",
				PostedAt:          time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC),
			}},
		},
	}

	// Unpinned ref is rejected.
	var out bytes.Buffer
	if err := runHTMLComments(context.Background(), stub, &out, "scion://artifact/"+artID, htmlCommentsFlags{html: true}, false); err == nil {
		t.Fatal("expected error for unpinned ref in --html mode")
	}

	// Read by --comment.
	out.Reset()
	if err := runHTMLComments(context.Background(), stub, &out, ref, htmlCommentsFlags{
		html:     true,
		comments: []string{rootID},
	}, false); err != nil {
		t.Fatalf("read --comment: %v", err)
	}
	if !strings.Contains(out.String(), "Show the renewal date here") || !strings.Contains(out.String(), "#pricing-annual") {
		t.Fatalf("unexpected --comment output:\n%s", out.String())
	}

	// Reply with --body-file and --operation-id derives two distinct deterministic UUIDs.
	bodyPath := filepath.Join(t.TempDir(), "reply.txt")
	if err := os.WriteFile(bodyPath, []byte("Added renewal date to the annual card.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	opID := uuid.NewString()
	out.Reset()
	if err := runHTMLComments(context.Background(), stub, &out, ref, htmlCommentsFlags{
		html:        true,
		threadID:    threadID,
		replyToID:   rootID,
		bodyFile:    bodyPath,
		operationID: opID,
	}, true); err != nil {
		t.Fatalf("reply mode: %v", err)
	}
	if stub.createReq == nil || stub.submitReq == nil {
		t.Fatalf("expected both CreateHTMLPending and SubmitHTMLDiscussion calls")
	}
	if stub.createReq.OperationID == stub.submitReq.OperationID {
		t.Fatalf("create and submit operation IDs must be distinct: %s", stub.createReq.OperationID)
	}
	if stub.createReq.OperationID == opID || stub.submitReq.OperationID == opID {
		t.Fatalf("derived operation IDs should differ from raw input UUID")
	}
	var res map[string]any
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatalf("unmarshal reply JSON: %v", err)
	}
	if res["commentId"] != replyID {
		t.Fatalf("reply JSON commentId = %v, want %s", res["commentId"], replyID)
	}
	_ = artifacts.FeatureHTMLReviews
}

func TestRunHTMLCommentsAssociateTag(t *testing.T) {
	artID := uuid.NewString()
	threadID := uuid.NewString()
	refV2 := "scion://artifact/" + artID + "@2"
	stub := &stubHTMLArtifactService{}

	// Mutual exclusion: reply + associate-tag fails.
	var out bytes.Buffer
	if err := runHTMLComments(context.Background(), stub, &out, refV2, htmlCommentsFlags{
		html:             true,
		threadID:         threadID,
		bodyFile:         "reply.txt",
		associateTag:     "forecast",
		file:             "index.html",
		expectedRevision: 1,
	}, false); err == nil {
		t.Fatal("expected error when combining --body-file and --associate-tag")
	}

	// Mutual exclusion: --comment + --associate-tag fails.
	if err := runHTMLComments(context.Background(), stub, &out, refV2, htmlCommentsFlags{
		html:             true,
		threadID:         threadID,
		comments:         []string{uuid.NewString()},
		associateTag:     "forecast",
		file:             "index.html",
		expectedRevision: 1,
	}, false); err == nil {
		t.Fatal("expected error when combining --comment and --associate-tag")
	}

	// Missing required flags fail.
	if err := runHTMLComments(context.Background(), stub, &out, refV2, htmlCommentsFlags{
		html:         true,
		threadID:     threadID,
		associateTag: "forecast",
	}, false); err == nil {
		t.Fatal("expected error when --file and --expected-revision are omitted")
	}

	// Happy path calls only AssociateHTMLThreadTag with pinned seq.
	out.Reset()
	if err := runHTMLComments(context.Background(), stub, &out, refV2, htmlCommentsFlags{
		html:             true,
		threadID:         threadID,
		associateTag:     "forecast",
		file:             "pricing.html",
		expectedRevision: 1,
	}, false); err != nil {
		t.Fatalf("associate tag: %v", err)
	}
	if stub.associateReq == nil || stub.associateTID != threadID {
		t.Fatalf("expected AssociateHTMLThreadTag call for thread %s", threadID)
	}
	if stub.associateReq.TargetSeq != 2 || stub.associateReq.Tag != "forecast" || stub.associateReq.File != "pricing.html" || stub.associateReq.ExpectedRev != 1 {
		t.Fatalf("unexpected associate request: %+v", stub.associateReq)
	}
	if !strings.Contains(out.String(), "#forecast") || !strings.Contains(out.String(), "since v2") {
		t.Fatalf("unexpected output: %s", out.String())
	}
}

func TestRunHTMLCommentsPhase4FiltersAndMentions(t *testing.T) {
	artID := uuid.NewString()
	threadID := uuid.NewString()
	rootID := uuid.NewString()
	followUpID := uuid.NewString()
	replyID := uuid.NewString()
	ref := "scion://artifact/" + artID + "@1"

	stub := &stubHTMLArtifactService{
		pendingID: replyID,
		disc: &hubclient.HTMLDiscussionResponse{
			ArtifactID: artID,
			Revision:   2,
			CurrentSeq: 1,
			ViewedSeq:  1,
		},
		thread: &hubclient.HTMLThreadDetailResponse{
			ArtifactID: artID,
			ID:         threadID,
			Comments: []hubclient.HTMLCommentDTO{
				{ID: rootID, ThreadID: threadID, Ordinal: 1, AuthorKind: "user", AuthorRef: "user-root", AuthorDisplayName: "Root Ada"},
				{ID: followUpID, ThreadID: threadID, Ordinal: 2, AuthorKind: "user", AuthorRef: "user-bo", AuthorDisplayName: "Bo Followup"},
			},
		},
		checkResp: &artifacts.MentionsCheckResponse{
			Recipients: []artifacts.MentionsCheckRecipient{
				{Kind: "user", Ref: "user-bo", DisplayName: "Bo Followup", Status: "will_notify", CanRead: true},
				{Kind: "agent", Ref: "agent-helper", DisplayName: "Helper Bot", Status: "will_notify", CanRead: true},
			},
			Unresolved: []string{},
		},
	}

	// 1. Filtered retrieval: --closed and --detached pass state=closed & location=detached.
	var out bytes.Buffer
	if err := runHTMLComments(context.Background(), stub, &out, ref, htmlCommentsFlags{
		html:     true,
		closed:   true,
		detached: true,
	}, false); err != nil {
		t.Fatalf("filtered list: %v", err)
	}
	if stub.lastListOpts.State != artifacts.HTMLThreadStateClosed || stub.lastListOpts.Location != "detached" {
		t.Fatalf("lastListOpts = %+v, want State=closed Location=detached", stub.lastListOpts)
	}

	// 2. --closed/--detached rejected with --thread.
	if err := runHTMLComments(context.Background(), stub, &out, ref, htmlCommentsFlags{
		html:     true,
		threadID: threadID,
		closed:   true,
	}, false); err == nil {
		t.Fatal("expected error combining --closed and --thread")
	}

	// 3. MR-01: --mention-author resolves the specific --reply-to comment author (user-bo, NOT root user-root),
	// deduplicates with explicit --mention user:user-bo, and prepends server-resolved @DisplayName spans.
	bodyPath := filepath.Join(t.TempDir(), "reply.txt")
	if err := os.WriteFile(bodyPath, []byte("Fixed the spacing on the card.\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Read-only --preview-mentions prints recipients without posting.
	out.Reset()
	if err := runHTMLComments(context.Background(), stub, &out, ref, htmlCommentsFlags{
		html:            true,
		threadID:        threadID,
		replyToID:       followUpID,
		mentions:        []string{"user:user-bo", "agent:agent-helper"},
		mentionAuthor:   true,
		previewMentions: true,
	}, false); err != nil {
		t.Fatalf("preview-mentions: %v", err)
	}
	if stub.createReq != nil {
		t.Fatal("--preview-mentions must not create pending items or post")
	}
	if !strings.Contains(out.String(), "Bo Followup") || !strings.Contains(out.String(), "Helper Bot") {
		t.Fatalf("unexpected preview output:\n%s", out.String())
	}
	if len(stub.checkedRefs) != 2 {
		t.Fatalf("expected deduplicated checkedRefs len 2, got %+v", stub.checkedRefs)
	}

	// Actual reply with --mention-author + --mention posts structured spans.
	out.Reset()
	if err := runHTMLComments(context.Background(), stub, &out, ref, htmlCommentsFlags{
		html:          true,
		threadID:      threadID,
		replyToID:     followUpID,
		bodyFile:      bodyPath,
		operationID:   uuid.NewString(),
		mentions:      []string{"user:user-bo", "agent:agent-helper"},
		mentionAuthor: true,
	}, false); err != nil {
		t.Fatalf("reply with mentions: %v", err)
	}
	if stub.createReq == nil || len(stub.createReq.Mentions) != 2 {
		t.Fatalf("expected 2 structured mentions on CreateHTMLPendingRequest, got %+v", stub.createReq)
	}
	wantPrefix := "@Bo Followup @Helper Bot\nFixed the spacing on the card."
	if stub.createReq.Body != wantPrefix {
		t.Fatalf("composed body = %q, want %q", stub.createReq.Body, wantPrefix)
	}
	runes := []rune(stub.createReq.Body)
	m0 := stub.createReq.Mentions[0]
	m1 := stub.createReq.Mentions[1]
	if string(runes[m0.Start:m0.End]) != "@Bo Followup" || m0.Kind != "user" || m0.Ref != "user-bo" {
		t.Fatalf("unexpected mention[0]: %+v -> %q", m0, string(runes[m0.Start:m0.End]))
	}
	if string(runes[m1.Start:m1.End]) != "@Helper Bot" || m1.Kind != "agent" || m1.Ref != "agent-helper" {
		t.Fatalf("unexpected mention[1]: %+v -> %q", m1, string(runes[m1.Start:m1.End]))
	}

	// 4. Fail closed when a mentioned principal lacks read access.
	stub.createReq = nil
	stub.checkResp = &artifacts.MentionsCheckResponse{
		Recipients: []artifacts.MentionsCheckRecipient{
			{Kind: "user", Ref: "user-noaccess", DisplayName: "No Access", Status: "no_access", CanRead: false},
		},
		Unresolved: []string{},
	}
	if err := runHTMLComments(context.Background(), stub, &out, ref, htmlCommentsFlags{
		html:        true,
		threadID:    threadID,
		replyToID:   followUpID,
		bodyFile:    bodyPath,
		operationID: uuid.NewString(),
		mentions:    []string{"user:user-noaccess"},
	}, false); err == nil {
		t.Fatal("expected error when posting with no_access mention")
	}
	if stub.createReq != nil {
		t.Fatal("must not call CreateHTMLPending when mention check fails")
	}

	// 5. Self-mention (omitted from both Recipients and Unresolved) is excluded cleanly without failing.
	stub.checkResp = &artifacts.MentionsCheckResponse{
		Recipients: []artifacts.MentionsCheckRecipient{},
		Unresolved: []string{},
	}
	if err := runHTMLComments(context.Background(), stub, &out, ref, htmlCommentsFlags{
		html:        true,
		threadID:    threadID,
		replyToID:   followUpID,
		bodyFile:    bodyPath,
		operationID: uuid.NewString(),
		mentions:    []string{"user:self-user"},
	}, false); err != nil {
		t.Fatalf("self-mention should not fail closed: %v", err)
	}
	if stub.createReq == nil || len(stub.createReq.Mentions) != 0 {
		t.Fatalf("self-mention should post 0 mentions, got %+v", stub.createReq)
	}
}

func TestHTMLCLIMentionsEmailFallbackAndStdoutSanitization(t *testing.T) {
	// Email addresses, empty names, and bidi/control runes must never be
	// persisted into shared comment bodies or written unsanitized to stdout.
	body, spans, err := prependHTMLCLIMentions("Please review.", []artifacts.MentionsCheckRecipient{
		{Kind: artifacts.PrincipalKindUser, Ref: "u-email", DisplayName: "ada@example.com"},
		{Kind: artifacts.PrincipalKindAgent, Ref: "a-empty", DisplayName: ""},
		{Kind: artifacts.PrincipalKindUser, Ref: "u-bidi", DisplayName: "Bo\u202e\x1b[31mSmith"},
	})
	if err != nil {
		t.Fatalf("prependHTMLCLIMentions: %v", err)
	}
	if strings.Contains(body, "ada@example.com") || strings.Contains(body, "u-email") || strings.Contains(body, "a-empty") {
		t.Fatalf("body leaked email or raw ref: %q", body)
	}
	if strings.Contains(body, "\u202e") || strings.Contains(body, "\x1b") {
		t.Fatalf("body retained control/bidi characters: %q", body)
	}
	if !strings.HasPrefix(body, "@user @agent @Bo") {
		t.Fatalf("unexpected fallback prefix: %q", body)
	}
	if len(spans) != 3 {
		t.Fatalf("len(spans) = %d, want 3", len(spans))
	}
	runes := []rune(body)
	if got := string(runes[spans[0].Start:spans[0].End]); got != "@user" {
		t.Fatalf("span[0] = %q, want @user", got)
	}
	if got := string(runes[spans[1].Start:spans[1].End]); got != "@agent" {
		t.Fatalf("span[1] = %q, want @agent", got)
	}

	// Stdout confirmation must sanitize control and bidi characters in DisplayName.
	artID := uuid.NewString()
	threadID := uuid.NewString()
	replyID := uuid.NewString()
	ref := "scion://artifact/" + artID + "@1"
	bodyPath := filepath.Join(t.TempDir(), "reply.txt")
	if err := os.WriteFile(bodyPath, []byte("Fixed.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stub := &stubHTMLArtifactService{
		pendingID: replyID,
		disc: &hubclient.HTMLDiscussionResponse{
			ArtifactID: artID,
			Revision:   1,
			CurrentSeq: 1,
			ViewedSeq:  1,
		},
		checkResp: &artifacts.MentionsCheckResponse{
			Recipients: []artifacts.MentionsCheckRecipient{
				{Kind: "user", Ref: "u-ctrl", DisplayName: "Ada\u202e\x1b[31mLovelace", Status: "will_notify", CanRead: true},
			},
			Unresolved: []string{},
		},
	}
	var out bytes.Buffer
	if err := runHTMLComments(context.Background(), stub, &out, ref, htmlCommentsFlags{
		html:        true,
		threadID:    threadID,
		bodyFile:    bodyPath,
		operationID: uuid.NewString(),
		mentions:    []string{"user:u-ctrl"},
	}, false); err != nil {
		t.Fatalf("runHTMLComments: %v", err)
	}
	gotOut := out.String()
	if strings.Contains(gotOut, "\u202e") || strings.Contains(gotOut, "\x1b") {
		t.Fatalf("stdout leaked control/bidi runes: %q", gotOut)
	}
	if !strings.Contains(gotOut, "notified: Ada") {
		t.Fatalf("stdout missing sanitized notified name: %q", gotOut)
	}
}
