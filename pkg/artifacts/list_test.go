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

//go:build !no_sqlite

package artifacts

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const listPath = "/api/v1/artifacts?mine=1"

// list GETs target as p and decodes a 200 response.
func (f *fixture) list(p *principal, target string) ArtifactListResponse {
	f.t.Helper()
	rec := f.do(p, http.MethodGet, target, nil, nil)
	if rec.Code != http.StatusOK {
		f.t.Fatalf("list %s: status %d: %s", target, rec.Code, rec.Body.String())
	}
	var resp ArtifactListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		f.t.Fatal(err)
	}
	if resp.Artifacts == nil {
		f.t.Fatalf("list %s: artifacts is null, want []", target)
	}
	return resp
}

func listIDs(r ArtifactListResponse) []string {
	out := make([]string, 0, len(r.Artifacts))
	for _, a := range r.Artifacts {
		out = append(out, a.ID)
	}
	return out
}

// grantPrincipal inserts a principal read grant on artifact id for p.
func (f *fixture) grantPrincipal(id string, p principal) {
	f.t.Helper()
	if _, err := f.db.Exec(`INSERT INTO artifact_grant (id, artifact_id, subject_kind, subject_ref, permission, created_at)
		VALUES (?, ?, 'principal', ?, 'read', ?)`, "g-"+id+"-"+p.ref, id, PrincipalRef(p.kind, p.ref),
		time.Now().UTC().Format(sqliteTimeLayout)); err != nil {
		f.t.Fatal(err)
	}
}

// TestListVisibility: the list shows exactly what GET would let the caller
// read among its owned, granted and project artifacts, and nothing else.
func TestListVisibility(t *testing.T) {
	f := newFixture(t, false)
	a1 := f.publish(agentA, "a1.md", []byte("1"), "").Artifact.ID
	a2 := f.publish(agentX, "x1.md", []byte("2"), "").Artifact.ID

	// Owner, same-project agent and project-member user see a1 only.
	for name, p := range map[string]principal{"owner": agentA, "same project": agentB, "member user": userU} {
		if got := listIDs(f.list(&p, listPath)); !slices.Equal(got, []string{a1}) {
			t.Errorf("%s: %v, want [a1]", name, got)
		}
	}
	// Another project's agent and an outsider see nothing of project-1.
	if got := listIDs(f.list(&agentX, listPath)); !slices.Equal(got, []string{a2}) {
		t.Errorf("other project agent: %v, want only its own", got)
	}
	if got := listIDs(f.list(&outside, listPath)); len(got) != 0 {
		t.Errorf("outsider: %v, want none", got)
	}
	// Unauthenticated: empty, not an error, same as having nothing.
	if got := listIDs(f.list(nil, listPath)); len(got) != 0 {
		t.Errorf("unauthenticated: %v, want none", got)
	}

	// A principal grant adds the artifact for exactly that principal.
	f.grantPrincipal(a2, outside)
	if got := listIDs(f.list(&outside, listPath)); !slices.Equal(got, []string{a2}) {
		t.Errorf("granted outsider: %v, want [x1]", got)
	}
	// Every listed artifact is readable by GET for the same caller.
	for _, p := range []principal{agentA, agentB, agentX, userU, outside} {
		for _, id := range listIDs(f.list(&p, listPath)) {
			if rec := f.do(&p, http.MethodGet, "/api/v1/artifacts/"+id, nil, nil); rec.Code != http.StatusOK {
				t.Errorf("%s lists %s but GET answers %d", p.ref, id, rec.Code)
			}
		}
	}
}

// TestListCredentialCheckFirst: when the credential does not permit reads
// in the home scope, the artifact is absent even for its owner, and the
// credential is asked before anything else.
func TestListCredentialCheckFirst(t *testing.T) {
	f := newFixture(t, false)
	id := f.publish(agentA, "a.md", []byte("1"), "").Artifact.ID
	f.grantPrincipal(id, userU)
	for _, p := range []principal{agentA, userU} {
		f.host.deny(p, "project-1", PermissionRead)
		f.host.mu.Lock()
		f.host.calls = nil
		f.host.mu.Unlock()
		if got := listIDs(f.list(&p, listPath)); len(got) != 0 {
			t.Errorf("%s with read not permitted: %v, want none", p.ref, got)
		}
		f.host.mu.Lock()
		calls := slices.Clone(f.host.calls)
		f.host.mu.Unlock()
		if len(calls) == 0 || calls[0] != "permits project-1 "+PermissionRead {
			t.Errorf("%s: first host call %v, want the credential check", p.ref, calls)
		}
		if slices.Contains(calls, "project-1 "+PermissionRead) {
			t.Errorf("%s: Authorize ran although Permits refused: %v", p.ref, calls)
		}
	}
}

// TestListAfterMembershipLost: an artifact homed in a project the caller
// left drops out unless it owns it or holds a direct grant.
func TestListAfterMembershipLost(t *testing.T) {
	f := newFixture(t, false)
	shared := f.publish(agentA, "shared.md", []byte("1"), "").Artifact.ID
	direct := f.publish(agentA, "direct.md", []byte("2"), "").Artifact.ID
	f.grantPrincipal(direct, userU)
	if got := f.list(&userU, listPath); len(got.Artifacts) != 2 {
		t.Fatalf("member: %d artifacts, want 2", len(got.Artifacts))
	}
	f.host.mu.Lock()
	f.host.perms = map[string]map[string]map[string]bool{}
	f.host.mu.Unlock()
	if got := listIDs(f.list(&userU, listPath)); !slices.Equal(got, []string{direct}) {
		t.Errorf("after leaving: %v, want only the directly granted one", got)
	}
	if got := listIDs(f.list(&agentA, listPath)); len(got) != 2 || !slices.Contains(got, shared) {
		t.Errorf("owner after scope loss: %v, want both", got)
	}
}

func TestListFilters(t *testing.T) {
	f := newFixture(t, false)
	own := f.publish(userU, "Weekly Report.md", []byte("1"), "scope=project-1").Artifact.ID
	theirs := f.publish(agentA, "design-notes.md", []byte("2"), "title=Design+notes").Artifact.ID
	if _, err := f.db.Exec("UPDATE artifact_version SET kind = ? WHERE artifact_id = ?", VersionKindReview, theirs); err != nil {
		t.Fatal(err)
	}

	all := f.list(&userU, listPath)
	if len(all.Artifacts) != 2 {
		t.Fatalf("all: %d, want 2", len(all.Artifacts))
	}
	for _, a := range all.Artifacts {
		if a.ReviewOnLatest != (a.ID == theirs) {
			t.Errorf("%s reviewOnLatest = %v", a.Title, a.ReviewOnLatest)
		}
	}
	// GET artifact also reports reviewState.reviewOnLatest.
	for id, wantReview := range map[string]bool{theirs: true, own: false} {
		rec := f.do(&userU, http.MethodGet, "/api/v1/artifacts/"+id, nil, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", id, rec.Code)
		}
		var ar ArtifactResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &ar); err != nil {
			t.Fatal(err)
		}
		if ar.ReviewState == nil || ar.ReviewState.ReviewOnLatest != wantReview {
			t.Errorf("GET %s reviewState = %+v, want reviewOnLatest=%v", id, ar.ReviewState, wantReview)
		}
	}
	for q, want := range map[string][]string{
		"&review_on_latest=1": {theirs},
		"&review_pending=1":   {theirs},
		"&owner=me":           {own},
		"&q=weekly":           {own},
		"&q=DESIGN":           {theirs},
		"&q=nomatch":          {},
	} {
		if got := listIDs(f.list(&userU, listPath+q)); !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", q, got, want)
		}
	}
}

func TestListBadRequests(t *testing.T) {
	f := newFixture(t, false)
	for _, target := range []string{
		"/api/v1/artifacts",
		"/api/v1/artifacts?mine=0",
		listPath + "&limit=0",
		listPath + "&limit=" + strconv.Itoa(MaxListLimit+1),
		listPath + "&limit=x",
		listPath + "&review_on_latest=maybe",
		listPath + "&review_pending=maybe",
		listPath + "&owner=bob",
		listPath + "&owner=agent:",
		listPath + "&owner=agent:%20",
		listPath + "&owner=agent:a%20b",
		listPath + "&owner=agent:%00",
		listPath + "&owner=user:alice",
		listPath + "&owner=AGENT:agent-a",
		listPath + "&owner=agent:" + strings.Repeat("a", maxScopeLength+1),
		listPath + "&q=%00",
		listPath + "&scope=%00",
		listPath + "&scope=%ff",
		listPath + "&scope=" + strings.Repeat("p", maxScopeLength+1),
	} {
		rec := f.do(&userU, http.MethodGet, target, nil, nil)
		if rec.Code != http.StatusBadRequest || errCode(t, rec) != "bad_request" {
			t.Errorf("%s: %d %s, want 400 bad_request", target, rec.Code, rec.Body.String())
		}
	}
	if rec := f.do(&userU, http.MethodGet, listPath+"&q="+url.QueryEscape(string(slices.Repeat([]rune("é"), 201))), nil, nil); rec.Code != http.StatusBadRequest || errCode(t, rec) != "invalid_filter_query" {
		t.Errorf("q over length limit: %d %s, want 400 invalid_filter_query", rec.Code, rec.Body.String())
	}
	if rec := f.do(&userU, http.MethodGet, listPath+"&q="+url.QueryEscape(string(slices.Repeat([]rune("é"), 200))), nil, nil); rec.Code != http.StatusOK {
		t.Errorf("q at the length limit: %d, want 200", rec.Code)
	}
	rec := f.do(&userU, http.MethodPut, "/api/v1/artifacts", nil, nil)
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET, HEAD, POST" {
		t.Errorf("PUT collection: %d Allow=%q", rec.Code, rec.Header().Get("Allow"))
	}
	f.host.memberErr = errors.New("boom")
	if rec := f.do(&userU, http.MethodGet, listPath, nil, nil); rec.Code != http.StatusInternalServerError {
		t.Errorf("member scopes failure: %d, want 500", rec.Code)
	}
	if rec := f.do(&userU, http.MethodGet, listPath+"&owner=me", nil, nil); rec.Code != http.StatusOK {
		t.Errorf("owner=me does not need member scopes: %d, want 200", rec.Code)
	}
}

func TestListOwnerAgentFilter(t *testing.T) {
	f := newFixture(t, false)
	// userU can read project-1, not project-2.
	aOwn := f.publish(userU, "own.md", []byte("1"), "scope=project-1").Artifact.ID
	aAgentA1 := f.publish(agentA, "a1.md", []byte("2"), "title=A1").Artifact.ID
	time.Sleep(2 * time.Millisecond)
	aAgentA2 := f.publish(agentA, "a2.md", []byte("3"), "title=A2").Artifact.ID
	aAgentB := f.publish(agentB, "b1.md", []byte("4"), "title=B1").Artifact.ID
	// agentX is in project-2 (unreadable by userU): one shared, one private.
	aAgentXShared := f.publish(agentX, "x-shared.md", []byte("5"), "title=X+Shared").Artifact.ID
	f.grantPrincipal(aAgentXShared, userU)
	aAgentXPrivate := f.publish(agentX, "x-private.md", []byte("6"), "title=X+Private").Artifact.ID
	// agentSecret is in project-2 with zero grants to userU.
	agentSecret := principal{PrincipalKindAgent, "agent-secret-uuid", "project-2"}
	f.host.allow(agentSecret, "project-2", PermissionRead, PermissionCreate)
	_ = f.publish(agentSecret, "secret.md", []byte("7"), "title=Secret").Artifact.ID

	want := func(ids ...string) []string {
		slices.Sort(ids)
		return ids
	}
	gotSorted := func(target string) []string {
		got := listIDs(f.list(&userU, target))
		slices.Sort(got)
		return got
	}

	// No filter returns every readable artifact (unchanged).
	if got := gotSorted(listPath); !slices.Equal(got, want(aOwn, aAgentA1, aAgentA2, aAgentB, aAgentXShared)) {
		t.Fatalf("no-filter = %v", got)
	}

	// owner=agent:<id> selects only that agent's readable artifacts.
	if got := gotSorted(listPath + "&owner=agent:" + url.QueryEscape(agentA.ref)); !slices.Equal(got, want(aAgentA1, aAgentA2)) {
		t.Errorf("owner=agentA = %v, want %v", got, want(aAgentA1, aAgentA2))
	}
	if got := gotSorted(listPath + "&owner=agent:" + url.QueryEscape(agentB.ref)); !slices.Equal(got, want(aAgentB)) {
		t.Errorf("owner=agentB = %v, want %v", got, want(aAgentB))
	}

	// Authorization: owner=agent:<id> only narrows results the caller can already see.
	// userU sees agentX's shared artifact, NEVER agentX's private artifact.
	gotX := gotSorted(listPath + "&owner=agent:" + url.QueryEscape(agentX.ref))
	if !slices.Equal(gotX, want(aAgentXShared)) {
		t.Errorf("owner=agentX = %v, want only [%s] (must not return %s)", gotX, aAgentXShared, aAgentXPrivate)
	}
	// Agent with only unreadable artifacts returns empty 200 (indistinguishable from unknown).
	if got := gotSorted(listPath + "&owner=agent:" + url.QueryEscape(agentSecret.ref)); len(got) != 0 {
		t.Errorf("owner=agentSecret = %v, want empty", got)
	}
	// Unknown agent id returns empty 200.
	if got := gotSorted(listPath + "&owner=agent:does-not-exist"); len(got) != 0 {
		t.Errorf("owner=unknown = %v, want empty", got)
	}

	// Combined with scope=project-1.
	if got := gotSorted(listPath + "&scope=project-1&owner=agent:" + url.QueryEscape(agentA.ref)); !slices.Equal(got, want(aAgentA1, aAgentA2)) {
		t.Errorf("scope+owner=agentA = %v, want %v", got, want(aAgentA1, aAgentA2))
	}
	if got := gotSorted(listPath + "&scope=project-1&owner=agent:" + url.QueryEscape(agentX.ref)); len(got) != 0 {
		t.Errorf("scope=project-1+owner=agentX = %v, want empty", got)
	}

	// Cursor binding: cursor issued for owner=agentA cannot be replayed for agentB or unfiltered.
	page1 := f.list(&userU, listPath+"&limit=1&owner=agent:"+url.QueryEscape(agentA.ref))
	if len(page1.Artifacts) != 1 || page1.NextCursor == "" {
		t.Fatalf("page1 = %+v, want 1 item and nextCursor", page1)
	}
	page2 := f.list(&userU, listPath+"&limit=1&owner=agent:"+url.QueryEscape(agentA.ref)+"&cursor="+url.QueryEscape(page1.NextCursor))
	if len(page2.Artifacts) != 1 {
		t.Fatalf("page2 = %+v, want 1 item", page2)
	}
	for _, mismatch := range []string{
		listPath + "&limit=1&owner=agent:" + url.QueryEscape(agentB.ref) + "&cursor=" + url.QueryEscape(page1.NextCursor),
		listPath + "&limit=1&cursor=" + url.QueryEscape(page1.NextCursor),
	} {
		rec := f.do(&userU, http.MethodGet, mismatch, nil, nil)
		if rec.Code != http.StatusBadRequest || errCode(t, rec) != "invalid_cursor" {
			t.Errorf("cursor mismatch %s: %d %s, want 400 invalid_cursor", mismatch, rec.Code, rec.Body.String())
		}
	}
}

func TestListPagination(t *testing.T) {
	f := newFixture(t, false)
	var want []string
	for i := range 5 {
		want = append(want, f.publish(agentA, "f"+strconv.Itoa(i)+".md", []byte{byte(i)}, "").Artifact.ID)
	}
	var got []string
	target := listPath + "&limit=2"
	pages := 0
	for {
		page := f.list(&userU, target)
		pages++
		got = append(got, listIDs(page)...)
		if page.NextCursor == "" {
			break
		}
		if pages > 5 {
			t.Fatal("pagination does not terminate")
		}
		target = listPath + "&limit=2&cursor=" + url.QueryEscape(page.NextCursor)
	}
	if pages != 3 || len(got) != 5 {
		t.Fatalf("%d pages, %d items; want 3 pages of 5 items", pages, len(got))
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("walk returned %v, want %v", got, want)
	}

	first := f.list(&userU, listPath+"&limit=2")
	cursor := url.QueryEscape(first.NextCursor)
	for name, tc := range map[string]struct {
		p      principal
		target string
	}{
		"another caller":  {agentB, listPath + "&limit=2&cursor=" + cursor},
		"another query":   {userU, listPath + "&q=f&cursor=" + cursor},
		"another filter":  {userU, listPath + "&review_on_latest=1&cursor=" + cursor},
		"tampered cursor": {userU, listPath + "&cursor=" + cursor + "x"},
		"garbage cursor":  {userU, listPath + "&cursor=nope"},
	} {
		rec := f.do(&tc.p, http.MethodGet, tc.target, nil, nil)
		if rec.Code != http.StatusBadRequest || errCode(t, rec) != "invalid_cursor" {
			t.Errorf("%s: %d %s, want 400 invalid_cursor", name, rec.Code, rec.Body.String())
		}
		// The same message every hub list sends for a bad cursor
		// (ptone/scion#3062).
		var e errorResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil {
			t.Fatalf("%s: not a JSON error: %q", name, rec.Body.String())
		}
		if want := "invalid cursor: restart pagination from the first page"; e.Error.Message != want {
			t.Errorf("%s: message %q, want %q", name, e.Error.Message, want)
		}
	}
	// A different page size keeps the walk valid.
	if rec := f.do(&userU, http.MethodGet, listPath+"&limit=3&cursor="+cursor, nil, nil); rec.Code != http.StatusOK {
		t.Errorf("changed limit: %d, want 200", rec.Code)
	}
}

// TestListScanCap: candidates the caller cannot read still count toward
// the per-request scan cap; a capped page is short and its cursor resumes
// after the last row examined, so the walk still reaches every readable row.
func TestListScanCap(t *testing.T) {
	old := maxListScan
	maxListScan = 3
	t.Cleanup(func() { maxListScan = old })

	f := newFixture(t, false)
	f.host.allow(userU, "project-3", PermissionRead, PermissionCreate)
	readable := f.publish(userU, "old.md", []byte("old"), "scope=project-1").Artifact.ID
	for i := range 5 {
		f.publish(userU, "hidden"+strconv.Itoa(i)+".md", []byte{byte(i)}, "scope=project-3")
	}
	f.host.deny(userU, "project-3", PermissionRead)

	first := f.list(&userU, listPath)
	if len(first.Artifacts) != 0 || first.NextCursor == "" {
		t.Fatalf("first page: %d items, cursor %q; want a short page with a cursor", len(first.Artifacts), first.NextCursor)
	}
	// The scan-position cursor goes through the host's sealing, bound to
	// the caller and the query like any other cursor.
	if !strings.HasPrefix(first.NextCursor, "fake.") {
		t.Errorf("cursor %q was not sealed by the host", first.NextCursor)
	}
	for name, tc := range map[string]struct {
		p      principal
		target string
	}{
		"another caller": {outside, listPath + "&cursor=" + url.QueryEscape(first.NextCursor)},
		"another query":  {userU, listPath + "&q=hidden&cursor=" + url.QueryEscape(first.NextCursor)},
	} {
		rec := f.do(&tc.p, http.MethodGet, tc.target, nil, nil)
		if rec.Code != http.StatusBadRequest || errCode(t, rec) != "invalid_cursor" {
			t.Errorf("scan cursor, %s: %d %s, want 400 invalid_cursor", name, rec.Code, rec.Body.String())
		}
	}
	var got []string
	target := listPath + "&cursor=" + url.QueryEscape(first.NextCursor)
	for range 5 {
		page := f.list(&userU, target)
		got = append(got, listIDs(page)...)
		if page.NextCursor == "" {
			break
		}
		target = listPath + "&cursor=" + url.QueryEscape(page.NextCursor)
	}
	if !slices.Equal(got, []string{readable}) {
		t.Errorf("walk past the cap: %v, want [old]", got)
	}
}

// TestListMemoizesHost: a page of artifacts from one project costs one
// credential check and one authorization check, not one per row.
func TestListMemoizesHost(t *testing.T) {
	f := newFixture(t, false)
	for i := range 4 {
		f.publish(agentA, "m"+strconv.Itoa(i)+".md", []byte{byte(i)}, "")
	}
	f.host.mu.Lock()
	f.host.calls = nil
	f.host.mu.Unlock()
	if got := f.list(&userU, listPath); len(got.Artifacts) != 4 {
		t.Fatalf("%d artifacts, want 4", len(got.Artifacts))
	}
	f.host.mu.Lock()
	defer f.host.mu.Unlock()
	counts := map[string]int{}
	for _, c := range f.host.calls {
		counts[c]++
	}
	if counts["permits project-1 "+PermissionRead] != 1 || counts["project-1 "+PermissionRead] != 1 {
		t.Errorf("host calls %v, want one Permits and one Authorize", counts)
	}
}

// countingStore counts the queries the list endpoint makes.
type countingStore struct {
	Store
	mu         sync.Mutex
	candidates int
	grantsFor  int
	grants     int
	// failGrantsFor makes ListGrantsFor fail.
	failGrantsFor bool
}

func (c *countingStore) ListCandidates(ctx context.Context, q CandidateQuery) ([]Candidate, error) {
	c.mu.Lock()
	c.candidates++
	c.mu.Unlock()
	return c.Store.ListCandidates(ctx, q)
}

func (c *countingStore) ListGrantsFor(ctx context.Context, ids []string) (map[string][]Grant, error) {
	c.mu.Lock()
	c.grantsFor++
	fail := c.failGrantsFor
	c.mu.Unlock()
	if fail {
		return nil, errors.New("grants unavailable")
	}
	return c.Store.ListGrantsFor(ctx, ids)
}

func (c *countingStore) ListGrants(ctx context.Context, id string) ([]Grant, error) {
	c.mu.Lock()
	c.grants++
	c.mu.Unlock()
	return c.Store.ListGrants(ctx, id)
}

func (f *fixture) countStore() *countingStore {
	cs := &countingStore{Store: f.store}
	f.svc.SetStore(cs)
	return cs
}

// TestListStoreQueriesBounded: one list request makes one candidate query
// and at most one grants query, however many candidates the caller cannot
// read and however small the page.
func TestListStoreQueriesBounded(t *testing.T) {
	old := maxListScan
	maxListScan = 6
	t.Cleanup(func() { maxListScan = old })

	f := newFixture(t, false)
	f.host.allow(userU, "project-3", PermissionRead, PermissionCreate)
	for i := range 10 {
		f.publish(userU, "hidden"+strconv.Itoa(i)+".md", []byte{byte(i)}, "scope=project-3")
	}
	f.host.deny(userU, "project-3", PermissionRead)
	cs := f.countStore()

	page := f.list(&userU, listPath+"&limit=1")
	if len(page.Artifacts) != 0 || page.NextCursor == "" {
		t.Fatalf("page: %d items, cursor %q; want an empty page with a cursor", len(page.Artifacts), page.NextCursor)
	}
	if cs.candidates != 1 {
		t.Errorf("one request made %d candidate queries, want 1", cs.candidates)
	}

	// Rows reached through grants: one grants query for the whole page,
	// never one per row.
	for i := range 4 {
		id := f.publish(agentX, "x"+strconv.Itoa(i)+".md", []byte{byte(i)}, "").Artifact.ID
		f.grantPrincipal(id, outside)
	}
	cs.candidates, cs.grantsFor, cs.grants = 0, 0, 0
	if got := f.list(&outside, listPath); len(got.Artifacts) != 4 {
		t.Fatalf("granted rows: %d, want 4", len(got.Artifacts))
	}
	if cs.candidates != 1 || cs.grantsFor != 1 || cs.grants != 0 {
		t.Errorf("queries: candidates=%d grantsFor=%d grants=%d, want 1, 1, 0", cs.candidates, cs.grantsFor, cs.grants)
	}
	// Owned rows need no grants at all.
	cs.candidates, cs.grantsFor, cs.grants = 0, 0, 0
	f.list(&agentX, listPath+"&owner=me")
	if cs.grantsFor != 0 || cs.grants != 0 {
		t.Errorf("owned rows read grants: grantsFor=%d grants=%d", cs.grantsFor, cs.grants)
	}
}

// TestListGrantWindowFitsGrantBatch: the largest grants window fits in one
// ListGrantsFor call.
func TestListGrantWindowFitsGrantBatch(t *testing.T) {
	if w := max(2*(MaxListLimit+1), grantWindowMin); w > MaxGrantsForIDs {
		t.Fatalf("grants window %d exceeds MaxGrantsForIDs %d", w, MaxGrantsForIDs)
	}
}

// insertScopeGrant adds a scope read grant on artifact id for scope.
func (f *fixture) insertScopeGrant(id, scope string) {
	f.t.Helper()
	if _, err := f.db.Exec(`INSERT INTO artifact_grant (id, artifact_id, subject_kind, subject_ref, permission, created_at)
		VALUES (?, ?, 'scope', ?, 'read', ?)`, "gs-"+id+"-"+scope, id, scope, time.Now().UTC().Format(sqliteTimeLayout)); err != nil {
		f.t.Fatal(err)
	}
}

// TestListGrantsAttributedPerRow: each row is judged on its own grants
// only. x is a candidate (scope grant to a project the caller belongs to)
// but unreadable (the caller's role there lacks read); y is readable by a
// principal grant. Both reach the grant step in the same batch; giving x
// any of y's grants would list it.
func TestListGrantsAttributedPerRow(t *testing.T) {
	f := newFixture(t, false)
	f.host.allow(userU, "project-5", PermissionCreate) // member of project-5, no read there
	x := f.publish(agentX, "x.md", []byte("x"), "").Artifact.ID
	y := f.publish(agentX, "y.md", []byte("y"), "").Artifact.ID
	f.insertScopeGrant(x, "project-5")
	f.grantPrincipal(y, userU)
	if got := listIDs(f.list(&userU, listPath)); !slices.Equal(got, []string{y}) {
		t.Errorf("list = %v, want only %s (x must not borrow y's grant)", got, y)
	}
	if rec := f.do(&userU, http.MethodGet, "/api/v1/artifacts/"+x, nil, nil); rec.Code != http.StatusNotFound {
		t.Errorf("GET x: %d, want 404", rec.Code)
	}
}

// TestListGrantsLoadFailure: a failed grants read answers 500, never a page
// that silently leaves out the rows it could not judge. GET is unaffected
// (it reads one artifact's grants).
func TestListGrantsLoadFailure(t *testing.T) {
	f := newFixture(t, false)
	id := f.publish(agentX, "g.md", []byte("g"), "").Artifact.ID
	f.grantPrincipal(id, outside)
	cs := f.countStore()
	cs.failGrantsFor = true
	rec := f.do(&outside, http.MethodGet, listPath, nil, nil)
	if rec.Code != http.StatusInternalServerError || errCode(t, rec) != "internal" {
		t.Errorf("list with failing grants: %d %s, want 500 internal", rec.Code, rec.Body.String())
	}
	if cs.grantsFor != 1 {
		t.Errorf("grants queries after a failure: %d, want 1 (stop at the first)", cs.grantsFor)
	}
	// Requests that never reach the grant step still succeed: owned rows,
	// and rows the caller may read in their home project.
	if got := f.list(&agentX, listPath+"&owner=me"); len(got.Artifacts) != 1 {
		t.Errorf("owned list: %d, want 1", len(got.Artifacts))
	}
	if got := f.list(&agentX, listPath); len(got.Artifacts) != 1 {
		t.Errorf("owner's full list: %d, want 1", len(got.Artifacts))
	}
	home := f.publish(agentA, "home.md", []byte("h"), "").Artifact.ID
	if got := listIDs(f.list(&userU, listPath)); !slices.Equal(got, []string{home}) {
		t.Errorf("home-project member: %v, want [%s]", got, home)
	}
	if cs.grantsFor != 1 {
		t.Errorf("grants queries: %d, want still 1 (owner and home rows never load grants)", cs.grantsFor)
	}
	if rec := f.do(&outside, http.MethodGet, "/api/v1/artifacts/"+id, nil, nil); rec.Code != http.StatusOK {
		t.Errorf("GET with failing ListGrantsFor: %d, want 200", rec.Code)
	}
}

// TestListGrantsWindowed: grants are read a window at a time for the rows
// the walk reaches, so the number of grants queries is bounded by
// ceil(scan budget / window), and each row still sees only its own grants.
func TestListGrantsWindowed(t *testing.T) {
	oldScan, oldWin := maxListScan, grantWindowMin
	maxListScan, grantWindowMin = 10, 1
	t.Cleanup(func() { maxListScan, grantWindowMin = oldScan, oldWin })

	f := newFixture(t, false)
	f.host.allow(userU, "project-5", PermissionCreate) // member, no read
	var readable string
	for i := range 10 {
		id := f.publish(agentX, "w"+strconv.Itoa(i)+".md", []byte{byte(i)}, "").Artifact.ID
		if i == 0 {
			// Oldest row, last in the walk: the only readable one.
			readable = id
			f.grantPrincipal(id, userU)
			continue
		}
		f.insertScopeGrant(id, "project-5")
	}
	cs := f.countStore()
	got := f.list(&userU, listPath+"&limit=1")
	if !slices.Equal(listIDs(got), []string{readable}) {
		t.Errorf("list = %v, want [%s]", listIDs(got), readable)
	}
	// limit=1 gives a window of max(2*(1+1), 1) = 4 rows; 10 rows need 3.
	if cs.candidates != 1 || cs.grantsFor != 3 {
		t.Errorf("queries: candidates=%d grantsFor=%d, want 1 and 3", cs.candidates, cs.grantsFor)
	}
}

// TestListHidesPendingArtifactFromNonOwners: until its first version is
// finalized, an artifact is shown only to its owner, in the list exactly as
// on GET (both use the same read check). A project member who could read
// the finished artifact sees neither its title nor its key.
func TestListHidesPendingArtifactFromNonOwners(t *testing.T) {
	f := newFixture(t, false)
	content := []byte("# draft")
	pend := f.createPending(agentA, "/api/v1/artifacts", CreateVersionRequest{
		Title: "Secret draft title", Key: "secret-draft-key", Entry: "d.md",
		Files: []ManifestFile{{Path: "d.md", Size: int64(len(content)), SHA256: sha(content)}},
	})
	id := pend.Artifact.ID

	// (a) A member of the home project with read access: not listed, 404.
	rec := f.do(&userU, http.MethodGet, listPath, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("member list: %d", rec.Code)
	}
	if body := rec.Body.String(); strings.Contains(body, id) || strings.Contains(body, "Secret draft title") || strings.Contains(body, "secret-draft-key") {
		t.Errorf("member list reveals the pending artifact: %s", body)
	}
	if rec := f.do(&userU, http.MethodGet, listPath+"&q=secret", nil, nil); strings.Contains(rec.Body.String(), id) {
		t.Errorf("member search reveals the pending artifact: %s", rec.Body.String())
	}
	if rec := f.do(&userU, http.MethodGet, "/api/v1/artifacts/"+id, nil, nil); rec.Code != http.StatusNotFound {
		t.Errorf("member GET pending: %d, want 404", rec.Code)
	}

	// (b) The owner lists and reads it.
	if got := listIDs(f.list(&agentA, listPath)); !slices.Equal(got, []string{id}) {
		t.Errorf("owner list: %v, want [%s]", got, id)
	}
	if rec := f.do(&agentA, http.MethodGet, "/api/v1/artifacts/"+id, nil, nil); rec.Code != http.StatusOK {
		t.Errorf("owner GET pending: %d, want 200 (%s)", rec.Code, rec.Body.String())
	}

	// (c) Once finalized, the member sees it.
	if rec := f.put(agentA, id, pend.Version.Seq, "d.md", content); rec.Code != http.StatusNoContent {
		t.Fatalf("put: %d %s", rec.Code, rec.Body.String())
	}
	if rec := f.finalize(agentA, id, pend.Version.Seq); rec.Code != http.StatusOK {
		t.Fatalf("finalize: %d %s", rec.Code, rec.Body.String())
	}
	if got := listIDs(f.list(&userU, listPath)); !slices.Equal(got, []string{id}) {
		t.Errorf("member list after finalize: %v, want [%s]", got, id)
	}
}

// TestListScopeNarrows: scope= keeps only the rows whose home scope is that
// project, out of what the same caller's list shows without it. It never
// adds a row the caller could not list (and so could not read) otherwise.
func TestListScopeNarrows(t *testing.T) {
	f := newFixture(t, false)
	a1 := f.publish(agentA, "a1.md", []byte("1"), "").Artifact.ID
	x1 := f.publish(agentX, "x1.md", []byte("2"), "").Artifact.ID
	f.grantPrincipal(x1, userU)

	if got := listIDs(f.list(&userU, listPath)); len(got) != 2 {
		t.Fatalf("without scope: %v, want both", got)
	}
	for scope, want := range map[string][]string{
		"project-1": {a1},
		"project-2": {x1},
		"project-3": {},
	} {
		if got := listIDs(f.list(&userU, listPath+"&scope="+scope)); !slices.Equal(got, want) {
			t.Errorf("user, scope=%s: %v, want %v", scope, got, want)
		}
	}
	// Narrowing cannot widen: callers who cannot read a project's rows
	// still get none of them when they name that project.
	for name, p := range map[string]principal{"outsider": outside, "other project agent": agentX} {
		if got := listIDs(f.list(&p, listPath+"&scope=project-1")); len(got) != 0 {
			t.Errorf("%s, scope=project-1: %v, want none", name, got)
		}
	}
	if got := listIDs(f.list(nil, listPath+"&scope=project-1")); len(got) != 0 {
		t.Errorf("unauthenticated, scope=project-1: %v, want none", got)
	}
	// Every row listed under a scope is readable by GET for the same caller.
	for _, p := range []principal{agentA, agentB, agentX, userU, outside} {
		for _, scope := range []string{"project-1", "project-2"} {
			for _, id := range listIDs(f.list(&p, listPath+"&scope="+scope)) {
				if rec := f.do(&p, http.MethodGet, "/api/v1/artifacts/"+id, nil, nil); rec.Code != http.StatusOK {
					t.Errorf("%s lists %s under %s but GET answers %d", p.ref, id, scope, rec.Code)
				}
			}
		}
	}
}

// TestListScopeBoundIntoCursor: a cursor from a scoped walk resumes only
// that walk.
func TestListScopeBoundIntoCursor(t *testing.T) {
	f := newFixture(t, false)
	for i := range 3 {
		f.publish(agentA, "f"+strconv.Itoa(i)+".md", []byte{byte(i)}, "")
	}
	first := f.list(&userU, listPath+"&scope=project-1&limit=1")
	if first.NextCursor == "" {
		t.Fatal("no cursor on a short page")
	}
	cursor := url.QueryEscape(first.NextCursor)
	if rec := f.do(&userU, http.MethodGet, listPath+"&scope=project-1&limit=1&cursor="+cursor, nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("same scope: %d, want 200", rec.Code)
	}
	for name, target := range map[string]string{
		"another scope": listPath + "&scope=project-2&cursor=" + cursor,
		"no scope":      listPath + "&cursor=" + cursor,
	} {
		rec := f.do(&userU, http.MethodGet, target, nil, nil)
		if rec.Code != http.StatusBadRequest || errCode(t, rec) != "invalid_cursor" {
			t.Errorf("%s: %d %s, want 400 invalid_cursor", name, rec.Code, rec.Body.String())
		}
	}
	unscoped := url.QueryEscape(f.list(&userU, listPath+"&limit=1").NextCursor)
	rec := f.do(&userU, http.MethodGet, listPath+"&scope=project-1&cursor="+unscoped, nil, nil)
	if rec.Code != http.StatusBadRequest || errCode(t, rec) != "invalid_cursor" {
		t.Errorf("unscoped cursor on a scoped walk: %d, want 400 invalid_cursor", rec.Code)
	}
}

// TestListScopeHidesPendingFromNonOwners: the pending owner-only rule holds
// under scope= as well.
func TestListScopeHidesPendingFromNonOwners(t *testing.T) {
	f := newFixture(t, false)
	f.createPending(agentA, "/api/v1/artifacts", CreateVersionRequest{
		Title: "pending", Entry: "a.md", Files: []ManifestFile{{Path: "a.md", Size: 1, SHA256: sha([]byte("x"))}},
	})
	if got := listIDs(f.list(&agentB, listPath+"&scope=project-1")); len(got) != 0 {
		t.Errorf("non-owner sees a pending artifact under scope: %v", got)
	}
	if got := listIDs(f.list(&agentA, listPath+"&scope=project-1")); len(got) != 1 {
		t.Errorf("owner, scope=project-1: %v, want its pending artifact", got)
	}
}

// scopeCheckHost is a fakeHost that also reports which projects exist.
type scopeCheckHost struct {
	*fakeHost
	gone  map[string]bool
	err   error
	calls int
}

func (h *scopeCheckHost) ScopesExist(_ context.Context, refs []string) (map[string]bool, error) {
	h.calls++
	if h.err != nil {
		return nil, h.err
	}
	out := map[string]bool{}
	for _, r := range refs {
		out[r] = !h.gone[r]
	}
	return out, nil
}

func listItem(t *testing.T, r ArtifactListResponse, id string) ArtifactListItem {
	t.Helper()
	for _, a := range r.Artifacts {
		if a.ID == id {
			return a
		}
	}
	t.Fatalf("artifact %s not listed in %v", id, listIDs(r))
	return ArtifactListItem{}
}

// TestListAccessAndSharedWithMe: each row says why the caller sees it, and
// shared=1 without a scope keeps only the rows a grant shows it.
func TestListAccessAndSharedWithMe(t *testing.T) {
	f := newFixture(t, false)
	own := f.publish(userU, "own.md", []byte("o"), "scope=project-1").Artifact.ID
	project := f.publish(agentA, "project.md", []byte("p"), "").Artifact.ID
	shared := f.publish(agentX, "shared.md", []byte("s"), "").Artifact.ID
	f.grantPrincipal(shared, userU)

	all := f.list(&userU, listPath)
	for id, want := range map[string]string{own: AccessOwned, project: AccessProject, shared: AccessShared} {
		if got := listItem(t, all, id).Access; got != want {
			t.Errorf("%s: access %q, want %q", id, got, want)
		}
	}
	got := f.list(&userU, listPath+"&shared=1")
	if ids := listIDs(got); len(ids) != 1 || ids[0] != shared {
		t.Errorf("shared=1: %v, want only %s", ids, shared)
	}
	if rec := f.do(&userU, http.MethodGet, listPath+"&shared=maybe", nil, nil); rec.Code != http.StatusBadRequest {
		t.Errorf("shared=maybe: %d", rec.Code)
	}
}

// TestListMarksDeletedProjects: rows homed in a deleted project say so,
// and only on those rows the list says whether the caller may move the
// artifact. A failed existence check fails the request; a host that cannot
// tell marks nothing.
func TestListMarksDeletedProjects(t *testing.T) {
	f := newFixture(t, false)
	own := f.publish(userU, "own.md", []byte("o"), "scope=project-1").Artifact.ID
	project := f.publish(agentA, "project.md", []byte("p"), "").Artifact.ID
	adminOf := f.publish(agentA, "admin.md", []byte("a"), "").Artifact.ID
	shared := f.publish(agentX, "shared.md", []byte("s"), "").Artifact.ID
	f.grantPrincipal(shared, userU)
	if rec, _ := f.putGrant(userU, own, SubjectPrincipal, PrincipalRef(PrincipalKindUser, outside.ref), GrantRead); rec.Code != http.StatusCreated {
		t.Fatalf("grant: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := f.db.Exec(`INSERT INTO artifact_grant (id, artifact_id, subject_kind, subject_ref, permission, created_at)
		VALUES ('g-admin', ?, 'principal', ?, 'admin', ?)`, adminOf, PrincipalRef(PrincipalKindUser, userU.ref),
		time.Now().UTC().Format(sqliteTimeLayout)); err != nil {
		t.Fatal(err)
	}

	// No ScopeChecker: nothing is marked.
	for _, a := range f.list(&userU, listPath).Artifacts {
		if a.ScopeDeleted || a.CanManage {
			t.Errorf("%s marked without a checker: %+v", a.ID, a)
		}
	}

	h := &scopeCheckHost{fakeHost: f.host, gone: map[string]bool{"project-1": true}}
	f.svc.host = h
	// While cross-project sharing is off no move can succeed: rows are
	// marked but no move is offered.
	for _, a := range f.list(&userU, listPath).Artifacts {
		if a.CanManage {
			t.Errorf("%s: canManage while moves are off", a.ID)
		}
	}
	f.host.mu.Lock()
	f.host.crossScope = true
	f.host.mu.Unlock()
	got := f.list(&userU, listPath)
	if h.calls != 2 {
		t.Errorf("ScopesExist called %d times for two pages", h.calls)
	}
	for id, want := range map[string][2]bool{
		own:     {true, true},
		project: {true, false},
		adminOf: {true, true},
		shared:  {false, false},
	} {
		a := listItem(t, got, id)
		if a.ScopeDeleted != want[0] || a.CanManage != want[1] {
			t.Errorf("%s: scopeDeleted=%v canManage=%v, want %v", id, a.ScopeDeleted, a.CanManage, want)
		}
	}
	// A reader through a grant sees the deleted project but may not move it.
	if a := listItem(t, f.list(&outside, listPath), own); !a.ScopeDeleted || a.CanManage {
		t.Errorf("grantee: %+v", a)
	}

	h.err = errors.New("store down")
	if rec := f.do(&userU, http.MethodGet, listPath, nil, nil); rec.Code != http.StatusInternalServerError {
		t.Errorf("failed check: %d, want 500", rec.Code)
	}
}

// grantReadsStore counts per-artifact grant reads and records batched ones.
type grantReadsStore struct {
	Store
	mu      sync.Mutex
	single  int
	batches [][]string
	// failIDs, when set, makes a batched read of exactly these ids fail.
	failIDs map[string]bool
}

func (s *grantReadsStore) ListGrants(ctx context.Context, id string) ([]Grant, error) {
	s.mu.Lock()
	s.single++
	s.mu.Unlock()
	return s.Store.ListGrants(ctx, id)
}

func (s *grantReadsStore) ListGrantsFor(ctx context.Context, ids []string) (map[string][]Grant, error) {
	s.mu.Lock()
	s.batches = append(s.batches, slices.Clone(ids))
	fail := s.failIDs != nil && len(ids) == len(s.failIDs)
	for _, id := range ids {
		fail = fail && s.failIDs[id]
	}
	s.mu.Unlock()
	if fail {
		return nil, errors.New("grants unavailable")
	}
	return s.Store.ListGrantsFor(ctx, ids)
}

// TestListDeletedProjectGrantsReadOnce: the grants that decide whether the
// caller may move the page's deleted-project rows are read with one store
// query for the whole page, not one per row; the decisions stay per row,
// and a failed read fails the request.
func TestListDeletedProjectGrantsReadOnce(t *testing.T) {
	f := newFixture(t, false)
	var admin, read []string
	for i := 0; i < 3; i++ {
		id := f.publish(agentA, "a"+strconv.Itoa(i)+".md", []byte{byte(i)}, "").Artifact.ID // homed in project-1
		admin = append(admin, id)
		if _, err := f.db.Exec(`INSERT INTO artifact_grant (id, artifact_id, subject_kind, subject_ref, permission, created_at)
			VALUES (?, ?, 'principal', ?, 'admin', ?)`, "g-admin-"+id, id, PrincipalRef(PrincipalKindUser, userU.ref),
			time.Now().UTC().Format(sqliteTimeLayout)); err != nil {
			t.Fatal(err)
		}
	}
	read = append(read, f.publish(agentA, "r.md", []byte("r"), "").Artifact.ID) // userU reads it through project-1 only
	own := f.publish(userU, "own.md", []byte("o"), "scope=project-1").Artifact.ID
	f.host.mu.Lock()
	f.host.crossScope = true
	f.host.mu.Unlock()
	f.svc.host = &scopeCheckHost{fakeHost: f.host, gone: map[string]bool{"project-1": true}}
	rs := &grantReadsStore{Store: f.store}
	f.svc.SetStore(rs)

	before := len(rs.batches)
	got := f.list(&userU, listPath)
	for _, id := range admin {
		if a := listItem(t, got, id); !a.ScopeDeleted || !a.CanManage {
			t.Errorf("%s (admin grant): %+v", id, a)
		}
	}
	if a := listItem(t, got, read[0]); !a.ScopeDeleted || a.CanManage {
		t.Errorf("%s (reader): %+v", read[0], a)
	}
	if a := listItem(t, got, own); !a.ScopeDeleted || !a.CanManage {
		t.Errorf("%s (owned): %+v", own, a)
	}
	if rs.single != 0 {
		t.Errorf("%d per-artifact grant reads, want 0", rs.single)
	}
	var deletedBatches [][]string
	for _, b := range rs.batches[before:] {
		if slices.Contains(b, own) {
			deletedBatches = append(deletedBatches, b)
		}
	}
	if len(deletedBatches) != 1 || len(deletedBatches[0]) != 5 {
		t.Errorf("batched reads of the deleted rows: %v, want one covering all 5", deletedBatches)
	}

	// The batched read failing fails the request.
	rs.failIDs = map[string]bool{own: true, read[0]: true}
	for _, id := range admin {
		rs.failIDs[id] = true
	}
	if rec := f.do(&userU, http.MethodGet, listPath, nil, nil); rec.Code != http.StatusInternalServerError {
		t.Errorf("failed grants read: %d, want 500", rec.Code)
	}
}

// permitsOffHost is a fakeHost whose credential check (Permits) refuses
// artifact.create everywhere while Authorize still allows it, so a test can
// tell the two halves of the create decision apart.
type permitsOffHost struct{ *fakeHost }

func (h permitsOffHost) Permits(ctx context.Context, scope, perm string) bool {
	return perm != PermissionCreate && h.fakeHost.Permits(ctx, scope, perm)
}

// TestListCanCreate: a list narrowed to a project says whether the caller
// may publish there, with the answer a publish there gives; without scope=
// or a principal it says nothing (ptone/scion#4584).
func TestListCanCreate(t *testing.T) {
	f := newFixture(t, false)
	f.publish(agentA, "a.md", []byte("a"), "")
	canPublish := func(p principal, scope string) bool {
		t.Helper()
		target := "/api/v1/artifacts?name=probe.md&scope=" + scope
		rec := f.do(&p, http.MethodPost, target, []byte("p"), map[string]string{"Content-Type": "application/octet-stream"})
		if rec.Code != http.StatusCreated && rec.Code != http.StatusForbidden {
			t.Fatalf("publish %s as %s: %d %s", scope, p.ref, rec.Code, rec.Body.String())
		}
		return rec.Code == http.StatusCreated
	}
	for _, c := range []struct {
		name  string
		p     principal
		scope string
		want  bool
	}{
		{"member", agentA, "project-1", true},
		{"user member", userU, "project-1", true},
		{"not authorized there", agentA, "project-2", false},
	} {
		got := f.list(&c.p, listPath+"&scope="+c.scope).CanCreate
		if got != c.want {
			t.Errorf("%s: canCreate %v, want %v", c.name, got, c.want)
		}
		if pub := canPublish(c.p, c.scope); pub != got {
			t.Errorf("%s: canCreate %v but publish allowed %v", c.name, got, pub)
		}
	}

	// A caller that may publish in a project but not read in it gets the
	// same answer with shared=1, where the list itself is empty.
	f.host.allow(outside, "project-3", PermissionCreate)
	for _, q := range []string{"", "&shared=1"} {
		if !f.list(&outside, listPath+"&scope=project-3"+q).CanCreate {
			t.Errorf("create without read, query %q: canCreate false", q)
		}
	}
	if !canPublish(outside, "project-3") {
		t.Error("create without read: publish refused")
	}

	// The credential half: Authorize allows but Permits refuses.
	f.svc.host = permitsOffHost{f.host}
	if f.list(&agentA, listPath+"&scope=project-1").CanCreate {
		t.Error("canCreate true while the credential does not permit artifact.create")
	}
	if canPublish(agentA, "project-1") {
		t.Error("publish allowed while the credential does not permit artifact.create")
	}
	f.svc.host = f.host

	// Without scope= or without a principal the field is absent.
	for _, c := range []struct {
		name   string
		p      *principal
		target string
	}{
		{"no scope", &agentA, listPath},
		{"no principal", nil, listPath + "&scope=project-1"},
	} {
		rec := f.do(c.p, http.MethodGet, c.target, nil, nil)
		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"canCreate"`) {
			t.Errorf("%s: %d %s, want 200 without canCreate", c.name, rec.Code, rec.Body.String())
		}
	}
}
