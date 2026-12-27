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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

const (
	findAppSegment      = "find-app"
	maxFindAppBodyBytes = 4 * 1024
	maxFindAppRunes     = 128
	findAppMaxMatches   = 10

	FindAppStatusNone       = "none"
	FindAppStatusUnique     = "unique"
	FindAppStatusMultiple   = "multiple"
	FindAppStatusIncomplete = "incomplete"
)

// Variables so tests can lower page size, page cap, or timeout to exercise
// multi-page traversal and interrupted searches deterministically.
var (
	findAppPageSize = 200
	findAppMaxPages = 50
	findAppTimeout  = 5 * time.Second
)

// AppPublisherKey identifies an authorized app candidate's publishing agent and
// home project for batch metadata lookup.
type AppPublisherKey struct {
	AgentID   string
	ProjectID string
}

// AppPublisherInfo holds disclosable publisher labels for a live agent in its
// home project. Empty fields indicate undisclosable labels.
type AppPublisherInfo struct {
	Name string
	Slug string
}

// AppDiscoveryHost is implemented by the Hub's artifactHost to resolve
// disclosable publisher (agent name/slug) and home-project names in batches
// for authorized app candidates. Any returned error aborts the search so
// lookup failures never silently promote remaining rows.
type AppDiscoveryHost interface {
	LookupAppPublishers(ctx context.Context, keys []AppPublisherKey) (map[AppPublisherKey]AppPublisherInfo, error)
	LookupAppProjects(ctx context.Context, projectIDs []string) (map[string]string, error)
}

// FindAppRequest is the closed request body for POST /api/v1/artifacts/find-app.
type FindAppRequest struct {
	Query     string `json:"query,omitempty"`
	Publisher string `json:"publisher,omitempty"`
	ProjectID string `json:"project_id,omitempty"`
	Latest    bool   `json:"latest,omitempty"`
	Browse    bool   `json:"browse,omitempty"`
}

// FindAppMatch is one readable current-version interactive app candidate.
type FindAppMatch struct {
	ArtifactID         string `json:"artifact_id"`
	Seq                int    `json:"seq"`
	Title              string `json:"title,omitempty"`
	Publisher          string `json:"publisher,omitempty"`
	Project            string `json:"project,omitempty"`
	PublishedAt        string `json:"published_at"`
	PreferredPlacement string `json:"preferred_placement,omitempty"`
}

// FindAppOpenArgs carries the exact pinned pair for open_app when status is unique.
type FindAppOpenArgs struct {
	ArtifactID string `json:"artifact_id"`
	Seq        int    `json:"seq"`
}

// FindAppResponse is the structured response for POST /api/v1/artifacts/find-app.
type FindAppResponse struct {
	Status    string           `json:"status"`
	Matches   []FindAppMatch   `json:"matches"`
	Truncated bool             `json:"truncated"`
	OpenArgs  *FindAppOpenArgs `json:"open_args,omitempty"`
}

// DecodeFindAppRequest strictly validates a closed JSON object for find_app.
// It rejects unknown keys, duplicate keys, null values, invalid types, control
// characters, empty supplied strings, overlong strings, queries without
// searchable characters, non-canonical project UUIDs, browse combined with
// filters/latest, and empty filterless calls.
func DecodeFindAppRequest(raw []byte) (FindAppRequest, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return FindAppRequest{}, errors.New("request body must be a JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return FindAppRequest{}, errors.New("request body must be valid JSON")
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return FindAppRequest{}, errors.New("request body must be a JSON object")
	}

	var (
		req          FindAppRequest
		seen         = map[string]bool{}
		hasQuery     bool
		hasPublisher bool
		hasProjectID bool
		hasLatest    bool
	)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return FindAppRequest{}, errors.New("malformed JSON object")
		}
		key, ok := keyTok.(string)
		if !ok {
			return FindAppRequest{}, errors.New("malformed JSON key")
		}
		if seen[key] {
			return FindAppRequest{}, fmt.Errorf("duplicate field %q", key)
		}
		seen[key] = true

		var valRaw json.RawMessage
		if err := dec.Decode(&valRaw); err != nil {
			return FindAppRequest{}, fmt.Errorf("invalid value for field %q", key)
		}
		valTrim := bytes.TrimSpace(valRaw)
		if bytes.Equal(valTrim, []byte("null")) {
			return FindAppRequest{}, fmt.Errorf("field %q must not be null", key)
		}

		switch key {
		case "query":
			s, err := decodeStrictStringField("query", valTrim)
			if err != nil {
				return FindAppRequest{}, err
			}
			if _, compact := normalizeSearchText(s); compact == "" || !hasSearchableRune(s) {
				return FindAppRequest{}, errors.New("query must contain searchable characters")
			}
			req.Query = s
			hasQuery = true
		case "publisher":
			s, err := decodeStrictStringField("publisher", valTrim)
			if err != nil {
				return FindAppRequest{}, err
			}
			req.Publisher = s
			hasPublisher = true
		case "project_id":
			s, err := decodeStrictStringField("project_id", valTrim)
			if err != nil {
				return FindAppRequest{}, err
			}
			if !canonicalID(s) {
				return FindAppRequest{}, errors.New("project_id must be a canonical lowercase UUID")
			}
			req.ProjectID = s
			hasProjectID = true
		case "latest":
			var b bool
			if err := json.Unmarshal(valTrim, &b); err != nil {
				return FindAppRequest{}, errors.New("latest must be a boolean")
			}
			req.Latest = b
			hasLatest = true
		case "browse":
			var b bool
			if err := json.Unmarshal(valTrim, &b); err != nil {
				return FindAppRequest{}, errors.New("browse must be a boolean")
			}
			req.Browse = b
		default:
			return FindAppRequest{}, fmt.Errorf("unknown field %q", key)
		}
	}
	if _, err := dec.Token(); err != nil {
		return FindAppRequest{}, errors.New("malformed JSON object")
	}
	if extra, err := dec.Token(); err != io.EOF || extra != nil {
		return FindAppRequest{}, errors.New("unexpected trailing JSON data")
	}

	if req.Browse {
		if hasQuery || hasPublisher || hasLatest {
			return FindAppRequest{}, errors.New("browse mode cannot be combined with query, publisher, or latest")
		}
		return req, nil
	}
	if !hasQuery && !hasPublisher && !hasProjectID {
		return FindAppRequest{}, errors.New("at least one of query, publisher, or project_id is required unless browse is true")
	}
	return req, nil
}

func decodeStrictStringField(name string, raw []byte) (string, error) {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", fmt.Errorf("%s must be a string", name)
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return "", fmt.Errorf("%s must not contain control characters", name)
		}
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return "", fmt.Errorf("%s must not be empty", name)
	}
	if utf8.RuneCountInString(s) > maxFindAppRunes {
		return "", fmt.Errorf("%s must be at most %d characters", name, maxFindAppRunes)
	}
	return s, nil
}

func isSearchSeparator(r rune) bool {
	return unicode.IsSpace(r) || unicode.Is(unicode.Dash, r) || r == '_'
}

func hasSearchableRune(s string) bool {
	folded := cases.Fold().String(norm.NFKC.String(s))
	for _, r := range folded {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			return true
		}
	}
	return false
}

// normalizeSearchText applies NFKC normalization and Unicode case folding, then
// returns (collapsed, compact) where collapsed turns separator runs into single
// spaces and compact strips separators altogether. All other punctuation is
// preserved verbatim as literal text.
func normalizeSearchText(s string) (collapsed, compact string) {
	folded := cases.Fold().String(norm.NFKC.String(s))
	var colBuf, cmpBuf strings.Builder
	colBuf.Grow(len(folded))
	cmpBuf.Grow(len(folded))
	inSep := false
	for _, r := range folded {
		if isSearchSeparator(r) {
			if colBuf.Len() > 0 {
				inSep = true
			}
			continue
		}
		if inSep {
			colBuf.WriteByte(' ')
			inSep = false
		}
		colBuf.WriteRune(r)
		cmpBuf.WriteRune(r)
	}
	return colBuf.String(), cmpBuf.String()
}

func normalizePublisherLabel(s string) string {
	return cases.Fold().String(norm.NFKC.String(strings.TrimSpace(s)))
}

func matchesQueryText(title, key, queryCollapsed, queryCompact string) bool {
	if queryCollapsed == "" && queryCompact == "" {
		return true
	}
	for _, field := range []string{title, key} {
		if field == "" {
			continue
		}
		fc, fcmp := normalizeSearchText(field)
		if queryCollapsed != "" && strings.Contains(fc, queryCollapsed) {
			return true
		}
		if queryCompact != "" && strings.Contains(fcmp, queryCompact) {
			return true
		}
	}
	return false
}

func matchesPublisherInfo(info AppPublisherInfo, foldedPublisher string) bool {
	if foldedPublisher == "" {
		return true
	}
	if info.Name != "" && normalizePublisherLabel(info.Name) == foldedPublisher {
		return true
	}
	if info.Slug != "" && normalizePublisherLabel(info.Slug) == foldedPublisher {
		return true
	}
	return false
}

// handleFindApp serves POST /api/v1/artifacts/find-app: viewer-scoped,
// read-only discovery of current-version interactive apps.
func (s *Service) handleFindApp(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w, http.MethodPost)
		return
	}
	ctx := r.Context()
	kind, ref, _, ok := s.host.Principal(ctx)
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	if !s.appFeatureEnabled(ctx) {
		writeNotFound(w)
		return
	}
	b, ok := s.backend()
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "artifact storage is not configured")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxFindAppBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body too large")
			return
		}
		writeError(w, http.StatusBadRequest, "bad_request", "could not read request body")
		return
	}
	req, err := DecodeFindAppRequest(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}

	host := newMemoHost(s.host)
	scopes, err := host.MemberScopes(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: find-app member scopes failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not search apps")
		return
	}
	scopes = candidateScopes(ctx, scopes)

	discHost, hasDiscHost := s.host.(AppDiscoveryHost)
	if req.Publisher != "" && !hasDiscHost {
		slog.ErrorContext(ctx, "artifacts: find-app publisher lookup unavailable")
		writeError(w, http.StatusInternalServerError, "internal", "could not resolve app publishers")
		return
	}

	var queryCollapsed, queryCompact string
	if req.Query != "" {
		queryCollapsed, queryCompact = normalizeSearchText(req.Query)
	}
	foldedPublisher := ""
	if req.Publisher != "" {
		foldedPublisher = normalizePublisherLabel(req.Publisher)
	}

	now := s.now()
	pageSize := max(findAppPageSize, 1)
	maxPages := max(findAppMaxPages, 1)
	timeout := findAppTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	scanCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	acc := newFindAppAccumulator(req, findAppMaxMatches)
	seen := make(map[string]struct{})
	pubCache := make(map[AppPublisherKey]AppPublisherInfo)
	incomplete := false

	scanErr := b.store.WithReadSnapshot(scanCtx, func(snap Store) error {
		var after *Position
		for page := 0; page < maxPages; page++ {
			if scanCtx.Err() != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				incomplete = true
				return nil
			}
			rows, err := snap.ListAppCandidates(scanCtx, AppCandidateQuery{
				PrincipalKind: kind,
				PrincipalRef:  ref,
				ScopeRefs:     scopes,
				HomeScope:     req.ProjectID,
				After:         after,
				Limit:         pageSize,
				Now:           now,
			})
			if err != nil {
				if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
					incomplete = true
					return nil
				}
				return err
			}
			if len(rows) == 0 {
				return nil
			}
			lastRow := rows[len(rows)-1]
			after = &Position{UpdatedAt: lastRow.UpdatedAt, ID: lastRow.ID}

			// Evaluate canReadWithAt with batched grant loading before any
			// matching, publisher lookup, or visible indicator update.
			grants := newAppGrantsWindow(scanCtx, snap, rows, max(min(len(rows), MaxGrantsForIDs), grantWindowMin))
			var readable []AppCandidate
			for i := range rows {
				c := &rows[i]
				if _, dup := seen[c.ID]; dup {
					continue
				}
				seen[c.ID] = struct{}{}
				ok := canReadWithAt(scanCtx, host, &c.Artifact, now, func() ([]Grant, error) {
					return grants.forRow(i)
				})
				if grants.err != nil {
					if errors.Is(grants.err, context.DeadlineExceeded) && ctx.Err() == nil {
						incomplete = true
						return nil
					}
					return grants.err
				}
				if !ok {
					continue
				}
				if req.Query != "" && !matchesQueryText(c.Title, c.Key, queryCollapsed, queryCompact) {
					continue
				}
				readable = append(readable, *c)
			}
			if scanCtx.Err() != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				incomplete = true
				return nil
			}

			if len(readable) > 0 && hasDiscHost {
				var missing []AppPublisherKey
				missingSeen := make(map[AppPublisherKey]struct{})
				for i := range readable {
					pk := AppPublisherKey{AgentID: readable[i].OwnerRef, ProjectID: readable[i].ScopeRef}
					if _, cached := pubCache[pk]; cached {
						continue
					}
					if _, dup := missingSeen[pk]; dup {
						continue
					}
					missingSeen[pk] = struct{}{}
					missing = append(missing, pk)
				}
				if len(missing) > 0 {
					resolved, err := discHost.LookupAppPublishers(scanCtx, missing)
					if err != nil {
						if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
							incomplete = true
							return nil
						}
						return fmt.Errorf("publisher lookup failed: %w", err)
					}
					for _, pk := range missing {
						pubCache[pk] = resolved[pk]
					}
				}
			}

			for i := range readable {
				c := &readable[i]
				pk := AppPublisherKey{AgentID: c.OwnerRef, ProjectID: c.ScopeRef}
				info := pubCache[pk]
				if req.Publisher != "" && !matchesPublisherInfo(info, foldedPublisher) {
					continue
				}
				pubDisplay := info.Name
				if pubDisplay == "" {
					pubDisplay = info.Slug
				}
				acc.add(appMatchCandidate{
					ArtifactID:         c.ID,
					Seq:                c.CurrentSeq,
					Title:              c.Title,
					Publisher:          pubDisplay,
					OwnerAgentID:       c.OwnerRef,
					ProjectID:          c.ScopeRef,
					EnabledAt:          c.EnabledAt,
					PreferredPlacement: c.PreferredPlacement,
				})
			}

			if len(rows) < pageSize {
				return nil
			}
			if page == maxPages-1 {
				incomplete = true
				return nil
			}
		}
		return nil
	})
	if scanErr != nil {
		slog.ErrorContext(ctx, "artifacts: find-app failed", "error", scanErr)
		writeError(w, http.StatusInternalServerError, "internal", "could not search apps")
		return
	}

	resp, selected := acc.finalize(incomplete)
	if len(selected) > 0 && hasDiscHost {
		projectIDs := make([]string, 0, len(selected))
		projSeen := make(map[string]struct{}, len(selected))
		for _, m := range selected {
			if m.ProjectID == "" {
				continue
			}
			if _, ok := projSeen[m.ProjectID]; ok {
				continue
			}
			projSeen[m.ProjectID] = struct{}{}
			projectIDs = append(projectIDs, m.ProjectID)
		}
		if len(projectIDs) > 0 {
			projNames, err := discHost.LookupAppProjects(ctx, projectIDs)
			if err != nil {
				slog.ErrorContext(ctx, "artifacts: find-app project lookup failed", "error", err)
				writeError(w, http.StatusInternalServerError, "internal", "could not resolve project names")
				return
			}
			for i := range resp.Matches {
				if name := projNames[selected[i].ProjectID]; name != "" {
					resp.Matches[i].Project = name
				}
			}
		}
	}

	writeJSON(w, http.StatusOK, resp)
}

// appGrantsWindow batches ListGrantsFor calls across a page of AppCandidates.
type appGrantsWindow struct {
	ctx  context.Context
	st   Store
	rows []AppCandidate
	size int
	end  int
	byID map[string][]Grant
	err  error
}

func newAppGrantsWindow(ctx context.Context, st Store, rows []AppCandidate, size int) *appGrantsWindow {
	return &appGrantsWindow{ctx: ctx, st: st, rows: rows, size: max(size, 1)}
}

func (w *appGrantsWindow) forRow(i int) ([]Grant, error) {
	if w.err != nil {
		return nil, w.err
	}
	if i >= w.end {
		hi := min(i+w.size, len(w.rows))
		ids := make([]string, hi-i)
		for j := i; j < hi; j++ {
			ids[j-i] = w.rows[j].ID
		}
		w.byID, w.err = w.st.ListGrantsFor(w.ctx, ids)
		if w.err != nil {
			return nil, w.err
		}
		w.end = hi
	}
	return w.byID[w.rows[i].ID], nil
}

type appMatchCandidate struct {
	ArtifactID         string
	Seq                int
	Title              string
	Publisher          string
	OwnerAgentID       string
	ProjectID          string
	EnabledAt          time.Time
	PreferredPlacement string
}

func appCandidateBetter(a, b appMatchCandidate) bool {
	if !a.EnabledAt.Equal(b.EnabledAt) {
		return a.EnabledAt.After(b.EnabledAt)
	}
	return a.ArtifactID < b.ArtifactID
}

type findAppAccumulator struct {
	req            FindAppRequest
	cap            int
	totalMatched   int
	top            []appMatchCandidate
	hasBest        bool
	bestTime       time.Time
	bestTies       []appMatchCandidate
	bestTieCount   int
	pubBest        map[string]appMatchCandidate
	morePublishers bool
}

func newFindAppAccumulator(req FindAppRequest, limit int) *findAppAccumulator {
	acc := &findAppAccumulator{
		req: req,
		cap: max(limit, 1),
	}
	if req.Publisher != "" {
		acc.pubBest = make(map[string]appMatchCandidate)
	}
	return acc
}

func (a *findAppAccumulator) add(c appMatchCandidate) {
	a.totalMatched++
	a.top = insertBoundedCandidate(a.top, c, a.cap, appCandidateBetter)

	if a.req.Latest {
		switch {
		case !a.hasBest || c.EnabledAt.After(a.bestTime):
			a.hasBest = true
			a.bestTime = c.EnabledAt
			a.bestTieCount = 1
			a.bestTies = []appMatchCandidate{c}
		case c.EnabledAt.Equal(a.bestTime):
			a.bestTieCount++
			a.bestTies = insertBoundedCandidate(a.bestTies, c, a.cap, appCandidateBetter)
		}
	}

	if a.pubBest != nil {
		if existing, ok := a.pubBest[c.OwnerAgentID]; ok {
			if appCandidateBetter(c, existing) {
				a.pubBest[c.OwnerAgentID] = c
			}
		} else if len(a.pubBest) < a.cap {
			a.pubBest[c.OwnerAgentID] = c
		} else {
			a.morePublishers = true
			// Replace the worst publisher representative if c is newer/better.
			var worstID string
			var worst appMatchCandidate
			first := true
			for pid, rep := range a.pubBest {
				if first || appCandidateBetter(worst, rep) {
					worstID = pid
					worst = rep
					first = false
				}
			}
			if !first && appCandidateBetter(c, worst) {
				delete(a.pubBest, worstID)
				a.pubBest[c.OwnerAgentID] = c
			}
		}
	}
}

func insertBoundedCandidate(list []appMatchCandidate, c appMatchCandidate, capLimit int, better func(a, b appMatchCandidate) bool) []appMatchCandidate {
	idx := len(list)
	for i := range list {
		if better(c, list[i]) {
			idx = i
			break
		}
	}
	if idx >= capLimit {
		return list
	}
	if len(list) < capLimit {
		list = append(list, appMatchCandidate{})
	}
	copy(list[idx+1:], list[idx:])
	list[idx] = c
	return list
}

func (a *findAppAccumulator) buildPublisherBalancedMatches() []appMatchCandidate {
	reps := make([]appMatchCandidate, 0, len(a.pubBest))
	for _, rep := range a.pubBest {
		reps = append(reps, rep)
	}
	slices.SortFunc(reps, func(x, y appMatchCandidate) int {
		if appCandidateBetter(x, y) {
			return -1
		}
		if appCandidateBetter(y, x) {
			return 1
		}
		return 0
	})
	if len(reps) > a.cap {
		reps = reps[:a.cap]
	}
	chosen := make(map[string]struct{}, len(reps))
	for _, r := range reps {
		chosen[r.ArtifactID] = struct{}{}
	}
	out := append([]appMatchCandidate(nil), reps...)
	for _, c := range a.top {
		if len(out) >= a.cap {
			break
		}
		if _, ok := chosen[c.ArtifactID]; ok {
			continue
		}
		chosen[c.ArtifactID] = struct{}{}
		out = append(out, c)
	}
	slices.SortFunc(out, func(x, y appMatchCandidate) int {
		if appCandidateBetter(x, y) {
			return -1
		}
		if appCandidateBetter(y, x) {
			return 1
		}
		return 0
	})
	return out
}

func (a *findAppAccumulator) finalize(incomplete bool) (FindAppResponse, []appMatchCandidate) {
	if incomplete {
		return FindAppResponse{
			Status:    FindAppStatusIncomplete,
			Matches:   []FindAppMatch{},
			Truncated: true,
		}, nil
	}
	if a.totalMatched == 0 {
		return FindAppResponse{
			Status:    FindAppStatusNone,
			Matches:   []FindAppMatch{},
			Truncated: false,
		}, nil
	}
	if a.req.Browse {
		return FindAppResponse{
			Status:    FindAppStatusMultiple,
			Matches:   candidatesToMatches(a.top),
			Truncated: a.totalMatched > len(a.top),
		}, a.top
	}

	multiPublisher := a.pubBest != nil && (len(a.pubBest) > 1 || a.morePublishers)

	if a.req.Latest {
		if multiPublisher {
			selected := a.buildPublisherBalancedMatches()
			return FindAppResponse{
				Status:    FindAppStatusMultiple,
				Matches:   candidatesToMatches(selected),
				Truncated: a.totalMatched > len(selected),
			}, selected
		}
		if a.bestTieCount == 1 && len(a.bestTies) == 1 {
			winner := a.bestTies[0]
			selected := []appMatchCandidate{winner}
			return FindAppResponse{
				Status:    FindAppStatusUnique,
				Matches:   candidatesToMatches(selected),
				Truncated: false,
				OpenArgs: &FindAppOpenArgs{
					ArtifactID: winner.ArtifactID,
					Seq:        winner.Seq,
				},
			}, selected
		}
		return FindAppResponse{
			Status:    FindAppStatusMultiple,
			Matches:   candidatesToMatches(a.bestTies),
			Truncated: a.bestTieCount > len(a.bestTies),
		}, a.bestTies
	}

	if a.totalMatched == 1 && len(a.top) == 1 {
		winner := a.top[0]
		selected := []appMatchCandidate{winner}
		return FindAppResponse{
			Status:    FindAppStatusUnique,
			Matches:   candidatesToMatches(selected),
			Truncated: false,
			OpenArgs: &FindAppOpenArgs{
				ArtifactID: winner.ArtifactID,
				Seq:        winner.Seq,
			},
		}, selected
	}

	selected := a.top
	if multiPublisher {
		selected = a.buildPublisherBalancedMatches()
	}
	return FindAppResponse{
		Status:    FindAppStatusMultiple,
		Matches:   candidatesToMatches(selected),
		Truncated: a.totalMatched > len(selected),
	}, selected
}

func candidatesToMatches(in []appMatchCandidate) []FindAppMatch {
	out := make([]FindAppMatch, len(in))
	for i, c := range in {
		out[i] = FindAppMatch{
			ArtifactID:         c.ArtifactID,
			Seq:                c.Seq,
			Title:              c.Title,
			Publisher:          c.Publisher,
			PublishedAt:        c.EnabledAt.UTC().Format(time.RFC3339Nano),
			PreferredPlacement: c.PreferredPlacement,
		}
	}
	return out
}
