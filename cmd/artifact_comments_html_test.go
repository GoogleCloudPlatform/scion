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
	thread       *hubclient.HTMLThreadDetailResponse
	lookup       *hubclient.HTMLCommentsLookupResponse
	createReq    *hubclient.CreateHTMLPendingRequest
	submitReq    *hubclient.SubmitHTMLDiscussionRequest
	associateReq *hubclient.AssociateHTMLThreadTagRequest
	associateTID string
	pendingID    string
}

func (s *stubHTMLArtifactService) GetHTMLDiscussion(_ context.Context, _ string, _ int) (*hubclient.HTMLDiscussionResponse, error) {
	return s.disc, nil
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
