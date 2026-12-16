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
	"crypto/md5"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type fakeS3Object struct {
	body               []byte
	contentType        string
	contentDisposition string
	cacheControl       string
	etag               string
	metadata           map[string]string
	lastModified       time.Time
}

type fakeS3MultipartPart struct {
	body []byte
	etag string
}

type fakeS3MultipartUpload struct {
	key                string
	contentType        string
	contentDisposition string
	cacheControl       string
	metadata           map[string]string
	parts              map[int]*fakeS3MultipartPart
}

type fakeS3Server struct {
	srv *httptest.Server

	mu                     sync.Mutex
	bucket                 string
	objects                map[string]*fakeS3Object
	uploads                map[string]*fakeS3MultipartUpload
	nextUploadID           int
	minMultipartPartSize   int64
	forceStatus            int
	forceCode              string
	deleteErrors           map[string]string
	capMaxKeys             int
	putAttempts            int
	copyCalls              int
	getCalls               int
	headCalls              int
	listCalls              int
	createMultipartCalls   int
	uploadPartCalls        int
	uploadPartCopyCalls    int
	completeMultipartCalls int
	abortedUploadIDs       []string
	failUploadPartCopyPart int
	failUploadPartPart     int
	failCompleteMultipart  bool
	onAfterUploadPartCopy  func(partNum int)
}

func newFakeS3Server(bucket string) *fakeS3Server {
	f := &fakeS3Server{
		bucket:               bucket,
		objects:              make(map[string]*fakeS3Object),
		uploads:              make(map[string]*fakeS3MultipartUpload),
		minMultipartPartSize: 5 << 20, // 5 MiB S3 minimum for non-final multipart parts
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	return f
}

func (f *fakeS3Server) close() {
	f.srv.Close()
}

func (f *fakeS3Server) url() string {
	return f.srv.URL
}

func (f *fakeS3Server) setForceStatus(code int) {
	f.setForceError(code, "")
}

func (f *fakeS3Server) setForceError(status int, code string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.forceStatus = status
	f.forceCode = code
}

func (f *fakeS3Server) setDeleteErrors(errs map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteErrors = errs
}

func (f *fakeS3Server) setCapMaxKeys(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.capMaxKeys = n
}

func (f *fakeS3Server) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	forceStatus := f.forceStatus
	forceCode := f.forceCode
	f.mu.Unlock()

	if forceStatus != 0 {
		code := forceCode
		if code == "" {
			code = "Error"
			if forceStatus == http.StatusForbidden {
				code = "AccessDenied"
			}
		}
		writeS3Error(w, forceStatus, code, "forced error")
		return
	}

	// Path-style routing: /<bucket> or /<bucket>/<key>
	trimmed := strings.TrimPrefix(r.URL.Path, "/")
	bucket, key, hasKey := strings.Cut(trimmed, "/")
	if bucket != f.bucket {
		writeS3Error(w, http.StatusNotFound, "NoSuchBucket", "bucket not found")
		return
	}

	// Bucket-level operations
	if !hasKey || key == "" {
		switch {
		case r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2":
			f.handleListV2(w, r)
			return
		case r.Method == http.MethodPost && r.URL.Query().Has("delete"):
			f.handleDeleteObjects(w, r)
			return
		default:
			writeS3Error(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "unsupported bucket op")
			return
		}
	}

	// Object-level operations
	q := r.URL.Query()
	switch r.Method {
	case http.MethodPost:
		switch {
		case q.Has("uploads"):
			f.handleCreateMultipartUpload(w, r, key)
		case q.Get("uploadId") != "":
			f.handleCompleteMultipartUpload(w, r, key, q.Get("uploadId"))
		default:
			writeS3Error(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "unsupported object POST op")
		}
	case http.MethodPut:
		if uploadID := q.Get("uploadId"); uploadID != "" {
			if r.Header.Get("X-Amz-Copy-Source") != "" {
				f.handleUploadPartCopy(w, r, key, uploadID)
			} else {
				f.handleUploadPart(w, r, key, uploadID)
			}
			return
		}
		if r.Header.Get("X-Amz-Copy-Source") != "" {
			f.handleCopyObject(w, r, key)
		} else {
			f.handlePutObject(w, r, key)
		}
	case http.MethodGet:
		f.handleGetObject(w, r, key)
	case http.MethodHead:
		f.handleHeadObject(w, r, key)
	case http.MethodDelete:
		if uploadID := q.Get("uploadId"); uploadID != "" {
			f.handleAbortMultipartUpload(w, r, key, uploadID)
			return
		}
		f.handleDeleteObject(w, r, key)
	default:
		writeS3Error(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "unsupported object op")
	}
}

func (f *fakeS3Server) handlePutObject(w http.ResponseWriter, r *http.Request, key string) {
	// Real AWS S3 rejects unknown-length chunked PUTs that omit both
	// Content-Length and x-amz-decoded-content-length with 501 NotImplemented.
	if r.ContentLength < 0 && r.Header.Get("X-Amz-Decoded-Content-Length") == "" {
		writeS3Error(w, http.StatusNotImplemented, "NotImplemented", "A header you provided implies functionality that is not implemented")
		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeS3Error(w, http.StatusInternalServerError, "InternalError", err.Error())
		return
	}

	// Enforce exact Content-Length when explicitly bound by signed header or caller.
	if clStr := r.Header.Get("Content-Length"); clStr != "" {
		if wantLen, parseErr := strconv.ParseInt(clStr, 10, 64); parseErr == nil && wantLen >= 0 {
			if int64(len(body)) != wantLen {
				writeS3Error(w, http.StatusBadRequest, "IncompleteBody", "content length mismatch")
				return
			}
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	f.putAttempts++

	if r.Header.Get("If-None-Match") == "*" {
		if _, exists := f.objects[key]; exists {
			writeS3Error(w, http.StatusPreconditionFailed, "PreconditionFailed", "object already exists")
			return
		}
	}

	sum := md5.Sum(body)
	etag := fmt.Sprintf("%q", hex.EncodeToString(sum[:]))

	meta := extractFakeS3Metadata(r.Header)

	f.objects[key] = &fakeS3Object{
		body:               body,
		contentType:        r.Header.Get("Content-Type"),
		contentDisposition: r.Header.Get("Content-Disposition"),
		cacheControl:       r.Header.Get("Cache-Control"),
		etag:               etag,
		metadata:           meta,
		lastModified:       time.Now().UTC().Truncate(time.Second),
	}

	w.Header().Set("ETag", etag)
	w.WriteHeader(http.StatusOK)
}

func extractFakeS3Metadata(h http.Header) map[string]string {
	meta := make(map[string]string)
	for hk, hv := range h {
		lower := strings.ToLower(hk)
		if strings.HasPrefix(lower, "x-amz-meta-") && len(hv) > 0 {
			meta[strings.TrimPrefix(lower, "x-amz-meta-")] = hv[0]
		}
	}
	if len(meta) == 0 {
		return nil
	}
	return meta
}

func (f *fakeS3Server) parseCopySource(rawHeader string) (string, int, string, string) {
	rawSource := strings.TrimPrefix(rawHeader, "/")
	srcBucket, escapedSrcKey, ok := strings.Cut(rawSource, "/")
	if !ok || srcBucket != f.bucket {
		return "", http.StatusNotFound, "NoSuchKey", "invalid copy source"
	}
	// AWS S3 decodes x-amz-copy-source form-style (literal '+' becomes space)
	// across each '/'-delimited segment.
	segs := strings.Split(escapedSrcKey, "/")
	for i, seg := range segs {
		unescaped, err := url.QueryUnescape(seg)
		if err != nil {
			return "", http.StatusBadRequest, "InvalidArgument", err.Error()
		}
		segs[i] = unescaped
	}
	return strings.Join(segs, "/"), 0, "", ""
}

func (f *fakeS3Server) handleCopyObject(w http.ResponseWriter, r *http.Request, dstKey string) {
	srcKey, errStatus, errCode, errMsg := f.parseCopySource(r.Header.Get("X-Amz-Copy-Source"))
	if errStatus != 0 {
		writeS3Error(w, errStatus, errCode, errMsg)
		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	f.copyCalls++

	src, exists := f.objects[srcKey]
	if !exists {
		writeS3Error(w, http.StatusNotFound, "NoSuchKey", "source key not found")
		return
	}

	bodyCopy := append([]byte(nil), src.body...)
	contentType := src.contentType
	contentDisposition := src.contentDisposition
	cacheControl := src.cacheControl
	var metaCopy map[string]string
	if strings.EqualFold(r.Header.Get("X-Amz-Metadata-Directive"), "REPLACE") {
		contentType = r.Header.Get("Content-Type")
		contentDisposition = r.Header.Get("Content-Disposition")
		cacheControl = r.Header.Get("Cache-Control")
		metaCopy = extractFakeS3Metadata(r.Header)
	} else if len(src.metadata) > 0 {
		metaCopy = make(map[string]string, len(src.metadata))
		for k, v := range src.metadata {
			metaCopy[k] = v
		}
	}
	now := time.Now().UTC().Truncate(time.Second)
	f.objects[dstKey] = &fakeS3Object{
		body:               bodyCopy,
		contentType:        contentType,
		contentDisposition: contentDisposition,
		cacheControl:       cacheControl,
		etag:               src.etag,
		metadata:           metaCopy,
		lastModified:       now,
	}

	type copyResult struct {
		XMLName      xml.Name `xml:"CopyObjectResult"`
		ETag         string   `xml:"ETag"`
		LastModified string   `xml:"LastModified"`
	}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	_ = xml.NewEncoder(w).Encode(copyResult{
		ETag:         src.etag,
		LastModified: now.Format(time.RFC3339),
	})
}

func (f *fakeS3Server) handleCreateMultipartUpload(w http.ResponseWriter, r *http.Request, key string) {
	f.mu.Lock()
	f.createMultipartCalls++
	f.nextUploadID++
	uploadID := fmt.Sprintf("upload-%d", f.nextUploadID)
	f.uploads[uploadID] = &fakeS3MultipartUpload{
		key:                key,
		contentType:        r.Header.Get("Content-Type"),
		contentDisposition: r.Header.Get("Content-Disposition"),
		cacheControl:       r.Header.Get("Cache-Control"),
		metadata:           extractFakeS3Metadata(r.Header),
		parts:              make(map[int]*fakeS3MultipartPart),
	}
	f.mu.Unlock()

	type initResult struct {
		XMLName  xml.Name `xml:"InitiateMultipartUploadResult"`
		Bucket   string   `xml:"Bucket"`
		Key      string   `xml:"Key"`
		UploadId string   `xml:"UploadId"`
	}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	_ = xml.NewEncoder(w).Encode(initResult{
		Bucket:   f.bucket,
		Key:      key,
		UploadId: uploadID,
	})
}

func (f *fakeS3Server) handleUploadPart(w http.ResponseWriter, r *http.Request, key, uploadID string) {
	if r.ContentLength < 0 && r.Header.Get("X-Amz-Decoded-Content-Length") == "" {
		writeS3Error(w, http.StatusNotImplemented, "NotImplemented", "A header you provided implies functionality that is not implemented")
		return
	}
	partNum, err := strconv.Atoi(r.URL.Query().Get("partNumber"))
	if err != nil || partNum < 1 || partNum > 10000 {
		writeS3Error(w, http.StatusBadRequest, "InvalidArgument", "invalid partNumber")
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeS3Error(w, http.StatusInternalServerError, "InternalError", err.Error())
		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	f.uploadPartCalls++

	if f.failUploadPartPart > 0 && partNum == f.failUploadPartPart {
		writeS3Error(w, http.StatusInternalServerError, "InternalError", "injected UploadPart failure")
		return
	}
	up, exists := f.uploads[uploadID]
	if !exists || up.key != key {
		writeS3Error(w, http.StatusNotFound, "NoSuchUpload", "multipart upload not found")
		return
	}

	sum := md5.Sum(body)
	etag := fmt.Sprintf("%q", hex.EncodeToString(sum[:]))
	up.parts[partNum] = &fakeS3MultipartPart{
		body: body,
		etag: etag,
	}

	w.Header().Set("ETag", etag)
	w.WriteHeader(http.StatusOK)
}

func (f *fakeS3Server) handleUploadPartCopy(w http.ResponseWriter, r *http.Request, key, uploadID string) {
	partNum, err := strconv.Atoi(r.URL.Query().Get("partNumber"))
	if err != nil || partNum < 1 || partNum > 10000 {
		writeS3Error(w, http.StatusBadRequest, "InvalidArgument", "invalid partNumber")
		return
	}
	srcKey, errStatus, errCode, errMsg := f.parseCopySource(r.Header.Get("X-Amz-Copy-Source"))
	if errStatus != 0 {
		writeS3Error(w, errStatus, errCode, errMsg)
		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	f.uploadPartCopyCalls++

	if f.failUploadPartCopyPart > 0 && partNum == f.failUploadPartCopyPart {
		writeS3Error(w, http.StatusInternalServerError, "InternalError", "injected UploadPartCopy failure")
		return
	}
	up, exists := f.uploads[uploadID]
	if !exists || up.key != key {
		writeS3Error(w, http.StatusNotFound, "NoSuchUpload", "multipart upload not found")
		return
	}
	src, exists := f.objects[srcKey]
	if !exists {
		writeS3Error(w, http.StatusNotFound, "NoSuchKey", "source key not found")
		return
	}

	bodyCopy := append([]byte(nil), src.body...)
	sum := md5.Sum(bodyCopy)
	etag := fmt.Sprintf("%q", hex.EncodeToString(sum[:]))
	up.parts[partNum] = &fakeS3MultipartPart{
		body: bodyCopy,
		etag: etag,
	}
	hook := f.onAfterUploadPartCopy

	type copyPartResult struct {
		XMLName      xml.Name `xml:"CopyPartResult"`
		ETag         string   `xml:"ETag"`
		LastModified string   `xml:"LastModified"`
	}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	_ = xml.NewEncoder(w).Encode(copyPartResult{
		ETag:         etag,
		LastModified: time.Now().UTC().Truncate(time.Second).Format(time.RFC3339),
	})
	if hook != nil {
		hook(partNum)
	}
}

func (f *fakeS3Server) handleCompleteMultipartUpload(w http.ResponseWriter, r *http.Request, key, uploadID string) {
	type reqPart struct {
		PartNumber int    `xml:"PartNumber"`
		ETag       string `xml:"ETag"`
	}
	type completeReq struct {
		Parts []reqPart `xml:"Part"`
	}
	var req completeReq
	if err := xml.NewDecoder(r.Body).Decode(&req); err != nil {
		writeS3Error(w, http.StatusBadRequest, "MalformedXML", err.Error())
		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	f.completeMultipartCalls++

	if f.failCompleteMultipart {
		writeS3Error(w, http.StatusInternalServerError, "InternalError", "injected CompleteMultipartUpload failure")
		return
	}
	up, exists := f.uploads[uploadID]
	if !exists || up.key != key {
		writeS3Error(w, http.StatusNotFound, "NoSuchUpload", "multipart upload not found")
		return
	}
	if len(req.Parts) == 0 {
		writeS3Error(w, http.StatusBadRequest, "MalformedXML", "empty part list")
		return
	}

	var totalLen int
	prevPart := 0
	for i, rp := range req.Parts {
		if rp.PartNumber <= prevPart {
			writeS3Error(w, http.StatusBadRequest, "InvalidPartOrder", "parts must be in ascending order")
			return
		}
		prevPart = rp.PartNumber
		p, ok := up.parts[rp.PartNumber]
		if !ok || strings.Trim(rp.ETag, `"`) != strings.Trim(p.etag, `"`) {
			writeS3Error(w, http.StatusBadRequest, "InvalidPart", "part missing or etag mismatch")
			return
		}
		// S3 enforces a 5 MiB minimum on every non-final part.
		if i < len(req.Parts)-1 && int64(len(p.body)) < f.minMultipartPartSize {
			writeS3Error(w, http.StatusBadRequest, "EntityTooSmall", "Your proposed upload is smaller than the minimum allowed object size")
			return
		}
		totalLen += len(p.body)
	}

	combined := make([]byte, 0, totalLen)
	hasher := md5.New()
	for _, rp := range req.Parts {
		p := up.parts[rp.PartNumber]
		combined = append(combined, p.body...)
		partSum := md5.Sum(p.body)
		_, _ = hasher.Write(partSum[:])
	}
	etag := fmt.Sprintf("\"%s-%d\"", hex.EncodeToString(hasher.Sum(nil)), len(req.Parts))
	now := time.Now().UTC().Truncate(time.Second)

	f.objects[key] = &fakeS3Object{
		body:               combined,
		contentType:        up.contentType,
		contentDisposition: up.contentDisposition,
		cacheControl:       up.cacheControl,
		etag:               etag,
		metadata:           up.metadata,
		lastModified:       now,
	}
	delete(f.uploads, uploadID)

	type completeResult struct {
		XMLName  xml.Name `xml:"CompleteMultipartUploadResult"`
		Location string   `xml:"Location"`
		Bucket   string   `xml:"Bucket"`
		Key      string   `xml:"Key"`
		ETag     string   `xml:"ETag"`
	}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	_ = xml.NewEncoder(w).Encode(completeResult{
		Location: f.url() + "/" + f.bucket + "/" + key,
		Bucket:   f.bucket,
		Key:      key,
		ETag:     etag,
	})
}

func (f *fakeS3Server) handleAbortMultipartUpload(w http.ResponseWriter, _ *http.Request, key, uploadID string) {
	f.mu.Lock()
	if up, exists := f.uploads[uploadID]; exists && up.key == key {
		delete(f.uploads, uploadID)
	}
	f.abortedUploadIDs = append(f.abortedUploadIDs, uploadID)
	f.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (f *fakeS3Server) handleGetObject(w http.ResponseWriter, r *http.Request, key string) {
	f.mu.Lock()
	f.getCalls++
	obj, exists := f.objects[key]
	f.mu.Unlock()

	if !exists {
		writeS3Error(w, http.StatusNotFound, "NoSuchKey", "key not found")
		return
	}

	ct := obj.contentType
	if override := r.URL.Query().Get("response-content-type"); override != "" {
		ct = override
	}
	if ct != "" {
		w.Header().Set("Content-Type", ct)
	}

	cd := obj.contentDisposition
	if override := r.URL.Query().Get("response-content-disposition"); override != "" {
		cd = override
	}
	if cd != "" {
		w.Header().Set("Content-Disposition", cd)
	}

	if obj.cacheControl != "" {
		w.Header().Set("Cache-Control", obj.cacheControl)
	}
	w.Header().Set("ETag", obj.etag)
	w.Header().Set("Last-Modified", obj.lastModified.UTC().Format(http.TimeFormat))
	w.Header().Set("Content-Length", strconv.Itoa(len(obj.body)))
	for mk, mv := range obj.metadata {
		w.Header().Set("X-Amz-Meta-"+mk, mv)
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(obj.body)
}

func (f *fakeS3Server) handleHeadObject(w http.ResponseWriter, _ *http.Request, key string) {
	f.mu.Lock()
	f.headCalls++
	obj, exists := f.objects[key]
	f.mu.Unlock()

	if !exists {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	if obj.contentType != "" {
		w.Header().Set("Content-Type", obj.contentType)
	}
	if obj.contentDisposition != "" {
		w.Header().Set("Content-Disposition", obj.contentDisposition)
	}
	if obj.cacheControl != "" {
		w.Header().Set("Cache-Control", obj.cacheControl)
	}
	w.Header().Set("ETag", obj.etag)
	w.Header().Set("Last-Modified", obj.lastModified.UTC().Format(http.TimeFormat))
	w.Header().Set("Content-Length", strconv.Itoa(len(obj.body)))
	for mk, mv := range obj.metadata {
		w.Header().Set("X-Amz-Meta-"+mk, mv)
	}
	w.WriteHeader(http.StatusOK)
}

func (f *fakeS3Server) handleDeleteObject(w http.ResponseWriter, _ *http.Request, key string) {
	f.mu.Lock()
	delete(f.objects, key)
	f.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (f *fakeS3Server) handleDeleteObjects(w http.ResponseWriter, r *http.Request) {
	type deleteObj struct {
		Key string `xml:"Key"`
	}
	type deleteReq struct {
		Objects []deleteObj `xml:"Object"`
	}
	var req deleteReq
	if err := xml.NewDecoder(r.Body).Decode(&req); err != nil {
		writeS3Error(w, http.StatusBadRequest, "MalformedXML", err.Error())
		return
	}

	type delErr struct {
		Key     string `xml:"Key"`
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	type delResult struct {
		XMLName xml.Name `xml:"DeleteResult"`
		Errors  []delErr `xml:"Error,omitempty"`
	}

	var res delResult
	f.mu.Lock()
	for _, o := range req.Objects {
		if errCode, fail := f.deleteErrors[o.Key]; fail {
			res.Errors = append(res.Errors, delErr{
				Key:     o.Key,
				Code:    errCode,
				Message: "simulated delete failure",
			})
			continue
		}
		delete(f.objects, o.Key)
	}
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	_ = xml.NewEncoder(w).Encode(res)
}

func (f *fakeS3Server) handleListV2(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	prefix := q.Get("prefix")
	delimiter := q.Get("delimiter")
	startAfter := q.Get("start-after")
	contToken := q.Get("continuation-token")

	maxKeys := 1000
	if mk := q.Get("max-keys"); mk != "" {
		if parsed, err := strconv.Atoi(mk); err == nil && parsed > 0 {
			maxKeys = parsed
		}
	}

	f.mu.Lock()
	f.listCalls++
	if f.capMaxKeys > 0 && maxKeys > f.capMaxKeys {
		maxKeys = f.capMaxKeys
	}
	allKeys := make([]string, 0, len(f.objects))
	for k := range f.objects {
		allKeys = append(allKeys, k)
	}
	sort.Strings(allKeys)

	type entry struct {
		key      string
		isPrefix bool
		obj      *fakeS3Object
	}

	seenPrefix := make(map[string]bool)
	var entries []entry
	for _, k := range allKeys {
		if prefix != "" && !strings.HasPrefix(k, prefix) {
			continue
		}
		// S3 StartAfter is strictly exclusive on object keys.
		if contToken == "" && startAfter != "" && k <= startAfter {
			continue
		}
		if delimiter != "" {
			rest := strings.TrimPrefix(k, prefix)
			if idx := strings.Index(rest, delimiter); idx >= 0 {
				cp := prefix + rest[:idx+len(delimiter)]
				if contToken != "" && cp <= contToken {
					continue
				}
				if !seenPrefix[cp] {
					seenPrefix[cp] = true
					entries = append(entries, entry{key: cp, isPrefix: true})
				}
				continue
			}
		}
		if contToken != "" && k <= contToken {
			continue
		}
		entries = append(entries, entry{key: k, obj: f.objects[k]})
	}
	f.mu.Unlock()

	sort.Slice(entries, func(i, j int) bool {
		return entries[i].key < entries[j].key
	})

	isTruncated := false
	nextToken := ""
	if len(entries) > maxKeys {
		isTruncated = true
		nextToken = entries[maxKeys-1].key
		entries = entries[:maxKeys]
	}

	type xmlObj struct {
		Key          string `xml:"Key"`
		LastModified string `xml:"LastModified"`
		ETag         string `xml:"ETag"`
		Size         int64  `xml:"Size"`
	}
	type xmlPrefix struct {
		Prefix string `xml:"Prefix"`
	}
	type listResult struct {
		XMLName               xml.Name    `xml:"ListBucketResult"`
		Name                  string      `xml:"Name"`
		Prefix                string      `xml:"Prefix"`
		KeyCount              int         `xml:"KeyCount"`
		MaxKeys               int         `xml:"MaxKeys"`
		IsTruncated           bool        `xml:"IsTruncated"`
		NextContinuationToken string      `xml:"NextContinuationToken,omitempty"`
		Contents              []xmlObj    `xml:"Contents"`
		CommonPrefixes        []xmlPrefix `xml:"CommonPrefixes"`
	}

	res := listResult{
		Name:                  f.bucket,
		Prefix:                prefix,
		KeyCount:              len(entries),
		MaxKeys:               maxKeys,
		IsTruncated:           isTruncated,
		NextContinuationToken: nextToken,
	}
	for _, e := range entries {
		if e.isPrefix {
			res.CommonPrefixes = append(res.CommonPrefixes, xmlPrefix{Prefix: e.key})
		} else {
			res.Contents = append(res.Contents, xmlObj{
				Key:          e.key,
				LastModified: e.obj.lastModified.UTC().Format(time.RFC3339),
				ETag:         e.obj.etag,
				Size:         int64(len(e.obj.body)),
			})
		}
	}

	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	_ = xml.NewEncoder(w).Encode(res)
}

func writeS3Error(w http.ResponseWriter, status int, code, msg string) {
	type errXML struct {
		XMLName xml.Name `xml:"Error"`
		Code    string   `xml:"Code"`
		Message string   `xml:"Message"`
	}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_ = xml.NewEncoder(w).Encode(errXML{Code: code, Message: msg})
}
