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
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
)

func TestFormatOwnerNoticeTextNeverClaimsNewVersion(t *testing.T) {
	artID := "11111111-1111-1111-1111-111111111111"
	cid := "22222222-2222-2222-2222-222222222222"

	agentText := FormatOwnerNoticeText(artID, 3, []string{cid}, "Ada Lovelace", true)
	if !strings.Contains(agentText, "scion artifact comments --html scion://artifact/"+artID+"@3 --comment "+cid) {
		t.Fatalf("agent notice missing CLI retrieval hint: %s", agentText)
	}
	if !strings.Contains(agentText, "no new version was published") {
		t.Fatalf("agent notice should clarify no new version was published: %s", agentText)
	}

	userText := FormatOwnerNoticeText(artID, 3, []string{cid}, "Ada Lovelace", false)
	if !strings.Contains(userText, "Ada Lovelace posted 1 comment on HTML artifact "+artID+" (v3).") {
		t.Fatalf("unexpected user notice: %s", userText)
	}
}

func TestServeChangesImmediateGapLocalSignalAndRevocation(t *testing.T) {
	coord := NewCoordinator(NoticeDeps{})
	coord.SetIntervals(20*time.Millisecond, 30*time.Millisecond)

	var curRev atomic.Int64
	curRev.Store(2)
	var curSeq atomic.Int64
	curSeq.Store(1)
	var allowed atomic.Bool
	allowed.Store(true)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	req := httptest.NewRequest(http.MethodGet, "/api/v1/artifacts/a1/html-discussion/changes?after=1", nil).WithContext(ctx)
	rec := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		defer close(done)
		coord.ServeChanges(rec, req, artifacts.HTMLChangesStreamRequest{
			Artifact:      &artifacts.Artifact{ID: "a1"},
			AfterRevision: 1,
			InitialRev:    2,
			InitialSeq:    1,
			Reauthorize: func(context.Context) (bool, error) {
				return allowed.Load(), nil
			},
			ReadRevision: func(context.Context) (int64, int, error) {
				return curRev.Load(), int(curSeq.Load()), nil
			},
		})
	}()

	// Wait briefly for init + gap-closing revision 2, then bump to 3 and notify.
	time.Sleep(30 * time.Millisecond)
	curRev.Store(3)
	coord.NotifyArtifact("a1")

	time.Sleep(30 * time.Millisecond)
	// Revoke access: stream should emit revoked event and exit cleanly.
	allowed.Store(false)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ServeChanges did not exit after revocation")
	}

	body := rec.Body.String()
	if !strings.Contains(body, "event: init\ndata: {\"revision\":2,\"currentSeq\":1}") {
		t.Fatalf("missing init event in SSE body:\n%s", body)
	}
	if !strings.Contains(body, "event: revision\ndata: {\"revision\":2,\"currentSeq\":1}") {
		t.Fatalf("missing gap-closing revision 2 in SSE body:\n%s", body)
	}
	if !strings.Contains(body, "event: revision\ndata: {\"revision\":3,\"currentSeq\":1}") {
		t.Fatalf("missing local-commit revision 3 in SSE body:\n%s", body)
	}
	if !strings.Contains(body, "event: revoked\n") {
		t.Fatalf("missing revoked event in SSE body:\n%s", body)
	}
}
