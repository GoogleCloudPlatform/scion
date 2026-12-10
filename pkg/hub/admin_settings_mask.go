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
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/notifsecrets"
	yamlv3 "gopkg.in/yaml.v3"
)

// maskedValue is the placeholder GET /api/v1/admin/server-config returns in
// place of a sensitive value. Clients (the admin UI) send the GET body back on
// save, so PUT must treat this value as "unchanged" and never persist it.
const maskedValue = "********"

// maskedServerField locates one masked string field inside a server config.
// get returns nil when the field's parent struct is absent; it never
// allocates. block returns the struct the secret sits in (an OAuth provider,
// the GitHub App, server.auth, ...), or nil when absent. Every entry must set
// it (enforced by a test; a missing block fails closed): a masked value is
// restored only if the incoming block is exactly what GET showed for the
// stored block (see restoreMaskedServerSecrets), so a secret is never
// carried over to a different owner.
type maskedServerField struct {
	name  string
	get   func(s *config.V1ServerConfig) *string
	block func(s *config.V1ServerConfig) any
}

func oauthSecretField(name string, client func(o *config.V1OAuthConfig) *config.V1OAuthClientConfig, provider func(c *config.V1OAuthClientConfig) *config.V1OAuthProviderConfig) maskedServerField {
	getProvider := func(s *config.V1ServerConfig) *config.V1OAuthProviderConfig {
		if s.OAuth == nil {
			return nil
		}
		c := client(s.OAuth)
		if c == nil {
			return nil
		}
		return provider(c)
	}
	return maskedServerField{
		name: name,
		get: func(s *config.V1ServerConfig) *string {
			if p := getProvider(s); p != nil {
				return &p.ClientSecret
			}
			return nil
		},
		block: func(s *config.V1ServerConfig) any {
			if p := getProvider(s); p != nil {
				return p
			}
			return nil
		},
	}
}

func oauthWeb(o *config.V1OAuthConfig) *config.V1OAuthClientConfig    { return o.Web }
func oauthCLI(o *config.V1OAuthConfig) *config.V1OAuthClientConfig    { return o.CLI }
func oauthDevice(o *config.V1OAuthConfig) *config.V1OAuthClientConfig { return o.Device }
func oauthGoogle(c *config.V1OAuthClientConfig) *config.V1OAuthProviderConfig {
	return c.Google
}
func oauthGitHub(c *config.V1OAuthClientConfig) *config.V1OAuthProviderConfig {
	return c.GitHub
}

func gitHubAppBlock(s *config.V1ServerConfig) any {
	if s.GitHubApp != nil {
		return s.GitHubApp
	}
	return nil
}

// maskedServerFields is the single list of scalar secrets in the server
// config. maskSensitiveFields masks exactly these (plus every non-empty
// notification channel param) and restoreMaskedServerSecrets restores
// exactly these (plus channel params), so the two cannot drift. Add new
// secrets here (and to the golden list in admin_settings_mask_test.go).
var maskedServerFields = []maskedServerField{
	oauthSecretField("server.oauth.web.google.client_secret", oauthWeb, oauthGoogle),
	oauthSecretField("server.oauth.web.github.client_secret", oauthWeb, oauthGitHub),
	oauthSecretField("server.oauth.cli.google.client_secret", oauthCLI, oauthGoogle),
	oauthSecretField("server.oauth.cli.github.client_secret", oauthCLI, oauthGitHub),
	oauthSecretField("server.oauth.device.google.client_secret", oauthDevice, oauthGoogle),
	oauthSecretField("server.oauth.device.github.client_secret", oauthDevice, oauthGitHub),
	{name: "server.auth.dev_token", get: func(s *config.V1ServerConfig) *string {
		if s.Auth == nil {
			return nil
		}
		return &s.Auth.DevToken
	}, block: func(s *config.V1ServerConfig) any {
		if s.Auth != nil {
			return s.Auth
		}
		return nil
	}},
	{name: "server.broker.broker_token", get: func(s *config.V1ServerConfig) *string {
		if s.Broker == nil {
			return nil
		}
		return &s.Broker.BrokerToken
	}, block: func(s *config.V1ServerConfig) any {
		if s.Broker != nil {
			return s.Broker
		}
		return nil
	}},
	// Database URL may contain credentials.
	{name: "server.database.url", get: func(s *config.V1ServerConfig) *string {
		if s.Database == nil {
			return nil
		}
		return &s.Database.URL
	}, block: func(s *config.V1ServerConfig) any {
		if s.Database != nil {
			return s.Database
		}
		return nil
	}},
	{name: "server.secrets.gcp_credentials", get: func(s *config.V1ServerConfig) *string {
		if s.Secrets == nil {
			return nil
		}
		return &s.Secrets.GCPCredentials
	}, block: func(s *config.V1ServerConfig) any {
		if s.Secrets != nil {
			return s.Secrets
		}
		return nil
	}},
	{name: "server.github_app.private_key", get: func(s *config.V1ServerConfig) *string {
		if s.GitHubApp == nil {
			return nil
		}
		return &s.GitHubApp.PrivateKey
	}, block: gitHubAppBlock},
	{name: "server.github_app.webhook_secret", get: func(s *config.V1ServerConfig) *string {
		if s.GitHubApp == nil {
			return nil
		}
		return &s.GitHubApp.WebhookSecret
	}, block: gitHubAppBlock},
	{name: "server.oidc_login.client_secret", get: func(s *config.V1ServerConfig) *string {
		if s.OIDCLogin == nil {
			return nil
		}
		return &s.OIDCLogin.ClientSecret
	}, block: func(s *config.V1ServerConfig) any {
		if s.OIDCLogin != nil {
			return s.OIDCLogin
		}
		return nil
	}},
}

// maskSensitiveFields redacts secrets from the response before sending to the
// client. Its inverse for the PUT path is restoreMaskedServerSecrets; both are
// driven by maskedServerFields.
func maskSensitiveFields(resp *ServerConfigResponse) {
	resp.Telemetry = maskedTelemetry(resp.Telemetry)
	if resp.Server == nil {
		return
	}
	for _, f := range maskedServerFields {
		if p := f.get(resp.Server); p != nil && *p != "" {
			*p = maskedValue
		}
	}
	// Notification channel params: mask sensitive (and unknown, fail-closed)
	// non-empty params while keeping non-secret operational params readable.
	for i := range resp.Server.NotificationChannels {
		chType := resp.Server.NotificationChannels[i].Type
		for k, v := range resp.Server.NotificationChannels[i].Params {
			if v != "" && notifsecrets.IsSensitiveParam(chType, k) {
				resp.Server.NotificationChannels[i].Params[k] = maskedValue
			}
		}
	}
}

// restoreMaskedServerSecrets is the inverse of maskSensitiveFields for the
// PUT path. A field in incoming that still holds maskedValue (because the
// client sent back what GET returned) is replaced with the value from
// stored, the server config the GET was built from. A real value is left
// alone, so it replaces the stored one as usual.
//
// A masked value is restored only into the provably same block: the
// incoming block must be exactly equal (as JSON) to the stored block after
// the same masking GET applies. So every non-secret field must be
// unchanged, a placeholder in a non-secret field never matches a real
// stored value, and new fields are covered without being listed. The block
// is the struct the secret sits in (OAuth provider, GitHub App, auth,
// broker, database, secrets, oidc_login) or the notification channel (matched by
// matchStoredChannel; each stored channel at most once). Editing any field
// of such a block means sending its secrets in clear.
//
// Anything else is an error (the caller answers 400): persisting the literal
// placeholder would silently break the setting, restoring into a different
// owner would attach one secret to another, and dropping the value would
// hide that the client's input was not applied.
func restoreMaskedServerSecrets(incoming, stored *config.V1ServerConfig) error {
	return restoreMaskedServerSecretsAgainst(incoming, stored, incoming, true)
}

// restoreMaskedServerScalarSecrets restores masked scalar server fields only
// (skipping NotificationChannels, which DB-mode PUT validates and extracts via
// notifsecrets.PlanPUT against the Hub secret store).
func restoreMaskedServerScalarSecrets(incoming, stored *config.V1ServerConfig) error {
	return restoreMaskedServerSecretsAgainst(incoming, stored, incoming, false)
}

// restoreMaskedServerSecretsFile is restoreMaskedServerSecrets for the
// file-mode PUT path, where server sections are deep-merged into settings.yaml
// (mergeServerSettings): fields omitted from the request body keep their stored
// values. Each masked scalar secret in incoming is checked against the block
// the merge would write (incoming merged onto GET's masked view of stored)
// rather than the partial request alone, so omitting unchanged sibling fields
// keeps the stored secret while changing or clearing any sibling field is
// still rejected with the same block-equality check.
func restoreMaskedServerSecretsFile(incoming, stored *config.V1ServerConfig, rawServer json.RawMessage) error {
	if incoming == nil || !hasMaskedServerSecrets(incoming) {
		return nil
	}
	if !isJSONObject(rawServer) {
		return errServerSectionUnreadable
	}
	if stored == nil {
		stored = &config.V1ServerConfig{}
	}
	shown, err := maskedCopy(stored)
	if err != nil {
		return err
	}
	scratch := map[string]interface{}{}
	if m, ok := marshalToMap(shown).(map[string]interface{}); ok {
		scratch["server"] = m
	}
	mergeServerSettings(scratch, incoming, rawServer)
	mergedShown, err := serverConfigFromRaw(scratch)
	if err != nil {
		return err
	}
	return restoreMaskedServerSecretsAgainst(incoming, stored, mergedShown, true)
}

func hasMaskedServerSecrets(s *config.V1ServerConfig) bool {
	if s == nil {
		return false
	}
	for _, f := range maskedServerFields {
		if p := f.get(s); p != nil && *p == maskedValue {
			return true
		}
	}
	for i := range s.NotificationChannels {
		if channelHasMaskedParam(&s.NotificationChannels[i]) {
			return true
		}
	}
	return false
}

func restoreMaskedServerSecretsAgainst(incoming, stored, compare *config.V1ServerConfig, includeChannels bool) error {
	if incoming == nil {
		return nil
	}
	if stored == nil {
		stored = &config.V1ServerConfig{}
	}
	// What GET showed for stored.
	shown, err := maskedCopy(stored)
	if err != nil {
		return err
	}

	// Check every field before restoring any: two secrets can share a block
	// (the GitHub App), and restoring one would change the block the other
	// is compared by.
	type restore struct {
		dst *string
		val string
	}
	var restores []restore
	for _, f := range maskedServerFields {
		p := f.get(incoming)
		if p == nil || *p != maskedValue {
			continue
		}
		sp := f.get(stored)
		if err := checkStoredSecret(f.name, sp); err != nil {
			return err
		}
		// Fail closed: a field without a block cannot prove it is unchanged.
		if f.block == nil || compare == nil || !jsonEqual(f.block(compare), f.block(shown)) {
			return fmt.Errorf("%s is the masked placeholder %q but other fields of its block changed; send the real value", f.name, maskedValue)
		}
		restores = append(restores, restore{p, *sp})
	}

	// Match every channel against the unmodified request first: the
	// position rule compares the whole list. Channels with a stable ID match
	// by (id, type), allowing partial non-secret edits while preserving
	// masked sensitive params; ID-less channels use the legacy matcher.
	used := make(map[int]bool)
	matches := make(map[int]int)
	if includeChannels {
		storedIdxByID := make(map[string]int, len(stored.NotificationChannels))
		for j := range stored.NotificationChannels {
			if id := stored.NotificationChannels[j].ID; id != "" {
				storedIdxByID[id] = j
			}
		}
		for i := range incoming.NotificationChannels {
			ch := &incoming.NotificationChannels[i]
			if !channelHasMaskedParam(ch) {
				continue
			}
			j := -1
			if ch.ID != "" {
				if idx, ok := storedIdxByID[ch.ID]; ok && stored.NotificationChannels[idx].Type == ch.Type {
					j = idx
				}
			} else {
				j = matchStoredChannel(incoming.NotificationChannels, shown.NotificationChannels, i)
			}
			if j < 0 || used[j] {
				return fmt.Errorf("server.notification_channels[%d] (type %q) has masked params but does not match a stored channel unchanged; send all params in clear when changing a channel", i, ch.Type)
			}
			used[j] = true
			matches[i] = j
			for k, v := range ch.Params {
				if v == maskedValue {
					if !notifsecrets.IsSensitiveParam(ch.Type, k) && stored.NotificationChannels[j].Params[k] != maskedValue {
						return fmt.Errorf("server.notification_channels[%d].params.%s is the masked placeholder %q; send the real value", i, k, maskedValue)
					}
					sv := stored.NotificationChannels[j].Params[k]
					if err := checkStoredSecret(fmt.Sprintf("server.notification_channels[%d].params.%s", i, k), &sv); err != nil {
						return err
					}
				}
			}
		}
	}

	// Everything checked: restore.
	for i, j := range matches {
		ch := &incoming.NotificationChannels[i]
		// Build a fresh map so the request never aliases stored state.
		params := make(map[string]string, len(ch.Params))
		for k, v := range ch.Params {
			if v == maskedValue {
				v = stored.NotificationChannels[j].Params[k]
			}
			params[k] = v
		}
		ch.Params = params
	}
	for _, r := range restores {
		*r.dst = r.val
	}
	return nil
}

// The telemetry header maps whose values GET masks: the cloud
// destination's and the log destination's (telemetry.cloud.logs). Both
// routinely carry credentials for the collector or the log backend.
const (
	telemetryCloudHeadersPath = "telemetry.cloud.headers"
	telemetryLogsHeadersPath  = "telemetry.cloud.logs.headers"
)

// maskedTelemetry returns t with every non-empty telemetry.cloud.headers
// and telemetry.cloud.logs.headers value replaced by maskedValue, to match
// the other secret fields. t itself is never modified (the DB-mode GET
// passes the snapshot's own config): when a value is masked, the result is
// a copy holding new header maps; otherwise it is t.
func maskedTelemetry(t *opsettings.TelemetrySettings) *opsettings.TelemetrySettings {
	if t == nil || t.Cloud == nil {
		return t
	}
	headers, cloudMasked := maskedHeaderValues(t.Cloud.Headers)
	logsMasked := false
	var logs *config.V1TelemetryLogsConfig
	if t.Cloud.Logs != nil {
		var logHeaders map[string]string
		if logHeaders, logsMasked = maskedHeaderValues(t.Cloud.Logs.Headers); logsMasked {
			l := *t.Cloud.Logs
			l.Headers = logHeaders
			logs = &l
		}
	}
	if !cloudMasked && !logsMasked {
		return t
	}
	cloud := *t.Cloud
	if cloudMasked {
		cloud.Headers = headers
	}
	if logsMasked {
		cloud.Logs = logs
	}
	out := *t
	out.Cloud = &cloud
	return &out
}

// maskedHeaderValues returns a copy of headers with every non-empty value
// replaced by maskedValue, and true; or headers itself and false when no
// value is non-empty.
func maskedHeaderValues(headers map[string]string) (map[string]string, bool) {
	masked := false
	for _, v := range headers {
		if v != "" {
			masked = true
			break
		}
	}
	if !masked {
		return headers, false
	}
	out := make(map[string]string, len(headers))
	for k, v := range headers {
		if v != "" {
			v = maskedValue
		}
		out[k] = v
	}
	return out, true
}

// maskedTelemetryHeaderNames returns the paths of the telemetry header
// values in t that hold maskedValue (telemetry.cloud.headers.<name> and
// telemetry.cloud.logs.headers.<name>), sorted.
func maskedTelemetryHeaderNames(t *config.V1TelemetryConfig) []string {
	if t == nil || t.Cloud == nil {
		return nil
	}
	names := maskedHeaderPaths(telemetryCloudHeadersPath, t.Cloud.Headers)
	if t.Cloud.Logs != nil {
		names = append(names, maskedHeaderPaths(telemetryLogsHeadersPath, t.Cloud.Logs.Headers)...)
	}
	sort.Strings(names)
	return names
}

// maskedHeaderPaths returns prefix.<name> for each header in headers that
// holds maskedValue.
func maskedHeaderPaths(prefix string, headers map[string]string) []string {
	var names []string
	for k, v := range headers {
		if v == maskedValue {
			names = append(names, prefix+"."+k)
		}
	}
	return names
}

// maskedDocHeaderPaths is maskedHeaderPaths for a decoded JSON object.
func maskedDocHeaderPaths(prefix string, headers map[string]any) []string {
	var names []string
	for k, v := range headers {
		if v == maskedValue {
			names = append(names, prefix+"."+k)
		}
	}
	return names
}

// restoreMaskedTelemetryHeaders is the inverse of maskedTelemetry for the
// file-mode PUT path (the DB-backed path uses
// restoreMaskedTelemetryHeadersInDoc), the counterpart of restoreMaskedServerSecrets: a
// telemetry.cloud.headers value in incoming that still holds maskedValue
// (an echo of GET) is replaced with the stored value of the same header,
// so a form round trip keeps the stored headers. A real value is left
// alone and replaces the stored one as usual.
//
// A masked value is restored only when cloudUnchanged is true: the caller
// reports whether the telemetry.cloud object this save would store, apart
// from headers, equals the one stored now (telemetryCloudUnchanged), each
// computed with the write's own semantics (the DB-mode merge,
// mergeSectionOnCurrent, or the file-mode merge, mergeSettingsSection;
// both merge telemetry key by key). A masked header with no stored value,
// or with a stored value that is itself the placeholder, is an error too.
// The caller answers 400 to an error.
func restoreMaskedTelemetryHeaders(incoming, stored *config.V1TelemetryConfig, cloudUnchanged bool) error {
	names := maskedTelemetryHeaderNames(incoming)
	if len(names) == 0 {
		return nil
	}
	if !cloudUnchanged {
		return maskedTelemetryHeaderChangedError(names[0])
	}
	var storedHeaders, storedLogHeaders map[string]string
	if stored != nil && stored.Cloud != nil {
		storedHeaders = stored.Cloud.Headers
		if stored.Cloud.Logs != nil {
			storedLogHeaders = stored.Cloud.Logs.Headers
		}
	}
	headers, err := restoreMaskedHeaderValues(telemetryCloudHeadersPath, incoming.Cloud.Headers, storedHeaders)
	if err != nil {
		return err
	}
	incoming.Cloud.Headers = headers
	if incoming.Cloud.Logs != nil {
		logHeaders, err := restoreMaskedHeaderValues(telemetryLogsHeadersPath, incoming.Cloud.Logs.Headers, storedLogHeaders)
		if err != nil {
			return err
		}
		incoming.Cloud.Logs.Headers = logHeaders
	}
	return nil
}

// restoreMaskedHeaderValues returns headers with each value that holds
// maskedValue replaced by the stored value of the same header, in a new
// map; headers itself when none does. A masked header with no usable
// stored value is an error (checkStoredSecret); prefix names it.
func restoreMaskedHeaderValues(prefix string, headers, stored map[string]string) (map[string]string, error) {
	if len(maskedHeaderPaths(prefix, headers)) == 0 {
		return headers, nil
	}
	out := make(map[string]string, len(headers))
	for k, v := range headers {
		if v == maskedValue {
			sv, ok := stored[k]
			var sp *string
			if ok {
				sp = &sv
			}
			if err := checkStoredSecret(prefix+"."+k, sp); err != nil {
				return nil, err
			}
			v = sv
		}
		out[k] = v
	}
	return out, nil
}

// maskedTelemetryHeaderChangedError is the error for a masked telemetry
// header value (path, as maskedTelemetryHeaderNames gives it) sent with a
// changed telemetry.cloud.
func maskedTelemetryHeaderChangedError(path string) error {
	return fmt.Errorf("%s is the masked placeholder %q but other fields of telemetry.cloud changed; send the real value", path, maskedValue)
}

// telemetryCloudUnchanged reports whether the telemetry documents next
// (what a save would store) and cur (what is stored now) hold the same
// telemetry.cloud object apart from headers. Both are compared as decoded
// JSON with members that carry no value (null, "" and objects left empty
// by that rule) removed, so key order, key spelling in the request and an
// empty value for an absent member do not matter. A document that cannot
// be decoded is never equal. Treating "", null and {} as no value is valid
// while every telemetry.cloud member reads them as unset;
// TestTelemetryCloudFields_Known fails when a member is added, so the
// rule is checked again for it.
func telemetryCloudUnchanged(next, cur json.RawMessage) bool {
	a, ok1 := cloudWithoutHeaders(next)
	b, ok2 := cloudWithoutHeaders(cur)
	return ok1 && ok2 && reflect.DeepEqual(a, b)
}

// cloudWithoutHeaders returns the cloud member of a telemetry document
// without its header maps (headers and logs.headers) and without members
// that carry no value.
func cloudWithoutHeaders(doc json.RawMessage) (map[string]any, bool) {
	var t map[string]any
	if len(doc) > 0 {
		if err := json.Unmarshal(doc, &t); err != nil {
			return nil, false
		}
	}
	cloud, _ := t["cloud"].(map[string]any)
	out := make(map[string]any, len(cloud))
	for k, v := range cloud {
		if k != "headers" {
			out[k] = v
		}
	}
	if logs, ok := out["logs"].(map[string]any); ok {
		l := make(map[string]any, len(logs))
		for k, v := range logs {
			if k != "headers" {
				l[k] = v
			}
		}
		out["logs"] = l
	}
	pruneNoValue(out)
	return out, true
}

// pruneNoValue removes from m, at every depth of nested objects, the
// members that hold null or "", and then the objects left empty. It does
// not recurse into arrays: an array is kept and compared verbatim, so an
// empty value inside one still counts as a change (fail-closed).
func pruneNoValue(m map[string]any) {
	for k, v := range m {
		switch t := v.(type) {
		case nil:
			delete(m, k)
		case string:
			if t == "" {
				delete(m, k)
			}
		case map[string]any:
			pruneNoValue(t)
			if len(t) == 0 {
				delete(m, k)
			}
		}
	}
}

// restoreMaskedTelemetryHeadersInDoc is restoreMaskedTelemetryHeaders for
// the DB-backed save, applied to the documents of one row read: next is
// the telemetry document the write will store (the request merged on the
// row) and cur is that row's document before the request was applied
// (sectionMergeOptions.baseOut). Each telemetry.cloud.headers and
// telemetry.cloud.logs.headers value in next that holds maskedValue is
// replaced with the same header's value in cur, only when next and cur
// hold the same telemetry.cloud object apart from those header maps
// (telemetryCloudUnchanged); otherwise, or when cur holds no usable value
// for a masked header, it returns an error (400). The write is a CAS on
// the revision of the same row read, so a concurrent change to the row
// yields a 409 rather than a restored header beside it.
//
// The values restored come from the row, never from the snapshot GET was
// built from: on a replica whose snapshot is stale, the row wins. With no
// row, cur is empty, so a masked header (which GET can show from bootstrap
// settings) has no stored value and the save is rejected. It returns the
// number of values restored.
func restoreMaskedTelemetryHeadersInDoc(next, cur json.RawMessage) (json.RawMessage, int, error) {
	var doc map[string]any
	if err := json.Unmarshal(next, &doc); err != nil {
		return nil, 0, err
	}
	headers, logHeaders := telemetryDocHeaderMaps(doc)
	names := append(maskedDocHeaderPaths(telemetryCloudHeadersPath, headers),
		maskedDocHeaderPaths(telemetryLogsHeadersPath, logHeaders)...)
	if len(names) == 0 {
		return next, 0, nil
	}
	sort.Strings(names)
	if !telemetryCloudUnchanged(next, cur) {
		return nil, 0, maskedTelemetryHeaderChangedError(names[0])
	}
	var curDoc map[string]any
	if len(cur) > 0 {
		if err := json.Unmarshal(cur, &curDoc); err != nil {
			return nil, 0, err
		}
	}
	curHeaders, curLogHeaders := telemetryDocHeaderMaps(curDoc)
	restored := 0
	for _, m := range []struct {
		prefix      string
		next, saved map[string]any
	}{
		{telemetryCloudHeadersPath, headers, curHeaders},
		{telemetryLogsHeadersPath, logHeaders, curLogHeaders},
	} {
		for k, v := range m.next {
			if v != maskedValue {
				continue
			}
			var sp *string
			if sv, ok := m.saved[k].(string); ok {
				sp = &sv
			}
			if err := checkStoredSecret(m.prefix+"."+k, sp); err != nil {
				return nil, 0, err
			}
			m.next[k] = *sp
			restored++
		}
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return nil, 0, err
	}
	return out, restored, nil
}

// telemetryDocHeaderMaps returns the telemetry.cloud.headers and
// telemetry.cloud.logs.headers objects of a decoded telemetry document,
// each nil when absent. They are the document's own maps, not copies.
func telemetryDocHeaderMaps(doc map[string]any) (headers, logHeaders map[string]any) {
	cloud, _ := doc["cloud"].(map[string]any)
	headers, _ = cloud["headers"].(map[string]any)
	logs, _ := cloud["logs"].(map[string]any)
	logHeaders, _ = logs["headers"].(map[string]any)
	return headers, logHeaders
}

// telemetryCloudUnchangedFile reports, for a file-mode save, whether the
// telemetry.cloud object the save would write equals, apart from headers,
// the stored one. raw is the settings.yaml document, stored its decoded
// telemetry section, req the request's telemetry and rawSection the body's
// telemetry object. The object written is the stored section merged with
// the request (mergeSettingsSection, as the write does), so a member the
// request omits keeps its stored value and does not count as a change. The
// merge runs on a copy; raw is not modified.
func telemetryCloudUnchangedFile(raw map[string]interface{}, req *config.V1TelemetryConfig, rawSection json.RawMessage, stored *config.V1TelemetryConfig) bool {
	scratch := map[string]interface{}{}
	if t, ok := raw["telemetry"]; ok && t != nil {
		data, err := yamlv3.Marshal(t)
		if err != nil {
			return false
		}
		var c interface{}
		if err := yamlv3.Unmarshal(data, &c); err != nil {
			return false
		}
		scratch["telemetry"] = c
	}
	mergeSettingsSection(scratch, "telemetry", req, rawSection)
	merged, err := telemetryConfigFromRaw(scratch)
	if err != nil {
		return false
	}
	next, err1 := json.Marshal(merged)
	cur, err2 := json.Marshal(stored)
	return err1 == nil && err2 == nil && telemetryCloudUnchanged(next, cur)
}

// maskedCopy returns a deep copy of s with GET's masking applied.
func maskedCopy(s *config.V1ServerConfig) (*config.V1ServerConfig, error) {
	data, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	var c config.V1ServerConfig
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, err
	}
	maskSensitiveFields(&ServerConfigResponse{Server: &c})
	return &c, nil
}

// checkStoredSecret reports why a stored value cannot stand in for a masked
// one: there is none, or it is itself the placeholder (written by a save
// before masked values were restored).
func checkStoredSecret(name string, sp *string) error {
	switch {
	case sp == nil || *sp == "":
		return fmt.Errorf("%s is the masked placeholder %q but no value is stored; send the real value", name, maskedValue)
	case *sp == maskedValue:
		return fmt.Errorf("%s: the stored value is also the masked placeholder (lost by an earlier save); send the real value", name)
	}
	return nil
}

func channelHasMaskedParam(ch *config.V1NotificationChannelConfig) bool {
	for _, v := range ch.Params {
		if v == maskedValue {
			return true
		}
	}
	return false
}

// jsonEqual reports whether a and b have equal JSON forms. Comparing the
// JSON form covers every serialized field, including ones added later. A
// nil block never matches.
func jsonEqual(a, b any) bool {
	if a == nil || b == nil {
		return false
	}
	av, err1 := toJSONValue(a)
	bv, err2 := toJSONValue(b)
	if err1 != nil || err2 != nil {
		return false
	}
	return reflect.DeepEqual(av, bv)
}

func toJSONValue(v any) (any, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out any
	err = json.Unmarshal(data, &out)
	return out, err
}

// matchStoredChannel returns the index in shown (the stored channels as GET
// showed them, i.e. masked) of the channel incoming[i] was read from, or -1.
// Channels have no name or ID (#444/#387), so a match must be the provably
// same channel, compared exactly with jsonEqual:
//  1. Position: only when the whole list is unchanged, i.e. same length and
//     every incoming[j] equal to shown[j]. This is the unedited round trip
//     and the only way to tell two channels of the same type apart.
//  2. Otherwise the single shown channel of the same type, and only if
//     incoming[i] equals it.
//
// Anything else (an edited channel, a delete plus add, or a reorder of
// same-type channels) returns -1 and the caller rejects the request:
// guessing could attach one channel's webhook to another. The caller also
// rejects a second incoming channel matching the same stored one.
func matchStoredChannel(incoming, shown []config.V1NotificationChannelConfig, i int) int {
	if len(incoming) == len(shown) {
		unchanged := true
		for j := range incoming {
			if !jsonEqual(&incoming[j], &shown[j]) {
				unchanged = false
				break
			}
		}
		if unchanged {
			return i
		}
	}
	found := -1
	for j := range shown {
		if shown[j].Type != incoming[i].Type {
			continue
		}
		if found >= 0 {
			return -1
		}
		found = j
	}
	if found < 0 || !jsonEqual(&incoming[i], &shown[found]) {
		return -1
	}
	return found
}

// readSettingsFileServer returns the server section of the global
// settings.yaml as GET /api/v1/admin/server-config reads it, or nil when the
// file does not exist.
func readSettingsFileServer() (*config.V1ServerConfig, error) {
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(globalDir, "settings.yaml"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var vs config.VersionedSettings
	if err := yamlv3.Unmarshal(data, &vs); err != nil {
		return nil, err
	}
	return vs.Server, nil
}

// storedServerConfigDB rebuilds, unmasked, the server config that
// handleGetServerConfigDB returns: settings.yaml overlaid with the
// operational settings snapshot. It is what masked PUT values are restored
// from in DB mode.
func storedServerConfigDB(ops *OperationalSettings) (*config.V1ServerConfig, error) {
	server, err := readSettingsFileServer()
	if err != nil {
		return nil, err
	}
	resp := ServerConfigResponse{Server: server}
	applySnapshotToResponse(&resp, ops.Snapshot())
	return resp.Server, nil
}

// serverConfigFromRaw decodes the server section of an already-parsed
// settings.yaml map, the way readSettingsFileServer (and GET) decode it.
func serverConfigFromRaw(raw map[string]interface{}) (*config.V1ServerConfig, error) {
	srv, ok := raw["server"]
	if !ok || srv == nil {
		return nil, nil
	}
	data, err := yamlv3.Marshal(srv)
	if err != nil {
		return nil, err
	}
	var out config.V1ServerConfig
	if err := yamlv3.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// telemetryConfigFromRaw decodes the telemetry section of an already-parsed
// settings.yaml map, the way GET decodes it (nil when absent).
func telemetryConfigFromRaw(raw map[string]interface{}) (*config.V1TelemetryConfig, error) {
	t, ok := raw["telemetry"]
	if !ok || t == nil {
		return nil, nil
	}
	data, err := yamlv3.Marshal(t)
	if err != nil {
		return nil, err
	}
	var out config.V1TelemetryConfig
	if err := yamlv3.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
