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
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ReimportTemplateRequest is the optional request body for the template
// reimport endpoint. When SourceURL is set it replaces the stored source URL
// for this reimport and, once the import succeeds, is stored as the
// template's new source URL.
type ReimportTemplateRequest struct {
	SourceURL string `json:"sourceUrl,omitempty"`
}

// reimportSourceError describes why a source URL cannot be used for reimport.
type reimportSourceError struct {
	code    string
	message string
}

// resolveTemplateReimportSource picks the URL a template reimport fetches
// from and validates it via the Hub's SCM registry: an https URL for a folder
// on a supported SCM host, with no username or password. With
// scm.multi_provider disabled, only GitHub folder URLs are registered and
// accepted (byte-identical to main). The stored URL is validated on every
// reimport, and an override is validated the same way before it is used or
// stored; an override may omit the scheme (it is normalized the same way
// import normalizes user input). Built-in templates (builtin://...) and
// templates with no stored source are refused. Error messages are fixed text
// and never echo the URL.
func (s *Server) resolveTemplateReimportSource(stored, override string, lim scmfetch.Limits) (scmfetch.Fetcher, scmfetch.Source, string, *reimportSourceError) {
	multiProvider := s.experimentEnabled(experiments.SCMMultiProvider)
	reg := s.getImportSCMRegistry(lim)
	return resolveTemplateReimportSourceWithRegistry(reg, multiProvider, stored, override)
}

func resolveTemplateReimportSourceWithRegistry(reg *scmfetch.Registry, multiProvider bool, stored, override string) (scmfetch.Fetcher, scmfetch.Source, string, *reimportSourceError) {
	raw := strings.TrimSpace(override)
	if raw != "" {
		// Refuse an explicit non-https scheme before normalization, which
		// would otherwise prepend "https://" to strings like "builtin://x".
		if i := strings.Index(raw, "://"); i > 0 {
			scheme := strings.ToLower(raw[:i])
			if scheme != "https" && scheme != "git+https" {
				return nil, scmfetch.Source{}, "", &reimportSourceError{"unsupported_source", "Source URL must use https"}
			}
		}
		raw = config.NormalizeTemplateSourceURL(raw)
	} else {
		raw = strings.TrimSpace(stored)
		if raw == "" {
			return nil, scmfetch.Source{}, "", &reimportSourceError{"no_source_url",
				"This template has no source URL to refresh from. Use the sourceUrl field to specify one."}
		}
	}

	fetcher, src, err := reg.ForURL(raw)
	if err != nil {
		msg := errTemplateSourceUnsupported.Error()
		var scme *scmfetch.Error
		if errors.As(err, &scme) && scme.Hint == "source URL must not include a username or password" {
			msg = scme.Hint
		} else if multiProvider {
			if errors.Is(err, scmfetch.ErrProviderNotRegistered) && scme != nil && scme.Provider.Valid() {
				msg = fmt.Sprintf("%s template refresh is not yet supported", scme.Provider.DisplayName())
			} else {
				msg = errTemplateSourceUnsupportedMultiProvider.Error()
			}
		}
		return nil, scmfetch.Source{}, "", &reimportSourceError{"unsupported_source", msg}
	}

	return fetcher, src, config.StripGitLabRefTypeQuery(raw), nil
}

// reimportNotRefreshed describes a transient rate-limited template reimport
// that kept the template's previously stored commit untouched.
type reimportNotRefreshed struct {
	Status            string
	Reason            string
	KeptCommit        string
	RetryAfterSeconds int64
}

func templateReimportRetryAfterSeconds(d time.Duration) int64 {
	secs := int64(math.Ceil(d.Seconds()))
	if secs < 1 {
		secs = int64(scmfetch.CooldownDefault / time.Second)
	}
	return secs
}

// templateReimportKeptOnRateLimit decides whether a reimport failure can be
// reported as a transient non-error "not refreshed, keeping <commit>" status.
// It applies only when the SCM provider rate-limited the fetch (including an
// active cooldown), the template already has a valid stored SourceCommit and
// ContentHash, and sourceURL matches the template's stored SourceURL (no
// override to a different URL). Auth, forbidden, not-found, and validation
// failures are never downgraded.
func templateReimportKeptOnRateLimit(tmpl *store.Template, sourceURL string, err error) (*reimportNotRefreshed, bool) {
	var rfe *reimportFetchError
	if !errors.As(err, &rfe) || rfe.Kind != scmfetch.KindRateLimited {
		return nil, false
	}
	prevCommit := validateSourceCommit(tmpl.SourceCommit)
	if prevCommit == "" || tmpl.ContentHash == "" || strings.TrimSpace(tmpl.SourceURL) != sourceURL {
		return nil, false
	}
	msg := rfe.Message
	if msg == "" {
		msg = "rate limit exceeded; retry later"
	}
	return &reimportNotRefreshed{
		Status:            ReimportStatusNotRefreshed,
		Reason:            fmt.Sprintf("not refreshed, keeping %s (%s)", prevCommit[:7], msg),
		KeptCommit:        prevCommit,
		RetryAfterSeconds: templateReimportRetryAfterSeconds(rfe.RetryAfter),
	}, true
}

// handleTemplateReimport refreshes a template from its stored source URL (or
// an override URL), replacing its files with the current upstream content.
// POST /api/v1/templates/{id}/reimport
//
// Authorization mirrors template import: the caller must be able to read the
// template (an unreadable template reads as not found) and to create
// templates in the template's owning scope. A user-scope template needs
// update on the record itself, after the owner check.
func (s *Server) handleTemplateReimport(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	ctx := r.Context()

	tmpl, err := s.store.GetTemplate(ctx, id)
	if err != nil {
		writeStoreErr(w, err, "Template")
		return
	}
	if !s.authorizeRead(w, r, templateResource(tmpl), "Template") {
		return
	}
	if !requireTemplateProfileWriter(w, r, tmpl) {
		return
	}

	// Authorize: same as import — template create on the owning scope.
	switch tmpl.Scope {
	case store.TemplateScopeGlobal:
		userIdent := GetUserIdentityFromContext(ctx)
		if userIdent == nil {
			writeError(w, http.StatusUnauthorized, "unauthorized", "Authentication required", nil)
			return
		}
		decision := s.authzService.CheckAccessWithEvidence(ctx, userIdent,
			templateScopeResource(store.TemplateScopeGlobal, ""),
			catalogWriteAction(permissions.ResourceTemplate, store.TemplateScopeGlobal, ActionCreate),
			hubCollectionEvidence("template.create_global"))
		if !decision.Allowed {
			writeError(w, http.StatusForbidden, ErrCodeForbidden, "You do not have permission to reimport global resources", nil)
			return
		}
	case store.TemplateScopeProject:
		if !s.authorizeProjectImport(ctx, w, tmpl.ScopeID, "templates", "template") {
			return
		}
	case store.TemplateScopeUser:
		userIdent := GetUserIdentityFromContext(ctx)
		if userIdent == nil {
			writeError(w, http.StatusUnauthorized, "unauthorized", "Authentication required", nil)
			return
		}
		if tmpl.OwnerID != userIdent.ID() {
			writeError(w, http.StatusForbidden, ErrCodeForbidden, "You do not have permission to reimport another user's template", nil)
			return
		}
		// Reimport overwrites the template's content, so it needs
		// template:update on the record, not only the read gate above.
		if !s.authzService.CheckAccess(ctx, userIdent, templateResource(tmpl), ActionUpdate).Allowed {
			writeError(w, http.StatusForbidden, ErrCodeForbidden, "You do not have permission to reimport templates in your user scope", nil)
			return
		}
	default:
		writeError(w, http.StatusForbidden, ErrCodeForbidden, "Reimport is not supported for this resource scope", nil)
		return
	}

	// The body is optional: an empty body means "use the stored source".
	var req ReimportTemplateRequest
	if r.Body != nil && r.Body != http.NoBody {
		if err := readJSON(r, &req); err != nil && !errors.Is(err, io.EOF) {
			BadRequest(w, "Invalid request body: "+err.Error())
			return
		}
	}

	if GetAgentIdentityFromContext(ctx) != nil && strings.TrimSpace(req.SourceURL) != "" {
		writeError(w, http.StatusForbidden, "agent_source_override_forbidden",
			"agents can refresh a template only from its stored source URL", nil)
		return
	}

	lim := s.templateReimportLimits()
	fetcher, src, sourceURL, srcErr := s.resolveTemplateReimportSource(tmpl.SourceURL, req.SourceURL, lim)
	if srcErr != nil {
		writeError(w, http.StatusBadRequest, srcErr.code, srcErr.message, nil)
		return
	}

	if s.GetStorage() == nil {
		writeError(w, http.StatusServiceUnavailable, "storage_unavailable", "Storage is not configured", nil)
		return
	}

	// Only this template is refreshed, even when the source holds several:
	// the write is pinned to tmpl.ID (see targetTemplatePersistence).
	run := func(progress importProgressFunc) ([]string, error) {
		return s.reimportTemplateSourceWithLimits(ctx, fetcher, src, sourceURL, tmpl, progress, lim)
	}

	if importAcceptsNDJSON(r) {
		s.streamImport(w, func(progress importProgressFunc) ([]string, error) {
			imported, err := run(progress)
			if err != nil {
				if kept, ok := templateReimportKeptOnRateLimit(tmpl, sourceURL, err); ok {
					emit(progress, ResourceImportEvent{
						Type:              ImportEventDone,
						Status:            kept.Status,
						Reason:            kept.Reason,
						KeptCommit:        kept.KeptCommit,
						RetryAfterSeconds: kept.RetryAfterSeconds,
					})
					return nil, nil
				}
			}
			return imported, err
		})
		return
	}

	var failures []ImportFailure
	imported, err := run(failureCollector(&failures))
	if err != nil {
		if kept, ok := templateReimportKeptOnRateLimit(tmpl, sourceURL, err); ok {
			writeJSON(w, http.StatusOK, ImportTemplatesResponse{
				Templates:         []string{},
				Count:             0,
				Status:            kept.Status,
				Reason:            kept.Reason,
				KeptCommit:        kept.KeptCommit,
				RetryAfterSeconds: kept.RetryAfterSeconds,
			})
			return
		}
		var rfe *reimportFetchError
		if errors.As(err, &rfe) && rfe.Kind == scmfetch.KindRateLimited {
			secs := templateReimportRetryAfterSeconds(rfe.RetryAfter)
			w.Header().Set("Retry-After", strconv.FormatInt(secs, 10))
			writeError(w, http.StatusTooManyRequests, "rate_limited", rfe.Message, nil)
			return
		}
		writeError(w, http.StatusBadRequest, "reimport_failed", err.Error(), nil)
		return
	}

	if len(imported) == 0 && len(failures) > 0 {
		reasons := make([]string, len(failures))
		for i, f := range failures {
			reasons[i] = f.Name + ": " + f.Reason
		}
		if allFailuresHaveCode(failures, ErrCodeInvalidAgentConfig) {
			writeError(w, http.StatusUnprocessableEntity, ErrCodeInvalidAgentConfig, strings.Join(reasons, "; "), nil)
			return
		}
		writeError(w, http.StatusBadRequest, "reimport_failed", strings.Join(reasons, "; "), nil)
		return
	}

	writeJSON(w, http.StatusOK, ImportTemplatesResponse{
		Templates: imported,
		Count:     len(imported),
		Failed:    failures,
	})
}
