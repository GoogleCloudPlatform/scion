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

//go:build !no_sqlite

package artifacts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/google/uuid"
)

// TestAppStore_PerViewerQuotasAndIdempotencyUnderConcurrency stresses
// per-viewer/artifact caps (max 5 unfinished, max 20/min rolling) and
// operationId idempotency/conflict under concurrent admission bursts.
func TestAppStore_PerViewerQuotasAndIdempotencyUnderConcurrency(t *testing.T) {
	for _, tb := range testBackends() {
		t.Run(tb.name, func(t *testing.T) {
			ctx := context.Background()
			db, _ := tb.open(t)
			st := NewStore(db, tb.driver)
			if err := st.Init(ctx); err != nil {
				t.Fatalf("Init: %v", err)
			}

			now := time.Now().UTC().Truncate(time.Microsecond)
			artID, verID := seedPublishedAppForTest(t, st, "proj-quota", "agent-quota", now)

			// 1. Concurrent burst of 12 distinct operationIds -> exactly 5 succeed
			// (MaxAppUnfinishedPerViewer), 7 fail with ErrAppQuotaExceeded.
			const burstN = 12
			var okCount, quotaCount, otherErrCount atomic.Int32
			admittedIDs := make([]string, burstN)
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i := 0; i < burstN; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-start
					req, replayed, err := st.AdmitAppRequest(ctx, AdmitAppRequestInput{
						ArtifactID:        artID,
						VersionID:         verID,
						Seq:               1,
						ProjectID:         "proj-quota",
						ViewerID:          "user-ada",
						TargetAgentID:     "agent-quota",
						ManifestDigest:    "digest-1",
						AuthoritySnapshot: `{"principalKind":"user","principalId":"user-ada","credentialKind":"session","projectId":"proj-quota"}`,
						OperationID:       uuid.NewString(),
						IntentDigest:      fmt.Sprintf("intent-burst-%d", idx),
						Action:            "explainVariance",
						InputJSON:         `{"quarter":"Q4"}`,
						Now:               now,
					})
					switch {
					case err == nil && !replayed:
						okCount.Add(1)
						admittedIDs[idx] = req.ID
					case errors.Is(err, ErrAppQuotaExceeded):
						quotaCount.Add(1)
					default:
						otherErrCount.Add(1)
						t.Errorf("burst[%d]: unexpected result req=%v replayed=%v err=%v", idx, req, replayed, err)
					}
				}(i)
			}
			close(start)
			wg.Wait()

			if okCount.Load() != MaxAppUnfinishedPerViewer {
				t.Fatalf("unfinished burst admitted = %d, want %d", okCount.Load(), MaxAppUnfinishedPerViewer)
			}
			if quotaCount.Load() != burstN-MaxAppUnfinishedPerViewer {
				t.Fatalf("unfinished burst quota-rejected = %d, want %d", quotaCount.Load(), burstN-MaxAppUnfinishedPerViewer)
			}
			if otherErrCount.Load() != 0 {
				t.Fatalf("unfinished burst unexpected errors = %d", otherErrCount.Load())
			}

			// Cancel the 5 unfinished rows so we can exercise the rolling 20/min cap.
			for _, id := range admittedIDs {
				if id == "" {
					continue
				}
				if ok, err := st.FailOrCancelAppRequest(ctx, id, 0, AppRequestStateCanceled, AppErrorAuthorityRevoked, now); err != nil || !ok {
					t.Fatalf("cancel %s: ok=%v err=%v", id, ok, err)
				}
			}

			// 2. Rolling 20/min cap: we already have 5 rows in this minute.
			// Admit 3 more batches of 5 (total 20) and cancel each batch, then
			// verify a concurrent burst of 5 more is 100% rejected by the 20/min cap.
			for batch := 0; batch < 3; batch++ {
				var batchIDs []string
				for j := 0; j < 5; j++ {
					r, _, err := st.AdmitAppRequest(ctx, AdmitAppRequestInput{
						ArtifactID:        artID,
						VersionID:         verID,
						Seq:               1,
						ProjectID:         "proj-quota",
						ViewerID:          "user-ada",
						TargetAgentID:     "agent-quota",
						ManifestDigest:    "digest-1",
						AuthoritySnapshot: `{"principalKind":"user","principalId":"user-ada","credentialKind":"session","projectId":"proj-quota"}`,
						OperationID:       uuid.NewString(),
						IntentDigest:      fmt.Sprintf("intent-min-%d-%d", batch, j),
						Action:            "explainVariance",
						InputJSON:         `{"quarter":"Q4"}`,
						Now:               now.Add(time.Duration(batch+1) * time.Second),
					})
					if err != nil {
						t.Fatalf("batch %d[%d] admit: %v", batch, j, err)
					}
					batchIDs = append(batchIDs, r.ID)
				}
				for _, id := range batchIDs {
					if ok, err := st.FailOrCancelAppRequest(ctx, id, 0, AppRequestStateCanceled, AppErrorAuthorityRevoked, now.Add(5*time.Second)); err != nil || !ok {
						t.Fatalf("cancel batch row %s: ok=%v err=%v", id, ok, err)
					}
				}
			}

			// Now at 20 rows in the rolling minute; all 5 concurrent attempts must fail with ErrAppQuotaExceeded.
			var capRejected atomic.Int32
			start2 := make(chan struct{})
			for i := 0; i < 5; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-start2
					_, _, err := st.AdmitAppRequest(ctx, AdmitAppRequestInput{
						ArtifactID:        artID,
						VersionID:         verID,
						Seq:               1,
						ProjectID:         "proj-quota",
						ViewerID:          "user-ada",
						TargetAgentID:     "agent-quota",
						ManifestDigest:    "digest-1",
						AuthoritySnapshot: `{"principalKind":"user","principalId":"user-ada","credentialKind":"session","projectId":"proj-quota"}`,
						OperationID:       uuid.NewString(),
						IntentDigest:      fmt.Sprintf("intent-over20-%d", idx),
						Action:            "explainVariance",
						InputJSON:         `{"quarter":"Q4"}`,
						Now:               now.Add(30 * time.Second),
					})
					if errors.Is(err, ErrAppQuotaExceeded) {
						capRejected.Add(1)
					} else {
						t.Errorf("over-20/min[%d]: err=%v, want ErrAppQuotaExceeded", idx, err)
					}
				}(i)
			}
			close(start2)
			wg.Wait()
			if capRejected.Load() != 5 {
				t.Fatalf("over-20/min rejected = %d, want 5", capRejected.Load())
			}

			// 3. Concurrent identical-operationId replay (using viewer user-bo so
			// user-ada's quota doesn't interfere): 10 goroutines, 1 created, 9 replayed, same ID.
			sameOpID := uuid.NewString()
			var createdCount, replayedCount atomic.Int32
			ids := make([]string, 10)
			start3 := make(chan struct{})
			for i := 0; i < 10; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-start3
					r, rep, err := st.AdmitAppRequest(ctx, AdmitAppRequestInput{
						ArtifactID:        artID,
						VersionID:         verID,
						Seq:               1,
						ProjectID:         "proj-quota",
						ViewerID:          "user-bo",
						TargetAgentID:     "agent-quota",
						ManifestDigest:    "digest-1",
						AuthoritySnapshot: `{"principalKind":"user","principalId":"user-bo","credentialKind":"session","projectId":"proj-quota"}`,
						OperationID:       sameOpID,
						IntentDigest:      "intent-same-op",
						Action:            "explainVariance",
						InputJSON:         `{"quarter":"Q4"}`,
						Now:               now,
					})
					if err != nil {
						t.Errorf("identical replay[%d]: unexpected err %v", idx, err)
						return
					}
					ids[idx] = r.ID
					if rep {
						replayedCount.Add(1)
					} else {
						createdCount.Add(1)
					}
				}(i)
			}
			close(start3)
			wg.Wait()
			if createdCount.Load() != 1 || replayedCount.Load() != 9 {
				t.Fatalf("identical opId burst: created=%d replayed=%d, want 1 and 9", createdCount.Load(), replayedCount.Load())
			}
			for i := 1; i < len(ids); i++ {
				if ids[i] != ids[0] {
					t.Fatalf("identical opId burst returned distinct request IDs: %q vs %q", ids[0], ids[i])
				}
			}

			// 4. Concurrent conflicting-intent on the same operationId -> exactly 1
			// succeeds, all other distinct intents return ErrConflict.
			conflictOpID := uuid.NewString()
			var conflictWin, conflictErr atomic.Int32
			start4 := make(chan struct{})
			for i := 0; i < 8; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-start4
					_, _, err := st.AdmitAppRequest(ctx, AdmitAppRequestInput{
						ArtifactID:        artID,
						VersionID:         verID,
						Seq:               1,
						ProjectID:         "proj-quota",
						ViewerID:          "user-bo",
						TargetAgentID:     "agent-quota",
						ManifestDigest:    "digest-1",
						AuthoritySnapshot: `{"principalKind":"user","principalId":"user-bo","credentialKind":"session","projectId":"proj-quota"}`,
						OperationID:       conflictOpID,
						IntentDigest:      fmt.Sprintf("intent-conflict-%d", idx),
						Action:            "explainVariance",
						InputJSON:         `{"quarter":"Q4"}`,
						Now:               now,
					})
					switch {
					case err == nil:
						conflictWin.Add(1)
					case errors.Is(err, ErrConflict):
						conflictErr.Add(1)
					default:
						t.Errorf("conflict burst[%d]: unexpected err %v", idx, err)
					}
				}(i)
			}
			close(start4)
			wg.Wait()
			if conflictWin.Load() != 1 || conflictErr.Load() != 7 {
				t.Fatalf("conflicting opId burst: win=%d conflict=%d, want 1 and 7", conflictWin.Load(), conflictErr.Load())
			}
		})
	}
}

// TestAppStore_OwnershipChangesMoveAndDeletionRaces verifies concurrent
// TransferOwner, moveArtifact (UpdateArtifact HomeGrant), and DeleteArtifact
// racing with admission, claim, relay reservation, and owner response:
// one-way invalidation, no reactivation on transfer/move back, and immediate purge.
func TestAppStore_OwnershipChangesMoveAndDeletionRaces(t *testing.T) {
	for _, tb := range testBackends() {
		t.Run(tb.name, func(t *testing.T) {
			ctx := context.Background()
			db, _ := tb.open(t)
			st := NewStore(db, tb.driver)
			if err := st.Init(ctx); err != nil {
				t.Fatalf("Init: %v", err)
			}

			now := time.Now().UTC().Truncate(time.Microsecond)

			// --- Subcase A: TransferOwner race + transfer back does NOT reactivate ---
			t.Run("transfer_owner_race_and_no_reactivation", func(t *testing.T) {
				artID, verID := seedPublishedAppForTest(t, st, "proj-tr", "agent-orig", now)
				seedReq, _, err := st.AdmitAppRequest(ctx, AdmitAppRequestInput{
					ArtifactID:        artID,
					VersionID:         verID,
					Seq:               1,
					ProjectID:         "proj-tr",
					ViewerID:          "user-ada",
					TargetAgentID:     "agent-orig",
					ManifestDigest:    "digest-1",
					AuthoritySnapshot: `{"principalKind":"user","principalId":"user-ada","credentialKind":"session","projectId":"proj-tr"}`,
					OperationID:       uuid.NewString(),
					IntentDigest:      "intent-tr-0",
					Action:            "explainVariance",
					InputJSON:         `{"quarter":"Q4"}`,
					Now:               now,
				})
				if err != nil {
					t.Fatalf("seed admit: %v", err)
				}

				start := make(chan struct{})
				var wg sync.WaitGroup
				var transferErr error

				// Concurrent TransferOwner -> agent-new
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					_, _, transferErr = st.TransferOwner(ctx, artID, TransferOptions{
						ExpectOwner: Owner{Kind: PrincipalKindAgent, Ref: "agent-orig"},
						To:          Owner{Kind: PrincipalKindAgent, Ref: "agent-new"},
						Sponsor:     "user-ada",
					}, &Actor{Kind: PrincipalKindUser, Ref: "admin-1", Authority: AuthorityOwner}, now.Add(time.Second))
				}()

				// Concurrent admissions, claims, relay reservations, and owner responses.
				for i := 0; i < 4; i++ {
					wg.Add(1)
					go func(idx int) {
						defer wg.Done()
						<-start
						_, _, _ = st.AdmitAppRequest(ctx, AdmitAppRequestInput{
							ArtifactID:        artID,
							VersionID:         verID,
							Seq:               1,
							ProjectID:         "proj-tr",
							ViewerID:          "user-ada",
							TargetAgentID:     "agent-orig",
							ManifestDigest:    "digest-1",
							AuthoritySnapshot: `{"principalKind":"user","principalId":"user-ada","credentialKind":"session","projectId":"proj-tr"}`,
							OperationID:       uuid.NewString(),
							IntentDigest:      fmt.Sprintf("intent-tr-race-%d", idx),
							Action:            "explainVariance",
							InputJSON:         `{"quarter":"Q4"}`,
							Now:               now.Add(time.Second),
						})
					}(i)
				}
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					if c, err := st.ClaimNextAppRequest(ctx, "agent-orig", "run-1", "broker-1", AppRequestLeaseTTL, now.Add(time.Second)); err == nil && c != nil {
						_, _, _ = st.ReserveAppRequestRelay(ctx, c.ID, c.DeliveryID, c.LeaseID, "broker-1", "run-1", now.Add(time.Second))
						_, _, _ = st.RespondAppRequest(ctx, artID, c.ID, "agent-orig", `{"explanation":"race"}`, "", ComputeAppResponseDigest(`{"explanation":"race"}`, "", ""), now.Add(time.Second))
					}
				}()

				close(start)
				wg.Wait()
				if transferErr != nil {
					t.Fatalf("TransferOwner: %v", transferErr)
				}

				// App version must be permanently disabled.
				appVer, err := st.GetAppVersionByID(ctx, verID)
				if err != nil {
					t.Fatalf("GetAppVersionByID: %v", err)
				}
				if appVer.DisabledAt == nil {
					t.Fatalf("expected app version disabled after TransferOwner")
				}

				// Seed request must be terminal (either completed before transfer or canceled by transfer).
				gotSeed, err := st.GetAppRequest(ctx, artID, seedReq.ID)
				if err != nil {
					t.Fatalf("GetAppRequest seed: %v", err)
				}
				if !IsTerminalAppRequestState(gotSeed.State) {
					t.Fatalf("seed request state = %q after TransferOwner, want terminal", gotSeed.State)
				}

				// Transfer ownership BACK to agent-orig -> app version MUST stay disabled (one-way invalidation).
				if _, _, err := st.TransferOwner(ctx, artID, TransferOptions{
					ExpectOwner: Owner{Kind: PrincipalKindAgent, Ref: "agent-new"},
					To:          Owner{Kind: PrincipalKindAgent, Ref: "agent-orig"},
					Sponsor:     "user-ada",
				}, &Actor{Kind: PrincipalKindUser, Ref: "admin-1", Authority: AuthorityOwner}, now.Add(2*time.Second)); err != nil {
					t.Fatalf("TransferOwner back: %v", err)
				}
				appVerAfterBack, err := st.GetAppVersionByID(ctx, verID)
				if err != nil {
					t.Fatalf("GetAppVersionByID after transfer back: %v", err)
				}
				if appVerAfterBack.DisabledAt == nil {
					t.Fatalf("transferring ownership back must NOT reactivate disabled app version")
				}
				// New admission after transfer back must still fail with ErrAppVersionDisabled.
				if _, _, err := st.AdmitAppRequest(ctx, AdmitAppRequestInput{
					ArtifactID:        artID,
					VersionID:         verID,
					Seq:               1,
					ProjectID:         "proj-tr",
					ViewerID:          "user-ada",
					TargetAgentID:     "agent-orig",
					ManifestDigest:    "digest-1",
					AuthoritySnapshot: `{"principalKind":"user","principalId":"user-ada","credentialKind":"session","projectId":"proj-tr"}`,
					OperationID:       uuid.NewString(),
					IntentDigest:      "intent-after-back",
					Action:            "explainVariance",
					InputJSON:         `{"quarter":"Q4"}`,
					Now:               now.Add(3 * time.Second),
				}); !errors.Is(err, ErrAppVersionDisabled) {
					t.Fatalf("admit after transfer back: err=%v, want ErrAppVersionDisabled", err)
				}
			})

			// --- Subcase B: moveArtifact race + move back does NOT reactivate ---
			t.Run("move_artifact_race_and_no_reactivation", func(t *testing.T) {
				artID, verID := seedPublishedAppForTest(t, st, "proj-mv-a", "agent-mv", now)
				seedReq, _, err := st.AdmitAppRequest(ctx, AdmitAppRequestInput{
					ArtifactID:        artID,
					VersionID:         verID,
					Seq:               1,
					ProjectID:         "proj-mv-a",
					ViewerID:          "user-ada",
					TargetAgentID:     "agent-mv",
					ManifestDigest:    "digest-1",
					AuthoritySnapshot: `{"principalKind":"user","principalId":"user-ada","credentialKind":"session","projectId":"proj-mv-a"}`,
					OperationID:       uuid.NewString(),
					IntentDigest:      "intent-mv-0",
					Action:            "explainVariance",
					InputJSON:         `{"quarter":"Q4"}`,
					Now:               now,
				})
				if err != nil {
					t.Fatalf("seed admit: %v", err)
				}

				start := make(chan struct{})
				var wg sync.WaitGroup
				var moveErr error

				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					_, moveErr = st.UpdateArtifact(ctx, artID, ArtifactUpdate{
						HomeGrant: &Grant{
							ID:           uuid.NewString(),
							ArtifactID:   artID,
							SubjectKind:  SubjectScope,
							SubjectRef:   "proj-mv-b",
							Permission:   GrantRead,
							CreatedByRef: "admin-1",
							CreatedAt:    now.Add(time.Second),
						},
						MaxGrants: 100,
						Actor:     &Actor{Kind: PrincipalKindUser, Ref: "admin-1", Authority: AuthorityOwner},
					})
				}()

				for i := 0; i < 4; i++ {
					wg.Add(1)
					go func(idx int) {
						defer wg.Done()
						<-start
						_, _, _ = st.AdmitAppRequest(ctx, AdmitAppRequestInput{
							ArtifactID:        artID,
							VersionID:         verID,
							Seq:               1,
							ProjectID:         "proj-mv-a",
							ViewerID:          "user-ada",
							TargetAgentID:     "agent-mv",
							ManifestDigest:    "digest-1",
							AuthoritySnapshot: `{"principalKind":"user","principalId":"user-ada","credentialKind":"session","projectId":"proj-mv-a"}`,
							OperationID:       uuid.NewString(),
							IntentDigest:      fmt.Sprintf("intent-mv-race-%d", idx),
							Action:            "explainVariance",
							InputJSON:         `{"quarter":"Q4"}`,
							Now:               now.Add(time.Second),
						})
					}(i)
				}

				close(start)
				wg.Wait()
				if moveErr != nil {
					t.Fatalf("moveArtifact: %v", moveErr)
				}

				appVer, err := st.GetAppVersionByID(ctx, verID)
				if err != nil {
					t.Fatalf("GetAppVersionByID: %v", err)
				}
				if appVer.DisabledAt == nil {
					t.Fatalf("expected app version disabled after moveArtifact")
				}
				gotSeed, err := st.GetAppRequest(ctx, artID, seedReq.ID)
				if err != nil {
					t.Fatalf("GetAppRequest seed: %v", err)
				}
				if gotSeed.State != AppRequestStateCanceled {
					t.Fatalf("seed request state = %q after moveArtifact, want canceled", gotSeed.State)
				}

				// Move back to proj-mv-a -> must remain disabled.
				if _, err := st.UpdateArtifact(ctx, artID, ArtifactUpdate{
					HomeGrant: &Grant{
						ID:           uuid.NewString(),
						ArtifactID:   artID,
						SubjectKind:  SubjectScope,
						SubjectRef:   "proj-mv-a",
						Permission:   GrantRead,
						CreatedByRef: "admin-1",
						CreatedAt:    now.Add(2 * time.Second),
					},
					MaxGrants: 100,
					Actor:     &Actor{Kind: PrincipalKindUser, Ref: "admin-1", Authority: AuthorityOwner},
				}); err != nil {
					t.Fatalf("move back: %v", err)
				}
				appVerBack, err := st.GetAppVersionByID(ctx, verID)
				if err != nil {
					t.Fatalf("GetAppVersionByID after move back: %v", err)
				}
				if appVerBack.DisabledAt == nil {
					t.Fatalf("moving artifact back must NOT reactivate disabled app version")
				}
			})

			// --- Subcase C: deleteArtifactTx race -> immediate purge with zero orphans ---
			t.Run("delete_artifact_race_immediate_purge", func(t *testing.T) {
				artID, verID := seedPublishedAppForTest(t, st, "proj-del", "agent-del", now)
				req0, _, err := st.AdmitAppRequest(ctx, AdmitAppRequestInput{
					ArtifactID:        artID,
					VersionID:         verID,
					Seq:               1,
					ProjectID:         "proj-del",
					ViewerID:          "user-ada",
					TargetAgentID:     "agent-del",
					ManifestDigest:    "digest-1",
					AuthoritySnapshot: `{"principalKind":"user","principalId":"user-ada","credentialKind":"session","projectId":"proj-del"}`,
					OperationID:       uuid.NewString(),
					IntentDigest:      "intent-del-0",
					Action:            "explainVariance",
					InputJSON:         `{"quarter":"Q4"}`,
					Now:               now,
				})
				if err != nil {
					t.Fatalf("seed admit: %v", err)
				}

				start := make(chan struct{})
				var wg sync.WaitGroup
				var delErr error

				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					_, delErr = st.DeleteArtifact(ctx, artID, DeleteOptions{
						Actor: &Actor{Kind: PrincipalKindUser, Ref: "admin-1", Authority: AuthorityOwner},
					})
				}()

				for i := 0; i < 4; i++ {
					wg.Add(1)
					go func(idx int) {
						defer wg.Done()
						<-start
						_, _, _ = st.AdmitAppRequest(ctx, AdmitAppRequestInput{
							ArtifactID:        artID,
							VersionID:         verID,
							Seq:               1,
							ProjectID:         "proj-del",
							ViewerID:          "user-ada",
							TargetAgentID:     "agent-del",
							ManifestDigest:    "digest-1",
							AuthoritySnapshot: `{"principalKind":"user","principalId":"user-ada","credentialKind":"session","projectId":"proj-del"}`,
							OperationID:       uuid.NewString(),
							IntentDigest:      fmt.Sprintf("intent-del-race-%d", idx),
							Action:            "explainVariance",
							InputJSON:         `{"quarter":"Q4"}`,
							Now:               now.Add(time.Second),
						})
					}(i)
				}
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					if c, err := st.ClaimNextAppRequest(ctx, "agent-del", "run-1", "broker-1", AppRequestLeaseTTL, now.Add(time.Second)); err == nil && c != nil {
						_, _, _ = st.ReserveAppRequestRelay(ctx, c.ID, c.DeliveryID, c.LeaseID, "broker-1", "run-1", now.Add(time.Second))
						_, _, _ = st.RespondAppRequest(ctx, artID, c.ID, "agent-del", `{"explanation":"race"}`, "", ComputeAppResponseDigest(`{"explanation":"race"}`, "", ""), now.Add(time.Second))
					}
				}()

				close(start)
				wg.Wait()
				if delErr != nil {
					t.Fatalf("DeleteArtifact: %v", delErr)
				}

				// Both artifact_app_versions and artifact_app_requests must be purged immediately.
				if _, err := st.GetAppVersionByID(ctx, verID); !errors.Is(err, ErrNotFound) {
					t.Fatalf("GetAppVersionByID after delete = %v, want ErrNotFound", err)
				}
				if _, err := st.GetAppRequest(ctx, artID, req0.ID); !errors.Is(err, ErrNotFound) {
					t.Fatalf("GetAppRequest after delete = %v, want ErrNotFound", err)
				}
				rows, _, err := st.ListViewerAppRequests(ctx, artID, verID, "user-ada", 50, nil, "")
				if err != nil {
					t.Fatalf("ListViewerAppRequests after delete: %v", err)
				}
				if len(rows) != 0 {
					t.Fatalf("expected 0 orphan app requests after delete, got %d", len(rows))
				}
			})
		})
	}
}

// TestAppStore_MultiConnSQLiteWriteIntentPreLock verifies that concurrent
// writers across multiple SQLite connections exercising ClaimNextAppRequest,
// ReserveAppRequestRelay, RecordAppRequestAmbiguousAttempt,
// FetchAppRequestForOwner, and RespondAppRequest do not hit SQLITE_BUSY on
// DEFERRED SHARED->RESERVED upgrades.
func TestAppStore_MultiConnSQLiteWriteIntentPreLock(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "apps-multiconn.db")
	db, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	db.SetMaxOpenConns(4)
	t.Cleanup(func() { _ = db.Close() })

	st := NewStore(db, "sqlite")
	if err := st.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	const numAgents = 6
	type targetSeed struct {
		agentID string
		artID   string
		verID   string
		reqID   string
	}
	seeds := make([]targetSeed, numAgents)
	for i := 0; i < numAgents; i++ {
		ag := fmt.Sprintf("agent-mc-%d", i)
		artID, verID := seedPublishedAppForTest(t, st, "proj-mc", ag, now)
		r, _, err := st.AdmitAppRequest(ctx, AdmitAppRequestInput{
			ArtifactID:        artID,
			VersionID:         verID,
			Seq:               1,
			ProjectID:         "proj-mc",
			ViewerID:          "user-ada",
			TargetAgentID:     ag,
			ManifestDigest:    "digest-1",
			AuthoritySnapshot: `{"principalKind":"user","principalId":"user-ada","credentialKind":"session","projectId":"proj-mc"}`,
			OperationID:       uuid.NewString(),
			IntentDigest:      fmt.Sprintf("intent-mc-%d", i),
			Action:            "explainVariance",
			InputJSON:         `{"quarter":"Q4"}`,
			Now:               now,
		})
		if err != nil {
			t.Fatalf("admit %s: %v", ag, err)
		}
		seeds[i] = targetSeed{agentID: ag, artID: artID, verID: verID, reqID: r.ID}
	}

	// Drive all 5 write-intent-protected methods concurrently across 4 pooled connections.
	start := make(chan struct{})
	var wg sync.WaitGroup
	var errMu sync.Mutex
	var busyErrs []error
	recordErr := func(op string, err error) {
		if err == nil {
			return
		}
		if errors.Is(err, ErrConflict) || errors.Is(err, ErrAppRelayInFlight) || errors.Is(err, ErrAppRequestExpired) {
			return
		}
		errMu.Lock()
		busyErrs = append(busyErrs, fmt.Errorf("%s: %w", op, err))
		errMu.Unlock()
	}

	for _, sd := range seeds {
		sd := sd
		// 2 competing claimers per target
		for c := 0; c < 2; c++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				claimed, err := st.ClaimNextAppRequest(ctx, sd.agentID, "run-1", "broker-1", AppRequestLeaseTTL, now)
				recordErr("ClaimNextAppRequest", err)
				if claimed == nil {
					return
				}
				// Concurrent relay reserve, ambiguous attempt, owner fetch, and owner response.
				var inner sync.WaitGroup
				inner.Add(4)
				go func() {
					defer inner.Done()
					_, _, err := st.ReserveAppRequestRelay(ctx, claimed.ID, claimed.DeliveryID, claimed.LeaseID, "broker-1", "run-1", now)
					recordErr("ReserveAppRequestRelay", err)
				}()
				go func() {
					defer inner.Done()
					_, _, err := st.RecordAppRequestAmbiguousAttempt(ctx, claimed.ID, claimed.LeaseID, AppRequestMaxAmbiguousAttempts, now.Add(time.Second), now)
					recordErr("RecordAppRequestAmbiguousAttempt", err)
				}()
				go func() {
					defer inner.Done()
					_, err := st.FetchAppRequestForOwner(ctx, sd.artID, claimed.ID, sd.agentID, now)
					recordErr("FetchAppRequestForOwner", err)
				}()
				go func() {
					defer inner.Done()
					_, _, err := st.RespondAppRequest(ctx, sd.artID, claimed.ID, sd.agentID, `{"explanation":"ok"}`, "", ComputeAppResponseDigest(`{"explanation":"ok"}`, "", ""), now)
					recordErr("RespondAppRequest", err)
				}()
				inner.Wait()
			}()
		}
	}
	close(start)
	wg.Wait()

	if len(busyErrs) > 0 {
		t.Fatalf("unexpected SQLite errors under multi-connection concurrency: %v", busyErrs)
	}
}

// TestAppHTTP_FlagDisablementScrub410AndReenableRecheck verifies HTTP behavior
// across flag disablement, 24h scrub (410), and re-enablement permission/deadline
// rechecks with zero automatic client replay.
func TestAppHTTP_FlagDisablementScrub410AndReenableRecheck(t *testing.T) {
	for _, tb := range testBackends() {
		t.Run(tb.name, func(t *testing.T) {
			ctx := context.Background()
			db, _ := tb.open(t)
			st := NewStore(db, tb.driver)
			if err := st.Init(ctx); err != nil {
				t.Fatalf("Init: %v", err)
			}

			now := time.Now().UTC().Truncate(time.Microsecond)
			artID, verID := seedPublishedAppForTest(t, st, "proj-flag", "agent-flag", now)

			// Seed two requests: reqDone (completed) and reqQueued (unfinished).
			reqDone, _, err := st.AdmitAppRequest(ctx, AdmitAppRequestInput{
				ArtifactID:        artID,
				VersionID:         verID,
				Seq:               1,
				ProjectID:         "proj-flag",
				ViewerID:          "user-ada",
				TargetAgentID:     "agent-flag",
				ManifestDigest:    "digest-1",
				AuthoritySnapshot: `{"principalKind":"user","principalId":"user-ada","credentialKind":"session","projectId":"proj-flag"}`,
				OperationID:       uuid.NewString(),
				IntentDigest:      "intent-done",
				Action:            "explainVariance",
				InputJSON:         `{"quarter":"Q4"}`,
				Now:               now,
			})
			if err != nil {
				t.Fatalf("admit reqDone: %v", err)
			}
			if _, err := st.ClaimNextAppRequest(ctx, "agent-flag", "run-1", "broker-1", AppRequestLeaseTTL, now); err != nil {
				t.Fatalf("claim reqDone: %v", err)
			}
			if _, _, err := st.RespondAppRequest(ctx, artID, reqDone.ID, "agent-flag", `{"explanation":"20 seats"}`, "", ComputeAppResponseDigest(`{"explanation":"20 seats"}`, "", ""), now); err != nil {
				t.Fatalf("respond reqDone: %v", err)
			}

			reqQueued, _, err := st.AdmitAppRequest(ctx, AdmitAppRequestInput{
				ArtifactID:        artID,
				VersionID:         verID,
				Seq:               1,
				ProjectID:         "proj-flag",
				ViewerID:          "user-ada",
				TargetAgentID:     "agent-flag",
				ManifestDigest:    "digest-1",
				AuthoritySnapshot: `{"principalKind":"user","principalId":"user-ada","credentialKind":"session","projectId":"proj-flag"}`,
				OperationID:       uuid.NewString(),
				IntentDigest:      "intent-queued",
				Action:            "explainVariance",
				InputJSON:         `{"quarter":"Q3"}`,
				Now:               now,
			})
			if err != nil {
				t.Fatalf("admit reqQueued: %v", err)
			}

			host := &appTestHost{
				kind: PrincipalKindUser,
				ref:  "user-ada",
				perms: map[string]bool{
					PermissionRead:      true,
					PermissionAppInvoke: true,
				},
			}
			local, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, Bucket: "b", LocalPath: t.TempDir()})
			if err != nil {
				t.Fatalf("storage.NewLocal: %v", err)
			}
			ah := &stubAppHost{enabled: false, deferredAllowed: true}
			svc := NewService(host)
			svc.SetStore(st)
			svc.SetBlobStorage(local, "hub-1")
			svc.SetAppHost(ah)
			h := svc.Handler()

			// 1. While hub.artifacts_apps is disabled, all viewer & agent app routes return 404 experiment_disabled.
			disabledCalls := []struct {
				method string
				path   string
				body   string
			}{
				{http.MethodPost, RouteByID + artID + "/app/load", `{"seq":1,"mountId":"m1","surface":"web"}`},
				{http.MethodPost, RouteByID + artID + "/app/requests", `{}`},
				{http.MethodGet, RouteByID + artID + "/app/requests/" + reqDone.ID, ""},
				{http.MethodGet, RouteByID + artID + "/app/requests?version=1", ""},
				{http.MethodGet, RouteByID + artID + "/app/requests/" + reqDone.ID + "/wait?after=0", ""},
			}
			for _, tc := range disabledCalls {
				r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, r)
				if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "experiment_disabled") {
					t.Fatalf("disabled %s %s: status=%d body=%s, want 404 experiment_disabled", tc.method, tc.path, rec.Code, rec.Body.String())
				}
			}

			// 2. While disabled, retention sweeps still run:
			//    - reqQueued expires past 5m deadline
			//    - reqDone is scrubbed past 24h completion
			after5m := now.Add(AppRequestDeadlineTTL + time.Minute)
			if n, err := st.SweepExpiredAppRequests(ctx, after5m, 100); err != nil || n != 1 {
				t.Fatalf("SweepExpiredAppRequests: n=%d err=%v, want 1", n, err)
			}
			after25h := now.Add(AppRequestScrubAfter + time.Hour)
			if n, err := st.ScrubCompletedAppRequests(ctx, now.Add(time.Hour), after25h, 100); err != nil || n != 2 {
				t.Fatalf("ScrubCompletedAppRequests: n=%d err=%v, want 2", n, err)
			}

			// 3. Re-enable hub.artifacts_apps:
			//    - scrubbed reqDone returns 410 record_expired
			//    - history omits scrubbed rows (zero automatic replay)
			ah.enabled = true
			rScrub := httptest.NewRequest(http.MethodGet, RouteByID+artID+"/app/requests/"+reqDone.ID, nil)
			recScrub := httptest.NewRecorder()
			h.ServeHTTP(recScrub, rScrub)
			if recScrub.Code != http.StatusGone {
				t.Fatalf("GET scrubbed request after re-enable: status=%d body=%s, want 410", recScrub.Code, recScrub.Body.String())
			}

			rHist := httptest.NewRequest(http.MethodGet, RouteByID+artID+"/app/requests?version=1", nil)
			recHist := httptest.NewRecorder()
			h.ServeHTTP(recHist, rHist)
			if recHist.Code != http.StatusOK {
				t.Fatalf("GET history after re-enable: status=%d body=%s, want 200", recHist.Code, recHist.Body.String())
			}
			var hist appViewerHistoryResponse
			if err := json.Unmarshal(recHist.Body.Bytes(), &hist); err != nil {
				t.Fatalf("unmarshal history: %v", err)
			}
			if len(hist.Requests) != 0 {
				t.Fatalf("expected 0 non-scrubbed requests in history, got %d", len(hist.Requests))
			}

			// 4. Re-enablement rechecks permissions: revoking PermissionAppInvoke yields 403 before 410.
			host.perms[PermissionAppInvoke] = false
			rRevoked := httptest.NewRequest(http.MethodGet, RouteByID+artID+"/app/requests/"+reqQueued.ID, nil)
			recRevoked := httptest.NewRecorder()
			h.ServeHTTP(recRevoked, rRevoked)
			if recRevoked.Code != http.StatusForbidden {
				t.Fatalf("GET request after permission revoked: status=%d body=%s, want 403", recRevoked.Code, recRevoked.Body.String())
			}
		})
	}
}
