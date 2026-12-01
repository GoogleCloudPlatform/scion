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

// Package bitbucketfake provides an in-memory httptest fake Bitbucket Cloud
// server (api.bitbucket.org and bitbucket.org) and impersonating HTTP
// transport/Doer for unit and Hub tests.
package bitbucketfake

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
)

// FileEntry represents one file (or special git entry) in a fake commit.
type FileEntry struct {
	Content        []byte
	Attributes     []string // e.g. "executable", "link", "subrepository"
	Linkname       string
	OverrideSize   *int64 // if non-nil, reported as size in src listing instead of len(Content)
	ArchiveContent []byte // if non-nil, written into /get/<sha>.tar.gz instead of Content
}

// ArchiveEntry injects a raw tar entry into /get/<sha>.tar.gz for security tests.
type ArchiveEntry struct {
	Name     string
	Body     []byte
	Typeflag byte
	Linkname string
	Mode     int64
}

// Commit holds the files and archive overrides for one 40-hex commit SHA.
type Commit struct {
	SHA                 string
	Files               map[string]FileEntry
	ExtraArchiveEntries []ArchiveEntry
	OverrideTopDir      string  // if non-empty, replaces "<ws>-<repo>-<sha[:12]>"
	OverridePAXSHA      *string // nil = use SHA; empty string = omit PAX header
	RawArchive          []byte  // if non-nil, returned verbatim for /get/<sha>.tar.gz
}

// Repo represents an in-memory Bitbucket Cloud repository ({workspace}/{repo}).
type Repo struct {
	Workspace       string
	Slug            string
	Private         bool
	AcceptedTokens  []string
	ForbiddenTokens []string
	DefaultBranch   string
	Branches        map[string]string // branch name -> commit SHA
	Tags            map[string]string // tag name -> commit SHA
	Commits         map[string]*Commit
}

// NewRepo constructs a public Repo with DefaultBranch "main" and initialized maps.
func NewRepo(workspace, slug string) *Repo {
	return &Repo{
		Workspace:     strings.Trim(workspace, "/"),
		Slug:          strings.Trim(slug, "/"),
		DefaultBranch: "main",
		Branches:      make(map[string]string),
		Tags:          make(map[string]string),
		Commits:       make(map[string]*Commit),
	}
}

// AddCommit adds a commit with regular 0644 files and returns it for further customization.
func (r *Repo) AddCommit(sha string, files map[string][]byte) *Commit {
	c := &Commit{
		SHA:   sha,
		Files: make(map[string]FileEntry, len(files)),
	}
	for p, content := range files {
		cp := make([]byte, len(content))
		copy(cp, content)
		c.Files[strings.Trim(p, "/")] = FileEntry{
			Content: cp,
		}
	}
	if r.Commits == nil {
		r.Commits = make(map[string]*Commit)
	}
	r.Commits[sha] = c
	return c
}

// RecordedRequest records the host, method, path, query, and Authorization
// header of a request received by the fake Bitbucket servers or any registered
// secondary host.
type RecordedRequest struct {
	Host          string
	Method        string
	Path          string
	RawQuery      string
	Authorization string
}

// Server is an in-memory httptest fake Bitbucket Cloud server that impersonates
// api.bitbucket.org and bitbucket.org (plus optional secondary hosts for
// redirect testing) via Transport or Doer.
type Server struct {
	mu           sync.RWMutex
	repos        map[string]*Repo // lowercased "ws/slug" -> *Repo
	knownTokens  map[string]struct{}
	treePageSize int
	refPageSize  int
	override     func(host string, w http.ResponseWriter, r *http.Request) bool
	hosts        map[string]*httptest.Server // lowercased host -> secondary httptest server
	requests     []RecordedRequest

	apiSrv *httptest.Server
	webSrv *httptest.Server
}

// New starts a new fake Bitbucket Cloud httptest server pair (api.bitbucket.org
// and bitbucket.org). Call Close when done.
func New() *Server {
	s := &Server{
		repos:       make(map[string]*Repo),
		knownTokens: make(map[string]struct{}),
		hosts:       make(map[string]*httptest.Server),
	}
	s.apiSrv = httptest.NewServer(http.HandlerFunc(s.serveAPI))
	s.webSrv = httptest.NewServer(http.HandlerFunc(s.serveWeb))
	return s
}

// Close shuts down the fake servers and any registered secondary host servers.
func (s *Server) Close() {
	s.mu.Lock()
	extra := make([]*httptest.Server, 0, len(s.hosts))
	for _, h := range s.hosts {
		extra = append(extra, h)
	}
	s.hosts = make(map[string]*httptest.Server)
	s.mu.Unlock()

	for _, h := range extra {
		h.Close()
	}
	if s.apiSrv != nil {
		s.apiSrv.Close()
	}
	if s.webSrv != nil {
		s.webSrv.Close()
	}
}

// APIURL returns the underlying httptest API server URL.
func (s *Server) APIURL() string { return s.apiSrv.URL }

// WebURL returns the underlying httptest web/archive server URL.
func (s *Server) WebURL() string { return s.webSrv.URL }

// AddRepo registers or replaces a repository in the fake server.
func (s *Server) AddRepo(repo *Repo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := strings.ToLower(strings.Trim(repo.Workspace, "/") + "/" + strings.Trim(repo.Slug, "/"))
	s.repos[key] = repo
}

// AddKnownTokens marks tokens as valid Bitbucket tokens (so accessing a private
// repo without membership returns 403 rather than 401).
func (s *Server) AddKnownTokens(tokens ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, tok := range tokens {
		s.knownTokens[tok] = struct{}{}
	}
}

// SetTreePageSize sets the maximum number of entries returned per src listing
// page (0 resets to the request's pagelen, default 100).
func (s *Server) SetTreePageSize(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.treePageSize = n
}

// SetRefPageSize sets the maximum number of entries returned per refs search
// page (0 resets to the request's pagelen, default 100).
func (s *Server) SetRefPageSize(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refPageSize = n
}

// SetOverride installs a request hook evaluated before normal routing on
// api.bitbucket.org and bitbucket.org. If fn returns true, normal routing is
// skipped. Pass nil to clear.
func (s *Server) SetOverride(fn func(host string, w http.ResponseWriter, r *http.Request) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.override = fn
}

// AddHost registers an additional hostname served through Transport() (for
// testing redirects to another host). Every request reaching that host is
// recorded in Requests() with its Host and Authorization header.
func (s *Server) AddHost(host string, handler http.Handler) {
	host = strings.ToLower(strings.TrimSpace(host))
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.recordRequest(host, r)
		handler.ServeHTTP(w, r)
	}))
	s.mu.Lock()
	if old, ok := s.hosts[host]; ok {
		old.Close()
	}
	s.hosts[host] = ts
	s.mu.Unlock()
}

// Requests returns a snapshot of all recorded requests across api.bitbucket.org,
// bitbucket.org, and any hosts added via AddHost.
func (s *Server) Requests() []RecordedRequest {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]RecordedRequest, len(s.requests))
	copy(out, s.requests)
	return out
}

// ResetRequests clears the recorded request log.
func (s *Server) ResetRequests() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = nil
}

// Transport returns an http.RoundTripper that routes https://api.bitbucket.org,
// https://bitbucket.org, and any host added via AddHost to the in-memory
// httptest servers while preserving the original Host header.
func (s *Server) Transport() http.RoundTripper {
	return &impersonatingTransport{server: s}
}

// Doer returns an *scmfetch.GuardedHTTPDoer backed by Transport() with
// RequireHTTPS=true and AllowedHosts set to ["api.bitbucket.org", "bitbucket.org", extraAllowedHosts...].
func (s *Server) Doer(extraAllowedHosts ...string) scmfetch.Doer {
	allowed := append([]string{"api.bitbucket.org", "bitbucket.org"}, extraAllowedHosts...)
	d := scmfetch.NewGuardedHTTPDoer(s.Transport(), allowed, 3)
	d.RequireHTTPS = true
	return d
}

type impersonatingTransport struct {
	server *Server
}

func (t *impersonatingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	origHost := strings.ToLower(req.URL.Hostname())
	var target *httptest.Server
	switch origHost {
	case "api.bitbucket.org":
		target = t.server.apiSrv
	case "bitbucket.org":
		target = t.server.webSrv
	default:
		t.server.mu.RLock()
		target = t.server.hosts[origHost]
		t.server.mu.RUnlock()
	}
	if target == nil {
		return nil, fmt.Errorf("bitbucketfake: unexpected host %q", origHost)
	}
	targetURL, err := url.Parse(target.URL)
	if err != nil {
		return nil, err
	}
	cloned := req.Clone(req.Context())
	cloned.URL.Scheme = targetURL.Scheme
	cloned.URL.Host = targetURL.Host
	cloned.Host = origHost
	return target.Client().Transport.RoundTrip(cloned)
}

func (s *Server) recordRequest(host string, r *http.Request) {
	if host == "" {
		host = r.Host
	}
	s.mu.Lock()
	s.requests = append(s.requests, RecordedRequest{
		Host:          strings.ToLower(host),
		Method:        r.Method,
		Path:          r.URL.EscapedPath(),
		RawQuery:      r.URL.RawQuery,
		Authorization: r.Header.Get("Authorization"),
	})
	s.mu.Unlock()
}

func (s *Server) serveAPI(w http.ResponseWriter, r *http.Request) {
	s.recordRequest("api.bitbucket.org", r)

	s.mu.RLock()
	ov := s.override
	s.mu.RUnlock()
	if ov != nil && ov("api.bitbucket.org", w, r) {
		return
	}

	const prefix = "/2.0/repositories/"
	escaped := r.URL.EscapedPath()
	if !strings.HasPrefix(escaped, prefix) {
		writeJSONError(w, http.StatusNotFound, "not found")
		return
	}
	rest := strings.TrimPrefix(escaped, prefix)
	parts := strings.Split(rest, "/")
	if len(parts) < 2 {
		writeJSONError(w, http.StatusNotFound, "repository not found")
		return
	}
	ws, err1 := url.PathUnescape(parts[0])
	slug, err2 := url.PathUnescape(parts[1])
	if err1 != nil || err2 != nil || ws == "" || slug == "" {
		writeJSONError(w, http.StatusNotFound, "repository not found")
		return
	}

	s.mu.RLock()
	repo := s.repos[strings.ToLower(ws+"/"+slug)]
	treePageSize := s.treePageSize
	refPageSize := s.refPageSize
	s.mu.RUnlock()

	if repo == nil {
		writeJSONError(w, http.StatusNotFound, "repository not found")
		return
	}
	if status, msg := s.authorize(repo, r.Header.Get("Authorization")); status != 0 {
		writeJSONError(w, status, msg)
		return
	}

	subParts := parts[2:]
	if len(subParts) == 0 || (len(subParts) == 1 && subParts[0] == "") {
		defBranch := repo.DefaultBranch
		if defBranch == "" {
			defBranch = "main"
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"full_name": repo.Workspace + "/" + repo.Slug,
			"mainbranch": map[string]any{
				"type": "branch",
				"name": defBranch,
			},
		})
		return
	}

	switch subParts[0] {
	case "commit":
		// Live Bitbucket Cloud returns 404 for slashed refs on /commit/{ref}
		// (both raw slashes and %2F-encoded slashes).
		if len(subParts) != 2 {
			writeJSONError(w, http.StatusNotFound, "commit not found")
			return
		}
		ref, unescErr := url.PathUnescape(subParts[1])
		if unescErr != nil || ref == "" || strings.Contains(ref, "/") {
			writeJSONError(w, http.StatusNotFound, "commit not found")
			return
		}
		s.handleCommit(w, repo, ref)

	case "refs":
		if len(subParts) != 1 {
			writeJSONError(w, http.StatusNotFound, "not found")
			return
		}
		s.handleRefs(w, r, repo, parts[0], parts[1], refPageSize)

	case "src":
		if len(subParts) < 2 {
			writeJSONError(w, http.StatusNotFound, "src not found")
			return
		}
		sha, unescErr := url.PathUnescape(subParts[1])
		if unescErr != nil || sha == "" {
			writeJSONError(w, http.StatusNotFound, "commit not found")
			return
		}
		var pathSegs []string
		for _, seg := range subParts[2:] {
			if seg == "" {
				continue
			}
			u, err := url.PathUnescape(seg)
			if err != nil {
				writeJSONError(w, http.StatusNotFound, "invalid path")
				return
			}
			pathSegs = append(pathSegs, u)
		}
		s.handleSrc(w, r, repo, parts[0], parts[1], sha, strings.Join(pathSegs, "/"), escaped, treePageSize)

	default:
		writeJSONError(w, http.StatusNotFound, "not found")
	}
}

func (s *Server) serveWeb(w http.ResponseWriter, r *http.Request) {
	s.recordRequest("bitbucket.org", r)

	s.mu.RLock()
	ov := s.override
	s.mu.RUnlock()
	if ov != nil && ov("bitbucket.org", w, r) {
		return
	}

	escaped := strings.TrimPrefix(r.URL.EscapedPath(), "/")
	parts := strings.Split(escaped, "/")
	if len(parts) != 4 || parts[2] != "get" || !strings.HasSuffix(parts[3], ".tar.gz") {
		writeJSONError(w, http.StatusNotFound, "not found")
		return
	}
	ws, err1 := url.PathUnescape(parts[0])
	slug, err2 := url.PathUnescape(parts[1])
	shaPart := strings.TrimSuffix(parts[3], ".tar.gz")
	sha, err3 := url.PathUnescape(shaPart)
	if err1 != nil || err2 != nil || err3 != nil || ws == "" || slug == "" || sha == "" {
		writeJSONError(w, http.StatusNotFound, "not found")
		return
	}

	// Live Bitbucket Cloud rejects any Authorization header on bitbucket.org/get/
	// with 403 ("This API is not accessible by this authentication mechanism").
	if r.Header.Get("Authorization") != "" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("This API is not accessible by this authentication mechanism"))
		return
	}

	s.mu.RLock()
	repo := s.repos[strings.ToLower(ws+"/"+slug)]
	s.mu.RUnlock()
	if repo == nil || repo.Private {
		writeJSONError(w, http.StatusNotFound, "repository not found")
		return
	}
	s.handleArchive(w, repo, sha)
}

func (s *Server) authorize(repo *Repo, authHeader string) (int, string) {
	token := ""
	if authHeader != "" {
		if !strings.HasPrefix(authHeader, "Bearer ") {
			return http.StatusUnauthorized, "unauthorized"
		}
		token = strings.TrimPrefix(authHeader, "Bearer ")
	}

	if token != "" && slices.Contains(repo.ForbiddenTokens, token) {
		return http.StatusForbidden, "forbidden"
	}

	if !repo.Private {
		if token == "" {
			return 0, ""
		}
		if slices.Contains(repo.AcceptedTokens, token) || s.isKnownToken(token) {
			return 0, ""
		}
		return http.StatusUnauthorized, "unauthorized"
	}

	// Private repo: Bitbucket returns 401 for anonymous/unknown token, 403 for
	// valid token lacking repo access.
	if token == "" {
		return http.StatusUnauthorized, "unauthorized"
	}
	if slices.Contains(repo.AcceptedTokens, token) {
		return 0, ""
	}
	if s.isKnownToken(token) {
		return http.StatusForbidden, "forbidden"
	}
	return http.StatusUnauthorized, "unauthorized"
}

func (s *Server) isKnownToken(token string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.knownTokens[token]
	return ok
}

func (s *Server) handleCommit(w http.ResponseWriter, repo *Repo, ref string) {
	if sha, ok := repo.Branches[ref]; ok {
		writeJSON(w, http.StatusOK, map[string]any{"hash": sha})
		return
	}
	if sha, ok := repo.Tags[ref]; ok {
		writeJSON(w, http.StatusOK, map[string]any{"hash": sha})
		return
	}
	if _, ok := repo.Commits[ref]; ok {
		writeJSON(w, http.StatusOK, map[string]any{"hash": ref})
		return
	}
	writeJSONError(w, http.StatusNotFound, "commit not found")
}

func (s *Server) handleRefs(w http.ResponseWriter, r *http.Request, repo *Repo, encWS, encSlug string, overridePageSize int) {
	rawQ := strings.TrimSpace(r.URL.Query().Get("q"))
	terms := parseBitbucketRefQuery(rawQ)

	type refItem struct {
		typ  string
		name string
		sha  string
	}
	var all []refItem
	for name, sha := range repo.Branches {
		if matchRefTerms(name, terms) {
			all = append(all, refItem{typ: "branch", name: name, sha: sha})
		}
	}
	for name, sha := range repo.Tags {
		if matchRefTerms(name, terms) {
			all = append(all, refItem{typ: "tag", name: name, sha: sha})
		}
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].name != all[j].name {
			return all[i].name < all[j].name
		}
		return all[i].typ < all[j].typ
	})

	pageLen := 100
	if rawPL := r.URL.Query().Get("pagelen"); rawPL != "" {
		if n, err := strconv.Atoi(rawPL); err == nil && n > 0 {
			pageLen = n
		}
	}
	if overridePageSize > 0 && overridePageSize < pageLen {
		pageLen = overridePageSize
	}

	page := 1
	if rawP := r.URL.Query().Get("page"); rawP != "" {
		if n, err := strconv.Atoi(rawP); err == nil && n >= 1 {
			page = n
		}
	}
	offset := (page - 1) * pageLen
	if offset > len(all) {
		offset = len(all)
	}
	end := offset + pageLen
	if end > len(all) {
		end = len(all)
	}

	values := make([]map[string]any, 0, end-offset)
	for _, item := range all[offset:end] {
		values = append(values, map[string]any{
			"type":   item.typ,
			"name":   item.name,
			"target": map[string]any{"hash": item.sha},
		})
	}
	resp := map[string]any{
		"pagelen": pageLen,
		"page":    page,
		"values":  values,
	}
	if end < len(all) {
		q := url.Values{}
		if rawQ != "" {
			q.Set("q", rawQ)
		}
		q.Set("pagelen", strconv.Itoa(pageLen))
		q.Set("page", strconv.Itoa(page+1))
		resp["next"] = "https://api.bitbucket.org/2.0/repositories/" + encWS + "/" + encSlug + "/refs?" + q.Encode()
	}
	writeJSON(w, http.StatusOK, resp)
}

type bbqlRefTerm struct {
	op    byte // '=' or '~'
	value string
}

// parseBitbucketRefQuery parses a BBQL OR expression of name="..." or name~"..."
// terms while respecting backslash-escaped quotes inside string literals.
func parseBitbucketRefQuery(q string) []bbqlRefTerm {
	var terms []bbqlRefTerm
	i := 0
	for i < len(q) {
		for i < len(q) && (q[i] == ' ' || q[i] == '\t') {
			i++
		}
		if i >= len(q) {
			break
		}
		if strings.HasPrefix(q[i:], "OR ") || strings.HasPrefix(q[i:], "OR\t") {
			i += 2
			continue
		}
		var op byte
		switch {
		case strings.HasPrefix(q[i:], `name="`):
			op = '='
			i += len(`name="`)
		case strings.HasPrefix(q[i:], `name~"`):
			op = '~'
			i += len(`name~"`)
		default:
			return nil
		}
		var val strings.Builder
		closed := false
		for i < len(q) {
			if q[i] == '\\' && i+1 < len(q) {
				val.WriteByte(q[i+1])
				i += 2
				continue
			}
			if q[i] == '"' {
				i++
				closed = true
				break
			}
			val.WriteByte(q[i])
			i++
		}
		if !closed {
			return nil
		}
		terms = append(terms, bbqlRefTerm{op: op, value: val.String()})
	}
	return terms
}

// matchRefTerms matches a ref name against parsed BBQL terms. For a single
// name="..." query, it intentionally performs a loose substring match so
// callers' own exact-name filtering is exercised rather than masked by the fake;
// multi-term OR queries match exact candidate names (matching live BBQL OR).
func matchRefTerms(name string, terms []bbqlRefTerm) bool {
	if len(terms) == 0 {
		return true
	}
	if len(terms) == 1 && terms[0].op == '=' {
		return strings.Contains(strings.ToLower(name), strings.ToLower(terms[0].value))
	}
	for _, t := range terms {
		if t.op == '=' && name == t.value {
			return true
		}
		if t.op == '~' && strings.Contains(strings.ToLower(name), strings.ToLower(t.value)) {
			return true
		}
	}
	return false
}

func (s *Server) handleSrc(w http.ResponseWriter, r *http.Request, repo *Repo, encWS, encSlug, sha, subPath, escapedPath string, overridePageSize int) {
	commit := s.lookupCommit(repo, sha)
	if commit == nil {
		writeJSONError(w, http.StatusNotFound, "commit not found")
		return
	}

	// If subPath matches an exact file in the commit, return raw file bytes
	// (mirrors live Bitbucket Cloud behavior for both FetchFile and ListTree-on-file).
	if subPath != "" {
		if fe, ok := commit.Files[subPath]; ok {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(fe.Content)
			return
		}
	}

	type entry struct {
		Type       string   `json:"type"`
		Path       string   `json:"path"`
		Size       int64    `json:"size,omitempty"`
		Attributes []string `json:"attributes,omitempty"`
	}

	paths := make([]string, 0, len(commit.Files))
	for p := range commit.Files {
		clean := strings.Trim(p, "/")
		if subPath != "" && !strings.HasPrefix(clean, subPath+"/") {
			continue
		}
		paths = append(paths, clean)
	}
	sort.Strings(paths)

	if subPath != "" && len(paths) == 0 {
		writeJSONError(w, http.StatusNotFound, "path not found")
		return
	}

	all := make([]entry, 0, len(paths))
	for _, p := range paths {
		fe := commit.Files[p]
		sz := int64(len(fe.Content))
		if fe.OverrideSize != nil {
			sz = *fe.OverrideSize
		}
		attrs := slices.Clone(fe.Attributes)
		if attrs == nil {
			attrs = []string{}
		}
		all = append(all, entry{
			Type:       "commit_file",
			Path:       p,
			Size:       sz,
			Attributes: attrs,
		})
	}

	pageLen := 100
	if rawPL := r.URL.Query().Get("pagelen"); rawPL != "" {
		if n, err := strconv.Atoi(rawPL); err == nil && n > 0 {
			pageLen = n
		}
	}
	if overridePageSize > 0 && overridePageSize < pageLen {
		pageLen = overridePageSize
	}

	page := 1
	if rawP := r.URL.Query().Get("page"); rawP != "" {
		if n, err := strconv.Atoi(rawP); err == nil && n >= 1 {
			page = n
		}
	}
	offset := (page - 1) * pageLen
	if offset > len(all) {
		offset = len(all)
	}
	end := offset + pageLen
	if end > len(all) {
		end = len(all)
	}

	resp := map[string]any{
		"pagelen": pageLen,
		"page":    page,
		"values":  all[offset:end],
	}
	if end < len(all) {
		q := url.Values{}
		if md := r.URL.Query().Get("max_depth"); md != "" {
			q.Set("max_depth", md)
		}
		q.Set("pagelen", strconv.Itoa(pageLen))
		q.Set("page", strconv.Itoa(page+1))
		resp["next"] = "https://api.bitbucket.org" + escapedPath + "?" + q.Encode()
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleArchive(w http.ResponseWriter, repo *Repo, sha string) {
	commit := s.lookupCommit(repo, sha)
	if commit == nil {
		writeJSONError(w, http.StatusNotFound, "commit not found")
		return
	}
	if commit.RawArchive != nil {
		w.Header().Set("Content-Type", "application/x-tar-gz")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(commit.RawArchive)
		return
	}

	shaPrefix := commit.SHA
	if len(shaPrefix) > 12 {
		shaPrefix = shaPrefix[:12]
	}
	topDir := repo.Workspace + "-" + repo.Slug + "-" + shaPrefix
	if commit.OverrideTopDir != "" {
		topDir = commit.OverrideTopDir
	}

	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)

	paxSHA := commit.SHA
	if commit.OverridePAXSHA != nil {
		paxSHA = *commit.OverridePAXSHA
	}
	if paxSHA != "" {
		_ = tw.WriteHeader(&tar.Header{
			Name:       "pax_global_header",
			Typeflag:   tar.TypeXGlobalHeader,
			PAXRecords: map[string]string{"comment": paxSHA},
		})
	}

	_ = tw.WriteHeader(&tar.Header{
		Name:     topDir + "/",
		Typeflag: tar.TypeDir,
		Mode:     0o755,
	})

	paths := make([]string, 0, len(commit.Files))
	for p := range commit.Files {
		paths = append(paths, strings.Trim(p, "/"))
	}
	sort.Strings(paths)

	for _, p := range paths {
		fe := commit.Files[p]
		if slices.Contains(fe.Attributes, "subrepository") {
			continue
		}
		if slices.Contains(fe.Attributes, "link") {
			_ = tw.WriteHeader(&tar.Header{
				Name:     topDir + "/" + p,
				Typeflag: tar.TypeSymlink,
				Linkname: fe.Linkname,
				Mode:     0o777,
			})
			continue
		}
		body := fe.Content
		if fe.ArchiveContent != nil {
			body = fe.ArchiveContent
		}
		var mode int64 = 0o644
		if slices.Contains(fe.Attributes, "executable") {
			mode = 0o755
		}
		_ = tw.WriteHeader(&tar.Header{
			Name:     topDir + "/" + p,
			Typeflag: tar.TypeReg,
			Mode:     mode,
			Size:     int64(len(body)),
		})
		if len(body) > 0 {
			_, _ = tw.Write(body)
		}
	}

	for _, extra := range commit.ExtraArchiveEntries {
		tf := extra.Typeflag
		if tf == 0 {
			tf = tar.TypeReg
		}
		mode := extra.Mode
		if mode == 0 {
			if tf == tar.TypeDir {
				mode = 0o755
			} else {
				mode = 0o644
			}
		}
		hdr := &tar.Header{
			Name:     extra.Name,
			Typeflag: tf,
			Mode:     mode,
			Size:     int64(len(extra.Body)),
			Linkname: extra.Linkname,
		}
		if tf == tar.TypeDir || tf == tar.TypeSymlink || tf == tar.TypeLink || tf == tar.TypeChar || tf == tar.TypeBlock || tf == tar.TypeFifo {
			hdr.Size = 0
		}
		_ = tw.WriteHeader(hdr)
		if tf == tar.TypeReg && len(extra.Body) > 0 {
			_, _ = tw.Write(extra.Body)
		}
	}

	_ = tw.Close()
	_ = gzw.Close()

	w.Header().Set("Content-Type", "application/x-tar-gz; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

func (s *Server) lookupCommit(repo *Repo, ref string) *Commit {
	if c, ok := repo.Commits[ref]; ok {
		return c
	}
	if sha, ok := repo.Branches[ref]; ok {
		return repo.Commits[sha]
	}
	if sha, ok := repo.Tags[ref]; ok {
		return repo.Commits[sha]
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"message": message}})
}
