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

package scim

import (
	"fmt"
	"net/http"
	"net/mail"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// SCIM media types and Content-Type header values (RFC 7644 §3.1).
const (
	MediaType   = "application/scim+json"
	ContentType = "application/scim+json; charset=utf-8"
)

// RFC 7643 and RFC 7644 schema URNs.
const (
	SchemaCoreUser              = "urn:ietf:params:scim:schemas:core:2.0:User"
	SchemaCoreGroup             = "urn:ietf:params:scim:schemas:core:2.0:Group"
	SchemaListResponse          = "urn:ietf:params:scim:api:messages:2.0:ListResponse"
	SchemaPatchOp               = "urn:ietf:params:scim:api:messages:2.0:PatchOp"
	SchemaError                 = "urn:ietf:params:scim:api:messages:2.0:Error"
	SchemaServiceProviderConfig = "urn:ietf:params:scim:schemas:core:2.0:ServiceProviderConfig"
	SchemaResourceType          = "urn:ietf:params:scim:schemas:core:2.0:ResourceType"
	SchemaSchema                = "urn:ietf:params:scim:schemas:core:2.0:Schema"
)

// Pagination and request body size bounds.
const (
	DefaultPageSize = 50
	MaxPageSize     = 200
	MaxBodyBytes    = 256 << 10
)

// RFC 7644 §3.12 Table 9 scimType error detail keywords.
const (
	ScimTypeInvalidFilter = "invalidFilter"
	ScimTypeTooMany       = "tooMany"
	ScimTypeUniqueness    = "uniqueness"
	ScimTypeMutability    = "mutability"
	ScimTypeInvalidSyntax = "invalidSyntax"
	ScimTypeInvalidPath   = "invalidPath"
	ScimTypeNoTarget      = "noTarget"
	ScimTypeInvalidValue  = "invalidValue"
	ScimTypeInvalidVers   = "invalidVers"
	ScimTypeSensitive     = "sensitive"
)

// Meta represents RFC 7643 §3.1 resource metadata.
type Meta struct {
	ResourceType string `json:"resourceType,omitempty"`
	Created      string `json:"created,omitempty"`
	LastModified string `json:"lastModified,omitempty"`
	Location     string `json:"location,omitempty"`
	Version      string `json:"version,omitempty"`
}

// Name represents RFC 7643 §4.1.1 User name components.
type Name struct {
	Formatted       string `json:"formatted,omitempty"`
	FamilyName      string `json:"familyName,omitempty"`
	GivenName       string `json:"givenName,omitempty"`
	MiddleName      string `json:"middleName,omitempty"`
	HonorificPrefix string `json:"honorificPrefix,omitempty"`
	HonorificSuffix string `json:"honorificSuffix,omitempty"`
}

// Email represents an RFC 7643 §4.1.2 multi-valued User email entry.
type Email struct {
	Value   string `json:"value"`
	Display string `json:"display,omitempty"`
	Type    string `json:"type,omitempty"`
	Primary bool   `json:"primary,omitempty"`
}

// Member represents a Group member or User group reference (RFC 7643 §4.1.2 / §4.2).
type Member struct {
	Value   string `json:"value"`
	Ref     string `json:"$ref,omitempty"`
	Display string `json:"display,omitempty"`
	Type    string `json:"type,omitempty"`
}

// User represents an RFC 7643 §4.1 core SCIM User resource.
type User struct {
	Schemas     []string `json:"schemas"`
	ID          string   `json:"id,omitempty"`
	ExternalID  string   `json:"externalId,omitempty"`
	UserName    string   `json:"userName"`
	Name        *Name    `json:"name,omitempty"`
	DisplayName string   `json:"displayName,omitempty"`
	Title       string   `json:"title,omitempty"`
	Active      *bool    `json:"active,omitempty"`
	Emails      []Email  `json:"emails,omitempty"`
	Groups      []Member `json:"groups,omitempty"`
	Meta        *Meta    `json:"meta,omitempty"`
}

// Group represents an RFC 7643 §4.2 core SCIM Group resource.
type Group struct {
	Schemas     []string `json:"schemas"`
	ID          string   `json:"id,omitempty"`
	ExternalID  string   `json:"externalId,omitempty"`
	DisplayName string   `json:"displayName"`
	Members     []Member `json:"members,omitempty"`
	Meta        *Meta    `json:"meta,omitempty"`
}

// ListResponse represents an RFC 7644 §3.4.2 paginated list response.
type ListResponse struct {
	Schemas      []string `json:"schemas"`
	TotalResults int      `json:"totalResults"`
	StartIndex   int      `json:"startIndex"`
	ItemsPerPage int      `json:"itemsPerPage"`
	Resources    []any    `json:"Resources"`
}

// ErrorResponse represents an RFC 7644 §3.12 SCIM error response body.
// Per RFC 7644, Status is serialized as a JSON string (e.g., "400").
type ErrorResponse struct {
	Schemas  []string `json:"schemas"`
	Status   string   `json:"status"`
	ScimType string   `json:"scimType,omitempty"`
	Detail   string   `json:"detail,omitempty"`
}

// ProtocolError represents a SCIM protocol error carrying HTTP status,
// optional RFC 7644 scimType, and human-readable detail.
type ProtocolError struct {
	Status   int
	ScimType string
	Detail   string
}

// Error implements the error interface.
func (e *ProtocolError) Error() string {
	if e == nil {
		return ""
	}
	switch {
	case e.ScimType != "" && e.Detail != "":
		return fmt.Sprintf("scim %d (%s): %s", e.Status, e.ScimType, e.Detail)
	case e.Detail != "":
		return fmt.Sprintf("scim %d: %s", e.Status, e.Detail)
	case e.ScimType != "":
		return fmt.Sprintf("scim %d (%s)", e.Status, e.ScimType)
	default:
		return fmt.Sprintf("scim %d", e.Status)
	}
}

// Response converts the ProtocolError into its RFC 7644 wire ErrorResponse.
func (e *ProtocolError) Response() ErrorResponse {
	status := http.StatusInternalServerError
	var scimType, detail string
	if e != nil {
		if e.Status >= 400 && e.Status <= 599 {
			status = e.Status
		}
		scimType = e.ScimType
		detail = e.Detail
	}
	return ErrorResponse{
		Schemas:  []string{SchemaError},
		Status:   strconv.Itoa(status),
		ScimType: scimType,
		Detail:   detail,
	}
}

// SupportedFeature describes a boolean SCIM ServiceProviderConfig capability.
type SupportedFeature struct {
	Supported bool `json:"supported"`
}

// BulkFeature describes the bulk capability in ServiceProviderConfig.
type BulkFeature struct {
	Supported      bool `json:"supported"`
	MaxOperations  int  `json:"maxOperations"`
	MaxPayloadSize int  `json:"maxPayloadSize"`
}

// FilterFeature describes the filter capability in ServiceProviderConfig.
type FilterFeature struct {
	Supported  bool `json:"supported"`
	MaxResults int  `json:"maxResults"`
}

// AuthenticationScheme describes an authentication scheme in ServiceProviderConfig.
type AuthenticationScheme struct {
	Type             string `json:"type"`
	Name             string `json:"name"`
	Description      string `json:"description"`
	SpecURI          string `json:"specUri,omitempty"`
	DocumentationURI string `json:"documentationUri,omitempty"`
	Primary          bool   `json:"primary,omitempty"`
}

// ServiceProviderConfig represents RFC 7643 §5 ServiceProviderConfig.
type ServiceProviderConfig struct {
	Schemas               []string               `json:"schemas"`
	DocumentationURI      string                 `json:"documentationUri,omitempty"`
	Patch                 SupportedFeature       `json:"patch"`
	Bulk                  BulkFeature            `json:"bulk"`
	Filter                FilterFeature          `json:"filter"`
	ChangePassword        SupportedFeature       `json:"changePassword"`
	Sort                  SupportedFeature       `json:"sort"`
	ETag                  SupportedFeature       `json:"etag"`
	AuthenticationSchemes []AuthenticationScheme `json:"authenticationSchemes"`
	Meta                  *Meta                  `json:"meta,omitempty"`
}

// SchemaExtension represents an extension entry on a ResourceType.
type SchemaExtension struct {
	Schema   string `json:"schema"`
	Required bool   `json:"required"`
}

// ResourceType represents RFC 7643 §6 ResourceType discovery metadata.
type ResourceType struct {
	Schemas          []string          `json:"schemas"`
	ID               string            `json:"id"`
	Name             string            `json:"name"`
	Endpoint         string            `json:"endpoint"`
	Description      string            `json:"description,omitempty"`
	Schema           string            `json:"schema"`
	SchemaExtensions []SchemaExtension `json:"schemaExtensions,omitempty"`
	Meta             *Meta             `json:"meta,omitempty"`
}

// SchemaAttribute represents an RFC 7643 §7 attribute definition.
type SchemaAttribute struct {
	Name            string            `json:"name"`
	Type            string            `json:"type"`
	SubAttributes   []SchemaAttribute `json:"subAttributes,omitempty"`
	MultiValued     bool              `json:"multiValued"`
	Description     string            `json:"description,omitempty"`
	Required        bool              `json:"required"`
	CanonicalValues []string          `json:"canonicalValues,omitempty"`
	CaseExact       bool              `json:"caseExact"`
	Mutability      string            `json:"mutability"`
	Returned        string            `json:"returned"`
	Uniqueness      string            `json:"uniqueness"`
	ReferenceTypes  []string          `json:"referenceTypes,omitempty"`
}

// SchemaDefinition represents an RFC 7643 §7 Schema resource.
type SchemaDefinition struct {
	Schemas     []string          `json:"schemas,omitempty"`
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Description string            `json:"description,omitempty"`
	Attributes  []SchemaAttribute `json:"attributes"`
	Meta        *Meta             `json:"meta,omitempty"`
}

// BuildLocation builds a SCIM meta.location strictly from a configured
// publicURL. It strips query strings, fragments, and trailing slashes from
// publicURL and escapes each non-empty path segment (explicitly encoding "."
// and ".." while preserving colons in URN segments). It returns "" when
// publicURL is empty or malformed so callers never synthesize locations from
// untrusted HTTP Host headers.
func BuildLocation(publicURL string, segments ...string) string {
	raw := strings.TrimSpace(publicURL)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	u.RawFragment = ""
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""

	base := strings.TrimRight(u.String(), "/")
	if base == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString(base)
	for _, seg := range segments {
		if seg == "" {
			continue
		}
		b.WriteByte('/')
		switch seg {
		case ".":
			b.WriteString("%2E")
		case "..":
			b.WriteString("%2E%2E")
		default:
			b.WriteString(url.PathEscape(seg))
		}
	}
	return b.String()
}

// DefaultServiceProviderConfig returns the V1 SCIM 2.0 ServiceProviderConfig.
func DefaultServiceProviderConfig(publicURL string) ServiceProviderConfig {
	return ServiceProviderConfig{
		Schemas:        []string{SchemaServiceProviderConfig},
		Patch:          SupportedFeature{Supported: true},
		Bulk:           BulkFeature{Supported: false},
		Filter:         FilterFeature{Supported: true, MaxResults: MaxPageSize},
		ChangePassword: SupportedFeature{Supported: false},
		Sort:           SupportedFeature{Supported: false},
		ETag:           SupportedFeature{Supported: false},
		AuthenticationSchemes: []AuthenticationScheme{
			{
				Type:        "oauthbearertoken",
				Name:        "OAuth Bearer Token",
				Description: "Authentication scheme using the OAuth Bearer Token Standard",
				SpecURI:     "https://www.rfc-editor.org/rfc/rfc6750",
				Primary:     true,
			},
		},
		Meta: &Meta{
			ResourceType: "ServiceProviderConfig",
			Location:     BuildLocation(publicURL, "ServiceProviderConfig"),
		},
	}
}

// DefaultResourceTypes returns the core User and Group ResourceType metadata.
func DefaultResourceTypes(publicURL string) []ResourceType {
	return []ResourceType{
		{
			Schemas:     []string{SchemaResourceType},
			ID:          "User",
			Name:        "User",
			Endpoint:    "/Users",
			Description: "User Account",
			Schema:      SchemaCoreUser,
			Meta: &Meta{
				ResourceType: "ResourceType",
				Location:     BuildLocation(publicURL, "ResourceTypes", "User"),
			},
		},
		{
			Schemas:     []string{SchemaResourceType},
			ID:          "Group",
			Name:        "Group",
			Endpoint:    "/Groups",
			Description: "Group",
			Schema:      SchemaCoreGroup,
			Meta: &Meta{
				ResourceType: "ResourceType",
				Location:     BuildLocation(publicURL, "ResourceTypes", "Group"),
			},
		},
	}
}

// DefaultSchemas returns RFC 7643 core User and Group SchemaDefinitions.
func DefaultSchemas(publicURL string) []SchemaDefinition {
	readWriteStr := func(name, desc string) SchemaAttribute {
		return SchemaAttribute{
			Name:        name,
			Type:        "string",
			MultiValued: false,
			Description: desc,
			Required:    false,
			CaseExact:   false,
			Mutability:  "readWrite",
			Returned:    "default",
			Uniqueness:  "none",
		}
	}

	return []SchemaDefinition{
		{
			Schemas:     []string{SchemaSchema},
			ID:          SchemaCoreUser,
			Name:        "User",
			Description: "User Account",
			Attributes: []SchemaAttribute{
				{
					Name:        "userName",
					Type:        "string",
					MultiValued: false,
					Description: "Unique identifier for the User, typically used by the user to directly authenticate.",
					Required:    true,
					CaseExact:   false,
					Mutability:  "readWrite",
					Returned:    "default",
					Uniqueness:  "server",
				},
				{
					Name:        "name",
					Type:        "complex",
					MultiValued: false,
					Description: "The components of the user's real name.",
					Required:    false,
					CaseExact:   false,
					Mutability:  "readWrite",
					Returned:    "default",
					Uniqueness:  "none",
					SubAttributes: []SchemaAttribute{
						readWriteStr("formatted", "The full name, including all middle names, titles, and suffixes."),
						readWriteStr("familyName", "The family name of the User."),
						readWriteStr("givenName", "The given name of the User."),
						readWriteStr("middleName", "The middle name(s) of the User."),
						readWriteStr("honorificPrefix", "The honorific prefix(es) of the User."),
						readWriteStr("honorificSuffix", "The honorific suffix(es) of the User."),
					},
				},
				readWriteStr("displayName", "The name of the User, suitable for display to end-users."),
				readWriteStr("title", "The user's title."),
				{
					Name:        "active",
					Type:        "boolean",
					MultiValued: false,
					Description: "A Boolean value indicating the User's administrative status.",
					Required:    false,
					CaseExact:   false,
					Mutability:  "readWrite",
					Returned:    "default",
					Uniqueness:  "none",
				},
				{
					Name:        "emails",
					Type:        "complex",
					MultiValued: true,
					Description: "Email addresses for the user.",
					Required:    false,
					CaseExact:   false,
					Mutability:  "readWrite",
					Returned:    "default",
					Uniqueness:  "none",
					SubAttributes: []SchemaAttribute{
						readWriteStr("value", "Email address for the user."),
						readWriteStr("display", "A human-readable name for the email address."),
						{
							Name:            "type",
							Type:            "string",
							MultiValued:     false,
							Description:     "A label indicating the email attribute's function.",
							Required:        false,
							CanonicalValues: []string{"work", "home", "other"},
							CaseExact:       false,
							Mutability:      "readWrite",
							Returned:        "default",
							Uniqueness:      "none",
						},
						{
							Name:        "primary",
							Type:        "boolean",
							MultiValued: false,
							Description: "A Boolean value indicating the preferred email address.",
							Required:    false,
							CaseExact:   false,
							Mutability:  "readWrite",
							Returned:    "default",
							Uniqueness:  "none",
						},
					},
				},
				{
					Name:        "groups",
					Type:        "complex",
					MultiValued: true,
					Description: "A list of groups to which the user belongs.",
					Required:    false,
					CaseExact:   false,
					Mutability:  "readOnly",
					Returned:    "default",
					Uniqueness:  "none",
					SubAttributes: []SchemaAttribute{
						{
							Name:        "value",
							Type:        "string",
							MultiValued: false,
							Description: "The identifier of the User's group.",
							Required:    false,
							CaseExact:   true,
							Mutability:  "readOnly",
							Returned:    "default",
							Uniqueness:  "none",
						},
						{
							Name:           "$ref",
							Type:           "reference",
							ReferenceTypes: []string{"Group"},
							MultiValued:    false,
							Description:    "The URI of the corresponding Group resource.",
							Required:       false,
							CaseExact:      true,
							Mutability:     "readOnly",
							Returned:       "default",
							Uniqueness:     "none",
						},
						{
							Name:        "display",
							Type:        "string",
							MultiValued: false,
							Description: "A human-readable name for the Group.",
							Required:    false,
							CaseExact:   false,
							Mutability:  "readOnly",
							Returned:    "default",
							Uniqueness:  "none",
						},
						{
							Name:            "type",
							Type:            "string",
							MultiValued:     false,
							Description:     "A label indicating the membership type.",
							Required:        false,
							CanonicalValues: []string{"direct", "indirect"},
							CaseExact:       false,
							Mutability:      "readOnly",
							Returned:        "default",
							Uniqueness:      "none",
						},
					},
				},
			},
			Meta: &Meta{
				ResourceType: "Schema",
				Location:     BuildLocation(publicURL, "Schemas", SchemaCoreUser),
			},
		},
		{
			Schemas:     []string{SchemaSchema},
			ID:          SchemaCoreGroup,
			Name:        "Group",
			Description: "Group",
			Attributes: []SchemaAttribute{
				{
					Name:        "displayName",
					Type:        "string",
					MultiValued: false,
					Description: "A human-readable name for the Group.",
					Required:    true,
					CaseExact:   false,
					Mutability:  "readWrite",
					Returned:    "default",
					Uniqueness:  "none",
				},
				{
					Name:        "members",
					Type:        "complex",
					MultiValued: true,
					Description: "A list of flat User members of the Group.",
					Required:    false,
					CaseExact:   false,
					Mutability:  "readWrite",
					Returned:    "default",
					Uniqueness:  "none",
					SubAttributes: []SchemaAttribute{
						{
							Name:        "value",
							Type:        "string",
							MultiValued: false,
							Description: "Identifier of the member of this Group.",
							Required:    false,
							CaseExact:   true,
							Mutability:  "immutable",
							Returned:    "default",
							Uniqueness:  "none",
						},
						{
							Name:           "$ref",
							Type:           "reference",
							ReferenceTypes: []string{"User"},
							MultiValued:    false,
							Description:    "The URI corresponding to a SCIM User resource that is a member of this Group.",
							Required:       false,
							CaseExact:      true,
							Mutability:     "immutable",
							Returned:       "default",
							Uniqueness:     "none",
						},
						{
							Name:        "display",
							Type:        "string",
							MultiValued: false,
							Description: "A human-readable name for the member.",
							Required:    false,
							CaseExact:   false,
							Mutability:  "readOnly",
							Returned:    "default",
							Uniqueness:  "none",
						},
						{
							Name:            "type",
							Type:            "string",
							MultiValued:     false,
							Description:     "A label indicating the type of resource (User only in V1).",
							Required:        false,
							CanonicalValues: []string{"User"},
							CaseExact:       false,
							Mutability:      "immutable",
							Returned:        "default",
							Uniqueness:      "none",
						},
					},
				},
			},
			Meta: &Meta{
				ResourceType: "Schema",
				Location:     BuildLocation(publicURL, "Schemas", SchemaCoreGroup),
			},
		},
	}
}

// IsActive returns true when Active is nil (RFC 7643 default) or *Active is true.
func (u User) IsActive() bool {
	if u.Active == nil {
		return true
	}
	return *u.Active
}

// PrimaryEmail deterministically extracts the User's normalized lowercase email
// address using the precedence:
//  1. First valid email with primary == true
//  2. First valid email with type == "work" (case-insensitive)
//  3. First valid email in emails
//  4. userName if it is a valid bare email address
//
// Returns "" if no valid bare email address is present.
func (u User) PrimaryEmail() string {
	for _, e := range u.Emails {
		if e.Primary {
			if norm, ok := normalizeValidEmail(e.Value); ok {
				return norm
			}
		}
	}
	for _, e := range u.Emails {
		if strings.EqualFold(strings.TrimSpace(e.Type), "work") {
			if norm, ok := normalizeValidEmail(e.Value); ok {
				return norm
			}
		}
	}
	for _, e := range u.Emails {
		if norm, ok := normalizeValidEmail(e.Value); ok {
			return norm
		}
	}
	if norm, ok := normalizeValidEmail(u.UserName); ok {
		return norm
	}
	return ""
}

// normalizeValidEmail validates and lowercases a bare local@domain email address,
// rejecting display names ("Alice <a@b.com>"), angle brackets, ASCII/Unicode
// whitespace, control characters, local parts over 64 bytes, and dotless or
// malformed domains.
func normalizeValidEmail(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > 254 {
		return "", false
	}
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", false
		}
		if r == '<' || r == '>' || r == '"' || r == ',' || r == ';' || r == '(' || r == ')' || r == '\\' {
			return "", false
		}
	}
	addr, err := mail.ParseAddress(s)
	if err != nil || addr.Name != "" || addr.Address != s {
		return "", false
	}
	local, domain, ok := strings.Cut(s, "@")
	if !ok || local == "" || len(local) > 64 || domain == "" || strings.Contains(domain, "@") {
		return "", false
	}
	if !strings.Contains(domain, ".") || strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") || strings.Contains(domain, "..") {
		return "", false
	}
	return strings.ToLower(s), true
}

// EffectiveDisplayName returns the best display name for a User in precedence
// order: displayName -> name.formatted -> trimmed (givenName + " " + familyName)
// -> userName.
func (u User) EffectiveDisplayName() string {
	if s := strings.TrimSpace(u.DisplayName); s != "" {
		return s
	}
	if u.Name != nil {
		if s := strings.TrimSpace(u.Name.Formatted); s != "" {
			return s
		}
		given := strings.TrimSpace(u.Name.GivenName)
		family := strings.TrimSpace(u.Name.FamilyName)
		if full := strings.TrimSpace(given + " " + family); full != "" {
			return full
		}
	}
	return strings.TrimSpace(u.UserName)
}

// NormalizeExternalID trims whitespace and returns nil when empty so database
// layers persist SQL NULL rather than empty strings.
func NormalizeExternalID(raw string) *string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	return &s
}

// Pagination holds validated RFC 7644 §3.4.2.4 1-based pagination parameters.
type Pagination struct {
	StartIndex int
	Count      int
}

// Offset returns the 0-based database offset corresponding to StartIndex.
func (p Pagination) Offset() int {
	if p.StartIndex <= 1 {
		return 0
	}
	return p.StartIndex - 1
}

// ParsePagination parses SCIM startIndex (1-based) and count query parameters
// per RFC 7644 §3.4.2.4:
//   - startIndex defaults to 1 and values < 1 are clamped to 1
//   - count defaults to DefaultPageSize, values < 0 are clamped to 0, count == 0
//     is preserved (used by Entra/Okta connectivity probes), and values >
//     MaxPageSize are clamped to MaxPageSize
//   - non-integer values return HTTP 400 invalidSyntax
func ParsePagination(q url.Values) (Pagination, *ProtocolError) {
	p := Pagination{
		StartIndex: 1,
		Count:      DefaultPageSize,
	}
	if raw := strings.TrimSpace(q.Get("startIndex")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			return Pagination{}, &ProtocolError{
				Status:   http.StatusBadRequest,
				ScimType: ScimTypeInvalidSyntax,
				Detail:   "startIndex must be a valid integer",
			}
		}
		if n < 1 {
			n = 1
		}
		p.StartIndex = n
	}
	if raw := strings.TrimSpace(q.Get("count")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			return Pagination{}, &ProtocolError{
				Status:   http.StatusBadRequest,
				ScimType: ScimTypeInvalidSyntax,
				Detail:   "count must be a valid integer",
			}
		}
		if n < 0 {
			n = 0
		} else if n > MaxPageSize {
			n = MaxPageSize
		}
		p.Count = n
	}
	return p, nil
}

// NewListResponse constructs a SCIM ListResponse whose Resources slice is
// always initialized (non-nil) so empty results serialize as [] rather than null.
func NewListResponse[T any](resources []T, totalResults, startIndex int) ListResponse {
	if totalResults < 0 {
		totalResults = 0
	}
	if startIndex < 1 {
		startIndex = 1
	}
	items := make([]any, len(resources))
	for i, r := range resources {
		items[i] = r
	}
	return ListResponse{
		Schemas:      []string{SchemaListResponse},
		TotalResults: totalResults,
		StartIndex:   startIndex,
		ItemsPerPage: len(resources),
		Resources:    items,
	}
}

// AttributeSelection captures RFC 7644 §3.4.2.5 attributes and
// excludedAttributes query projections. When attributes is non-empty it takes
// precedence over excludedAttributes.
type AttributeSelection struct {
	included map[string]struct{}
	excluded map[string]struct{}
}

// ParseAttributeSelection parses comma-separated (or repeated) attributes and
// excludedAttributes query parameters case-insensitively.
func ParseAttributeSelection(q url.Values) AttributeSelection {
	sel := AttributeSelection{}
	if len(q) == 0 {
		return sel
	}
	inc := parseAttrList(q["attributes"])
	if len(inc) > 0 {
		sel.included = inc
		return sel
	}
	exc := parseAttrList(q["excludedAttributes"])
	if len(exc) > 0 {
		sel.excluded = exc
	}
	return sel
}

func parseAttrList(values []string) map[string]struct{} {
	var out map[string]struct{}
	for _, raw := range values {
		for _, part := range strings.Split(raw, ",") {
			norm := normalizeSelectionAttr(part)
			if norm == "" {
				continue
			}
			if out == nil {
				out = make(map[string]struct{})
			}
			out[norm] = struct{}{}
		}
	}
	return out
}

func normalizeSelectionAttr(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}
	// Strip core schema URN prefixes if supplied by the caller.
	for _, prefix := range []string{
		strings.ToLower(SchemaCoreUser) + ":",
		strings.ToLower(SchemaCoreGroup) + ":",
	} {
		if strings.HasPrefix(s, prefix) {
			return strings.TrimPrefix(s, prefix)
		}
	}
	return s
}

func isAlwaysReturnedAttr(norm string) bool {
	return norm == "schemas" || norm == "id"
}

// Includes reports whether attr should be included in the projected response.
// RFC 7643 returned:"always" attributes (schemas, id) always return true.
func (s AttributeSelection) Includes(attr string) bool {
	norm := normalizeSelectionAttr(attr)
	if norm == "" {
		return false
	}
	if isAlwaysReturnedAttr(norm) {
		return true
	}
	if len(s.included) > 0 {
		if _, ok := s.included[norm]; ok {
			return true
		}
		// If checking a sub-attribute (e.g. "name.givenname"), include it when
		// its parent ("name") was requested.
		if parent, _, hasDot := strings.Cut(norm, "."); hasDot {
			if _, ok := s.included[parent]; ok {
				return true
			}
			return false
		}
		// If checking a parent attribute (e.g. "name"), include it when any
		// sub-attribute ("name.*") was requested.
		prefix := norm + "."
		for k := range s.included {
			if strings.HasPrefix(k, prefix) {
				return true
			}
		}
		return false
	}
	if len(s.excluded) > 0 {
		if _, ok := s.excluded[norm]; ok {
			return false
		}
		if parent, _, hasDot := strings.Cut(norm, "."); hasDot {
			if _, ok := s.excluded[parent]; ok {
				return false
			}
		}
	}
	return true
}

// Excludes reports whether attr should be omitted from the projected response.
// RFC 7643 returned:"always" attributes (schemas, id) always return false.
func (s AttributeSelection) Excludes(attr string) bool {
	return !s.Includes(attr)
}

// ProjectUser projects a User according to sel while preserving RFC 7643
// returned:"always" attributes (schemas and id).
func ProjectUser(u User, sel AttributeSelection) map[string]any {
	out := make(map[string]any)
	schemas := slices.Clone(u.Schemas)
	if len(schemas) == 0 {
		schemas = []string{SchemaCoreUser}
	}
	out["schemas"] = schemas
	if u.ID != "" {
		out["id"] = u.ID
	}
	if u.ExternalID != "" && sel.Includes("externalId") {
		out["externalId"] = u.ExternalID
	}
	if u.UserName != "" && sel.Includes("userName") {
		out["userName"] = u.UserName
	}
	if u.Name != nil && sel.Includes("name") {
		if nameObj := projectName(u.Name, sel); len(nameObj) > 0 {
			out["name"] = nameObj
		}
	}
	if u.DisplayName != "" && sel.Includes("displayName") {
		out["displayName"] = u.DisplayName
	}
	if u.Title != "" && sel.Includes("title") {
		out["title"] = u.Title
	}
	if u.Active != nil && sel.Includes("active") {
		out["active"] = *u.Active
	}
	if len(u.Emails) > 0 && sel.Includes("emails") {
		if emails := projectEmails(u.Emails, sel); len(emails) > 0 {
			out["emails"] = emails
		}
	}
	if len(u.Groups) > 0 && sel.Includes("groups") {
		if groups := projectMembers("groups", u.Groups, sel); len(groups) > 0 {
			out["groups"] = groups
		}
	}
	if u.Meta != nil && sel.Includes("meta") {
		if metaObj := projectMeta(u.Meta, sel); len(metaObj) > 0 {
			out["meta"] = metaObj
		}
	}
	return out
}

// ProjectGroup projects a Group according to sel while preserving RFC 7643
// returned:"always" attributes (schemas and id).
func ProjectGroup(g Group, sel AttributeSelection) map[string]any {
	out := make(map[string]any)
	schemas := slices.Clone(g.Schemas)
	if len(schemas) == 0 {
		schemas = []string{SchemaCoreGroup}
	}
	out["schemas"] = schemas
	if g.ID != "" {
		out["id"] = g.ID
	}
	if g.ExternalID != "" && sel.Includes("externalId") {
		out["externalId"] = g.ExternalID
	}
	if g.DisplayName != "" && sel.Includes("displayName") {
		out["displayName"] = g.DisplayName
	}
	if len(g.Members) > 0 && sel.Includes("members") {
		if members := projectMembers("members", g.Members, sel); len(members) > 0 {
			out["members"] = members
		}
	}
	if g.Meta != nil && sel.Includes("meta") {
		if metaObj := projectMeta(g.Meta, sel); len(metaObj) > 0 {
			out["meta"] = metaObj
		}
	}
	return out
}

func projectName(n *Name, sel AttributeSelection) map[string]any {
	out := make(map[string]any)
	if n.Formatted != "" && sel.Includes("name.formatted") {
		out["formatted"] = n.Formatted
	}
	if n.FamilyName != "" && sel.Includes("name.familyName") {
		out["familyName"] = n.FamilyName
	}
	if n.GivenName != "" && sel.Includes("name.givenName") {
		out["givenName"] = n.GivenName
	}
	if n.MiddleName != "" && sel.Includes("name.middleName") {
		out["middleName"] = n.MiddleName
	}
	if n.HonorificPrefix != "" && sel.Includes("name.honorificPrefix") {
		out["honorificPrefix"] = n.HonorificPrefix
	}
	if n.HonorificSuffix != "" && sel.Includes("name.honorificSuffix") {
		out["honorificSuffix"] = n.HonorificSuffix
	}
	return out
}

func projectEmails(emails []Email, sel AttributeSelection) []map[string]any {
	out := make([]map[string]any, 0, len(emails))
	for _, e := range emails {
		item := make(map[string]any)
		if e.Value != "" && sel.Includes("emails.value") {
			item["value"] = e.Value
		}
		if e.Display != "" && sel.Includes("emails.display") {
			item["display"] = e.Display
		}
		if e.Type != "" && sel.Includes("emails.type") {
			item["type"] = e.Type
		}
		if e.Primary && sel.Includes("emails.primary") {
			item["primary"] = e.Primary
		}
		if len(item) > 0 {
			out = append(out, item)
		}
	}
	return out
}

func projectMembers(parent string, members []Member, sel AttributeSelection) []map[string]any {
	out := make([]map[string]any, 0, len(members))
	for _, m := range members {
		item := make(map[string]any)
		if m.Value != "" && sel.Includes(parent+".value") {
			item["value"] = m.Value
		}
		if m.Ref != "" && sel.Includes(parent+".$ref") {
			item["$ref"] = m.Ref
		}
		if m.Display != "" && sel.Includes(parent+".display") {
			item["display"] = m.Display
		}
		if m.Type != "" && sel.Includes(parent+".type") {
			item["type"] = m.Type
		}
		if len(item) > 0 {
			out = append(out, item)
		}
	}
	return out
}

func projectMeta(m *Meta, sel AttributeSelection) map[string]any {
	out := make(map[string]any)
	if m.ResourceType != "" && sel.Includes("meta.resourceType") {
		out["resourceType"] = m.ResourceType
	}
	if m.Created != "" && sel.Includes("meta.created") {
		out["created"] = m.Created
	}
	if m.LastModified != "" && sel.Includes("meta.lastModified") {
		out["lastModified"] = m.LastModified
	}
	if m.Location != "" && sel.Includes("meta.location") {
		out["location"] = m.Location
	}
	if m.Version != "" && sel.Includes("meta.version") {
		out["version"] = m.Version
	}
	return out
}
