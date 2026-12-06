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

package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	defaultAttachmentsBackfillBatchSize = 100
	maxAttachmentsBackfillBatchSize     = 500
	maxAttachmentsBackfillLinksPerItem  = 1000
	maxAttachmentsBackfillErrorsReport  = 50
	maxAttachmentsBackfillBodyBytes     = 16 << 10
)

// AttachmentsBackfillRequest is the JSON request body for
// POST /api/v1/admin/attachments/backfill (ptone/scion#4600).
type AttachmentsBackfillRequest struct {
	DryRun    bool `json:"dry_run"`
	BatchSize int  `json:"batch_size,omitempty"`
}

// AttachmentsBackfillItemError reports one per-attachment or per-link error
// encountered during backfill without aborting the run.
type AttachmentsBackfillItemError struct {
	AttachmentID string `json:"attachment_id"`
	MessageID    string `json:"message_id,omitempty"`
	Error        string `json:"error"`
}

// AttachmentsBackfillResult summarizes one run (or dry-run) of the legacy
// chat attachment backfill into the artifact service (ptone/scion#4600).
type AttachmentsBackfillResult struct {
	DryRun                 bool                           `json:"dry_run"`
	AttachmentsScanned     int                            `json:"attachments_scanned"`
	AttachmentsBackfilled  int                            `json:"attachments_backfilled"`
	MessagesLinked         int                            `json:"messages_linked"`
	ArtifactsCreated       int                            `json:"artifacts_created"`
	Bytes                  int64                          `json:"bytes"`
	AlreadyBackfilled      int                            `json:"already_backfilled"`
	Skipped                int                            `json:"skipped"`
	SkippedUnlinkedStale   int                            `json:"skipped_unlinked_stale"`
	SkippedUnlinkedRecent  int                            `json:"skipped_unlinked_recent"`
	SkippedMissing         int                            `json:"skipped_missing"`
	SkippedDeletedMessages int                            `json:"skipped_deleted_messages"`
	Failed                 int                            `json:"failed"`
	Errors                 []AttachmentsBackfillItemError `json:"errors,omitempty"`
}

func (r *AttachmentsBackfillResult) recordError(attachmentID, messageID, msg string) {
	r.Failed++
	if len(r.Errors) < maxAttachmentsBackfillErrorsReport {
		r.Errors = append(r.Errors, AttachmentsBackfillItemError{
			AttachmentID: attachmentID,
			MessageID:    messageID,
			Error:        msg,
		})
	}
}

// handleAdminAttachmentsBackfill handles POST /api/v1/admin/attachments/backfill.
// Authorization: enforced by routeGuard via hub.maintenance.execute permission
// (Hub super-admin only); handler-local user check remains as defense-in-depth.
func (s *Server) handleAdminAttachmentsBackfill(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}
	if GetUserIdentityFromContext(r.Context()) == nil {
		Forbidden(w)
		return
	}

	var req AttachmentsBackfillRequest
	if r.Body != nil {
		limited := http.MaxBytesReader(w, r.Body, maxAttachmentsBackfillBodyBytes)
		dec := json.NewDecoder(limited)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			if apierr.IsMaxBytesError(err) {
				writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds maximum size", nil)
				return
			}
			writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "invalid request body: "+err.Error(), nil)
			return
		}
	}

	if !s.experimentEnabled(experiments.AttachmentArtifacts) || !s.attachmentArtifactsReady() {
		writeError(w, http.StatusConflict, "attachment_artifacts_not_ready",
			"hub.attachment_artifacts experiment must be enabled and artifact storage must be configured before backfilling attachments", nil)
		return
	}

	if !s.backfillAttachmentsRunning.CompareAndSwap(false, true) {
		writeError(w, http.StatusConflict, "backfill_in_progress", "an attachment backfill is already running on this hub", nil)
		return
	}
	defer s.backfillAttachmentsRunning.Store(false)

	res, err := s.backfillLegacyAttachments(r.Context(), req)
	if err != nil {
		slog.ErrorContext(r.Context(), "attachments backfill failed", "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "attachment backfill failed", nil)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// backfillLegacyAttachments copies legacy local-disk webchat attachments into
// the artifact service as message-scoped artifacts while keeping legacy
// attachment IDs resolvable (ptone/scion#4600). It never deletes legacy files
// or metadata rows.
func (s *Server) backfillLegacyAttachments(ctx context.Context, opts AttachmentsBackfillRequest) (AttachmentsBackfillResult, error) {
	res := AttachmentsBackfillResult{DryRun: opts.DryRun}

	s.mu.RLock()
	wcs := s.webChatStore
	as := s.attachmentStore
	s.mu.RUnlock()

	if wcs == nil || as == nil {
		return res, nil
	}
	if !s.attachmentArtifactsReady() {
		return res, artifacts.ErrUnavailable
	}

	batchSize := opts.BatchSize
	if batchSize <= 0 {
		batchSize = defaultAttachmentsBackfillBatchSize
	}
	if batchSize > maxAttachmentsBackfillBatchSize {
		batchSize = maxAttachmentsBackfillBatchSize
	}

	svc := s.attachmentService()
	now := time.Now().UTC()
	afterID := ""

	for {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		batch, err := wcs.ListAttachments(ctx, afterID, batchSize)
		if err != nil {
			return res, fmt.Errorf("list legacy attachments: %w", err)
		}
		if len(batch) == 0 {
			break
		}
		for _, meta := range batch {
			if err := ctx.Err(); err != nil {
				return res, err
			}
			s.backfillOneLegacyAttachment(ctx, wcs, as, svc, meta, now, opts.DryRun, &res)
			afterID = meta.ID
		}
		if len(batch) < batchSize {
			break
		}
	}

	return res, nil
}

func (s *Server) backfillOneLegacyAttachment(
	ctx context.Context,
	wcs WebChatStore,
	as AttachmentStore,
	svc *artifacts.Service,
	meta AttachmentMeta,
	now time.Time,
	dryRun bool,
	res *AttachmentsBackfillResult,
) {
	res.AttachmentsScanned++

	msgIDs, err := wcs.ListMessageIDsForAttachment(ctx, meta.ID, maxAttachmentsBackfillLinksPerItem)
	if err != nil {
		slog.WarnContext(ctx, "attachments backfill: list messages failed", "attachment", meta.ID, "error", err)
		res.recordError(meta.ID, "", "failed to list linked messages")
		return
	}

	if len(msgIDs) == 0 {
		res.Skipped++
		if !meta.CreatedAt.IsZero() && now.Sub(meta.CreatedAt) > artifacts.UploadTTL {
			res.SkippedUnlinkedStale++
		} else {
			res.SkippedUnlinkedRecent++
		}
		return
	}

	msgs, err := s.store.GetMessagesByIDs(ctx, msgIDs)
	if err != nil {
		slog.WarnContext(ctx, "attachments backfill: load linked messages failed", "attachment", meta.ID, "error", err)
		res.recordError(meta.ID, "", "failed to load linked messages")
		return
	}
	byID := make(map[string]*store.Message, len(msgs))
	for _, m := range msgs {
		if m != nil {
			byID[m.ID] = m
		}
	}

	exts, err := wcs.GetMessageExts(ctx, msgIDs)
	if err != nil {
		slog.WarnContext(ctx, "attachments backfill: load message extensions failed", "attachment", meta.ID, "error", err)
		res.recordError(meta.ID, "", "failed to load message extensions")
		return
	}

	type linkedTarget struct {
		msg             *store.Message
		setLegacyIDCol  bool
		alreadyBackfill bool
	}
	var targets []linkedTarget
	for _, mid := range msgIDs {
		m := byID[mid]
		if m == nil {
			res.Skipped++
			res.SkippedDeletedMessages++
			continue
		}
		if ext := exts[mid]; ext != nil && ext.DeletedAt != nil {
			res.Skipped++
			res.SkippedDeletedMessages++
			continue
		}
		targets = append(targets, linkedTarget{
			msg:            m,
			setLegacyIDCol: len(targets) == 0,
		})
	}
	if len(targets) == 0 {
		return
	}

	pendingCount := 0
	for i := range targets {
		exists, err := svc.HasBackfilledAttachment(ctx, meta.ID, targets[i].msg.ID)
		if err != nil {
			slog.WarnContext(ctx, "attachments backfill: idempotency check failed", "attachment", meta.ID, "message", targets[i].msg.ID, "error", err)
			res.recordError(meta.ID, targets[i].msg.ID, "failed to check backfill status")
			return
		}
		if exists {
			targets[i].alreadyBackfill = true
			res.AlreadyBackfilled++
		} else {
			pendingCount++
		}
	}
	if pendingCount == 0 {
		return
	}

	reader, fileMeta, err := as.Get(ctx, meta.ProjectID, meta.ID)
	if err != nil {
		if isLegacyAttachmentMissing(err) {
			slog.WarnContext(ctx, "attachments backfill: legacy file missing on disk", "attachment", meta.ID, "project_id", meta.ProjectID)
			res.Skipped++
			res.SkippedMissing++
			return
		}
		slog.WarnContext(ctx, "attachments backfill: open legacy file failed", "attachment", meta.ID, "error", err)
		res.recordError(meta.ID, "", "failed to read legacy attachment file")
		return
	}
	defer func() { _ = reader.Close() }()

	mimeType := meta.MimeType
	if mimeType == "" {
		mimeType = fileMeta.MimeType
	}
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}

	safeName := artifacts.NormalizeBackfillAttachmentName(meta.Filename)

	if dryRun {
		res.AttachmentsBackfilled++
		res.MessagesLinked += pendingCount
		res.ArtifactsCreated += pendingCount
		res.Bytes += fileMeta.Size
		return
	}

	blob, err := svc.UploadBackfillAttachmentBlob(ctx, mimeType, reader)
	if err != nil {
		slog.WarnContext(ctx, "attachments backfill: upload blob failed", "attachment", meta.ID, "error", err)
		msg := "failed to upload attachment bytes"
		if errors.Is(err, artifacts.ErrAttachmentTooLarge) {
			msg = "attachment exceeds maximum file size"
		}
		res.recordError(meta.ID, "", msg)
		return
	}

	createdForAtt := 0
	for _, target := range targets {
		if target.alreadyBackfill {
			continue
		}
		projID, err := s.messageProjectForBind(ctx, target.msg)
		if err != nil {
			slog.WarnContext(ctx, "attachments backfill: derive message project failed",
				"attachment", meta.ID, "message", target.msg.ID, "error", err)
			res.recordError(meta.ID, target.msg.ID, "failed to derive message project")
			continue
		}
		ownerKind, ownerRef := backfillOwner(meta, target.msg)
		created, _, err := svc.BackfillMessageAttachment(ctx, artifacts.BackfillAttachmentParams{
			LegacyID:          meta.ID,
			SetLegacyIDColumn: target.setLegacyIDCol,
			MessageID:         target.msg.ID,
			MessageProjectID:  projID,
			OwnerKind:         ownerKind,
			OwnerRef:          ownerRef,
			Name:              safeName,
			MediaType:         mimeType,
			Size:              blob.Size,
			Digest:            blob.Digest,
			CreatedAt:         meta.CreatedAt,
		})
		if err != nil {
			slog.WarnContext(ctx, "attachments backfill: create artifact failed",
				"attachment", meta.ID, "message", target.msg.ID, "error", err)
			msg := "failed to create artifact record"
			if errors.Is(err, artifacts.ErrAttachmentName) {
				msg = "invalid attachment filename"
			}
			res.recordError(meta.ID, target.msg.ID, msg)
			continue
		}
		if created {
			createdForAtt++
			res.ArtifactsCreated++
			res.MessagesLinked++
		} else {
			res.AlreadyBackfilled++
		}
	}
	if createdForAtt > 0 {
		res.AttachmentsBackfilled++
		res.Bytes += blob.Size
	}
}

func isLegacyAttachmentMissing(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	return strings.Contains(err.Error(), "attachment not found")
}

func backfillOwner(meta AttachmentMeta, msg *store.Message) (string, string) {
	if meta.UploadedBy != "" {
		if msg != nil && msg.SenderID == meta.UploadedBy && strings.HasPrefix(msg.Sender, "agent:") {
			return artifacts.PrincipalKindAgent, meta.UploadedBy
		}
		return artifacts.PrincipalKindUser, meta.UploadedBy
	}
	if msg != nil && msg.SenderID != "" {
		if strings.HasPrefix(msg.Sender, "agent:") {
			return artifacts.PrincipalKindAgent, msg.SenderID
		}
		return artifacts.PrincipalKindUser, msg.SenderID
	}
	return artifacts.PrincipalKindUser, "system"
}
