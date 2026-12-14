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

package hubclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestArtifactWrite_AuthErrorClosesFile(t *testing.T) {
	for _, operation := range []string{"Publish", "UploadFile"} {
		t.Run(operation, func(t *testing.T) {
			file, err := os.CreateTemp(t.TempDir(), "artifact-body-*")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = file.Close() })
			if _, err := file.WriteString("payload"); err != nil {
				t.Fatal(err)
			}
			if _, err := file.Seek(0, io.SeekStart); err != nil {
				t.Fatal(err)
			}
			rt := &countingErrorRoundTripper{err: errors.New("unexpected transport call")}
			client, err := New("https://hub.invalid", WithHMACAuth("", nil), WithRetry(3, 0),
				WithHTTPClient(&http.Client{Transport: rt}))
			if err != nil {
				t.Fatal(err)
			}
			if operation == "Publish" {
				_, err = client.Artifacts().Publish(t.Context(), &PublishArtifactRequest{
					Name: "notes.txt", Content: file, Size: 7,
				})
			} else {
				err = client.Artifacts().UploadFile(t.Context(), "artifact-1", 1, "notes.txt", file, 7, "")
			}
			if err == nil || !strings.Contains(err.Error(), "HMAC auth requires brokerID and secretKey") {
				t.Fatalf("error = %v; want HMAC validation error", err)
			}
			if calls := atomic.LoadInt32(&rt.calls); calls != 0 {
				t.Errorf("transport calls = %d; want 0", calls)
			}
			if _, err := file.Read(make([]byte, 1)); !errors.Is(err, os.ErrClosed) {
				t.Errorf("reading artifact file after auth failure: %v; want os.ErrClosed", err)
			}
		})
	}
}

func TestArtifactPublish(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/artifacts" {
			t.Errorf("request %s %s", r.Method, r.URL.Path)
		}
		q := r.URL.Query()
		if q.Get("name") != "design notes.md" || q.Get("title") != "Design" || q.Get("scope") != "p1" {
			t.Errorf("query %v", q)
		}
		if r.Header.Get("X-Scion-Agent-Token") != "tok" {
			t.Errorf("agent token not sent")
		}
		if r.Header.Get("X-Content-SHA256") != "abc" || r.Header.Get("Content-Type") != "text/markdown" {
			t.Errorf("headers %v", r.Header)
		}
		if r.ContentLength != 5 {
			t.Errorf("Content-Length %d", r.ContentLength)
		}
		body, _ := io.ReadAll(r.Body)
		if string(body) != "hello" {
			t.Errorf("body %q", body)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError) // must not be retried
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": "internal", "message": "boom"}})
	}))
	defer srv.Close()

	c, err := New(srv.URL, WithAgentToken("tok"), WithRetry(3, 0))
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Artifacts().Publish(context.Background(), &PublishArtifactRequest{
		Name: "design notes.md", Title: "Design", Scope: "p1", Content: strings.NewReader("hello"),
		Size: 5, SHA256: "abc", ContentType: "text/markdown",
	})
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("err = %v, want the hub error", err)
	}
	if calls.Load() != 1 {
		t.Errorf("publish sent %d times, want exactly once", calls.Load())
	}
}

func TestArtifactGetAndOpenFileStreamed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.EscapedPath() {
		case "/api/v1/artifacts/id-1":
			_ = json.NewEncoder(w).Encode(ArtifactResponse{Artifact: Artifact{ID: "id-1", Title: "T"},
				Version: &ArtifactVersion{Seq: 1, EntryPath: "a b.md", Files: []ArtifactFile{{Path: "a b.md"}}}})
		case "/api/v1/artifacts/id-1/files/a%20b.md":
			_, _ = io.WriteString(w, "current")
		case "/api/v1/artifacts/id-1/versions/2/files/dir/a%20b.md":
			_, _ = io.WriteString(w, "v2")
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"code":"not_found","message":"not found"}}`)
		}
	}))
	defer srv.Close()
	c, _ := New(srv.URL)
	ctx := context.Background()

	got, err := c.Artifacts().Get(ctx, "id-1")
	if err != nil || got.Artifact.Title != "T" || got.Version.EntryPath != "a b.md" {
		t.Fatalf("Get = %+v, %v", got, err)
	}
	for _, tc := range []struct {
		seq  int
		path string
		want string
	}{{0, "a b.md", "current"}, {2, "dir/a b.md", "v2"}} {
		rc, err := c.Artifacts().OpenFile(ctx, "id-1", tc.seq, tc.path)
		if err != nil {
			t.Fatalf("OpenFile(%d, %q): %v", tc.seq, tc.path, err)
		}
		b, _ := io.ReadAll(rc)
		_ = rc.Close()
		if string(b) != tc.want {
			t.Errorf("OpenFile(%d, %q) = %q, want %q", tc.seq, tc.path, b, tc.want)
		}
	}
	if _, err := c.Artifacts().OpenFile(ctx, "id-2", 0, "x"); err == nil {
		t.Error("OpenFile of a missing artifact succeeded")
	}
}

// TestArtifactOpenFileRedirectDropsCredentials checks that the signed
// object-store URL is fetched without the hub token.
func TestArtifactOpenFileRedirectDropsCredentials(t *testing.T) {
	object := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, h := range []string{"X-Scion-Agent-Token", "Authorization", "Cookie"} {
			if r.Header.Get(h) != "" {
				t.Errorf("object store received %s", h)
			}
		}
		if r.URL.Query().Get("sig") != "s" {
			t.Errorf("signed query lost: %s", r.URL.RawQuery)
		}
		_, _ = io.WriteString(w, "object bytes")
	}))
	defer object.Close()
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Scion-Agent-Token") != "tok" {
			t.Errorf("hub did not receive the agent token")
		}
		http.Redirect(w, r, object.URL+"/blob?sig=s", http.StatusFound)
	}))
	defer hub.Close()

	c, _ := New(hub.URL, WithAgentToken("tok"))
	rc, err := c.Artifacts().OpenFile(context.Background(), "id-1", 0, "a.png")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	b, _ := io.ReadAll(rc)
	if string(b) != "object bytes" {
		t.Errorf("body %q", b)
	}
}

// TestArtifactOpenFile_RedirectHTTPSOnly checks that an object-store redirect
// is followed only over https, unless the hub itself is reached over plain http
// (a local development hub), matching fetchRedirect's contract.
func TestArtifactOpenFile_RedirectHTTPSOnly(t *testing.T) {
	objects := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("object bytes"))
	}))
	defer objects.Close()

	// HTTPS hub redirecting to plain http object store:
	httpsHub := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, objects.URL+"/blob", http.StatusFound)
	}))
	defer httpsHub.Close()

	c, err := New(httpsHub.URL, WithHTTPClient(httpsHub.Client()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Artifacts().OpenFile(context.Background(), "id-1", 0, "a.png"); !errors.Is(err, errArtifactRedirect) {
		t.Fatalf("https hub following plain http redirect: got err %v, want errArtifactRedirect", err)
	}

	// Plain http hub redirecting to plain http object store (dev):
	httpHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, objects.URL+"/blob", http.StatusFound)
	}))
	defer httpHub.Close()

	c2, err := New(httpHub.URL)
	if err != nil {
		t.Fatal(err)
	}
	rc, err := c2.Artifacts().OpenFile(context.Background(), "id-1", 0, "a.png")
	if err != nil {
		t.Fatalf("plain http hub failed to follow plain http redirect: %v", err)
	}
	_ = rc.Close()

	// Other schemes (e.g. ftp) are refused:
	ftpHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "ftp://objects.example.com/blob", http.StatusFound)
	}))
	defer ftpHub.Close()

	c3, _ := New(ftpHub.URL)
	if _, err := c3.Artifacts().OpenFile(context.Background(), "id-1", 0, "a.png"); !errors.Is(err, errArtifactRedirect) {
		t.Fatalf("ftp redirect: got err %v, want errArtifactRedirect", err)
	}
}

// TestArtifactOpenFile_NoSubsequentRedirect checks that the object-store client
// does not follow further redirects from the object store.
func TestArtifactOpenFile_NoSubsequentRedirect(t *testing.T) {
	third := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("third party server should not be requested")
		_, _ = w.Write([]byte("third bytes"))
	}))
	defer third.Close()

	object := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, third.URL+"/blob", http.StatusFound)
	}))
	defer object.Close()

	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, object.URL+"/blob", http.StatusFound)
	}))
	defer hub.Close()

	c, _ := New(hub.URL)
	if _, err := c.Artifacts().OpenFile(context.Background(), "id-1", 0, "a.png"); err == nil || !strings.Contains(err.Error(), "unexpected status") {
		t.Fatalf("object store redirect followed: got %v, want unexpected status error", err)
	}
}

// TestArtifactOpenFile_CustomClient_NoSubsequentRedirect checks that when a custom
// objectClient is configured on artifactService, it also enforces the redirect policy
// and does not follow subsequent redirects.
func TestArtifactOpenFile_CustomClient_NoSubsequentRedirect(t *testing.T) {
	third := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("third party server should not be requested")
		_, _ = w.Write([]byte("third bytes"))
	}))
	defer third.Close()

	object := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, third.URL+"/blob", http.StatusFound)
	}))
	defer object.Close()

	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, object.URL+"/blob", http.StatusFound)
	}))
	defer hub.Close()

	c, _ := New(hub.URL)
	svc := &artifactService{
		c:            c.(*client),
		objectClient: &http.Client{},
	}
	if _, err := svc.OpenFile(context.Background(), "id-1", 0, "a.png"); err == nil || !strings.Contains(err.Error(), "unexpected status") {
		t.Fatalf("object store redirect followed with custom client: got %v, want unexpected status error", err)
	}
}

func TestArtifactList(t *testing.T) {
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/artifacts" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		queries = append(queries, r.URL.Query().Encode())
		_, _ = io.WriteString(w, `{"artifacts":[{"id":"id-1","title":"T","ownerKind":"agent","reviewOnLatest":true}],"nextCursor":"c1.next"}`)
	}))
	defer srv.Close()
	c, _ := New(srv.URL)
	ctx := context.Background()

	got, err := c.Artifacts().List(ctx, nil)
	if err != nil || len(got.Artifacts) != 1 || got.Artifacts[0].ID != "id-1" || !got.Artifacts[0].ReviewOnLatest || got.NextCursor != "c1.next" {
		t.Fatalf("List = %+v, %v", got, err)
	}
	if _, err := c.Artifacts().List(ctx, &ListArtifactsOptions{Query: "a b", ReviewOnLatest: true, OwnedOnly: true, Limit: 10, Cursor: "c1.x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Artifacts().List(ctx, &ListArtifactsOptions{Owner: "agent:agent-1"}); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"mine=1",
		"cursor=c1.x&limit=10&mine=1&owner=me&q=a+b&review_on_latest=1",
		"mine=1&owner=agent%3Aagent-1",
	}
	if len(queries) != len(want) || queries[0] != want[0] || queries[1] != want[1] || queries[2] != want[2] {
		t.Errorf("queries = %q, want %q", queries, want)
	}
}

// TestArtifactLongCallsIgnoreClientTimeout: publishing, uploading,
// finalizing and reading file bytes are bounded by the caller's context,
// not by the client's whole-exchange timeout, which still applies to
// metadata calls.
func TestArtifactLongCallsIgnoreClientTimeout(t *testing.T) {
	const slow = 300 * time.Millisecond
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(slow)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPut:
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/finalize"), r.URL.Query().Has("name"):
			_, _ = io.WriteString(w, `{"artifact":{"id":"a"},"version":{"seq":1}}`)
		case r.Method == http.MethodPost:
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"artifact":{"id":"a"},"version":{"seq":1},"upload":{"required":[]}}`)
		case strings.Contains(r.URL.Path, "/files/"):
			_, _ = io.WriteString(w, "bytes")
		default:
			_, _ = io.WriteString(w, `{"artifact":{"id":"a"}}`)
		}
	}))
	t.Cleanup(srv.Close)
	c, err := New(srv.URL, WithTimeout(slow/3))
	if err != nil {
		t.Fatal(err)
	}
	svc := c.Artifacts()
	ctx := context.Background()
	if _, err := svc.Publish(ctx, &PublishArtifactRequest{Name: "a.md", Content: strings.NewReader("x"), Size: 1}); err != nil {
		t.Errorf("Publish: %v", err)
	}
	if _, err := svc.CreateVersion(ctx, "", &CreateVersionRequest{Entry: "a.md"}); err != nil {
		t.Errorf("CreateVersion: %v", err)
	}
	if err := svc.UploadFile(ctx, "a", 1, "a.md", strings.NewReader("x"), 1, ""); err != nil {
		t.Errorf("UploadFile: %v", err)
	}
	if _, err := svc.FinalizeVersion(ctx, "a", 1); err != nil {
		t.Errorf("FinalizeVersion: %v", err)
	}
	rc, err := svc.OpenFile(ctx, "a", 1, "a.md")
	if err != nil {
		t.Errorf("OpenFile: %v", err)
	} else {
		_ = rc.Close()
	}
	if _, err := svc.Get(ctx, "a"); err == nil {
		t.Errorf("Get: a metadata call must keep the client timeout")
	}
	// The caller's context still bounds the long calls.
	short, cancel := context.WithTimeout(ctx, slow/3)
	defer cancel()
	if _, err := svc.FinalizeVersion(short, "a", 1); err == nil {
		t.Errorf("FinalizeVersion ignored the context deadline")
	}
}

func TestArtifactListVersionsPages(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("before") {
		case "":
			_, _ = io.WriteString(w, `{"versions":[{"seq":3},{"seq":2}],"nextBefore":2}`)
		case "2":
			_, _ = io.WriteString(w, `{"versions":[{"seq":1}]}`)
		default:
			t.Errorf("unexpected page %q", r.URL.RawQuery)
		}
	}))
	t.Cleanup(srv.Close)
	c, err := New(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	vs, err := c.Artifacts().ListVersions(context.Background(), "a")
	if err != nil || len(vs) != 3 || vs[2].Seq != 1 {
		t.Errorf("ListVersions = %+v, %v", vs, err)
	}
}

// TestArtifactListScopeShared: Scope and Shared map to the hub's scope and
// shared query parameters (ptone/scion#4579), and the list rows carry the
// access the hub reports.
func TestArtifactListScopeShared(t *testing.T) {
	var query string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.Query().Encode()
		_, _ = io.WriteString(w, `{"artifacts":[{"id":"id-1","access":"shared","sharedWithScope":true}]}`)
	}))
	defer srv.Close()
	c, _ := New(srv.URL)
	got, err := c.Artifacts().List(context.Background(), &ListArtifactsOptions{Scope: "proj-1", Shared: true})
	if err != nil {
		t.Fatal(err)
	}
	if query != "mine=1&scope=proj-1&shared=1" {
		t.Errorf("query = %q", query)
	}
	if len(got.Artifacts) != 1 || got.Artifacts[0].Access != "shared" || !got.Artifacts[0].SharedWithScope {
		t.Errorf("rows = %+v", got.Artifacts)
	}
}

// TestArtifactMintView: MintView posts to the version's view route once
// and decodes the capability path and expiry (ptone/scion#4572).
func TestArtifactMintView(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/artifacts/id-1/versions/3/view" {
			t.Errorf("request %s %s", r.Method, r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"url":"/api/v1/artifacts/view/cap/index.html","expiresAt":"2026-10-13T07:00:00Z","remoteImages":true}`)
	}))
	defer srv.Close()
	c, _ := New(srv.URL)
	v, err := c.Artifacts().MintView(context.Background(), "id-1", 3)
	if err != nil {
		t.Fatal(err)
	}
	if v.URL != "/api/v1/artifacts/view/cap/index.html" || !v.RemoteImages || v.ExpiresAt.IsZero() || calls.Load() != 1 {
		t.Errorf("view = %+v, calls %d", v, calls.Load())
	}
}

// TestArtifactGrantCalls: ListGrants, PutGrant and DeleteGrant use the
// grants routes with the hub's request and response shapes
// (ptone/scion#4579).
func TestArtifactGrantCalls(t *testing.T) {
	var seen []string
	var putBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/artifacts/id-1/grants":
			_, _ = io.WriteString(w, `{"grants":[{"id":"g1","subjectKind":"scope","subjectRef":"proj-1","permission":"read","home":true}],"crossProjectSharing":true}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/artifacts/id-1/grants":
			_ = json.NewDecoder(r.Body).Decode(&putBody)
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"grant":{"id":"g2","subjectKind":"principal","subjectRef":"user:u1","permission":"write"}}`)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/artifacts/id-1/grants/g 2":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c, _ := New(srv.URL)
	ctx := context.Background()
	list, err := c.Artifacts().ListGrants(ctx, "id-1")
	if err != nil || len(list.Grants) != 1 || !list.Grants[0].Home || list.Grants[0].SubjectKind != "scope" || !list.CrossProjectSharing {
		t.Fatalf("ListGrants = %+v, %v", list, err)
	}
	res, err := c.Artifacts().PutGrant(ctx, "id-1", &ArtifactGrantRequest{SubjectKind: "principal", SubjectRef: "user:u1", Permission: "write"})
	if err != nil || res.Grant.ID != "g2" || res.Grant.Permission != "write" || res.Notified || res.NotifySkipped != "" {
		t.Fatalf("PutGrant = %+v, %v", res, err)
	}
	if _, ok := putBody["notify"]; ok {
		t.Errorf("put body without notify sends the key: %v", putBody)
	}
	if putBody["subjectKind"] != "principal" || putBody["subjectRef"] != "user:u1" || putBody["permission"] != "write" {
		t.Errorf("put body = %v", putBody)
	}
	if err := c.Artifacts().DeleteGrant(ctx, "id-1", "g 2"); err != nil {
		t.Fatal(err)
	}
	want := []string{"GET /api/v1/artifacts/id-1/grants", "POST /api/v1/artifacts/id-1/grants", "DELETE /api/v1/artifacts/id-1/grants/g 2"}
	if strings.Join(seen, "|") != strings.Join(want, "|") {
		t.Errorf("requests = %q", seen)
	}
}

// TestArtifactGrantNotify: PutGrant sends notify when asked and decodes the
// response's notified and notifySkipped (ptone/scion#5145).
func TestArtifactGrantNotify(t *testing.T) {
	var putBody map[string]any
	answer := `{"grant":{"id":"g3","subjectKind":"principal","subjectRef":"user:u2","permission":"review"},"notified":true}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&putBody)
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, answer)
	}))
	defer srv.Close()
	c, _ := New(srv.URL)
	req := &ArtifactGrantRequest{SubjectKind: "principal", SubjectRef: "user:u2", Permission: "review", Notify: true}
	res, err := c.Artifacts().PutGrant(context.Background(), "id-1", req)
	if err != nil || res.Grant.ID != "g3" || !res.Notified || res.NotifySkipped != "" {
		t.Fatalf("PutGrant = %+v, %v", res, err)
	}
	if putBody["notify"] != true {
		t.Errorf("put body = %v, want notify true", putBody)
	}
	answer = `{"grant":{"id":"g3","subjectKind":"principal","subjectRef":"user:u2","permission":"review"},"notifySkipped":"not_permitted"}`
	res, err = c.Artifacts().PutGrant(context.Background(), "id-1", req)
	if err != nil || res.Notified || res.NotifySkipped != "not_permitted" {
		t.Fatalf("PutGrant skipped = %+v, %v", res, err)
	}
}

func TestArtifactPublishFromAttachment(t *testing.T) {
	var calls atomic.Int32
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/artifacts" {
			t.Errorf("request %s %s", r.Method, r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"artifact":{"id":"a1","scopeRef":"p1","currentSeq":1},"version":{"seq":1,"sourceAttachmentId":"att-1","sourceMessageId":"msg-1"}}`)
	}))
	defer srv.Close()

	c, err := New(srv.URL, WithRetry(3, 0))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Artifacts().PublishFromAttachment(context.Background(), &PublishFromAttachmentRequest{
		FromAttachment: "att-1",
		Title:          "Shot",
		ScopeRef:       "p1",
		Key:            "shots",
		Note:           "v1",
		ExpiresIn:      "30d",
	})
	if err != nil {
		t.Fatalf("PublishFromAttachment: %v", err)
	}
	if calls.Load() != 1 {
		t.Errorf("calls = %d, want 1", calls.Load())
	}
	if gotBody["fromAttachment"] != "att-1" || gotBody["scopeRef"] != "p1" || gotBody["key"] != "shots" {
		t.Errorf("body = %v", gotBody)
	}
	if resp.Version == nil || resp.Version.SourceAttachmentID != "att-1" || resp.Version.SourceMessageID != "msg-1" {
		t.Errorf("version = %+v", resp.Version)
	}
}
