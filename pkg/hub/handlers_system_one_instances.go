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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/egress"
	systemoneprovider "github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	systemoneruntime "github.com/GoogleCloudPlatform/scion/pkg/systemone/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
)

const (
	maxCreateSystemOneInstanceBodyBytes  = 64 * 1024
	maxProbeSystemOneInstanceBodyBytes   = 256 * 1024
	maxSystemOneAPIKeyBytes              = 8 * 1024
	maxSystemOneModelBytes               = 128
	maxSystemOneRuleIDBytes              = 128
	maxSystemOneProjectRefBytes          = 128
	maxSystemOneLocationBytes            = 128
	maxSystemOneOptionsEntries           = 32
	maxSystemOneOptionKeyBytes           = 64
	maxSystemOneOptionValueBytes         = 512
	maxSystemOneAdapterErrorMessageBytes = 256
	maxSystemOneAuthScopes               = 16
	maxSystemOneAuthScopeBytes           = 256
)

var forbiddenSystemOneOptionSubstrings = []string{
	"secret",
	"token",
	"password",
	"passwd",
	"apikey",
	"api_key",
	"api-key",
	"privatekey",
	"private_key",
	"private-key",
	"credential",
	"bearer",
	"authorization",
}

// SystemOneInstanceLimitsDTO is the JSON wire representation of per-instance
// operational bounds on the System One admin API. CallTimeout is formatted as a
// Go duration string (for example "5s") when positive.
type SystemOneInstanceLimitsDTO struct {
	MaxInFlight    int     `json:"maxInFlight,omitempty"`
	RatePerSec     float64 `json:"ratePerSec,omitempty"`
	MaxInputTokens int     `json:"maxInputTokens,omitempty"`
	CallTimeout    string  `json:"callTimeout,omitempty"`
}

// UpdateSystemOneInstanceLimitsDTO carries partial updates to per-instance
// operational bounds on PATCH /api/v1/admin/system-one/instances/{name}.
// Omitted (nil) fields preserve their stored values; zero values (or "" for
// CallTimeout) reset the corresponding bound to the runtime/adapter default.
type UpdateSystemOneInstanceLimitsDTO struct {
	MaxInFlight    *int     `json:"maxInFlight,omitempty"`
	RatePerSec     *float64 `json:"ratePerSec,omitempty"`
	MaxInputTokens *int     `json:"maxInputTokens,omitempty"`
	CallTimeout    *string  `json:"callTimeout,omitempty"`
}

// SystemOneSecretRefDTO is the credential-free JSON wire representation of a
// named Hub/project secret reference on a System One provider instance
// (PV3 Addendum F §§F2, F7).
type SystemOneSecretRefDTO struct {
	Name  string `json:"name"`
	Scope string `json:"scope,omitempty"`
}

// CreateSystemOneInstanceAuthRequest carries credential settings for creating a
// System One provider instance. APIKey is write-only: it is stored as a
// hub-scoped internal secret and never returned in any response or log.
type CreateSystemOneInstanceAuthRequest struct {
	Kind       string                 `json:"kind,omitempty"`
	APIKey     string                 `json:"apiKey,omitempty"`
	SecretRef  *SystemOneSecretRefDTO `json:"secretRef,omitempty"`
	HeaderName string                 `json:"headerName,omitempty"`
	Scopes     []string               `json:"scopes,omitempty"`
	Audience   string                 `json:"audience,omitempty"`
}

// LogValue redacts APIKey if the request struct is ever passed to slog.
func (a CreateSystemOneInstanceAuthRequest) LogValue() slog.Value {
	hasKey := a.APIKey != ""
	return slog.GroupValue(
		slog.String("kind", a.Kind),
		slog.Bool("has_api_key", hasKey),
		slog.String("header_name", a.HeaderName),
	)
}

// CreateSystemOneInstanceRequest is the request body for
// POST /api/v1/admin/system-one/instances.
type CreateSystemOneInstanceRequest struct {
	Name                string                              `json:"name"`
	Adapter             string                              `json:"adapter"`
	Model               string                              `json:"model,omitempty"`
	Endpoint            string                              `json:"endpoint,omitempty"`
	Location            string                              `json:"location,omitempty"`
	APIKey              string                              `json:"apiKey,omitempty"`
	Auth                *CreateSystemOneInstanceAuthRequest `json:"auth,omitempty"`
	Options             map[string]string                   `json:"options,omitempty"`
	Limits              *SystemOneInstanceLimitsDTO         `json:"limits,omitempty"`
	AllowPrivateNetwork bool                                `json:"allowPrivateNetwork,omitempty"`
	Enabled             *bool                               `json:"enabled,omitempty"`
}

// LogValue redacts credential fields if the request struct is ever passed to slog.
func (r CreateSystemOneInstanceRequest) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("name", r.Name),
		slog.String("adapter", r.Adapter),
		slog.String("model", r.Model),
		slog.String("endpoint", r.Endpoint),
		slog.Bool("has_api_key", r.APIKey != "" || (r.Auth != nil && r.Auth.APIKey != "")),
	)
}

// UpdateSystemOneInstanceAuthRequest carries optional in-place credential
// updates for PATCH /api/v1/admin/system-one/instances/{name}. Auth mode
// switching is not permitted: only fields valid for the instance's existing
// auth mode may be supplied. APIKey is write-only and never returned or logged.
type UpdateSystemOneInstanceAuthRequest struct {
	APIKey    string                 `json:"apiKey,omitempty"`
	SecretRef *SystemOneSecretRefDTO `json:"secretRef,omitempty"`
	Scopes    []string               `json:"scopes,omitempty"`
}

// LogValue redacts APIKey if the request struct is ever passed to slog.
func (a UpdateSystemOneInstanceAuthRequest) LogValue() slog.Value {
	return slog.GroupValue(
		slog.Bool("has_api_key", a.APIKey != ""),
		slog.Bool("has_secret_ref", a.SecretRef != nil),
		slog.Int("scopes_count", len(a.Scopes)),
	)
}

// UpdateSystemOneInstanceRequest is the request body for
// PATCH /api/v1/admin/system-one/instances/{name}.
//
// All fields are optional (partial update). Immutable fields (id, name,
// adapter, allowPrivateNetwork, auth kind/mode) are intentionally omitted and
// rejected by strict JSON decoding.
type UpdateSystemOneInstanceRequest struct {
	Model            *string                             `json:"model,omitempty"`
	Endpoint         *string                             `json:"endpoint,omitempty"`
	Location         *string                             `json:"location,omitempty"`
	APIKey           string                              `json:"apiKey,omitempty"`
	Auth             *UpdateSystemOneInstanceAuthRequest `json:"auth,omitempty"`
	Options          *map[string]string                  `json:"options,omitempty"`
	Limits           *UpdateSystemOneInstanceLimitsDTO   `json:"limits,omitempty"`
	Enabled          *bool                               `json:"enabled,omitempty"`
	ExpectedRevision *int64                              `json:"expectedRevision,omitempty"`
}

// LogValue redacts credential fields if the request struct is ever passed to slog.
func (r UpdateSystemOneInstanceRequest) LogValue() slog.Value {
	return slog.GroupValue(
		slog.Bool("has_model", r.Model != nil),
		slog.Bool("has_endpoint", r.Endpoint != nil),
		slog.Bool("has_location", r.Location != nil),
		slog.Bool("has_api_key", r.APIKey != "" || (r.Auth != nil && r.Auth.APIKey != "")),
		slog.Bool("has_options", r.Options != nil),
		slog.Bool("has_limits", r.Limits != nil),
		slog.Bool("has_enabled", r.Enabled != nil),
		slog.Bool("has_expected_revision", r.ExpectedRevision != nil),
	)
}

// SystemOneInstanceAuthDTO is the credential-free JSON wire representation of
// authentication metadata on a System One provider instance response.
// QuotaProject, CredentialType, and ServiceAccountEmail are response-only
// metadata fields enriched at read time for google_access_token instances and
// are never persisted to the database.
type SystemOneInstanceAuthDTO struct {
	Kind                string                 `json:"kind"`
	SecretName          string                 `json:"secretName,omitempty"`
	SecretRef           *SystemOneSecretRefDTO `json:"secretRef,omitempty"`
	HeaderName          string                 `json:"headerName,omitempty"`
	Scopes              []string               `json:"scopes,omitempty"`
	Audience            string                 `json:"audience,omitempty"`
	QuotaProject        string                 `json:"quotaProject,omitempty"`
	CredentialType      string                 `json:"credentialType,omitempty"`
	ServiceAccountEmail string                 `json:"serviceAccountEmail,omitempty"`
}

// SystemOneInstanceResponse is the credential-free JSON wire representation of
// a configured System One provider instance. Auth carries only reference
// metadata (such as SecretName = "systemone.instance.<id>" or non-secret ADC
// metadata); secret and token values are never returned.
type SystemOneInstanceResponse struct {
	ID                  string                     `json:"id"`
	Name                string                     `json:"name"`
	Adapter             string                     `json:"adapter"`
	Model               string                     `json:"model,omitempty"`
	Endpoint            string                     `json:"endpoint"`
	Location            string                     `json:"location,omitempty"`
	Auth                SystemOneInstanceAuthDTO   `json:"auth"`
	Options             map[string]string          `json:"options,omitempty"`
	Limits              SystemOneInstanceLimitsDTO `json:"limits,omitempty"`
	AllowPrivateNetwork bool                       `json:"allowPrivateNetwork,omitempty"`
	Enabled             bool                       `json:"enabled"`
	Revision            int64                      `json:"revision"`
	CreatedBy           string                     `json:"createdBy,omitempty"`
	UpdatedBy           string                     `json:"updatedBy,omitempty"`
	CreatedAt           time.Time                  `json:"createdAt"`
	UpdatedAt           time.Time                  `json:"updatedAt"`
}

// ListSystemOneInstancesResponse is the response body for
// GET /api/v1/admin/system-one/instances.
type ListSystemOneInstancesResponse struct {
	Instances  []SystemOneInstanceResponse `json:"instances"`
	NextCursor string                      `json:"nextCursor,omitempty"`
	TotalCount int                         `json:"totalCount"`
}

// SystemOneInstanceProjectRefDTO is the minimal project identity returned by
// GET /api/v1/admin/system-one/instances/{name}/projects.
type SystemOneInstanceProjectRefDTO struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ListSystemOneInstanceProjectsResponse is the response body for
// GET /api/v1/admin/system-one/instances/{name}/projects.
type ListSystemOneInstanceProjectsResponse struct {
	Instance string                           `json:"instance"`
	Projects []SystemOneInstanceProjectRefDTO `json:"projects"`
}

// SystemOneAdapterAuthModeDTO describes one authentication mode supported by a
// registered System One adapter. It carries capability metadata only.
type SystemOneAdapterAuthModeDTO struct {
	Mode                  string `json:"mode"`
	AuthKind              string `json:"authKind"`
	TransportScheme       string `json:"transportScheme,omitempty"`
	CustomEndpointAllowed bool   `json:"customEndpointAllowed"`
	ScopesRequired        bool   `json:"scopesRequired,omitempty"`
}

// SystemOneKnownModelDTO describes one static, adapter-documented model
// advertised on GET /api/v1/admin/system-one/adapters.
type SystemOneKnownModelDTO struct {
	ID          string `json:"id"`
	DisplayName string `json:"displayName,omitempty"`
	Source      string `json:"source"`
}

// SystemOneAdapterCapabilityDTO is the non-secret capability metadata for a
// registered System One provider adapter returned by
// GET /api/v1/admin/system-one/adapters.
type SystemOneAdapterCapabilityDTO struct {
	ID                   string                        `json:"id"`
	Version              string                        `json:"version,omitempty"`
	DisplayName          string                        `json:"displayName,omitempty"`
	ProviderRetention    string                        `json:"providerRetention,omitempty"`
	DefaultEndpoint      string                        `json:"defaultEndpoint,omitempty"`
	ModelRequired        bool                          `json:"modelRequired"`
	SupportsModelListing bool                          `json:"supportsModelListing"`
	KnownModels          []SystemOneKnownModelDTO      `json:"knownModels,omitempty"`
	AuthModes            []SystemOneAdapterAuthModeDTO `json:"authModes"`
	AllowedSecretNames   []string                      `json:"allowedSecretNames,omitempty"`
	DefaultSecretName    string                        `json:"defaultSecretName,omitempty"`
	AllowedSecretScopes  []string                      `json:"allowedSecretScopes,omitempty"`
	DefaultSecretScope   string                        `json:"defaultSecretScope,omitempty"`
}

// ListSystemOneAdaptersResponse is the response body for
// GET /api/v1/admin/system-one/adapters.
type ListSystemOneAdaptersResponse struct {
	Adapters []SystemOneAdapterCapabilityDTO `json:"adapters"`
}

// ProbeSystemOneInput holds the synthetic probe content passed to
// POST /api/v1/admin/system-one/instances/{name}/probe.
type ProbeSystemOneInput struct {
	Text string `json:"text"`
}

// LogValue omits probe text if the struct is ever passed to slog.
func (p ProbeSystemOneInput) LogValue() slog.Value {
	return slog.GroupValue(slog.Int("text_bytes", len(p.Text)))
}

// ProbeSystemOneInstanceRequest is the request body for
// POST /api/v1/admin/system-one/instances/{name}/probe.
//
// Callers supply either:
//   - Models: true — queries provider.ModelLister via Runtime.ListModels; or
//   - Spec + Probe (or ProbeText) — compiles an inline portable Spec or rule
//     Envelope against the built-in probe environment and evaluates it once
//     with no cache against the named instance.
type ProbeSystemOneInstanceRequest struct {
	Models    bool                 `json:"models,omitempty"`
	Project   string               `json:"project,omitempty"`
	Kind      string               `json:"kind,omitempty"`
	RuleID    string               `json:"ruleId,omitempty"`
	Params    map[string]string    `json:"params,omitempty"`
	Spec      json.RawMessage      `json:"spec,omitempty"`
	Probe     *ProbeSystemOneInput `json:"probe,omitempty"`
	ProbeText *string              `json:"probeText,omitempty"`
}

// LogValue omits probe text and spec payloads if the struct is ever passed to slog.
func (r ProbeSystemOneInstanceRequest) LogValue() slog.Value {
	return slog.GroupValue(
		slog.Bool("models", r.Models),
		slog.String("project", r.Project),
		slog.String("kind", r.Kind),
		slog.String("rule_id", r.RuleID),
	)
}

// ProbeSystemOneDecision carries the typed consumer projection result when a
// probe evaluation reaches ClassSuccess.
type ProbeSystemOneDecision struct {
	Kind   spec.Kind `json:"kind"`
	Bool   *bool     `json:"bool,omitempty"`
	String *string   `json:"string,omitempty"`
}

// ProbeSystemOneInstanceResponse is the response body for
// POST /api/v1/admin/system-one/instances/{name}/probe.
type ProbeSystemOneInstanceResponse struct {
	Class      systemoneruntime.Class       `json:"class"`
	Reason     string                       `json:"reason,omitempty"`
	Models     []string                     `json:"models,omitempty"`
	Decision   *ProbeSystemOneDecision      `json:"decision,omitempty"`
	Evaluation *systemoneruntime.Evaluation `json:"evaluation,omitempty"`
}

func (s *Server) toSystemOneInstanceResponse(_ context.Context, inst *store.SystemOneInstance) SystemOneInstanceResponse {
	if inst == nil {
		return SystemOneInstanceResponse{}
	}
	secScope, isNamedRef := systemoneprovider.SecretRefModeFromOptions(inst.Options)
	var opts map[string]string
	for k, v := range inst.Options {
		if k == systemoneprovider.OptionSecretScope {
			continue
		}
		if opts == nil {
			opts = make(map[string]string, len(inst.Options))
		}
		opts[k] = v
	}
	var limits SystemOneInstanceLimitsDTO
	limits.MaxInFlight = inst.Limits.MaxInFlight
	limits.RatePerSec = inst.Limits.RatePerSec
	limits.MaxInputTokens = inst.Limits.MaxInputTokens
	if inst.Limits.CallTimeout > 0 {
		limits.CallTimeout = inst.Limits.CallTimeout.String()
	}
	authDTO := SystemOneInstanceAuthDTO{
		Kind:       inst.Auth.Kind,
		SecretName: inst.Auth.SecretName,
		HeaderName: inst.Auth.HeaderName,
		Scopes:     slices.Clone(inst.Auth.Scopes),
		Audience:   inst.Auth.Audience,
	}
	if isNamedRef {
		authDTO.SecretName = ""
		authDTO.SecretRef = &SystemOneSecretRefDTO{
			Name:  inst.Auth.SecretName,
			Scope: secScope,
		}
	}
	if inst.Auth.Kind == store.SystemOneAuthKindGoogleAccessToken {
		authDTO.QuotaProject = systemoneprovider.FormatQuotaProjectProvenance(inst.Options[systemoneprovider.OptionQuotaProject])
		if meta, ok := s.peekSystemOneADCMetadata(inst.Auth.Scopes); ok {
			authDTO.CredentialType = meta.CredentialType
			authDTO.ServiceAccountEmail = meta.ServiceAccountEmail
		} else {
			authDTO.CredentialType = SystemOneADCUnresolved
		}
	}
	return SystemOneInstanceResponse{
		ID:                  inst.ID,
		Name:                inst.Name,
		Adapter:             inst.Adapter,
		Model:               inst.Model,
		Endpoint:            inst.Endpoint,
		Location:            inst.Location,
		Auth:                authDTO,
		Options:             opts,
		Limits:              limits,
		AllowPrivateNetwork: inst.AllowPrivateNetwork,
		Enabled:             inst.Enabled,
		Revision:            inst.Revision,
		CreatedBy:           inst.CreatedBy,
		UpdatedBy:           inst.UpdatedBy,
		CreatedAt:           inst.CreatedAt,
		UpdatedAt:           inst.UpdatedAt,
	}
}

func (s *Server) requireSystemOneInstancePermission(
	w http.ResponseWriter,
	r *http.Request,
	resourceID, permission, action string,
) (UserIdentity, bool) {
	identity := GetIdentityFromContext(r.Context())
	if identity == nil {
		writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized, "authentication required", nil)
		return nil, false
	}
	user, ok := identity.(UserIdentity)
	if !ok {
		Forbidden(w)
		return nil, false
	}
	if s.authzService == nil {
		Forbidden(w)
		return nil, false
	}
	if resourceID == "" {
		resourceID = "hub"
	}
	decision := s.authzService.Decide(r.Context(), AuthzRequest{
		Principal:  principalContextForIdentity(user),
		Credential: credentialContextForIdentity(user),
		Resource:   hubScopedResource("system_one_instance", resourceID),
		Action:     Action(action),
		Permission: permission,
	})
	if !decision.Allowed {
		Forbidden(w)
		return nil, false
	}
	return user, true
}

// handleAdminSystemOneAdapters serves GET /api/v1/admin/system-one/adapters,
// returning non-secret capability metadata and effective named-secret allowlists
// for all registered System One provider adapters. It never performs provider
// I/O, ADC discovery, or secret reads.
func (s *Server) handleAdminSystemOneAdapters(w http.ResponseWriter, r *http.Request) {
	if !s.experimentEnabled(experiments.SystemOne) {
		NotFound(w, "route")
		return
	}
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	reg := s.SystemOneProviderRegistry()
	names := reg.Names()
	adapters := make([]SystemOneAdapterCapabilityDTO, 0, len(names))
	for _, name := range names {
		adapter, ok := reg.Lookup(name)
		if !ok {
			continue
		}
		caps, err := adapter.Capabilities(systemoneprovider.InstanceView{})
		if err != nil {
			s.logSystemOneAudit().Debug("Skipping System One adapter whose Capabilities returned an error",
				"adapter", name,
				"error", err,
			)
			continue
		}
		if !caps.SideEffectFree {
			continue
		}
		defaultEndpoint := defaultSystemOneAdapterEndpoint(adapter)
		allowedSecretNames := s.allowedSecretNamesFor(adapter)

		authModes := make([]SystemOneAdapterAuthModeDTO, 0, 3)
		if scheme, supported := resolveAdapterAuthSchemeForCreate(caps, store.SystemOneAuthKindAPIKey); supported {
			authModes = append(authModes, SystemOneAdapterAuthModeDTO{
				Mode:                  "owned_api_key",
				AuthKind:              store.SystemOneAuthKindAPIKey,
				TransportScheme:       scheme.String(),
				CustomEndpointAllowed: true,
			})
			if len(allowedSecretNames) > 0 {
				authModes = append(authModes, SystemOneAdapterAuthModeDTO{
					Mode:                  "secret_ref",
					AuthKind:              store.SystemOneAuthKindAPIKey,
					TransportScheme:       scheme.String(),
					CustomEndpointAllowed: false,
				})
			}
		}
		if scheme, supported := resolveAdapterAuthSchemeForCreate(caps, store.SystemOneAuthKindGoogleAccessToken); supported {
			authModes = append(authModes, SystemOneAdapterAuthModeDTO{
				Mode:                  store.SystemOneAuthKindGoogleAccessToken,
				AuthKind:              store.SystemOneAuthKindGoogleAccessToken,
				TransportScheme:       scheme.String(),
				CustomEndpointAllowed: false,
				ScopesRequired:        true,
			})
		}

		_, supportsModelListing := adapter.(systemoneprovider.ModelLister)
		dto := SystemOneAdapterCapabilityDTO{
			ID:                   adapter.Name(),
			Version:              adapter.Version(),
			DisplayName:          systemOneAdapterDisplayName(adapter.Name()),
			ProviderRetention:    caps.ProviderRetention,
			DefaultEndpoint:      defaultEndpoint,
			ModelRequired:        adapterRequiresModel(adapter, defaultEndpoint),
			SupportsModelListing: supportsModelListing,
			AuthModes:            authModes,
		}
		if knownModels := systemoneprovider.KnownModelsFor(adapter); len(knownModels) > 0 {
			dto.KnownModels = make([]SystemOneKnownModelDTO, 0, len(knownModels))
			for _, m := range knownModels {
				dto.KnownModels = append(dto.KnownModels, SystemOneKnownModelDTO{
					ID:          m.ID,
					DisplayName: m.DisplayName,
					Source:      m.Source,
				})
			}
		}
		if len(allowedSecretNames) > 0 {
			dto.AllowedSecretNames = slices.Clone(allowedSecretNames)
			dto.AllowedSecretScopes = systemoneprovider.SecretRefScopes()
			dto.DefaultSecretScope = systemoneprovider.DefaultSecretRefScope
			if defRefer, ok := adapter.(systemoneprovider.DefaultSecretRefer); ok {
				if defName := strings.TrimSpace(defRefer.DefaultSecretRefName()); defName != "" && slices.Contains(allowedSecretNames, defName) {
					dto.DefaultSecretName = defName
				}
			}
		}
		adapters = append(adapters, dto)
	}

	writeJSON(w, http.StatusOK, ListSystemOneAdaptersResponse{
		Adapters: adapters,
	})
}

func systemOneAdapterDisplayName(id string) string {
	switch id {
	case "gemini_decisions":
		return "Gemini Decisions"
	case "typesafe":
		return "TypeSafe"
	default:
		return id
	}
}

// adapterRequiresModel infers whether an adapter requires a model identifier by
// probing InstanceValidator.ValidateInstance with an empty model and then with
// the placeholder "example-model". Note: this assumes the adapter accepts an
// arbitrary non-empty model string in ValidateInstance; an adapter that
// validates strict model-ID formats (e.g. regex or allowlist) could be
// misreported as not requiring a model without a dedicated SPI field.
func adapterRequiresModel(adapter systemoneprovider.Adapter, defaultEndpoint string) bool {
	validator, ok := adapter.(systemoneprovider.InstanceValidator)
	if !ok {
		return false
	}
	if err := validator.ValidateInstance(systemoneprovider.InstanceView{Endpoint: defaultEndpoint}); err == nil {
		return false
	}
	return validator.ValidateInstance(systemoneprovider.InstanceView{Model: "example-model", Endpoint: defaultEndpoint}) == nil
}

// handleAdminSystemOneInstances serves GET (list) and POST (create) on
// /api/v1/admin/system-one/instances.
//
// Route metadata (RouteHubAdmin, permission system_one_instance.read,
// SessionOnly) gates every request before this handler runs; POST additionally
// checks system_one_instance.create inline.
func (s *Server) handleAdminSystemOneInstances(w http.ResponseWriter, r *http.Request) {
	if !s.experimentEnabled(experiments.SystemOne) {
		NotFound(w, "route")
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.listSystemOneInstances(w, r)
	case http.MethodPost:
		user, ok := s.requireSystemOneInstancePermission(w, r, "hub", "system_one_instance.create", "create")
		if !ok {
			return
		}
		s.createSystemOneInstance(w, r, user)
	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodPost)
	}
}

// handleAdminSystemOneInstanceByName serves GET, PATCH, and DELETE on
// /api/v1/admin/system-one/instances/{name}, GET on
// /api/v1/admin/system-one/instances/{name}/projects, and POST on
// /api/v1/admin/system-one/instances/{name}/probe.
func (s *Server) handleAdminSystemOneInstanceByName(w http.ResponseWriter, r *http.Request) {
	if !s.experimentEnabled(experiments.SystemOne) {
		NotFound(w, "route")
		return
	}
	name, action := extractAction(r, "/api/v1/admin/system-one/instances")
	if name == "" {
		if action != "" {
			NotFound(w, "route")
			return
		}
		BadRequest(w, "instance name is required")
		return
	}

	switch action {
	case "":
		switch r.Method {
		case http.MethodGet:
			s.getSystemOneInstance(w, r, name)
		case http.MethodPatch:
			user, ok := s.requireSystemOneInstancePermission(w, r, name, "system_one_instance.update", "update")
			if !ok {
				return
			}
			updateSystemOneInstance(s, w, r, name, user)
		case http.MethodDelete:
			user, ok := s.requireSystemOneInstancePermission(w, r, name, "system_one_instance.delete", "delete")
			if !ok {
				return
			}
			s.deleteSystemOneInstance(w, r, name, user)
		default:
			MethodNotAllowed(w, http.MethodGet, http.MethodPatch, http.MethodDelete)
		}
	case "probe":
		if r.Method != http.MethodPost {
			MethodNotAllowed(w, http.MethodPost)
			return
		}
		user, ok := s.requireSystemOneInstancePermission(w, r, name, "system_one_instance.execute", "execute")
		if !ok {
			return
		}
		s.probeSystemOneInstance(w, r, name, user)
	case "projects":
		if r.Method != http.MethodGet {
			MethodNotAllowed(w, http.MethodGet)
			return
		}
		s.listSystemOneInstanceProjects(w, r, name)
	default:
		NotFound(w, "route")
	}
}

func readBoundedJSONStrict(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) bool {
	if r.Body == nil {
		ValidationError(w, "empty request body", nil)
		return false
	}
	limited := http.MaxBytesReader(w, r.Body, maxBytes)
	defer func() { _ = limited.Close() }()

	dec := json.NewDecoder(limited)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, ErrCodeValidationError,
				fmt.Sprintf("request body exceeds maximum size of %d bytes", maxBytes), nil)
			return false
		}
		ValidationError(w, safeSystemOneJSONError(err), nil)
		return false
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, ErrCodeValidationError,
				fmt.Sprintf("request body exceeds maximum size of %d bytes", maxBytes), nil)
			return false
		}
		ValidationError(w, "request body must contain a single JSON object", nil)
		return false
	}
	return true
}

// safeSystemOneJSONError formats JSON decode errors without echoing raw string
// values from the request body (such as API keys or probe text).
func safeSystemOneJSONError(err error) string {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "invalid or truncated JSON request body"
	}
	var synErr *json.SyntaxError
	if errors.As(err, &synErr) {
		return fmt.Sprintf("malformed JSON at byte offset %d", synErr.Offset)
	}
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		if typeErr.Field != "" {
			return fmt.Sprintf("invalid JSON value for field %q (expected %s)", typeErr.Field, typeErr.Type.String())
		}
		return fmt.Sprintf("invalid JSON value (expected %s)", typeErr.Type.String())
	}
	const unknownFieldPrefix = "json: unknown field "
	if msg := err.Error(); strings.HasPrefix(msg, unknownFieldPrefix) {
		return msg
	}
	return "invalid JSON request body"
}

func defaultSystemOneAdapterEndpoint(adapter systemoneprovider.Adapter) string {
	if defaulter, ok := adapter.(systemoneprovider.EndpointDefaulter); ok {
		return strings.TrimSpace(defaulter.DefaultEndpoint())
	}
	return ""
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func safeSystemOneAdapterConfigMessage(err error) string {
	var ptr *systemoneprovider.ProviderError
	if errors.As(err, &ptr) && ptr != nil && hasControlChars(ptr.Message) {
		return "adapter rejected instance configuration"
	}
	var val systemoneprovider.ProviderError
	if errors.As(err, &val) && hasControlChars(val.Message) {
		return "adapter rejected instance configuration"
	}
	if pe, ok := systemoneprovider.AsProviderError(err); ok {
		msg := truncateUTF8Bytes(pe.Message, maxSystemOneAdapterErrorMessageBytes)
		if msg != "" && utf8.ValidString(msg) && !hasControlChars(msg) {
			return msg
		}
	}
	return "adapter rejected instance configuration"
}

func validateSystemOneEndpoint(raw, defaultEndpoint, adapterName string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		trimmed = strings.TrimSpace(defaultEndpoint)
	}
	if trimmed == "" {
		return "", fmt.Errorf("endpoint is required for adapter %q", adapterName)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", errors.New("endpoint must be a valid https URL")
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return "", errors.New("endpoint scheme must be https")
	}
	if u.Host == "" || u.Hostname() == "" {
		return "", errors.New("endpoint must include a hostname")
	}
	if u.User != nil {
		return "", errors.New("endpoint must not include userinfo credentials")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("endpoint must not include query parameters or fragments")
	}
	u.Scheme = "https"
	if u.Path == "/" {
		u.Path = ""
		u.RawPath = ""
	}
	return u.String(), nil
}

func validateSystemOneOptions(opts map[string]string) (map[string]string, error) {
	if len(opts) == 0 {
		return nil, nil
	}
	if len(opts) > maxSystemOneOptionsEntries {
		return nil, fmt.Errorf("options exceeds maximum of %d entries", maxSystemOneOptionsEntries)
	}
	clean := make(map[string]string, len(opts))
	for k, v := range opts {
		key := strings.TrimSpace(k)
		if key == "" || key != k || len(key) > maxSystemOneOptionKeyBytes {
			return nil, fmt.Errorf("invalid options key %q", k)
		}
		for i := 0; i < len(key); i++ {
			b := key[i]
			if b <= 0x20 || b >= 0x7f {
				return nil, fmt.Errorf("options key %q must contain printable ASCII characters only", key)
			}
		}
		lowerKey := strings.ToLower(key)
		for _, forbidden := range forbiddenSystemOneOptionSubstrings {
			if strings.Contains(lowerKey, forbidden) {
				return nil, fmt.Errorf("options key %q is not permitted: credentials must not be stored in options", key)
			}
		}
		if !utf8.ValidString(v) || len(v) > maxSystemOneOptionValueBytes {
			return nil, fmt.Errorf("options value for %q must be valid UTF-8 of at most %d bytes", key, maxSystemOneOptionValueBytes)
		}
		for _, r := range v {
			if r < 0x20 || r == 0x7f {
				return nil, fmt.Errorf("options value for %q must not contain control characters", key)
			}
		}
		clean[key] = v
	}
	return clean, nil
}

func parseSystemOneLimits(dto *SystemOneInstanceLimitsDTO) (store.SystemOneInstanceLimits, error) {
	if dto == nil {
		return store.SystemOneInstanceLimits{}, nil
	}
	if dto.MaxInFlight < 0 {
		return store.SystemOneInstanceLimits{}, errors.New("limits.maxInFlight must be >= 0")
	}
	if math.IsNaN(dto.RatePerSec) || math.IsInf(dto.RatePerSec, 0) || dto.RatePerSec < 0 {
		return store.SystemOneInstanceLimits{}, errors.New("limits.ratePerSec must be a finite number >= 0")
	}
	const minPositiveSystemOneRatePerSec = 1e-6
	if dto.RatePerSec > 0 && dto.RatePerSec < minPositiveSystemOneRatePerSec {
		return store.SystemOneInstanceLimits{}, fmt.Errorf("limits.ratePerSec must be 0 or >= %g", minPositiveSystemOneRatePerSec)
	}
	if dto.MaxInputTokens < 0 {
		return store.SystemOneInstanceLimits{}, errors.New("limits.maxInputTokens must be >= 0")
	}
	var callTimeout time.Duration
	if raw := strings.TrimSpace(dto.CallTimeout); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			return store.SystemOneInstanceLimits{}, fmt.Errorf("invalid limits.callTimeout %q: must be a Go duration such as \"5s\"", raw)
		}
		if d <= 0 || d > systemoneruntime.MaxAllowedEvalTime {
			return store.SystemOneInstanceLimits{}, fmt.Errorf("limits.callTimeout must be > 0 and <= %s", systemoneruntime.MaxAllowedEvalTime)
		}
		callTimeout = d
	}
	return store.SystemOneInstanceLimits{
		MaxInFlight:    dto.MaxInFlight,
		RatePerSec:     dto.RatePerSec,
		MaxInputTokens: dto.MaxInputTokens,
		CallTimeout:    callTimeout,
	}, nil
}

func hasControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func resolveAdapterAuthSchemeForCreate(caps systemoneprovider.Capabilities, authKind string) (systemoneprovider.AuthScheme, bool) {
	if len(caps.SupportedAuth) > 0 {
		scheme, ok := caps.SupportedAuth[authKind]
		return scheme, ok
	}
	switch authKind {
	case store.SystemOneAuthKindAPIKey:
		switch caps.AuthScheme.Kind {
		case systemoneprovider.AuthKindBearer, systemoneprovider.AuthKindHeader:
			return caps.AuthScheme, true
		default:
			return systemoneprovider.AuthScheme{}, false
		}
	case store.SystemOneAuthKindGoogleAccessToken:
		if caps.AuthScheme.Kind == systemoneprovider.AuthKindGoogleAccessToken {
			return caps.AuthScheme, true
		}
		return systemoneprovider.AuthScheme{}, false
	default:
		return systemoneprovider.AuthScheme{}, false
	}
}

func validateSystemOneGoogleScopes(authReq *CreateSystemOneInstanceAuthRequest) ([]string, error) {
	if authReq == nil || len(authReq.Scopes) == 0 {
		return nil, errors.New("auth.scopes is required and must be non-empty for google_access_token auth")
	}
	rawScopes := authReq.Scopes
	if len(rawScopes) > maxSystemOneAuthScopes {
		return nil, fmt.Errorf("auth.scopes exceeds maximum of %d scopes", maxSystemOneAuthScopes)
	}

	seen := make(map[string]struct{}, len(rawScopes))
	clean := make([]string, 0, len(rawScopes))
	for _, raw := range rawScopes {
		s := strings.TrimSpace(raw)
		if s == "" || s != raw || len(s) > maxSystemOneAuthScopeBytes {
			return nil, errors.New("invalid auth scope: must be a trimmed https://www.googleapis.com/auth/ URL")
		}
		if !strings.HasPrefix(s, systemoneprovider.GoogleScopePrefix) || len(s) <= len(systemoneprovider.GoogleScopePrefix) {
			return nil, fmt.Errorf("invalid auth scope: must start with %q", systemoneprovider.GoogleScopePrefix)
		}
		for i := 0; i < len(s); i++ {
			b := s[i]
			if b < 0x21 || b > 0x7e || b == '?' || b == '#' {
				return nil, errors.New("invalid auth scope: contains disallowed URL characters")
			}
		}
		if _, dup := seen[s]; !dup {
			seen[s] = struct{}{}
			clean = append(clean, s)
		}
	}
	if len(clean) == 0 {
		return nil, errors.New("auth.scopes is required and must be non-empty for google_access_token auth")
	}
	return clean, nil
}

func (s *Server) createSystemOneInstance(w http.ResponseWriter, r *http.Request, user UserIdentity) {
	ctx := r.Context()

	var req CreateSystemOneInstanceRequest
	if !readBoundedJSONStrict(w, r, maxCreateSystemOneInstanceBodyBytes, &req) {
		return
	}

	name := strings.TrimSpace(req.Name)
	if !store.IsValidSystemOneInstanceName(name) {
		ValidationError(w, "invalid instance name: must be a lowercase alphanumeric slug (1..63 characters)", nil)
		return
	}

	adapterName := strings.TrimSpace(req.Adapter)
	if adapterName == "" {
		ValidationError(w, "adapter is required", nil)
		return
	}
	adapter, ok := s.SystemOneProviderRegistry().Lookup(adapterName)
	if !ok {
		ValidationError(w, fmt.Sprintf("unknown System One adapter %q", adapterName), nil)
		return
	}

	authKind := store.SystemOneAuthKindAPIKey
	if req.Auth != nil && strings.TrimSpace(req.Auth.Kind) != "" {
		authKind = strings.TrimSpace(req.Auth.Kind)
	}
	if authKind != store.SystemOneAuthKindAPIKey && authKind != store.SystemOneAuthKindGoogleAccessToken {
		ValidationError(w, fmt.Sprintf("auth kind %q: auth kind not yet supported", authKind), nil)
		return
	}

	if req.AllowPrivateNetwork {
		ValidationError(w, "allowPrivateNetwork is not supported in P1", nil)
		return
	}

	endpoint, err := validateSystemOneEndpoint(req.Endpoint, defaultSystemOneAdapterEndpoint(adapter), adapterName)
	if err != nil {
		ValidationError(w, err.Error(), nil)
		return
	}

	model := strings.TrimSpace(req.Model)
	if len(model) > maxSystemOneModelBytes || !utf8.ValidString(model) || hasControlChars(model) {
		ValidationError(w, "invalid model identifier", nil)
		return
	}

	location := strings.TrimSpace(req.Location)
	if len(location) > maxSystemOneLocationBytes || !utf8.ValidString(location) || hasControlChars(location) {
		ValidationError(w, "invalid location", nil)
		return
	}

	opts, err := validateSystemOneOptions(req.Options)
	if err != nil {
		ValidationError(w, err.Error(), nil)
		return
	}

	limits, err := parseSystemOneLimits(req.Limits)
	if err != nil {
		ValidationError(w, err.Error(), nil)
		return
	}

	instView := systemoneprovider.InstanceView{
		Name:     name,
		Model:    model,
		Endpoint: endpoint,
		Location: location,
		Options:  maps.Clone(opts),
	}
	caps, err := adapter.Capabilities(instView)
	if err != nil {
		ValidationError(w, safeSystemOneAdapterConfigMessage(err), nil)
		return
	}
	if !caps.SideEffectFree {
		ValidationError(w, "adapter must be side-effect-free", nil)
		return
	}
	if _, supported := resolveAdapterAuthSchemeForCreate(caps, authKind); !supported {
		ValidationError(w, fmt.Sprintf("adapter %q does not support auth kind %q", adapterName, authKind), nil)
		return
	}
	if validator, ok := adapter.(systemoneprovider.InstanceValidator); ok {
		if err := validator.ValidateInstance(instView); err != nil {
			ValidationError(w, safeSystemOneAdapterConfigMessage(err), nil)
			return
		}
	}

	var (
		apiKey             string
		authScopes         []string
		secretName         string
		usesInternalSecret bool
	)
	id := api.NewUUID()
	actorID := user.ID()

	switch authKind {
	case store.SystemOneAuthKindAPIKey:
		if req.Auth != nil {
			if len(req.Auth.Scopes) > 0 || strings.TrimSpace(req.Auth.Audience) != "" {
				ValidationError(w, "auth scopes and audience are not supported for api_key auth", nil)
				return
			}
			if hdr := strings.TrimSpace(req.Auth.HeaderName); hdr != "" && !strings.EqualFold(hdr, "Authorization") {
				ValidationError(w, "custom auth headerName is not supported in P1", nil)
				return
			}
		}
		if _, hasQP := opts[systemoneprovider.OptionQuotaProject]; hasQP {
			ValidationError(w, "options.quota_project is only supported when auth.kind is \"google_access_token\"", nil)
			return
		}
		if req.APIKey != "" && req.Auth != nil && req.Auth.APIKey != "" && req.APIKey != req.Auth.APIKey {
			ValidationError(w, "conflicting apiKey values in request", nil)
			return
		}
		apiKey = req.APIKey
		if apiKey == "" && req.Auth != nil {
			apiKey = req.Auth.APIKey
		}

		var defaultRefName string
		if defRefer, ok := adapter.(systemoneprovider.DefaultSecretRefer); ok {
			defaultRefName = strings.TrimSpace(defRefer.DefaultSecretRefName())
		}
		hasExplicitSecretRef := req.Auth != nil && req.Auth.SecretRef != nil
		if hasExplicitSecretRef && apiKey != "" {
			ValidationError(w, "apiKey and auth.secretRef are mutually exclusive", nil)
			return
		}

		if hasExplicitSecretRef || (apiKey == "" && defaultRefName != "") {
			allowedSecretNames := s.allowedSecretNamesFor(adapter)
			if len(allowedSecretNames) == 0 {
				ValidationError(w, fmt.Sprintf("adapter %q does not support named secret references", adapterName), nil)
				return
			}
			canonEndpoint, pinnedOK := systemoneprovider.MatchesAdapterDefaultEndpoint(adapter, req.Endpoint)
			if !pinnedOK {
				ValidationError(w, "custom endpoints require an owned API-key credential; named-secret instances must use the adapter's default endpoint", nil)
				return
			}
			endpoint = canonEndpoint
			refName := defaultRefName
			refScope := systemoneprovider.DefaultSecretRefScope
			if hasExplicitSecretRef {
				if req.Auth.SecretRef.Name != "" {
					refName = req.Auth.SecretRef.Name
				} else if defaultRefName == "" {
					refName = ""
				}
				if rawScope := strings.TrimSpace(req.Auth.SecretRef.Scope); rawScope != "" {
					refScope = rawScope
				}
			}
			if !systemoneprovider.IsValidSecretRefName(refName) ||
				isSystemOneReservedSecretKey(refName) ||
				isHubInfrastructureSecretKey(refName) {
				ValidationError(w, "invalid auth.secretRef.name: must match ^[A-Za-z_][A-Za-z0-9_]{0,127}$ and must not reference reserved or Hub-internal secrets", nil)
				return
			}
			if !slices.Contains(allowedSecretNames, refName) {
				ValidationError(w, fmt.Sprintf("invalid auth.secretRef.name: secret name is not permitted for adapter %q", adapterName), nil)
				return
			}
			if !systemoneprovider.IsValidSecretRefScope(refScope) {
				ValidationError(w, "invalid auth.secretRef.scope: must be \"hub\", \"project\", or \"project_or_hub\"", nil)
				return
			}
			allowedRef, checkErr := s.validateNamedSecretRefAtCreate(ctx, refName, refScope)
			if checkErr != nil {
				InternalError(w)
				return
			}
			if !allowedRef {
				ValidationError(w, "invalid auth.secretRef: named secret must have type \"environment\" or \"variable\" (internal and file secrets are refused)", nil)
				return
			}
			secretName = refName
			if opts == nil {
				opts = make(map[string]string, 1)
			}
			opts[systemoneprovider.OptionSecretScope] = refScope
		} else {
			if len(apiKey) > maxSystemOneAPIKeyBytes || !isValidSystemOneAPIKey(apiKey) {
				ValidationError(w, "apiKey is required and must be a non-empty credential free of control characters", nil)
				return
			}
			if s.secretBackend == nil {
				writeError(w, http.StatusNotImplemented, ErrCodeNotImplemented, "Secret backend is not configured", nil)
				return
			}
			secretName = systemOneInstanceSecretName(id)
			usesInternalSecret = true
		}

	case store.SystemOneAuthKindGoogleAccessToken:
		if req.APIKey != "" || (req.Auth != nil && req.Auth.APIKey != "") {
			ValidationError(w, "apiKey must not be provided when auth.kind is \"google_access_token\"", nil)
			return
		}
		if req.Auth != nil {
			if req.Auth.SecretRef != nil {
				ValidationError(w, "auth.secretRef is not supported when auth.kind is \"google_access_token\"", nil)
				return
			}
			if strings.TrimSpace(req.Auth.HeaderName) != "" {
				ValidationError(w, "auth.headerName is not supported for google_access_token auth", nil)
				return
			}
			if strings.TrimSpace(req.Auth.Audience) != "" {
				ValidationError(w, "auth.audience is not supported for google_access_token auth", nil)
				return
			}
		}
		canonEndpoint, pinnedOK := systemoneprovider.MatchesAdapterDefaultEndpoint(adapter, req.Endpoint)
		if !pinnedOK {
			ValidationError(w, "custom endpoints require an owned API-key credential; google_access_token instances must use the adapter's default endpoint", nil)
			return
		}
		endpoint = canonEndpoint
		authScopes, err = validateSystemOneGoogleScopes(req.Auth)
		if err != nil {
			ValidationError(w, err.Error(), nil)
			return
		}
		if qp, hasQP := opts[systemoneprovider.OptionQuotaProject]; hasQP {
			if err := egress.ValidateQuotaProject(qp); err != nil {
				ValidationError(w, "invalid options.quota_project: must be a valid GCP project ID (6..30 lowercase letters, digits, or hyphens)", nil)
				return
			}
		} else if meta, ok := s.peekSystemOneADCMetadata(authScopes); ok && meta.CredentialType == SystemOneADCTypeAuthorizedUser {
			ValidationError(w, "options.quota_project is required when using authorized_user Application Default Credentials", map[string]any{
				"reason": string(systemoneprovider.FailInvalidRequest),
			})
			return
		}
	}

	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}

	inst := &store.SystemOneInstance{
		ID:       id,
		Name:     name,
		Adapter:  adapterName,
		Model:    model,
		Endpoint: endpoint,
		Location: location,
		Auth: store.SystemOneInstanceAuth{
			Kind:       authKind,
			SecretName: secretName,
			Scopes:     authScopes,
		},
		Options:             opts,
		Limits:              limits,
		AllowPrivateNetwork: false,
		Enabled:             enabled,
		CreatedBy:           actorID,
		UpdatedBy:           actorID,
	}

	// Pre-check name uniqueness before writing to the secret backend so
	// duplicate creates fail cleanly without churning secret storage.
	if existing, lookupErr := s.store.GetSystemOneInstanceByName(ctx, name); lookupErr == nil && existing != nil {
		Conflict(w, fmt.Sprintf("System One instance %q already exists", name))
		return
	} else if lookupErr != nil && !errors.Is(lookupErr, store.ErrNotFound) {
		InternalError(w)
		return
	}

	if usesInternalSecret {
		if _, err = s.setSystemOneInstanceSecret(ctx, id, apiKey, actorID); err != nil {
			s.logSystemOneAudit().Error("Failed to store System One instance credential",
				"instance_id", id,
				"instance_name", name,
				"secret_name", secretName,
				"actor_id", actorID,
			)
			InternalError(w)
			return
		}
	}

	if err := s.store.CreateSystemOneInstance(ctx, inst); err != nil {
		if usesInternalSecret {
			// Roll back the hub-scoped internal secret if row creation fails.
			if rbErr := s.deleteSystemOneInstanceSecret(ctx, secretName); rbErr != nil {
				s.logSystemOneAudit().Error("Failed to roll back System One instance credential after store failure",
					"instance_id", id,
					"instance_name", name,
					"secret_name", secretName,
					"actor_id", actorID,
				)
			}
		}
		if errors.Is(err, store.ErrAlreadyExists) {
			Conflict(w, fmt.Sprintf("System One instance %q already exists", name))
			return
		}
		if errors.Is(err, store.ErrInvalidInput) {
			ValidationError(w, "invalid System One instance configuration", nil)
			return
		}
		InternalError(w)
		return
	}

	s.logSystemOneAudit().Info("System One instance created",
		"instance_id", inst.ID,
		"instance_name", inst.Name,
		"adapter", inst.Adapter,
		"model", inst.Model,
		"endpoint", inst.Endpoint,
		"auth_kind", inst.Auth.Kind,
		"secret_name", inst.Auth.SecretName,
		"revision", inst.Revision,
		"actor_id", actorID,
	)

	writeJSON(w, http.StatusCreated, s.toSystemOneInstanceResponse(ctx, inst))
}

func (s *Server) listSystemOneInstances(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var filter store.SystemOneInstanceFilter
	if adapter := strings.TrimSpace(q.Get("adapter")); adapter != "" {
		filter.Adapter = adapter
	}
	if enabledRaw := strings.TrimSpace(q.Get("enabled")); enabledRaw != "" {
		v, err := strconv.ParseBool(enabledRaw)
		if err != nil {
			ValidationError(w, "query parameter \"enabled\" must be a boolean", nil)
			return
		}
		filter.Enabled = &v
	}

	var listOpts store.ListOptions
	if cursor := strings.TrimSpace(q.Get("cursor")); cursor != "" {
		listOpts.Cursor = cursor
	}
	if limitRaw := strings.TrimSpace(q.Get("limit")); limitRaw != "" {
		n, err := strconv.Atoi(limitRaw)
		if err != nil || n <= 0 || n > 500 {
			ValidationError(w, "query parameter \"limit\" must be an integer between 1 and 500", nil)
			return
		}
		listOpts.Limit = n
	}

	res, err := s.store.ListSystemOneInstances(r.Context(), filter, listOpts)
	if err != nil {
		if errors.Is(err, store.ErrInvalidInput) {
			ValidationError(w, "invalid pagination parameters", nil)
			return
		}
		InternalError(w)
		return
	}

	items := make([]SystemOneInstanceResponse, 0, len(res.Items))
	for i := range res.Items {
		items = append(items, s.toSystemOneInstanceResponse(r.Context(), &res.Items[i]))
	}
	writeJSON(w, http.StatusOK, ListSystemOneInstancesResponse{
		Instances:  items,
		NextCursor: res.NextCursor,
		TotalCount: res.TotalCount,
	})
}

func (s *Server) getSystemOneInstance(w http.ResponseWriter, r *http.Request, name string) {
	if !store.IsValidSystemOneInstanceName(name) {
		NotFound(w, "system_one_instance")
		return
	}
	inst, err := s.store.GetSystemOneInstanceByName(r.Context(), name)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "system_one_instance")
			return
		}
		InternalError(w)
		return
	}
	writeJSON(w, http.StatusOK, s.toSystemOneInstanceResponse(r.Context(), inst))
}

func updateSystemOneInstance(s *Server, w http.ResponseWriter, r *http.Request, name string, user UserIdentity) {
	ctx := r.Context()
	if !store.IsValidSystemOneInstanceName(name) {
		NotFound(w, "system_one_instance")
		return
	}

	var req UpdateSystemOneInstanceRequest
	if !readBoundedJSONStrict(w, r, maxCreateSystemOneInstanceBodyBytes, &req) {
		return
	}

	if req.ExpectedRevision != nil && *req.ExpectedRevision <= 0 {
		ValidationError(w, "expectedRevision must be a positive integer", nil)
		return
	}

	existing, err := s.store.GetSystemOneInstanceByName(ctx, name)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "system_one_instance")
			return
		}
		InternalError(w)
		return
	}

	adapter, ok := s.SystemOneProviderRegistry().Lookup(existing.Adapter)
	if !ok {
		ValidationError(w, fmt.Sprintf("unknown System One adapter %q", existing.Adapter), nil)
		return
	}

	existingAuthKind := existing.Auth.Kind
	if existingAuthKind == "" {
		existingAuthKind = store.SystemOneAuthKindAPIKey
	}
	if existingAuthKind != store.SystemOneAuthKindAPIKey && existingAuthKind != store.SystemOneAuthKindGoogleAccessToken {
		ValidationError(w, fmt.Sprintf("auth kind %q: auth kind not yet supported", existingAuthKind), nil)
		return
	}
	existingSecScope, isNamedRef := systemoneprovider.SecretRefModeFromOptions(existing.Options)

	model := existing.Model
	if req.Model != nil {
		model = strings.TrimSpace(*req.Model)
		if len(model) > maxSystemOneModelBytes || !utf8.ValidString(model) || hasControlChars(model) {
			ValidationError(w, "invalid model identifier", nil)
			return
		}
	}

	location := existing.Location
	if req.Location != nil {
		location = strings.TrimSpace(*req.Location)
		if len(location) > maxSystemOneLocationBytes || !utf8.ValidString(location) || hasControlChars(location) {
			ValidationError(w, "invalid location", nil)
			return
		}
	}

	enabled := existing.Enabled
	if req.Enabled != nil {
		enabled = *req.Enabled
	}

	limits := existing.Limits
	if req.Limits != nil {
		merged := SystemOneInstanceLimitsDTO{
			MaxInFlight:    existing.Limits.MaxInFlight,
			RatePerSec:     existing.Limits.RatePerSec,
			MaxInputTokens: existing.Limits.MaxInputTokens,
		}
		if existing.Limits.CallTimeout > 0 {
			merged.CallTimeout = existing.Limits.CallTimeout.String()
		}
		if req.Limits.MaxInFlight != nil {
			merged.MaxInFlight = *req.Limits.MaxInFlight
		}
		if req.Limits.RatePerSec != nil {
			merged.RatePerSec = *req.Limits.RatePerSec
		}
		if req.Limits.MaxInputTokens != nil {
			merged.MaxInputTokens = *req.Limits.MaxInputTokens
		}
		if req.Limits.CallTimeout != nil {
			merged.CallTimeout = *req.Limits.CallTimeout
		}
		limits, err = parseSystemOneLimits(&merged)
		if err != nil {
			ValidationError(w, err.Error(), nil)
			return
		}
	}

	// Build user-visible options (never containing internal OptionSecretScope).
	var userOpts map[string]string
	if req.Options != nil {
		userOpts, err = validateSystemOneOptions(*req.Options)
		if err != nil {
			ValidationError(w, err.Error(), nil)
			return
		}
	} else if len(existing.Options) > 0 {
		for k, v := range existing.Options {
			if k == systemoneprovider.OptionSecretScope {
				continue
			}
			if userOpts == nil {
				userOpts = make(map[string]string, len(existing.Options))
			}
			userOpts[k] = v
		}
	}

	endpoint := existing.Endpoint
	switch {
	case existingAuthKind == store.SystemOneAuthKindAPIKey && !isNamedRef:
		if req.Endpoint != nil {
			endpoint, err = validateSystemOneEndpoint(*req.Endpoint, defaultSystemOneAdapterEndpoint(adapter), existing.Adapter)
			if err != nil {
				ValidationError(w, err.Error(), nil)
				return
			}
		}
	case existingAuthKind == store.SystemOneAuthKindAPIKey && isNamedRef:
		if req.Endpoint != nil {
			canonEndpoint, pinnedOK := systemoneprovider.MatchesAdapterDefaultEndpoint(adapter, *req.Endpoint)
			if !pinnedOK {
				ValidationError(w, "custom endpoints require an owned API-key credential; named-secret instances must use the adapter's default endpoint", nil)
				return
			}
			endpoint = canonEndpoint
		}
	case existingAuthKind == store.SystemOneAuthKindGoogleAccessToken:
		if req.Endpoint != nil {
			canonEndpoint, pinnedOK := systemoneprovider.MatchesAdapterDefaultEndpoint(adapter, *req.Endpoint)
			if !pinnedOK {
				ValidationError(w, "custom endpoints require an owned API-key credential; google_access_token instances must use the adapter's default endpoint", nil)
				return
			}
			endpoint = canonEndpoint
		}
	}

	if req.APIKey != "" && req.Auth != nil && req.Auth.APIKey != "" && req.APIKey != req.Auth.APIKey {
		ValidationError(w, "conflicting apiKey values in request", nil)
		return
	}
	newAPIKey := req.APIKey
	if newAPIKey == "" && req.Auth != nil {
		newAPIKey = req.Auth.APIKey
	}

	secretName := existing.Auth.SecretName
	authScopes := slices.Clone(existing.Auth.Scopes)
	storedOpts := maps.Clone(userOpts)
	var rotateOwnedKey bool

	switch {
	case existingAuthKind == store.SystemOneAuthKindAPIKey && !isNamedRef:
		if req.Auth != nil {
			if req.Auth.SecretRef != nil {
				ValidationError(w, "cannot set auth.secretRef on an owned API-key instance; auth mode cannot be changed", nil)
				return
			}
			if req.Auth.Scopes != nil {
				ValidationError(w, "auth.scopes is only supported when auth.kind is \"google_access_token\"", nil)
				return
			}
		}
		if _, hasQP := userOpts[systemoneprovider.OptionQuotaProject]; hasQP {
			ValidationError(w, "options.quota_project is only supported when auth.kind is \"google_access_token\"", nil)
			return
		}
		if newAPIKey != "" {
			if len(newAPIKey) > maxSystemOneAPIKeyBytes || !isValidSystemOneAPIKey(newAPIKey) {
				ValidationError(w, "apiKey must be a non-empty credential free of control characters", nil)
				return
			}
			if s.secretBackend == nil {
				writeError(w, http.StatusNotImplemented, ErrCodeNotImplemented, "Secret backend is not configured", nil)
				return
			}
			expectedSecretName := systemOneInstanceSecretName(existing.ID)
			if existing.Auth.SecretName != expectedSecretName {
				ValidationError(w, "instance does not own a rotatable internal API-key secret", nil)
				return
			}
			rotateOwnedKey = true
		}

	case existingAuthKind == store.SystemOneAuthKindAPIKey && isNamedRef:
		if newAPIKey != "" {
			ValidationError(w, "cannot set apiKey on a named-secret instance; auth mode cannot be changed", nil)
			return
		}
		if req.Auth != nil && req.Auth.Scopes != nil {
			ValidationError(w, "auth.scopes is only supported when auth.kind is \"google_access_token\"", nil)
			return
		}
		if _, hasQP := userOpts[systemoneprovider.OptionQuotaProject]; hasQP {
			ValidationError(w, "options.quota_project is only supported when auth.kind is \"google_access_token\"", nil)
			return
		}
		refName := existing.Auth.SecretName
		refScope := existingSecScope
		if req.Auth != nil && req.Auth.SecretRef != nil {
			allowedSecretNames := s.allowedSecretNamesFor(adapter)
			if len(allowedSecretNames) == 0 {
				ValidationError(w, fmt.Sprintf("adapter %q does not support named secret references", existing.Adapter), nil)
				return
			}
			if req.Auth.SecretRef.Name != "" {
				refName = req.Auth.SecretRef.Name
			}
			if rawScope := strings.TrimSpace(req.Auth.SecretRef.Scope); rawScope != "" {
				refScope = rawScope
			}
			if !systemoneprovider.IsValidSecretRefName(refName) ||
				isSystemOneReservedSecretKey(refName) ||
				isHubInfrastructureSecretKey(refName) {
				ValidationError(w, "invalid auth.secretRef.name: must match ^[A-Za-z_][A-Za-z0-9_]{0,127}$ and must not reference reserved or Hub-internal secrets", nil)
				return
			}
			if !slices.Contains(allowedSecretNames, refName) {
				ValidationError(w, fmt.Sprintf("invalid auth.secretRef.name: secret name is not permitted for adapter %q", existing.Adapter), nil)
				return
			}
			if !systemoneprovider.IsValidSecretRefScope(refScope) {
				ValidationError(w, "invalid auth.secretRef.scope: must be \"hub\", \"project\", or \"project_or_hub\"", nil)
				return
			}
			allowedRef, checkErr := s.validateNamedSecretRefAtCreate(ctx, refName, refScope)
			if checkErr != nil {
				InternalError(w)
				return
			}
			if !allowedRef {
				ValidationError(w, "invalid auth.secretRef: named secret must have type \"environment\" or \"variable\" (internal and file secrets are refused)", nil)
				return
			}
		}
		secretName = refName
		if storedOpts == nil {
			storedOpts = make(map[string]string, 1)
		}
		storedOpts[systemoneprovider.OptionSecretScope] = refScope

	case existingAuthKind == store.SystemOneAuthKindGoogleAccessToken:
		if newAPIKey != "" {
			ValidationError(w, "apiKey must not be provided when auth.kind is \"google_access_token\"", nil)
			return
		}
		if req.Auth != nil && req.Auth.SecretRef != nil {
			ValidationError(w, "auth.secretRef is not supported when auth.kind is \"google_access_token\"", nil)
			return
		}
		if req.Auth != nil && req.Auth.Scopes != nil {
			cleanScopes, scopeErr := validateSystemOneGoogleScopes(&CreateSystemOneInstanceAuthRequest{Scopes: req.Auth.Scopes})
			if scopeErr != nil {
				ValidationError(w, scopeErr.Error(), nil)
				return
			}
			authScopes = cleanScopes
		}
		if qp, hasQP := userOpts[systemoneprovider.OptionQuotaProject]; hasQP {
			if err := egress.ValidateQuotaProject(qp); err != nil {
				ValidationError(w, "invalid options.quota_project: must be a valid GCP project ID (6..30 lowercase letters, digits, or hyphens)", nil)
				return
			}
		} else if meta, ok := s.peekSystemOneADCMetadata(authScopes); ok && meta.CredentialType == SystemOneADCTypeAuthorizedUser {
			ValidationError(w, "options.quota_project is required when using authorized_user Application Default Credentials", map[string]any{
				"reason": string(systemoneprovider.FailInvalidRequest),
			})
			return
		}
	}

	instView := systemoneprovider.InstanceView{
		Name:     existing.Name,
		Model:    model,
		Endpoint: endpoint,
		Location: location,
		Options:  maps.Clone(userOpts),
	}
	caps, err := adapter.Capabilities(instView)
	if err != nil {
		ValidationError(w, safeSystemOneAdapterConfigMessage(err), nil)
		return
	}
	if !caps.SideEffectFree {
		ValidationError(w, "adapter must be side-effect-free", nil)
		return
	}
	if _, supported := resolveAdapterAuthSchemeForCreate(caps, existingAuthKind); !supported {
		ValidationError(w, fmt.Sprintf("adapter %q does not support auth kind %q", existing.Adapter, existingAuthKind), nil)
		return
	}
	if validator, ok := adapter.(systemoneprovider.InstanceValidator); ok {
		if err := validator.ValidateInstance(instView); err != nil {
			ValidationError(w, safeSystemOneAdapterConfigMessage(err), nil)
			return
		}
	}

	actorID := user.ID()
	next := existing.Clone()
	next.Model = model
	next.Endpoint = endpoint
	next.Location = location
	next.Auth = store.SystemOneInstanceAuth{
		Kind:       existingAuthKind,
		SecretName: secretName,
		HeaderName: existing.Auth.HeaderName,
		Scopes:     authScopes,
		Audience:   existing.Auth.Audience,
	}
	next.Options = storedOpts
	next.Limits = limits
	next.Enabled = enabled
	next.UpdatedBy = actorID
	if req.ExpectedRevision != nil {
		next.Revision = *req.ExpectedRevision
	} else {
		next.Revision = 0
	}

	if err := s.store.UpdateSystemOneInstance(ctx, next); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "system_one_instance")
			return
		}
		if errors.Is(err, store.ErrRevisionConflict) {
			Conflict(w, fmt.Sprintf("System One instance %q was modified concurrently (revision conflict)", existing.Name))
			return
		}
		if errors.Is(err, store.ErrInvalidInput) {
			ValidationError(w, "invalid System One instance configuration", nil)
			return
		}
		InternalError(w)
		return
	}

	if rotateOwnedKey {
		if _, err := s.setSystemOneInstanceSecret(ctx, existing.ID, newAPIKey, actorID); err != nil {
			s.logSystemOneAudit().Error("Failed to rotate System One instance credential",
				"instance_id", existing.ID,
				"instance_name", existing.Name,
				"secret_name", existing.Auth.SecretName,
				"actor_id", actorID,
			)
			InternalError(w)
			return
		}
	}

	s.logSystemOneAudit().Info("System One instance updated",
		"instance_id", next.ID,
		"instance_name", next.Name,
		"adapter", next.Adapter,
		"model", next.Model,
		"endpoint", next.Endpoint,
		"auth_kind", next.Auth.Kind,
		"secret_name", next.Auth.SecretName,
		"enabled", next.Enabled,
		"revision", next.Revision,
		"key_rotated", rotateOwnedKey,
		"actor_id", actorID,
	)

	writeJSON(w, http.StatusOK, s.toSystemOneInstanceResponse(ctx, next))
}

func (s *Server) listSystemOneInstanceProjects(w http.ResponseWriter, r *http.Request, name string) {
	if !store.IsValidSystemOneInstanceName(name) {
		NotFound(w, "system_one_instance")
		return
	}
	ctx := r.Context()
	inst, err := s.store.GetSystemOneInstanceByName(ctx, name)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "system_one_instance")
			return
		}
		InternalError(w)
		return
	}
	refs, err := s.store.ListSystemOneInstanceProjects(ctx, inst.Name)
	if err != nil {
		InternalError(w)
		return
	}
	projects := make([]SystemOneInstanceProjectRefDTO, 0, len(refs))
	for _, ref := range refs {
		projects = append(projects, SystemOneInstanceProjectRefDTO{
			ID:   ref.ID,
			Name: ref.Name,
		})
	}
	writeJSON(w, http.StatusOK, ListSystemOneInstanceProjectsResponse{
		Instance: inst.Name,
		Projects: projects,
	})
}

func (s *Server) deleteSystemOneInstance(w http.ResponseWriter, r *http.Request, name string, user UserIdentity) {
	ctx := r.Context()
	if !store.IsValidSystemOneInstanceName(name) {
		NotFound(w, "system_one_instance")
		return
	}
	inst, err := s.store.GetSystemOneInstanceByName(ctx, name)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "system_one_instance")
			return
		}
		InternalError(w)
		return
	}

	// Internal-secret cleanup on delete is decided strictly by the persisted
	// credential mode (no OptionSecretScope discriminator => legacy/inline
	// internal secret owned by this instance ID), never by a name-prefix
	// heuristic alone. Named-ref, ADC, and malformed/mismatched rows never
	// invoke secretBackend.Delete.
	_, isNamedRef := systemoneprovider.SecretRefModeFromOptions(inst.Options)
	if !isNamedRef && inst.Auth.Kind == store.SystemOneAuthKindAPIKey && inst.Auth.SecretName != "" {
		if inst.Auth.SecretName == systemOneInstanceSecretName(inst.ID) {
			if delErr := s.deleteSystemOneInstanceSecret(ctx, inst.Auth.SecretName); delErr != nil {
				s.logSystemOneAudit().Error("Failed to delete System One instance credential",
					"instance_id", inst.ID,
					"instance_name", inst.Name,
					"secret_name", inst.Auth.SecretName,
					"actor_id", user.ID(),
				)
				InternalError(w)
				return
			}
		}
	}

	if err := s.store.DeleteSystemOneInstance(ctx, inst.ID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			s.SystemOneRuntime().ForgetInstance(inst.ID)
			NotFound(w, "system_one_instance")
			return
		}
		InternalError(w)
		return
	}

	s.SystemOneRuntime().ForgetInstance(inst.ID)

	s.logSystemOneAudit().Info("System One instance deleted",
		"instance_id", inst.ID,
		"instance_name", inst.Name,
		"secret_name", inst.Auth.SecretName,
		"actor_id", user.ID(),
	)

	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) probeSystemOneInstance(w http.ResponseWriter, r *http.Request, name string, user UserIdentity) {
	ctx := r.Context()
	if !store.IsValidSystemOneInstanceName(name) {
		NotFound(w, "system_one_instance")
		return
	}

	inst, err := s.store.GetSystemOneInstanceByName(ctx, name)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "system_one_instance")
			return
		}
		InternalError(w)
		return
	}

	var req ProbeSystemOneInstanceRequest
	if !readBoundedJSONStrict(w, r, maxProbeSystemOneInstanceBodyBytes, &req) {
		return
	}

	evalProjectID, ok := s.resolveAndAuthorizeProbeProject(w, r, user, inst, req.Project)
	if !ok {
		return
	}

	rawSpec := bytes.TrimSpace(req.Spec)
	hasSpec := len(rawSpec) > 0 && !bytes.Equal(rawSpec, []byte("null"))

	if req.Models {
		if hasSpec || req.Probe != nil || req.ProbeText != nil || req.Kind != "" || len(req.Params) > 0 {
			ValidationError(w, "models probe must not combine \"models\": true with spec or probe inputs", nil)
			return
		}
		runtimeInst := storeSystemOneInstanceToRuntime(inst)
		models, listErr := s.SystemOneRuntime().ListModels(systemoneruntime.WithEvalProjectID(ctx, evalProjectID), runtimeInst)
		if listErr != nil {
			reason := string(systemoneprovider.FailInternal)
			if pe, ok := systemoneprovider.AsProviderError(listErr); ok && pe.Reason.Valid() {
				if pe.Reason == systemoneprovider.FailUnsupported {
					ValidationError(w, "adapter does not support model listing", map[string]any{
						"reason": string(pe.Reason),
					})
					return
				}
				reason = string(pe.Reason)
			}
			s.logSystemOneAudit().Info("System One models probe completed",
				"instance_name", inst.Name,
				"adapter", inst.Adapter,
				"class", string(systemoneruntime.ClassFailed),
				"reason", reason,
				"actor_id", user.ID(),
			)
			writeJSON(w, http.StatusOK, ProbeSystemOneInstanceResponse{
				Class:  systemoneruntime.ClassFailed,
				Reason: reason,
			})
			return
		}

		s.logSystemOneAudit().Info("System One models probe completed",
			"instance_name", inst.Name,
			"adapter", inst.Adapter,
			"class", string(systemoneruntime.ClassSuccess),
			"model_count", len(models),
			"actor_id", user.ID(),
		)
		writeJSON(w, http.StatusOK, ProbeSystemOneInstanceResponse{
			Class:  systemoneruntime.ClassSuccess,
			Models: models,
		})
		return
	}

	if !hasSpec {
		ValidationError(w, "probe request must specify either \"models\": true or a non-empty \"spec\"", nil)
		return
	}
	if req.Probe != nil && req.ProbeText != nil {
		ValidationError(w, "probe request must not set both \"probe\" and \"probeText\"", nil)
		return
	}

	var probeText string
	var hasProbeText bool
	if req.Probe != nil {
		probeText = req.Probe.Text
		hasProbeText = true
	} else if req.ProbeText != nil {
		probeText = *req.ProbeText
		hasProbeText = true
	}
	if !hasProbeText {
		ValidationError(w, "probe.text is required when evaluating an inline spec", nil)
		return
	}

	runtimeInst := storeSystemOneInstanceToRuntime(inst)
	var capsLimits *spec.CapabilityLimits
	if adapter, ok := s.SystemOneProviderRegistry().Lookup(inst.Adapter); ok {
		if caps, capsErr := adapter.Capabilities(runtimeInst.View()); capsErr == nil {
			capsLimits = caps.SpecLimits()
		}
	}

	kind := spec.Kind(strings.TrimSpace(req.Kind))
	if kind == "" {
		kind = inferProbeSpecKind(rawSpec)
	}

	compiled, compileErr := spec.Compile(rawSpec, spec.CompileOptions{
		Kind:   kind,
		Params: req.Params,
		Caps:   capsLimits,
	})
	if compileErr != nil {
		var ce *spec.CompileError
		if errors.As(compileErr, &ce) {
			ValidationError(w, ce.Error(), map[string]any{
				"path":     ce.Path,
				"category": string(ce.Category),
			})
			return
		}
		ValidationError(w, "failed to compile System One probe spec", nil)
		return
	}

	if compiled.Spec.Binding.Instance != "" && compiled.Spec.Binding.Instance != inst.Name {
		ValidationError(w, fmt.Sprintf("spec binding.instance %q does not match target instance %q", compiled.Spec.Binding.Instance, inst.Name), nil)
		return
	}
	if compiled.Spec.Binding.Pool != "" {
		ValidationError(w, "spec binding.pool is not supported in P1", nil)
		return
	}

	ruleID := strings.TrimSpace(req.RuleID)
	if len(ruleID) > maxSystemOneRuleIDBytes || hasControlChars(ruleID) {
		ValidationError(w, "invalid ruleId", nil)
		return
	}

	input := systemoneruntime.ProbeInput(probeText)
	if len(req.Params) > 0 {
		input.Params = make(map[string]string, len(req.Params))
		for k, v := range req.Params {
			input.Params[k] = v
		}
	}

	decision, evalErr := s.SystemOneRuntime().Evaluate(ctx, compiled, input, systemoneruntime.EvalOptions{
		Instance:  &runtimeInst,
		Consumer:  "admin_probe",
		RuleID:    ruleID,
		ProjectID: evalProjectID,
	})

	eval := decision.Eval
	if eval == nil && evalErr != nil {
		eval, _ = systemoneruntime.EvaluationFrom(evalErr)
	}
	if eval != nil {
		if secScope, isNamedRef := systemoneprovider.SecretRefModeFromOptions(inst.Options); isNamedRef {
			if eval.Auth == nil {
				eval.Auth = &systemoneruntime.AuthProvenance{
					AuthKind: inst.Auth.Kind,
				}
			}
			if eval.Auth.SecretRef == nil {
				eval.Auth.SecretRef = &systemoneruntime.SecretRefProvenance{
					Name:  inst.Auth.SecretName,
					Scope: secScope,
				}
			} else if eval.Auth.SecretRef.Scope == "" {
				eval.Auth.SecretRef.Scope = secScope
			}
		}
		if inst.Auth.Kind == store.SystemOneAuthKindGoogleAccessToken {
			if eval.Auth == nil {
				eval.Auth = &systemoneruntime.AuthProvenance{
					AuthKind:     inst.Auth.Kind,
					Scopes:       slices.Clone(inst.Auth.Scopes),
					QuotaProject: systemoneprovider.FormatQuotaProjectProvenance(inst.Options[systemoneprovider.OptionQuotaProject]),
				}
			}
			if eval.Auth.CredentialType == "" {
				if meta, ok := s.peekSystemOneADCMetadata(inst.Auth.Scopes); ok {
					eval.Auth.CredentialType = meta.CredentialType
					eval.Auth.ServiceAccountEmail = meta.ServiceAccountEmail
				}
			}
		}
	}

	resp := ProbeSystemOneInstanceResponse{
		Class:      systemoneruntime.ClassFailed,
		Evaluation: eval,
	}
	if eval != nil {
		resp.Class = eval.Class
		resp.Reason = eval.Reason
	}
	if evalErr == nil && resp.Class == systemoneruntime.ClassSuccess {
		decDTO := &ProbeSystemOneDecision{
			Kind: decision.Kind,
		}
		switch decision.Kind {
		case spec.KindFilter, spec.KindJudgmentBool:
			b := decision.Bool
			decDTO.Bool = &b
		case spec.KindRoute, spec.KindJudgmentChoice:
			str := decision.String
			decDTO.String = &str
		}
		resp.Decision = decDTO
	}

	s.logSystemOneAudit().Info("System One spec probe completed",
		"instance_name", inst.Name,
		"instance_revision", inst.Revision,
		"adapter", inst.Adapter,
		"eval_id", func() string {
			if eval != nil {
				return eval.EvalID
			}
			return ""
		}(),
		"class", string(resp.Class),
		"reason", resp.Reason,
		"actor_id", user.ID(),
	)

	writeJSON(w, http.StatusOK, resp)
}

func inferProbeSpecKind(raw []byte) spec.Kind {
	type questionPeek struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	type specPeek struct {
		Questions []questionPeek `json:"questions"`
		Output    *struct {
			Question string   `json:"question"`
			Match    []string `json:"match"`
		} `json:"output"`
	}
	var env struct {
		Spec *specPeek `json:"spec"`
	}
	var sp specPeek
	if err := json.Unmarshal(raw, &env); err == nil && env.Spec != nil {
		sp = *env.Spec
	} else if err := json.Unmarshal(raw, &sp); err != nil {
		return spec.KindJudgments
	}
	if sp.Output == nil {
		return spec.KindJudgments
	}
	if len(sp.Output.Match) > 0 {
		return spec.KindFilter
	}
	for _, q := range sp.Questions {
		if q.ID == sp.Output.Question {
			switch q.Type {
			case spec.PrimitiveBinary:
				return spec.KindJudgmentBool
			case spec.PrimitiveChoice:
				return spec.KindJudgmentChoice
			}
		}
	}
	return spec.KindJudgments
}

// validateNamedSecretRefAtCreate validates the Hub-scope secret row (if
// present) when creating a named-secret instance with scope "hub" or
// "project_or_hub". A global instance has no project binding at create time, so
// project-scope rows are never scanned or read here; project rows are validated
// per evaluating project during resolution (resolveNamedSecretToken).
func (s *Server) validateNamedSecretRefAtCreate(ctx context.Context, refName, refScope string) (bool, error) {
	if s.store == nil {
		return true, nil
	}
	if refScope == systemoneprovider.SecretScopeHub || refScope == systemoneprovider.SecretScopeProjectOrHub {
		hubRows, err := s.store.ListSecrets(ctx, store.SecretFilter{
			Scope: store.ScopeHub,
			Key:   refName,
		})
		if err != nil {
			return false, err
		}
		for i := range hubRows {
			if !isAllowedNamedSecretType(hubRows[i].SecretType) {
				return false, nil
			}
		}
		if len(hubRows) == 0 && s.secretBackend != nil {
			meta, metaErr := s.secretBackend.GetMeta(ctx, refName, store.ScopeHub, s.hubID)
			if metaErr == nil && meta != nil && !isAllowedNamedSecretType(meta.SecretType) {
				return false, nil
			}
		}
	}
	return true, nil
}

// probeRequiresProjectSecretRead reports whether probing inst with a project
// context can resolve a project-scoped named secret ("project" or
// "project_or_hub"). Hub-scoped refs, owned API-key instances, and ADC
// instances never read project secrets and do not require project.secret_read.
func probeRequiresProjectSecretRead(inst *store.SystemOneInstance) bool {
	if inst == nil {
		return false
	}
	if inst.Auth.Kind != "" && inst.Auth.Kind != store.SystemOneAuthKindAPIKey {
		return false
	}
	secScope, isNamedRef := systemoneprovider.SecretRefModeFromOptions(inst.Options)
	if !isNamedRef {
		return false
	}
	return secScope == systemoneprovider.SecretScopeProject || secScope == systemoneprovider.SecretScopeProjectOrHub
}

func (s *Server) resolveAndAuthorizeProbeProject(
	w http.ResponseWriter,
	r *http.Request,
	user UserIdentity,
	inst *store.SystemOneInstance,
	rawProject string,
) (string, bool) {
	projRef := strings.TrimSpace(rawProject)
	if projRef == "" {
		return "", true
	}
	if len(projRef) > maxSystemOneProjectRefBytes || hasControlChars(projRef) {
		ValidationError(w, "invalid project identifier", nil)
		return "", false
	}
	ctx := r.Context()
	proj, err := s.store.GetProject(ctx, projRef)
	if errors.Is(err, store.ErrNotFound) {
		proj, err = s.store.GetProjectBySlug(ctx, projRef)
	}
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "project")
			return "", false
		}
		InternalError(w)
		return "", false
	}
	if proj == nil {
		NotFound(w, "project")
		return "", false
	}
	if s.authzService == nil {
		Forbidden(w)
		return "", false
	}
	decision := s.authzService.Decide(ctx, AuthzRequest{
		Principal:  principalContextForIdentity(user),
		Credential: credentialContextForIdentity(user),
		Resource:   projectResource(proj),
		Action:     ActionRead,
		Permission: "project.read",
	})
	if !decision.Allowed {
		Forbidden(w)
		return "", false
	}
	if probeRequiresProjectSecretRead(inst) {
		secretDecision := s.authzService.Decide(ctx, AuthzRequest{
			Principal:  principalContextForIdentity(user),
			Credential: credentialContextForIdentity(user),
			Resource:   projectResource(proj),
			Action:     actionProjectSecretRead,
			Permission: permissionProjectSecretRead,
		})
		if !secretDecision.Allowed {
			Forbidden(w)
			return "", false
		}
	}
	return proj.ID, true
}

func (s *Server) logSystemOneAudit() *slog.Logger {
	if s.envSecretLog != nil {
		return s.envSecretLog
	}
	return slog.Default()
}
