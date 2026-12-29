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

package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
)

// ArtifactSummary is the minimal artifact metadata read from
// GET /api/v1/artifacts/{id} to verify read authority and construct an
// authenticated Scion web fallback link. It never carries view capabilities,
// bindings, credentials, or private payloads.
type ArtifactSummary struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	ScopeKind  string `json:"scopeKind"`
	ScopeRef   string `json:"scopeRef"`
	CurrentSeq int    `json:"currentSeq"`
}

// AppLoadRequest is the request body sent to POST /api/v1/artifacts/{id}/app/load.
type AppLoadRequest struct {
	Seq          int      `json:"seq,omitempty"`
	MountID      string   `json:"mountId"`
	Surface      string   `json:"surface"`
	Capabilities []string `json:"capabilities,omitempty"`
}

// ArtifactVersionFile describes one file in a ready artifact version.
type ArtifactVersionFile struct {
	Path      string `json:"path"`
	Size      int64  `json:"size"`
	MediaType string `json:"mediaType,omitempty"`
	Digest    string `json:"digest,omitempty"`
}

// ArtifactVersionDetail is the minimal version inventory read from
// GET /api/v1/artifacts/{id}/versions/{seq} for adapter-side srcdoc inlining.
type ArtifactVersionDetail struct {
	Seq       int                   `json:"seq"`
	EntryPath string                `json:"entryPath"`
	Files     []ArtifactVersionFile `json:"files"`
}

// AppLoadResult is the response body returned by POST /api/v1/artifacts/{id}/app/load.
// Binding, ownerAvailability, authoredBundle, and state snapshot fields are kept out of
// model-visible tool text, StructuredContent, and logs.
type AppLoadResult struct {
	Seq               int                    `json:"seq"`
	OwnerDisplayName  string                 `json:"ownerDisplayName,omitempty"`
	OwnerAvailability string                 `json:"ownerAvailability,omitempty"`
	Digest            string                 `json:"digest,omitempty"`
	Actions           json.RawMessage        `json:"actions"`
	Enabled           bool                   `json:"enabled"`
	Binding           string                 `json:"binding,omitempty"`
	ExpiresAt         string                 `json:"expiresAt,omitempty"`
	StateScope        string                 `json:"stateScope,omitempty"`
	State             json.RawMessage        `json:"state,omitempty"`
	StateRevision     int                    `json:"stateRevision,omitempty"`
	AuthoredBundle    *AuthoredBundlePayload `json:"authoredBundle,omitempty"`
}

// AppCreateRequestInput is the request body sent to POST /api/v1/artifacts/{id}/app/requests.
type AppCreateRequestInput struct {
	Binding     string         `json:"binding"`
	MountID     string         `json:"mountId"`
	OperationID string         `json:"operationId"`
	Action      string         `json:"action"`
	Input       map[string]any `json:"input"`
}

// AppCreateRequestResult is the response body returned by POST /api/v1/artifacts/{id}/app/requests.
type AppCreateRequestResult struct {
	ID       string `json:"id"`
	Seq      int    `json:"seq"`
	State    string `json:"state"`
	Revision int    `json:"revision"`
	Deadline string `json:"deadline"`
}

// AppRecentChecksItem is the minimal private metadata projection for a single
// viewer request returned under _meta["scion/app"].requests by app_recent_checks.
// It intentionally omits result payloads, raw errors, deadlines, completion
// timestamps, inputs, cursors, and viewer identities.
type AppRecentChecksItem struct {
	ID        string `json:"id"`
	Seq       int    `json:"seq"`
	Action    string `json:"action"`
	State     string `json:"state"`
	Revision  int    `json:"revision"`
	CreatedAt string `json:"createdAt"`
}

// AppRecentChecksResult is the private metadata payload delivered under
// _meta["scion/app"] by app_recent_checks.
type AppRecentChecksResult struct {
	Requests []AppRecentChecksItem `json:"requests"`
}

// AppWaitResult is the response body returned by GET /api/v1/artifacts/{id}/app/requests/{reqID}/wait
// when the request revision has advanced (HTTP 200). Result is private to the
// requesting viewer and is kept out of model-visible tool text and logs.
type AppWaitResult struct {
	ID          string          `json:"id"`
	Seq         int             `json:"seq"`
	Action      string          `json:"action"`
	State       string          `json:"state"`
	Revision    int             `json:"revision"`
	CreatedAt   string          `json:"createdAt"`
	Deadline    string          `json:"deadline"`
	CompletedAt string          `json:"completedAt,omitempty"`
	Result      json.RawMessage `json:"result,omitempty"`
	Error       string          `json:"error,omitempty"`
}

func (b *hubBackend) doAuthenticatedHubRequest(ctx context.Context, c Credential, method, path string, body io.Reader) (*http.Response, error) {
	if b.transportAuthErr != nil {
		return nil, b.transportAuthErr
	}
	endpoint := strings.TrimRight(b.baseURL, "/") + path
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if err := (&credentialAuthenticator{cred: c}).ApplyAuth(req); err != nil {
		return nil, err
	}
	if b.transportAuthSrc != nil {
		if err := transportauth.ApplyHeaders(req.Header, b.transportAuthSrc, b.transportAuthMode); err != nil {
			return nil, fmt.Errorf("acquire transport auth token: %w", err)
		}
	}
	return b.newHTTPClient().Do(req)
}

func (b *hubBackend) GetArtifactInfo(ctx context.Context, c Credential, artifactID string) (*ArtifactSummary, error) {
	if err := validatePathSegment("artifact_id", artifactID); err != nil {
		return nil, err
	}
	resp, err := b.doAuthenticatedHubRequest(ctx, c, http.MethodGet, "/api/v1/artifacts/"+url.PathEscape(artifactID), nil)
	if err != nil {
		return nil, err
	}
	type envelope struct {
		Artifact ArtifactSummary `json:"artifact"`
	}
	decoded, err := apiclient.DecodeRequired[envelope](resp)
	if err != nil {
		return nil, err
	}
	summary := decoded.Artifact
	return &summary, nil
}

func (b *hubBackend) GetArtifactVersion(ctx context.Context, c Credential, artifactID string, seq int) (*ArtifactVersionDetail, error) {
	if err := validatePathSegment("artifact_id", artifactID); err != nil {
		return nil, err
	}
	if seq <= 0 {
		return nil, fmt.Errorf("invalid seq: must be a positive integer")
	}
	path := "/api/v1/artifacts/" + url.PathEscape(artifactID) + "/versions/" + strconv.Itoa(seq)
	resp, err := b.doAuthenticatedHubRequest(ctx, c, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	type envelope struct {
		Version *ArtifactVersionDetail `json:"version"`
	}
	decoded, err := apiclient.DecodeRequired[envelope](resp)
	if err != nil {
		return nil, err
	}
	if decoded.Version == nil {
		return nil, fmt.Errorf("artifact version %d metadata missing", seq)
	}
	return decoded.Version, nil
}

func (b *hubBackend) GetArtifactFile(ctx context.Context, c Credential, artifactID string, seq int, filePath string) ([]byte, string, error) {
	if err := validatePathSegment("artifact_id", artifactID); err != nil {
		return nil, "", err
	}
	if seq <= 0 {
		return nil, "", fmt.Errorf("invalid seq: must be a positive integer")
	}
	if filePath == "" || strings.HasPrefix(filePath, "/") || strings.Contains(filePath, "\\") || strings.ContainsRune(filePath, 0) {
		return nil, "", fmt.Errorf("invalid file path %q", filePath)
	}
	rawSegs := strings.Split(filePath, "/")
	escapedSegs := make([]string, len(rawSegs))
	for i, seg := range rawSegs {
		if seg == "" || seg == "." || seg == ".." {
			return nil, "", fmt.Errorf("invalid file path segment in %q", filePath)
		}
		escapedSegs[i] = url.PathEscape(seg)
	}
	reqPath := "/api/v1/artifacts/" + url.PathEscape(artifactID) + "/versions/" + strconv.Itoa(seq) + "/files/" + strings.Join(escapedSegs, "/")
	resp, err := b.doAuthenticatedHubRequest(ctx, c, http.MethodGet, reqPath, nil)
	if err != nil {
		return nil, "", err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("hub returned HTTP %d for artifact file %q", resp.StatusCode, filePath)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAuthoredBundleBytes+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) > maxAuthoredBundleBytes {
		return nil, "", fmt.Errorf("artifact file %q exceeds %d byte limit", filePath, maxAuthoredBundleBytes)
	}
	return data, resp.Header.Get("Content-Type"), nil
}

// clampAppOwnerAvailability restricts ownerAvailability to the closed set of
// known availability states, failing closed to "unavailable" for unrecognized
// non-empty values.
func clampAppOwnerAvailability(raw string) string {
	switch raw {
	case "", "available", "auto_wake", "suspended", "unavailable":
		return raw
	default:
		return "unavailable"
	}
}

// clampAppRequestState restricts app request state to the closed set of known
// lifecycle states, falling back to "unknown" for unrecognized values.
func clampAppRequestState(raw string) string {
	switch raw {
	case "queued", "claimed", "sent", "completed", "failed", "expired", "canceled":
		return raw
	default:
		return "unknown"
	}
}

// sanitizeAppLoadState enforces fail-closed projection of optional flat shared
// state snapshots onto AppLoadResult. Viewer-scoped state, disabled apps,
// negative/invalid revisions, and non-flat payloads are omitted.
func sanitizeAppLoadState(res *AppLoadResult) {
	if res == nil {
		return
	}
	if !res.Enabled || res.Binding == "" || res.StateScope != artifacts.AppStateScopeShared {
		res.StateScope = ""
		res.State = nil
		res.StateRevision = 0
		return
	}
	trimmed := bytes.TrimSpace(res.State)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		res.State = nil
		res.StateRevision = 0
		return
	}
	if res.StateRevision <= 0 {
		res.State = nil
		res.StateRevision = 0
		return
	}
	var obj map[string]any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&obj); err != nil || obj == nil {
		res.State = nil
		res.StateRevision = 0
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		res.State = nil
		res.StateRevision = 0
		return
	}
	for k, v := range obj {
		if k == "" || k == "__proto__" || k == "constructor" || k == "prototype" {
			res.State = nil
			res.StateRevision = 0
			return
		}
		switch val := v.(type) {
		case string:
			if strings.IndexByte(val, 0) >= 0 {
				res.State = nil
				res.StateRevision = 0
				return
			}
		case bool:
		case json.Number:
			if _, err := val.Int64(); err != nil {
				res.State = nil
				res.StateRevision = 0
				return
			}
		default:
			res.State = nil
			res.StateRevision = 0
			return
		}
	}
	res.State = json.RawMessage(trimmed)
}

func (b *hubBackend) AppLoad(ctx context.Context, c Credential, artifactID string, req AppLoadRequest) (*AppLoadResult, error) {
	if err := validatePathSegment("artifact_id", artifactID); err != nil {
		return nil, err
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	path := "/api/v1/artifacts/" + url.PathEscape(artifactID) + "/app/load"
	resp, err := b.doAuthenticatedHubRequest(ctx, c, http.MethodPost, path, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	decoded, err := apiclient.DecodeRequired[AppLoadResult](resp)
	if err != nil {
		return nil, err
	}
	decoded.OwnerAvailability = clampAppOwnerAvailability(decoded.OwnerAvailability)
	sanitizeAppLoadState(decoded)
	return decoded, nil
}

func (b *hubBackend) AppCreateRequest(ctx context.Context, c Credential, artifactID string, req AppCreateRequestInput) (*AppCreateRequestResult, error) {
	if err := validatePathSegment("artifact_id", artifactID); err != nil {
		return nil, err
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	path := "/api/v1/artifacts/" + url.PathEscape(artifactID) + "/app/requests"
	resp, err := b.doAuthenticatedHubRequest(ctx, c, http.MethodPost, path, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	decoded, err := apiclient.DecodeRequired[AppCreateRequestResult](resp)
	if err != nil {
		return nil, err
	}
	decoded.State = clampAppRequestState(decoded.State)
	return decoded, nil
}

func (b *hubBackend) AppListRequests(ctx context.Context, c Credential, artifactID string, seq, limit int) (*AppRecentChecksResult, error) {
	if err := validatePathSegment("artifact_id", artifactID); err != nil {
		return nil, err
	}
	if seq <= 0 {
		return nil, fmt.Errorf("invalid seq: must be a positive integer")
	}
	if limit <= 0 || limit > 50 {
		return nil, fmt.Errorf("invalid limit: must be between 1 and 50")
	}
	path := "/api/v1/artifacts/" + url.PathEscape(artifactID) + "/app/requests?version=" + strconv.Itoa(seq) + "&limit=" + strconv.Itoa(limit)
	resp, err := b.doAuthenticatedHubRequest(ctx, c, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	type wireHistoryResponse struct {
		Requests []AppRecentChecksItem `json:"requests"`
	}
	decoded, err := apiclient.DecodeRequired[wireHistoryResponse](resp)
	if err != nil {
		return nil, err
	}
	items := make([]AppRecentChecksItem, 0, min(len(decoded.Requests), limit))
	for _, r := range decoded.Requests {
		if r.Seq != seq {
			continue
		}
		items = append(items, AppRecentChecksItem{
			ID:        r.ID,
			Seq:       r.Seq,
			Action:    r.Action,
			State:     clampAppRequestState(r.State),
			Revision:  r.Revision,
			CreatedAt: r.CreatedAt,
		})
		if len(items) >= limit {
			break
		}
	}
	return &AppRecentChecksResult{Requests: items}, nil
}

func (b *hubBackend) AppWaitRequest(ctx context.Context, c Credential, artifactID, requestID string, after int) (*AppWaitResult, bool, error) {
	if err := validatePathSegment("artifact_id", artifactID); err != nil {
		return nil, false, err
	}
	if err := validatePathSegment("request_id", requestID); err != nil {
		return nil, false, err
	}
	path := "/api/v1/artifacts/" + url.PathEscape(artifactID) + "/app/requests/" + url.PathEscape(requestID) + "/wait"
	if after > 0 {
		path += "?after=" + strconv.Itoa(after)
	}
	resp, err := b.doAuthenticatedHubRequest(ctx, c, http.MethodGet, path, nil)
	if err != nil {
		return nil, false, err
	}
	if resp.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return nil, true, nil
	}
	decoded, err := apiclient.DecodeRequired[AppWaitResult](resp)
	if err != nil {
		return nil, false, err
	}
	decoded.State = clampAppRequestState(decoded.State)
	return decoded, false, nil
}
