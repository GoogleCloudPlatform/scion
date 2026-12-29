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
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Interactive artifact app manifest and payload limits (ptone/scion#12159).
const (
	AppManifestFilename     = "scion-app.json"
	AppSchemaVersionV1      = 1
	AppActionModeTyped      = "typed"
	MaxAppManifestBytes     = 64 * 1024
	MaxAppPayloadBytes      = 16 * 1024
	MaxAppActions           = 16
	MaxAppFields            = 16
	MaxAppStateFields       = 64
	MaxAppLabelRunes        = 80
	MaxAppStringLength      = 2000
	MaxAppStateStringLength = 120
	MaxAppEnumValues        = 32
	MaxAppEnumValueRunes    = 80
	MinAppIntValue          = -2147483647
	MaxAppIntValue          = 2147483647
)

// App state scopes declared in scion-app.json state.scope (ptone/scion#12473).
const (
	AppStateScopeShared = "shared"
	AppStateScopeViewer = "viewer"
)

// App placement preferences declared in scion-app.json preferredPlacement
// (ptone/scion#12970).
const (
	AppPreferredPlacementInline     = "inline"
	AppPreferredPlacementSidePanel  = "side_panel"
	AppPreferredPlacementFullscreen = "fullscreen"
)

// IsValidAppPreferredPlacement reports whether s is one of the allowlisted
// schemaVersion 1 preferredPlacement values.
func IsValidAppPreferredPlacement(s string) bool {
	switch s {
	case AppPreferredPlacementInline, AppPreferredPlacementSidePanel, AppPreferredPlacementFullscreen:
		return true
	default:
		return false
	}
}

// App action confirmation policies declared in scion-app.json actions[].confirmation
// (ptone/scion#13228).
const (
	AppActionConfirmationDefault = "default"
	AppActionConfirmationNone    = "none"
	AppActionConfirmationAlways  = "always"

	// AppLoadCapabilityActionConfirmation is the POST /app/load capability token
	// advertising client support for per-action confirmation enforcement.
	AppLoadCapabilityActionConfirmation = "action_confirmation_v1"
)

// IsValidAppActionConfirmation reports whether s is one of the allowlisted
// schemaVersion 1 actions[].confirmation values.
func IsValidAppActionConfirmation(s string) bool {
	switch s {
	case AppActionConfirmationDefault, AppActionConfirmationNone, AppActionConfirmationAlways:
		return true
	default:
		return false
	}
}

// AppActionModify is the reserved Hub-owned action name used for trusted-chrome
// in-app modification requests (POST /api/v1/artifacts/{id}/app/modify). It
// cannot be declared in scion-app.json because appIdentifierPattern requires a
// leading ASCII letter.
const AppActionModify = "$scion_modify_app"

// IsReservedAppAction reports whether action is a Hub-owned reserved action
// (prefixed with "$") that cannot be declared in scion-app.json or routed to
// deterministic exec handlers.
func IsReservedAppAction(action string) bool {
	return strings.HasPrefix(action, "$")
}

// ModifyAppActionContract returns the built-in typed schema for reserved
// Hub-owned in-app modification requests.
func ModifyAppActionContract() AppActionContract {
	return AppActionContract{
		Name:         AppActionModify,
		Label:        "Modify app",
		Mode:         AppActionModeTyped,
		Confirmation: AppActionConfirmationAlways,
		Input: map[string]AppFieldSchema{
			"instructions": {
				Kind:      AppFieldKindString,
				MaxLength: MaxAppStringLength,
			},
		},
		Output: map[string]AppFieldSchema{
			"summary": {
				Kind:      AppFieldKindString,
				MaxLength: MaxAppStringLength,
			},
		},
	}
}

var appIdentifierPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)

// AppFieldKind discriminates the four allowed field schema shapes in manifest v1.
type AppFieldKind string

const (
	AppFieldKindString  AppFieldKind = "string"
	AppFieldKindBoolean AppFieldKind = "boolean"
	AppFieldKindInteger AppFieldKind = "integer"
	AppFieldKindEnum    AppFieldKind = "enum"
)

// AppFieldSchema describes a single required flat input or output field.
type AppFieldSchema struct {
	Kind      AppFieldKind `json:"kind"`
	Type      string       `json:"type,omitempty"`
	MaxLength int          `json:"maxLength,omitempty"`
	Minimum   *int64       `json:"minimum,omitempty"`
	Maximum   *int64       `json:"maximum,omitempty"`
	Enum      []string     `json:"enum,omitempty"`
}

// AppActionContract describes one declared action in a validated manifest v1.
type AppActionContract struct {
	Name         string                    `json:"name"`
	Label        string                    `json:"label"`
	Mode         string                    `json:"mode"`
	Confirmation string                    `json:"confirmation,omitempty"`
	Input        map[string]AppFieldSchema `json:"input"`
	Output       map[string]AppFieldSchema `json:"output"`
}

// EffectiveConfirmation returns the normalized policy for runtime enforcement.
// Empty string and "default" map to "default"; any unrecognized non-empty value
// fails closed to "always".
func (a AppActionContract) EffectiveConfirmation() string {
	switch a.Confirmation {
	case "", AppActionConfirmationDefault:
		return AppActionConfirmationDefault
	case AppActionConfirmationNone:
		return AppActionConfirmationNone
	default:
		return AppActionConfirmationAlways
	}
}

// AppStateContract describes an optional Hub-managed state snapshot schema
// declared in scion-app.json (ptone/scion#12473).
type AppStateContract struct {
	Scope  string                    `json:"scope"`
	Fields map[string]AppFieldSchema `json:"fields"`
}

// AppManifestContract is the normalized, validated v1 manifest stored on
// artifact_app_versions.contract_json.
type AppManifestContract struct {
	SchemaVersion      int                 `json:"schemaVersion"`
	Entry              string              `json:"entry"`
	PreferredPlacement string              `json:"preferredPlacement,omitempty"`
	State              *AppStateContract   `json:"state,omitempty"`
	Actions            []AppActionContract `json:"actions"`
}

// ActionByName returns the declared action matching name, if present.
func (c *AppManifestContract) ActionByName(name string) (AppActionContract, bool) {
	if c == nil {
		return AppActionContract{}, false
	}
	for _, a := range c.Actions {
		if a.Name == name {
			return a, true
		}
	}
	return AppActionContract{}, false
}

// RequiresActionConfirmationCapability reports whether any declared action
// specifies a non-default confirmation policy ("none" or "always") and therefore
// requires an aware client advertising AppLoadCapabilityActionConfirmation on load.
func (c *AppManifestContract) RequiresActionConfirmationCapability() bool {
	if c == nil {
		return false
	}
	for _, a := range c.Actions {
		if a.EffectiveConfirmation() != AppActionConfirmationDefault {
			return true
		}
	}
	return false
}

// ErrInvalidAppManifest is returned when scion-app.json fails v1 validation.
var ErrInvalidAppManifest = errors.New("invalid app manifest")

// ErrInvalidAppPayload is returned when an action input or output payload fails
// contract validation.
var ErrInvalidAppPayload = errors.New("invalid app payload")

// ErrAppPayloadTooLarge is returned when an encoded input or output payload
// exceeds MaxAppPayloadBytes.
var ErrAppPayloadTooLarge = errors.New("app payload exceeds size limit")

// ParseAndValidateAppManifest validates raw scion-app.json bytes against
// manifest v1 rules and expectedEntry (the uploaded HTML entry path). It
// returns the normalized contract, the SHA-256 hex digest of the original
// raw bytes, and the canonical JSON encoding of the contract.
func ParseAndValidateAppManifest(raw []byte, expectedEntry string) (*AppManifestContract, string, string, error) {
	if len(raw) == 0 {
		return nil, "", "", fmt.Errorf("%w: manifest is empty", ErrInvalidAppManifest)
	}
	if len(raw) > MaxAppManifestBytes {
		return nil, "", "", fmt.Errorf("%w: manifest exceeds %d bytes", ErrInvalidAppManifest, MaxAppManifestBytes)
	}
	if !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
		return nil, "", "", fmt.Errorf("%w: manifest must be valid UTF-8 without NUL bytes", ErrInvalidAppManifest)
	}

	root, err := decodeStrictJSONObject(raw)
	if err != nil {
		return nil, "", "", fmt.Errorf("%w: %v", ErrInvalidAppManifest, err)
	}

	// Reject unknown root members.
	for k := range root {
		switch k {
		case "schemaVersion", "entry", "preferredPlacement", "state", "actions":
		default:
			return nil, "", "", fmt.Errorf("%w: unknown root member %q", ErrInvalidAppManifest, k)
		}
	}

	svRaw, ok := root["schemaVersion"]
	if !ok {
		return nil, "", "", fmt.Errorf("%w: schemaVersion is required", ErrInvalidAppManifest)
	}
	sv, err := strictJSONInt64(svRaw)
	if err != nil || sv != AppSchemaVersionV1 {
		return nil, "", "", fmt.Errorf("%w: schemaVersion must be %d", ErrInvalidAppManifest, AppSchemaVersionV1)
	}

	entryRaw, ok := root["entry"]
	if !ok {
		return nil, "", "", fmt.Errorf("%w: entry is required", ErrInvalidAppManifest)
	}
	entry, ok := entryRaw.(string)
	if !ok || entry == "" {
		return nil, "", "", fmt.Errorf("%w: entry must be a nonempty string", ErrInvalidAppManifest)
	}
	if expectedEntry == "" || entry != expectedEntry {
		return nil, "", "", fmt.Errorf("%w: entry %q must match uploaded HTML entry %q", ErrInvalidAppManifest, entry, expectedEntry)
	}

	actionsRaw, ok := root["actions"]
	if !ok {
		return nil, "", "", fmt.Errorf("%w: actions is required", ErrInvalidAppManifest)
	}
	actionsSlice, ok := actionsRaw.([]any)
	if !ok {
		return nil, "", "", fmt.Errorf("%w: actions must be an array", ErrInvalidAppManifest)
	}
	if len(actionsSlice) < 1 || len(actionsSlice) > MaxAppActions {
		return nil, "", "", fmt.Errorf("%w: actions must contain between 1 and %d entries", ErrInvalidAppManifest, MaxAppActions)
	}

	seenActions := make(map[string]struct{}, len(actionsSlice))
	actions := make([]AppActionContract, 0, len(actionsSlice))
	for i, item := range actionsSlice {
		actObj, ok := item.(map[string]any)
		if !ok {
			return nil, "", "", fmt.Errorf("%w: actions[%d] must be an object", ErrInvalidAppManifest, i)
		}
		act, err := validateManifestAction(actObj, i)
		if err != nil {
			return nil, "", "", err
		}
		if _, dup := seenActions[act.Name]; dup {
			return nil, "", "", fmt.Errorf("%w: duplicate action name %q", ErrInvalidAppManifest, act.Name)
		}
		seenActions[act.Name] = struct{}{}
		actions = append(actions, act)
	}

	var preferredPlacement string
	if ppRaw, hasPP := root["preferredPlacement"]; hasPP {
		pp, ok := ppRaw.(string)
		if !ok || !IsValidAppPreferredPlacement(pp) {
			return nil, "", "", fmt.Errorf("%w: preferredPlacement must be %q, %q, or %q",
				ErrInvalidAppManifest, AppPreferredPlacementInline, AppPreferredPlacementSidePanel, AppPreferredPlacementFullscreen)
		}
		preferredPlacement = pp
	}

	var stateContract *AppStateContract
	if stateRaw, hasState := root["state"]; hasState {
		stateObj, ok := stateRaw.(map[string]any)
		if !ok {
			return nil, "", "", fmt.Errorf("%w: state must be an object", ErrInvalidAppManifest)
		}
		sc, err := validateManifestState(stateObj)
		if err != nil {
			return nil, "", "", err
		}
		stateContract = sc
	}

	contract := &AppManifestContract{
		SchemaVersion:      AppSchemaVersionV1,
		Entry:              entry,
		PreferredPlacement: preferredPlacement,
		State:              stateContract,
		Actions:            actions,
	}
	contractBytes, err := json.Marshal(contract)
	if err != nil {
		return nil, "", "", fmt.Errorf("encode contract: %w", err)
	}
	sum := sha256.Sum256(raw)
	return contract, hex.EncodeToString(sum[:]), string(contractBytes), nil
}

func validateManifestAction(obj map[string]any, idx int) (AppActionContract, error) {
	for k := range obj {
		switch k {
		case "name", "label", "mode", "confirmation", "input", "output":
		default:
			return AppActionContract{}, fmt.Errorf("%w: actions[%d] has unknown member %q", ErrInvalidAppManifest, idx, k)
		}
	}
	name, ok := obj["name"].(string)
	if !ok || !appIdentifierPattern.MatchString(name) {
		return AppActionContract{}, fmt.Errorf("%w: actions[%d].name must match %s", ErrInvalidAppManifest, idx, appIdentifierPattern.String())
	}
	label, ok := obj["label"].(string)
	if !ok || !isValidPlainLabel(label, MaxAppLabelRunes) {
		return AppActionContract{}, fmt.Errorf("%w: actions[%d].label must be a nonempty plain string of at most %d scalars", ErrInvalidAppManifest, idx, MaxAppLabelRunes)
	}
	mode, ok := obj["mode"].(string)
	if !ok || mode != AppActionModeTyped {
		return AppActionContract{}, fmt.Errorf("%w: actions[%d].mode must be %q", ErrInvalidAppManifest, idx, AppActionModeTyped)
	}
	var confirmation string
	if confRaw, hasConf := obj["confirmation"]; hasConf {
		conf, ok := confRaw.(string)
		if !ok || !IsValidAppActionConfirmation(conf) {
			return AppActionContract{}, fmt.Errorf("%w: actions[%d].confirmation must be %q, %q, or %q",
				ErrInvalidAppManifest, idx, AppActionConfirmationDefault, AppActionConfirmationNone, AppActionConfirmationAlways)
		}
		confirmation = conf
	}
	inputObj, ok := obj["input"].(map[string]any)
	if !ok {
		return AppActionContract{}, fmt.Errorf("%w: actions[%d].input must be an object", ErrInvalidAppManifest, idx)
	}
	inputFields, err := validateManifestFieldMap(inputObj, fmt.Sprintf("actions[%d].input", idx), 0)
	if err != nil {
		return AppActionContract{}, err
	}
	outputObj, ok := obj["output"].(map[string]any)
	if !ok {
		return AppActionContract{}, fmt.Errorf("%w: actions[%d].output must be an object", ErrInvalidAppManifest, idx)
	}
	outputFields, err := validateManifestFieldMap(outputObj, fmt.Sprintf("actions[%d].output", idx), 1)
	if err != nil {
		return AppActionContract{}, err
	}
	return AppActionContract{
		Name:         name,
		Label:        label,
		Mode:         mode,
		Confirmation: confirmation,
		Input:        inputFields,
		Output:       outputFields,
	}, nil
}

func validateManifestState(obj map[string]any) (*AppStateContract, error) {
	for k := range obj {
		switch k {
		case "scope", "fields":
		default:
			return nil, fmt.Errorf("%w: state has unknown member %q", ErrInvalidAppManifest, k)
		}
	}
	scope, ok := obj["scope"].(string)
	if !ok || (scope != AppStateScopeShared && scope != AppStateScopeViewer) {
		return nil, fmt.Errorf("%w: state.scope must be %q or %q", ErrInvalidAppManifest, AppStateScopeShared, AppStateScopeViewer)
	}
	fieldsObj, ok := obj["fields"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%w: state.fields must be an object", ErrInvalidAppManifest)
	}
	fields, err := validateManifestFieldMapWithLimits(fieldsObj, "state.fields", 1, MaxAppStateFields, MaxAppStateStringLength)
	if err != nil {
		return nil, err
	}
	return &AppStateContract{
		Scope:  scope,
		Fields: fields,
	}, nil
}

func validateManifestFieldMap(obj map[string]any, loc string, minFields int) (map[string]AppFieldSchema, error) {
	return validateManifestFieldMapWithLimits(obj, loc, minFields, MaxAppFields, MaxAppStringLength)
}

func validateManifestFieldMapWithLimits(obj map[string]any, loc string, minFields, maxFields, maxStringLen int) (map[string]AppFieldSchema, error) {
	if len(obj) < minFields || len(obj) > maxFields {
		return nil, fmt.Errorf("%w: %s must contain between %d and %d fields", ErrInvalidAppManifest, loc, minFields, maxFields)
	}
	out := make(map[string]AppFieldSchema, len(obj))
	for k, v := range obj {
		if !appIdentifierPattern.MatchString(k) {
			return nil, fmt.Errorf("%w: %s.%s key must match %s", ErrInvalidAppManifest, loc, k, appIdentifierPattern.String())
		}
		fieldObj, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: %s.%s must be an object", ErrInvalidAppManifest, loc, k)
		}
		schema, err := validateManifestFieldSchemaWithMaxString(fieldObj, fmt.Sprintf("%s.%s", loc, k), maxStringLen)
		if err != nil {
			return nil, err
		}
		out[k] = schema
	}
	return out, nil
}

func validateManifestFieldSchemaWithMaxString(obj map[string]any, loc string, maxStringLen int) (AppFieldSchema, error) {
	_, hasType := obj["type"]
	_, hasEnum := obj["enum"]
	if hasType && hasEnum {
		return AppFieldSchema{}, fmt.Errorf("%w: %s cannot specify both type and enum", ErrInvalidAppManifest, loc)
	}
	if !hasType && !hasEnum {
		return AppFieldSchema{}, fmt.Errorf("%w: %s must specify either type or enum", ErrInvalidAppManifest, loc)
	}

	if hasEnum {
		for k := range obj {
			if k != "enum" {
				return AppFieldSchema{}, fmt.Errorf("%w: %s enum field has unknown member %q", ErrInvalidAppManifest, loc, k)
			}
		}
		arr, ok := obj["enum"].([]any)
		if !ok || len(arr) < 1 || len(arr) > MaxAppEnumValues {
			return AppFieldSchema{}, fmt.Errorf("%w: %s.enum must be an array of 1..%d strings", ErrInvalidAppManifest, loc, MaxAppEnumValues)
		}
		seen := make(map[string]struct{}, len(arr))
		vals := make([]string, 0, len(arr))
		for i, rawVal := range arr {
			s, ok := rawVal.(string)
			if !ok || !isValidPlainLabel(s, MaxAppEnumValueRunes) {
				return AppFieldSchema{}, fmt.Errorf("%w: %s.enum[%d] must be a nonempty plain string of at most %d scalars", ErrInvalidAppManifest, loc, i, MaxAppEnumValueRunes)
			}
			if _, dup := seen[s]; dup {
				return AppFieldSchema{}, fmt.Errorf("%w: %s.enum has duplicate value %q", ErrInvalidAppManifest, loc, s)
			}
			seen[s] = struct{}{}
			vals = append(vals, s)
		}
		return AppFieldSchema{Kind: AppFieldKindEnum, Enum: vals}, nil
	}

	typeName, ok := obj["type"].(string)
	if !ok {
		return AppFieldSchema{}, fmt.Errorf("%w: %s.type must be a string", ErrInvalidAppManifest, loc)
	}
	switch typeName {
	case "string":
		for k := range obj {
			if k != "type" && k != "maxLength" {
				return AppFieldSchema{}, fmt.Errorf("%w: %s string field has unknown member %q", ErrInvalidAppManifest, loc, k)
			}
		}
		mlRaw, ok := obj["maxLength"]
		if !ok {
			return AppFieldSchema{}, fmt.Errorf("%w: %s.maxLength is required for string fields", ErrInvalidAppManifest, loc)
		}
		ml, err := strictJSONInt64(mlRaw)
		if err != nil || ml < 1 || ml > int64(maxStringLen) {
			return AppFieldSchema{}, fmt.Errorf("%w: %s.maxLength must be an integer in 1..%d", ErrInvalidAppManifest, loc, maxStringLen)
		}
		return AppFieldSchema{Kind: AppFieldKindString, Type: "string", MaxLength: int(ml)}, nil

	case "boolean":
		for k := range obj {
			if k != "type" {
				return AppFieldSchema{}, fmt.Errorf("%w: %s boolean field has unknown member %q", ErrInvalidAppManifest, loc, k)
			}
		}
		return AppFieldSchema{Kind: AppFieldKindBoolean, Type: "boolean"}, nil

	case "integer":
		for k := range obj {
			if k != "type" && k != "minimum" && k != "maximum" {
				return AppFieldSchema{}, fmt.Errorf("%w: %s integer field has unknown member %q", ErrInvalidAppManifest, loc, k)
			}
		}
		minRaw, ok := obj["minimum"]
		if !ok {
			return AppFieldSchema{}, fmt.Errorf("%w: %s.minimum is required for integer fields", ErrInvalidAppManifest, loc)
		}
		maxRaw, ok := obj["maximum"]
		if !ok {
			return AppFieldSchema{}, fmt.Errorf("%w: %s.maximum is required for integer fields", ErrInvalidAppManifest, loc)
		}
		minVal, err := strictJSONInt64(minRaw)
		if err != nil || minVal < MinAppIntValue || minVal > MaxAppIntValue {
			return AppFieldSchema{}, fmt.Errorf("%w: %s.minimum must be an integer in %d..%d", ErrInvalidAppManifest, loc, MinAppIntValue, MaxAppIntValue)
		}
		maxVal, err := strictJSONInt64(maxRaw)
		if err != nil || maxVal < MinAppIntValue || maxVal > MaxAppIntValue {
			return AppFieldSchema{}, fmt.Errorf("%w: %s.maximum must be an integer in %d..%d", ErrInvalidAppManifest, loc, MinAppIntValue, MaxAppIntValue)
		}
		if minVal > maxVal {
			return AppFieldSchema{}, fmt.Errorf("%w: %s.minimum (%d) exceeds maximum (%d)", ErrInvalidAppManifest, loc, minVal, maxVal)
		}
		return AppFieldSchema{
			Kind:    AppFieldKindInteger,
			Type:    "integer",
			Minimum: &minVal,
			Maximum: &maxVal,
		}, nil

	default:
		return AppFieldSchema{}, fmt.Errorf("%w: %s.type %q is not supported", ErrInvalidAppManifest, loc, typeName)
	}
}

// ValidateAppPayload validates raw JSON payload bytes against schema (either an
// action's input or output field map), enforcing MaxAppPayloadBytes, duplicate
// key rejection, exact required flat fields, and type/range rules. It returns
// the canonical sorted-key JSON string and the validated map.
func ValidateAppPayload(raw []byte, schema map[string]AppFieldSchema) (string, map[string]any, error) {
	if len(raw) == 0 {
		return "", nil, fmt.Errorf("%w: payload is empty", ErrInvalidAppPayload)
	}
	if len(raw) > MaxAppPayloadBytes {
		return "", nil, fmt.Errorf("%w: payload exceeds %d bytes", ErrAppPayloadTooLarge, MaxAppPayloadBytes)
	}
	if !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
		return "", nil, fmt.Errorf("%w: payload must be valid UTF-8 without NUL bytes", ErrInvalidAppPayload)
	}
	obj, err := decodeStrictJSONObject(raw)
	if err != nil {
		return "", nil, fmt.Errorf("%w: %v", ErrInvalidAppPayload, err)
	}
	return ValidateAppPayloadMap(obj, schema)
}

// ValidateAppPayloadMap validates an already-parsed flat map (from a strict
// decoder) against schema and returns its deterministic sorted-key JSON.
func ValidateAppPayloadMap(obj map[string]any, schema map[string]AppFieldSchema) (string, map[string]any, error) {
	if obj == nil {
		return "", nil, fmt.Errorf("%w: payload must be an object", ErrInvalidAppPayload)
	}
	if schema == nil {
		return "", nil, fmt.Errorf("%w: schema is missing", ErrInvalidAppPayload)
	}
	for k := range obj {
		if _, ok := schema[k]; !ok {
			return "", nil, fmt.Errorf("%w: unknown field %q", ErrInvalidAppPayload, k)
		}
	}
	validated := make(map[string]any, len(schema))
	for k, field := range schema {
		v, ok := obj[k]
		if !ok || v == nil {
			return "", nil, fmt.Errorf("%w: missing required field %q", ErrInvalidAppPayload, k)
		}
		switch field.Kind {
		case AppFieldKindString:
			s, ok := v.(string)
			if !ok {
				return "", nil, fmt.Errorf("%w: field %q must be a string", ErrInvalidAppPayload, k)
			}
			if !utf8.ValidString(s) || strings.IndexByte(s, 0) >= 0 {
				return "", nil, fmt.Errorf("%w: field %q must be valid UTF-8 without NUL bytes", ErrInvalidAppPayload, k)
			}
			if utf8.RuneCountInString(s) > field.MaxLength {
				return "", nil, fmt.Errorf("%w: field %q exceeds maxLength %d", ErrInvalidAppPayload, k, field.MaxLength)
			}
			validated[k] = s

		case AppFieldKindBoolean:
			b, ok := v.(bool)
			if !ok {
				return "", nil, fmt.Errorf("%w: field %q must be a boolean", ErrInvalidAppPayload, k)
			}
			validated[k] = b

		case AppFieldKindInteger:
			n, err := strictJSONInt64(v)
			if err != nil {
				return "", nil, fmt.Errorf("%w: field %q must be an integer", ErrInvalidAppPayload, k)
			}
			if field.Minimum != nil && n < *field.Minimum {
				return "", nil, fmt.Errorf("%w: field %q is below minimum %d", ErrInvalidAppPayload, k, *field.Minimum)
			}
			if field.Maximum != nil && n > *field.Maximum {
				return "", nil, fmt.Errorf("%w: field %q exceeds maximum %d", ErrInvalidAppPayload, k, *field.Maximum)
			}
			validated[k] = n

		case AppFieldKindEnum:
			s, ok := v.(string)
			if !ok {
				return "", nil, fmt.Errorf("%w: field %q must be a string", ErrInvalidAppPayload, k)
			}
			matched := false
			for _, allowed := range field.Enum {
				if s == allowed {
					matched = true
					break
				}
			}
			if !matched {
				return "", nil, fmt.Errorf("%w: field %q value %q is not in enum", ErrInvalidAppPayload, k, s)
			}
			validated[k] = s

		default:
			return "", nil, fmt.Errorf("%w: unsupported schema kind %q for field %q", ErrInvalidAppPayload, field.Kind, k)
		}
	}

	canonical, err := marshalCanonicalFlatMap(validated)
	if err != nil {
		return "", nil, fmt.Errorf("encode canonical payload: %w", err)
	}
	if len(canonical) > MaxAppPayloadBytes {
		return "", nil, fmt.Errorf("%w: canonical payload exceeds %d bytes", ErrAppPayloadTooLarge, MaxAppPayloadBytes)
	}
	return canonical, validated, nil
}

// ValidateAppStatePayload validates raw JSON state snapshot bytes against a
// declared state.fields schema. In addition to ValidateAppPayload rules, it
// enforces SEC-12473-1: string values must be <= field.MaxLength (capped at
// MaxAppStateStringLength = 120) and must contain no Unicode control (\p{Cc})
// or format/BiDi (\p{Cf}) runes.
func ValidateAppStatePayload(raw []byte, schema map[string]AppFieldSchema) (string, map[string]any, error) {
	if len(raw) == 0 {
		return "", nil, fmt.Errorf("%w: state payload is empty", ErrInvalidAppPayload)
	}
	if len(raw) > MaxAppPayloadBytes {
		return "", nil, fmt.Errorf("%w: state payload exceeds %d bytes", ErrAppPayloadTooLarge, MaxAppPayloadBytes)
	}
	if !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
		return "", nil, fmt.Errorf("%w: state payload must be valid UTF-8 without NUL bytes", ErrInvalidAppPayload)
	}
	obj, err := decodeStrictJSONObject(raw)
	if err != nil {
		return "", nil, fmt.Errorf("%w: %v", ErrInvalidAppPayload, err)
	}
	return ValidateAppStatePayloadMap(obj, schema)
}

// ValidateAppStatePayloadMap validates an already-parsed flat state map
// against a declared state.fields schema, enforcing SEC-12473-1 control/format
// rune rejection on string fields and returning canonical sorted-key JSON.
func ValidateAppStatePayloadMap(obj map[string]any, schema map[string]AppFieldSchema) (string, map[string]any, error) {
	if len(schema) == 0 {
		return "", nil, fmt.Errorf("%w: state schema has no fields", ErrInvalidAppPayload)
	}
	for k := range obj {
		if _, ok := schema[k]; !ok {
			return "", nil, fmt.Errorf("%w: unknown state field %q", ErrInvalidAppPayload, k)
		}
	}
	validated := make(map[string]any, len(schema))
	for k, field := range schema {
		v, ok := obj[k]
		if !ok || v == nil {
			return "", nil, fmt.Errorf("%w: missing required state field %q", ErrInvalidAppPayload, k)
		}
		switch field.Kind {
		case AppFieldKindString:
			s, ok := v.(string)
			if !ok {
				return "", nil, fmt.Errorf("%w: state field %q must be a string", ErrInvalidAppPayload, k)
			}
			maxLen := field.MaxLength
			if maxLen <= 0 || maxLen > MaxAppStateStringLength {
				maxLen = MaxAppStateStringLength
			}
			if !isValidStateString(s, maxLen) {
				return "", nil, fmt.Errorf("%w: state field %q must be valid plain UTF-8 of at most %d scalars with no control or format characters", ErrInvalidAppPayload, k, maxLen)
			}
			validated[k] = s

		case AppFieldKindBoolean:
			b, ok := v.(bool)
			if !ok {
				return "", nil, fmt.Errorf("%w: state field %q must be a boolean", ErrInvalidAppPayload, k)
			}
			validated[k] = b

		case AppFieldKindInteger:
			n, err := strictJSONInt64(v)
			if err != nil {
				return "", nil, fmt.Errorf("%w: state field %q must be an integer", ErrInvalidAppPayload, k)
			}
			if field.Minimum != nil && n < *field.Minimum {
				return "", nil, fmt.Errorf("%w: state field %q is below minimum %d", ErrInvalidAppPayload, k, *field.Minimum)
			}
			if field.Maximum != nil && n > *field.Maximum {
				return "", nil, fmt.Errorf("%w: state field %q exceeds maximum %d", ErrInvalidAppPayload, k, *field.Maximum)
			}
			validated[k] = n

		case AppFieldKindEnum:
			s, ok := v.(string)
			if !ok {
				return "", nil, fmt.Errorf("%w: state field %q must be a string", ErrInvalidAppPayload, k)
			}
			matched := false
			for _, allowed := range field.Enum {
				if s == allowed {
					matched = true
					break
				}
			}
			if !matched {
				return "", nil, fmt.Errorf("%w: state field %q value %q is not in enum", ErrInvalidAppPayload, k, s)
			}
			validated[k] = s

		default:
			return "", nil, fmt.Errorf("%w: unsupported schema kind %q for state field %q", ErrInvalidAppPayload, field.Kind, k)
		}
	}

	canonical, err := marshalCanonicalFlatMap(validated)
	if err != nil {
		return "", nil, fmt.Errorf("encode canonical state payload: %w", err)
	}
	if len(canonical) > MaxAppPayloadBytes {
		return "", nil, fmt.Errorf("%w: canonical state payload exceeds %d bytes", ErrAppPayloadTooLarge, MaxAppPayloadBytes)
	}
	return canonical, validated, nil
}

func isValidStateString(s string, maxRunes int) bool {
	if !utf8.ValidString(s) || strings.IndexByte(s, 0) >= 0 {
		return false
	}
	count := 0
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return false
		}
		count++
		if count > maxRunes {
			return false
		}
	}
	return true
}

// ComputeAppIntentDigest computes the deterministic SHA-256 hex digest of an
// invocation intent covering versionID, targetAgentID, manifestDigest, action,
// and canonicalInputJSON (excluding binding and mountId).
func ComputeAppIntentDigest(versionID, targetAgentID, manifestDigest, action, canonicalInputJSON string) string {
	type intentPayload struct {
		Action         string          `json:"action"`
		Input          json.RawMessage `json:"input"`
		ManifestDigest string          `json:"manifest_digest"`
		TargetAgentID  string          `json:"target_agent_id"`
		VersionID      string          `json:"version_id"`
	}
	b, _ := json.Marshal(intentPayload{
		Action:         action,
		Input:          json.RawMessage(canonicalInputJSON),
		ManifestDigest: manifestDigest,
		TargetAgentID:  targetAgentID,
		VersionID:      versionID,
	})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ComputeAppResponseDigest computes a deterministic SHA-256 hex digest of a
// terminal agent response (canonicalResultJSON or errorCode, plus optional
// canonicalStateJSON per SEC-12473-3).
func ComputeAppResponseDigest(canonicalResultJSON, errorCode, canonicalStateJSON string) string {
	type responsePayload struct {
		Error  string          `json:"error,omitempty"`
		Result json.RawMessage `json:"result,omitempty"`
		State  json.RawMessage `json:"state,omitempty"`
	}
	p := responsePayload{Error: errorCode}
	if canonicalResultJSON != "" {
		p.Result = json.RawMessage(canonicalResultJSON)
	}
	if canonicalStateJSON != "" {
		p.State = json.RawMessage(canonicalStateJSON)
	}
	b, _ := json.Marshal(p)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func isValidPlainLabel(s string, maxRunes int) bool {
	if strings.TrimSpace(s) == "" || !utf8.ValidString(s) {
		return false
	}
	count := 0
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return false
		}
		count++
		if count > maxRunes {
			return false
		}
	}
	return count > 0
}

func strictJSONInt64(v any) (int64, error) {
	switch n := v.(type) {
	case json.Number:
		s := string(n)
		if strings.ContainsAny(s, ".eE") {
			return 0, fmt.Errorf("non-integer number %q", s)
		}
		return strconv.ParseInt(s, 10, 64)
	case int64:
		return n, nil
	case int:
		return int64(n), nil
	default:
		return 0, fmt.Errorf("expected integer, got %T", v)
	}
}

func marshalCanonicalFlatMap(m map[string]any) (string, error) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		kb, err := json.Marshal(k)
		if err != nil {
			return "", err
		}
		vb, err := json.Marshal(m[k])
		if err != nil {
			return "", err
		}
		buf.Write(kb)
		buf.WriteByte(':')
		buf.Write(vb)
	}
	buf.WriteByte('}')
	return buf.String(), nil
}

// decodeStrictJSONObject parses a single JSON object rejecting duplicate keys
// at any nesting depth and rejecting trailing data.
func decodeStrictJSONObject(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	val, err := decodeStrictJSONValue(dec, 0)
	if err != nil {
		return nil, err
	}
	// Ensure no trailing tokens.
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected trailing JSON data")
	}
	obj, ok := val.(map[string]any)
	if !ok {
		return nil, errors.New("expected JSON object")
	}
	return obj, nil
}

const maxStrictJSONDepth = 16

func decodeStrictJSONValue(dec *json.Decoder, depth int) (any, error) {
	if depth > maxStrictJSONDepth {
		return nil, errors.New("JSON nesting depth exceeded")
	}
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	delim, isDelim := tok.(json.Delim)
	if !isDelim {
		return tok, nil
	}
	switch delim {
	case '{':
		obj := make(map[string]any)
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			key, ok := keyTok.(string)
			if !ok {
				return nil, errors.New("expected string key in object")
			}
			if _, exists := obj[key]; exists {
				return nil, fmt.Errorf("duplicate JSON key %q", key)
			}
			val, err := decodeStrictJSONValue(dec, depth+1)
			if err != nil {
				return nil, err
			}
			obj[key] = val
		}
		endTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if endTok != json.Delim('}') {
			return nil, errors.New("expected closing '}'")
		}
		return obj, nil
	case '[':
		arr := make([]any, 0)
		for dec.More() {
			val, err := decodeStrictJSONValue(dec, depth+1)
			if err != nil {
				return nil, err
			}
			arr = append(arr, val)
		}
		endTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if endTok != json.Delim(']') {
			return nil, errors.New("expected closing ']'")
		}
		return arr, nil
	default:
		return nil, fmt.Errorf("unexpected delimiter %q", delim)
	}
}
