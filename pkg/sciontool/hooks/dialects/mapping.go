/*
Copyright 2026 The Scion Authors.
*/

package dialects

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks"
	"gopkg.in/yaml.v3"
)

// MappingDialectSpec defines a data-driven dialect loaded from a YAML file.
// It maps harness-specific event names to normalized Scion event names and
// optionally extracts fields from the event payload using dotted paths.
type MappingDialectSpec struct {
	Dialect         string                            `yaml:"dialect"`
	EventNameField  string                            `yaml:"event_name_field"`
	EventNameFields []string                          `yaml:"event_name_fields"`
	Mappings        map[string]MappingEntrySpec       `yaml:"mappings"`
	Responses       map[string]map[string]interface{} `yaml:"responses,omitempty"`
}

// MappingEntrySpec defines how a single harness event maps to a normalized event.
type MappingEntrySpec struct {
	Event  string            `yaml:"event"`
	Fields map[string]string `yaml:"fields,omitempty"`
	// SkipWhen discards the event (normalized name hooks.EventIgnored)
	// when any of its conditions holds on the payload.
	SkipWhen []MappingConditionSpec `yaml:"skip_when,omitempty"`
	// Uncounted marks the event as one that model-call accounting does
	// not count (hooks.EventData.Uncounted).
	Uncounted bool `yaml:"uncounted,omitempty"`
	// Failed marks the event as an explicit failure (hooks.EventData.Failed),
	// even when the payload has an empty error string and no success field
	// (for example a PostToolUseFailure event).
	Failed bool `yaml:"failed,omitempty"`
	// InputTokensInclusive indicates that the harness's input_tokens field
	// includes cache read and cache write tokens. When true, Parse converts
	// EventData.InputTokens to canonical exclusive uncached input by
	// subtracting CachedTokens and CacheWriteTokens (clamped at 0) and marks
	// EventData.InputTokensDerived.
	InputTokensInclusive bool `yaml:"input_tokens_inclusive,omitempty"`
}

// MappingConditionSpec is a test on one payload field, named by a dotted
// path as in Fields. Exactly one of Equals and NotEquals is set (checked
// by LoadMappingDialect). A field that is missing or not a string reads as
// "".
type MappingConditionSpec struct {
	Field     string  `yaml:"field"`
	Equals    *string `yaml:"equals,omitempty"`
	NotEquals *string `yaml:"not_equals,omitempty"`
}

// holds reports whether the condition is true for data.
func (c MappingConditionSpec) holds(data map[string]interface{}) bool {
	value := resolveFieldPath(data, c.Field)
	switch {
	case c.Equals != nil:
		return value == *c.Equals
	case c.NotEquals != nil:
		return value != *c.NotEquals
	}
	return false
}

// skips reports whether any SkipWhen condition holds for data.
func (m MappingEntrySpec) skips(data map[string]interface{}) bool {
	for _, c := range m.SkipWhen {
		if c.holds(data) {
			return true
		}
	}
	return false
}

// MappingDialect implements hooks.Dialect using a data-driven spec loaded from YAML.
type MappingDialect struct {
	spec MappingDialectSpec
}

// NewMappingDialect creates a MappingDialect from a parsed spec.
func NewMappingDialect(spec MappingDialectSpec) *MappingDialect {
	return &MappingDialect{spec: spec}
}

// Name returns the dialect name as declared in the spec.
func (d *MappingDialect) Name() string {
	return d.spec.Dialect
}

// Response returns the response object declared for the given raw event name,
// or nil if no response is declared for that event.
func (d *MappingDialect) Response(rawEventName string) map[string]interface{} {
	if d.spec.Responses == nil {
		return nil
	}
	return d.spec.Responses[rawEventName]
}

// EventName extracts the raw event name from the incoming data map.
func (d *MappingDialect) EventName(data map[string]interface{}) string {
	return d.eventName(data)
}

// Parse converts a harness event payload into a normalized Event using the
// mapping spec. Common fields (prompt, tool_name, message, etc.) are always
// extracted from top-level data. Custom field paths from the mapping entry
// override those defaults.
func (d *MappingDialect) Parse(data map[string]interface{}) (*hooks.Event, error) {
	rawName := d.eventName(data)
	if rawName == "" {
		return nil, fmt.Errorf("event name field(s) %v missing or empty in input data", d.eventNameFields())
	}

	normalizedName := rawName
	var entry *MappingEntrySpec
	if m, ok := d.spec.Mappings[rawName]; ok {
		normalizedName = m.Event
		entry = &m
		if m.skips(data) {
			normalizedName = hooks.EventIgnored
		}
	}

	event := &hooks.Event{
		Name:    normalizedName,
		RawName: rawName,
		Dialect: d.spec.Dialect,
		Data: hooks.EventData{
			Prompt:     getString(data, "prompt"),
			ToolName:   getString(data, "tool_name"),
			ToolCallID: getString(data, "tool_call_id"),
			Message:    getString(data, "message"),
			Reason:     getString(data, "reason"),
			Source:     getString(data, "source"),
			SessionID:  getString(data, "session_id"),
			Raw:        data,
		},
	}

	// Extract tool input/output if available as strings
	if val, ok := data["tool_input"]; ok {
		if str, ok := val.(string); ok {
			event.Data.ToolInput = str
		}
	}
	if val, ok := data["tool_output"]; ok {
		if str, ok := val.(string); ok {
			event.Data.ToolOutput = str
		}
	}

	// Extract status fields
	if val, ok := data["success"]; ok {
		if b, ok := val.(bool); ok {
			event.Data.Success = b
			event.Data.Failed = !b
		}
	}
	if val, ok := data["error"]; ok {
		if str, ok := val.(string); ok {
			event.Data.Error = str
		}
	}

	// Apply custom field paths from the mapping entry, overriding defaults.
	if entry != nil {
		event.Data.Uncounted = entry.Uncounted
		for field, path := range entry.Fields {
			applyFieldPath(data, field, path, &event.Data)
		}
		if entry.Failed {
			event.Data.Failed = true
			event.Data.Success = false
		}
	}

	// Run common token and file path extraction (shared with all dialects).
	extractTokens(data, &event.Data)
	if entry != nil && entry.InputTokensInclusive && event.Data.HasInputTokens() {
		uncached := event.Data.InputTokens - event.Data.CachedTokens - event.Data.CacheWriteTokens
		if uncached < 0 {
			uncached = 0
		}
		event.Data.SetInputTokens(uncached)
		event.Data.InputTokensDerived = true
	}
	extractFilePath(data, &event.Data)

	return event, nil
}

func (d *MappingDialect) eventName(data map[string]interface{}) string {
	fields := d.eventNameFields()
	for _, field := range fields {
		if rawName := getString(data, field); rawName != "" {
			return rawName
		}
	}
	return ""
}

func (d *MappingDialect) eventNameFields() []string {
	if len(d.spec.EventNameFields) > 0 {
		return d.spec.EventNameFields
	}
	if d.spec.EventNameField != "" {
		return []string{d.spec.EventNameField}
	}
	return nil
}

// applyFieldPath resolves a dotted path in the data and assigns the result
// to the named field on EventData.
func applyFieldPath(data map[string]interface{}, field, path string, ed *hooks.EventData) {
	switch field {
	case "tool_name":
		if v := resolveFieldPath(data, path); v != "" {
			ed.ToolName = v
		}
	case "tool_call_id":
		if v := resolveFieldPath(data, path); v != "" {
			ed.ToolCallID = v
		}
	case "tool_input":
		if v := resolveFieldPathRaw(data, path); v != "" {
			ed.ToolInput = v
		}
	case "tool_output":
		if v := resolveFieldPathRaw(data, path); v != "" {
			ed.ToolOutput = v
		}
	case "prompt":
		if v := resolveFieldPath(data, path); v != "" {
			ed.Prompt = v
		}
	case "message":
		if v := resolveFieldPath(data, path); v != "" {
			ed.Message = v
		}
	case "reason":
		if v := resolveFieldPath(data, path); v != "" {
			ed.Reason = v
		}
	case "source":
		if v := resolveFieldPath(data, path); v != "" {
			ed.Source = v
		}
	case "session_id":
		if v := resolveFieldPath(data, path); v != "" {
			ed.SessionID = v
		}
	case "error":
		if v := resolveFieldPath(data, path); v != "" {
			ed.Error = v
		}
	case "model":
		if v := resolveFieldPath(data, path); v != "" {
			ed.Model = v
		}
	case "file_path":
		if v := resolveFieldPath(data, path); v != "" {
			ed.FilePath = v
		}
	case "input_tokens":
		if v, ok := resolveFieldPathInt64(data, path); ok {
			ed.SetInputTokens(v)
		}
	case "output_tokens":
		if v, ok := resolveFieldPathInt64(data, path); ok {
			ed.SetOutputTokens(v)
		}
	case "cached_tokens":
		if v, ok := resolveFieldPathInt64(data, path); ok {
			ed.SetCachedTokens(v)
		}
	case "cache_write_tokens":
		if v, ok := resolveFieldPathInt64(data, path); ok {
			ed.SetCacheWriteTokens(v)
		}
	case "reasoning_tokens":
		if v, ok := resolveFieldPathInt64(data, path); ok {
			ed.SetReasoningTokens(v)
		}
	case "success":
		if val, found := resolveFieldPathBool(data, path); found {
			ed.Success = val
			ed.Failed = !val
		}
	}
}

// resolveFieldPath walks a dotted path (e.g. ".toolCall.name") through nested
// maps and returns the string value at the terminal key. Returns "" on any
// miss or non-string terminal.
func resolveFieldPath(data map[string]interface{}, path string) string {
	val := walkPath(data, path)
	if val == nil {
		return ""
	}
	if str, ok := val.(string); ok {
		return str
	}
	return ""
}

// resolveFieldPathRaw walks a dotted path and returns the value as a string.
// Non-string terminal values are JSON-serialized (useful for tool_input which
// may be an object).
func resolveFieldPathRaw(data map[string]interface{}, path string) string {
	val := walkPath(data, path)
	if val == nil {
		return ""
	}
	if str, ok := val.(string); ok {
		return str
	}
	b, err := json.Marshal(val)
	if err != nil {
		return ""
	}
	return string(b)
}

// resolveFieldPathBool walks a dotted path and returns a boolean value. A
// bool is returned as is. A string counts as a status word: only "success"
// (any case) is true, every other string is false. This covers harnesses
// that report a tool result's outcome as a string (Copilot's
// toolResult.resultType). Any other type, or a missing value, is not found.
func resolveFieldPathBool(data map[string]interface{}, path string) (bool, bool) {
	val := walkPath(data, path)
	if val == nil {
		return false, false
	}
	switch v := val.(type) {
	case bool:
		return v, true
	case string:
		return strings.EqualFold(v, "success"), true
	}
	return false, false
}

// resolveFieldPathInt64 walks a dotted path and returns a non-negative int64
// value. JSON numbers arrive as float64, so both float64 and integer types are
// handled. Missing, non-numeric, non-finite, or negative values return (0, false).
func resolveFieldPathInt64(data map[string]interface{}, path string) (int64, bool) {
	val := walkPath(data, path)
	if val == nil {
		return 0, false
	}
	return toNonNegInt64(val)
}

// walkPath navigates nested maps following a dotted path like ".toolCall.name".
func walkPath(data map[string]interface{}, path string) interface{} {
	path = strings.TrimPrefix(path, ".")
	if path == "" {
		return nil
	}
	segments := strings.Split(path, ".")
	var current interface{} = data
	for _, seg := range segments {
		m, ok := current.(map[string]interface{})
		if !ok {
			return nil
		}
		current, ok = m[seg]
		if !ok {
			return nil
		}
	}
	return current
}

// LoadMappingDialect reads a dialect.yaml file and returns a MappingDialect.
func LoadMappingDialect(path string) (*MappingDialect, error) {
	dir, err := scionfs.Open(filepath.Dir(path), scionfs.Options{
		Policy: scionfs.PolicyProjectReadOnly,
	})
	if err != nil {
		return nil, fmt.Errorf("reading dialect spec: %w", err)
	}
	defer func() { _ = dir.Close() }()

	data, err := dir.ReadFile(filepath.Base(path))
	if err != nil {
		return nil, fmt.Errorf("reading dialect spec: %w", err)
	}

	return parseMappingDialect(data)
}

func parseMappingDialect(data []byte) (*MappingDialect, error) {
	var spec MappingDialectSpec
	if err := yaml.Unmarshal(data, &spec); err != nil {
		return nil, fmt.Errorf("parsing dialect spec: %w", err)
	}

	if spec.Dialect == "" {
		return nil, fmt.Errorf("dialect spec missing required 'dialect' field")
	}
	if spec.EventNameField == "" && len(spec.EventNameFields) == 0 {
		return nil, fmt.Errorf("dialect spec missing required 'event_name_field' or 'event_name_fields' field")
	}
	for name, entry := range spec.Mappings {
		for i, c := range entry.SkipWhen {
			if c.Field == "" || (c.Equals == nil) == (c.NotEquals == nil) {
				return nil, fmt.Errorf("dialect spec mapping %q skip_when[%d]: needs a field and exactly one of equals and not_equals", name, i)
			}
		}
	}

	return NewMappingDialect(spec), nil
}

// DiscoverMappingDialect looks for a dialect.yaml in the well-known harness
// bundle path ($HOME/.scion/harness/dialect.yaml) and loads it if the declared
// dialect name matches the requested name.
func DiscoverMappingDialect(dialectName string) (*MappingDialect, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("cannot determine home directory: %w", err)
	}

	dir, err := scionfs.OpenBelow(home, ".scion/harness", scionfs.Options{
		Policy: scionfs.PolicyProjectReadOnly,
	})
	if err != nil {
		return nil, fmt.Errorf("reading dialect spec: %w", err)
	}
	defer func() { _ = dir.Close() }()

	data, err := dir.ReadFile("dialect.yaml")
	if err != nil {
		return nil, fmt.Errorf("reading dialect spec: %w", err)
	}

	md, err := parseMappingDialect(data)
	if err != nil {
		return nil, err
	}

	if md.Name() != dialectName {
		return nil, fmt.Errorf("dialect.yaml declares dialect %q but %q was requested", md.Name(), dialectName)
	}

	return md, nil
}
