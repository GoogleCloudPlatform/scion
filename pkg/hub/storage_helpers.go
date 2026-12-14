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
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
)

var legacyFallbackWarned sync.Map

// storageProviderOf returns stor's provider, defaulting to ProviderLocal when
// stor is nil.
func storageProviderOf(stor storage.Storage) storage.Provider {
	if stor == nil {
		return storage.ProviderLocal
	}
	return stor.Provider()
}

// fileUploadConcurrency bounds how many of a resource's files upload at once
// (Phase 4). Storage backends (GCS / local FS) are safe for concurrent uploads
// to distinct object paths, so this is the only cap; a small bound keeps a
// single large resource fast without overwhelming the backend. Combined with the
// per-resource pool (resourceImportConcurrency) the worst-case concurrent upload
// count stays modest for the ≤~dozen-item imports this serves.
const fileUploadConcurrency = 8

// generateUploadURLs generates signed PUT URLs for a list of files under basePath.
// Returns the upload URL infos, a manifest URL (if possible), and any error.
//
// Any failure to generate a signed URL for a listed file is treated as a hard
// error — a partial URL set would cause the client to silently skip files,
// producing an incomplete upload that passes verification only by accident.
//
// Every requested path must satisfy isCanonicalResourceFilePath; otherwise an
// *invalidFilePathError is returned before any storage call.
func generateUploadURLs(ctx context.Context, stor storage.Storage, basePath string, files []FileUploadRequest) ([]UploadURLInfo, string, error) {
	if err := validateUploadFilePaths(files); err != nil {
		return nil, "", err
	}
	uploadURLs := make([]UploadURLInfo, 0, len(files))
	for _, file := range files {
		objectPath := basePath + "/" + file.Path
		signedURL, err := stor.GenerateSignedURL(ctx, objectPath, storage.SignedURLOptions{
			Method:  "PUT",
			Expires: SignedURLExpiry,
		})
		if err != nil {
			return nil, "", fmt.Errorf("failed to generate signed URL for file %q: %w", file.Path, err)
		}
		uploadURLs = append(uploadURLs, UploadURLInfo{
			Path:    file.Path,
			URL:     signedURL.URL,
			Method:  signedURL.Method,
			Headers: signedURL.Headers,
			Expires: signedURL.Expires,
		})
	}

	// Generate manifest URL — best-effort; callers handle a missing manifest.
	var manifestURL string
	manifestPath := basePath + "/manifest.json"
	signedURL, err := stor.GenerateSignedURL(ctx, manifestPath, storage.SignedURLOptions{
		Method:      "PUT",
		Expires:     SignedURLExpiry,
		ContentType: "application/json",
	})
	if err == nil {
		manifestURL = signedURL.URL
	}

	return uploadURLs, manifestURL, nil
}

// verifyAndFinalizeFiles verifies a skill version's files exist in storage
// and returns their content hash (computeSkillContentHash). Manifest paths
// are validated with validateManifestFilePaths before any storage call. A
// missing file is a fileNotFoundError (400); a storage error while checking
// is returned wrapped, so the caller answers 500 rather than "file not
// found" (ptone/scion#5075).
func verifyAndFinalizeFiles(ctx context.Context, stor storage.Storage, basePath string, files []store.TemplateFile) (string, error) {
	if err := validateManifestFilePaths(files); err != nil {
		return "", err
	}
	for _, file := range files {
		objectPath := basePath + "/" + file.Path
		exists, err := stor.Exists(ctx, objectPath)
		if err != nil {
			return "", fmt.Errorf("check file %q in storage: %w", file.Path, err)
		}
		if !exists {
			return "", &fileNotFoundError{path: file.Path}
		}
	}
	return computeSkillContentHash(files), nil
}

// isCanonicalResourceFilePath reports whether p is a relative,
// slash-separated, already-clean file path inside a stored resource
// (template, harness-config or skill version): not empty or ".", not
// absolute, no ".." element, no "./", repeated or trailing slashes,
// backslashes or NUL bytes. Only such paths map one-to-one onto a storage
// object below the resource's storage path.
//
// Resource file paths are logical slash-separated paths, so the checks use the
// path package and give the same result on every platform. The local storage
// backend joins object paths with OS paths, so filepath.IsLocal on the
// OS-form path is kept as an extra guard; on Windows it also rejects drive
// letters and reserved names, which is stricter and safe.
func isCanonicalResourceFilePath(p string) bool {
	if p == "" || p == "." || path.IsAbs(p) || path.Clean(p) != p {
		return false
	}
	if strings.ContainsAny(p, "\\\x00") {
		return false
	}
	for _, elem := range strings.Split(p, "/") {
		if elem == ".." {
			return false
		}
	}
	return filepath.IsLocal(filepath.FromSlash(p))
}

// Field names reported by invalidFilePathError.
const (
	uploadFilePathField   = "files[].path"
	manifestFilePathField = "manifest.files[].path"
)

// invalidFilePathError reports that a request listed a resource file path
// that is not canonical, is repeated, or conflicts with another path's
// directory prefix. Its message names only the request field, never the
// submitted value.
type invalidFilePathError struct {
	field     string
	duplicate bool
	conflict  bool
}

func (e *invalidFilePathError) Error() string {
	if e.duplicate {
		return e.field + " contains a duplicate path"
	}
	if e.conflict {
		return e.field + " contains a path that conflicts with another path's directory prefix"
	}
	return e.field + " is not a canonical relative path"
}

// tooManyFilesError reports that an upload or manifest request listed more
// files than the allowed maximum (importMaxTreeFiles).
type tooManyFilesError struct {
	field string
	count int
	limit int
}

func (e *tooManyFilesError) Error() string {
	return fmt.Sprintf("%s has too many files (%d; max %d)", e.field, e.count, e.limit)
}

func (e *tooManyFilesError) HTTPStatus() (int, string, string) {
	return http.StatusBadRequest, ErrCodeValidationError, e.Error()
}

// validateUploadFilePaths requires the file count to stay within
// importMaxTreeFiles and every requested upload path to be canonical. It stops
// at the first invalid path.
func validateUploadFilePaths(files []FileUploadRequest) error {
	if len(files) > importMaxTreeFiles {
		return &tooManyFilesError{field: "files", count: len(files), limit: importMaxTreeFiles}
	}
	for _, f := range files {
		if !isCanonicalResourceFilePath(f.Path) {
			return &invalidFilePathError{field: uploadFilePathField}
		}
	}
	return nil
}

// validateManifestFilePaths requires the file count to stay within
// importMaxTreeFiles and every manifest path to be canonical, listed once, and
// free of file/directory prefix conflicts (e.g. "SKILL.md" and "SKILL.md/x").
// It stops at the first invalid path.
func validateManifestFilePaths(files []store.TemplateFile) error {
	if len(files) > importMaxTreeFiles {
		return &tooManyFilesError{field: "manifest.files", count: len(files), limit: importMaxTreeFiles}
	}
	seen := make(map[string]struct{}, len(files))
	for _, f := range files {
		if !isCanonicalResourceFilePath(f.Path) {
			return &invalidFilePathError{field: manifestFilePathField}
		}
		if _, dup := seen[f.Path]; dup {
			return &invalidFilePathError{field: manifestFilePathField, duplicate: true}
		}
		seen[f.Path] = struct{}{}
	}
	for _, f := range files {
		for idx := strings.IndexByte(f.Path, '/'); idx != -1; {
			if _, exists := seen[f.Path[:idx]]; exists {
				return &invalidFilePathError{field: manifestFilePathField, conflict: true}
			}
			next := strings.IndexByte(f.Path[idx+1:], '/')
			if next == -1 {
				break
			}
			idx += 1 + next
		}
	}
	return nil
}

// writeInvalidFilePathError writes a 400 validation_error response and
// returns true if err is an *invalidFilePathError or *tooManyFilesError;
// otherwise it writes nothing and returns false.
func writeInvalidFilePathError(w http.ResponseWriter, err error) bool {
	var tooManyErr *tooManyFilesError
	if errors.As(err, &tooManyErr) {
		ValidationError(w, tooManyErr.Error(), map[string]interface{}{
			"field": tooManyErr.field,
			"max":   tooManyErr.limit,
		})
		return true
	}
	var pathErr *invalidFilePathError
	if !errors.As(err, &pathErr) {
		return false
	}
	ValidationError(w, pathErr.Error(), map[string]interface{}{"field": pathErr.field})
	return true
}

// fileNotFoundError is returned when a file is not found during verification.
type fileNotFoundError struct {
	path string
}

func (e *fileNotFoundError) Error() string {
	return "file not found: " + e.path
}

// toResourceFiles converts a collected file list into the resource file manifest
// shape stored on records. Use it where a manifest is needed without uploading —
// e.g. building a content-hash preview during re-sync to decide whether anything
// changed. (The upload helper builds the manifest incrementally, appending only
// successfully uploaded files, so it does not use this.)
func toResourceFiles(files []transfer.FileInfo) []store.TemplateFile {
	out := make([]store.TemplateFile, len(files))
	for i, fi := range files {
		out[i] = store.TemplateFile{
			Path: fi.Path,
			Size: fi.Size,
			Hash: fi.Hash,
			Mode: fi.Mode,
		}
	}
	return out
}

// uploadResourceFiles uploads a collected directory of resource files to the
// storage backend under storagePath, one object per file. It returns the
// manifest of uploaded files and the set of object paths written (used by
// callers that reconcile stale objects). Any open/upload failure aborts the
// whole upload and returns an error: a partial upload would register a resource
// with a subset of files and a content hash computed over that subset, which
// later corrupts agent provisioning while masquerading as healthy. label
// prefixes error messages ("template bootstrap" / "harness config bootstrap").
// Each file is read through root (opened at the collected directory) with
// transfer.OpenCollectedFile, so a file that is no longer a regular file of
// the collected size and hash fails the upload.
//
// This is shared bootstrap mechanics for the resource-storage refactor (§7.3):
// templates and harness-configs both route their import/sync upload loop through
// it, and it is the basis for a future ResourceStore.Bootstrap.
//
// Uploads run concurrently with a bounded worker pool (fileUploadConcurrency,
// Phase 4) since each file is an independent object; errgroup.WithContext
// cancels the in-flight uploads as soon as one fails, preserving the fail-fast
// contract above. Each worker writes its result into its own slot, so the
// returned manifest preserves input order without locking.
func uploadResourceFiles(ctx context.Context, stor storage.Storage, root *os.Root, storagePath string, files []transfer.FileInfo, label string) ([]store.TemplateFile, map[string]struct{}, error) {
	type uploadResult struct {
		file       store.TemplateFile
		objectPath string
	}
	results := make([]uploadResult, len(files))

	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(fileUploadConcurrency)
	for i, fi := range files {
		i, fi := i, fi
		g.Go(func() error {
			// Abort early if the group's context is already cancelled — either the
			// request was cancelled (client disconnected) or a sibling upload
			// failed. Returning the error keeps the fail-fast contract: a cancelled
			// upload must not produce a partial manifest. (g.Wait reports the first
			// error, so the original upload failure still wins over this Canceled.)
			if err := ctx.Err(); err != nil {
				return err
			}

			objectPath := storagePath + "/" + fi.Path

			f, err := transfer.OpenCollectedFile(root, fi)
			if err != nil {
				return fmt.Errorf("%s: %w", label, err)
			}

			uploadOpts := storage.UploadOptions{}
			if fi.Hash != "" {
				uploadOpts.Metadata = map[string]string{"sha256": fi.Hash}
			}
			_, err = stor.Upload(ctx, objectPath, f, uploadOpts)
			_ = f.Close()
			if err != nil {
				return fmt.Errorf("%s: failed to upload file %s: %w", label, fi.Path, err)
			}

			results[i] = uploadResult{
				file: store.TemplateFile{
					Path: fi.Path,
					Size: fi.Size,
					Hash: fi.Hash,
					Mode: fi.Mode,
				},
				objectPath: objectPath,
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, nil, err
	}

	uploaded := make([]store.TemplateFile, 0, len(files))
	written := make(map[string]struct{}, len(files))
	for _, r := range results {
		uploaded = append(uploaded, r.file)
		written[r.objectPath] = struct{}{}
	}
	return uploaded, written, nil
}

// legacyFallbackPath returns the legacy un-namespaced storage path for fallback
// reads, or "" if legacy fallback is disabled on this server.
func (s *Server) legacyFallbackPath(path string) string {
	if !s.LegacyFallbackEnabled() {
		return ""
	}
	return legacyStoragePath(path)
}

// legacyStoragePath returns the un-namespaced portion of a hub-scoped storage
// path. If the path doesn't start with "hubs/", returns "" (no fallback needed).
func legacyStoragePath(path string) string {
	if !strings.HasPrefix(path, "hubs/") {
		return ""
	}
	idx := strings.Index(path[5:], "/")
	if idx < 0 {
		return ""
	}
	return path[5+idx+1:]
}

// generateDownloadURLs generates signed GET URLs for files under basePath.
// Returns the download URL infos, a manifest URL (if possible), the expiry time, and any error.
// Returns a hard error if signing fails for any listed file — callers must not
// serve a partial URL list, as that produces opaque hydration failures (issue #373).
//
// When legacyBasePath is non-empty and a file is not found at basePath, the
// function retries signing at legacyBasePath before returning an error.
func generateDownloadURLs(ctx context.Context, stor storage.Storage, basePath, legacyBasePath string, files []store.TemplateFile) ([]DownloadURLInfo, string, time.Time, error) {
	downloadURLs := make([]DownloadURLInfo, 0, len(files))
	expires := time.Now().Add(SignedURLExpiry)

	for _, file := range files {
		objectPath := basePath + "/" + file.Path
		signedURL, err := stor.GenerateSignedURL(ctx, objectPath, storage.SignedURLOptions{
			Method:  "GET",
			Expires: SignedURLExpiry,
		})
		if err != nil && legacyBasePath != "" {
			legacyObjectPath := legacyBasePath + "/" + file.Path
			signedURL, err = stor.GenerateSignedURL(ctx, legacyObjectPath, storage.SignedURLOptions{
				Method:  "GET",
				Expires: SignedURLExpiry,
			})
			if err == nil {
				if _, alreadyWarned := legacyFallbackWarned.LoadOrStore(basePath, true); !alreadyWarned {
					slog.Warn("resource using legacy storage path — run migrate-storage to move to namespaced path", "resource", basePath)
				}
			}
		}
		if err != nil {
			return nil, "", expires, fmt.Errorf("storage object missing: %s (run validate to check storage consistency): %w", file.Path, err)
		}
		downloadURLs = append(downloadURLs, DownloadURLInfo{
			Path: file.Path,
			URL:  signedURL.URL,
			Size: file.Size,
			Hash: file.Hash,
			Mode: transfer.NormalizedModeString(file.Mode),
		})
	}

	// Generate manifest URL — best-effort; a missing manifest is not fatal
	// because callers fall back to per-file downloads.
	var manifestURL string
	manifestPath := basePath + "/manifest.json"
	signedURL, err := stor.GenerateSignedURL(ctx, manifestPath, storage.SignedURLOptions{
		Method:  "GET",
		Expires: SignedURLExpiry,
	})
	if err != nil && legacyBasePath != "" {
		legacyManifest := legacyBasePath + "/manifest.json"
		signedURL, err = stor.GenerateSignedURL(ctx, legacyManifest, storage.SignedURLOptions{
			Method:  "GET",
			Expires: SignedURLExpiry,
		})
	}
	if err != nil {
		return nil, "", expires, fmt.Errorf("storage object missing: manifest.json (run validate to check storage consistency): %w", err)
	}
	if signedURL != nil {
		manifestURL = signedURL.URL
	}

	return downloadURLs, manifestURL, expires, nil
}

// rewriteLocalUploadURLs rewrites file:// URLs to HTTP proxy URLs pointing to
// the hub's own file upload endpoint. This is necessary because local storage
// generates file:// signed URLs that reference server-side paths, which are not
// accessible when the client is on a different machine.
//
// For each URL with a file:// scheme, it is replaced with:
//
//	<hubEndpoint>/api/v1/<resourceType>/<resourceID>/files/<filePath>
//
// with method PUT. The client's authenticated HTTP transport handles auth.
// proxyBaseURL returns the base URL for Hub-proxied upload and download URLs
// so the returned scheme and host match the Hub URL the caller actually used.
// Starting from requestBaseURLWith (which honours X-Forwarded-Host and
// X-Forwarded-Proto only when the immediate peer is in server.trusted_proxies),
// it checks the Hub's configured candidate endpoints (AgentEndpoint,
// HubEndpointForAgents, Public, Operator, PublicIngress, Content, InternalURL):
// if the effective request host matches a candidate's host:port (normalising
// default ports against each side's own scheme, and allowing an implicit-port
// http request behind a TLS-terminating proxy to match a default-port https
// candidate), it returns that candidate's scheme with the exact request host
// string. An already-https request is never downgraded to http by an http
// candidate. Otherwise it returns the request-derived base URL, preserving
// broker-rewritten internal and container-bridge endpoints.
func (s *Server) proxyBaseURL(r *http.Request) string {
	base := requestBaseURLWith(r, s.transportTrustedNets)
	baseU, err := url.Parse(base)
	reqHost := ""
	reqScheme := ""
	if err == nil {
		reqHost = strings.TrimSpace(baseU.Host)
		reqScheme = strings.ToLower(strings.TrimSpace(baseU.Scheme))
	}
	if reqHost != "" {
		endpoints := s.HubEndpoints()
		candidates := []string{
			s.config.AgentEndpoint,
			s.HubEndpointFor(HubEndpointForAgents),
			endpoints.Public,
			endpoints.Operator,
			endpoints.PublicIngress,
			endpoints.Content,
			s.config.InternalURL,
		}
		for _, raw := range candidates {
			ep := strings.TrimRight(strings.TrimSpace(raw), "/")
			if ep == "" {
				continue
			}
			u, parseErr := url.Parse(ep)
			if parseErr != nil || u.Scheme == "" || u.Host == "" {
				continue
			}
			candScheme := strings.ToLower(u.Scheme)
			// Never downgrade an already-HTTPS request to a cleartext candidate.
			if reqScheme == "https" && candScheme != "https" {
				continue
			}
			if endpointHostPortMatches(reqHost, reqScheme, u.Host, candScheme) {
				return candScheme + "://" + reqHost + strings.TrimRight(u.Path, "/")
			}
		}
	}
	return base
}

func endpointHostPortMatches(reqHost, reqScheme, candHost, candScheme string) bool {
	reqH, reqP, reqExplicit := endpointSplitHostPort(reqHost, reqScheme)
	cHost, cPort, _ := endpointSplitHostPort(candHost, candScheme)
	if cHost == "" || !strings.EqualFold(reqH, cHost) {
		return false
	}
	if reqP == cPort {
		return true
	}
	// A plain HTTP request without an explicit port (for example behind a
	// TLS-terminating proxy that forwards X-Forwarded-Proto: http) matches an
	// HTTPS candidate on its default port (implicit or explicit :443).
	return !reqExplicit && reqScheme == "http" && candScheme == "https" && cPort == "443"
}

func endpointSplitHostPort(hostport, defaultScheme string) (host, port string, explicitPort bool) {
	if h, p, err := net.SplitHostPort(hostport); err == nil {
		return h, p, true
	}
	host = strings.Trim(hostport, "[]")
	switch strings.ToLower(defaultScheme) {
	case "https":
		return host, "443", false
	case "http":
		return host, "80", false
	default:
		return host, "", false
	}
}

// requestBaseURLWith derives the external base URL from r. X-Forwarded-Host
// and X-Forwarded-Proto are honoured only when the immediate peer is in
// trusted (server.trusted_proxies), and then only as a single value (a
// host without a comma; a protocol of exactly http or https). With trusted
// empty, or from any other peer, they are ignored: the URL comes from the
// request's TLS state and Host header, so a client cannot steer the URL with
// a forged header.
func requestBaseURLWith(r *http.Request, trusted []*net.IPNet) string {
	host := r.Host
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if peer := config.RemotePeerIP(r); peer != nil && len(trusted) > 0 && config.IPInNets(peer, trusted) {
		if vals := r.Header.Values("X-Forwarded-Host"); len(vals) == 1 {
			if h := strings.TrimSpace(vals[0]); h != "" && !strings.Contains(h, ",") {
				host = h
			}
		}
		if vals := r.Header.Values("X-Forwarded-Proto"); len(vals) == 1 {
			switch p := strings.ToLower(strings.TrimSpace(vals[0])); p {
			case "http", "https":
				scheme = p
			}
		}
	}
	return scheme + "://" + host
}

func rewriteLocalUploadURLs(urls []UploadURLInfo, hubEndpoint, resourceType, resourceID string) []UploadURLInfo {
	if hubEndpoint == "" {
		return urls
	}
	hubEndpoint = strings.TrimRight(hubEndpoint, "/")
	for i := range urls {
		if strings.HasPrefix(urls[i].URL, "file://") {
			urls[i].URL = fmt.Sprintf("%s/api/v1/%s/%s/files/%s", hubEndpoint, resourceType, resourceID, urls[i].Path)
			urls[i].Method = http.MethodPut
			urls[i].Headers = map[string]string{
				"Content-Type": "application/octet-stream",
			}
		}
	}
	return urls
}

// rewriteLocalDownloadURLs rewrites file:// URLs to HTTP proxy URLs pointing to
// the hub's own file read endpoint for downloads. Same rationale as
// rewriteLocalUploadURLs — file:// URLs reference server-side paths that are
// inaccessible from remote clients.
func rewriteLocalDownloadURLs(urls []DownloadURLInfo, hubEndpoint, resourceType, resourceID string) []DownloadURLInfo {
	if hubEndpoint == "" {
		return urls
	}
	hubEndpoint = strings.TrimRight(hubEndpoint, "/")
	for i := range urls {
		if strings.HasPrefix(urls[i].URL, "file://") {
			urls[i].URL = hubEndpoint + "/api/v1/" + resourceType + "/" + resourceID + "/files/" + urls[i].Path + "?raw=1"
		}
	}
	return urls
}

// clearLocalManifestURL clears a local-storage file:// manifest URL so
// server-side filesystem paths are never returned to remote clients.
func clearLocalManifestURL(manifestURL string) string {
	if strings.HasPrefix(manifestURL, "file://") {
		return ""
	}
	return manifestURL
}

// setDownloadContentLength sets Content-Length for a raw file download from
// the size of the storage object being streamed, not from the database
// record's size, which can be out of date relative to the stored object.
//
// Both storage backends normally report the object size. When the size is
// unknown (nil object, or a non-positive size) the header is left off and
// net/http frames the response itself: it computes the length for small
// bodies (including "Content-Length: 0" for an empty one) or uses chunked
// transfer encoding.
func setDownloadContentLength(w http.ResponseWriter, obj *storage.Object) {
	if obj == nil || obj.Size <= 0 {
		return
	}
	w.Header().Set("Content-Length", strconv.FormatInt(obj.Size, 10))
}
