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

package s3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/GoogleCloudPlatform/scion/pkg/storage"
)

const (
	s3MinMultipartPartSize int64 = 5 << 20 // 5 MiB S3 minimum for non-final multipart parts
	s3MaxMultipartParts          = 10000   // S3 maximum parts per multipart upload
	composeHeadConcurrency       = 8       // bounded concurrency for HeadObject source sizing
	composeAbortTimeout          = 30 * time.Second
)

var _ storage.Composer = (*S3Storage)(nil)

type composePart struct {
	srcKeys  []string
	coalesce bool
}

// Compose concatenates srcs, in order, into dst within the bucket, overwriting
// any existing object at dst.
//
// Single-source compositions use server-side CopyObject with
// MetadataDirective: REPLACE. Multi-source compositions size unique sources
// with bounded-concurrency HeadObject calls:
//   - If total size < 5 MiB, sources are stream-concatenated through a bounded
//     spool (<= 4 MiB RAM, temp file beyond) and written with PutObject.
//   - If total size >= 5 MiB, sources are assembled via S3 multipart upload:
//     parts >= 5 MiB (and any single final tail part) use zero-copy
//     UploadPartCopy; contiguous runs of < 5 MiB non-final sources are
//     coalesced into >= 5 MiB parts via streaming GetObject + bounded spool +
//     UploadPart so every non-final part satisfies S3's 5 MiB minimum.
func (s *S3Storage) Compose(ctx context.Context, dst string, srcs []string, opts storage.UploadOptions) (*storage.Object, error) {
	dstKey, err := validateObjectPath(dst)
	if err != nil {
		return nil, err
	}
	if len(srcs) == 0 {
		return nil, storage.ErrInvalidPath
	}

	srcKeys := make([]string, len(srcs))
	for i, src := range srcs {
		k, err := validateObjectPath(src)
		if err != nil {
			return nil, err
		}
		srcKeys[i] = k
	}

	if len(srcKeys) == 1 {
		return s.composeSingleCopy(ctx, dstKey, srcKeys[0], opts)
	}

	sizes, totalSize, err := s.headComposeSources(ctx, srcKeys)
	if err != nil {
		return nil, err
	}

	if totalSize < s3MinMultipartPartSize {
		return s.composePutObject(ctx, dstKey, srcKeys, opts)
	}

	nonEmptyKeys := make([]string, 0, len(srcKeys))
	nonEmptySizes := make([]int64, 0, len(srcKeys))
	for i, key := range srcKeys {
		if sizes[i] == 0 {
			continue
		}
		nonEmptyKeys = append(nonEmptyKeys, key)
		nonEmptySizes = append(nonEmptySizes, sizes[i])
	}

	if len(nonEmptyKeys) == 1 {
		return s.composeSingleCopy(ctx, dstKey, nonEmptyKeys[0], opts)
	}

	parts := partitionComposeParts(nonEmptyKeys, nonEmptySizes)
	if len(parts) > s3MaxMultipartParts {
		return nil, fmt.Errorf("s3 compose: %d parts exceeds S3 maximum of %d", len(parts), s3MaxMultipartParts)
	}

	return s.composeMultipart(ctx, dstKey, parts, opts)
}

func (s *S3Storage) composeSingleCopy(ctx context.Context, dstKey, srcKey string, opts storage.UploadOptions) (*storage.Object, error) {
	input := &s3.CopyObjectInput{
		Bucket:            aws.String(s.bucket),
		Key:               aws.String(dstKey),
		CopySource:        aws.String(s.bucket + "/" + escapeS3Key(srcKey)),
		MetadataDirective: types.MetadataDirectiveReplace,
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

	if _, err := s.client.CopyObject(ctx, input); err != nil {
		return nil, mapS3Error("compose copy object", err)
	}
	return s.GetObject(ctx, dstKey)
}

func (s *S3Storage) headComposeSources(ctx context.Context, srcKeys []string) ([]int64, int64, error) {
	uniqueKeys := make([]string, 0, len(srcKeys))
	seen := make(map[string]struct{}, len(srcKeys))
	for _, k := range srcKeys {
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		uniqueKeys = append(uniqueKeys, k)
	}

	workers := composeHeadConcurrency
	if len(uniqueKeys) < workers {
		workers = len(uniqueKeys)
	}

	headCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	jobs := make(chan string, len(uniqueKeys))
	for _, k := range uniqueKeys {
		jobs <- k
	}
	close(jobs)

	var (
		mu       sync.Mutex
		firstErr error
		sizeMap  = make(map[string]int64, len(uniqueKeys))
		wg       sync.WaitGroup
	)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := range jobs {
				if headCtx.Err() != nil {
					return
				}
				out, err := s.client.HeadObject(headCtx, &s3.HeadObjectInput{
					Bucket: aws.String(s.bucket),
					Key:    aws.String(k),
				})
				if err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = mapS3Error("compose head source", err)
						cancel()
					}
					mu.Unlock()
					return
				}
				mu.Lock()
				sizeMap[k] = aws.ToInt64(out.ContentLength)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if firstErr != nil {
		return nil, 0, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}

	sizes := make([]int64, len(srcKeys))
	var total int64
	for i, k := range srcKeys {
		sizes[i] = sizeMap[k]
		total += sizes[i]
	}
	return sizes, total, nil
}

// partitionComposeParts groups ordered non-empty sources into multipart parts
// such that every non-final part is at least s3MinMultipartPartSize (5 MiB).
// Sources >= 5 MiB (and a single final tail source) become zero-copy
// UploadPartCopy parts; contiguous < 5 MiB non-final runs are coalesced into
// streaming UploadPart parts.
func partitionComposeParts(keys []string, sizes []int64) []composePart {
	var parts []composePart
	for i := 0; i < len(keys); {
		if sizes[i] >= s3MinMultipartPartSize || i == len(keys)-1 {
			parts = append(parts, composePart{
				srcKeys:  []string{keys[i]},
				coalesce: false,
			})
			i++
			continue
		}
		j := i
		var sum int64
		for j < len(keys) && sum < s3MinMultipartPartSize {
			sum += sizes[j]
			j++
		}
		parts = append(parts, composePart{
			srcKeys:  keys[i:j],
			coalesce: true,
		})
		i = j
	}
	return parts
}

func (s *S3Storage) composePutObject(ctx context.Context, dstKey string, srcKeys []string, opts storage.UploadOptions) (*storage.Object, error) {
	cr := newConcatSourceReader(ctx, s, srcKeys)
	defer cr.Close()

	body, size, cleanup, err := prepareUploadBody(ctx, cr)
	if err != nil {
		return nil, unwrapComposeReadError(err)
	}
	defer cleanup()

	input := &s3.PutObjectInput{
		Bucket:        aws.String(s.bucket),
		Key:           aws.String(dstKey),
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

	out, err := s.client.PutObject(ctx, input)
	if err != nil {
		return nil, mapS3Error("compose put object", err)
	}

	return &storage.Object{
		Name:        dstKey,
		Size:        size,
		ContentType: opts.ContentType,
		ETag:        aws.ToString(out.ETag),
		Updated:     time.Now().UTC(),
		Metadata:    opts.Metadata,
		Generation:  0,
	}, nil
}

func (s *S3Storage) composeMultipart(ctx context.Context, dstKey string, parts []composePart, opts storage.UploadOptions) (*storage.Object, error) {
	createInput := &s3.CreateMultipartUploadInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(dstKey),
	}
	if opts.ContentType != "" {
		createInput.ContentType = aws.String(opts.ContentType)
	}
	if opts.ContentDisposition != "" {
		createInput.ContentDisposition = aws.String(opts.ContentDisposition)
	}
	if opts.CacheControl != "" {
		createInput.CacheControl = aws.String(opts.CacheControl)
	}
	if len(opts.Metadata) > 0 {
		createInput.Metadata = opts.Metadata
	}

	createOut, err := s.client.CreateMultipartUpload(ctx, createInput)
	if err != nil {
		return nil, mapS3Error("compose create multipart upload", err)
	}
	uploadID := createOut.UploadId
	if uploadID == nil || *uploadID == "" {
		return nil, errors.New("s3 compose: CreateMultipartUpload returned empty upload ID")
	}

	completed := false
	defer func() {
		if completed {
			return
		}
		abortCtx, cancel := context.WithTimeout(context.Background(), composeAbortTimeout)
		defer cancel()
		_, _ = s.client.AbortMultipartUpload(abortCtx, &s3.AbortMultipartUploadInput{
			Bucket:   aws.String(s.bucket),
			Key:      aws.String(dstKey),
			UploadId: uploadID,
		})
	}()

	completedParts := make([]types.CompletedPart, 0, len(parts))
	for i, part := range parts {
		partNum := int32(i + 1)
		var etag *string
		if !part.coalesce {
			copyOut, err := s.client.UploadPartCopy(ctx, &s3.UploadPartCopyInput{
				Bucket:     aws.String(s.bucket),
				Key:        aws.String(dstKey),
				UploadId:   uploadID,
				PartNumber: aws.Int32(partNum),
				CopySource: aws.String(s.bucket + "/" + escapeS3Key(part.srcKeys[0])),
			})
			if err != nil {
				return nil, mapS3Error("compose upload part copy", err)
			}
			if copyOut.CopyPartResult == nil || copyOut.CopyPartResult.ETag == nil {
				return nil, fmt.Errorf("s3 compose: UploadPartCopy part %d returned empty ETag", partNum)
			}
			etag = copyOut.CopyPartResult.ETag
		} else {
			etag, err = s.uploadCoalescedPart(ctx, dstKey, uploadID, partNum, part.srcKeys)
			if err != nil {
				return nil, err
			}
		}
		completedParts = append(completedParts, types.CompletedPart{
			PartNumber: aws.Int32(partNum),
			ETag:       etag,
		})
	}

	if _, err := s.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket:   aws.String(s.bucket),
		Key:      aws.String(dstKey),
		UploadId: uploadID,
		MultipartUpload: &types.CompletedMultipartUpload{
			Parts: completedParts,
		},
	}); err != nil {
		return nil, mapS3Error("compose complete multipart upload", err)
	}
	completed = true

	return s.GetObject(ctx, dstKey)
}

func (s *S3Storage) uploadCoalescedPart(ctx context.Context, dstKey string, uploadID *string, partNum int32, srcKeys []string) (*string, error) {
	cr := newConcatSourceReader(ctx, s, srcKeys)
	defer cr.Close()

	body, size, cleanup, err := prepareUploadBody(ctx, cr)
	if err != nil {
		return nil, unwrapComposeReadError(err)
	}
	defer cleanup()

	out, err := s.client.UploadPart(ctx, &s3.UploadPartInput{
		Bucket:        aws.String(s.bucket),
		Key:           aws.String(dstKey),
		UploadId:      uploadID,
		PartNumber:    aws.Int32(partNum),
		Body:          body,
		ContentLength: aws.Int64(size),
	})
	if err != nil {
		return nil, mapS3Error("compose upload part", err)
	}
	if out.ETag == nil {
		return nil, fmt.Errorf("s3 compose: UploadPart part %d returned empty ETag", partNum)
	}
	return out.ETag, nil
}

// concatSourceReader streams a sequence of S3 source objects one at a time
// without implementing io.ReadSeeker so prepareUploadBody applies its bounded
// RAM/temp-file spooling.
type concatSourceReader struct {
	ctx     context.Context
	storage *S3Storage
	keys    []string
	idx     int
	cur     io.ReadCloser
}

func newConcatSourceReader(ctx context.Context, s *S3Storage, keys []string) *concatSourceReader {
	return &concatSourceReader{
		ctx:     ctx,
		storage: s,
		keys:    keys,
	}
}

func (r *concatSourceReader) Read(p []byte) (int, error) {
	for {
		if r.cur == nil {
			if r.idx >= len(r.keys) {
				return 0, io.EOF
			}
			if err := r.ctx.Err(); err != nil {
				return 0, err
			}
			out, err := r.storage.client.GetObject(r.ctx, &s3.GetObjectInput{
				Bucket: aws.String(r.storage.bucket),
				Key:    aws.String(r.keys[r.idx]),
			})
			if err != nil {
				return 0, mapS3Error("compose download source", err)
			}
			r.cur = out.Body
			r.idx++
		}

		n, err := r.cur.Read(p)
		if errors.Is(err, io.EOF) {
			_ = r.cur.Close()
			r.cur = nil
			if n > 0 {
				return n, nil
			}
			continue
		}
		return n, err
	}
}

func (r *concatSourceReader) Close() {
	if r.cur != nil {
		_ = r.cur.Close()
		r.cur = nil
	}
}

func unwrapComposeReadError(err error) error {
	if errors.Is(err, storage.ErrNotFound) {
		return storage.ErrNotFound
	}
	if errors.Is(err, storage.ErrAccessDenied) {
		return storage.ErrAccessDenied
	}
	return err
}
