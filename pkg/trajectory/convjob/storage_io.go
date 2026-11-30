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

package convjob

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convjob/stream"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/l1"
	"golang.org/x/oauth2"
	"google.golang.org/api/googleapi"
)

// Failure classification per contract-v3 §F:
//
//   - Fatal (batch abort, partial summary preserved, NO marker written):
//
//   - FailureKindFatalAuth: typed storage auth/authz errors
//     (storage.ErrAccessDenied, *googleapi.Error 401/403, *oauth2.RetrieveError).
//
//   - FailureKindFatalCancel: parent context cancellation or deadline.
//
//   - Permanent (run marked parse_failed; create-if-absent failed.p{pv}.s{seq}.json
//     written immediately unless a completion marker already exists):
//
//   - FailureClassListingError: malformed raw path or mixed harnesses.
//
//   - FailureClassManifestInvalid: corrupt manifest JSON, identity or
//     object_path mismatch, missing committed_at, attribution error.
//
//   - FailureClassReassemblyInvalid: contiguity gap, invalid byte range,
//     missing raw_sha256, declared size cap breach, corrupt gzip/trailer,
//     decompression bomb (> declared length), length or raw_sha256 mismatch.
//
//   - FailureClassProtocolError: invalid converter JSONL output or missing
//     required parsed_offsets / state trailer lines.
//
//   - FailureClassHashConflict: existing output object has a differing
//     SHA-256 (never overwritten).
//
//   - FailureClassPanic: recovered panic during run conversion.
//
//   - Attempt-counted (run marked parse_failed; create-if-absent
//     attempt.p{pv}.s{seq}.n{1..3}.json written on each attempt, and
//     failed.p{pv}.s{seq}.json written on attempt 3, unless a completion marker
//     already exists):
//
//   - FailureClassBudgetExceeded: per-run parent memory budget exceeded.
//
//   - FailureClassConverterTimeout: converter or single-run child wall-clock
//     timeout while the parent job context is still active.
//
//   - FailureClassConverterStdoutExceeded: converter exceeded stdout cap.
//
//   - FailureClassConverterExit: converter subprocess exited non-zero or by signal.
//
//   - FailureClassChildCrash: single-run worker child crashed, OOM-killed, or
//     exited without a valid result.
//
//   - Transient (run marked parse_failed, NO attempt or failed marker written;
//     automatically retried on the next invocation):
//
//   - Storage 5xx, 429, network/transport errors, mid-body read errors, or
//     other non-auth I/O failures during List, Download, or Upload.
//
//   - Local work-dir / temp-file filesystem I/O failures (ENOSPC, EIO).
//
//   - Subprocess start failures (EAGAIN, ENOMEM).
//
//   - Any unclassified error defaults to Transient.
const (
	FailureKindPermanent   = "permanent"
	FailureKindAttempt     = "attempt"
	FailureKindTransient   = "transient"
	FailureKindFatalAuth   = "fatal_auth"
	FailureKindFatalCancel = "fatal_cancel"

	MaxRetryAttempts = 3
)

const (
	FailureClassListingError            = "listing_error"
	FailureClassManifestInvalid         = "manifest_invalid"
	FailureClassReassemblyInvalid       = "reassembly_invalid"
	FailureClassBudgetExceeded          = "budget_exceeded"
	FailureClassConverterTimeout        = "converter_timeout"
	FailureClassConverterStdoutExceeded = "converter_stdout_exceeded"
	FailureClassConverterExit           = "converter_exit"
	FailureClassChildCrash              = "child_crash"
	FailureClassFileSizeExceeded        = "file_size_exceeded"
	FailureClassDescendantAlive         = "descendant_alive"
	FailureClassProtocolError           = "protocol_error"
	FailureClassSpoolIntegrity          = "spool_integrity"
	FailureClassHashConflict            = "hash_conflict"
	FailureClassPanic                   = "panic"
)

// Idempotent upload retry parameters (contract-v3 §F).
var (
	uploadRetryMaxAttempts = 4
	uploadRetryBaseDelay   = 50 * time.Millisecond
)

// classifiedRunError tags an error with an explicit FailureKind and
// FailureClass. Unclassified errors always default to FailureKindTransient.
type classifiedRunError struct {
	kind  string
	class string
	err   error
}

func (e *classifiedRunError) Error() string { return e.err.Error() }
func (e *classifiedRunError) Unwrap() error { return e.err }

func permanentErr(class string, err error) error {
	return &classifiedRunError{kind: FailureKindPermanent, class: class, err: err}
}

func attemptErr(class string, err error) error {
	return &classifiedRunError{kind: FailureKindAttempt, class: class, err: err}
}

// classifyRunFailure returns the explicit FailureKind and FailureClass for err.
// Deterministic local failures (bufio.ErrTooLong, syscall.EFBIG) are classified
// explicitly. Any remaining unclassified error defaults to FailureKindTransient
// (and is logged) so transient storage/local I/O errors can never poison a
// healthy run.
func classifyRunFailure(err error) (kind, class string) {
	if err == nil {
		return "", ""
	}
	var ce *classifiedRunError
	if errors.As(err, &ce) {
		return ce.kind, ce.class
	}
	if errors.Is(err, stream.ErrProtocol) {
		return FailureKindPermanent, FailureClassProtocolError
	}
	if errors.Is(err, stream.ErrSpoolIntegrity) {
		return FailureKindPermanent, FailureClassSpoolIntegrity
	}
	if errors.Is(err, stream.ErrBudgetExceeded) {
		return FailureKindAttempt, FailureClassBudgetExceeded
	}
	var hc *HashConflictError
	if errors.As(err, &hc) {
		return FailureKindPermanent, FailureClassHashConflict
	}
	if errors.Is(err, bufio.ErrTooLong) {
		return FailureKindPermanent, FailureClassProtocolError
	}
	if isFileSizeLimitErr(err) {
		return FailureKindAttempt, FailureClassFileSizeExceeded
	}
	log.Printf("convjob: unclassified run error treated as transient: %v", err)
	return FailureKindTransient, ""
}

// HashConflictError is returned when a create-if-absent write encounters an
// existing object whose SHA-256 differs from the expected content.
type HashConflictError struct {
	Path       string
	WantSHA256 string
	GotSHA256  string
}

func (e *HashConflictError) Error() string {
	return fmt.Sprintf("object %s already exists with conflicting sha256 (existing=%s, want=%s)",
		e.Path, e.GotSHA256, e.WantSHA256)
}

// fatalStorageAuthError wraps a typed storage authentication/authorization
// failure returned directly from a storage client call (List/Download/Upload/
// Exists) so validation or reassembly errors can never be misclassified as a
// batch-aborting auth failure.
type fatalStorageAuthError struct {
	err error
}

func (e *fatalStorageAuthError) Error() string { return e.err.Error() }
func (e *fatalStorageAuthError) Unwrap() error { return e.err }

func isRetryableUploadError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, storage.ErrPreconditionFailed) || IsStorageAuthError(err) || errors.Is(err, stream.ErrSpoolIntegrity) {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return true
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// WriteIfAbsentVerify writes content to objectPath using create-if-absent
// (IfGenerationMatch=0) with bounded retries on transient upload errors
// (contract-v3 §F). If the object already exists, it reads the existing object
// and verifies its SHA-256 matches content:
//   - matching hash -> (written=false, sha256Hex, nil)
//   - differing hash -> (written=false, "", *HashConflictError)
func WriteIfAbsentVerify(
	ctx context.Context,
	store storage.Storage,
	objectPath string,
	content []byte,
	contentType string,
) (written bool, sha256Hex string, err error) {
	return writeIfAbsentVerifyReader(ctx, store, objectPath, bytes.NewReader(content), contentType)
}

// WriteFileIfAbsentVerify streams a file from disk into objectPath using
// create-if-absent (IfGenerationMatch=0) with bounded retries on transient
// upload errors, and verifies SHA-256 on precondition failure without buffering
// the entire file in memory.
func WriteFileIfAbsentVerify(
	ctx context.Context,
	store storage.Storage,
	objectPath string,
	filePath string,
	contentType string,
) (written bool, sha256Hex string, err error) {
	wantHash, err := hashFileSHA256(filePath)
	if err != nil {
		return false, "", fmt.Errorf("hash %s: %w", filePath, err)
	}

	zero := int64(0)
	maxAttempts := uploadRetryMaxAttempts
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	var upErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			delay := uploadRetryBaseDelay << (attempt - 1)
			if sErr := sleepWithContext(ctx, delay); sErr != nil {
				return false, "", sErr
			}
		}
		f, oErr := openFileReadOnly(filePath)
		if oErr != nil {
			return false, "", fmt.Errorf("open %s: %w", filePath, oErr)
		}
		_, upErr = store.Upload(ctx, objectPath, f, storage.UploadOptions{
			ContentType:       contentType,
			IfGenerationMatch: &zero,
			Idempotent:        true,
		})
		_ = f.Close()
		if upErr == nil {
			return true, wantHash, nil
		}
		if !isRetryableUploadError(upErr) {
			break
		}
	}
	return handleWritePreconditionOrErr(ctx, store, objectPath, wantHash, upErr)
}

// verifyingUploadReader enforces exact byte count and SHA-256 digest in-stream
// during a single-pass upload read, closing the verify-then-upload TOCTOU
// window. It never delivers bytes beyond want and returns an error wrapping
// stream.ErrSpoolIntegrity instead of io.EOF on any size or digest mismatch so
// storage providers (GCS via CloseWithError, Local via temp-file abort) abort
// without committing.
type verifyingUploadReader struct {
	r       io.Reader
	h       hash.Hash
	n       int64
	want    int64
	wantHex string
	err     error
}

func (v *verifyingUploadReader) Read(p []byte) (int, error) {
	if v.err != nil {
		return 0, v.err
	}
	rem := v.want - v.n
	if rem == 0 {
		// Already delivered exactly v.want bytes; probe 1 byte to detect any
		// trailing growth beyond v.want before checking the digest at EOF.
		var probe [1]byte
		pn, perr := v.r.Read(probe[:])
		if pn > 0 {
			v.err = fmt.Errorf("output spool grew past expected %d bytes during upload: %w", v.want, stream.ErrSpoolIntegrity)
			return 0, v.err
		}
		if perr == io.EOF {
			gotHex := hex.EncodeToString(v.h.Sum(nil))
			if !strings.EqualFold(gotHex, v.wantHex) {
				v.err = fmt.Errorf("output spool sha256 mismatch during upload (got %s, want %s): %w", gotHex, v.wantHex, stream.ErrSpoolIntegrity)
				return 0, v.err
			}
			return 0, io.EOF
		}
		if perr != nil {
			v.err = perr
			return 0, perr
		}
		return 0, nil
	}
	buf := p
	if int64(len(buf)) > rem {
		buf = buf[:rem]
	}
	n, err := v.r.Read(buf)
	if n > 0 {
		_, _ = v.h.Write(buf[:n])
		v.n += int64(n)
	}
	if err == io.EOF {
		if v.n != v.want {
			v.err = fmt.Errorf("output spool truncated during upload (got %d bytes, want %d): %w", v.n, v.want, stream.ErrSpoolIntegrity)
			return n, v.err
		}
		gotHex := hex.EncodeToString(v.h.Sum(nil))
		if !strings.EqualFold(gotHex, v.wantHex) {
			v.err = fmt.Errorf("output spool sha256 mismatch during upload (got %s, want %s): %w", gotHex, v.wantHex, stream.ErrSpoolIntegrity)
			return n, v.err
		}
		return n, io.EOF
	}
	if err != nil {
		v.err = err
		return n, err
	}
	return n, nil
}

// WriteHandleIfAbsentVerify streams an open, parent-held *os.File (typically an
// immediately-unlinked anonymous file) into objectPath using create-if-absent
// (IfGenerationMatch=0) with bounded retries on transient upload errors.
//
// On each upload attempt, it seeks f to 0 and streams it through
// verifyingUploadReader, which verifies exact byte count and SHA-256 against
// wantSize and wantHash in-stream (single pass, no verify-then-upload TOCTOU).
// Any mismatch or missing digest returns stream.ErrSpoolIntegrity instead of
// io.EOF so storage providers abort without committing.
func WriteHandleIfAbsentVerify(
	ctx context.Context,
	store storage.Storage,
	objectPath string,
	f *os.File,
	wantSize int64,
	wantHash string,
	contentType string,
) (written bool, sha256Hex string, err error) {
	if f == nil || wantHash == "" || wantSize < 0 {
		return false, "", fmt.Errorf("output handle integrity error for %s: missing handle, negative size, or empty digest: %w", objectPath, stream.ErrSpoolIntegrity)
	}
	zero := int64(0)
	maxAttempts := uploadRetryMaxAttempts
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	var upErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			delay := uploadRetryBaseDelay << (attempt - 1)
			if sErr := sleepWithContext(ctx, delay); sErr != nil {
				return false, "", sErr
			}
		}
		if _, sErr := f.Seek(0, io.SeekStart); sErr != nil {
			return false, "", fmt.Errorf("seek output handle for %s: %w", objectPath, sErr)
		}
		vr := &verifyingUploadReader{
			r:       f,
			h:       sha256.New(),
			want:    wantSize,
			wantHex: wantHash,
		}
		_, upErr = store.Upload(ctx, objectPath, vr, storage.UploadOptions{
			ContentType:       contentType,
			IfGenerationMatch: &zero,
			Idempotent:        true,
		})
		if upErr == nil {
			return true, wantHash, nil
		}
		if errors.Is(upErr, stream.ErrSpoolIntegrity) {
			return false, "", upErr
		}
		if !isRetryableUploadError(upErr) {
			break
		}
	}
	return handleWritePreconditionOrErr(ctx, store, objectPath, wantHash, upErr)
}

// WriteVerifiedFileIfAbsent opens filePath once, verifies its full size and
// SHA-256 against wantSize and wantHash on the open descriptor, and uploads
// from that same descriptor via WriteHandleIfAbsentVerify (eliminating
// path-reopen TOCTOU).
func WriteVerifiedFileIfAbsent(
	ctx context.Context,
	store storage.Storage,
	objectPath string,
	filePath string,
	wantSize int64,
	wantHash string,
	contentType string,
) (written bool, sha256Hex string, err error) {
	f, err := openFileReadOnly(filePath)
	if err != nil {
		return false, "", fmt.Errorf("open %s: %w", filePath, err)
	}
	defer func() { _ = f.Close() }()
	return WriteHandleIfAbsentVerify(ctx, store, objectPath, f, wantSize, wantHash, contentType)
}

func writeIfAbsentVerifyReader(
	ctx context.Context,
	store storage.Storage,
	objectPath string,
	r *bytes.Reader,
	contentType string,
) (written bool, sha256Hex string, err error) {
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return false, "", err
	}
	wantHash := hex.EncodeToString(h.Sum(nil))

	zero := int64(0)
	maxAttempts := uploadRetryMaxAttempts
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	var upErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			delay := uploadRetryBaseDelay << (attempt - 1)
			if sErr := sleepWithContext(ctx, delay); sErr != nil {
				return false, "", sErr
			}
		}
		if _, err := r.Seek(0, io.SeekStart); err != nil {
			return false, "", err
		}
		_, upErr = store.Upload(ctx, objectPath, r, storage.UploadOptions{
			ContentType:       contentType,
			IfGenerationMatch: &zero,
			Idempotent:        true,
		})
		if upErr == nil {
			return true, wantHash, nil
		}
		if !isRetryableUploadError(upErr) {
			break
		}
	}
	return handleWritePreconditionOrErr(ctx, store, objectPath, wantHash, upErr)
}

func handleWritePreconditionOrErr(
	ctx context.Context,
	store storage.Storage,
	objectPath string,
	wantHash string,
	upErr error,
) (bool, string, error) {
	if !errors.Is(upErr, storage.ErrPreconditionFailed) {
		if IsStorageAuthError(upErr) {
			return false, "", &fatalStorageAuthError{err: fmt.Errorf("upload %s: %w", objectPath, upErr)}
		}
		return false, "", fmt.Errorf("upload %s: %w", objectPath, upErr)
	}

	// Object already exists: download and verify SHA-256 without overwriting.
	rc, _, dlErr := store.Download(ctx, objectPath)
	if dlErr != nil {
		if IsStorageAuthError(dlErr) {
			return false, "", &fatalStorageAuthError{err: fmt.Errorf("verify existing %s: %w", objectPath, dlErr)}
		}
		return false, "", fmt.Errorf("verify existing %s: %w", objectPath, dlErr)
	}
	h := sha256.New()
	_, copyErr := io.Copy(h, rc)
	closeErr := rc.Close()
	if copyErr != nil {
		return false, "", fmt.Errorf("read existing %s: %w", objectPath, copyErr)
	}
	if closeErr != nil {
		return false, "", fmt.Errorf("close existing %s: %w", objectPath, closeErr)
	}
	gotHash := hex.EncodeToString(h.Sum(nil))
	if gotHash != wantHash {
		return false, "", &HashConflictError{
			Path:       objectPath,
			WantSHA256: wantHash,
			GotSHA256:  gotHash,
		}
	}
	return false, wantHash, nil
}

// IsStorageAuthError reports whether err is a typed storage authentication or
// authorization failure that should abort the batch (contract-v3 §C).
//
// It classifies strictly by typed provider/client errors (never by matching
// message substrings) so untrusted paths or converter text embedded in error
// messages can never trigger a false batch abort.
func IsStorageAuthError(err error) bool {
	if err == nil {
		return false
	}
	var fatalAuth *fatalStorageAuthError
	if errors.As(err, &fatalAuth) {
		return true
	}
	if errors.Is(err, storage.ErrAccessDenied) {
		return true
	}
	var apiErr *googleapi.Error
	if errors.As(err, &apiErr) {
		return apiErr.Code == http.StatusUnauthorized || apiErr.Code == http.StatusForbidden
	}
	var oauthErr *oauth2.RetrieveError
	if errors.As(err, &oauthErr) {
		if oauthErr.Response != nil &&
			(oauthErr.Response.StatusCode == http.StatusUnauthorized || oauthErr.Response.StatusCode == http.StatusForbidden) {
			return true
		}
		switch oauthErr.ErrorCode {
		case "invalid_grant", "unauthorized_client", "access_denied", "invalid_client":
			return true
		}
	}
	return false
}

// persistRunFailureMarker writes the appropriate create-if-absent marker(s)
// per contract-v3 §F:
//   - Permanent: writes failed.p{pv}.s{seq}.json immediately.
//   - Attempt-counted: writes attempt.p{pv}.s{seq}.n{next}.json, and on
//     attempt >= MaxRetryAttempts (3), also writes failed.p{pv}.s{seq}.json.
//   - Transient: writes nothing.
//
// Never writes a failure or attempt marker when hasCompletionMarker is true.
func persistRunFailureMarker(
	ctx context.Context,
	store storage.Storage,
	hubID string,
	key RunKey,
	parserVersion string,
	inventorySeq int,
	existingAttempts int,
	hasCompletionMarker bool,
	failureKind string,
	failureClass string,
	outcome *RunOutcome,
) error {
	if hasCompletionMarker || parserVersion == "" || ctx.Err() != nil {
		return nil
	}
	switch failureKind {
	case FailureKindPermanent:
		return writeFailedMarker(ctx, store, hubID, key, parserVersion, inventorySeq, 0, failureClass, outcome)
	case FailureKindAttempt:
		nextAttempt := existingAttempts + 1
		if nextAttempt > MaxRetryAttempts {
			nextAttempt = MaxRetryAttempts
		}
		if err := writeAttemptMarker(ctx, store, hubID, key, parserVersion, inventorySeq, nextAttempt, failureClass, outcome); err != nil {
			return err
		}
		if nextAttempt >= MaxRetryAttempts {
			return writeFailedMarker(ctx, store, hubID, key, parserVersion, inventorySeq, nextAttempt, failureClass, outcome)
		}
		return nil
	default:
		// Transient or unclassified: never write a failed/attempt marker.
		return nil
	}
}

func writeAttemptMarker(
	ctx context.Context,
	store storage.Storage,
	hubID string,
	key RunKey,
	parserVersion string,
	inventorySeq int,
	attempt int,
	failureClass string,
	outcome *RunOutcome,
) error {
	attemptPath := l1.AttemptMarkerObjectPath(
		hubID, key.ProjectID, key.AgentID, key.RunID, parserVersion, inventorySeq, attempt,
	)
	marker := l1.AttemptMarker{
		SchemaVersion: l1.AttemptMarkerSchemaVersion,
		RunID:         key.RunID,
		ParserVersion: parserVersion,
		InventorySeq:  inventorySeq,
		Attempt:       attempt,
		Status:        RunStatusParseFailed,
		FailureClass:  failureClass,
		Reason:        outcome.Error,
	}
	data, err := json.Marshal(marker)
	if err != nil {
		return nil
	}
	written, _, err := WriteIfAbsentVerify(ctx, store, attemptPath, data, "application/json")
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		var authErr *fatalStorageAuthError
		if errors.As(err, &authErr) {
			return authErr
		}
		return nil
	}
	if written {
		outcome.ObjectsWritten++
	} else {
		outcome.ObjectsVerified++
	}
	outcome.MarkerPath = attemptPath
	return nil
}

// writeFailedMarker persists a deterministic, create-if-absent negative marker
// at failed.p{pv}.s{seq}.json. Storage auth errors abort the batch; transient
// or conflict errors on the marker itself do not obscure the run's parse_failed
// outcome.
func writeFailedMarker(
	ctx context.Context,
	store storage.Storage,
	hubID string,
	key RunKey,
	parserVersion string,
	inventorySeq int,
	attempts int,
	failureClass string,
	outcome *RunOutcome,
) error {
	if failureClass == "" || parserVersion == "" || ctx.Err() != nil {
		return nil
	}
	failedPath := l1.FailedMarkerObjectPath(
		hubID, key.ProjectID, key.AgentID, key.RunID, parserVersion, inventorySeq,
	)
	marker := l1.FailedMarker{
		SchemaVersion:        l1.FailedMarkerSchemaVersion,
		RunID:                key.RunID,
		ParserVersion:        parserVersion,
		InventorySeq:         inventorySeq,
		Status:               RunStatusParseFailed,
		FailureClass:         failureClass,
		Reason:               outcome.Error,
		Attempts:             attempts,
		AttributionConflicts: outcome.AttributionConflicts,
		DroppedLines:         outcome.DroppedLines,
		StrippedDimensions:   outcome.StrippedDimensions,
		DuplicateUsageMerged: outcome.DuplicateUsageMerged,
	}
	data, err := json.Marshal(marker)
	if err != nil {
		return nil
	}
	written, _, err := WriteIfAbsentVerify(ctx, store, failedPath, data, "application/json")
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		var authErr *fatalStorageAuthError
		if errors.As(err, &authErr) {
			return authErr
		}
		return nil
	}
	if written {
		outcome.ObjectsWritten++
	} else {
		outcome.ObjectsVerified++
	}
	outcome.MarkerPath = failedPath
	return nil
}
