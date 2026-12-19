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

package artifacts

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/filterquery"
	"github.com/GoogleCloudPlatform/scion/pkg/filterquery/schemas"
	"github.com/GoogleCloudPlatform/scion/pkg/util/plaintext"
)

// ErrBackendUnavailable is returned by Service methods called directly in Go
// when the artifact store or storage backend is not configured.
var ErrBackendUnavailable = errors.New("artifacts: storage is not configured")

// List endpoint limits.
const (
	// DefaultListLimit is the page size when ?limit= is absent.
	DefaultListLimit = 50
	// MaxListLimit is the largest page size a caller may ask for.
	MaxListLimit = 100
	// maxScopeLength bounds ?scope= in bytes.
	maxScopeLength = 256
)

// maxListScan caps the candidate rows one request examines, readable or
// not, so a caller whose candidates are mostly unreadable (for example a
// token bounded to one project) cannot make a request scan without bound.
// When it is reached the page may be short, and the cursor resumes after
// the last row examined; the host seals the cursor, so that position is
// not revealed. A variable so tests can lower it.
var maxListScan = 500

// ArtifactListItem is one row of the list response: the artifact and
// whether its current version is a review awaiting the owner.
type ArtifactListItem struct {
	ArtifactInfo
	ReviewOnLatest bool `json:"reviewOnLatest"`
	// ReviewRequested is true when hub.artifacts_review_requests is enabled
	// and the caller has an open review request on this artifact.
	ReviewRequested bool `json:"reviewRequested,omitempty"`
	// ReviewInDraft is true when hub.artifacts_review_drafts is enabled and
	// the caller has a saved review draft on this artifact.
	ReviewInDraft bool `json:"reviewInDraft,omitempty"`
	// Access is why the caller sees the artifact: AccessOwned,
	// AccessProject (it may read artifacts homed in the artifact's
	// project) or AccessShared (a grant to it or to one of its projects).
	Access string `json:"access"`
	// SharedWithScope is true, in a list narrowed to a project with
	// scope=, for an artifact homed elsewhere and shared with that
	// project.
	SharedWithScope bool `json:"sharedWithScope,omitempty"`
	// ScopeDeleted is true when the artifact's home project no longer
	// exists (deleting a project never deletes its artifacts).
	ScopeDeleted bool `json:"scopeDeleted,omitempty"`
	// CanManage is set only on rows with ScopeDeleted: true when the
	// caller may move the artifact to another project (see canAdministerWith)
	// and moves are turned on (cross-project sharing).
	CanManage bool `json:"canManage,omitempty"`
	// Request is populated only by ReviewStateSummary on Requested.Items
	// (requester, requestedSeq, note excerpt). It is never set by handleList.
	Request *ReviewRequestInfo `json:"request,omitempty"`

	// src is the stored artifact of the row.
	src *Artifact
}

// List item access values.
const (
	AccessOwned   = "owned"
	AccessProject = "project"
	AccessShared  = "shared"
)

// ArtifactListResponse is the body of GET /api/v1/artifacts?mine=1.
type ArtifactListResponse struct {
	Artifacts []ArtifactListItem `json:"artifacts"`
	// NextCursor resumes the walk; absent on the last page. It is opaque.
	NextCursor string `json:"nextCursor,omitempty"`
	// CanCreate, on a list narrowed to a project with scope=, is true when
	// the caller may publish artifacts in that project: the decision a
	// publish there makes (canCreateIn). It is absent without scope=.
	CanCreate bool `json:"canCreate,omitempty"`
}

// listParams is a validated list request.
type listParams struct {
	rawQuery       string
	canonicalQ     string
	reviewOnLatest bool
	requested      bool
	drafts         bool
	ownedOnly      bool
	ownerKind      string
	ownerRef       string
	scope          string
	sharedOnly     bool
	limit          int
	cursor         string
}

// invalidCursorMessage is the message of the 400 invalid_cursor answer for
// a list cursor that cannot be used. It matches apierr.InvalidCursorMessage
// (pkg/hub/apierr), so every hub list answers a bad cursor the same way
// (ptone/scion#3062); this package does not import pkg/hub/apierr.
const invalidCursorMessage = "invalid cursor: restart pagination from the first page"

// impossibleScopeID is substituted when a `project:` slug cannot be resolved
// within the caller's authorized scope, so unknown and unauthorized slugs are
// externally indistinguishable (empty 200, never 400 or 403).
const impossibleScopeID = "00000000-0000-0000-0000-000000000000"

// binding is the normalized query a cursor is bound to. The page size is
// left out: changing it mid-walk is harmless. q is bound to the
// server-computed filterquery.Canonical(ast).
func (p listParams) binding() string {
	v := url.Values{}
	v.Set("q", p.canonicalQ)
	v.Set("review_on_latest", strconv.FormatBool(p.reviewOnLatest))
	if p.requested {
		v.Set("requested", "true")
	}
	if p.drafts {
		v.Set("drafts", "true")
	}
	v.Set("owned", strconv.FormatBool(p.ownedOnly))
	if p.ownerKind != "" || p.ownerRef != "" {
		v.Set("owner", p.ownerKind+":"+p.ownerRef)
	}
	if p.scope != "" {
		v.Set("scope", p.scope)
	}
	if p.sharedOnly {
		v.Set("shared", "true")
	}
	return v.Encode()
}

func parseListParams(q url.Values) (listParams, string) {
	p := listParams{limit: DefaultListLimit}
	switch q.Get("mine") {
	case "1", "true":
	default:
		return p, "mine=1 is required; only the caller's own and shared artifacts can be listed"
	}
	rawQ := q.Get("q")
	if !utf8.ValidString(rawQ) || strings.ContainsRune(rawQ, 0) {
		return p, "q must be valid text"
	}
	p.rawQuery = rawQ
	switch q.Get("review_on_latest") {
	case "", "0", "false":
	case "1", "true":
		p.reviewOnLatest = true
	default:
		return p, "review_on_latest must be 1 or 0"
	}
	// Hidden alias for older CLIs so review_pending=1 does not silently return all rows.
	switch q.Get("review_pending") {
	case "", "0", "false":
	case "1", "true":
		if q.Get("review_on_latest") == "" {
			p.reviewOnLatest = true
		}
	default:
		return p, "review_pending must be 1 or 0"
	}
	switch q.Get("requested") {
	case "", "0", "false":
	case "1", "true":
		p.requested = true
	default:
		return p, "requested must be 1 or 0"
	}
	switch q.Get("drafts") {
	case "", "0", "false":
	case "1", "true":
		p.drafts = true
	default:
		return p, "drafts must be 1 or 0"
	}
	switch rawOwner := q.Get("owner"); {
	case rawOwner == "":
	case rawOwner == "me":
		p.ownedOnly = true
	case strings.HasPrefix(rawOwner, PrincipalKindAgent+":"):
		id, ok := parseOwnerAgentID(rawOwner)
		if !ok {
			return p, "owner must be me or agent:<id>"
		}
		p.ownerKind = PrincipalKindAgent
		p.ownerRef = id
	default:
		return p, "owner must be me or agent:<id>"
	}
	p.scope = q.Get("scope")
	if !utf8.ValidString(p.scope) || strings.ContainsRune(p.scope, 0) || len(p.scope) > maxScopeLength {
		return p, "scope must be a project id"
	}
	switch q.Get("shared") {
	case "", "0", "false":
	case "1", "true":
		p.sharedOnly = true
	default:
		return p, "shared must be 1 or 0"
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > MaxListLimit {
			return p, "limit must be between 1 and " + strconv.Itoa(MaxListLimit)
		}
		p.limit = n
	}
	p.cursor = q.Get("cursor")
	return p, ""
}

func writeInvalidFilterQuery(w http.ResponseWriter, fqErr *filterquery.Error) {
	writeErrorDetails(w, http.StatusBadRequest, "invalid_filter_query", fqErr.Message, map[string]any{
		"offset": fqErr.Offset,
		"length": fqErr.Length,
	})
}

// handleList serves GET /api/v1/artifacts?mine=1: the artifacts the caller
// owns, or that a grant to the caller or to one of its projects lets it
// read. Each candidate passes the same check a GET of that artifact runs
// (canReadErr), so the list never shows an artifact the caller could not open,
// and a caller the host does not serve gets an empty list.
func (s *Service) handleList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, msg := parseListParams(r.URL.Query())
	if msg != "" {
		writeError(w, http.StatusBadRequest, "bad_request", msg)
		return
	}

	var parsedQuery filterquery.Query
	var hasParsedQuery bool
	if p.rawQuery != "" {
		schema := schemas.Artifacts
		if p.scope != "" {
			schema = schemas.ProjectArtifacts
		}
		parsed, fqErr := filterquery.Parse(p.rawQuery, schema.HasKey)
		if fqErr != nil {
			writeInvalidFilterQuery(w, fqErr)
			return
		}
		if vErr := schema.Validate(parsed); vErr != nil {
			writeInvalidFilterQuery(w, vErr)
			return
		}
		if vErr := validateArtifactFilterQuery(parsed); vErr != nil {
			writeInvalidFilterQuery(w, vErr)
			return
		}
		p.canonicalQ = filterquery.Canonical(parsed)
		if !parsed.IsEmpty() {
			parsedQuery = parsed
			hasParsedQuery = true
		}
	}

	b, ok := s.backend()
	if !ok {
		writeBackendUnavailable(w, b, "artifact storage is not configured")
		return
	}
	host := newMemoHost(s.host)
	kind, ref, _, ok := host.Principal(ctx)
	if !ok {
		writeJSON(w, http.StatusOK, ArtifactListResponse{Artifacts: []ArtifactListItem{}})
		return
	}

	var after *Position
	if p.cursor != "" {
		pos, err := host.OpenCursor(ctx, p.cursor, p.binding())
		if err == nil {
			after, err = parsePosition(pos)
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_cursor", invalidCursorMessage)
			return
		}
	}

	var queryTerms *QueryTerms
	if hasParsedQuery {
		var err error
		queryTerms, err = filterQueryToArtifactStoreTerms(ctx, s.host, parsedQuery)
		if err != nil {
			slog.ErrorContext(ctx, "artifacts: resolve filter query failed", "error", err)
			writeError(w, http.StatusInternalServerError, "internal", "could not list artifacts")
			return
		}
	}

	ownedOnly := p.ownedOnly || queryRequiresOwnedOnly(queryTerms)

	var scopes []string
	if !ownedOnly {
		var err error
		scopes, err = host.MemberScopes(ctx)
		if err != nil {
			slog.ErrorContext(ctx, "artifacts: member scopes failed", "error", err)
			writeError(w, http.StatusInternalServerError, "internal", "could not list artifacts")
			return
		}
		scopes = candidateScopes(ctx, scopes)
	}

	// What is shared with a project is shown only to a caller that may read
	// in it. Otherwise scope= narrows to artifacts homed there, and asking
	// for only the shared ones gives an empty list.
	scopeShares := p.scope != "" && host.Authorize(ctx, p.scope, PermissionRead)
	if p.scope != "" && !scopeShares && (p.sharedOnly || queryRequiresProjectShared(queryTerms)) {
		writeJSON(w, http.StatusOK, ArtifactListResponse{Artifacts: []ArtifactListItem{}, CanCreate: canCreateIn(ctx, host, p.scope)})
		return
	}
	reviewRequestsEnabled := s.featureEnabled(ctx, FeatureReviewRequests)
	reviewDraftsEnabled := s.featureEnabled(ctx, FeatureReviewDrafts)
	items, next, err := s.collect(ctx, host, b, CandidateQuery{
		PrincipalKind: kind, PrincipalRef: ref, ScopeRefs: scopes, OwnedOnly: ownedOnly,
		OwnerKind: p.ownerKind, OwnerRef: p.ownerRef,
		ReviewOnLatest: p.reviewOnLatest, RequestedOnly: p.requested,
		ReviewRequestsEnabled: reviewRequestsEnabled, DraftsOnly: p.drafts,
		ReviewDraftsEnabled: reviewDraftsEnabled, HomeScope: p.scope, ScopeShares: scopeShares,
		SharedOnly: p.sharedOnly, Query: queryTerms, After: after,
	}, p.limit)
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: list failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not list artifacts")
		return
	}
	if err := s.markDeletedScopes(ctx, b, items); err != nil {
		slog.ErrorContext(ctx, "artifacts: list failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not list artifacts")
		return
	}
	resp := ArtifactListResponse{Artifacts: items, CanCreate: p.scope != "" && canCreateIn(ctx, host, p.scope)}
	if next != nil {
		cursor, err := host.SealCursor(ctx, formatPosition(*next), p.binding())
		if err != nil {
			slog.ErrorContext(ctx, "artifacts: seal cursor failed", "error", err)
			writeError(w, http.StatusInternalServerError, "internal", "could not list artifacts")
			return
		}
		resp.NextCursor = cursor
	}
	writeJSON(w, http.StatusOK, resp)
}

// grantWindowMin is the fewest candidates one grants query covers. With
// maxListScan it bounds the grants queries of one request at
// ceil(maxListScan/grantWindowMin). A variable so tests can lower it.
var grantWindowMin = 100

// collect fetches up to maxListScan candidates in store order with one
// store query, and keeps those canReadWith allows until it has a full page.
// next is where the following page starts: after the last returned row when
// the page is full, after the last examined row when the scan budget ran
// out first (the host seals it, so that position is not revealed), and nil
// at the end.
//
// The whole budget is fetched at once because the rows that fill the page
// may come after any number of rows the caller cannot read; fetching only
// the page remainder would cost one store query per unreadable row or two.
// Rows fetched past a full page are dropped. Grants are read only for rows
// that reach the grant step, a window of rows at a time (grantsWindow), so a
// page that fills early reads few grants and a long walk reads a few
// windows. A failed grants read fails the request instead of hiding rows.
func (s *Service) collect(ctx context.Context, host Host, b backend, q CandidateQuery, limit int) ([]ArtifactListItem, *Position, error) {
	now := s.now()
	q.Limit = maxListScan
	q.Now = now
	rows, err := b.store.ListCandidates(ctx, q)
	if err != nil {
		return nil, nil, err
	}
	grants := newGrantsWindow(ctx, b.store, rows, max(2*(limit+1), grantWindowMin))
	items := []ArtifactListItem{}
	var last *Position
	for i := range rows {
		c := &rows[i]
		last = &Position{UpdatedAt: c.UpdatedAt, ID: c.ID}
		readable := canReadWithAt(ctx, host, &c.Artifact, now, func() ([]Grant, error) { return grants.forRow(i) })
		if grants.err != nil {
			return nil, nil, grants.err
		}
		if !readable {
			continue
		}
		access := listAccess(ctx, host, &c.Artifact)
		if q.SharedOnly && q.HomeScope == "" && access != AccessShared {
			continue
		}
		reviewOnLatest := c.CurrentKind == VersionKindReview
		reviewRequested := q.ReviewRequestsEnabled && c.RequestedByMe
		reviewInDraft := q.ReviewDraftsEnabled && c.MyDraft
		if q.Query != nil && q.HomeScope == "" && !matchesQueryIsTerms(q.Query, reviewOnLatest, reviewRequested, reviewInDraft, access) {
			continue
		}
		items = append(items, ArtifactListItem{
			ArtifactInfo:    artifactInfo(&c.Artifact),
			ReviewOnLatest:  reviewOnLatest,
			ReviewRequested: reviewRequested,
			ReviewInDraft:   reviewInDraft,
			Access:          access,
			SharedWithScope: q.HomeScope != "" && c.ScopeRef != q.HomeScope,
			src:             &c.Artifact,
		})
		if len(items) > limit {
			items = items[:limit]
			end := items[limit-1]
			return items, &Position{UpdatedAt: end.UpdatedAt, ID: end.ID}, nil
		}
	}
	if len(rows) < q.Limit {
		return items, nil, nil
	}
	return items, last, nil
}

// filterQueryToArtifactStoreTerms translates a validated artifacts filter query
// into QueryTerms, resolving `project:` referents through ScopeResolver
// (substituting impossibleScopeID for unknown/unauthorized referents).
func filterQueryToArtifactStoreTerms(ctx context.Context, host Host, q filterquery.Query) (*QueryTerms, error) {
	if q.IsEmpty() {
		return nil, nil
	}
	qt := &QueryTerms{
		Text: q.Text,
	}
	if len(q.ExcludeText) > 0 {
		excl := append([]string(nil), q.ExcludeText...)
		sort.Strings(excl)
		qt.ExcludeText = slices.Compact(excl)
	}
	resolver, hasResolver := host.(ScopeResolver)
	var projectCache map[string]string
	if len(q.Terms) > 0 {
		terms := make([]QueryTerm, 0, len(q.Terms))
		for _, t := range q.Terms {
			key := strings.ToLower(t.Key)
			vals := make([]string, len(t.Values))
			for i, v := range t.Values {
				lower := strings.ToLower(v)
				if key == "project" {
					if cached, ok := projectCache[lower]; ok {
						vals[i] = cached
						continue
					}
					resolved, err := resolveProjectValue(ctx, resolver, hasResolver, lower)
					if err != nil {
						return nil, err
					}
					if projectCache == nil {
						projectCache = make(map[string]string)
					}
					projectCache[lower] = resolved
					vals[i] = resolved
				} else if key == "owner" {
					id, _ := parseOwnerAgentID(v)
					vals[i] = PrincipalKindAgent + ":" + id
				} else {
					vals[i] = lower
				}
			}
			sort.Strings(vals)
			vals = slices.Compact(vals)
			terms = append(terms, QueryTerm{
				Field:  key,
				Values: vals,
				Negate: t.Negate,
			})
		}
		sort.Slice(terms, func(i, j int) bool {
			if terms[i].Field != terms[j].Field {
				return terms[i].Field < terms[j].Field
			}
			if terms[i].Negate != terms[j].Negate {
				return !terms[i].Negate
			}
			return strings.Join(terms[i].Values, ",") < strings.Join(terms[j].Values, ",")
		})
		qt.Terms = terms
	}
	return qt, nil
}

func parseOwnerAgentID(raw string) (string, bool) {
	prefix := PrincipalKindAgent + ":"
	if len(raw) <= len(prefix) || !strings.EqualFold(raw[:len(prefix)], prefix) {
		return "", false
	}
	id := raw[len(prefix):]
	if id == "" || !utf8.ValidString(id) || strings.ContainsRune(id, 0) || len(id) > maxScopeLength || strings.ContainsAny(id, " \t\r\n") {
		return "", false
	}
	return id, true
}

func validateArtifactFilterQuery(q filterquery.Query) *filterquery.Error {
	for _, t := range q.Terms {
		if !strings.EqualFold(t.Key, "owner") {
			continue
		}
		for _, v := range t.Values {
			if _, ok := parseOwnerAgentID(v); !ok {
				return &filterquery.Error{
					Code:    filterquery.ErrCodeValue,
					Message: fmt.Sprintf("invalid value %q for owner (expected agent:<id>)", v),
					Offset:  t.Offset,
					Length:  t.Length,
				}
			}
		}
	}
	return nil
}

func resolveProjectValue(ctx context.Context, resolver ScopeResolver, hasResolver bool, val string) (string, error) {
	if canonicalID(val) {
		return val, nil
	}
	if !hasResolver {
		return impossibleScopeID, nil
	}
	id, err := resolver.ResolveScope(ctx, val)
	if err != nil {
		return "", err
	}
	if id == "" {
		return impossibleScopeID, nil
	}
	return id, nil
}

func queryRequiresOwnedOnly(qt *QueryTerms) bool {
	if qt == nil {
		return false
	}
	for _, t := range qt.Terms {
		if t.Field == "is" && !t.Negate && len(t.Values) == 1 && t.Values[0] == "mine" {
			return true
		}
	}
	return false
}

func queryRequiresProjectShared(qt *QueryTerms) bool {
	if qt == nil {
		return false
	}
	for _, t := range qt.Terms {
		if t.Field == "is" && !t.Negate && len(t.Values) == 1 && t.Values[0] == "shared" {
			return true
		}
	}
	return false
}

// matchesQueryIsTerms evaluates global-list `is:` terms against a row's
// resolved ReviewOnLatest and Access classification (required for `is:shared`
// and `-is:shared`, since AccessShared depends on host.Authorize per home
// project).
func matchesQueryIsTerms(qt *QueryTerms, reviewOnLatest, reviewRequested, reviewInDraft bool, access string) bool {
	for _, t := range qt.Terms {
		if t.Field != "is" {
			continue
		}
		matched := false
		for _, v := range t.Values {
			switch v {
			case "reviewed":
				if reviewOnLatest {
					matched = true
				}
			case "requested":
				if reviewRequested {
					matched = true
				}
			case "draft":
				if reviewInDraft {
					matched = true
				}
			case "mine":
				if access == AccessOwned {
					matched = true
				}
			case "shared":
				if access == AccessShared {
					matched = true
				}
			}
		}
		if t.Negate {
			if matched {
				return false
			}
		} else if !matched {
			return false
		}
	}
	return true
}

// grantsWindow loads the grants of candidates on demand. The first row that
// needs its grants loads the grants of that row and the next size-1 rows
// with one query; a later row past that window loads the next window. A row
// is only ever given the grants whose artifact id is its own.
type grantsWindow struct {
	ctx      context.Context
	st       Store
	rows     []Candidate
	size     int
	from, to int // rows[from:to] are loaded
	byID     map[string][]Grant
	// err is the first load failure. Once set, every call returns it.
	err error
}

func newGrantsWindow(ctx context.Context, st Store, rows []Candidate, size int) *grantsWindow {
	return &grantsWindow{ctx: ctx, st: st, rows: rows, size: max(size, 1)}
}

// forRow returns the grants of rows[i].
func (w *grantsWindow) forRow(i int) ([]Grant, error) {
	if w.err != nil {
		return nil, w.err
	}
	if i < w.from || i >= w.to {
		w.from, w.to = i, min(len(w.rows), i+w.size)
		ids := make([]string, 0, w.to-w.from)
		for _, r := range w.rows[w.from:w.to] {
			ids = append(ids, r.ID)
		}
		w.byID, w.err = w.st.ListGrantsFor(w.ctx, ids)
		if w.err != nil {
			w.from, w.to, w.byID = 0, 0, nil
			return nil, w.err
		}
	}
	return w.byID[w.rows[i].ID], nil
}

// truncatedScopesOnce limits the truncation warning to one per process, so
// a caller in very many projects does not log on every request.
var truncatedScopesOnce sync.Once

// candidateScopes sorts and deduplicates scope refs and caps them at what
// one store query binds. Dropping scopes only loses completeness: a
// dropped scope's artifacts are still readable by GET.
func candidateScopes(ctx context.Context, scopes []string) []string {
	seen := make(map[string]bool, len(scopes))
	out := make([]string, 0, len(scopes))
	for _, sc := range scopes {
		if sc != "" && !seen[sc] {
			seen[sc] = true
			out = append(out, sc)
		}
	}
	sort.Strings(out)
	if len(out) > maxCandidateScopes {
		truncatedScopesOnce.Do(func() {
			slog.WarnContext(ctx, "artifacts: list truncated member scopes (logged once per process)", "scopes", len(out), "max", maxCandidateScopes)
		})
		out = out[:maxCandidateScopes]
	}
	return out
}

// formatPosition encodes a position as "<RFC 3339 time>,<id>". It is
// sealed by the host before it reaches a client.
func formatPosition(p Position) string {
	return p.UpdatedAt.UTC().Format(time.RFC3339Nano) + "," + p.ID
}

func parsePosition(v string) (*Position, error) {
	ts, id, ok := strings.Cut(v, ",")
	if !ok || !canonicalID(id) {
		return nil, ErrBadRef
	}
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return nil, err
	}
	return &Position{UpdatedAt: t.UTC(), ID: id}, nil
}

// memoHost remembers a Host's answers for one request, so a page of
// artifacts homed in a few projects costs a few authorization checks, not
// one per row. Answers do not outlive the request.
type memoHost struct {
	Host
	principal  *memoPrincipal
	permits    map[[2]string]bool
	authorized map[[2]string]bool
}

type memoPrincipal struct {
	kind, ref, home string
	ok              bool
}

func newMemoHost(h Host) *memoHost {
	return &memoHost{Host: h, permits: map[[2]string]bool{}, authorized: map[[2]string]bool{}}
}

func (m *memoHost) Principal(ctx context.Context) (string, string, string, bool) {
	if m.principal == nil {
		k, r, h, ok := m.Host.Principal(ctx)
		m.principal = &memoPrincipal{k, r, h, ok}
	}
	return m.principal.kind, m.principal.ref, m.principal.home, m.principal.ok
}

func (m *memoHost) Permits(ctx context.Context, scopeRef, permission string) bool {
	k := [2]string{scopeRef, permission}
	v, ok := m.permits[k]
	if !ok {
		v = m.Host.Permits(ctx, scopeRef, permission)
		m.permits[k] = v
	}
	return v
}

func (m *memoHost) Authorize(ctx context.Context, scopeRef, permission string) bool {
	k := [2]string{scopeRef, permission}
	v, ok := m.authorized[k]
	if !ok {
		v = m.Host.Authorize(ctx, scopeRef, permission)
		m.authorized[k] = v
	}
	return v
}

// listAccess says why the caller, who can read a, sees it: it owns a, the
// host lets it read a's home project, or a grant does. host memoizes, so
// the home project is asked once per request.
func listAccess(ctx context.Context, host Host, a *Artifact) string {
	kind, ref, _, _ := host.Principal(ctx)
	switch {
	case kind == a.OwnerKind && ref == a.OwnerRef:
		return AccessOwned
	case host.Authorize(ctx, a.ScopeRef, PermissionRead):
		return AccessProject
	default:
		return AccessShared
	}
}

// markDeletedScopes sets ScopeDeleted on the items whose home project no
// longer exists, when the host can tell (ScopeChecker), and CanManage on
// those the caller may move. While cross-project sharing is off no move
// can succeed, so CanManage stays false rather than offer one. It asks the
// host once per page, and reads the grants of the page's deleted-project
// rows with one store query, only if a row's decision needs them (the
// caller does not own it). A failed read fails the request.
func (s *Service) markDeletedScopes(ctx context.Context, b backend, items []ArtifactListItem) error {
	checker, ok := s.host.(ScopeChecker)
	if !ok || len(items) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var refs []string
	for _, it := range items {
		if it.ScopeKind == ScopeKindProject && !seen[it.ScopeRef] {
			seen[it.ScopeRef] = true
			refs = append(refs, it.ScopeRef)
		}
	}
	exists, err := checker.ScopesExist(ctx, refs)
	if err != nil {
		return err
	}
	var deleted []int
	for i := range items {
		it := &items[i]
		if it.ScopeKind != ScopeKindProject {
			continue
		}
		if e, known := exists[it.ScopeRef]; !known || e {
			continue
		}
		it.ScopeDeleted = true
		deleted = append(deleted, i)
	}
	if len(deleted) == 0 || !s.crossScopeAllowed(ctx) {
		return nil
	}
	// One page holds at most MaxListLimit rows, below MaxGrantsForIDs.
	var byID map[string][]Grant
	var loadErr error
	loaded := false
	grantsOf := func(id string) func() ([]Grant, error) {
		return func() ([]Grant, error) {
			if !loaded {
				loaded = true
				ids := make([]string, 0, len(deleted))
				for _, i := range deleted {
					ids = append(ids, items[i].ID)
				}
				byID, loadErr = b.store.ListGrantsFor(ctx, ids)
			}
			return byID[id], loadErr
		}
	}
	for _, i := range deleted {
		it := &items[i]
		if it.CanManage, err = s.canAdministerWith(ctx, it.src, grantsOf(it.ID)); err != nil {
			return err
		}
	}
	return nil
}

// reviewSummaryNoteMaxRunes caps the request note excerpt carried on
// ReviewStateSummary.Requested.Items (matches reviewExcerptMaxRunes in hub).
const reviewSummaryNoteMaxRunes = 240

// ReviewStateCount is one bucket of ReviewStateSummary: the count of matching
// readable artifacts within the maxListScan candidate budget, whether the scan
// budget ran out, and up to opts.Previews newest items.
type ReviewStateCount struct {
	Count  int
	Capped bool
	Items  []ArtifactListItem // newest first, len <= opts.Previews
}

// ReviewStateSummary returns the caller's three artifact-review numbers for
// the Inbox (inbox-cleanup design §7.2). Each count walks at most maxListScan
// candidates through collect (so every row passes canReadWith) and sets Capped
// when the scan budget ran out.
type ReviewStateSummary struct {
	ToAddress ReviewStateCount  // OwnedOnly && reviewOnLatest
	Requested ReviewStateCount  // open request addressed to me (requests gate on)
	Drafts    *ReviewStateCount // my saved drafts; nil when opts.Drafts is false
}

// ReviewSummaryOptions configures Service.ReviewStateSummary.
type ReviewSummaryOptions struct {
	Previews int
	Requests bool // hub passes experimentEnabled(ArtifactsReviewRequests)
	Drafts   bool // hub passes experimentEnabled(ArtifactsReviewDrafts)
}

// ReviewStateSummary returns the caller's ToAddress, Requested (when
// opts.Requests is true), and Drafts (when opts.Drafts is true) counts and
// previews. Each bucket runs through collect with the maxListScan candidate
// budget so every counted row passes canReadWith. Requested.Items carry
// ArtifactListItem.Request with the requester, requestedSeq, and cleaned note
// excerpt.
func (s *Service) ReviewStateSummary(ctx context.Context, opts ReviewSummaryOptions) (ReviewStateSummary, error) {
	if opts.Previews < 0 {
		opts.Previews = 0
	}
	b, ok := s.backend()
	if !ok {
		return ReviewStateSummary{}, ErrBackendUnavailable
	}
	host := newMemoHost(s.host)
	kind, ref, _, ok := host.Principal(ctx)
	if !ok {
		summary := ReviewStateSummary{
			ToAddress: ReviewStateCount{Items: []ArtifactListItem{}},
			Requested: ReviewStateCount{Items: []ArtifactListItem{}},
		}
		if opts.Drafts {
			summary.Drafts = &ReviewStateCount{Items: []ArtifactListItem{}}
		}
		return summary, nil
	}

	collectCount := func(q CandidateQuery) (ReviewStateCount, error) {
		all, next, err := s.collect(ctx, host, b, q, maxListScan)
		if err != nil {
			return ReviewStateCount{}, err
		}
		items := []ArtifactListItem{}
		if opts.Previews > 0 && len(all) > 0 {
			items = all[:min(len(all), opts.Previews)]
		}
		return ReviewStateCount{
			Count:  len(all),
			Capped: next != nil,
			Items:  items,
		}, nil
	}

	toAddress, err := collectCount(CandidateQuery{
		PrincipalKind:  kind,
		PrincipalRef:   ref,
		OwnedOnly:      true,
		ReviewOnLatest: true,
	})
	if err != nil {
		return ReviewStateSummary{}, err
	}

	var scopes []string
	if opts.Requests || opts.Drafts {
		rawScopes, err := host.MemberScopes(ctx)
		if err != nil {
			return ReviewStateSummary{}, err
		}
		scopes = candidateScopes(ctx, rawScopes)
	}

	requested := ReviewStateCount{Items: []ArtifactListItem{}}
	if opts.Requests {
		requested, err = collectCount(CandidateQuery{
			PrincipalKind:         kind,
			PrincipalRef:          ref,
			ScopeRefs:             scopes,
			RequestedOnly:         true,
			ReviewRequestsEnabled: true,
		})
		if err != nil {
			return ReviewStateSummary{}, err
		}
		if err := s.populateRequestedItems(ctx, b, kind, ref, requested.Items); err != nil {
			return ReviewStateSummary{}, err
		}
	}

	var drafts *ReviewStateCount
	if opts.Drafts {
		dc, err := collectCount(CandidateQuery{
			PrincipalKind:       kind,
			PrincipalRef:        ref,
			ScopeRefs:           scopes,
			DraftsOnly:          true,
			ReviewDraftsEnabled: true,
		})
		if err != nil {
			return ReviewStateSummary{}, err
		}
		drafts = &dc
	}

	return ReviewStateSummary{
		ToAddress: toAddress,
		Requested: requested,
		Drafts:    drafts,
	}, nil
}

// populateRequestedItems attaches Request metadata (requester, requestedSeq,
// cleaned note excerpt) to each item in ReviewStateSummary.Requested.Items in
// a single batched store query and a single display-name lookup.
func (s *Service) populateRequestedItems(ctx context.Context, b backend, reviewerKind, reviewerRef string, items []ArtifactListItem) error {
	if len(items) == 0 {
		return nil
	}
	reqByArt := make(map[string]ReviewRequest, len(items))
	for start := 0; start < len(items); start += MaxGrantsForIDs {
		end := min(start+MaxGrantsForIDs, len(items))
		ids := make([]string, 0, end-start)
		for _, it := range items[start:end] {
			ids = append(ids, it.ID)
		}
		batch, err := b.store.GetOpenReviewRequestsFor(ctx, ids, reviewerKind, reviewerRef)
		if err != nil {
			return err
		}
		for k, v := range batch {
			reqByArt[k] = v
		}
	}
	if len(reqByArt) == 0 {
		return nil
	}
	seenRefs := make(map[string]bool, 2*len(reqByArt))
	refs := make([]string, 0, 2*len(reqByArt))
	addRef := func(r string) {
		if r != "" && !seenRefs[r] {
			seenRefs[r] = true
			refs = append(refs, r)
		}
	}
	for _, rr := range reqByArt {
		addRef(PrincipalRef(rr.ReviewerKind, rr.ReviewerRef))
		addRef(PrincipalRef(rr.RequesterKind, rr.RequesterRef))
	}
	names := s.principalDisplayNames(ctx, refs)
	if names == nil {
		names = map[string]string{}
	}
	for i := range items {
		rr, ok := reqByArt[items[i].ID]
		if !ok {
			continue
		}
		info := s.reviewRequestInfo(ctx, rr, names)
		info.Note = plaintext.Clean(rr.Note, reviewSummaryNoteMaxRunes)
		items[i].Request = &info
	}
	return nil
}

// ReadableArtifacts returns the ArtifactInfo for each artifact ID in ids that
// exists, is live, unexpired, not an attachment, and readable by the caller of
// ctx under the same read check as GET /api/v1/artifacts/{id} (canReadWith).
// At most maxListScan unique canonical IDs (in caller order) are inspected;
// capped is true when additional unique canonical IDs were truncated. Both
// artifact rows (GetArtifacts) and grants (grantsWindow) are loaded in batch
// and host checks are memoized for the duration of the call.
func (s *Service) ReadableArtifacts(ctx context.Context, ids []string) (map[string]ArtifactInfo, bool, error) {
	out := make(map[string]ArtifactInfo)
	if len(ids) == 0 {
		return out, false, nil
	}
	b, ok := s.backend()
	if !ok {
		return nil, false, ErrBackendUnavailable
	}
	host := newMemoHost(s.host)
	if _, _, _, ok := host.Principal(ctx); !ok {
		return out, false, nil
	}

	limit := min(maxListScan, MaxGrantsForIDs)
	seen := make(map[string]bool, min(len(ids), limit))
	unique := make([]string, 0, min(len(ids), limit))
	capped := false
	for _, id := range ids {
		if seen[id] || !canonicalID(id) {
			continue
		}
		if len(unique) >= limit {
			capped = true
			break
		}
		seen[id] = true
		unique = append(unique, id)
	}
	if len(unique) == 0 {
		return out, false, nil
	}

	byID, err := b.store.GetArtifacts(ctx, unique)
	if err != nil {
		return nil, false, err
	}
	candidates := make([]Candidate, 0, len(byID))
	for _, id := range unique {
		a, found := byID[id]
		if !found || IsAttachmentScope(a.ScopeKind) {
			continue
		}
		candidates = append(candidates, Candidate{Artifact: *a})
	}
	if len(candidates) == 0 {
		return out, capped, nil
	}

	now := s.now()
	grants := newGrantsWindow(ctx, b.store, candidates, min(max(len(candidates), grantWindowMin), MaxGrantsForIDs))
	for i := range candidates {
		a := &candidates[i].Artifact
		readable := canReadWithAt(ctx, host, a, now, func() ([]Grant, error) { return grants.forRow(i) })
		if grants.err != nil {
			return nil, false, grants.err
		}
		if readable {
			out[a.ID] = artifactInfo(a)
		}
	}
	return out, capped, nil
}

// inboxHintsActive reports whether the host implements InboxNotifier and
// currently has inbox invalidation hints enabled.
func (s *Service) inboxHintsActive(ctx context.Context) bool {
	n, ok := s.host.(InboxNotifier)
	return ok && n.InboxHintsActive(ctx)
}

// notifyInboxChanged tells the host, when it implements InboxNotifier and
// InboxHintsActive is true, that userID's artifact-reviews inbox may have
// changed.
func (s *Service) notifyInboxChanged(ctx context.Context, userID string) {
	if userID == "" {
		return
	}
	if n, ok := s.host.(InboxNotifier); ok && n.InboxHintsActive(ctx) {
		n.InboxChanged(ctx, userID)
	}
}
