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

package artifacts

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/storage"
)

// Web-chat attachments stored as artifacts (ptone/scion#4595).
//
// An attachment is an artifact with one file in one version of kind
// attachment. While it waits to be sent it is in the upload scope of its
// uploader, readable by the uploader only. Sending binds it to the message
// scope of the message it was sent in, and from then on it is exactly as
// readable as that message (canReadAttachmentScope, the one read rule).
// It is never listed, shared, versioned or changed, and the artifact routes
// answer for it as for an unknown id. It is retired when its message is
// deleted or gone, or, unsent, after UploadTTL.
//
// Every method here takes and returns strings, so the hub reaches the
// service through the same narrow surface as the rest of the Host
// contract.

// UploadTTL is how long an upload may wait to be sent before the
// maintenance pass retires it.
const UploadTTL = 24 * time.Hour

// Errors of the attachment methods.
var (
	// ErrUnavailable: the artifact store or blob storage is not configured.
	ErrUnavailable = errors.New("artifacts: artifact storage is not configured")
	// ErrAttachmentTooLarge: the file exceeds the artifact file size limit.
	ErrAttachmentTooLarge = errors.New("artifacts: the attachment exceeds the file size limit")
	// ErrAttachmentName: the file name cannot name an artifact file.
	ErrAttachmentName = errors.New("artifacts: invalid attachment file name")
	// ErrComposerUnsupported: blob storage does not implement storage.Composer.
	ErrComposerUnsupported = errors.New("artifacts: blob storage does not support compose")
	// errNoPrincipal: the request has no caller the service serves.
	errNoPrincipal = errors.New("artifacts: no authenticated caller")
)

// AttachmentInfo describes one attachment: its artifact id, file name,
// media type and size.
type AttachmentInfo struct {
	ID        string
	Name      string
	MediaType string
	Size      int64
	// SHA256 is the hex digest of the file, set by UsableAttachment and
	// MessageAttachments.
	SHA256 string
	// MessageProjectID is the project recorded at bind time
	// (Artifact.MessageProjectID), set by MessageAttachments.
	MessageProjectID *string
	// LegacyAttachmentID is the legacy webchat_attachment id for backfilled
	// attachments (ptone/scion#4600), set by MessageAttachments.
	LegacyAttachmentID string
}

// AttachmentState is what UsableAttachment found.
type AttachmentState int

const (
	// AttachmentAbsent: no live attachment has the id; the caller may look
	// in another attachment store.
	AttachmentAbsent AttachmentState = iota
	// AttachmentUnusable: an attachment has the id, but it is not an unsent
	// upload of the sender. The caller refuses, as for an unknown id, and
	// does not look elsewhere.
	AttachmentUnusable
	// AttachmentUsable: an unsent upload of the sender.
	AttachmentUsable
	// AttachmentSentBySender: an attachment the sender uploaded and already
	// sent in a message. It is not usable again; the host may let a retry
	// of the send that bound it through to its idempotency check.
	AttachmentSentBySender
)

// ServeOutcome is what ServeAttachment did.
type ServeOutcome int

const (
	// ServeNotFound: no live attachment has the id. Nothing was written;
	// the caller may look in another attachment store.
	ServeNotFound ServeOutcome = iota
	// ServeRefused: an attachment has the id but the caller may not read
	// it. Nothing was written; the caller answers exactly as for an
	// unknown id and does not look elsewhere.
	ServeRefused
	// ServeWritten: the response was written (the file, a redirect to it,
	// or a server error).
	ServeWritten
)

// attachmentCreatePrincipal returns the caller's principal for creating an
// attachment artifact. Users need only be served by Principal; agents must
// also be permitted PermissionCreate (project:artifact:write) in their home
// scope (ptone/scion#7366).
func (s *Service) attachmentCreatePrincipal(ctx context.Context) (kind, ref string, ok bool) {
	kind, ref, homeScope, ok := s.host.Principal(ctx)
	if !ok {
		return "", "", false
	}
	if kind == PrincipalKindAgent && !s.host.Permits(ctx, homeScope, PermissionCreate) {
		return "", "", false
	}
	return kind, ref, true
}

// CreateAttachment stores body, a file named name of media type mediaType
// (both already validated and classified by the host), as an upload of the
// caller: a new artifact in the caller's upload scope with one ready
// version of kind attachment. The size limit is the artifact file size
// limit.
func (s *Service) CreateAttachment(ctx context.Context, name, mediaType string, body io.Reader) (AttachmentInfo, error) {
	kind, ref, ok := s.attachmentCreatePrincipal(ctx)
	if !ok {
		return AttachmentInfo{}, errNoPrincipal
	}
	clean, err := cleanFilePath(name)
	if err != nil || strings.Contains(clean, "/") || isReservedPath(clean) {
		return AttachmentInfo{}, ErrAttachmentName
	}
	b, ok := s.backend()
	if !ok {
		return AttachmentInfo{}, ErrUnavailable
	}
	spool, err := spoolBody(body, b.maxFileBytes(ctx))
	if errors.Is(err, errTooLarge) {
		return AttachmentInfo{}, ErrAttachmentTooLarge
	}
	if err != nil {
		return AttachmentInfo{}, fmt.Errorf("artifacts: read attachment: %w", err)
	}
	defer spool.Close()
	if err := s.putBlob(ctx, b, spool, mediaType); err != nil {
		return AttachmentInfo{}, fmt.Errorf("artifacts: store attachment: %w", err)
	}
	now := time.Now().UTC()
	a := &Artifact{
		ID: uuid.NewString(), ScopeKind: ScopeKindUpload, ScopeRef: PrincipalRef(kind, ref),
		OwnerKind: kind, OwnerRef: ref, Title: clean, CurrentSeq: 1, CreatedAt: now, UpdatedAt: now,
	}
	v := &Version{
		ID: uuid.NewString(), ArtifactID: a.ID, Seq: 1, Kind: VersionKindAttachment, EntryPath: clean,
		TotalBytes: spool.size, FileCount: 1, CreatedByKind: kind, CreatedByRef: ref,
		CreatedAt: now, State: VersionStateReady,
	}
	f := File{VersionID: v.ID, Path: clean, Size: spool.size, SHA256: spool.digest, MediaType: mediaType}
	// A failure here can leave an unreferenced blob behind; the blob sweep
	// reclaims it.
	if err := b.store.CreatePublished(ctx, a, v, []File{f}, nil); err != nil {
		return AttachmentInfo{}, fmt.Errorf("artifacts: record attachment: %w", err)
	}
	return AttachmentInfo{ID: a.ID, Name: clean, MediaType: mediaType, Size: spool.size}, nil
}

// StagedAttachment describes a chat attachment whose bytes have already been
// staged in the blob store as ordered part objects (ptone/scion#8654 §3.6).
type StagedAttachment struct {
	// ArtifactID is the pre-allocated UUID for idempotent finalization.
	ArtifactID string
	// Name is the sanitized attachment filename.
	Name string
	// MediaType is the classified MIME type (derived from the first bytes).
	MediaType string
	// Size is the exact total byte length of the staged parts.
	Size int64
	// SHA256 is the lowercase hex SHA-256 digest computed while streaming chunks.
	SHA256 string
	// Parts lists the ordered staged object paths to compose. Empty only when Size == 0.
	Parts []string
	// StagingPrefix, when non-empty, is deleted best-effort after finalization.
	StagingPrefix string
}

// CreateAttachmentFromStaged promotes staged blob parts into a content-addressed
// attachment artifact using the pre-allocated ArtifactID (ptone/scion#8654 §3.6).
//
// It never calls spoolBody or storeBlob: bytes cross the Hub once during chunk
// upload, and finalization touches the blob, composes the parts server-side into
// BlobPath(hub, digest), inserts the artifact with the pre-allocated ID (treating
// a unique conflict for the same owner/digest/size as an idempotent retry), and
// deletes the staging prefix best-effort.
func (s *Service) CreateAttachmentFromStaged(ctx context.Context, in StagedAttachment) (AttachmentInfo, error) {
	kind, ref, ok := s.attachmentCreatePrincipal(ctx)
	if !ok {
		return AttachmentInfo{}, errNoPrincipal
	}
	if !canonicalID(in.ArtifactID) {
		return AttachmentInfo{}, fmt.Errorf("artifacts: invalid pre-allocated artifact id")
	}
	clean, err := cleanFilePath(in.Name)
	if err != nil || strings.Contains(clean, "/") || isReservedPath(clean) {
		return AttachmentInfo{}, ErrAttachmentName
	}
	if in.Size < 0 {
		return AttachmentInfo{}, fmt.Errorf("artifacts: negative attachment size")
	}
	if len(in.SHA256) != 64 {
		return AttachmentInfo{}, fmt.Errorf("artifacts: invalid sha256 digest")
	}
	if _, err := hex.DecodeString(in.SHA256); err != nil {
		return AttachmentInfo{}, fmt.Errorf("artifacts: invalid sha256 digest: %w", err)
	}
	digest := strings.ToLower(in.SHA256)

	b, ok := s.backend()
	if !ok {
		return AttachmentInfo{}, ErrUnavailable
	}
	composer, ok := b.blobs.(storage.Composer)
	if !ok {
		return AttachmentInfo{}, ErrComposerUnsupported
	}
	if in.Size > b.maxFileBytes(ctx) {
		return AttachmentInfo{}, ErrAttachmentTooLarge
	}

	cleanupStaging := func() {
		if in.StagingPrefix == "" {
			return
		}
		prefix := storage.DirPrefix(in.StagingPrefix)
		if prefix == "" {
			return
		}
		if delErr := b.blobs.DeletePrefix(ctx, prefix); delErr != nil {
			slog.WarnContext(ctx, "artifacts: best-effort staged attachment cleanup failed",
				"prefix", prefix, "artifact_id", in.ArtifactID, "error", delErr)
		}
	}

	// Idempotent retry check: if a previous finalize attempt already published
	// this pre-allocated artifact (and possibly already deleted staging),
	// return the existing record without re-composing.
	if info, found := existingStagedAttachment(ctx, b, in.ArtifactID, kind, ref, digest, in.Size); found {
		cleanupStaging()
		return info, nil
	}

	// Step 2: touch blob before writing content address (blob-sweep protocol).
	if err := b.store.TouchBlob(ctx, digest, blobClock()); err != nil {
		return AttachmentInfo{}, fmt.Errorf("artifacts: touch attachment blob: %w", err)
	}

	// Step 3: promote staged parts into BlobPath(hub, digest).
	dst := BlobPath(b.hubID, digest)
	if len(in.Parts) == 0 {
		if in.Size != 0 {
			return AttachmentInfo{}, fmt.Errorf("artifacts: missing staged parts for %d-byte attachment", in.Size)
		}
		if _, err := b.blobs.Upload(ctx, dst, bytes.NewReader(nil), storage.UploadOptions{
			ContentType: in.MediaType,
			Idempotent:  true,
		}); err != nil {
			return AttachmentInfo{}, fmt.Errorf("artifacts: store empty attachment blob: %w", err)
		}
	} else {
		obj, err := composer.Compose(ctx, dst, in.Parts, storage.UploadOptions{
			ContentType: in.MediaType,
		})
		if err != nil {
			return AttachmentInfo{}, fmt.Errorf("artifacts: compose attachment blob: %w", err)
		}
		if obj != nil && obj.Size != in.Size {
			return AttachmentInfo{}, fmt.Errorf("artifacts: composed attachment size %d does not match expected %d", obj.Size, in.Size)
		}
	}

	// Step 4: CreatePublished with pre-allocated artifact_id.
	now := time.Now().UTC()
	a := &Artifact{
		ID: in.ArtifactID, ScopeKind: ScopeKindUpload, ScopeRef: PrincipalRef(kind, ref),
		OwnerKind: kind, OwnerRef: ref, Title: clean, CurrentSeq: 1, CreatedAt: now, UpdatedAt: now,
	}
	v := &Version{
		ID: uuid.NewString(), ArtifactID: a.ID, Seq: 1, Kind: VersionKindAttachment, EntryPath: clean,
		TotalBytes: in.Size, FileCount: 1, CreatedByKind: kind, CreatedByRef: ref,
		CreatedAt: now, State: VersionStateReady,
	}
	f := File{VersionID: v.ID, Path: clean, Size: in.Size, SHA256: digest, MediaType: in.MediaType}
	if err := b.store.CreatePublished(ctx, a, v, []File{f}, nil); err != nil {
		// Unique conflict on pre-allocated ID from a concurrent finalize:
		// read and return the existing record as success (§3.6 step 4).
		if info, found := existingStagedAttachment(ctx, b, in.ArtifactID, kind, ref, digest, in.Size); found {
			cleanupStaging()
			return info, nil
		}
		return AttachmentInfo{}, fmt.Errorf("artifacts: record staged attachment: %w", err)
	}

	// Step 5: delete staging prefix best-effort.
	cleanupStaging()

	return AttachmentInfo{ID: a.ID, Name: clean, MediaType: in.MediaType, Size: in.Size, SHA256: digest}, nil
}

func existingStagedAttachment(ctx context.Context, b backend, artifactID, ownerKind, ownerRef, digest string, size int64) (AttachmentInfo, bool) {
	existing, err := b.store.GetAttachment(ctx, artifactID)
	if err != nil || existing == nil {
		return AttachmentInfo{}, false
	}
	if existing.OwnerKind != ownerKind || existing.OwnerRef != ownerRef {
		return AttachmentInfo{}, false
	}
	ef, err := attachmentFile(ctx, b, existing)
	if err != nil || ef == nil {
		return AttachmentInfo{}, false
	}
	if ef.SHA256 != digest || ef.Size != size {
		return AttachmentInfo{}, false
	}
	return AttachmentInfo{
		ID:        existing.ID,
		Name:      ef.Path,
		MediaType: ef.MediaType,
		Size:      ef.Size,
		SHA256:    ef.SHA256,
	}, true
}

// UsableAttachment reports whether id names an unsent upload of the sender
// (senderKind, senderRef), for send validation before the message is
// stored, or an attachment the sender already sent (AttachmentSentBySender).
// It changes nothing; BindAttachment decides under the lock.
func (s *Service) UsableAttachment(ctx context.Context, id, senderKind, senderRef string) (AttachmentInfo, AttachmentState, error) {
	b, ok := s.backend()
	if !ok || !canonicalID(id) {
		return AttachmentInfo{}, AttachmentAbsent, nil
	}
	a, err := b.store.GetAttachment(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return AttachmentInfo{}, AttachmentAbsent, nil
	}
	if err != nil {
		return AttachmentInfo{}, AttachmentAbsent, err
	}
	owned := a.OwnerKind == senderKind && a.OwnerRef == senderRef
	if a.ScopeKind == ScopeKindMessage && owned {
		return AttachmentInfo{}, AttachmentSentBySender, nil
	}
	if a.ScopeKind != ScopeKindUpload || !owned || a.ScopeRef != PrincipalRef(senderKind, senderRef) {
		return AttachmentInfo{}, AttachmentUnusable, nil
	}
	f, err := attachmentFile(ctx, b, a)
	if errors.Is(err, ErrNotFound) {
		return AttachmentInfo{}, AttachmentUnusable, nil
	}
	if err != nil {
		return AttachmentInfo{}, AttachmentAbsent, err
	}
	return AttachmentInfo{ID: a.ID, Name: f.Path, MediaType: f.MediaType, Size: f.Size, SHA256: f.SHA256}, AttachmentUsable, nil
}

// BindAttachment moves the upload artifactID of the sender (senderKind,
// senderRef) to the message scope of messageID, a message that is already
// stored, and records messageProjectID, the project the host derived from
// the stored message ("" for none), on the row in the same write. It
// returns ErrAttachmentNotOwned for an upload of someone else,
// ErrAttachmentBound for one already sent, and ErrNotFound for an unknown
// id.
func (s *Service) BindAttachment(ctx context.Context, artifactID, senderKind, senderRef, messageID, messageProjectID string) error {
	b, ok := s.backend()
	if !ok {
		return ErrUnavailable
	}
	if !canonicalID(artifactID) {
		return ErrNotFound
	}
	return b.store.BindAttachment(ctx, artifactID, senderKind, senderRef, messageID, messageProjectID, time.Now())
}

// ServeAttachment answers a download of attachment id (an artifact id or
// a legacy attachment id the artifact stands for) for the caller of r. A
// readable attachment is delivered through the code path of every artifact
// file read (serveFile): the same safety headers, inline only for safe
// media types, a redirect to a short-lived signed URL on an object store,
// and streamed by the hub with ?stream=1. On ServeNotFound and
// ServeRefused nothing is written, so the caller writes its own single
// not-found answer for both.
func (s *Service) ServeAttachment(w http.ResponseWriter, r *http.Request, id string) ServeOutcome {
	ctx := r.Context()
	b, ok := s.backend()
	if !ok || !canonicalID(id) {
		return ServeNotFound
	}
	a, err := b.store.GetAttachment(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return ServeNotFound
	}
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: get attachment failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not read the attachment")
		return ServeWritten
	}
	readable, err := s.canReadErr(ctx, b, a)
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: attachment read check failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not read the attachment")
		return ServeWritten
	}
	if !readable {
		return ServeRefused
	}
	f, err := attachmentFile(ctx, b, a)
	if errors.Is(err, ErrNotFound) {
		return ServeRefused
	}
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: read attachment file failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not read the attachment")
		return ServeWritten
	}
	serveFile(w, r, b, f, deliveryFor(r, b), false)
	return ServeWritten
}

// attachmentFile returns the one file of attachment a's ready current
// version, or ErrNotFound.
func attachmentFile(ctx context.Context, b backend, a *Artifact) (*File, error) {
	if a.CurrentSeq == 0 {
		return nil, ErrNotFound
	}
	v, err := b.store.GetVersion(ctx, a.ID, a.CurrentSeq)
	if err != nil {
		return nil, err
	}
	if v.State != VersionStateReady {
		return nil, ErrNotFound
	}
	f, err := b.store.GetFile(ctx, v.ID, v.EntryPath)
	if err != nil {
		return nil, err
	}
	if f.SHA256 == "" || f.Pending {
		return nil, ErrNotFound
	}
	return f, nil
}

// MessageAttachments returns the attachments bound to each of messageIDs,
// keyed by message id. It decides nothing about access: the caller has
// already established that the requester reads those messages.
func (s *Service) MessageAttachments(ctx context.Context, messageIDs []string) (map[string][]AttachmentInfo, error) {
	out := map[string][]AttachmentInfo{}
	b, ok := s.backend()
	if !ok || len(messageIDs) == 0 {
		return out, nil
	}
	rows, err := b.store.ListMessageAttachments(ctx, messageIDs)
	if err != nil {
		return nil, err
	}
	for msgID, list := range rows {
		for _, row := range list {
			if row.File.SHA256 == "" || row.File.Pending {
				continue
			}
			out[msgID] = append(out[msgID], AttachmentInfo{
				ID: row.Artifact.ID, Name: row.File.Path, MediaType: row.File.MediaType, Size: row.File.Size,
				SHA256: row.File.SHA256, MessageProjectID: row.Artifact.MessageProjectID,
				LegacyAttachmentID: row.Artifact.LegacyAttachmentID,
			})
		}
	}
	return out, nil
}

// maxPublishedRefsPerAttachment caps how many published artifact references
// PublishedFromAttachments returns per attachment (design §3.5, Q2).
const maxPublishedRefsPerAttachment = 5

// PublishedFromAttachments returns, for each attachment ID in attIDs, up to
// maxPublishedRefsPerAttachment canonical artifact references
// ("scion://artifact/<id>") of live artifacts whose versions record that
// attachment as source_attachment_id, newest first, filtered to those the
// caller of ctx may read via canReadErr (ptone/scion#4599, ptone/scion#9579).
// Candidates the caller cannot read are dropped silently so no artifact ID
// leaks.
func (s *Service) PublishedFromAttachments(ctx context.Context, attIDs []string) map[string][]string {
	if len(attIDs) == 0 {
		return nil
	}
	b, ok := s.backend()
	if !ok {
		return nil
	}
	if _, _, _, ok := s.host.Principal(ctx); !ok {
		return nil
	}
	byAtt, err := b.store.ListArtifactsBySourceAttachments(ctx, attIDs)
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: list artifacts by source attachments failed", "error", err)
		return nil
	}
	if len(byAtt) == 0 {
		return nil
	}
	out := make(map[string][]string, len(byAtt))
	for attID, candidates := range byAtt {
		if ctx.Err() != nil {
			break
		}
		var refs []string
		for _, a := range candidates {
			if ctx.Err() != nil {
				break
			}
			readable, rerr := s.canReadErr(ctx, b, a)
			if rerr != nil {
				slog.ErrorContext(ctx, "artifacts: published attachment read check failed", "artifact", a.ID, "error", rerr)
				continue
			}
			if !readable {
				continue
			}
			refs = append(refs, FormatRef(a.ID, 0))
			if len(refs) >= maxPublishedRefsPerAttachment {
				break
			}
		}
		if len(refs) > 0 {
			out[attID] = refs
		}
	}
	return out
}

// MayReadAttachments reports whether the caller of ctx may read the
// attachments bound to message messageID, for the paths that list them
// (history, the send echo, delivery planning; ptone/scion#4596). It asks
// the same two host questions as the read rule of a message attachment
// (canReadAttachmentScope), in the same order, without a row:
// MessageScopeHost.PermitsMessageRead, then MayReadMessage.
// messageProjectID is the project the message's attachment rows record
// (all rows of one message are bound by one send, so any row's value
// serves). A host without MessageScopeHost answers false.
func (s *Service) MayReadAttachments(ctx context.Context, messageID string, messageProjectID *string) bool {
	mh, ok := s.host.(MessageScopeHost)
	if !ok || messageID == "" {
		return false
	}
	if !mh.PermitsMessageRead(ctx) {
		return false
	}
	return mh.MayReadMessage(ctx, messageID, messageProjectID)
}

// DeliveryRedirectTTL is the lifetime of the object-store URL a broker is
// redirected to when it redeems an attachment delivery capability
// (ptone/scion#4596).
const DeliveryRedirectTTL = 60 * time.Second

// ServeBoundAttachment answers a broker redeeming a delivery capability
// for attachment artifactID, which must be bound to message messageID
// (ptone/scion#4596). It checks no caller: the host
// calls it only from its capability redemption route, after the capability
// (issued under the read decision for the recipient) has been verified and
// spent. The local provider streams the bytes; an object store answers a
// redirect to a URL with a DeliveryRedirectTTL lifetime. On ServeNotFound
// nothing is written.
func (s *Service) ServeBoundAttachment(w http.ResponseWriter, r *http.Request, artifactID, messageID string) ServeOutcome {
	ctx := r.Context()
	b, ok := s.backend()
	if !ok || !canonicalID(artifactID) || messageID == "" {
		return ServeNotFound
	}
	a, err := b.store.GetAttachment(ctx, artifactID)
	if err != nil || a == nil || a.ID != artifactID || a.ScopeKind != ScopeKindMessage || a.ScopeRef != messageID {
		if err != nil && !errors.Is(err, ErrNotFound) {
			slog.ErrorContext(ctx, "artifacts: bound attachment lookup failed", "error", err)
		}
		return ServeNotFound
	}
	f, err := attachmentFile(ctx, b, a)
	if err != nil {
		return ServeNotFound
	}
	how := deliverRedirect
	if b.blobs.Provider() == storage.ProviderLocal {
		how = deliverStream
	}
	serveFileTTL(w, r, b, f, how, false, DeliveryRedirectTTL)
	return ServeWritten
}

// ServeMessageAttachment serves attachment artifactID bound to message
// messageID for a conversation message read (ptone/scion#9579). Unlike
// ServeAttachment, it does not call host.Principal (so agents without
// project:artifact:read can download attachments of messages they can read);
// instead it enforces MayReadAttachments against the attachment's recorded
// MessageProjectID. Unlike ServeBoundAttachment, it honors ?stream=1 via
// deliveryFor and serves with normal serveFile headers and redirect TTL.
// On ServeNotFound or ServeRefused nothing is written.
func (s *Service) ServeMessageAttachment(w http.ResponseWriter, r *http.Request, artifactID, messageID string) ServeOutcome {
	ctx := r.Context()
	b, ok := s.backend()
	if !ok || !canonicalID(artifactID) || messageID == "" {
		return ServeNotFound
	}
	a, err := b.store.GetAttachment(ctx, artifactID)
	if err != nil || a == nil || a.ID != artifactID || a.ScopeKind != ScopeKindMessage || a.ScopeRef != messageID {
		if err != nil && !errors.Is(err, ErrNotFound) {
			slog.ErrorContext(ctx, "artifacts: message attachment lookup failed", "error", err)
		}
		return ServeNotFound
	}
	if !s.MayReadAttachments(ctx, messageID, a.MessageProjectID) {
		return ServeRefused
	}
	f, err := attachmentFile(ctx, b, a)
	if err != nil {
		return ServeNotFound
	}
	how := deliveryFor(r, b)
	serveFile(w, r, b, f, how, false)
	return ServeWritten
}

// RedeemDeliveryNonce spends the nonce of an attachment delivery capability
// and reports whether this was its first use (ptone/scion#4596).
func (s *Service) RedeemDeliveryNonce(ctx context.Context, nonce string) (bool, error) {
	b, ok := s.backend()
	if !ok {
		return false, ErrUnavailable
	}
	return b.store.RecordDeliveryRedemption(ctx, nonce, time.Now())
}

// SweepDeliveryRedemptions deletes redemption records older than before.
func (s *Service) SweepDeliveryRedemptions(ctx context.Context, before time.Time) (int, error) {
	b, ok := s.backend()
	if !ok {
		return 0, nil
	}
	return b.store.SweepDeliveryRedemptions(ctx, before)
}

// retireBatch is how many artifacts one retire store call deletes.
const retireBatch = 500

// RetireScope retires every attachment bound to message ref: kind must be
// ScopeKindMessage. The host calls it when it deletes the message; the
// attachments are unreadable from then on, and the blob sweep reclaims
// their bytes after its grace period.
func (s *Service) RetireScope(ctx context.Context, kind, ref string) (int, error) {
	if kind != ScopeKindMessage || ref == "" {
		return 0, fmt.Errorf("artifacts: RetireScope retires message scopes only")
	}
	b, ok := s.backend()
	if !ok {
		return 0, ErrUnavailable
	}
	return retireScope(ctx, b.store, kind, ref)
}

func retireScope(ctx context.Context, st Store, kind, ref string) (int, error) {
	total := 0
	for {
		n, err := st.RetireScope(ctx, kind, ref, &messageGoneActor, retireBatch)
		total += n
		if err != nil || n < retireBatch {
			return total, err
		}
	}
}

// scopePageSize is how many message refs the maintenance pass asks the
// ScopeChecker about at once, and maxScopePages how many such pages one
// pass checks, so a pass costs the same however many messages have
// attachments; the next pass goes on where it stopped. Variables so tests
// can use small pages.
var (
	scopePageSize = 100
	maxScopePages = 10
)

// maxRetireBatches bounds the batches of unsent uploads one pass retires,
// so one pass stays short; the next pass goes on.
const maxRetireBatches = 10

// RetireAttachmentsResult reports one attachment maintenance pass.
type RetireAttachmentsResult struct {
	// Unsent counts uploads retired for being older than UploadTTL.
	Unsent int
	// Orphaned counts message attachments retired because their message
	// is gone.
	Orphaned int
	// Checked counts the message refs asked about.
	Checked int
}

// AttachmentRetirer runs the attachment maintenance pass and keeps, between
// passes, the message ref the last one stopped after. The zero value starts
// from the beginning. It is not safe for concurrent use.
type AttachmentRetirer struct {
	cursor string
}

// Retire runs one attachment maintenance pass at now: it retires uploads
// not sent within UploadTTL, and, when checker is not nil, the attachments
// of messages the checker reports gone (ScopesExist with MessageScopeRef
// refs), checking at most maxScopePages pages of message refs from where
// the last pass stopped and wrapping at the end. The second covers
// messages removed without the delete hook, such as store-level purges. A
// ref the checker does not answer counts as existing. A checker error
// stops the pass, changes nothing more, and the next pass retries the same
// page.
func (r *AttachmentRetirer) Retire(ctx context.Context, st Store, checker ScopeChecker, now time.Time) (RetireAttachmentsResult, error) {
	var res RetireAttachmentsResult
	if st == nil {
		return res, nil
	}
	for range maxRetireBatches {
		n, err := st.RetireStaleUploads(ctx, now.Add(-UploadTTL), retireBatch)
		res.Unsent += n
		if err != nil {
			return res, err
		}
		if n < retireBatch {
			break
		}
	}
	if checker == nil {
		return res, nil
	}
	for range maxScopePages {
		page, err := st.ListLiveScopeRefs(ctx, ScopeKindMessage, r.cursor, scopePageSize)
		if err != nil {
			return res, err
		}
		if len(page) == 0 {
			r.cursor = ""
			return res, nil
		}
		refs := make([]string, len(page))
		for i, id := range page {
			refs[i] = MessageScopeRef(id)
		}
		exists, err := checker.ScopesExist(ctx, refs)
		if err != nil {
			return res, err
		}
		res.Checked += len(page)
		for i, id := range page {
			if e, known := exists[refs[i]]; known && !e {
				n, err := retireScope(ctx, st, ScopeKindMessage, id)
				res.Orphaned += n
				if err != nil {
					return res, err
				}
			}
		}
		if len(page) < scopePageSize {
			r.cursor = ""
			return res, nil
		}
		r.cursor = page[len(page)-1]
	}
	return res, nil
}

// CodeAttachmentNotShareable is the error code of the 409 a share, version
// or change of an attachment answers when the store refuses it under the
// artifact's lock (ErrAttachmentNotShareable). The artifact routes never
// look an attachment up, so a request names one only if it became one
// after the route read it.
const CodeAttachmentNotShareable = "attachment_not_shareable"

// backfillAttachmentNamespace is the fixed UUIDv5 namespace for deterministic
// artifact IDs created by legacy attachment backfill (ptone/scion#4600).
var backfillAttachmentNamespace = uuid.MustParse("9b2d3c4e-5f6a-4b7c-8d9e-0f1a2b3c4d5e")

// BackfillAttachmentArtifactID returns the deterministic artifact UUID for a
// backfilled legacy attachment linked to messageID (ptone/scion#4600). Using a
// deterministic UUIDv5 makes backfill idempotent and resumable across crashes
// and retries without a schema migration, and lets history/message reads
// deduplicate legacy links against backfilled artifact rows.
func BackfillAttachmentArtifactID(legacyID, messageID string) string {
	return uuid.NewSHA1(backfillAttachmentNamespace, []byte("scion:legacy-attachment-backfill:"+legacyID+":"+messageID)).String()
}

// BackfilledBlob describes a legacy attachment's bytes uploaded to the
// content-addressed artifact blob store.
type BackfilledBlob struct {
	Digest string
	Size   int64
}

// UploadBackfillAttachmentBlob streams body into the content-addressed
// artifact blob store and returns its SHA-256 digest and exact byte size
// (ptone/scion#4600). It is content-addressed and idempotent; callers upload
// the bytes once per legacy attachment even when linked to multiple messages.
func (s *Service) UploadBackfillAttachmentBlob(ctx context.Context, mediaType string, body io.Reader) (BackfilledBlob, error) {
	b, ok := s.backend()
	if !ok {
		return BackfilledBlob{}, ErrUnavailable
	}
	if mediaType == "" {
		mediaType = "application/octet-stream"
	}
	spool, err := spoolBody(body, b.maxFileBytes(ctx))
	if errors.Is(err, errTooLarge) {
		return BackfilledBlob{}, ErrAttachmentTooLarge
	}
	if err != nil {
		return BackfilledBlob{}, fmt.Errorf("artifacts: read legacy attachment: %w", err)
	}
	defer spool.Close()
	if err := s.putBlob(ctx, b, spool, mediaType); err != nil {
		return BackfilledBlob{}, fmt.Errorf("artifacts: store legacy attachment blob: %w", err)
	}
	return BackfilledBlob{Digest: spool.digest, Size: spool.size}, nil
}

// BackfillAttachmentParams describes one message-scoped artifact to create
// from a legacy webchat attachment (ptone/scion#4600).
type BackfillAttachmentParams struct {
	LegacyID          string
	SetLegacyIDColumn bool
	MessageID         string
	MessageProjectID  string
	OwnerKind         string
	OwnerRef          string
	Name              string
	MediaType         string
	Size              int64
	Digest            string
	CreatedAt         time.Time
}

const defaultBackfillAttachmentName = "attachment"

// NormalizeBackfillAttachmentName validates a legacy attachment filename
// against the same rules enforced by cleanFilePath (no path separators,
// no leading dots, no control/format characters, not a reserved path) and
// falls back to a safe name when a legacy filename would be rejected.
func NormalizeBackfillAttachmentName(name string) string {
	if clean, err := cleanFilePath(name); err == nil && !strings.Contains(clean, "/") && !isReservedPath(clean) {
		return clean
	}
	candidate := strings.ReplaceAll(name, "\\", "/")
	if idx := strings.LastIndex(candidate, "/"); idx >= 0 {
		candidate = candidate[idx+1:]
	}
	var b strings.Builder
	for _, r := range candidate {
		if r == utf8.RuneError || r < 0x20 || (r >= 0x7f && r <= 0x9f) || unicode.Is(unicode.Cf, r) {
			continue
		}
		b.WriteRune(r)
	}
	candidate = strings.TrimLeft(b.String(), ".")
	if len(candidate) > maxSegmentBytes {
		var out strings.Builder
		for _, r := range candidate {
			if out.Len()+utf8.RuneLen(r) > maxSegmentBytes {
				break
			}
			out.WriteRune(r)
		}
		candidate = out.String()
	}
	if clean, err := cleanFilePath(candidate); err == nil && !strings.Contains(clean, "/") && !isReservedPath(clean) {
		return clean
	}
	return defaultBackfillAttachmentName
}

// HasBackfilledAttachment reports whether a backfilled artifact row (live or
// soft-deleted) already exists for (legacyID, messageID).
func (s *Service) HasBackfilledAttachment(ctx context.Context, legacyID, messageID string) (bool, error) {
	b, ok := s.backend()
	if !ok {
		return false, ErrUnavailable
	}
	return b.store.HasBackfilledAttachment(ctx, BackfillAttachmentArtifactID(legacyID, messageID))
}

// BackfillMessageAttachment creates a message-scoped attachment artifact for a
// legacy attachment whose bytes have already been uploaded via
// UploadBackfillAttachmentBlob (ptone/scion#4600). It returns created=false,
// nil when the artifact was already backfilled (idempotent).
func (s *Service) BackfillMessageAttachment(ctx context.Context, p BackfillAttachmentParams) (bool, string, error) {
	b, ok := s.backend()
	if !ok {
		return false, "", ErrUnavailable
	}
	if p.LegacyID == "" || p.MessageID == "" || p.Digest == "" {
		return false, "", errors.New("artifacts: backfill requires legacy id, message id, and digest")
	}
	clean, err := cleanFilePath(p.Name)
	if err != nil || strings.Contains(clean, "/") || isReservedPath(clean) {
		return false, "", ErrAttachmentName
	}
	mediaType := p.MediaType
	if mediaType == "" {
		mediaType = "application/octet-stream"
	}
	ownerKind := p.OwnerKind
	if ownerKind == "" {
		ownerKind = PrincipalKindUser
	}
	ownerRef := p.OwnerRef
	if ownerRef == "" {
		ownerRef = "system"
	}
	createdAt := p.CreatedAt.UTC()
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	artID := BackfillAttachmentArtifactID(p.LegacyID, p.MessageID)
	msgProj := p.MessageProjectID
	legacyCol := ""
	if p.SetLegacyIDColumn {
		legacyCol = p.LegacyID
	}
	a := &Artifact{
		ID:                 artID,
		ScopeKind:          ScopeKindMessage,
		ScopeRef:           p.MessageID,
		OwnerKind:          ownerKind,
		OwnerRef:           ownerRef,
		Title:              clean,
		CurrentSeq:         1,
		CreatedAt:          createdAt,
		UpdatedAt:          createdAt,
		MessageProjectID:   &msgProj,
		LegacyAttachmentID: legacyCol,
	}
	v := &Version{
		ID:            uuid.NewString(),
		ArtifactID:    artID,
		Seq:           1,
		Kind:          VersionKindAttachment,
		EntryPath:     clean,
		TotalBytes:    p.Size,
		FileCount:     1,
		CreatedByKind: ownerKind,
		CreatedByRef:  ownerRef,
		CreatedAt:     createdAt,
		State:         VersionStateReady,
	}
	f := File{
		VersionID: v.ID,
		Path:      clean,
		Size:      p.Size,
		SHA256:    p.Digest,
		MediaType: mediaType,
	}
	created, err := b.store.BackfillMessageAttachment(ctx, a, v, f)
	if err != nil {
		return false, "", err
	}
	return created, artID, nil
}

func writeAttachmentNotShareable(w http.ResponseWriter) {
	writeError(w, http.StatusConflict, CodeAttachmentNotShareable,
		"attachments cannot be shared, versioned or changed")
}

// versionInfoForViewer builds VersionInfo for v and populates SourceMessageID
// (and its chat conversation route when available) only when the caller of ctx
// may read the source message (ptone/scion#4599).
func (s *Service) versionInfoForViewer(ctx context.Context, b backend, v *Version, files []File) *VersionInfo {
	vi := versionInfo(v, files)
	if v.SourceMessageID != "" && s.canReadSourceMessage(ctx, b, v) {
		s.populateSourceMessageRoute(ctx, vi, v.SourceMessageID)
	}
	return vi
}

// populateSourceMessageRoute sets SourceMessageID and, when the host implements
// MessageRouteHost, the source conversation route fields. Callers must have
// already verified that the viewer of ctx may read messageID.
func (s *Service) populateSourceMessageRoute(ctx context.Context, vi *VersionInfo, messageID string) {
	vi.SourceMessageID = messageID
	if rh, ok := s.host.(MessageRouteHost); ok {
		if route, ok := rh.MessageRoute(ctx, messageID); ok && route.ConversationKey != "" {
			vi.SourceConversationKey = route.ConversationKey
			vi.SourceProjectID = route.ProjectID
		}
	}
}

// canReadSourceMessage reports whether the caller of ctx may read the message
// v was published from. It uses the same MessageScopeHost check as attachment
// reads so provenance links never leak to viewers who cannot read the message.
func (s *Service) canReadSourceMessage(ctx context.Context, b backend, v *Version) bool {
	if v.SourceMessageID == "" {
		return false
	}
	var msgProjectID *string
	if v.SourceAttachmentID != "" {
		if att, err := b.store.GetAttachment(ctx, v.SourceAttachmentID); err == nil && att != nil {
			msgProjectID = att.MessageProjectID
		}
	}
	return s.MayReadAttachments(ctx, v.SourceMessageID, msgProjectID)
}
