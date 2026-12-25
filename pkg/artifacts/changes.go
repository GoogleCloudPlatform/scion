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
	"net/http"
	"strconv"
	"strings"
)

// FeatureLiveRefresh is the server-side experiment for live version detection
// and safe in-place hot reload of versioned artifacts (ptone/scion#12794).
const FeatureLiveRefresh = "hub.artifacts_live_refresh"

const changesSegment = "changes"

// VersionFinalizedEvent is emitted to the host after a version commit advances
// artifact.current_seq on an existing artifact.
type VersionFinalizedEvent struct {
	ArtifactID string
	CurrentSeq int
}

// ArtifactChangesStreamRequest carries the validated parameters for
// GET /api/v1/artifacts/{id}/changes?afterSeq=N.
type ArtifactChangesStreamRequest struct {
	Artifact       *Artifact
	PrincipalKey   string
	AfterSeq       int
	InitialSeq     int
	Reauthorize    func(context.Context) (bool, error)
	ReadCurrentSeq func(context.Context) (int, error)
}

// SetVersionFinalizedHook installs a host callback invoked after a version
// commit advances artifact.current_seq on an existing artifact (used to wake
// local SSE watchers immediately).
func (s *Service) SetVersionFinalizedHook(fn func(context.Context, VersionFinalizedEvent)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.versionFinalizedHook = fn
}

// SetArtifactChangesHandler installs the host SSE stream handler for
// GET /api/v1/artifacts/{id}/changes.
func (s *Service) SetArtifactChangesHandler(fn func(http.ResponseWriter, *http.Request, ArtifactChangesStreamRequest)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.artifactChangesHandler = fn
}

func (s *Service) notifyVersionFinalized(ctx context.Context, artifactID string, currentSeq int) {
	s.mu.RLock()
	hook := s.versionFinalizedHook
	s.mu.RUnlock()
	if hook != nil {
		hook(ctx, VersionFinalizedEvent{
			ArtifactID: artifactID,
			CurrentSeq: currentSeq,
		})
	}
}

// parseNonNegativeInt parses a strict base-10 non-negative integer containing
// only ASCII digits (no sign, whitespace, or non-digit characters).
func parseNonNegativeInt(raw string) (int, bool) {
	if raw == "" {
		return 0, false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(raw)
	return n, err == nil && n >= 0
}

func (s *Service) handleArtifactChanges(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()
	if !s.featureEnabled(ctx, FeatureLiveRefresh) {
		writeError(w, http.StatusNotFound, "experiment_disabled", "artifact live refresh is not enabled")
		return
	}
	_, a, ok := s.readableArtifact(w, r, id)
	if !ok {
		return
	}
	if IsAttachmentScope(a.ScopeKind) {
		writeNotFound(w)
		return
	}

	var afterSeq int
	q := r.URL.Query()
	if q.Has("afterSeq") {
		n, valid := parseNonNegativeInt(q.Get("afterSeq"))
		if !valid {
			writeError(w, http.StatusBadRequest, "invalid_after_seq", "afterSeq must be a non-negative integer")
			return
		}
		afterSeq = n
	}
	if rawLastID := strings.TrimSpace(r.Header.Get("Last-Event-ID")); rawLastID != "" {
		if n, valid := parseNonNegativeInt(rawLastID); valid && n > afterSeq {
			afterSeq = n
		}
	}

	s.mu.RLock()
	handler := s.artifactChangesHandler
	s.mu.RUnlock()
	if handler == nil {
		writeError(w, http.StatusServiceUnavailable, "streaming_unavailable", "live artifact changes stream is not configured")
		return
	}

	reauth := func(rctx context.Context) (bool, error) {
		if !s.featureEnabled(rctx, FeatureLiveRefresh) {
			return false, nil
		}
		curBackend, ok := s.backend()
		if !ok {
			return false, nil
		}
		curArt, err := curBackend.store.GetArtifact(rctx, a.ID)
		if errors.Is(err, ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if IsAttachmentScope(curArt.ScopeKind) {
			return false, nil
		}
		return s.canReadErr(rctx, curBackend, curArt)
	}
	readCurrentSeq := func(rctx context.Context) (int, error) {
		curBackend, ok := s.backend()
		if !ok {
			return 0, ErrNotFound
		}
		curArt, err := curBackend.store.GetArtifact(rctx, a.ID)
		if err != nil {
			return 0, err
		}
		if IsAttachmentScope(curArt.ScopeKind) {
			return 0, ErrNotFound
		}
		if curArt.ExpiresAt != nil && !s.now().Before(*curArt.ExpiresAt) {
			return 0, ErrNotFound
		}
		return curArt.CurrentSeq, nil
	}

	pKind, pRef, _, _ := s.host.Principal(ctx)
	handler(w, r, ArtifactChangesStreamRequest{
		Artifact:       a,
		PrincipalKey:   PrincipalRef(pKind, pRef),
		AfterSeq:       afterSeq,
		InitialSeq:     a.CurrentSeq,
		Reauthorize:    reauth,
		ReadCurrentSeq: readCurrentSeq,
	})
}
