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

// Package gitlabfake provides an in-memory httptest fake GitLab REST API v4
// server and impersonating HTTP transport/Doer for unit and Hub tests.
package gitlabfake

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha1" //nolint:gosec // git blob object IDs are SHA-1
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
)

// GitBlobSHA computes the git blob SHA-1 hex digest ("blob <len>\0" + content).
func GitBlobSHA(content []byte) string {
	h := sha1.New() //nolint:gosec // git blob object IDs are SHA-1
	_, _ = fmt.Fprintf(h, "blob %d\x00", len(content))
	_, _ = h.Write(content)
	return hex.EncodeToString(h.Sum(nil))
}

// FileEntry represents one file (or special git entry) in a fake commit.
type FileEntry struct {
	Content         []byte
	Mode            string // default "100644"
	Type            string // default "blob"; "commit" for submodule
	Linkname        string
	OverrideBlobSHA string // if non-empty, returned as tree entry id instead of computed SHA
	ArchiveContent  []byte // if non-nil, written into archive.tar.gz instead of Content
}

// ArchiveEntry injects a raw tar entry into archive.tar.gz for security tests.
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
	OverridePAXSHA      *string // nil = use SHA; empty string = omit PAX header
	RawArchive          []byte  // if non-nil, returned verbatim for archive.tar.gz
}

// Repo represents an in-memory GitLab project (supporting nested groups).
type Repo struct {
	Path            string // e.g. "grp/sub/repo"
	Private         bool
	AcceptedTokens  []string
	ForbiddenTokens []string
	DefaultBranch   string
	Branches        map[string]string // branch name -> commit SHA
	Tags            map[string]string // tag name -> commit SHA
	Commits         map[string]*Commit
}

// NewRepo constructs a public Repo with DefaultBranch "main" and initialized maps.
func NewRepo(repoPath string) *Repo {
	return &Repo{
		Path:          strings.Trim(repoPath, "/"),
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
			Mode:    "100644",
			Type:    "blob",
		}
	}
	if r.Commits == nil {
		r.Commits = make(map[string]*Commit)
	}
	r.Commits[sha] = c
	return c
}

// RecordedRequest records the host, method, path, query, and Authorization
// header of a request received by the fake GitLab or any registered secondary host.
type RecordedRequest struct {
	Host          string
	Method        string
	Path          string
	RawQuery      string
	Authorization string
}

// Server is an in-memory httptest fake GitLab server that can impersonate
// gitlab.com (and optional secondary hosts for redirect testing) via Transport
// or Doer.
type Server struct {
	mu           sync.RWMutex
	repos        map[string]*Repo // lowercased repo path -> *Repo
	knownTokens  map[string]struct{}
	treePageSize int
	override     func(w http.ResponseWriter, r *http.Request) bool
	hosts        map[string]*httptest.Server // lowercased host -> secondary httptest server
	requests     []RecordedRequest

	srv *httptest.Server
}

// New starts a new fake GitLab httptest server. Call Close when done.
func New() *Server {
	s := &Server{
		repos:       make(map[string]*Repo),
		knownTokens: make(map[string]struct{}),
		hosts:       make(map[string]*httptest.Server),
	}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serveGitLab))
	return s
}

// Close shuts down the primary fake server and any registered secondary host servers.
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
	if s.srv != nil {
		s.srv.Close()
	}
}

// URL returns the underlying httptest server URL.
func (s *Server) URL() string { return s.srv.URL }

// AddRepo registers or replaces a repository in the fake server.
func (s *Server) AddRepo(repo *Repo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.repos[strings.ToLower(strings.Trim(repo.Path, "/"))] = repo
}

// AddKnownTokens marks tokens as valid GitLab tokens (so accessing a private
// repo without membership returns 404 rather than 401).
func (s *Server) AddKnownTokens(tokens ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, tok := range tokens {
		s.knownTokens[tok] = struct{}{}
	}
}

// SetTreePageSize sets the maximum number of entries returned per
// repository/tree page (0 resets to the request's per_page, default 100).
func (s *Server) SetTreePageSize(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.treePageSize = n
}

// SetOverride installs a request hook evaluated before normal routing on
// gitlab.com. If fn returns true, normal routing is skipped. Pass nil to clear.
func (s *Server) SetOverride(fn func(w http.ResponseWriter, r *http.Request) bool) {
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

// Requests returns a snapshot of all recorded requests across gitlab.com and
// any hosts added via AddHost.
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

// Transport returns an http.RoundTripper that routes https://gitlab.com (and
// any host added via AddHost) to the in-memory httptest servers while
// preserving the original Host header.
func (s *Server) Transport() http.RoundTripper {
	return &impersonatingTransport{server: s}
}

// Doer returns an *scmfetch.GuardedHTTPDoer backed by Transport() with
// RequireHTTPS=true and AllowedHosts set to ["gitlab.com", extraAllowedHosts...].
func (s *Server) Doer(extraAllowedHosts ...string) scmfetch.Doer {
	allowed := append([]string{"gitlab.com"}, extraAllowedHosts...)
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
	if origHost == "gitlab.com" {
		target = t.server.srv
	} else {
		t.server.mu.RLock()
		target = t.server.hosts[origHost]
		t.server.mu.RUnlock()
	}
	if target == nil {
		return nil, fmt.Errorf("gitlabfake: unexpected host %q", origHost)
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

func (s *Server) serveGitLab(w http.ResponseWriter, r *http.Request) {
	s.recordRequest("gitlab.com", r)

	s.mu.RLock()
	ov := s.override
	s.mu.RUnlock()
	if ov != nil && ov(w, r) {
		return
	}

	const prefix = "/api/v4/projects/"
	escaped := r.URL.EscapedPath()
	if !strings.HasPrefix(escaped, prefix) {
		writeJSONError(w, http.StatusNotFound, "404 Not Found")
		return
	}
	rest := strings.TrimPrefix(escaped, prefix)
	encodedProj, subRoute, hasSub := strings.Cut(rest, "/")
	projPath, err := url.PathUnescape(encodedProj)
	if err != nil || projPath == "" {
		writeJSONError(w, http.StatusNotFound, "404 Project Not Found")
		return
	}

	s.mu.RLock()
	repo := s.repos[strings.ToLower(strings.Trim(projPath, "/"))]
	treePageSize := s.treePageSize
	s.mu.RUnlock()

	if repo == nil {
		writeJSONError(w, http.StatusNotFound, "404 Project Not Found")
		return
	}

	if status, msg := s.authorize(repo, r.Header.Get("Authorization")); status != 0 {
		writeJSONError(w, status, msg)
		return
	}

	if !hasSub || subRoute == "" {
		defBranch := repo.DefaultBranch
		if defBranch == "" {
			defBranch = "main"
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"path_with_namespace": repo.Path,
			"default_branch":      defBranch,
		})
		return
	}

	switch {
	case strings.HasPrefix(subRoute, "repository/commits/"):
		encRef := strings.TrimPrefix(subRoute, "repository/commits/")
		ref, unescErr := url.PathUnescape(encRef)
		if unescErr != nil || ref == "" {
			writeJSONError(w, http.StatusNotFound, "404 Commit Not Found")
			return
		}
		s.handleCommit(w, repo, ref)

	case subRoute == "repository/branches":
		s.handleRefSearch(w, r, repo.Branches)

	case subRoute == "repository/tags":
		s.handleRefSearch(w, r, repo.Tags)

	case subRoute == "repository/tree":
		s.handleTree(w, r, repo, encodedProj, treePageSize)

	case strings.HasPrefix(subRoute, "repository/files/") && strings.HasSuffix(subRoute, "/raw"):
		encFile := strings.TrimSuffix(strings.TrimPrefix(subRoute, "repository/files/"), "/raw")
		filePath, unescErr := url.PathUnescape(encFile)
		if unescErr != nil || filePath == "" {
			writeJSONError(w, http.StatusNotFound, "404 File Not Found")
			return
		}
		s.handleRawFile(w, r, repo, filePath)

	case subRoute == "repository/archive.tar.gz":
		s.handleArchive(w, r, repo)

	default:
		writeJSONError(w, http.StatusNotFound, "404 Not Found")
	}
}

func (s *Server) authorize(repo *Repo, authHeader string) (int, string) {
	token := ""
	if authHeader != "" {
		if !strings.HasPrefix(authHeader, "Bearer ") {
			return http.StatusUnauthorized, "401 Unauthorized"
		}
		token = strings.TrimPrefix(authHeader, "Bearer ")
	}

	if token != "" && slices.Contains(repo.ForbiddenTokens, token) {
		return http.StatusForbidden, "403 Forbidden"
	}

	if !repo.Private {
		if token == "" {
			return 0, ""
		}
		if slices.Contains(repo.AcceptedTokens, token) || s.isKnownToken(token) {
			return 0, ""
		}
		return http.StatusUnauthorized, "401 Unauthorized"
	}

	// Private repo:
	if token == "" {
		// Real GitLab returns 404 for anonymous access to private repos.
		return http.StatusNotFound, "404 Project Not Found"
	}
	if slices.Contains(repo.AcceptedTokens, token) {
		return 0, ""
	}
	if s.isKnownToken(token) {
		// Real GitLab returns 404 for an authenticated user lacking access.
		return http.StatusNotFound, "404 Project Not Found"
	}
	return http.StatusUnauthorized, "401 Unauthorized"
}

func (s *Server) isKnownToken(token string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.knownTokens[token]
	return ok
}

func (s *Server) handleCommit(w http.ResponseWriter, repo *Repo, ref string) {
	if sha, ok := repo.Branches[ref]; ok {
		writeJSON(w, http.StatusOK, map[string]any{"id": sha})
		return
	}
	if sha, ok := repo.Tags[ref]; ok {
		writeJSON(w, http.StatusOK, map[string]any{"id": sha})
		return
	}
	if _, ok := repo.Commits[ref]; ok {
		writeJSON(w, http.StatusOK, map[string]any{"id": ref})
		return
	}
	writeJSONError(w, http.StatusNotFound, "404 Commit Not Found")
}

func (s *Server) handleRefSearch(w http.ResponseWriter, r *http.Request, refs map[string]string) {
	search := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("search")))
	prefixMatch := strings.HasPrefix(search, "^")
	if prefixMatch {
		search = strings.TrimPrefix(search, "^")
	}
	suffixMatch := strings.HasSuffix(search, "$")
	if suffixMatch {
		search = strings.TrimSuffix(search, "$")
	}
	names := make([]string, 0, len(refs))
	for name := range refs {
		lower := strings.ToLower(name)
		var matched bool
		switch {
		case search == "" && !prefixMatch && !suffixMatch:
			matched = true
		case prefixMatch && suffixMatch:
			matched = lower == search
		case prefixMatch:
			matched = strings.HasPrefix(lower, search)
		case suffixMatch:
			matched = strings.HasSuffix(lower, search)
		default:
			matched = strings.Contains(lower, search)
		}
		if matched {
			names = append(names, name)
		}
	}
	sort.Strings(names)

	perPage := 100
	if pp := r.URL.Query().Get("per_page"); pp != "" {
		if v, err := strconv.Atoi(pp); err == nil && v > 0 {
			perPage = v
		}
	}
	page := 1
	if p := r.URL.Query().Get("page"); p != "" {
		if v, err := strconv.Atoi(p); err == nil && v > 0 {
			page = v
		}
	}
	start := (page - 1) * perPage
	if start > len(names) {
		start = len(names)
	}
	end := start + perPage
	if end > len(names) {
		end = len(names)
	}
	if end < len(names) {
		w.Header().Set("X-Next-Page", strconv.Itoa(page+1))
	}

	pageNames := names[start:end]
	out := make([]map[string]any, 0, len(pageNames))
	for _, name := range pageNames {
		out = append(out, map[string]any{
			"name":   name,
			"commit": map[string]any{"id": refs[name]},
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleTree(w http.ResponseWriter, r *http.Request, repo *Repo, encodedProj string, overridePageSize int) {
	ref := r.URL.Query().Get("ref")
	commit := s.lookupCommit(repo, ref)
	if commit == nil {
		writeJSONError(w, http.StatusNotFound, "404 Tree Not Found")
		return
	}
	subPath := strings.Trim(r.URL.Query().Get("path"), "/")

	type entry struct {
		ID   string `json:"id"`
		Name string `json:"name"`
		Type string `json:"type"`
		Path string `json:"path"`
		Mode string `json:"mode"`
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

	all := make([]entry, 0, len(paths))
	for _, p := range paths {
		fe := commit.Files[p]
		typ := fe.Type
		if typ == "" {
			typ = "blob"
		}
		mode := fe.Mode
		if mode == "" {
			mode = "100644"
		}
		id := fe.OverrideBlobSHA
		if id == "" {
			id = GitBlobSHA(fe.Content)
		}
		all = append(all, entry{
			ID:   id,
			Name: path.Base(p),
			Type: typ,
			Path: p,
			Mode: mode,
		})
	}

	perPage := 100
	if rawPP := r.URL.Query().Get("per_page"); rawPP != "" {
		if n, err := strconv.Atoi(rawPP); err == nil && n > 0 {
			perPage = n
		}
	}
	if overridePageSize > 0 && overridePageSize < perPage {
		perPage = overridePageSize
	}

	offset := 0
	if tok := r.URL.Query().Get("page_token"); tok != "" {
		if n, err := strconv.Atoi(tok); err == nil && n >= 0 {
			offset = n
		}
	}
	if offset > len(all) {
		offset = len(all)
	}
	end := offset + perPage
	if end > len(all) {
		end = len(all)
	}
	pageEntries := all[offset:end]

	if end < len(all) {
		q := url.Values{}
		q.Set("ref", ref)
		q.Set("recursive", "true")
		q.Set("pagination", "keyset")
		q.Set("per_page", strconv.Itoa(perPage))
		q.Set("page_token", strconv.Itoa(end))
		if subPath != "" {
			q.Set("path", subPath)
		}
		nextURL := "https://gitlab.com/api/v4/projects/" + encodedProj + "/repository/tree?" + q.Encode()
		w.Header().Set("Link", fmt.Sprintf(`<%s>; rel="next"`, nextURL))
	}

	writeJSON(w, http.StatusOK, pageEntries)
}

func (s *Server) handleRawFile(w http.ResponseWriter, r *http.Request, repo *Repo, filePath string) {
	ref := r.URL.Query().Get("ref")
	commit := s.lookupCommit(repo, ref)
	if commit == nil {
		writeJSONError(w, http.StatusNotFound, "404 Commit Not Found")
		return
	}
	fe, ok := commit.Files[strings.Trim(filePath, "/")]
	if !ok {
		writeJSONError(w, http.StatusNotFound, "404 File Not Found")
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(fe.Content)
}

func (s *Server) handleArchive(w http.ResponseWriter, r *http.Request, repo *Repo) {
	sha := r.URL.Query().Get("sha")
	commit := s.lookupCommit(repo, sha)
	if commit == nil {
		writeJSONError(w, http.StatusNotFound, "404 Commit Not Found")
		return
	}
	if commit.RawArchive != nil {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(commit.RawArchive)
		return
	}

	subPath := strings.Trim(r.URL.Query().Get("path"), "/")
	projName := path.Base(repo.Path)
	topDir := projName + "-" + commit.SHA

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
		clean := strings.Trim(p, "/")
		if subPath != "" && !strings.HasPrefix(clean, subPath+"/") {
			continue
		}
		paths = append(paths, clean)
	}
	sort.Strings(paths)

	for _, p := range paths {
		fe := commit.Files[p]
		if fe.Type == "commit" {
			continue
		}
		if fe.Mode == "120000" {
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
		if fe.Mode == "100755" {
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

	w.Header().Set("Content-Type", "application/octet-stream")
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
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"message": message})
}
