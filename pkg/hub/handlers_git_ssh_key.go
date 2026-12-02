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

package hub

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts/remotefetch"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ProjectGitSSHKeyResponse is the public metadata response for
// GET/PUT /api/v1/projects/{id}/git/ssh-key. It never contains private key material.
type ProjectGitSSHKeyResponse struct {
	ProjectID        string     `json:"project_id"`
	PublicKey        string     `json:"public_key"`
	Fingerprint      string     `json:"fingerprint"`
	KeyType          string     `json:"key_type"`
	Version          int        `json:"version"`
	CreatedBy        string     `json:"created_by,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	RotatedAt        *time.Time `json:"rotated_at,omitempty"`
	KnownHosts       string     `json:"known_hosts,omitempty"`
	KnownHostsSource string     `json:"known_hosts_source,omitempty"`
}

// PutProjectGitSSHKeyRequest is the request body for
// PUT /api/v1/projects/{id}/git/ssh-key.
type PutProjectGitSSHKeyRequest struct {
	Generate        bool   `json:"generate,omitempty"`
	PrivateKey      string `json:"private_key,omitempty"`
	ExpectedVersion int    `json:"expected_version"`
}

// ProjectGitSSHKnownHostsResponse is the response for
// GET/PUT /api/v1/projects/{id}/git/ssh-known-hosts.
type ProjectGitSSHKnownHostsResponse struct {
	ProjectID        string `json:"project_id"`
	Version          int    `json:"version"`
	KnownHosts       string `json:"known_hosts,omitempty"`
	KnownHostsSource string `json:"known_hosts_source,omitempty"`
}

// PutProjectGitSSHKnownHostsRequest is the request body for
// PUT /api/v1/projects/{id}/git/ssh-known-hosts.
type PutProjectGitSSHKnownHostsRequest struct {
	KnownHosts      string `json:"known_hosts"`
	Source          string `json:"source,omitempty"`
	ExpectedVersion int    `json:"expected_version"`
}

// ScanProjectGitSSHKnownHostsRequest is the request body for
// POST /api/v1/projects/{id}/git/ssh-known-hosts/scan.
type ScanProjectGitSSHKnownHostsRequest struct {
	Host string `json:"host"`
	Port int    `json:"port,omitempty"`
}

// ScanProjectGitSSHKnownHostsResponse is the response for
// POST /api/v1/projects/{id}/git/ssh-known-hosts/scan.
type ScanProjectGitSSHKnownHostsResponse struct {
	Host       string              `json:"host"`
	Port       int                 `json:"port"`
	Keys       []ScannedSSHHostKey `json:"keys"`
	KnownHosts string              `json:"known_hosts"`
}

func projectGitSSHKeyToResponse(row *store.ProjectGitSSHKey) ProjectGitSSHKeyResponse {
	return ProjectGitSSHKeyResponse{
		ProjectID:        row.ProjectID,
		PublicKey:        row.PublicKey,
		Fingerprint:      row.Fingerprint,
		KeyType:          row.KeyType,
		Version:          row.Version,
		CreatedBy:        row.CreatedBy,
		CreatedAt:        row.CreatedAt,
		RotatedAt:        row.RotatedAt,
		KnownHosts:       row.KnownHosts,
		KnownHostsSource: row.KnownHostsSource,
	}
}

// handleProjectGitRoutes dispatches /api/v1/projects/{id}/git/... endpoints
// (git/ssh-key, git/ssh-known-hosts, git/ssh-known-hosts/scan).
func (s *Server) handleProjectGitRoutes(w http.ResponseWriter, r *http.Request, projectID, subPath string) {
	// Experiment gate runs before project lookup and authorization so a
	// disabled route always answers 404 without revealing existence.
	if !s.experimentEnabled(experiments.ProjectSSHKey) {
		NotFound(w, "route")
		return
	}

	switch subPath {
	case "git/ssh-key", "git/ssh-known-hosts", "git/ssh-known-hosts/scan":
	default:
		NotFound(w, "Project git route")
		return
	}

	project, err := s.store.GetProject(r.Context(), projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, ErrCodeNotFound, "project not found", nil)
			return
		}
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to get project", nil)
		return
	}

	// SECURITY-GATE: CheckAccess — GET requires project read access;
	// PUT/DELETE/POST require project update access (project admin/owner).
	if !s.authorize(w, r, projectResource(project), projectGitHubRouteAction(r.Method)) {
		return
	}

	switch subPath {
	case "git/ssh-key":
		s.handleProjectGitSSHKey(w, r, project)
	case "git/ssh-known-hosts":
		s.handleProjectGitSSHKnownHosts(w, r, project)
	case "git/ssh-known-hosts/scan":
		s.handleProjectGitSSHKnownHostsScan(w, r, project)
	}
}

func (s *Server) handleProjectGitSSHKey(w http.ResponseWriter, r *http.Request, project *store.Project) {
	switch r.Method {
	case http.MethodGet:
		s.getProjectGitSSHKey(w, r, project)
	case http.MethodPut:
		s.putProjectGitSSHKey(w, r, project)
	case http.MethodDelete:
		s.deleteProjectGitSSHKey(w, r, project)
	default:
		MethodNotAllowed(w, r.Method, http.MethodGet, http.MethodPut, http.MethodDelete)
	}
}

func (s *Server) getProjectGitSSHKey(w http.ResponseWriter, r *http.Request, project *store.Project) {
	row, err := s.store.GetProjectGitSSHKey(r.Context(), project.ID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Project SSH key")
			return
		}
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to load project ssh key", nil)
		return
	}
	writeJSON(w, http.StatusOK, projectGitSSHKeyToResponse(row))
}

func (s *Server) putProjectGitSSHKey(w http.ResponseWriter, r *http.Request, project *store.Project) {
	if s.secretBackend == nil {
		writeError(w, http.StatusServiceUnavailable, ErrCodeInternalError, "secret backend not configured", nil)
		return
	}
	var req PutProjectGitSSHKeyRequest
	if err := readJSON(r, &req); err != nil {
		// Never echo request body or raw decode errors (may contain key bytes).
		ValidationError(w, "invalid request body", nil)
		return
	}
	if req.ExpectedVersion < 0 {
		ValidationError(w, "expected_version must be >= 0", nil)
		return
	}
	hasPrivateKey := strings.TrimSpace(req.PrivateKey) != ""
	if req.Generate == hasPrivateKey {
		ValidationError(w, "specify exactly one of generate=true or private_key", nil)
		return
	}

	var admitted *admittedSSHKey
	var err error
	if req.Generate {
		admitted, err = generateProjectSSHKey()
	} else {
		admitted, err = parseAndAdmitSSHPrivateKey([]byte(req.PrivateKey))
	}
	if err != nil {
		// Fixed error strings only; never echo key bytes.
		ValidationError(w, err.Error(), nil)
		return
	}

	ctx := r.Context()
	existing, getErr := s.store.GetProjectGitSSHKey(ctx, project.ID)
	if getErr != nil && !errors.Is(getErr, store.ErrNotFound) {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to check existing project ssh key", nil)
		return
	}

	if req.ExpectedVersion == 0 {
		if existing != nil {
			Conflict(w, "project ssh key already exists; pass current expected_version to rotate")
			return
		}
	} else {
		if existing == nil || existing.Version != req.ExpectedVersion {
			Conflict(w, "project ssh key version conflict")
			return
		}
	}

	nextKeyVersion := 1
	if existing != nil {
		nextKeyVersion = existing.KeyVersion + 1
	}
	envBytes, err := json.Marshal(projectSSHKeyEnvelope{
		Version: nextKeyVersion,
		Key:     string(admitted.PrivateKeyPEM),
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to encode project ssh key envelope", nil)
		return
	}

	actorID := ""
	if ident := GetIdentityFromContext(ctx); ident != nil {
		actorID = ident.ID()
	}

	// Snapshot the current secret envelope before overwriting it so that if
	// the row CAS loses to a metadata-only update (e.g. a concurrent
	// known_hosts PUT), we can restore the prior envelope when row.KeyVersion
	// is unchanged instead of leaving the project key unreadable.
	var priorEnvelope string
	var hadPriorEnvelope bool
	if existing != nil {
		priorEnvelope, hadPriorEnvelope = s.snapshotProjectSSHKeyEnvelope(ctx, project.ID)
	}

	// Writer order per design §3.9.1: write secret envelope v=key_version+1 first,
	// then atomically create/CAS-update the metadata row (version=version+1,
	// key_version=key_version+1 WHERE project_id=? AND version=?).
	_, setMeta, err := s.secretBackend.Set(ctx, &secret.SetSecretInput{
		Name:          store.ProjectGitSSHKeySecretName,
		Value:         string(envBytes),
		SecretType:    store.SecretTypeInternal,
		InjectionMode: store.InjectionModeAsNeeded,
		Scope:         store.ScopeProject,
		ScopeID:       project.ID,
		Description:   "Dedicated project Git SSH private key",
		CreatedBy:     actorID,
		UpdatedBy:     actorID,
	})
	if err != nil {
		slog.Error("project ssh key: failed to store private key secret",
			"project_id", project.ID, "key_version", nextKeyVersion)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to store project ssh key", nil)
		return
	}

	rollbackSecretOnCASLoss := func() {
		cur, reErr := s.store.GetProjectGitSSHKey(ctx, project.ID)
		if existing == nil {
			// Create race: remove what we wrote only if the row is still absent.
			if errors.Is(reErr, store.ErrNotFound) {
				if delErr := s.secretBackend.Delete(ctx, store.ProjectGitSSHKeySecretName, store.ScopeProject, project.ID); delErr != nil && !errors.Is(delErr, store.ErrNotFound) {
					slog.Warn("project ssh key: failed to clean up secret after create conflict",
						"project_id", project.ID)
				}
			}
			return
		}
		// Rotate race: restore the prior envelope only when the row's
		// key_version has not moved (e.g. a concurrent known_hosts update).
		if reErr == nil && cur != nil && cur.KeyVersion == existing.KeyVersion && hadPriorEnvelope {
			if _, _, rErr := s.secretBackend.Set(ctx, &secret.SetSecretInput{
				Name:          store.ProjectGitSSHKeySecretName,
				Value:         priorEnvelope,
				SecretType:    store.SecretTypeInternal,
				InjectionMode: store.InjectionModeAsNeeded,
				Scope:         store.ScopeProject,
				ScopeID:       project.ID,
				Description:   "Dedicated project Git SSH private key",
				CreatedBy:     actorID,
				UpdatedBy:     actorID,
			}); rErr != nil {
				slog.Warn("project ssh key: failed to restore prior secret envelope after CAS conflict",
					"project_id", project.ID, "key_version", existing.KeyVersion)
			}
		}
	}

	var saved *store.ProjectGitSSHKey
	if req.ExpectedVersion == 0 {
		saved, err = s.store.CreateProjectGitSSHKey(ctx, &store.ProjectGitSSHKey{
			ProjectID:   project.ID,
			PublicKey:   admitted.PublicKey,
			Fingerprint: admitted.Fingerprint,
			KeyType:     admitted.KeyType,
			CreatedBy:   actorID,
		})
		if errors.Is(err, store.ErrAlreadyExists) {
			rollbackSecretOnCASLoss()
			Conflict(w, "project ssh key version conflict")
			return
		}
	} else {
		now := time.Now().UTC().Truncate(time.Microsecond)
		saved, err = s.store.UpdateProjectGitSSHKeyCAS(ctx, project.ID, req.ExpectedVersion, &store.ProjectGitSSHKey{
			PublicKey:   admitted.PublicKey,
			Fingerprint: admitted.Fingerprint,
			KeyType:     admitted.KeyType,
			RotatedAt:   &now,
		})
		if errors.Is(err, store.ErrVersionConflict) {
			rollbackSecretOnCASLoss()
			Conflict(w, "project ssh key version conflict")
			return
		}
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to persist project ssh key metadata", nil)
		return
	}

	// Best-effort: on versioned secret backends (such as GCP Secret Manager),
	// disable superseded versions of SCION_GIT_SSH_KEY once the metadata CAS
	// has committed so rotated-out private keys are no longer readable.
	if disabler, ok := s.secretBackend.(secret.PriorVersionDisabler); ok {
		var keepVersion string
		if setMeta != nil {
			keepVersion = setMeta.BackendVersion
		}
		if disabled, dErr := disabler.DisablePriorVersions(ctx, store.ProjectGitSSHKeySecretName, store.ScopeProject, project.ID, keepVersion); dErr != nil {
			slog.Warn("project ssh key: failed to disable prior secret versions",
				"project_id", project.ID, "disabled", disabled, "error", dErr)
		} else if disabled > 0 {
			slog.Info("project ssh key: disabled prior secret versions",
				"project_id", project.ID, "disabled", disabled)
		}
	}

	statusCode := http.StatusOK
	if req.ExpectedVersion == 0 {
		statusCode = http.StatusCreated
	}
	writeJSON(w, statusCode, projectGitSSHKeyToResponse(saved))
}

func (s *Server) deleteProjectGitSSHKey(w http.ResponseWriter, r *http.Request, project *store.Project) {
	ctx := r.Context()
	// Writer order per design §3.9.1: delete row first (readers stop immediately),
	// then delete the secret. Failed secret delete is logged (never key bytes)
	// and retried on the next PUT/DELETE.
	rowErr := s.store.DeleteProjectGitSSHKey(ctx, project.ID)
	if rowErr != nil && !errors.Is(rowErr, store.ErrNotFound) {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to delete project ssh key", nil)
		return
	}

	if s.secretBackend != nil {
		if secErr := s.secretBackend.Delete(ctx, store.ProjectGitSSHKeySecretName, store.ScopeProject, project.ID); secErr != nil && !errors.Is(secErr, store.ErrNotFound) {
			slog.Warn("project ssh key: failed to delete private key secret; orphan secret will be retried on next PUT/DELETE",
				"project_id", project.ID, "error_type", "secret_delete_failed")
		}
	}

	if errors.Is(rowErr, store.ErrNotFound) {
		NotFound(w, "Project SSH key")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleProjectGitSSHKnownHosts(w http.ResponseWriter, r *http.Request, project *store.Project) {
	switch r.Method {
	case http.MethodGet:
		row, err := s.store.GetProjectGitSSHKey(r.Context(), project.ID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				NotFound(w, "Project SSH key")
				return
			}
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to load project ssh known_hosts", nil)
			return
		}
		writeJSON(w, http.StatusOK, ProjectGitSSHKnownHostsResponse{
			ProjectID:        row.ProjectID,
			Version:          row.Version,
			KnownHosts:       row.KnownHosts,
			KnownHostsSource: row.KnownHostsSource,
		})
	case http.MethodPut:
		s.putProjectGitSSHKnownHosts(w, r, project)
	default:
		MethodNotAllowed(w, r.Method, http.MethodGet, http.MethodPut)
	}
}

func (s *Server) putProjectGitSSHKnownHosts(w http.ResponseWriter, r *http.Request, project *store.Project) {
	var req PutProjectGitSSHKnownHostsRequest
	if err := readJSON(r, &req); err != nil {
		ValidationError(w, "invalid request body", nil)
		return
	}
	if req.ExpectedVersion < 1 {
		ValidationError(w, "expected_version must be >= 1", nil)
		return
	}

	normalized, err := validateAndNormalizeKnownHosts(req.KnownHosts)
	if err != nil {
		ValidationError(w, err.Error(), nil)
		return
	}

	source := ""
	if normalized != "" {
		switch req.Source {
		case "", store.SSHKnownHostsSourcePinned:
			source = store.SSHKnownHostsSourcePinned
		case store.SSHKnownHostsSourceScanned:
			source = store.SSHKnownHostsSourceScanned
		default:
			ValidationError(w, "invalid known_hosts source", nil)
			return
		}
	}

	ctx := r.Context()
	existing, err := s.store.GetProjectGitSSHKey(ctx, project.ID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Project SSH key")
			return
		}
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to load project ssh key", nil)
		return
	}
	if existing.Version != req.ExpectedVersion {
		Conflict(w, "project ssh key version conflict")
		return
	}

	// Row-only CAS update: bumps version without touching key_version or the
	// secret backend, so a known_hosts write can never race with or overwrite
	// the private key envelope.
	updated, err := s.store.UpdateProjectGitSSHKnownHostsCAS(ctx, project.ID, req.ExpectedVersion, normalized, source)
	if err != nil {
		if errors.Is(err, store.ErrVersionConflict) {
			Conflict(w, "project ssh key version conflict")
			return
		}
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to update project ssh known_hosts", nil)
		return
	}

	writeJSON(w, http.StatusOK, ProjectGitSSHKnownHostsResponse{
		ProjectID:        updated.ProjectID,
		Version:          updated.Version,
		KnownHosts:       updated.KnownHosts,
		KnownHostsSource: updated.KnownHostsSource,
	})
}

func (s *Server) handleProjectGitSSHKnownHostsScan(w http.ResponseWriter, r *http.Request, project *store.Project) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, r.Method, http.MethodPost)
		return
	}
	if s.sshKeyScanRateLimiter != nil {
		userID := ""
		if ident := GetIdentityFromContext(r.Context()); ident != nil {
			userID = ident.ID()
		}
		release, allowed, retryAfter := s.sshKeyScanRateLimiter.Acquire(project.ID, userID)
		if !allowed {
			if retryAfter < 1 {
				retryAfter = 1
			}
			w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
			writeError(w, http.StatusTooManyRequests, ErrCodeRateLimited, "too many SSH host key scan requests", nil)
			return
		}
		defer release()
	}
	var req ScanProjectGitSSHKnownHostsRequest
	if err := readJSON(r, &req); err != nil {
		ValidationError(w, "invalid request body", nil)
		return
	}
	host := strings.TrimSpace(req.Host)
	if host == "" || strings.ContainsAny(host, " \t\r\n/\\") {
		ValidationError(w, "host is required and must be a valid hostname", nil)
		return
	}
	port := req.Port
	if port == 0 {
		port = 22
	}
	if port < 1 || port > 65535 {
		ValidationError(w, "port must be between 1 and 65535", nil)
		return
	}

	keys, err := scanSSHHostKeys(r.Context(), s.sshKeyScanDial, host, port)
	if err != nil {
		var fe *remotefetch.Error
		if errors.As(err, &fe) {
			switch fe.Reason {
			case remotefetch.ReasonDeniedAddress, remotefetch.ReasonHost, remotefetch.ReasonBadURL:
				ValidationError(w, "host is not allowed or invalid for SSH key scan", nil)
				return
			}
		}
		writeError(w, http.StatusBadGateway, ErrCodeUnavailable, "failed to scan SSH host keys from remote host", nil)
		return
	}

	lines := make([]string, 0, len(keys))
	for _, k := range keys {
		lines = append(lines, k.KnownHostsLine)
	}
	writeJSON(w, http.StatusOK, ScanProjectGitSSHKnownHostsResponse{
		Host:       host,
		Port:       port,
		Keys:       keys,
		KnownHosts: strings.Join(lines, "\n"),
	})
}
