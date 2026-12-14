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
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
)

// fillNonZero sets v to a non-zero value: strings "x", numbers 1, bools true,
// one-element slices and maps, and every exported field of a struct.
func fillNonZero(v reflect.Value, depth int) {
	if depth > 6 || !v.CanSet() {
		return
	}
	switch v.Kind() {
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fillNonZero(v.Elem(), depth+1)
	case reflect.String:
		v.SetString("x")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(1)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(1)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(1)
	case reflect.Slice:
		s := reflect.MakeSlice(v.Type(), 1, 1)
		fillNonZero(s.Index(0), depth+1)
		v.Set(s)
	case reflect.Map:
		m := reflect.MakeMap(v.Type())
		k := reflect.New(v.Type().Key()).Elem()
		fillNonZero(k, depth+1)
		e := reflect.New(v.Type().Elem()).Elem()
		fillNonZero(e, depth+1)
		m.SetMapIndex(k, e)
		v.Set(m)
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				fillNonZero(v.Field(i), depth+1)
			}
		}
	}
}

func jsonName(f reflect.StructField) string {
	tag := f.Tag.Get("json")
	name, _, _ := strings.Cut(tag, ",")
	if tag == "-" {
		return ""
	}
	if name == "" {
		return f.Name
	}
	return name
}

// TestDBUnpersistedRequestPaths_CoverUnmappedFields keeps
// dbUnpersistedRequestPaths in step with the request types: every request
// field that extractKoanfKeysFromRequest maps to no koanf key must be listed
// (otherwise the DB-backed PUT would drop it and still report "saved"), and
// no mapped field may be listed. server.hub and server.auth are checked per
// field because they are mapped field by field.
func TestDBUnpersistedRequestPaths_CoverUnmappedFields(t *testing.T) {
	listed := map[string]bool{}
	for _, p := range dbUnpersistedRequestPaths {
		listed[strings.Join(p, ".")] = true
	}

	type probe struct {
		path string
		set  func(*ServerConfigUpdateRequest)
	}
	var probes []probe

	reqT := reflect.TypeOf(ServerConfigUpdateRequest{})
	for i := 0; i < reqT.NumField(); i++ {
		f := reqT.Field(i)
		name := jsonName(f)
		if name == "" || name == "server" {
			continue
		}
		idx := i
		probes = append(probes, probe{name, func(r *ServerConfigUpdateRequest) {
			fillNonZero(reflect.ValueOf(r).Elem().Field(idx), 0)
		}})
	}

	srvT := reflect.TypeOf(config.V1ServerConfig{})
	for i := 0; i < srvT.NumField(); i++ {
		f := srvT.Field(i)
		name := jsonName(f)
		if name == "" {
			continue
		}
		idx := i
		switch name {
		case "hub", "auth":
			sub := f.Type.Elem()
			for j := 0; j < sub.NumField(); j++ {
				sf := sub.Field(j)
				sname := jsonName(sf)
				if sname == "" {
					continue
				}
				jdx := j
				probes = append(probes, probe{"server." + name + "." + sname, func(r *ServerConfigUpdateRequest) {
					r.Server = &config.V1ServerConfig{}
					pv := reflect.ValueOf(r.Server).Elem().Field(idx)
					pv.Set(reflect.New(sub))
					fillNonZero(pv.Elem().Field(jdx), 0)
				}})
			}
		default:
			probes = append(probes, probe{"server." + name, func(r *ServerConfigUpdateRequest) {
				r.Server = &config.V1ServerConfig{}
				fillNonZero(reflect.ValueOf(r.Server).Elem().Field(idx), 0)
			}})
		}
	}

	var missing, wrong []string
	for _, p := range probes {
		var req ServerConfigUpdateRequest
		p.set(&req)
		mapped := len(extractKoanfKeysFromRequest(&req)) > 0
		switch {
		case !mapped && !listed[p.path]:
			missing = append(missing, p.path)
		case mapped && listed[p.path]:
			wrong = append(wrong, p.path)
		}
	}
	sort.Strings(missing)
	sort.Strings(wrong)
	if len(missing) > 0 {
		t.Errorf("request fields mapped to no koanf key and missing from dbUnpersistedRequestPaths "+
			"(the DB-backed PUT would drop them silently): %v", missing)
	}
	if len(wrong) > 0 {
		t.Errorf("dbUnpersistedRequestPaths lists fields that extractKoanfKeysFromRequest maps: %v", wrong)
	}
}

func TestUnknownJSONPaths(t *testing.T) {
	body := `{
		"default_template": "x",
		"Default_Model": "case-insensitive match is known",
		"server.hub.auto_suspend_stalled": true,
		"server": {"hub": {"port": 1, "bogus": 2}},
		"profiles": {"p.q": {"runtime": "docker", "nope": 1}},
		"expected_revisions": {"access": 1}
	}`
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &top); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range unknownJSONPaths(top, reflect.TypeOf(ServerConfigUpdateDBRequest{}), nil) {
		got = append(got, strings.Join(p.path, "|"))
	}
	sort.Strings(got)
	want := []string{"profiles|p.q|nope", "server.hub.auto_suspend_stalled", "server|hub|bogus"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("unknownJSONPaths = %v, want %v", got, want)
	}
}

func TestIsEmptySettingsBody(t *testing.T) {
	for body, want := range map[string]bool{
		`{}`:                                  true,
		`{"expected_revisions":{"access":1}}`: true,
		`{"quotas":{}}`:                       false,
		`not json`:                            false,
	} {
		if got := isEmptySettingsBody([]byte(body)); got != want {
			t.Errorf("isEmptySettingsBody(%s) = %v, want %v", body, got, want)
		}
	}
}

// serverConfigNonWritableSections lists opsettings sections that are
// intentionally not writable through PUT /api/v1/admin/server-config, with the
// reason (e.g. a dedicated admin endpoint or read-only/internal policy).
// Every other registered section must have a ServerConfigUpdateRequest (or
// ServerConfigUpdateDBRequest for DB-only sections) counterpart for every
// property in its JSON schema (ptone/scion#9773).
var serverConfigNonWritableSections = map[string]string{
	"maintenance":                               "written through PUT /api/v1/admin/maintenance",
	"messaging":                                 "written through PUT /api/v1/admin/messaging",
	"experiments":                               "written through /api/v1/admin/experiments",
	"profiling":                                 "written through PUT /api/v1/admin/profiling",
	"project_defaults":                          "written through PUT /api/v1/admin/project-defaults",
	opsettings.ChatRetentionSectionName:         "written through PUT /api/v1/admin/chat-retention",
	opsettings.DecisionRetentionSectionName:     "written through PUT /api/v1/admin/decision-retention",
	opsettings.SCIMSectionName:                  "written through PUT /api/v1/admin/scim/config (rejectSCIMSettingsWrite)",
	opsettings.AgentDelegationPolicySectionName: "DB-only narrowing policy, not writable through PUT /api/v1/admin/server-config",
	opsettings.RuleProposalsSectionName:         "DB-only rule-proposals policy, not writable through PUT /api/v1/admin/server-config",
}

// serverConfigNonWritableProperties lists individual section schema properties
// (keyed as "<section>.<dotted-property-path>") inside otherwise writable
// sections that are intentionally not writable through PUT
// /api/v1/admin/server-config.
var serverConfigNonWritableProperties = map[string]string{
	"agent_defaults.default_max_agent_role":          "read-only through DB server-config: accepted only as an unchanged echo of GET (dbUnwrittenLayer1Paths)",
	"agent_defaults.default_agent_role":              "read-only through DB server-config: accepted only as an unchanged echo of GET (dbUnwrittenLayer1Paths)",
	"agent_defaults.default_installation_agent_role": "read-only through DB server-config: accepted only as an unchanged echo of GET (dbUnwrittenLayer1Paths)",
	"notifications.secret_versions":                  "DB-only secret-store version map maintained server-side on PUT; never accepted in request bodies or returned on GET (ptone/scion#387)",
}

// schemaPropertyPath is one property extracted from a section's JSON schema.
// Segments under additionalProperties use "*" as a wildcard map key; segments
// under array items do not add an extra segment (matching jsonPathKnown).
type schemaPropertyPath struct {
	display  []string // human-readable path inside the section schema (uses "[]" for items)
	jsonPath []string // path for jsonPathKnown (omits "[]", uses "*" for map values)
}

func collectSectionSchemaProperties(schema map[string]interface{}, displayPrefix, jsonPrefix []string) []schemaPropertyPath {
	if schema == nil {
		return nil
	}
	var out []schemaPropertyPath
	if props, ok := schema["properties"].(map[string]interface{}); ok {
		keys := make([]string, 0, len(props))
		for k := range props {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			d := append(append([]string(nil), displayPrefix...), k)
			j := append(append([]string(nil), jsonPrefix...), k)
			out = append(out, schemaPropertyPath{display: d, jsonPath: j})
			if sub, ok := props[k].(map[string]interface{}); ok {
				out = append(out, collectSectionSchemaProperties(sub, d, j)...)
			}
		}
	}
	if items, ok := schema["items"].(map[string]interface{}); ok {
		d := append(append([]string(nil), displayPrefix...), "[]")
		out = append(out, collectSectionSchemaProperties(items, d, jsonPrefix)...)
	}
	if ap, ok := schema["additionalProperties"].(map[string]interface{}); ok {
		d := append(append([]string(nil), displayPrefix...), "*")
		j := append(append([]string(nil), jsonPrefix...), "*")
		out = append(out, collectSectionSchemaProperties(ap, d, j)...)
	}
	for _, key := range []string{"anyOf", "oneOf"} {
		if branches, ok := schema[key].([]interface{}); ok {
			for _, b := range branches {
				if bm, ok := b.(map[string]interface{}); ok {
					out = append(out, collectSectionSchemaProperties(bm, displayPrefix, jsonPrefix)...)
				}
			}
		}
	}
	return out
}

// checkSectionSchemaProperties verifies that every property in secSchema maps
// to a known JSON field on ServerConfigUpdateRequest (for Koanf-backed
// sections) or ServerConfigUpdateDBRequest (for DB-only sections) and is not
// blocked by dbUnpersistedRequestPaths, unless explicitly classified in
// nonWritableProps. It returns any error messages and records which keys of
// nonWritableProps were matched.
func checkSectionSchemaProperties(
	sec opsettings.Section,
	secSchema map[string]interface{},
	reqType, dbReqType reflect.Type,
	unpersisted map[string]bool,
	nonWritableProps map[string]string,
	seenNonWritableProps map[string]bool,
) []string {
	var errs []string
	props := collectSectionSchemaProperties(secSchema, nil, nil)
	if len(props) == 0 {
		return []string{"section " + sec.Name + " schema yielded no properties; add it to serverConfigNonWritableSections if it is not writable via server-config"}
	}

	isDBOnlySection := len(sec.KoanfPaths) == 0
	isMapSection := len(sec.KoanfPaths) == 1 && sec.KoanfPaths[0] == sec.Name
	targetType := reqType
	targetName := "ServerConfigUpdateRequest"
	if isDBOnlySection {
		targetType = dbReqType
		targetName = "ServerConfigUpdateDBRequest"
	}

	for _, prop := range props {
		propKey := sec.Name + "." + strings.Join(prop.display, ".")
		if reason, skip := nonWritableProps[propKey]; skip {
			if seenNonWritableProps != nil {
				seenNonWritableProps[propKey] = true
			}
			if strings.TrimSpace(reason) == "" {
				errs = append(errs, "serverConfigNonWritableProperties["+propKey+"] must state a reason")
			}
			continue
		}

		var bodyPath []string
		switch {
		case isDBOnlySection || isMapSection:
			bodyPath = append([]string{sec.Name}, prop.jsonPath...)
		default:
			topKey := prop.jsonPath[0]
			kp := sectionKeyKoanfPath(sec.Name, topKey)
			if kp == "" {
				errs = append(errs, "section schema property "+propKey+" has no koanf/DB-only key mapping (cannot be addressed via PUT /api/v1/admin/server-config); map it or classify it in serverConfigNonWritableProperties")
				continue
			}
			bodyPath = append(bodyPathForKoanf(kp), prop.jsonPath[1:]...)
		}

		if !jsonPathKnown(targetType, bodyPath) {
			errs = append(errs, "section schema property "+propKey+" maps to "+strings.Join(bodyPath, ".")+", which has no counterpart field on "+targetName+" (add the field or classify it in serverConfigNonWritableProperties)")
			continue
		}

		if unpersisted[strings.Join(bodyPath, ".")] {
			errs = append(errs, "section schema property "+propKey+" maps to "+strings.Join(bodyPath, ".")+", which is in dbUnpersistedRequestPaths and not writable through DB server-config (wire it or classify it in serverConfigNonWritableProperties)")
		}
	}
	return errs
}

// TestSectionSchemaProperties_HaveServerConfigRequestCounterpart guards against
// adding a property to an operational-settings section schema without wiring
// its counterpart onto ServerConfigUpdateRequest / ServerConfigUpdateDBRequest
// (and V1ServerConfig). Without a typed request field, PUT
// /api/v1/admin/server-config cannot accept the setting even when the section
// schema, validation and live-apply tests all pass (ptone/scion#9773).
func TestSectionSchemaProperties_HaveServerConfigRequestCounterpart(t *testing.T) {
	info := opsettings.SchemaInfo()
	if info == nil {
		t.Fatal("opsettings.SchemaInfo() returned nil")
	}

	unpersisted := map[string]bool{}
	for _, p := range dbUnpersistedRequestPaths {
		unpersisted[strings.Join(p, ".")] = true
	}

	reqType := reflect.TypeOf(ServerConfigUpdateRequest{})
	dbReqType := reflect.TypeOf(ServerConfigUpdateDBRequest{})

	seenNonWritableSections := map[string]bool{}
	seenNonWritableProps := map[string]bool{}

	for _, sec := range opsettings.Registry {
		if reason, skip := serverConfigNonWritableSections[sec.Name]; skip {
			seenNonWritableSections[sec.Name] = true
			if strings.TrimSpace(reason) == "" {
				t.Errorf("serverConfigNonWritableSections[%q] must state a reason", sec.Name)
			}
			continue
		}

		secInfo, ok := info[sec.Name]
		if !ok {
			t.Errorf("section %q missing from opsettings.SchemaInfo()", sec.Name)
			continue
		}
		secSchema, ok := secInfo.Schema.(map[string]interface{})
		if !ok || secSchema == nil {
			t.Errorf("section %q has no object schema in opsettings.SchemaInfo()", sec.Name)
			continue
		}

		for _, msg := range checkSectionSchemaProperties(sec, secSchema, reqType, dbReqType, unpersisted, serverConfigNonWritableProperties, seenNonWritableProps) {
			t.Error(msg)
		}
	}

	for sec := range serverConfigNonWritableSections {
		if !seenNonWritableSections[sec] {
			t.Errorf("stale serverConfigNonWritableSections entry %q: not in opsettings.Registry", sec)
		}
	}
	for prop := range serverConfigNonWritableProperties {
		if !seenNonWritableProps[prop] {
			t.Errorf("stale serverConfigNonWritableProperties entry %q: not present in any writable section schema", prop)
		}
	}
}

// TestCheckSectionSchemaProperties_DetectsMissingCounterpart proves the guard
// catches unmapped properties in DB-only, Koanf-backed, and map sections, and
// honors explicit non-writable classifications.
func TestCheckSectionSchemaProperties_DetectsMissingCounterpart(t *testing.T) {
	reqType := reflect.TypeOf(ServerConfigUpdateRequest{})
	dbReqType := reflect.TypeOf(ServerConfigUpdateDBRequest{})

	// 1. DB-only section (artifacts) with a schema property absent from ArtifactsSettings.
	artifactsSec := opsettings.Section{Name: "artifacts"}
	artifactsSchema := map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"default_retention_days": map[string]interface{}{"type": "integer"},
			"unmapped_artifact_flag": map[string]interface{}{"type": "boolean"},
		},
	}
	errs := checkSectionSchemaProperties(artifactsSec, artifactsSchema, reqType, dbReqType, nil, nil, nil)
	if len(errs) != 1 || !strings.Contains(errs[0], "artifacts.unmapped_artifact_flag") {
		t.Errorf("DB-only unmapped property: got %v, want 1 error naming artifacts.unmapped_artifact_flag", errs)
	}
	// Classifying it explicitly silences the error.
	errs = checkSectionSchemaProperties(artifactsSec, artifactsSchema, reqType, dbReqType, nil, map[string]string{
		"artifacts.unmapped_artifact_flag": "intentionally not writable via server-config",
	}, nil)
	if len(errs) != 0 {
		t.Errorf("classified DB-only property should pass, got %v", errs)
	}

	// 2. Map section (runtimes) with a nested property absent from V1RuntimeConfig.
	runtimesSec := opsettings.Section{Name: "runtimes", KoanfPaths: []string{"runtimes"}}
	runtimesSchema := map[string]interface{}{
		"type": "object",
		"additionalProperties": map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"type":                 map[string]interface{}{"type": "string"},
				"unmapped_runtime_key": map[string]interface{}{"type": "string"},
			},
		},
	}
	errs = checkSectionSchemaProperties(runtimesSec, runtimesSchema, reqType, dbReqType, nil, nil, nil)
	if len(errs) != 1 || !strings.Contains(errs[0], "runtimes.*.unmapped_runtime_key") {
		t.Errorf("map section unmapped property: got %v, want 1 error naming runtimes.*.unmapped_runtime_key", errs)
	}

	// 3. Koanf-backed section (lifecycle) with a property missing a koanf mapping.
	lifecycleSec := opsettings.Section{Name: "lifecycle", KoanfPaths: []string{"server.hub.auto_suspend_stalled"}}
	lifecycleSchema := map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"auto_suspend_stalled":   map[string]interface{}{"type": "boolean"},
			"unmapped_lifecycle_key": map[string]interface{}{"type": "boolean"},
		},
	}
	errs = checkSectionSchemaProperties(lifecycleSec, lifecycleSchema, reqType, dbReqType, nil, nil, nil)
	if len(errs) != 1 || !strings.Contains(errs[0], "lifecycle.unmapped_lifecycle_key") {
		t.Errorf("koanf section unmapped property: got %v, want 1 error naming lifecycle.unmapped_lifecycle_key", errs)
	}
}

func TestServerHubExperiments_NotRoutedToWorkstationFile(t *testing.T) {
	if isWorkstationFileLeaf([]string{"server", "hub", "experiments"}) {
		t.Error("server.hub.experiments must not be routed to settings.yaml by workstation PUT; live experiments are managed through /api/v1/admin/experiments")
	}
	if isWorkstationFileLeaf([]string{"server", "hub", "experiments", "hub.mcp_server"}) {
		t.Error("nested server.hub.experiments.* keys must not be routed to settings.yaml by workstation PUT")
	}
}
