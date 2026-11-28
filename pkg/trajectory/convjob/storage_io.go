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
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/l1"
	"golang.org/x/oauth2"
	"google.golang.org/api/googleapi"
)

// Failure classification for poison persistence:
//
//   - Fatal (batch abort, NO failed marker written):
//       * Storage authentication/authorization errors (IsStorageAuthError:
//         401/403, storage.ErrAccessDenied, OAuth retrieve errors).
//       * Parent context cancellation or deadline exceeded.
//
//   - Deterministic (run marked parse_failed, create-if-absent failed marker
//     written at sessions.p{pv}.s{seq}.failed.json so subsequent invocations
//     skip this snapshot from listing alone until --reconvert or a higher seq):
//       * FailureClassListingError: malformed raw path or mixed harnesses.
//       * FailureClassManifestInvalid: corrupt manifest JSON, identity or
//         object_path mismatch, missing committed_at, attribution error.
//       * FailureClassReassemblyInvalid: contiguity gap, invalid byte range,
//         missing raw_sha256, declared size cap breach, corrupt gzip/trailer,
//         decompression bomb (> declared length), length or raw_sha256 mismatch.
//       * FailureClassBudgetExceeded: per-run parent memory budget exceeded.
//       * FailureClassConverterTimeout: converter subprocess timed out while
//         the parent job context is still active.
//       * FailureClassConverterStdoutExceeded: converter exceeded stdout cap.
//       * FailureClassConverterExit: converter exited non-zero or by signal.
//       * FailureClassProtocolError: invalid converter JSONL output or missing
//         required parsed_offsets / state trailer lines.
//       * FailureClassHashConflict: existing output object has a differing
//         SHA-256 (never overwritten).
//       * FailureClassPanic: recovered panic during run conversion.
//
//   - Transient (run marked parse_failed, NO failed marker written; eligible
//     for automatic retry on the next invocation):
//       * Storage 5xx, 429, network/transport errors, or non-auth I/O failures
//         during Exists, Download, or Upload.
//       * Local work-dir / temp-file filesystem I/O failures.
const (
	FailureClassListingError            = "listing_error"
	FailureClassManifestInvalid         = "manifest_invalid"
	FailureClassReassemblyInvalid       = "reassembly_invalid"
	FailureClassBudgetExceeded          = "budget_exceeded"
	FailureClassConverterTimeout        = "converter_timeout"
	FailureClassConverterStdoutExceeded = "converter_stdout_exceeded"
	FailureClassConverterExit           = "converter_exit"
	FailureClassProtocolError           = "protocol_error"
	FailureClassHashConflict            = "hash_conflict"
	FailureClassPanic                   = "panic"
)

// deterministicFailureError tags an error with a deterministic FailureClass
// so callers can persist a negative marker while leaving transient storage or
// local filesystem errors retryable.
type deterministicFailureError struct {
	class string
	err   error
}

func (e *deterministicFailureError) Error() string { return e.err.Error() }
func (e *deterministicFailureError) Unwrap() error { return e.err }

func deterministicErr(class string, err error) error {
	return &deterministicFailureError{class: class, err: err}
}

func deterministicFailureClass(err error) string {
	if err == nil {
		return ""
	}
	var det *deterministicFailureError
	if errors.As(err, &det) {
		return det.class
	}
	var hc *HashConflictError
	if errors.As(err, &hc) {
		return FailureClassHashConflict
	}
	return ""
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

// WriteIfAbsentVerify writes content to objectPath using create-if-absent
// (IfGenerationMatch=0). If the object already exists, it reads the existing
// object and verifies its SHA-256 matches content:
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
// create-if-absent (IfGenerationMatch=0) and verifies SHA-256 on precondition
// failure without buffering the entire file in memory.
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

	f, err := openFileReadOnly(filePath)
	if err != nil {
		return false, "", fmt.Errorf("open %s: %w", filePath, err)
	}
	zero := int64(0)
	_, upErr := store.Upload(ctx, objectPath, f, storage.UploadOptions{
		ContentType:       contentType,
		IfGenerationMatch: &zero,
		Idempotent:        true,
	})
	_ = f.Close()
	if upErr == nil {
		return true, wantHash, nil
	}
	return handleWritePreconditionOrErr(ctx, store, objectPath, wantHash, upErr)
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
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return false, "", err
	}

	zero := int64(0)
	_, upErr := store.Upload(ctx, objectPath, r, storage.UploadOptions{
		ContentType:       contentType,
		IfGenerationMatch: &zero,
		Idempotent:        true,
	})
	if upErr == nil {
		return true, wantHash, nil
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

// writeFailedMarker persists a deterministic, create-if-absent negative marker
// for a deterministically failed (run_id, parser_version, inventory_seq)
// snapshot. Storage auth errors abort the batch; transient or conflict errors
// on the marker itself do not obscure the run's parse_failed outcome.
func writeFailedMarker(
	ctx context.Context,
	store storage.Storage,
	cfg resolvedConfig,
	key RunKey,
	parserVersion string,
	inventorySeq int,
	failureClass string,
	outcome *RunOutcome,
) error {
	if failureClass == "" || parserVersion == "" || ctx.Err() != nil {
		return nil
	}
	failedPath := l1.FailedMarkerObjectPath(
		cfg.hubID, key.ProjectID, key.AgentID, key.RunID, parserVersion, inventorySeq,
	)
	marker := l1.FailedMarker{
		SchemaVersion:        l1.FailedMarkerSchemaVersion,
		RunID:                key.RunID,
		ParserVersion:        parserVersion,
		InventorySeq:         inventorySeq,
		Status:               RunStatusParseFailed,
		FailureClass:         failureClass,
		Reason:               outcome.Error,
		AttributionConflicts: outcome.AttributionConflicts,
		DroppedLines:         outcome.DroppedLines,
		StrippedDimensions:   outcome.StrippedDimensions,
		DuplicateUsageMerged: outcome.DuplicateUsageMerged,
		ConverterVersion:     cfg.converterVersion,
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
