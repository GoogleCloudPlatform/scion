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

type fakeS3Server struct {
	srv *httptest.Server

	mu           sync.Mutex
	bucket       string
	objects      map[string]*fakeS3Object
	forceStatus  int
	forceCode    string
	deleteErrors map[string]string
	capMaxKeys   int
	putAttempts  int
	headCalls    int
	listCalls    int
}

func newFakeS3Server(bucket string) *fakeS3Server {
	f := &fakeS3Server{
		bucket:  bucket,
		objects: make(map[string]*fakeS3Object),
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
	switch r.Method {
	case http.MethodPut:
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

	meta := make(map[string]string)
	for hk, hv := range r.Header {
		lower := strings.ToLower(hk)
		if strings.HasPrefix(lower, "x-amz-meta-") && len(hv) > 0 {
			meta[strings.TrimPrefix(lower, "x-amz-meta-")] = hv[0]
		}
	}
	if len(meta) == 0 {
		meta = nil
	}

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

func (f *fakeS3Server) handleCopyObject(w http.ResponseWriter, r *http.Request, dstKey string) {
	rawSource := strings.TrimPrefix(r.Header.Get("X-Amz-Copy-Source"), "/")
	srcBucket, escapedSrcKey, ok := strings.Cut(rawSource, "/")
	if !ok || srcBucket != f.bucket {
		writeS3Error(w, http.StatusNotFound, "NoSuchKey", "invalid copy source")
		return
	}
	// AWS S3 decodes x-amz-copy-source form-style (literal '+' becomes space)
	// across each '/'-delimited segment.
	segs := strings.Split(escapedSrcKey, "/")
	for i, seg := range segs {
		unescaped, err := url.QueryUnescape(seg)
		if err != nil {
			writeS3Error(w, http.StatusBadRequest, "InvalidArgument", err.Error())
			return
		}
		segs[i] = unescaped
	}
	srcKey := strings.Join(segs, "/")

	f.mu.Lock()
	defer f.mu.Unlock()

	src, exists := f.objects[srcKey]
	if !exists {
		writeS3Error(w, http.StatusNotFound, "NoSuchKey", "source key not found")
		return
	}

	bodyCopy := append([]byte(nil), src.body...)
	var metaCopy map[string]string
	if len(src.metadata) > 0 {
		metaCopy = make(map[string]string, len(src.metadata))
		for k, v := range src.metadata {
			metaCopy[k] = v
		}
	}
	now := time.Now().UTC().Truncate(time.Second)
	f.objects[dstKey] = &fakeS3Object{
		body:               bodyCopy,
		contentType:        src.contentType,
		contentDisposition: src.contentDisposition,
		cacheControl:       src.cacheControl,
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

func (f *fakeS3Server) handleGetObject(w http.ResponseWriter, r *http.Request, key string) {
	f.mu.Lock()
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
