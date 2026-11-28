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
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"golang.org/x/oauth2"
	"google.golang.org/api/googleapi"
)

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
