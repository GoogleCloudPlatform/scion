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
	"io/fs"
	"log/slog"
	"mime"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
)

// Agents attach files by path: `scion message --attach` copies each file into
// the project's scratchpad shared dir and sends the container-visible path.
// Web chat, though, renders attachments from the W7 tables — a row in
// webchat_attachment for the file and a row in webchat_message_attachment
// linking it to a message. This file bridges the two: the paths on an agent's
// outbound message are copied into the attachment store and recorded, so an
// agent's screenshot or code file renders in the thread the same way a user's
// upload does.
//
// The linkage row needs the message ID, which does not exist until the message
// is persisted — in the outbound handler on the direct path, and in the
// broker's deliverToUser otherwise. The refs therefore travel in the message
// metadata under attachmentsMetadataKey (the same key the user-upload path
// uses), and whoever persists the message links them.

// attachmentsMetadataKey aliases the canonical constant from pkg/messages so
// that existing hub call sites continue to compile without a bulk rename.
const attachmentsMetadataKey = messages.AttachmentsMetadataKey

// agentAttachmentMimes maps the extensions agents commonly attach to a MIME
// type. Consulted before mime.TypeByExtension, whose answer depends on the
// host's mime.types file and gets code extensions wrong (.ts is video/mp2t
// there, which would cost the file its inline code preview).
var agentAttachmentMimes = map[string]string{
	".gif":  "image/gif",
	".jpeg": "image/jpeg",
	".jpg":  "image/jpeg",
	".png":  "image/png",
	".webp": "image/webp",

	".md":   "text/markdown",
	".txt":  "text/plain",
	".csv":  "text/csv",
	".log":  "text/plain",
	".json": "application/json",
	".toml": "application/toml",
	".yaml": "application/x-yaml",
	".yml":  "application/x-yaml",

	".go":    "text/plain",
	".py":    "text/plain",
	".rs":    "text/plain",
	".ts":    "text/plain",
	".tsx":   "text/plain",
	".jsx":   "text/plain",
	".sql":   "text/plain",
	".html":  "text/html",
	".htm":   "text/html",
	".shtml": "text/html",
	".xhtml": "application/xhtml+xml",
	".mhtml": "multipart/related",
	".mht":   "multipart/related",
	".svg":   "image/svg+xml",
	".css":   "text/css",
	".xml":   "text/xml",

	".pdf": "application/pdf",
	".zip": "application/zip",
}

// attachmentMimeForName guesses a MIME type from a filename.
func attachmentMimeForName(name string) string {
	// Check normalized markup extensions first so trailing spaces/dots or ADS
	// spellings still resolve to their canonical download-only MIME type.
	if m, ok := markupAttachmentMime(name); ok {
		return m
	}
	ext := strings.ToLower(filepath.Ext(name))
	if m, ok := agentAttachmentMimes[ext]; ok {
		return m
	}
	if m := mime.TypeByExtension(ext); m != "" {
		if idx := strings.Index(m, ";"); idx >= 0 {
			m = strings.TrimSpace(m[:idx])
		}
		return m
	}
	return "application/octet-stream"
}

// agentAttachmentRelPath maps a container-visible attachment path to its path
// relative to the host directory backing the project's scratchpad shared dir.
//
// Only paths inside that shared dir are accepted. An agent names the files it
// attaches, so anything else would let it have the hub read arbitrary files
// off its own disk and publish them into a chat.
//
// The result is relative, and deliberately not joined onto the host dir here:
// the agent owns every component of it, so it has to be resolved against an
// os.Root rather than handed to a path-based os call. IsLocal below rules out
// a lexical escape; only the root rules out a symlinked component.
func agentAttachmentRelPath(agentPath string) (string, bool) {
	if agentPath == "" {
		return "", false
	}
	clean := path.Clean(agentPath)
	// Shared dirs mount at /scion-volumes/<name>, or under the workspace when
	// declared in-workspace. Both targets the layout authority computes are
	// accepted regardless of how the project declares the dir: the sending
	// CLI probes them in this order.
	for _, target := range projectfs.SharedDirTargets(attachmentSharedDirName, "") {
		rel, ok := strings.CutPrefix(clean, target+"/")
		if !ok || rel == "" {
			continue
		}
		// Rejects "..", absolute paths and empty elements — the cleaned path
		// cannot escape the shared dir.
		if !filepath.IsLocal(rel) {
			return "", false
		}
		return rel, true
	}
	return "", false
}

// AttachmentWarning names one attachment the hub could not record or bind on
// a message. The send itself still goes ahead; the warning is returned to the
// sender so the drop is not silent (ptone/scion#3667, ptone/scion#6766).
type AttachmentWarning struct {
	// ID is the uploaded attachment ID when the warning concerns a named
	// attachment upload that could not be bound. Omitted for staged-path
	// ingestion warnings.
	ID string `json:"id,omitempty"`
	// Path is the attachment path or filename as supplied by the sender.
	Path string `json:"path"`
	// Reason is a short, host-independent explanation. It never contains the
	// hub's own filesystem paths.
	Reason string `json:"reason"`
}

// Reasons reported in AttachmentWarning. The not-found reason is the common
// one: the sending CLI staged the file on its own broker, and the hub reads
// the scratchpad shared dir on the hub host, where the file does not exist.
const (
	attachmentWarnNotFound    = "file not found on the hub host; the attachment may have been staged on a different broker than the hub"
	attachmentWarnNoSharedDir = "the scratchpad shared dir is not available on the hub host"
	attachmentWarnTooMany     = "too many attachments; only the first entries were recorded"
	attachmentWarnPermission  = "permission denied reading the file on the hub host"
	attachmentWarnStoreFailed = "the hub failed to store the attachment"
	attachmentWarnBadFilename = "the file name is not allowed"
	attachmentWarnUnreadable  = "the file could not be read on the hub host"
)

// attachmentWarningReason maps a storeAgentAttachment error to a warning
// reason. Raw errors are not passed through: os errors embed paths, and the
// hub's host layout is none of the sender's business.
func attachmentWarningReason(err error) string {
	var skip attachmentSkipError
	switch {
	case errors.As(err, &skip):
		return string(skip)
	case errors.Is(err, fs.ErrNotExist):
		return attachmentWarnNotFound
	case errors.Is(err, fs.ErrPermission):
		return attachmentWarnPermission
	case errors.Is(err, errAttachmentStore):
		return attachmentWarnStoreFailed
	case errors.Is(err, errAttachmentFilename):
		return attachmentWarnBadFilename
	default:
		return attachmentWarnUnreadable
	}
}

// warnAll returns one warning per path with the same reason.
func warnAll(paths []string, reason string) []AttachmentWarning {
	out := make([]AttachmentWarning, 0, len(paths))
	for _, p := range paths {
		out = append(out, AttachmentWarning{Path: p, Reason: reason})
	}
	return out
}

// ingestAgentAttachments records the files an agent attached to an outbound
// message as chat attachments and returns their refs. Files that cannot be
// read or are not allowed are skipped rather than failing the message — an
// agent's reply is worth delivering without its attachment — but every skip
// is returned as an AttachmentWarning so the caller can tell the sender.
//
// A hub with no chat or attachment store records nothing and warns about
// nothing: there the paths still travel on the message itself, and nothing
// was attempted that could fail.
func (s *Server) ingestAgentAttachments(ctx context.Context, projectID, senderID string, paths []string) ([]AttachmentRef, []AttachmentWarning) {
	if len(paths) == 0 {
		return nil, nil
	}

	s.mu.RLock()
	wcs := s.webChatStore
	as := s.attachmentStore
	s.mu.RUnlock()
	if wcs == nil || as == nil {
		return nil, nil
	}

	sp := s.resolveScratchpad(ctx, projectID)
	if sp == nil {
		s.messageLog.ErrorContext(ctx, "Agent attachments dropped: no scratchpad shared dir on this host",
			"project_id", projectID, "count", len(paths), "paths", paths)
		return nil, warnAll(paths, attachmentWarnNoSharedDir)
	}

	var warnings []AttachmentWarning
	if len(paths) > MaxAttachmentsPerMessage {
		s.messageLog.Warn("Agent attachments truncated",
			"project_id", projectID, "count", len(paths), "max", MaxAttachmentsPerMessage)
		warnings = append(warnings, warnAll(paths[MaxAttachmentsPerMessage:], attachmentWarnTooMany)...)
		paths = paths[:MaxAttachmentsPerMessage]
	}

	// One root for the batch, opened through the layout authority
	// (Resolved.Open; on a shared backend pkg/shareddirs' anchored O_NOFOLLOW
	// walk): agents mount this dir read-write, so the path under it is
	// attacker-controlled and has to be resolved per component. Nothing is
	// created: a missing scratchpad holds no file to attach.
	root, err := sp.resolution.Resolved.Open(false)
	if err != nil {
		s.messageLog.ErrorContext(ctx, "Agent attachments dropped: cannot open scratchpad shared dir",
			"project_id", projectID, "count", len(paths), "error", err)
		return nil, append(warnAll(paths, attachmentWarnNoSharedDir), warnings...)
	}
	defer func() { _ = root.Close() }()

	refs := make([]AttachmentRef, 0, len(paths))
	var skipped []AttachmentWarning
	for _, p := range paths {
		ref, err := s.storeAgentAttachment(ctx, wcs, as, root, projectID, senderID, p)
		if err != nil {
			s.messageLog.Warn("Failed to record agent attachment",
				"project_id", projectID, "path", p, "error", err)
			skipped = append(skipped, AttachmentWarning{Path: p, Reason: attachmentWarningReason(err)})
			continue
		}
		refs = append(refs, ref)
	}
	// Keep warnings in the order the sender listed the paths.
	return refs, append(skipped, warnings...)
}

// storeAgentAttachment copies one agent-attached file into the attachment
// store and writes its metadata row.
//
// root is anchored on the project's scratchpad shared dir; rel is resolved
// through it, so a symlink at any component is refused rather than followed.
func (s *Server) storeAgentAttachment(ctx context.Context, wcs WebChatStore, as AttachmentStore,
	root *os.Root, projectID, senderID, agentPath string) (AttachmentRef, error) {

	rel, ok := agentAttachmentRelPath(agentPath)
	if !ok {
		return AttachmentRef{}, errAttachmentOutsideSharedDir
	}

	f, info, err := openWorkspaceRegularForRead(root, rel, nil)
	if err != nil {
		if errors.Is(err, errWorkspaceWriteRefused) {
			return AttachmentRef{}, errAttachmentNotRegular
		}
		return AttachmentRef{}, err
	}
	defer func() { _ = f.Close() }()
	if info.Size() > s.ResolvedUploads().EffectiveMaxAttachmentSize() {
		return AttachmentRef{}, errAttachmentTooLarge
	}

	name, err := SanitizeFilename(path.Base(rel))
	if err != nil {
		return AttachmentRef{}, fmt.Errorf("%w: %w", errAttachmentFilename, err)
	}

	mimeType := attachmentMimeForName(name)
	meta, err := as.Save(ctx, projectID, name, f, info.Size(), mimeType)
	if err != nil {
		return AttachmentRef{}, fmt.Errorf("%w: %w", errAttachmentStore, err)
	}
	meta.UploadedBy = senderID

	if err := wcs.CreateAttachment(ctx, meta); err != nil {
		// Leave no orphaned bytes behind when the metadata row fails.
		if delErr := as.Delete(ctx, projectID, meta.ID); delErr != nil {
			// The blob is orphaned after all. Say so: nothing else will.
			s.messageLog.Error("Failed to delete orphaned attachment blob",
				"project_id", projectID, "attachment", meta.ID, "error", delErr)
		}
		return AttachmentRef{}, fmt.Errorf("%w: %w", errAttachmentStore, err)
	}

	return AttachmentRef{
		ID:       meta.ID,
		Name:     meta.Filename,
		MimeType: meta.MimeType,
		Size:     meta.Size,
	}, nil
}

// attachmentRefsMetadata encodes refs for transport in message metadata,
// returning false when there is nothing to carry.
func attachmentRefsMetadata(refs []AttachmentRef) (string, bool) {
	if len(refs) == 0 {
		return "", false
	}
	encoded, err := json.Marshal(refs)
	if err != nil {
		return "", false
	}
	return string(encoded), true
}

// parseAttachmentRefs decodes the refs a message carries in its metadata.
func parseAttachmentRefs(metadata map[string]string) []AttachmentRef {
	raw := metadata[attachmentsMetadataKey]
	if raw == "" {
		return nil
	}
	var refs []AttachmentRef
	if err := json.Unmarshal([]byte(raw), &refs); err != nil {
		return nil
	}
	return refs
}

// linkAttachmentRefs attaches recorded files to a persisted message and
// returns the refs it linked, the ones the message's history lists. Failures
// are logged, not returned: the message itself is already delivered.
func linkAttachmentRefs(ctx context.Context, wcs WebChatStore, messageID string, refs []AttachmentRef, log *slog.Logger) []AttachmentRef {
	if wcs == nil || messageID == "" {
		return nil
	}
	var linked []AttachmentRef
	for _, ref := range refs {
		if ref.ID == "" {
			continue
		}
		if err := wcs.LinkAttachmentToMessage(ctx, messageID, ref.ID); err != nil {
			if log != nil {
				log.Error("Failed to link attachment to message",
					"message_id", messageID, "attachment", ref.ID, "error", err)
			}
			continue
		}
		linked = append(linked, ref)
	}
	return linked
}

// linkSenderOwnedAttachmentRefs is linkAttachmentRefs for refs taken from
// message metadata. A ref is linked only when its attachment row belongs to
// the sender: a file of the sender's project (senderProjectID), or a file
// with no project uploaded by senderID. Anything else, and any lookup error,
// is skipped and logged. It returns the refs it linked.
func linkSenderOwnedAttachmentRefs(ctx context.Context, wcs WebChatStore, messageID, senderProjectID, senderID string, refs []AttachmentRef, log *slog.Logger) []AttachmentRef {
	if wcs == nil || messageID == "" {
		return nil
	}
	owned := make([]AttachmentRef, 0, len(refs))
	for _, ref := range refs {
		if ref.ID == "" {
			continue
		}
		meta, err := wcs.GetAttachment(ctx, ref.ID)
		if err != nil || meta == nil {
			if log != nil {
				log.Warn("Attachment not linked: lookup failed",
					"message_id", messageID, "attachment", ref.ID, "error", err)
			}
			continue
		}
		if !attachmentOwnedBySender(meta, senderProjectID, senderID) {
			if log != nil {
				log.Info("Attachment not linked: not owned by the sender",
					"message_id", messageID, "attachment", ref.ID, "sender", senderID)
			}
			continue
		}
		owned = append(owned, ref)
	}
	return linkAttachmentRefs(ctx, wcs, messageID, owned, log)
}

// attachmentOwnedBySender reports whether a file belongs to a sender: a file
// of the sender's project, or a project-less file the sender uploaded.
func attachmentOwnedBySender(meta *AttachmentMeta, senderProjectID, senderID string) bool {
	if meta.ProjectID != "" {
		return senderProjectID != "" && meta.ProjectID == senderProjectID
	}
	return senderID != "" && meta.UploadedBy == senderID
}

// Sentinel errors for skipped attachments, reported in the ingest log line.
type attachmentSkipError string

func (e attachmentSkipError) Error() string { return string(e) }

const (
	errAttachmentOutsideSharedDir attachmentSkipError = "path is outside the project's scratchpad shared dir"
	errAttachmentNotRegular       attachmentSkipError = "not a regular file"
	errAttachmentTooLarge         attachmentSkipError = "file exceeds the maximum attachment size"
)

// Wrapping sentinels: they classify a failure for AttachmentWarning without
// changing the underlying error that is logged.
var (
	errAttachmentStore    = errors.New("attachment store failed")
	errAttachmentFilename = errors.New("attachment filename rejected")
)
