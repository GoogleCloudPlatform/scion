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
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"reflect"
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	yamlv3 "gopkg.in/yaml.v3"
)

// The DB-backed server-config PUT must never answer 200 "saved" for a key it
// neither persists nor rejects (the onboarding gcloud ADC choice was once
// silently dropped on SQLite this way). Layer-0 and unclassified
// keys are already rejected by koanf-key classification; what slipped through
// were keys that never became a koanf key at all:
//
//   - keys the request type does not know, which the JSON decoder drops at
//     any depth (e.g. a flat "server.hub.auto_suspend_stalled" top-level key);
//   - request fields that extractKoanfKeysFromRequest does not map and that
//     have no DB home (dbUnpersistedRequestPaths).
//
// Either kind is accepted only when it is a no-op echo of the GET view, so a
// client that sends the GET body back keeps getting 200. A key the GET view
// type does not know either is never an echo and is always rejected
// (ptone/scion#3463). The file-mode PUT applies the same rule
// (rejectUnknownFileConfigKeys).

// dbUnwrittenLayer1Paths are Layer-1 agent_defaults request fields that the
// DB path does not write (buildSingleSectionDoc), report (GET) or apply
// (ApplySnapshot). Writing them to settings.yaml would not help either: the
// DB-built snapshot never carries them. Until that is fixed they are rejected
// in every mode rather than silently dropped.
//
// server.federation is the same case: the request type has a federation
// block under server, which classifies as the Layer-1 federation section,
// but only the top-level federation field is mapped.
//
// server.scim decodes as well (V1ServerConfig carries it for settings.yaml),
// but only PUT /api/v1/admin/scim/config writes the scim section:
// rejectSCIMSettingsWrite refuses it before this list is consulted. It is
// listed so the request census stays complete.
//
// server.hub.experiments decodes via V1ServerHubConfig for startup seeding
// from settings.yaml, while live experiment overrides are managed through
// /api/v1/admin/experiments (the DB-only experiments section). Listing it here
// ensures PUT /api/v1/admin/server-config rejects non-echo writes in every
// mode rather than silently dropping them or routing them to settings.yaml.
var dbUnwrittenLayer1Paths = [][]string{
	{"default_installation_agent_role"},
	{"server", "federation"},
	{"server", "scim"},
	{"server", "hub", "experiments"},
}

// dbFileOnlyRequestPaths lists ServerConfigUpdateRequest JSON paths that
// decode into the request but are never mapped to a koanf key and have no DB
// home. A workstation hub writes them to settings.yaml; a hosted hub rejects
// them.
var dbFileOnlyRequestPaths = [][]string{
	{"auto_inject_gcloud_adc"},
	{"server", "maintenance"},
	{"server", "scheduler"},
	// Cross-broker move-bundle limits (ptone/scion#8960): Layer 0, read at startup.
	{"server", "reincarnate"},
	{"server", "oidc_login"},
	{"server", "oidc"},
	{"server", "hub", "agent_endpoint"},
	{"server", "hub", "missing_agent_grace"},
	{"server", "hub", "message_ready_hold"},
	{"server", "hub", "conduit"},
	{"server", "hub", "port_proxy"},
	{"server", "hub", "sse"},
	{"server", "hub", "platform_request_timeout"},
	// Web chat search limits (ptone/scion#7586): Layer 0, read at startup.
	{"server", "hub", "chat"},
	// System One rule evaluation ceiling (ptone/scion#8044): Layer 0, read at startup.
	{"server", "hub", "system_one"},
	// Recurring schedule limits: Layer 0, read at startup.
	{"server", "hub", "schedules"},
	// Project template bundle limits (ptone/scion#10271): Layer 0, read at startup.
	{"server", "hub", "project_bundles"},
	// Default message mode of new agents: Layer 0, read at startup.
	{"server", "hub", "default_message_mode"},
	// Hub-wide egress firewall policy: Layer 0, read at startup.
	{"server", "hub", "init_firewall"},
	{"server", "hub", "disable_legacy_storage_fallback"},
	{"server", "relay"},
	// MCP listener bootstrap bind settings (Layer 0, read at startup) and
	// standalone hub_endpoint (never API-writable: rejectGateProtectedSettingsKeys
	// refuses it before this list is consulted, so it is never routed to
	// settings.yaml; ptone/scion#9666).
	{"server", "mcp", "host"},
	{"server", "mcp", "port"},
	{"server", "mcp", "hub_endpoint"},
	// server.keyring_file is never API-writable: rejectGateProtectedSettingsKeys
	// refuses it before this list is consulted, so it is never routed to
	// settings.yaml. It is listed so the request census stays complete.
	{"server", "keyring_file"},
	// Likewise its operator-only world-readable override.
	{"server", "keyring_file_allow_world_readable"},
	// Likewise server.trusted_proxies (never API-writable).
	{"server", "trusted_proxies"},
	// Likewise server.hub.internal_url (never API-writable; ptone/scion#555).
	{"server", "hub", "internal_url"},
	// Likewise server.hub.public_ingress (never API-writable; ptone/scion#11037).
	{"server", "hub", "public_ingress"},
	// Likewise server.hub.allowed_import_sources (never API-writable; ptone/scion#8651).
	{"server", "hub", "allowed_import_sources"},
	// Likewise server.hub.allowed_clone_hosts (never API-writable; ptone/scion#5933).
	{"server", "hub", "allowed_clone_hosts"},
	// Likewise server.hub.image_digests_file (never API-writable; ptone/scion#6858).
	{"server", "hub", "image_digests_file"},
	{"server", "auth", "username"},
	{"server", "auth", "display_name"},
	{"server", "auth", "email"},
	{"server", "auth", "agent_run_scope"},
	{"server", "auth", "agent_run_scope_legacy_until"},
}

// dbUnpersistedRequestPaths is every request path the DB-backed PUT does not
// map to a koanf key. TestDBUnpersistedRequestPaths_CoverUnmappedFields keeps
// it in step with the request types.
var dbUnpersistedRequestPaths = append(append([][]string{}, dbUnwrittenLayer1Paths...), dbFileOnlyRequestPaths...)

// isEmptySettingsBody reports whether a PUT body carries no settings at all
// ({} or only expected_revisions).
func isEmptySettingsBody(rawBody []byte) bool {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(rawBody, &top); err != nil {
		return false // the typed decode reports malformed bodies
	}
	for k := range top {
		if !strings.EqualFold(k, "expected_revisions") {
			return false
		}
	}
	return true
}

// rejectUnpersistedKeys writes a 422 naming every key in rawBody that the
// DB-backed PUT would drop, unless that key is a no-op echo of the GET view.
// A key that neither the request nor the GET view type knows (a flat dotted
// key, a misspelt field) is always rejected (ptone/scion#3463).
// With routeFileOnly (workstation hubs) the dbFileOnlyRequestPaths present in
// the body are not candidates; they are returned as koanf-style keys for the
// settings.yaml write. done is true if the response has been written.
func (s *Server) rejectUnpersistedKeys(ctx context.Context, w http.ResponseWriter, ops *OperationalSettings, rawBody []byte, routeFileOnly bool) (fileKeys []string, done bool) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(rawBody, &top); err != nil {
		return nil, false
	}

	candidates := unknownSettingsKeys(top, reflect.TypeOf(ServerConfigUpdateDBRequest{}), reflect.TypeOf(ServerConfigDBResponse{}))
	var err error
	candidates, err = filterStoredRuntimeStrayNulls(candidates, func() (map[string]map[string]bool, error) {
		return storedRuntimeKeysDB(ctx, ops)
	})
	if err != nil {
		slog.Error("PUT server-config: failed to read stored runtimes for stray-key removal check", "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to read existing settings", nil)
		return nil, true
	}
	for _, p := range dbUnwrittenLayer1Paths {
		if v, ok := rawAtPath(top, p); ok {
			candidates = append(candidates, rawPath{path: p, value: v})
		}
	}
	for _, p := range dbFileOnlyRequestPaths {
		if v, ok := rawAtPath(top, p); ok {
			if routeFileOnly {
				fileKeys = append(fileKeys, strings.Join(p, "."))
			} else {
				candidates = append(candidates, rawPath{path: p, value: v})
			}
		}
	}
	// Unknown keys under a file-routed path (server.scheduler.bogus) stay
	// candidates: the decoder drops them, so the file write would too.
	rejected, err := rejectedSettingsKeys(candidates, func() (map[string]any, error) {
		return s.serverConfigDBView(ctx, ops)
	})
	if err != nil {
		slog.Error("PUT server-config: failed to build GET view for echo check", "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to read existing settings", nil)
		return nil, true
	}
	if len(rejected) == 0 {
		return fileKeys, false
	}
	writeUnpersistedKeysRejected(w, rejected)
	return nil, true
}

// rejectUnknownFileConfigKeys is the file-mode PUT's counterpart of
// rejectUnpersistedKeys: it writes a 422 naming every key in rawBody that
// the ServerConfigUpdateRequest decode would drop, unless that key is a
// no-op echo of the file-mode GET view. It runs before settings.yaml is
// read for the merge, so a rejected request writes nothing. done is true
// if the response has been written.
func (s *Server) rejectUnknownFileConfigKeys(ctx context.Context, w http.ResponseWriter, rawBody []byte) (done bool) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(rawBody, &top); err != nil {
		return false
	}
	candidates := unknownSettingsKeys(top, reflect.TypeOf(ServerConfigUpdateRequest{}), reflect.TypeOf(ServerConfigResponse{}))
	var err error
	candidates, err = filterStoredRuntimeStrayNulls(candidates, storedRuntimeKeysFile)
	if err != nil {
		slog.Error("PUT server-config: failed to read stored runtimes for stray-key removal check", "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to read existing settings", nil)
		return true
	}
	rejected, err := rejectedSettingsKeys(candidates, func() (map[string]any, error) {
		return s.serverConfigFileView(ctx)
	})
	if err != nil {
		slog.Error("PUT server-config: failed to build GET view for echo check", "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to read existing settings", nil)
		return true
	}
	if len(rejected) == 0 {
		return false
	}
	writeUnpersistedKeysRejected(w, rejected)
	return true
}

// unknownSettingsKeys returns every key in top that a decode into reqType
// would silently drop. A key viewType (the GET response) does not know
// either can never be an echo of the GET view, so it is marked noEcho and
// always rejected: a flat dotted key such as
// "server.hub.auto_suspend_stalled", or a misspelt field, even when its
// value is a zero value. A key only viewType knows (a read-only GET field
// such as scion_version) stays subject to the echo rule, so a client that
// sends the GET body back keeps getting 200.
func unknownSettingsKeys(top map[string]json.RawMessage, reqType, viewType reflect.Type) []rawPath {
	paths := unknownJSONPaths(top, reqType, nil)
	for i := range paths {
		paths[i].noEcho = !jsonPathKnown(viewType, paths[i].path)
	}
	return paths
}

// filterStoredRuntimeStrayNulls drops candidates of the form
// runtimes.<name>.<key> with JSON value null when <name>.<key> is already
// present in the stored runtime entry, giving admins an explicit API path to
// remove pre-existing stray runtime-entry keys while continuing to reject
// non-null unknown keys and null for keys not already stored.
func filterStoredRuntimeStrayNulls(candidates []rawPath, loadStored func() (map[string]map[string]bool, error)) ([]rawPath, error) {
	hasCandidate := false
	for _, c := range candidates {
		if len(c.path) == 3 && strings.EqualFold(c.path[0], "runtimes") && isJSONNull(c.value) {
			hasCandidate = true
			break
		}
	}
	if !hasCandidate {
		return candidates, nil
	}
	stored, err := loadStored()
	if err != nil {
		return nil, err
	}
	out := make([]rawPath, 0, len(candidates))
	for _, c := range candidates {
		if len(c.path) == 3 && strings.EqualFold(c.path[0], "runtimes") && isJSONNull(c.value) {
			if stored[c.path[1]][c.path[2]] {
				continue
			}
		}
		out = append(out, c)
	}
	return out, nil
}

func storedRuntimeKeysDB(ctx context.Context, ops *OperationalSettings) (map[string]map[string]bool, error) {
	row, err := ops.store.GetHubSetting(ctx, "runtimes")
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if len(bytes.TrimSpace(row.Value)) == 0 {
		return nil, nil
	}
	var entries map[string]map[string]json.RawMessage
	if err := json.Unmarshal(row.Value, &entries); err != nil {
		return nil, nil
	}
	out := make(map[string]map[string]bool, len(entries))
	for name, fields := range entries {
		keys := make(map[string]bool, len(fields))
		for k := range fields {
			keys[k] = true
		}
		out[name] = keys
	}
	return out, nil
}

func storedRuntimeKeysFile() (map[string]map[string]bool, error) {
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		return nil, err
	}
	dir, err := scionfs.Open(globalDir, scionfs.Options{Policy: scionfs.PolicyPrivateState})
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	data, err := dir.ReadFile("settings.yaml")
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var doc struct {
		Runtimes map[string]map[string]any `yaml:"runtimes"`
	}
	if err := yamlv3.Unmarshal(data, &doc); err != nil {
		return nil, nil
	}
	out := make(map[string]map[string]bool, len(doc.Runtimes))
	for name, fields := range doc.Runtimes {
		keys := make(map[string]bool, len(fields))
		for k := range fields {
			keys[k] = true
		}
		out[name] = keys
	}
	return out, nil
}

// rejectedSettingsKeys returns the sorted dotted keys of the candidates that
// are not a no-op echo of the GET view. view is only called when a
// candidate needs the echo check.
func rejectedSettingsKeys(candidates []rawPath, view func() (map[string]any, error)) ([]string, error) {
	candidates = dropNestedPaths(candidates)
	var v map[string]any
	var rejected []string
	for _, c := range candidates {
		if !c.noEcho {
			if v == nil {
				var err error
				if v, err = view(); err != nil {
					return nil, err
				}
			}
			if isEchoOfView(c, v) {
				continue
			}
		}
		rejected = append(rejected, strings.Join(c.path, "."))
	}
	sort.Strings(rejected)
	return rejected, nil
}

// writeUnpersistedKeysRejected writes the 422 both server-config PUT
// handlers return for keys they would otherwise drop.
func writeUnpersistedKeysRejected(w http.ResponseWriter, rejected []string) {
	slog.Warn("PUT server-config: rejecting keys that cannot be persisted", "keys", rejected)
	writeSettingsCodedKeysError(w, "unpersisted_keys_rejected",
		"These settings are not recognised or cannot be saved through the server config API. Nothing was saved.", rejected)
}

// serverConfigFileView returns the file-mode GET /api/v1/admin/server-config
// body as a generic JSON value, the reference for echo detection.
func (s *Server) serverConfigFileView(ctx context.Context) (map[string]any, error) {
	resp, err := buildServerConfigFileResponse(s.config.StartupServerSettings)
	if err != nil {
		return nil, err
	}
	s.populateDefaultUserRoleView(ctx, resp)
	return toJSONView(resp)
}

// serverConfigDBView returns the GET /api/v1/admin/server-config body as a
// generic JSON value, the reference for echo detection.
func (s *Server) serverConfigDBView(ctx context.Context, ops *OperationalSettings) (map[string]any, error) {
	resp, err := s.buildServerConfigDBResponse(ctx, ops)
	if err != nil {
		return nil, err
	}
	return toJSONView(resp)
}

// toJSONView round-trips v through JSON into a generic map.
func toJSONView(v any) (map[string]any, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var view map[string]any
	if err := json.Unmarshal(b, &view); err != nil {
		return nil, err
	}
	return view, nil
}

// dropNestedPaths removes candidates under another candidate's path, so a
// rejected server.scheduler is not reported again as server.scheduler.x.
func dropNestedPaths(in []rawPath) []rawPath {
	var out []rawPath
	for i, c := range in {
		nested := false
		for j, o := range in {
			if i != j && len(o.path) < len(c.path) && jsonPathHasPrefix(c.path, o.path) {
				nested = true
				break
			}
		}
		if !nested {
			out = append(out, c)
		}
	}
	return out
}

func jsonPathHasPrefix(p, prefix []string) bool {
	for i := range prefix {
		if !strings.EqualFold(p[i], prefix[i]) {
			return false
		}
	}
	return true
}

type rawPath struct {
	path  []string
	value json.RawMessage
	// noEcho marks a key the GET view can never carry, so it is rejected
	// whatever its value.
	noEcho bool
}

// isEchoOfView reports whether the value sent at c.path equals the GET
// view's value there. A key the view omits matches only a JSON zero value
// (null, "", false, 0, {}, []), since GET drops empty fields.
func isEchoOfView(c rawPath, view map[string]any) bool {
	var sent any
	if err := json.Unmarshal(c.value, &sent); err != nil {
		return false
	}
	var cur any = view
	for _, seg := range c.path {
		m, ok := cur.(map[string]any)
		if !ok {
			return isZeroJSON(sent)
		}
		next, ok := m[seg]
		if !ok {
			return isZeroJSON(sent)
		}
		cur = next
	}
	return reflect.DeepEqual(sent, cur)
}

func isZeroJSON(v any) bool {
	switch t := v.(type) {
	case nil:
		return true
	case string:
		return t == ""
	case bool:
		return !t
	case float64:
		return t == 0
	case map[string]any:
		return len(t) == 0
	case []any:
		return len(t) == 0
	}
	return false
}

func rawAtPath(top map[string]json.RawMessage, path []string) (json.RawMessage, bool) {
	cur := top
	for i, seg := range path {
		v, ok := lookupFold(cur, seg)
		if !ok {
			return nil, false
		}
		if i == len(path)-1 {
			return v, true
		}
		var next map[string]json.RawMessage
		if err := json.Unmarshal(v, &next); err != nil {
			return nil, false
		}
		cur = next
	}
	return nil, false
}

// lookupFold finds key in m with the matchJSONKey rule.
func lookupFold(m map[string]json.RawMessage, key string) (json.RawMessage, bool) {
	return matchJSONKey(maps.All(m), key)
}

var jsonUnmarshalerType = reflect.TypeOf((*json.Unmarshaler)(nil)).Elem()

// unknownJSONPaths walks a JSON object against the Go type it is decoded
// into and returns every key the decoder would silently drop.
func unknownJSONPaths(obj map[string]json.RawMessage, t reflect.Type, prefix []string) []rawPath {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct || reflect.PointerTo(t).Implements(jsonUnmarshalerType) {
		return nil
	}
	fields := jsonFields(t)
	var out []rawPath
	for key, val := range obj {
		ft, ok := fieldFold(fields, key)
		path := append(append([]string{}, prefix...), key)
		if !ok {
			out = append(out, rawPath{path: path, value: val})
			continue
		}
		out = append(out, unknownJSONPathsInValue(val, ft, path)...)
	}
	return out
}

// fieldFold finds key in fields (as built by jsonFields) with the
// matchJSONKey rule.
func fieldFold(fields map[string]reflect.Type, key string) (reflect.Type, bool) {
	return matchJSONKey(maps.All(fields), key)
}

// jsonPathKnown reports whether a JSON object path (in the form
// unknownJSONPaths returns: map keys are segments, slice indexes are not)
// names a field encoding/json would decode into t.
func jsonPathKnown(t reflect.Type, path []string) bool {
	for _, seg := range path {
		for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Array {
			t = t.Elem()
		}
		if reflect.PointerTo(t).Implements(jsonUnmarshalerType) {
			return true
		}
		switch t.Kind() {
		case reflect.Struct:
			ft, ok := fieldFold(jsonFields(t), seg)
			if !ok {
				return false
			}
			t = ft
		case reflect.Map:
			t = t.Elem()
		case reflect.Interface:
			return true
		default:
			return false
		}
	}
	return true
}

func unknownJSONPathsInValue(val json.RawMessage, t reflect.Type, path []string) []rawPath {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if reflect.PointerTo(t).Implements(jsonUnmarshalerType) {
		return nil
	}
	switch t.Kind() {
	case reflect.Struct:
		var obj map[string]json.RawMessage
		if json.Unmarshal(val, &obj) != nil {
			return nil
		}
		return unknownJSONPaths(obj, t, path)
	case reflect.Map:
		var obj map[string]json.RawMessage
		if json.Unmarshal(val, &obj) != nil {
			return nil
		}
		var out []rawPath
		for k, v := range obj {
			out = append(out, unknownJSONPathsInValue(v, t.Elem(), append(append([]string{}, path...), k))...)
		}
		return out
	case reflect.Slice, reflect.Array:
		var arr []json.RawMessage
		if json.Unmarshal(val, &arr) != nil {
			return nil
		}
		var out []rawPath
		for _, v := range arr {
			out = append(out, unknownJSONPathsInValue(v, t.Elem(), path)...)
		}
		return out
	}
	return nil
}

// jsonFields maps the JSON names encoding/json would decode for struct t,
// including promoted fields of embedded structs, to their types.
func jsonFields(t reflect.Type) map[string]reflect.Type {
	out := map[string]reflect.Type{}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if f.Anonymous && name == "" {
			et := f.Type
			for et.Kind() == reflect.Pointer {
				et = et.Elem()
			}
			if et.Kind() == reflect.Struct {
				for n, ft := range jsonFields(et) {
					if _, dup := out[n]; !dup {
						out[n] = ft
					}
				}
				continue
			}
		}
		if !f.IsExported() {
			continue
		}
		if name == "" {
			name = f.Name
		}
		out[name] = f.Type
	}
	return out
}
