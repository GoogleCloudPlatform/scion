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

// Package adofake provides an in-memory httptest fake Azure DevOps Git REST
// API server and impersonating HTTP transport/Doer for unit and Hub tests.
package adofake

import (
	"archive/zip"
	"bytes"
	"crypto/sha1" //nolint:gosec // git blob object IDs are SHA-1
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/GoogleCloudPlatform/scion/pkg/scm"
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
	Mode            fs.FileMode // 0 = ADO-style DOS/0 mode; set e.g. 0o755 for executable
	Type            string      // default "blob"; "commit" for submodule
	IsSymLink       bool
	IncludeSize     bool   // when true, include "size" in items listing
	OverrideBlobSHA string // if non-empty, returned as objectId instead of computed SHA
	ArchiveContent  []byte // if non-nil, written into zip instead of Content
}

// ZipEntry injects a raw entry into the generated zip for security tests.
type ZipEntry struct {
	Name  string
	Body  []byte
	Mode  fs.FileMode
	Flags uint16
}

// Commit holds the files and archive overrides for one 40-hex commit SHA.
type Commit struct {
	SHA             string
	TreeSHA         string
	Files           map[string]FileEntry
	ExtraZipEntries []ZipEntry
	RawZip          []byte // if non-nil, returned verbatim for items?$format=zip
}

// Repo represents an in-memory Azure DevOps Git repository (org/project/repo).
type Repo struct {
	Org             string
	Project         string
	Name            string
	Private         bool
	AcceptedTokens  []string
	ForbiddenTokens []string
	// SignInOnUnauth, when true, causes unauthenticated/invalid-token requests
	// to a private repo to emit Azure DevOps's observed HTTP 302 redirect to
	// https://spsprodscus1.vssps.visualstudio.com/_signin?... (or HTTP 203 +
	// HTML sign-in page when SignInStatus == http.StatusNonAuthoritativeInfo).
	SignInOnUnauth bool
	SignInStatus   int               // 0 or 302 -> 302 redirect to vssps/_signin; 203 -> direct 203 HTML sign-in
	DefaultBranch  string            // e.g. "main" (serialized as "refs/heads/main")
	Branches       map[string]string // branch name -> commit SHA
	Tags           map[string]string // tag name -> commit SHA
	// AnnotatedTags maps tag name -> [tagObjectID, peeledCommitSHA] for
	// testing peelTags=true.
	AnnotatedTags map[string][2]string
	Commits       map[string]*Commit
}

// NewRepo constructs a public Repo with DefaultBranch "main" and initialized maps.
func NewRepo(org, project, name string) *Repo {
	return &Repo{
		Org:           org,
		Project:       project,
		Name:          name,
		DefaultBranch: "main",
		Branches:      make(map[string]string),
		Tags:          make(map[string]string),
		AnnotatedTags: make(map[string][2]string),
		Commits:       make(map[string]*Commit),
	}
}

// Key returns the lowercased "org/project/name" lookup key.
func (r *Repo) Key() string {
	return strings.ToLower(r.Org + "/" + r.Project + "/" + r.Name)
}

// AddCommit adds a commit with regular files and returns it for further customization.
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
// header of a request received by the fake ADO server or any secondary host.
type RecordedRequest struct {
	Host          string
	Method        string
	Path          string
	RawQuery      string
	Authorization string
}

// Server is an in-memory httptest fake Azure DevOps server that can impersonate
// dev.azure.com (and optional secondary hosts for redirect testing) via
// Transport or Doer.
type Server struct {
	mu          sync.RWMutex
	repos       map[string]*Repo // lowercased "org/project/repo" -> *Repo
	knownTokens map[string]struct{}
	override    func(w http.ResponseWriter, r *http.Request) bool
	hosts       map[string]*httptest.Server
	requests    []RecordedRequest

	srv *httptest.Server
}

// New starts a new fake Azure DevOps httptest server. Call Close when done.
func New() *Server {
	s := &Server{
		repos:       make(map[string]*Repo),
		knownTokens: make(map[string]struct{}),
		hosts:       make(map[string]*httptest.Server),
	}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serveADO))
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
	s.repos[repo.Key()] = repo
}

// AddKnownTokens marks tokens as syntactically valid ADO PATs (so accessing a
// private repo without project membership returns 403/404 rather than 401).
func (s *Server) AddKnownTokens(tokens ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, tok := range tokens {
		s.knownTokens[tok] = struct{}{}
	}
}

// SetOverride installs a request hook evaluated before normal routing on
// dev.azure.com. If fn returns true, normal routing is skipped. Pass nil to clear.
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

// Requests returns a snapshot of all recorded requests across dev.azure.com and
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

// Transport returns an http.RoundTripper that routes https://dev.azure.com (and
// any host added via AddHost) to the in-memory httptest servers while
// preserving the original Host header.
func (s *Server) Transport() http.RoundTripper {
	return &impersonatingTransport{server: s}
}

// Doer returns an *scmfetch.GuardedHTTPDoer backed by Transport() with
// RequireHTTPS=true and AllowedHosts set to ["dev.azure.com", extraAllowedHosts...].
// When extraAllowedHosts is empty, DisableRedirects is set to true to match
// production Azure DevOps transport behavior; passing extraAllowedHosts enables
// redirect following (up to 3 hops) for redirect-handling tests.
func (s *Server) Doer(extraAllowedHosts ...string) scmfetch.Doer {
	allowed := append([]string{"dev.azure.com"}, extraAllowedHosts...)
	d := scmfetch.NewGuardedHTTPDoer(s.Transport(), allowed, 3)
	d.RequireHTTPS = true
	if len(extraAllowedHosts) == 0 {
		d.DisableRedirects = true
	}
	return d
}

type impersonatingTransport struct {
	server *Server
}

func (t *impersonatingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	origHost := strings.ToLower(req.URL.Hostname())
	var target *httptest.Server
	if origHost == "dev.azure.com" {
		target = t.server.srv
	} else {
		t.server.mu.RLock()
		target = t.server.hosts[origHost]
		t.server.mu.RUnlock()
	}
	if target == nil {
		return nil, fmt.Errorf("adofake: unexpected host %q", origHost)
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

func (s *Server) serveADO(w http.ResponseWriter, r *http.Request) {
	s.recordRequest("dev.azure.com", r)

	s.mu.RLock()
	ov := s.override
	s.mu.RUnlock()
	if ov != nil && ov(w, r) {
		return
	}

	// Expected path: /{org}/{project}/_apis/git/repositories/{repo}[/...]
	trimmed := strings.TrimPrefix(r.URL.Path, "/")
	parts := strings.Split(trimmed, "/")
	if len(parts) < 6 || parts[2] != "_apis" || parts[3] != "git" || parts[4] != "repositories" {
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "not found"})
		return
	}
	org, project, repoName := parts[0], parts[1], parts[5]
	rest := ""
	if len(parts) > 6 {
		rest = "/" + strings.Join(parts[6:], "/")
	}

	key := strings.ToLower(org + "/" + project + "/" + repoName)
	s.mu.RLock()
	repo := s.repos[key]
	s.mu.RUnlock()

	if repo == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "TF401019: repository not found"})
		return
	}

	if !s.authorize(w, r, repo) {
		return
	}

	switch {
	case rest == "":
		s.serveRepoMeta(w, repo)
	case rest == "/refs":
		s.serveRefs(w, r, repo)
	case strings.HasPrefix(rest, "/commits/"):
		sha := strings.TrimPrefix(rest, "/commits/")
		s.serveCommit(w, repo, sha)
	case rest == "/items":
		if strings.EqualFold(r.URL.Query().Get("$format"), "zip") {
			s.serveZip(w, r, repo)
			return
		}
		if strings.EqualFold(r.URL.Query().Get("$format"), "octetstream") {
			s.serveItemRaw(w, r, repo)
			return
		}
		s.serveItems(w, r, repo)
	case strings.HasPrefix(rest, "/blobs/"):
		objID := strings.TrimPrefix(rest, "/blobs/")
		s.serveBlob(w, repo, objID)
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "unknown endpoint"})
	}
}

func writeADOSignInResponse(w http.ResponseWriter, r *http.Request, status int) {
	if status == http.StatusNonAuthoritativeInfo {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusNonAuthoritativeInfo)
		_, _ = w.Write([]byte("<!DOCTYPE html><html><head><title>Azure DevOps Services | Sign In</title></head><body>Sign in</body></html>"))
		return
	}
	loc := "https://spsprodscus1.vssps.visualstudio.com/_signin?realm=dev.azure.com&reply_to=" + url.QueryEscape("https://dev.azure.com"+r.URL.RequestURI())
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Location", loc)
	w.WriteHeader(http.StatusFound)
	_, _ = w.Write([]byte("<html><head><title>Object moved</title></head><body><h2>Object moved to <a href=\"" + loc + "\">here</a>.</h2></body></html>"))
}

func (s *Server) authorize(w http.ResponseWriter, r *http.Request, repo *Repo) bool {
	auth := r.Header.Get("Authorization")
	if auth == "" {
		if !repo.Private {
			return true
		}
		if repo.SignInOnUnauth {
			writeADOSignInResponse(w, r, repo.SignInStatus)
			return false
		}
		writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "TF400813: authentication required"})
		return false
	}

	// Verify Basic ":<PAT>" format matching scm.AzureDevOps.APIAuth.
	var matchedToken string
	for _, tok := range repo.AcceptedTokens {
		if auth == scm.AzureDevOps.APIAuth(tok) {
			matchedToken = tok
			break
		}
	}
	if matchedToken != "" {
		return true
	}
	for _, tok := range repo.ForbiddenTokens {
		if auth == scm.AzureDevOps.APIAuth(tok) {
			writeJSON(w, http.StatusForbidden, map[string]string{"message": "TF401027: access denied"})
			return false
		}
	}

	s.mu.RLock()
	known := false
	for tok := range s.knownTokens {
		if auth == scm.AzureDevOps.APIAuth(tok) {
			known = true
			break
		}
	}
	s.mu.RUnlock()

	if known {
		if !repo.Private {
			return true
		}
		writeJSON(w, http.StatusForbidden, map[string]string{"message": "TF401027: access denied"})
		return false
	}

	if repo.SignInOnUnauth {
		writeADOSignInResponse(w, r, repo.SignInStatus)
		return false
	}
	writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "TF400813: invalid PAT"})
	return false
}

func (s *Server) serveRepoMeta(w http.ResponseWriter, repo *Repo) {
	defBranch := repo.DefaultBranch
	if defBranch != "" && !strings.HasPrefix(defBranch, "refs/heads/") {
		defBranch = "refs/heads/" + defBranch
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name":          repo.Name,
		"defaultBranch": defBranch,
	})
}

func (s *Server) serveRefs(w http.ResponseWriter, r *http.Request, repo *Repo) {
	filter := r.URL.Query().Get("filter")
	peelTags := strings.EqualFold(r.URL.Query().Get("peelTags"), "true")

	type refObj struct {
		Name           string `json:"name"`
		ObjectID       string `json:"objectId"`
		PeeledObjectID string `json:"peeledObjectId,omitempty"`
	}
	var out []refObj

	branchNames := make([]string, 0, len(repo.Branches))
	for name := range repo.Branches {
		branchNames = append(branchNames, name)
	}
	sort.Strings(branchNames)
	for _, name := range branchNames {
		full := "heads/" + name
		if filter == "" || strings.HasPrefix(full, filter) {
			out = append(out, refObj{
				Name:     "refs/" + full,
				ObjectID: repo.Branches[name],
			})
		}
	}

	tagNames := make([]string, 0, len(repo.Tags))
	for name := range repo.Tags {
		tagNames = append(tagNames, name)
	}
	sort.Strings(tagNames)
	for _, name := range tagNames {
		full := "tags/" + name
		if filter == "" || strings.HasPrefix(full, filter) {
			out = append(out, refObj{
				Name:     "refs/" + full,
				ObjectID: repo.Tags[name],
			})
		}
	}

	annNames := make([]string, 0, len(repo.AnnotatedTags))
	for name := range repo.AnnotatedTags {
		annNames = append(annNames, name)
	}
	sort.Strings(annNames)
	for _, name := range annNames {
		full := "tags/" + name
		if filter == "" || strings.HasPrefix(full, filter) {
			pair := repo.AnnotatedTags[name]
			obj := refObj{
				Name:     "refs/" + full,
				ObjectID: pair[0],
			}
			if peelTags {
				obj.PeeledObjectID = pair[1]
			}
			out = append(out, obj)
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"count": len(out),
		"value": out,
	})
}

func (s *Server) serveCommit(w http.ResponseWriter, repo *Repo, sha string) {
	c := repo.Commits[strings.ToLower(sha)]
	if c == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "commit not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"commitId": c.SHA,
		"treeId":   c.TreeSHA,
	})
}

func (s *Server) serveItems(w http.ResponseWriter, r *http.Request, repo *Repo) {
	sha := strings.ToLower(r.URL.Query().Get("versionDescriptor.version"))
	c := repo.Commits[sha]
	if c == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "commit not found"})
		return
	}
	scopePath := strings.Trim(r.URL.Query().Get("scopePath"), "/")

	type itemObj struct {
		ObjectID      string `json:"objectId"`
		GitObjectType string `json:"gitObjectType"`
		CommitID      string `json:"commitId"`
		Path          string `json:"path"`
		IsFolder      bool   `json:"isFolder,omitempty"`
		IsSymLink     bool   `json:"isSymLink,omitempty"`
		Size          *int64 `json:"size,omitempty"`
	}

	paths := make([]string, 0, len(c.Files))
	for p := range c.Files {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	var out []itemObj
	dirsSeen := make(map[string]struct{})
	matched := false
	for _, p := range paths {
		if scopePath != "" && p != scopePath && !strings.HasPrefix(p, scopePath+"/") {
			continue
		}
		matched = true
		fe := c.Files[p]
		// Ensure parent folder entries exist.
		dir := path.Dir(p)
		for dir != "." && dir != "" {
			if scopePath == "" || dir == scopePath || strings.HasPrefix(dir, scopePath+"/") {
				if _, ok := dirsSeen[dir]; !ok {
					dirsSeen[dir] = struct{}{}
					out = append(out, itemObj{
						ObjectID:      c.TreeSHA,
						GitObjectType: "tree",
						CommitID:      c.SHA,
						Path:          "/" + dir,
						IsFolder:      true,
					})
				}
			}
			next := path.Dir(dir)
			if next == dir {
				break
			}
			dir = next
		}

		objType := fe.Type
		if objType == "" {
			objType = "blob"
		}
		objID := fe.OverrideBlobSHA
		if objID == "" {
			objID = GitBlobSHA(fe.Content)
		}
		var sz *int64
		if fe.IncludeSize {
			n := int64(len(fe.Content))
			sz = &n
		}
		out = append(out, itemObj{
			ObjectID:      objID,
			GitObjectType: objType,
			CommitID:      c.SHA,
			Path:          "/" + p,
			IsSymLink:     fe.IsSymLink,
			Size:          sz,
		})
	}

	if scopePath == "" {
		rootItem := itemObj{
			ObjectID:      c.TreeSHA,
			GitObjectType: "tree",
			CommitID:      c.SHA,
			Path:          "/",
			IsFolder:      true,
		}
		out = append([]itemObj{rootItem}, out...)
	} else if !matched {
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "item not found"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"count": len(out),
		"value": out,
	})
}

func (s *Server) serveBlob(w http.ResponseWriter, repo *Repo, objID string) {
	want := strings.ToLower(strings.TrimSpace(objID))
	for _, c := range repo.Commits {
		for _, fe := range c.Files {
			id := fe.OverrideBlobSHA
			if id == "" {
				id = GitBlobSHA(fe.Content)
			}
			if strings.EqualFold(id, want) {
				w.Header().Set("Content-Type", "application/octet-stream; api-version=7.1")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(fe.Content)
				return
			}
		}
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"message": "blob not found"})
}

func (s *Server) serveItemRaw(w http.ResponseWriter, r *http.Request, repo *Repo) {
	sha := strings.ToLower(r.URL.Query().Get("versionDescriptor.version"))
	c := repo.Commits[sha]
	if c == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "commit not found"})
		return
	}
	p := strings.Trim(r.URL.Query().Get("path"), "/")
	fe, ok := c.Files[p]
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "item not found"})
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream; api-version=7.1")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(fe.Content)
}

func (s *Server) serveZip(w http.ResponseWriter, r *http.Request, repo *Repo) {
	sha := strings.ToLower(r.URL.Query().Get("versionDescriptor.version"))
	c := repo.Commits[sha]
	if c == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "commit not found"})
		return
	}
	if c.RawZip != nil {
		w.Header().Set("Content-Type", "application/octet-stream; api-version=7.1")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(c.RawZip)
		return
	}

	scopePath := strings.Trim(r.URL.Query().Get("scopePath"), "/")

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	paths := make([]string, 0, len(c.Files))
	for p := range c.Files {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	scopePrefix := ""
	if scopePath != "" {
		// Match live Azure DevOps: subfolder zips wrap entries under path.Base(scopePath)+"/"
		// while root zips (scopePath=="/") are flat.
		scopePrefix = path.Base(scopePath) + "/"
	}

	for _, p := range paths {
		fe := c.Files[p]
		if fe.Type == "commit" {
			continue
		}
		var zipPath string
		if scopePath != "" {
			if !strings.HasPrefix(p, scopePath+"/") {
				continue
			}
			zipPath = scopePrefix + strings.TrimPrefix(p, scopePath+"/")
		} else {
			zipPath = p
		}
		hdr := &zip.FileHeader{
			Name:   zipPath,
			Method: zip.Deflate,
		}
		// Live Azure DevOps zips set external_attr to 0 (no Unix symlink or
		// mode bits), so symlinks arrive as regular files containing the link
		// target. Only set Mode when explicitly requested on non-symlink entries.
		if !fe.IsSymLink && fe.Mode != 0 {
			hdr.SetMode(fe.Mode)
		}
		ew, err := zw.CreateHeader(hdr)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"message": err.Error()})
			return
		}
		body := fe.Content
		if fe.ArchiveContent != nil {
			body = fe.ArchiveContent
		}
		if len(body) > 0 {
			_, _ = ew.Write(body)
		}
	}

	for _, extra := range c.ExtraZipEntries {
		hdr := &zip.FileHeader{
			Name:   extra.Name,
			Method: zip.Deflate,
		}
		if extra.Mode != 0 {
			hdr.SetMode(extra.Mode)
		}
		hdr.Flags |= extra.Flags
		ew, err := zw.CreateHeader(hdr)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"message": err.Error()})
			return
		}
		if len(extra.Body) > 0 {
			_, _ = ew.Write(extra.Body)
		}
	}

	_ = zw.Close()
	w.Header().Set("Content-Type", "application/octet-stream; api-version=7.1")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8; api-version=7.1")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// Keep slices import used for parity helpers if callers check token lists.
var _ = slices.Contains[[]string, string]
