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

package storage

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/storage"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"

	"github.com/GoogleCloudPlatform/scion/pkg/gcp/gcperrors"
)

// GCSStorage implements Storage using Google Cloud Storage.
type GCSStorage struct {
	client *storage.Client
	bucket *storage.BucketHandle
	config Config
}

// NewGCS creates a new GCS storage client.
func NewGCS(ctx context.Context, cfg Config) (*GCSStorage, error) {
	return newGCS(ctx, cfg)
}

// newGCS is NewGCS with extra client options (tests point it at a fake
// endpoint).
func newGCS(ctx context.Context, cfg Config, extra ...option.ClientOption) (*GCSStorage, error) {
	if cfg.Bucket == "" {
		return nil, errors.New("bucket name is required for GCS storage")
	}

	opts := append([]option.ClientOption{}, extra...)

	// Use service account credentials if provided
	if cfg.Credentials != nil && cfg.Credentials.ServiceAccountJSON != "" {
		opts = append(opts, option.WithAuthCredentialsJSON(option.ServiceAccount, []byte(cfg.Credentials.ServiceAccountJSON)))
	}

	// Create the client
	client, err := storage.NewClient(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create GCS client: %w", err)
	}

	return &GCSStorage{
		client: client,
		bucket: client.Bucket(cfg.Bucket),
		config: cfg,
	}, nil
}

// Bucket returns the bucket name.
func (s *GCSStorage) Bucket() string {
	return s.config.Bucket
}

// Provider returns the storage provider type.
func (s *GCSStorage) Provider() Provider {
	return ProviderGCS
}

// GenerateSignedURL creates a signed URL for object access.
func (s *GCSStorage) GenerateSignedURL(ctx context.Context, objectPath string, opts SignedURLOptions) (*SignedURL, error) {
	if objectPath == "" {
		return nil, ErrInvalidPath
	}

	// Clean the path
	objectPath = strings.TrimPrefix(objectPath, "/")

	// Set default expiration
	expires := opts.Expires
	if expires == 0 {
		expires = 15 * time.Minute
	}

	// Prepare signing options
	signOpts := &storage.SignedURLOptions{
		Scheme:  storage.SigningSchemeV4,
		Method:  opts.Method,
		Expires: time.Now().Add(expires),
	}

	if opts.ContentType != "" {
		signOpts.ContentType = opts.ContentType
	}

	var contentLengthRangeHeader string
	if opts.Method == "PUT" && opts.ContentLengthRange != nil {
		if opts.ContentLengthRange.Min < 0 || opts.ContentLengthRange.Max < opts.ContentLengthRange.Min {
			return nil, fmt.Errorf("invalid content length range [%d,%d]", opts.ContentLengthRange.Min, opts.ContentLengthRange.Max)
		}
		contentLengthRangeHeader = fmt.Sprintf("%d,%d", opts.ContentLengthRange.Min, opts.ContentLengthRange.Max)
		signOpts.Headers = append(signOpts.Headers, "x-goog-content-length-range:"+contentLengthRangeHeader)
	}

	var ifGenerationMatchHeader string
	if opts.Method == "PUT" && opts.IfGenerationMatch != nil {
		if *opts.IfGenerationMatch < 0 {
			return nil, fmt.Errorf("invalid if-generation-match %d", *opts.IfGenerationMatch)
		}
		ifGenerationMatchHeader = strconv.FormatInt(*opts.IfGenerationMatch, 10)
		signOpts.Headers = append(signOpts.Headers, "x-goog-if-generation-match:"+ifGenerationMatchHeader)
	}

	// Response header overrides (GET only), carried as signed query
	// parameters so the object store applies them to its response.
	if opts.Method == "GET" || opts.Method == "" {
		q := url.Values{}
		if opts.ResponseContentType != "" {
			q.Set("response-content-type", opts.ResponseContentType)
		}
		if opts.ResponseContentDisposition != "" {
			q.Set("response-content-disposition", opts.ResponseContentDisposition)
		}
		if len(q) > 0 {
			signOpts.QueryParameters = q
		}
	}

	// Generate the signed URL
	signed, err := s.bucket.SignedURL(objectPath, signOpts)
	if err != nil {
		return nil, wrapGCSSignURLError(err)
	}

	result := &SignedURL{
		URL:     signed,
		Method:  opts.Method,
		Expires: signOpts.Expires,
	}

	// Add required headers for uploads
	if opts.Method == "PUT" && (opts.ContentType != "" || contentLengthRangeHeader != "" || ifGenerationMatchHeader != "") {
		result.Headers = make(map[string]string)
		if opts.ContentType != "" {
			result.Headers["Content-Type"] = opts.ContentType
		}
		if contentLengthRangeHeader != "" {
			result.Headers["x-goog-content-length-range"] = contentLengthRangeHeader
		}
		if ifGenerationMatchHeader != "" {
			result.Headers["x-goog-if-generation-match"] = ifGenerationMatchHeader
		}
	}

	return result, nil
}

// Upload uploads data to the specified path.
func (s *GCSStorage) Upload(ctx context.Context, objectPath string, reader io.Reader, opts UploadOptions) (*Object, error) {
	if objectPath == "" {
		return nil, ErrInvalidPath
	}

	objectPath = strings.TrimPrefix(objectPath, "/")
	obj := s.bucket.Object(objectPath)
	if opts.IfGenerationMatch != nil {
		if *opts.IfGenerationMatch < 0 {
			return nil, fmt.Errorf("invalid if-generation-match %d", *opts.IfGenerationMatch)
		}
		if *opts.IfGenerationMatch == 0 {
			obj = obj.If(storage.Conditions{DoesNotExist: true})
		} else {
			obj = obj.If(storage.Conditions{GenerationMatch: *opts.IfGenerationMatch})
		}
	}
	// Cancelling ctx aborts the upload (and stops a pending retry); see
	// the copy-error path for why a failed copy also uses CloseWithError.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if opts.Idempotent {
		// The caller retries an idempotent write itself, with a bounded
		// number of attempts (the client's writer does not honour an
		// attempt cap), so each call must be exactly one request: no
		// client retries, and (below) no resumable session, whose chunk
		// uploads retry on their own whatever the retry policy.
		obj = obj.Retryer(storage.WithPolicy(storage.RetryNever))
	}
	writer := obj.NewWriter(ctx)
	if opts.Idempotent {
		// ChunkSize 0 sends the object in one non-resumable request at any
		// size, instead of a resumable session for bodies over the
		// default 16 MiB chunk.
		writer.ChunkSize = 0
	}

	// Set content type
	if opts.ContentType != "" {
		writer.ContentType = opts.ContentType
	}

	// Set cache control
	if opts.CacheControl != "" {
		writer.CacheControl = opts.CacheControl
	}

	// Set content disposition
	if opts.ContentDisposition != "" {
		writer.ContentDisposition = opts.ContentDisposition
	}

	// Set metadata
	if len(opts.Metadata) > 0 {
		writer.Metadata = opts.Metadata
	}

	// Copy data
	size, err := io.Copy(writer, reader)
	if err != nil {
		// Abort with CloseWithError before anything else, despite its
		// deprecation note: it is the only synchronous abort. Cancelling
		// ctx takes effect asynchronously, so a Close that ran first
		// would end the request body cleanly and finalize the partial
		// object. Close then waits for the upload to finish. cancel()
		// without Close would also avoid the race, but Upload would
		// return before the upload goroutine finishes.
		_ = writer.CloseWithError(err) //nolint:staticcheck // see above
		cancel()
		closeErr := writer.Close()
		if isGCSPreconditionFailed(err) || isGCSPreconditionFailed(closeErr) {
			return nil, ErrPreconditionFailed
		}
		return nil, gcperrors.WrapHubPermissionDenied("upload data", err)
	}

	// Close and finalize
	if err := writer.Close(); err != nil {
		if isGCSPreconditionFailed(err) {
			return nil, ErrPreconditionFailed
		}
		return nil, gcperrors.WrapHubPermissionDenied("finalize upload", err)
	}

	// Read attributes from the writer rather than calling obj.Attrs(ctx):
	// obj may carry a write precondition (e.g. DoesNotExist / GenerationMatch)
	// that no longer holds once the write has committed, causing GCS to reject
	// a conditioned metadata GET with 412.
	attrs := writer.Attrs()
	if attrs == nil {
		var err error
		attrs, err = s.bucket.Object(objectPath).Attrs(ctx)
		if err != nil {
			return nil, gcperrors.WrapHubPermissionDenied("get object attributes", err)
		}
	}

	return &Object{
		Name:        objectPath,
		Size:        size,
		ContentType: attrs.ContentType,
		ETag:        attrs.Etag,
		Created:     attrs.Created,
		Updated:     attrs.Updated,
		Metadata:    attrs.Metadata,
	}, nil
}

// downloadSize returns the number of bytes a reader will yield, or -1 when
// that is unknown. It uses the reader's own response rather than the
// object attributes: when GCS decompresses a gzip-encoded object on read
// (decompressive transcoding), the stored size is the compressed size and
// says nothing about the decompressed bytes streamed.
func downloadSize(ra storage.ReaderObjectAttrs) int64 {
	if ra.Decompressed || ra.Size < 0 {
		return -1
	}
	return ra.Size
}

// Download downloads data from the specified path. The read is pinned to
// the generation the object attributes describe, and the returned Object's
// Size is the number of bytes the reader yields (-1 when unknown). On a
// bucket without versioning, an overwrite between reading the attributes and
// starting the read returns ErrNotFound rather than mixing one generation's
// size with another's bytes.
func (s *GCSStorage) Download(ctx context.Context, objectPath string) (io.ReadCloser, *Object, error) {
	if objectPath == "" {
		return nil, nil, ErrInvalidPath
	}

	objectPath = strings.TrimPrefix(objectPath, "/")
	obj := s.bucket.Object(objectPath)

	// Get object attributes first
	attrs, err := obj.Attrs(ctx)
	if err != nil {
		if errors.Is(err, storage.ErrObjectNotExist) {
			return nil, nil, ErrNotFound
		}
		return nil, nil, gcperrors.WrapHubPermissionDenied("get object attributes", err)
	}

	// Read the generation the attributes describe, so a concurrent
	// overwrite cannot pair this metadata with another generation's bytes.
	reader, err := obj.Generation(attrs.Generation).NewReader(ctx)
	if err != nil {
		if errors.Is(err, storage.ErrObjectNotExist) {
			return nil, nil, ErrNotFound
		}
		return nil, nil, gcperrors.WrapHubPermissionDenied("create reader", err)
	}

	return reader, &Object{
		Name:        objectPath,
		Size:        downloadSize(reader.Attrs),
		ContentType: attrs.ContentType,
		ETag:        attrs.Etag,
		Created:     attrs.Created,
		Updated:     attrs.Updated,
		Metadata:    attrs.Metadata,
	}, nil
}

// Delete deletes the object at the specified path.
func (s *GCSStorage) Delete(ctx context.Context, objectPath string) error {
	if objectPath == "" {
		return ErrInvalidPath
	}

	objectPath = strings.TrimPrefix(objectPath, "/")
	obj := s.bucket.Object(objectPath)

	if err := obj.Delete(ctx); err != nil {
		if errors.Is(err, storage.ErrObjectNotExist) {
			return ErrNotFound
		}
		return gcperrors.WrapHubPermissionDenied("delete object", err)
	}

	return nil
}

// DeleteIfGeneration implements GenerationDeleter.
func (s *GCSStorage) DeleteIfGeneration(ctx context.Context, objectPath string, generation int64) error {
	if objectPath == "" || generation == 0 {
		return ErrInvalidPath
	}
	obj := s.bucket.Object(strings.TrimPrefix(objectPath, "/")).If(storage.Conditions{GenerationMatch: generation})
	if err := obj.Delete(ctx); err != nil {
		if errors.Is(err, storage.ErrObjectNotExist) {
			return ErrNotFound
		}
		var apiErr *googleapi.Error
		if errors.As(err, &apiErr) && apiErr.Code == http.StatusPreconditionFailed {
			return ErrPreconditionFailed
		}
		return gcperrors.WrapHubPermissionDenied("delete object", err)
	}
	return nil
}

// DeletePrefix deletes all objects with the given prefix.
func (s *GCSStorage) DeletePrefix(ctx context.Context, prefix string) error {
	if prefix == "" {
		return ErrInvalidPath
	}

	prefix = strings.TrimPrefix(prefix, "/")

	// List all objects with the prefix
	it := s.bucket.Objects(ctx, &storage.Query{Prefix: prefix})

	var errors []error
	for {
		attrs, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			// An ObjectIterator that failed returns the same error from every
			// later Next call, so carrying on would loop forever and grow the
			// error slice without bound (the hub ran out of memory on agent
			// delete when listing returned 401/403). Stop at the first error.
			listErr := gcperrors.WrapHubPermissionDenied("list objects", err)
			if len(errors) > 0 {
				return fmt.Errorf("failed to delete some objects: %v; then %w", errors, listErr)
			}
			return listErr
		}

		if err := s.bucket.Object(attrs.Name).Delete(ctx); err != nil && !isNotExist(err) {
			errors = append(errors, fmt.Errorf("failed to delete %s: %w", attrs.Name, err))
		}
	}

	if len(errors) > 0 {
		return fmt.Errorf("failed to delete some objects: %v", errors)
	}

	return nil
}

// List lists objects matching the given options.
func (s *GCSStorage) List(ctx context.Context, opts ListOptions) (*ListResult, error) {
	query := &storage.Query{}

	if opts.Prefix != "" {
		query.Prefix = strings.TrimPrefix(opts.Prefix, "/")
	}

	if opts.Delimiter != "" {
		query.Delimiter = opts.Delimiter
	}

	if opts.StartOffset != "" {
		query.StartOffset = opts.StartOffset
	}

	it := s.bucket.Objects(ctx, query)
	if opts.MaxResults > 0 {
		// Fetch one extra item beyond MaxResults for the NextOffset peek,
		// capped at GCS's 1000-item API page limit so callers using
		// MaxResults <= 999 stay within a single RPC per logical page.
		maxSize := opts.MaxResults + 1
		if maxSize > 1000 {
			maxSize = 1000
		}
		it.PageInfo().MaxSize = maxSize
	}

	result := &ListResult{}
	count := 0

	for {
		if opts.MaxResults > 0 && count >= opts.MaxResults {
			// Get next item to check if there are more
			attrs, err := it.Next()
			if err == nil {
				if attrs.Prefix != "" {
					result.NextOffset = attrs.Prefix
				} else {
					result.NextOffset = attrs.Name
				}
			}
			break
		}

		attrs, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, gcperrors.WrapHubPermissionDenied("list objects", err)
		}

		// Handle prefixes (directories)
		if attrs.Prefix != "" {
			result.Prefixes = append(result.Prefixes, attrs.Prefix)
			count++
			continue
		}

		result.Objects = append(result.Objects, Object{
			Name:        attrs.Name,
			Size:        attrs.Size,
			ContentType: attrs.ContentType,
			ETag:        attrs.Etag,
			Created:     attrs.Created,
			Updated:     attrs.Updated,
			Metadata:    attrs.Metadata,
			Generation:  attrs.Generation,
		})
		count++
	}

	return result, nil
}

// Exists checks if an object exists.
func (s *GCSStorage) Exists(ctx context.Context, objectPath string) (bool, error) {
	if objectPath == "" {
		return false, ErrInvalidPath
	}

	objectPath = strings.TrimPrefix(objectPath, "/")
	_, err := s.bucket.Object(objectPath).Attrs(ctx)

	if err != nil {
		if errors.Is(err, storage.ErrObjectNotExist) {
			return false, nil
		}
		return false, gcperrors.WrapHubPermissionDenied("check object existence", err)
	}

	return true, nil
}

// GetObject returns object metadata without downloading content.
func (s *GCSStorage) GetObject(ctx context.Context, objectPath string) (*Object, error) {
	if objectPath == "" {
		return nil, ErrInvalidPath
	}

	objectPath = strings.TrimPrefix(objectPath, "/")
	attrs, err := s.bucket.Object(objectPath).Attrs(ctx)

	if err != nil {
		if errors.Is(err, storage.ErrObjectNotExist) {
			return nil, ErrNotFound
		}
		return nil, gcperrors.WrapHubPermissionDenied("get object attributes", err)
	}

	return &Object{
		Name:        objectPath,
		Size:        attrs.Size,
		ContentType: attrs.ContentType,
		ETag:        attrs.Etag,
		Created:     attrs.Created,
		Updated:     attrs.Updated,
		Metadata:    attrs.Metadata,
	}, nil
}

// Copy copies an object from src to dst within the same bucket.
func (s *GCSStorage) Copy(ctx context.Context, srcPath, dstPath string) (*Object, error) {
	if srcPath == "" || dstPath == "" {
		return nil, ErrInvalidPath
	}

	srcPath = strings.TrimPrefix(srcPath, "/")
	dstPath = strings.TrimPrefix(dstPath, "/")

	src := s.bucket.Object(srcPath)
	dst := s.bucket.Object(dstPath)

	attrs, err := dst.CopierFrom(src).Run(ctx)
	if err != nil {
		if errors.Is(err, storage.ErrObjectNotExist) {
			return nil, ErrNotFound
		}
		return nil, gcperrors.WrapHubPermissionDenied("copy object", err)
	}

	return &Object{
		Name:        dstPath,
		Size:        attrs.Size,
		ContentType: attrs.ContentType,
		ETag:        attrs.Etag,
		Created:     attrs.Created,
		Updated:     attrs.Updated,
		Metadata:    attrs.Metadata,
	}, nil
}

// gcsMaxComposeSources is the GCS API limit on source objects per Compose call.
const gcsMaxComposeSources = 32

// Compose implements Composer using GCS object composition. When len(srcs)
// exceeds GCS's 32-source limit, Compose runs a tree compose using temporary
// intermediate objects and deletes all intermediates before returning.
func (s *GCSStorage) Compose(ctx context.Context, dst string, srcs []string, opts UploadOptions) (*Object, error) {
	dstClean := strings.TrimPrefix(dst, "/")
	if dstClean == "" || len(srcs) == 0 {
		return nil, ErrInvalidPath
	}
	current := make([]string, len(srcs))
	for i, src := range srcs {
		srcClean := strings.TrimPrefix(src, "/")
		if srcClean == "" {
			return nil, ErrInvalidPath
		}
		current[i] = srcClean
	}

	if len(current) <= gcsMaxComposeSources {
		attrs, err := s.composeBatch(ctx, dstClean, current, &opts)
		if err != nil {
			return nil, err
		}
		return gcsAttrsToObject(dstClean, attrs), nil
	}

	var randBuf [8]byte
	if _, err := rand.Read(randBuf[:]); err != nil {
		return nil, fmt.Errorf("failed to generate compose token: %w", err)
	}
	runID := hex.EncodeToString(randBuf[:])

	// Place intermediates alongside the first source (e.g. under
	// uploads-staging/{hub}/{sid}/) so a crash before cleanup is still caught
	// by both the session sweeper and the staging bucket lifecycle rule.
	interDir := path.Dir(current[0])
	if interDir == "." || interDir == "/" {
		interDir = path.Dir(dstClean)
	}

	var intermediates []string
	defer func() {
		if len(intermediates) == 0 {
			return
		}
		cleanCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		for _, name := range intermediates {
			_ = s.bucket.Object(name).Delete(cleanCtx)
		}
	}()

	for level := 0; len(current) > gcsMaxComposeSources; level++ {
		next := make([]string, 0, (len(current)+gcsMaxComposeSources-1)/gcsMaxComposeSources)
		for batchIdx, start := 0, 0; start < len(current); batchIdx, start = batchIdx+1, start+gcsMaxComposeSources {
			end := start + gcsMaxComposeSources
			if end > len(current) {
				end = len(current)
			}
			batch := current[start:end]
			if len(batch) == 1 {
				next = append(next, batch[0])
				continue
			}
			leaf := fmt.Sprintf(".compose-%s-l%d-b%d", runID, level, batchIdx)
			interName := leaf
			if interDir != "" && interDir != "." && interDir != "/" {
				interName = interDir + "/" + leaf
			}
			intermediates = append(intermediates, interName)
			if _, err := s.composeBatch(ctx, interName, batch, nil); err != nil {
				return nil, err
			}
			next = append(next, interName)
		}
		current = next
	}

	attrs, err := s.composeBatch(ctx, dstClean, current, &opts)
	if err != nil {
		return nil, err
	}
	return gcsAttrsToObject(dstClean, attrs), nil
}

func (s *GCSStorage) composeBatch(ctx context.Context, dstPath string, srcs []string, opts *UploadOptions) (*storage.ObjectAttrs, error) {
	handles := make([]*storage.ObjectHandle, len(srcs))
	for i, src := range srcs {
		handles[i] = s.bucket.Object(src)
	}
	c := s.bucket.Object(dstPath).ComposerFrom(handles...)
	if opts != nil {
		if opts.ContentType != "" {
			c.ContentType = opts.ContentType
		}
		if opts.CacheControl != "" {
			c.CacheControl = opts.CacheControl
		}
		if opts.ContentDisposition != "" {
			c.ContentDisposition = opts.ContentDisposition
		}
		if len(opts.Metadata) > 0 {
			c.Metadata = opts.Metadata
		}
	}
	attrs, err := c.Run(ctx)
	if err != nil {
		if errors.Is(err, storage.ErrObjectNotExist) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("failed to compose objects into %s: %w", dstPath, err)
	}
	return attrs, nil
}

func gcsAttrsToObject(name string, attrs *storage.ObjectAttrs) *Object {
	return &Object{
		Name:        name,
		Size:        attrs.Size,
		ContentType: attrs.ContentType,
		ETag:        attrs.Etag,
		Created:     attrs.Created,
		Updated:     attrs.Updated,
		Metadata:    attrs.Metadata,
		Generation:  attrs.Generation,
	}
}

// Close releases any resources held by the storage client.
func (s *GCSStorage) Close() error {
	return s.client.Close()
}

// isNotExist checks if an error is a "not found" error.
func isNotExist(err error) bool {
	return errors.Is(err, storage.ErrObjectNotExist)
}

// isGCSPreconditionFailed reports whether err wraps a GCS HTTP 412
// Precondition Failed response.
func isGCSPreconditionFailed(err error) bool {
	var apiErr *googleapi.Error
	return errors.As(err, &apiErr) && apiErr.Code == http.StatusPreconditionFailed
}

// wrapGCSSignURLError formats a GCS signed-URL error with an actionable hint
// when IAM SignBlob fails due to a missing GCE VM access scope or missing
// iam.serviceAccounts.signBlob permission.
func wrapGCSSignURLError(err error) error {
	msg := err.Error()
	lower := strings.ToLower(msg)
	switch {
	case strings.Contains(msg, "ACCESS_TOKEN_SCOPE_INSUFFICIENT") ||
		strings.Contains(lower, "insufficient authentication scopes"):
		return fmt.Errorf("failed to generate signed URL (VM access scope lacks IAM credentials; on GCE VMs without a key file, grant the cloud-platform or https://www.googleapis.com/auth/iam scope): %w", err)
	case strings.Contains(msg, "iam.serviceAccounts.signBlob") ||
		(strings.Contains(lower, "signblob") && strings.Contains(msg, "PERMISSION_DENIED")):
		return fmt.Errorf("failed to generate signed URL (Hub service account lacks iam.serviceAccounts.signBlob on itself; grant a custom role with iam.serviceAccounts.signBlob or roles/iam.serviceAccountTokenCreator on the service account to itself): %w", err)
	default:
		return fmt.Errorf("failed to generate signed URL: %w", err)
	}
}

// Ensure GCSStorage implements Storage and Composer interfaces.
var (
	_ Storage  = (*GCSStorage)(nil)
	_ Composer = (*GCSStorage)(nil)
)
