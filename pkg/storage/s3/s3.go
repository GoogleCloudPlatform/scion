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

// Package s3 provides an S3-compatible object storage backend implementing
// storage.Storage on top of modular aws-sdk-go-v2.
package s3

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/GoogleCloudPlatform/scion/pkg/storage"
)

const (
	defaultSignedURLExpiry         = 15 * time.Minute
	maxSignedURLExpiry             = 7 * 24 * time.Hour
	defaultCustomRegion            = "us-east-1"
	maxS3BatchKeys                 = 1000
	defaultSpoolMemThreshold int64 = 4 << 20 // 4 MiB
)

var (
	uploadSpoolMemThreshold = defaultSpoolMemThreshold
	uploadSpoolTempDir      = ""
)

// S3Storage implements storage.Storage and storage.Composer using an
// S3-compatible object store. It intentionally does NOT implement
// storage.GenerationDeleter.
type S3Storage struct {
	client        *s3.Client
	presignClient *s3.PresignClient
	bucket        string
	endpoint      string
	region        string
}

// New creates a new S3-compatible storage backend from cfg.
func New(ctx context.Context, cfg storage.Config) (storage.Storage, error) {
	return NewClient(ctx, cfg)
}

// NewClient creates a new *S3Storage from cfg.
func NewClient(ctx context.Context, cfg storage.Config) (*S3Storage, error) {
	if err := ValidateBucket(cfg.Bucket); err != nil {
		return nil, err
	}
	if err := ValidateEndpoint(cfg.Endpoint); err != nil {
		return nil, err
	}

	var loadOpts []func(*awsconfig.LoadOptions) error
	if cfg.Region != "" {
		loadOpts = append(loadOpts, awsconfig.WithRegion(cfg.Region))
	}

	if cfg.Credentials != nil {
		hasID := cfg.Credentials.AccessKeyID != ""
		hasSecret := cfg.Credentials.SecretAccessKey != ""
		if hasID != hasSecret {
			return nil, errors.New("s3 credentials require both accessKeyId and secretAccessKey")
		}
		if hasID && hasSecret {
			loadOpts = append(loadOpts, awsconfig.WithCredentialsProvider(
				credentials.NewStaticCredentialsProvider(
					cfg.Credentials.AccessKeyID,
					cfg.Credentials.SecretAccessKey,
					"",
				),
			))
		}
	}

	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, loadOpts...)
	if err != nil {
		return nil, fmt.Errorf("failed to load AWS config for S3 storage: %w", err)
	}

	if awsCfg.Region == "" {
		if cfg.Endpoint != "" {
			// Custom S3-compatible endpoints (MinIO, Ceph, R2) require a region
			// for SigV4 signing even when the operator does not specify one.
			awsCfg.Region = defaultCustomRegion
		} else {
			return nil, errors.New("s3 region is required when no custom endpoint is configured (set server.storage.region or AWS_REGION)")
		}
	}

	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		o.UsePathStyle = cfg.ForcePathStyle
		if cfg.Endpoint != "" {
			o.BaseEndpoint = aws.String(cfg.Endpoint)
		}
		// aws-sdk-go-v2 defaults to WhenSupported (CRC32 trailers), which breaks
		// several S3-compatible stores (MinIO, Cloudflare R2, Ceph RGW) on
		// PutObject and DeleteObjects.
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
	})

	return &S3Storage{
		client:        client,
		presignClient: s3.NewPresignClient(client),
		bucket:        cfg.Bucket,
		endpoint:      cfg.Endpoint,
		region:        awsCfg.Region,
	}, nil
}

// ValidateBucket checks that bucket is a safe, non-empty bucket identifier.
// Rejecting path separators, "..", whitespace, and control characters prevents
// path-style URL injection when ForcePathStyle is enabled.
func ValidateBucket(bucket string) error {
	if bucket == "" {
		return errors.New("bucket name is required for S3 storage")
	}
	if strings.Contains(bucket, "..") {
		return fmt.Errorf("invalid S3 bucket name %q: must not contain '..'", bucket)
	}
	for _, r := range bucket {
		if r == '/' || r == '\\' || unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("invalid S3 bucket name %q: contains disallowed character", bucket)
		}
	}
	return nil
}

// ValidateEndpoint checks that endpoint (if non-empty) is an http or https URL
// with a non-empty host and no embedded userinfo, query string, or fragment.
func ValidateEndpoint(endpoint string) error {
	if endpoint == "" {
		return nil
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return fmt.Errorf("invalid S3 endpoint URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("invalid S3 endpoint scheme %q: must be http or https", u.Scheme)
	}
	if u.Host == "" || u.Hostname() == "" {
		return errors.New("invalid S3 endpoint URL: host is required")
	}
	if u.User != nil {
		return errors.New("invalid S3 endpoint URL: embedded credentials are not allowed")
	}
	if u.RawQuery != "" || u.ForceQuery {
		return errors.New("invalid S3 endpoint URL: query parameters are not allowed")
	}
	if u.Fragment != "" || u.RawFragment != "" {
		return errors.New("invalid S3 endpoint URL: fragments are not allowed")
	}
	return nil
}

// validateObjectPath validates and normalizes an S3 object key.
func validateObjectPath(objectPath string) (string, error) {
	if objectPath == "" {
		return "", storage.ErrInvalidPath
	}
	if strings.ContainsRune(objectPath, '\x00') || strings.ContainsRune(objectPath, '\\') {
		return "", storage.ErrInvalidPath
	}
	cleaned := strings.TrimPrefix(objectPath, "/")
	if cleaned == "" {
		return "", storage.ErrInvalidPath
	}
	for _, seg := range strings.Split(cleaned, "/") {
		if seg == ".." {
			return "", storage.ErrInvalidPath
		}
	}
	return cleaned, nil
}

// validateOptionalPath validates a path that may be empty (e.g. List prefix or StartOffset).
func validateOptionalPath(p string) (string, error) {
	if p == "" {
		return "", nil
	}
	if strings.ContainsRune(p, '\x00') || strings.ContainsRune(p, '\\') {
		return "", storage.ErrInvalidPath
	}
	cleaned := strings.TrimPrefix(p, "/")
	for _, seg := range strings.Split(cleaned, "/") {
		if seg == ".." {
			return "", storage.ErrInvalidPath
		}
	}
	return cleaned, nil
}

// Bucket returns the bucket name.
func (s *S3Storage) Bucket() string {
	return s.bucket
}

// Provider returns storage.ProviderS3.
func (s *S3Storage) Provider() storage.Provider {
	return storage.ProviderS3
}

// GenerateSignedURL creates a SigV4 presigned URL for object access.
func (s *S3Storage) GenerateSignedURL(ctx context.Context, objectPath string, opts storage.SignedURLOptions) (*storage.SignedURL, error) {
	key, err := validateObjectPath(objectPath)
	if err != nil {
		return nil, err
	}

	if opts.Method != http.MethodGet && opts.Method != http.MethodPut {
		return nil, fmt.Errorf("unsupported signed URL method %q: must be GET or PUT", opts.Method)
	}

	expires := opts.Expires
	if expires == 0 {
		expires = defaultSignedURLExpiry
	}
	if expires < 0 || expires > maxSignedURLExpiry {
		return nil, fmt.Errorf("invalid signed URL expiry %v: must be > 0 and <= %v", expires, maxSignedURLExpiry)
	}

	expiresAt := time.Now().Add(expires)

	if opts.Method == http.MethodGet {
		input := &s3.GetObjectInput{
			Bucket: aws.String(s.bucket),
			Key:    aws.String(key),
		}
		if opts.ResponseContentType != "" {
			input.ResponseContentType = aws.String(opts.ResponseContentType)
		}
		if opts.ResponseContentDisposition != "" {
			input.ResponseContentDisposition = aws.String(opts.ResponseContentDisposition)
		}

		req, err := s.presignClient.PresignGetObject(ctx, input, s3.WithPresignExpires(expires))
		if err != nil {
			return nil, fmt.Errorf("failed to presign S3 GET URL: %w", err)
		}

		return &storage.SignedURL{
			URL:     req.URL,
			Method:  http.MethodGet,
			Expires: expiresAt,
		}, nil
	}

	// PUT
	input := &s3.PutObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	}
	if opts.ContentType != "" {
		input.ContentType = aws.String(opts.ContentType)
	}
	if opts.ContentMD5 != "" {
		input.ContentMD5 = aws.String(opts.ContentMD5)
	}

	var exactContentLength *int64
	if opts.ContentLengthRange != nil {
		if opts.ContentLengthRange.Min < 0 || opts.ContentLengthRange.Max < opts.ContentLengthRange.Min {
			return nil, fmt.Errorf("invalid content length range [%d,%d]", opts.ContentLengthRange.Min, opts.ContentLengthRange.Max)
		}
		if opts.ContentLengthRange.Min != opts.ContentLengthRange.Max {
			return nil, fmt.Errorf("s3 presigned PUT does not support ContentLengthRange with Min != Max ([%d,%d])", opts.ContentLengthRange.Min, opts.ContentLengthRange.Max)
		}
		v := opts.ContentLengthRange.Min
		exactContentLength = &v
		input.ContentLength = aws.Int64(v)
	}

	var ifNoneMatchStar bool
	if opts.IfGenerationMatch != nil {
		if *opts.IfGenerationMatch != 0 {
			return nil, fmt.Errorf("s3 presigned PUT only supports IfGenerationMatch == 0, got %d", *opts.IfGenerationMatch)
		}
		ifNoneMatchStar = true
		input.IfNoneMatch = aws.String("*")
	}

	req, err := s.presignClient.PresignPutObject(ctx, input, s3.WithPresignExpires(expires))
	if err != nil {
		return nil, fmt.Errorf("failed to presign S3 PUT URL: %w", err)
	}

	headers := make(map[string]string)
	for k, vals := range req.SignedHeader {
		if strings.EqualFold(k, "Host") || len(vals) == 0 {
			continue
		}
		headers[k] = strings.Join(vals, ", ")
	}
	if opts.ContentType != "" {
		headers["Content-Type"] = opts.ContentType
	}
	if exactContentLength != nil {
		headers["Content-Length"] = strconv.FormatInt(*exactContentLength, 10)
	}
	if opts.ContentMD5 != "" {
		headers["Content-MD5"] = opts.ContentMD5
	}
	if ifNoneMatchStar {
		headers["If-None-Match"] = "*"
	}

	result := &storage.SignedURL{
		URL:     req.URL,
		Method:  http.MethodPut,
		Expires: expiresAt,
	}
	if len(headers) > 0 {
		result.Headers = headers
	}
	return result, nil
}

func copyWithContext(ctx context.Context, dst io.Writer, src io.Reader) (int64, error) {
	buf := make([]byte, 32*1024)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		n, readErr := src.Read(buf)
		if n > 0 {
			nw, writeErr := dst.Write(buf[:n])
			total += int64(nw)
			if writeErr != nil {
				return total, writeErr
			}
			if nw != n {
				return total, io.ErrShortWrite
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return total, nil
			}
			return total, readErr
		}
	}
}

// prepareUploadBody ensures PutObject always receives an io.ReadSeeker with an
// exact Content-Length. Seekable readers are measured in place without
// buffering; non-seekable readers are spooled in memory up to
// uploadSpoolMemThreshold and spilled to a private temporary file beyond that.
func prepareUploadBody(ctx context.Context, r io.Reader) (io.ReadSeeker, int64, func(), error) {
	if rs, ok := r.(io.ReadSeeker); ok {
		cur, err := rs.Seek(0, io.SeekCurrent)
		if err != nil {
			return nil, 0, nil, fmt.Errorf("s3 upload: determine current offset: %w", err)
		}
		end, err := rs.Seek(0, io.SeekEnd)
		if err != nil {
			return nil, 0, nil, fmt.Errorf("s3 upload: determine body length: %w", err)
		}
		if _, err := rs.Seek(cur, io.SeekStart); err != nil {
			return nil, 0, nil, fmt.Errorf("s3 upload: restore body offset: %w", err)
		}
		size := end - cur
		if size < 0 {
			size = 0
		}
		return rs, size, func() {}, nil
	}

	if err := ctx.Err(); err != nil {
		return nil, 0, nil, err
	}

	threshold := uploadSpoolMemThreshold
	if threshold < 0 {
		threshold = 0
	}

	var buf bytes.Buffer
	nMem, err := copyWithContext(ctx, &buf, io.LimitReader(r, threshold+1))
	if err != nil {
		return nil, 0, nil, fmt.Errorf("s3 upload: buffer body: %w", err)
	}
	if nMem <= threshold {
		data := buf.Bytes()
		return bytes.NewReader(data), int64(len(data)), func() {}, nil
	}

	f, err := os.CreateTemp(uploadSpoolTempDir, "scion-s3-upload-*")
	if err != nil {
		return nil, 0, nil, fmt.Errorf("s3 upload: create spool file: %w", err)
	}
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(f.Name())
	}

	n1, err := copyWithContext(ctx, f, &buf)
	if err != nil {
		cleanup()
		return nil, 0, nil, fmt.Errorf("s3 upload: write spool file: %w", err)
	}
	n2, err := copyWithContext(ctx, f, r)
	if err != nil {
		cleanup()
		return nil, 0, nil, fmt.Errorf("s3 upload: spill body to spool file: %w", err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return nil, 0, nil, fmt.Errorf("s3 upload: rewind spool file: %w", err)
	}
	return f, n1 + n2, cleanup, nil
}

// Upload uploads data to the specified path.
func (s *S3Storage) Upload(ctx context.Context, objectPath string, reader io.Reader, opts storage.UploadOptions) (*storage.Object, error) {
	key, err := validateObjectPath(objectPath)
	if err != nil {
		return nil, err
	}

	body, size, cleanup, err := prepareUploadBody(ctx, reader)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	input := &s3.PutObjectInput{
		Bucket:        aws.String(s.bucket),
		Key:           aws.String(key),
		Body:          body,
		ContentLength: aws.Int64(size),
	}
	if opts.ContentType != "" {
		input.ContentType = aws.String(opts.ContentType)
	}
	if opts.ContentDisposition != "" {
		input.ContentDisposition = aws.String(opts.ContentDisposition)
	}
	if opts.CacheControl != "" {
		input.CacheControl = aws.String(opts.CacheControl)
	}
	if len(opts.Metadata) > 0 {
		input.Metadata = opts.Metadata
	}
	if opts.IfGenerationMatch != nil {
		if *opts.IfGenerationMatch != 0 {
			return nil, fmt.Errorf("s3 upload only supports IfGenerationMatch == 0, got %d", *opts.IfGenerationMatch)
		}
		input.IfNoneMatch = aws.String("*")
	}

	var optFns []func(*s3.Options)
	if opts.Idempotent {
		optFns = append(optFns, func(o *s3.Options) {
			o.RetryMaxAttempts = 1
		})
	}

	out, err := s.client.PutObject(ctx, input, optFns...)
	if err != nil {
		return nil, mapS3Error("upload object", err)
	}

	return &storage.Object{
		Name:        key,
		Size:        size,
		ContentType: opts.ContentType,
		ETag:        aws.ToString(out.ETag),
		Updated:     time.Now().UTC(),
		Metadata:    opts.Metadata,
		Generation:  0,
	}, nil
}

// Download downloads data from the specified path.
func (s *S3Storage) Download(ctx context.Context, objectPath string) (io.ReadCloser, *storage.Object, error) {
	key, err := validateObjectPath(objectPath)
	if err != nil {
		return nil, nil, err
	}

	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return nil, nil, mapS3Error("download object", err)
	}

	size := int64(-1)
	if out.ContentLength != nil {
		size = *out.ContentLength
	}

	return out.Body, &storage.Object{
		Name:        key,
		Size:        size,
		ContentType: aws.ToString(out.ContentType),
		ETag:        aws.ToString(out.ETag),
		Updated:     aws.ToTime(out.LastModified),
		Metadata:    out.Metadata,
		Generation:  0,
	}, nil
}

// Delete deletes the object at the specified path.
func (s *S3Storage) Delete(ctx context.Context, objectPath string) error {
	key, err := validateObjectPath(objectPath)
	if err != nil {
		return err
	}

	_, err = s.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return mapS3Error("delete object", err)
	}
	return nil
}

// DeletePrefix deletes all objects with the given prefix.
func (s *S3Storage) DeletePrefix(ctx context.Context, prefix string) error {
	cleanPrefix, err := validateObjectPath(prefix)
	if err != nil {
		return err
	}

	var continuationToken *string
	for {
		out, err := s.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
			Bucket:            aws.String(s.bucket),
			Prefix:            aws.String(cleanPrefix),
			MaxKeys:           aws.Int32(maxS3BatchKeys),
			ContinuationToken: continuationToken,
		})
		if err != nil {
			return mapS3Error("list objects for delete prefix", err)
		}

		if len(out.Contents) > 0 {
			objs := make([]types.ObjectIdentifier, 0, len(out.Contents))
			for _, item := range out.Contents {
				if item.Key == nil {
					continue
				}
				objs = append(objs, types.ObjectIdentifier{Key: item.Key})
			}
			if len(objs) > 0 {
				delOut, err := s.client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
					Bucket: aws.String(s.bucket),
					Delete: &types.Delete{
						Objects: objs,
						Quiet:   aws.Bool(true),
					},
				})
				if err != nil {
					return mapS3Error("batch delete objects", err)
				}
				if len(delOut.Errors) > 0 {
					first := delOut.Errors[0]
					return fmt.Errorf("failed to delete %d objects under prefix %q (first: %s: %s)",
						len(delOut.Errors), cleanPrefix, aws.ToString(first.Key), aws.ToString(first.Code))
				}
			}
		}

		if !aws.ToBool(out.IsTruncated) || out.NextContinuationToken == nil {
			break
		}
		continuationToken = out.NextContinuationToken
	}

	return nil
}

type listEntry struct {
	key      string
	isPrefix bool
	obj      storage.Object
}

// mergeListPage merges S3 Contents and CommonPrefixes (each sorted by S3) into
// a single UTF-8 lexicographically sorted slice.
func mergeListPage(contents []types.Object, prefixes []types.CommonPrefix) []listEntry {
	out := make([]listEntry, 0, len(contents)+len(prefixes))
	i, j := 0, 0
	for i < len(contents) && j < len(prefixes) {
		ck := aws.ToString(contents[i].Key)
		pk := aws.ToString(prefixes[j].Prefix)
		if ck <= pk {
			out = append(out, listEntry{
				key: ck,
				obj: s3ObjectSummaryToStorageObject(contents[i]),
			})
			i++
		} else {
			out = append(out, listEntry{
				key:      pk,
				isPrefix: true,
			})
			j++
		}
	}
	for ; i < len(contents); i++ {
		ck := aws.ToString(contents[i].Key)
		out = append(out, listEntry{
			key: ck,
			obj: s3ObjectSummaryToStorageObject(contents[i]),
		})
	}
	for ; j < len(prefixes); j++ {
		pk := aws.ToString(prefixes[j].Prefix)
		out = append(out, listEntry{
			key:      pk,
			isPrefix: true,
		})
	}
	return out
}

func s3ObjectSummaryToStorageObject(item types.Object) storage.Object {
	return storage.Object{
		Name:       aws.ToString(item.Key),
		Size:       aws.ToInt64(item.Size),
		ETag:       aws.ToString(item.ETag),
		Updated:    aws.ToTime(item.LastModified),
		Generation: 0,
	}
}

// List lists objects matching opts, implementing inclusive StartOffset and
// key-based NextOffset pagination matching GCSStorage.List.
func (s *S3Storage) List(ctx context.Context, opts storage.ListOptions) (*storage.ListResult, error) {
	prefix, err := validateOptionalPath(opts.Prefix)
	if err != nil {
		return nil, err
	}
	startOffset, err := validateOptionalPath(opts.StartOffset)
	if err != nil {
		return nil, err
	}

	result := &storage.ListResult{}
	count := 0

	// S3 ListObjectsV2.StartAfter is exclusive, whereas storage.ListOptions.StartOffset
	// is inclusive. Probe HeadObject when StartOffset could be an exact object match
	// in this listing level.
	if startOffset != "" && strings.HasPrefix(startOffset, prefix) {
		shouldProbe := opts.Delimiter == "" ||
			(!strings.HasSuffix(startOffset, opts.Delimiter) &&
				!strings.Contains(strings.TrimPrefix(startOffset, prefix), opts.Delimiter))
		if shouldProbe {
			headOut, headErr := s.client.HeadObject(ctx, &s3.HeadObjectInput{
				Bucket: aws.String(s.bucket),
				Key:    aws.String(startOffset),
			})
			if headErr == nil {
				result.Objects = append(result.Objects, storage.Object{
					Name:        startOffset,
					Size:        aws.ToInt64(headOut.ContentLength),
					ContentType: aws.ToString(headOut.ContentType),
					ETag:        aws.ToString(headOut.ETag),
					Updated:     aws.ToTime(headOut.LastModified),
					Metadata:    headOut.Metadata,
					Generation:  0,
				})
				count++
			} else if !isS3NotFound(headErr) {
				return nil, mapS3Error("probe start offset", headErr)
			}
		}
	}

	input := &s3.ListObjectsV2Input{
		Bucket: aws.String(s.bucket),
	}
	if prefix != "" {
		input.Prefix = aws.String(prefix)
	}
	if opts.Delimiter != "" {
		input.Delimiter = aws.String(opts.Delimiter)
	}
	if startOffset != "" && startOffset >= prefix {
		input.StartAfter = aws.String(startOffset)
	}

	if opts.MaxResults > 0 {
		remaining := opts.MaxResults - count
		target := remaining + 1 // +1 to peek NextOffset
		var entries []listEntry

		for len(entries) < target {
			need := target - len(entries)
			if need > maxS3BatchKeys {
				need = maxS3BatchKeys
			}
			input.MaxKeys = aws.Int32(int32(need))

			out, err := s.client.ListObjectsV2(ctx, input)
			if err != nil {
				return nil, mapS3Error("list objects", err)
			}
			entries = append(entries, mergeListPage(out.Contents, out.CommonPrefixes)...)

			if !aws.ToBool(out.IsTruncated) || out.NextContinuationToken == nil {
				break
			}
			input.ContinuationToken = out.NextContinuationToken
			input.StartAfter = nil
		}

		take := remaining
		if take > len(entries) {
			take = len(entries)
		}
		for _, e := range entries[:take] {
			if e.isPrefix {
				result.Prefixes = append(result.Prefixes, e.key)
			} else {
				result.Objects = append(result.Objects, e.obj)
			}
		}
		if len(entries) > remaining {
			result.NextOffset = entries[remaining].key
		}
		return result, nil
	}

	// Unbounded listing
	input.MaxKeys = aws.Int32(maxS3BatchKeys)
	for {
		out, err := s.client.ListObjectsV2(ctx, input)
		if err != nil {
			return nil, mapS3Error("list objects", err)
		}
		for _, e := range mergeListPage(out.Contents, out.CommonPrefixes) {
			if e.isPrefix {
				result.Prefixes = append(result.Prefixes, e.key)
			} else {
				result.Objects = append(result.Objects, e.obj)
			}
		}
		if !aws.ToBool(out.IsTruncated) || out.NextContinuationToken == nil {
			break
		}
		input.ContinuationToken = out.NextContinuationToken
		input.StartAfter = nil
	}

	return result, nil
}

// Exists checks if an object exists.
func (s *S3Storage) Exists(ctx context.Context, objectPath string) (bool, error) {
	key, err := validateObjectPath(objectPath)
	if err != nil {
		return false, err
	}

	_, err = s.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		if isS3NotFound(err) {
			return false, nil
		}
		return false, mapS3Error("check object existence", err)
	}
	return true, nil
}

// GetObject returns object metadata without downloading content.
func (s *S3Storage) GetObject(ctx context.Context, objectPath string) (*storage.Object, error) {
	key, err := validateObjectPath(objectPath)
	if err != nil {
		return nil, err
	}

	out, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return nil, mapS3Error("get object metadata", err)
	}

	return &storage.Object{
		Name:        key,
		Size:        aws.ToInt64(out.ContentLength),
		ContentType: aws.ToString(out.ContentType),
		ETag:        aws.ToString(out.ETag),
		Updated:     aws.ToTime(out.LastModified),
		Metadata:    out.Metadata,
		Generation:  0,
	}, nil
}

// Copy copies an object from srcPath to dstPath within the same bucket.
func (s *S3Storage) Copy(ctx context.Context, srcPath, dstPath string) (*storage.Object, error) {
	srcKey, err := validateObjectPath(srcPath)
	if err != nil {
		return nil, err
	}
	dstKey, err := validateObjectPath(dstPath)
	if err != nil {
		return nil, err
	}

	copySource := s.bucket + "/" + escapeS3Key(srcKey)
	_, err = s.client.CopyObject(ctx, &s3.CopyObjectInput{
		Bucket:     aws.String(s.bucket),
		Key:        aws.String(dstKey),
		CopySource: aws.String(copySource),
	})
	if err != nil {
		return nil, mapS3Error("copy object", err)
	}

	return s.GetObject(ctx, dstKey)
}

// Close releases resources held by the storage client (no-op for aws-sdk-go-v2).
func (s *S3Storage) Close() error {
	return nil
}

// escapeS3Key percent-encodes each path segment of an S3 key for
// x-amz-copy-source while preserving '/'. Using QueryEscape with '+' rewritten
// to '%20' ensures literal '+' in keys is encoded as '%2B' (matching S3's
// form-style decoding of x-amz-copy-source) alongside spaces and reserved bytes.
func escapeS3Key(key string) string {
	parts := strings.Split(key, "/")
	for i, part := range parts {
		parts[i] = strings.ReplaceAll(url.QueryEscape(part), "+", "%20")
	}
	return strings.Join(parts, "/")
}

func isS3NotFound(err error) bool {
	if err == nil {
		return false
	}
	var noSuchKey *types.NoSuchKey
	if errors.As(err, &noSuchKey) {
		return true
	}
	var notFound *types.NotFound
	if errors.As(err, &notFound) {
		return true
	}
	var respErr *smithyhttp.ResponseError
	if errors.As(err, &respErr) && respErr.HTTPStatusCode() == http.StatusNotFound {
		return true
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "NoSuchKey", "NotFound", "404":
			return true
		}
	}
	return false
}

func isS3AccessDenied(err error) bool {
	if err == nil {
		return false
	}
	var respErr *smithyhttp.ResponseError
	if errors.As(err, &respErr) && respErr.HTTPStatusCode() == http.StatusForbidden {
		return true
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "AccessDenied", "Forbidden", "403":
			return true
		}
	}
	return false
}

func isS3PreconditionFailed(err error) bool {
	if err == nil {
		return false
	}
	var respErr *smithyhttp.ResponseError
	if errors.As(err, &respErr) && respErr.HTTPStatusCode() == http.StatusPreconditionFailed {
		return true
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "PreconditionFailed", "ConditionalRequestConflict":
			return true
		}
	}
	return false
}

func mapS3Error(op string, err error) error {
	if isS3NotFound(err) {
		return storage.ErrNotFound
	}
	if isS3PreconditionFailed(err) {
		return storage.ErrPreconditionFailed
	}
	if isS3AccessDenied(err) {
		return storage.ErrAccessDenied
	}
	return fmt.Errorf("s3 %s: %w", op, err)
}
