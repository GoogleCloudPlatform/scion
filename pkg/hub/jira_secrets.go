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
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	// jiraReservedSecretPrefix is the canonical secret-key prefix reserved for
	// hub-managed Jira Atlassian service account credentials
	// (e.g. "jira.asa.<id>.client_secret", §3.3). Narrowed to "jira.asa." so
	// ordinary user/project secrets like "jira-api-token", "JIRA_API_TOKEN",
	// and "jira.url" remain allowed across all scopes.
	jiraReservedSecretPrefix = "jira.asa."

	// jiraSanitizedSecretPrefix is the GCP Secret Manager secret-ID sanitized
	// counterpart of jiraReservedSecretPrefix (where '.' maps to '-' while '_'
	// is preserved, so ordinary user env/secret names like JIRA_API_TOKEN,
	// jira-api-token, and jira_asa_token are not matched).
	jiraSanitizedSecretPrefix = "jira-asa-"

	// JiraASASecretFieldClientSecret is the OAuth 2.0 client_secret field for
	// an Atlassian service account. Stored as "jira.asa.<id>.client_secret".
	JiraASASecretFieldClientSecret = "client_secret"

	// JiraASASecretFieldMCPAPIKey is the optional read-write Rovo MCP API key
	// for an Atlassian service account. Stored as "jira.asa.<id>.mcp_api_key".
	JiraASASecretFieldMCPAPIKey = "mcp_api_key"

	// JiraASASecretFieldMCPReadAPIKey is the optional read-only Rovo MCP API
	// key for an Atlassian service account. Stored as
	// "jira.asa.<id>.mcp_read_api_key".
	JiraASASecretFieldMCPReadAPIKey = "mcp_read_api_key"
)

var jiraASASecretFields = []string{
	JiraASASecretFieldClientSecret,
	JiraASASecretFieldMCPAPIKey,
	JiraASASecretFieldMCPReadAPIKey,
}

var jiraWebhookSecretKeys = []string{
	JiraSecretWebhookSecret,
	JiraSecretWebhookSecretPrevious,
}

// jiraWebhookSecretCleanupError indicates that the Jira site configuration was
// disconnected, but deleting one or more stored webhook secrets failed.
type jiraWebhookSecretCleanupError struct {
	err error
}

func (e *jiraWebhookSecretCleanupError) Error() string { return e.err.Error() }
func (e *jiraWebhookSecretCleanupError) Unwrap() error { return e.err }

// deleteJiraWebhookSecrets removes JIRA_WEBHOOK_SECRET and
// JIRA_WEBHOOK_SECRET_PREVIOUS from the configured secret store (or Hub DB
// fallback). Missing secrets (store.ErrNotFound) are treated as no-ops.
// Non-internal hub-scoped rows (e.g. user-managed environment secrets that
// share the key name) are left untouched, matching hasStoredJiraSecret and
// loadJiraHubSecret.
func deleteJiraWebhookSecrets(ctx context.Context, s *Server) error {
	var errs []error
	for _, name := range jiraWebhookSecretKeys {
		if err := deleteJiraInternalSecretIfOwned(ctx, s, name); err != nil {
			errs = append(errs, fmt.Errorf("delete %s: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

func deleteJiraInternalSecretIfOwned(ctx context.Context, s *Server, name string) error {
	if s.secretBackend != nil {
		meta, err := s.secretBackend.GetMeta(ctx, name, store.ScopeHub, s.hubID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if err == nil && meta != nil && meta.SecretType != store.SecretTypeInternal {
			return nil
		}
		return s.deleteJiraHubSecret(ctx, name)
	}
	if s.store == nil {
		return nil
	}
	sec, err := s.store.GetSecret(ctx, name, store.ScopeHub, s.hubID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if err == nil && sec != nil && sec.SecretType != store.SecretTypeInternal {
		return nil
	}
	return s.deleteJiraHubSecret(ctx, name)
}

func hasJiraReservedPrefix(s string) bool {
	sanitized := systemOneKeyNonIDChars.ReplaceAllString(s, "-")
	return strings.HasPrefix(strings.ToLower(sanitized), jiraSanitizedSecretPrefix)
}

// isJiraReservedSecretKey reports whether key falls under the reserved
// "jira.asa." secret-key namespace (including case-folded and GCP Secret
// Manager character-sanitized forms such as "jira-asa-...").
func isJiraReservedSecretKey(key string) bool {
	if hasJiraReservedPrefix(key) {
		return true
	}
	trimmed := strings.TrimSpace(key)
	return trimmed != key && hasJiraReservedPrefix(trimmed)
}

// rejectJiraReservedSecretWrite rejects generic secret/env writes to the
// reserved "jira.asa." namespace. Callers run this after
// refuseInternalSecretMutation so mutations of an already-stored
// SecretTypeInternal row continue to answer 409 internal_secret.
func rejectJiraReservedSecretWrite(w http.ResponseWriter, key string) bool {
	if !isJiraReservedSecretKey(key) {
		return false
	}
	ValidationError(w, fmt.Sprintf("secret key prefix %q is reserved for Jira Atlassian service account secrets", jiraReservedSecretPrefix), map[string]interface{}{
		"field": "key",
		"value": key,
	})
	return true
}

func isValidJiraASASecretField(field string) bool {
	switch field {
	case JiraASASecretFieldClientSecret, JiraASASecretFieldMCPAPIKey, JiraASASecretFieldMCPReadAPIKey:
		return true
	default:
		return false
	}
}

func jiraASASecretDescription(field string) string {
	switch field {
	case JiraASASecretFieldClientSecret:
		return "Jira Atlassian service account OAuth client_secret"
	case JiraASASecretFieldMCPAPIKey:
		return "Jira Atlassian service account Rovo MCP API key"
	case JiraASASecretFieldMCPReadAPIKey:
		return "Jira Atlassian service account Rovo MCP read-only API key"
	default:
		return "Jira Atlassian service account secret"
	}
}

// JiraASASecretKey returns the canonical hub-scoped internal secret key for an
// Atlassian service account credential field ("jira.asa.<asaID>.<field>").
func JiraASASecretKey(asaID, field string) string {
	return fmt.Sprintf("jira.asa.%s.%s", strings.TrimSpace(asaID), field)
}

// SetJiraASASecret stores a hub-scoped SecretTypeInternal credential for an
// Atlassian service account under "jira.asa.<asaID>.<field>".
func (s *Server) SetJiraASASecret(ctx context.Context, asaID, field, value, userID string) error {
	asaID = strings.TrimSpace(asaID)
	if asaID == "" {
		return fmt.Errorf("%w: jira service account id is required", store.ErrInvalidInput)
	}
	if !isValidJiraASASecretField(field) {
		return fmt.Errorf("%w: invalid jira service account secret field %q", store.ErrInvalidInput, field)
	}
	if value == "" {
		return fmt.Errorf("%w: secret value is required", store.ErrInvalidInput)
	}
	return s.setHubSecret(ctx, JiraASASecretKey(asaID, field), value, jiraASASecretDescription(field), userID)
}

// HasJiraASASecret reports whether a hub-scoped SecretTypeInternal credential
// exists for the given Atlassian service account and field. Never reads or
// returns the secret value.
func (s *Server) HasJiraASASecret(ctx context.Context, asaID, field string) bool {
	asaID = strings.TrimSpace(asaID)
	if asaID == "" || !isValidJiraASASecretField(field) {
		return false
	}
	return s.hasStoredJiraSecret(ctx, JiraASASecretKey(asaID, field))
}

// errJiraASASecretTypeMismatch is returned when a hub-scope secret row under
// the reserved "jira.asa." namespace does not carry SecretTypeInternal.
// Callers fail closed rather than treating a non-internal row as a usable ASA
// credential, and can distinguish this from store.ErrNotFound.
var errJiraASASecretTypeMismatch = errors.New("jira service account secret row is not SecretTypeInternal")

// loadJiraASAClientSecret loads the hub-scoped internal OAuth client_secret for
// an Atlassian service account. Unexported: only the Hub-internal token minter
// may read client_secret; no HTTP handler may return it. Fails closed with
// errJiraASASecretTypeMismatch when a row exists with a non-internal SecretType.
func (s *Server) loadJiraASAClientSecret(ctx context.Context, asaID string) (string, error) {
	asaID = strings.TrimSpace(asaID)
	if asaID == "" {
		return "", store.ErrNotFound
	}
	return s.loadJiraASASecret(ctx, JiraASASecretKey(asaID, JiraASASecretFieldClientSecret))
}

// loadJiraASAMCPKey loads an optional hub-scoped internal Rovo MCP API key
// ("mcp_api_key" or "mcp_read_api_key") for hub-internal verification or
// dispatch delivery. Unexported so no HTTP handler may return it. Fails closed
// with errJiraASASecretTypeMismatch when a row exists with a non-internal
// SecretType.
func (s *Server) loadJiraASAMCPKey(ctx context.Context, asaID, field string) (string, error) {
	asaID = strings.TrimSpace(asaID)
	if asaID == "" || (field != JiraASASecretFieldMCPAPIKey && field != JiraASASecretFieldMCPReadAPIKey) {
		return "", store.ErrNotFound
	}
	return s.loadJiraASASecret(ctx, JiraASASecretKey(asaID, field))
}

func (s *Server) loadJiraASASecret(ctx context.Context, name string) (string, error) {
	if s.secretBackend != nil {
		meta, err := s.secretBackend.GetMeta(ctx, name, store.ScopeHub, s.hubID)
		if err != nil {
			return "", err
		}
		if meta == nil {
			return "", store.ErrNotFound
		}
		if meta.SecretType != store.SecretTypeInternal {
			return "", fmt.Errorf("%w: got %q", errJiraASASecretTypeMismatch, meta.SecretType)
		}
		return s.loadJiraHubSecret(ctx, name)
	}
	if s.store == nil {
		return "", store.ErrNotFound
	}
	sec, err := s.store.GetSecret(ctx, name, store.ScopeHub, s.hubID)
	if err != nil {
		return "", err
	}
	if sec == nil {
		return "", store.ErrNotFound
	}
	if sec.SecretType != store.SecretTypeInternal {
		return "", fmt.Errorf("%w: got %q", errJiraASASecretTypeMismatch, sec.SecretType)
	}
	return s.loadJiraHubSecret(ctx, name)
}

// DeleteJiraASASecret removes a single hub-scoped internal credential for an
// Atlassian service account. Missing rows are treated as a no-op.
func (s *Server) DeleteJiraASASecret(ctx context.Context, asaID, field string) error {
	asaID = strings.TrimSpace(asaID)
	if asaID == "" {
		return fmt.Errorf("%w: jira service account id is required", store.ErrInvalidInput)
	}
	if !isValidJiraASASecretField(field) {
		return fmt.Errorf("%w: invalid jira service account secret field %q", store.ErrInvalidInput, field)
	}
	return s.deleteJiraHubSecret(ctx, JiraASASecretKey(asaID, field))
}

// DeleteAllJiraASASecrets explicitly removes all hub-scoped internal secret
// rows ("client_secret", "mcp_api_key", "mcp_read_api_key") belonging to asaID.
// Required on ASA deletion because hub-scope secret rows do not cascade.
func (s *Server) DeleteAllJiraASASecrets(ctx context.Context, asaID string) error {
	asaID = strings.TrimSpace(asaID)
	if asaID == "" {
		return fmt.Errorf("%w: jira service account id is required", store.ErrInvalidInput)
	}
	var errs []error
	for _, field := range jiraASASecretFields {
		if err := s.deleteJiraHubSecret(ctx, JiraASASecretKey(asaID, field)); err != nil {
			errs = append(errs, fmt.Errorf("delete %s: %w", field, err))
		}
	}
	return errors.Join(errs...)
}

func (s *Server) deleteJiraHubSecret(ctx context.Context, name string) error {
	if s.secretBackend != nil {
		err := s.secretBackend.Delete(ctx, name, store.ScopeHub, s.hubID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		return nil
	}
	if s.store == nil {
		return nil
	}
	err := s.store.DeleteSecret(ctx, name, store.ScopeHub, s.hubID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return nil
}
