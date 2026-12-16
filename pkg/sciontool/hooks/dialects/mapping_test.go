/*
Copyright 2026 The Scion Authors.
*/

package dialects

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks"
	"github.com/GoogleCloudPlatform/scion/pkg/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMappingDialect_Name(t *testing.T) {
	md := NewMappingDialect(MappingDialectSpec{
		Dialect:        "test-harness",
		EventNameField: "event",
	})
	assert.Equal(t, "test-harness", md.Name())
}

func TestMappingDialect_Parse_SimpleMapping(t *testing.T) {
	spec := MappingDialectSpec{
		Dialect:        "test",
		EventNameField: "hook_event_name",
		Mappings: map[string]MappingEntrySpec{
			"SessionBegin": {Event: hooks.EventSessionStart},
			"SessionDone":  {Event: hooks.EventSessionEnd},
			"BeforeTool":   {Event: hooks.EventToolStart},
			"AfterTool":    {Event: hooks.EventToolEnd},
		},
	}
	md := NewMappingDialect(spec)

	tests := []struct {
		name     string
		input    map[string]interface{}
		wantName string
	}{
		{
			name:     "SessionBegin maps to session-start",
			input:    map[string]interface{}{"hook_event_name": "SessionBegin"},
			wantName: hooks.EventSessionStart,
		},
		{
			name:     "SessionDone maps to session-end",
			input:    map[string]interface{}{"hook_event_name": "SessionDone"},
			wantName: hooks.EventSessionEnd,
		},
		{
			name:     "BeforeTool maps to tool-start",
			input:    map[string]interface{}{"hook_event_name": "BeforeTool", "tool_name": "shell"},
			wantName: hooks.EventToolStart,
		},
		{
			name:     "AfterTool maps to tool-end",
			input:    map[string]interface{}{"hook_event_name": "AfterTool"},
			wantName: hooks.EventToolEnd,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			event, err := md.Parse(tt.input)
			require.NoError(t, err)
			assert.Equal(t, tt.wantName, event.Name)
			assert.Equal(t, "test", event.Dialect)
		})
	}
}

func TestMappingDialect_Parse_UnknownEvent(t *testing.T) {
	md := NewMappingDialect(MappingDialectSpec{
		Dialect:        "test",
		EventNameField: "hook_event_name",
		Mappings:       map[string]MappingEntrySpec{},
	})

	event, err := md.Parse(map[string]interface{}{
		"hook_event_name": "UnmappedEvent",
	})
	require.NoError(t, err)
	assert.Equal(t, "UnmappedEvent", event.Name, "unmapped events should pass through")
	assert.Equal(t, "UnmappedEvent", event.RawName)
}

func TestMappingDialect_Parse_EventNameFields(t *testing.T) {
	spec := MappingDialectSpec{
		Dialect:         "test",
		EventNameField:  "legacy_event",
		EventNameFields: []string{"type", "event", "hook_event_name"},
		Mappings: map[string]MappingEntrySpec{
			"Primary":  {Event: hooks.EventSessionStart},
			"Fallback": {Event: hooks.EventToolStart},
		},
	}
	md := NewMappingDialect(spec)

	t.Run("uses first non-empty field in order", func(t *testing.T) {
		event, err := md.Parse(map[string]interface{}{
			"type":            "",
			"event":           "Fallback",
			"hook_event_name": "Primary",
		})
		require.NoError(t, err)
		assert.Equal(t, hooks.EventToolStart, event.Name)
		assert.Equal(t, "Fallback", event.RawName)
	})

	t.Run("event_name_fields take precedence over legacy field", func(t *testing.T) {
		event, err := md.Parse(map[string]interface{}{
			"type":         "Primary",
			"legacy_event": "Fallback",
		})
		require.NoError(t, err)
		assert.Equal(t, hooks.EventSessionStart, event.Name)
		assert.Equal(t, "Primary", event.RawName)
	})

	t.Run("does not fall back to legacy field when ordered fields are configured", func(t *testing.T) {
		_, err := md.Parse(map[string]interface{}{
			"legacy_event": "Fallback",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "type")
		assert.Contains(t, err.Error(), "event")
		assert.Contains(t, err.Error(), "hook_event_name")
	})
}

func TestMappingDialect_Parse_CommonFields(t *testing.T) {
	md := NewMappingDialect(MappingDialectSpec{
		Dialect:        "test",
		EventNameField: "event",
		Mappings: map[string]MappingEntrySpec{
			"test": {Event: "test-event"},
		},
	})

	event, err := md.Parse(map[string]interface{}{
		"event":      "test",
		"prompt":     "hello world",
		"tool_name":  "bash",
		"message":    "some message",
		"reason":     "done",
		"source":     "user",
		"session_id": "abc-123",
		"error":      "oops",
		"success":    true,
	})
	require.NoError(t, err)
	assert.Equal(t, "hello world", event.Data.Prompt)
	assert.Equal(t, "bash", event.Data.ToolName)
	assert.Equal(t, "some message", event.Data.Message)
	assert.Equal(t, "done", event.Data.Reason)
	assert.Equal(t, "user", event.Data.Source)
	assert.Equal(t, "abc-123", event.Data.SessionID)
	assert.Equal(t, "oops", event.Data.Error)
	assert.True(t, event.Data.Success)
}

func TestMappingDialect_Parse_FieldExtraction(t *testing.T) {
	spec := MappingDialectSpec{
		Dialect:        "test",
		EventNameField: "hook_event_name",
		Mappings: map[string]MappingEntrySpec{
			"ToolCall": {
				Event: hooks.EventToolStart,
				Fields: map[string]string{
					"tool_name":  ".toolCall.name",
					"tool_input": ".toolCall.args",
				},
			},
			"ToolResult": {
				Event: hooks.EventToolEnd,
				Fields: map[string]string{
					"tool_name": ".toolCall.name",
					"error":     ".error",
					"success":   ".result.ok",
				},
			},
		},
	}
	md := NewMappingDialect(spec)

	t.Run("nested field extraction", func(t *testing.T) {
		event, err := md.Parse(map[string]interface{}{
			"hook_event_name": "ToolCall",
			"toolCall": map[string]interface{}{
				"name": "write_to_file",
				"args": map[string]interface{}{
					"TargetFile": "/tmp/test.txt",
					"Content":    "hello",
				},
			},
		})
		require.NoError(t, err)
		assert.Equal(t, hooks.EventToolStart, event.Name)
		assert.Equal(t, "write_to_file", event.Data.ToolName)
		assert.Contains(t, event.Data.ToolInput, "TargetFile")
	})

	t.Run("boolean field extraction", func(t *testing.T) {
		event, err := md.Parse(map[string]interface{}{
			"hook_event_name": "ToolResult",
			"toolCall": map[string]interface{}{
				"name": "shell",
			},
			"result": map[string]interface{}{
				"ok": true,
			},
			"error": "",
		})
		require.NoError(t, err)
		assert.Equal(t, hooks.EventToolEnd, event.Name)
		assert.Equal(t, "shell", event.Data.ToolName)
		assert.True(t, event.Data.Success)
	})

	t.Run("missing nested path returns empty", func(t *testing.T) {
		event, err := md.Parse(map[string]interface{}{
			"hook_event_name": "ToolCall",
		})
		require.NoError(t, err)
		assert.Equal(t, hooks.EventToolStart, event.Name)
		assert.Empty(t, event.Data.ToolName)
	})
}

func TestMappingDialect_Parse_MissingEventName(t *testing.T) {
	md := NewMappingDialect(MappingDialectSpec{
		Dialect:        "test",
		EventNameField: "hook_event_name",
		Mappings:       map[string]MappingEntrySpec{},
	})

	t.Run("missing event name field returns error", func(t *testing.T) {
		_, err := md.Parse(map[string]interface{}{
			"some_other_field": "value",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "hook_event_name")
		assert.Contains(t, err.Error(), "missing or empty")
	})

	t.Run("empty event name returns error", func(t *testing.T) {
		_, err := md.Parse(map[string]interface{}{
			"hook_event_name": "",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "missing or empty")
	})

	t.Run("non-string event name returns error", func(t *testing.T) {
		_, err := md.Parse(map[string]interface{}{
			"hook_event_name": 42,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "missing or empty")
	})
}

// TestLoadMappingDialect_IgnoresRetiredAssistantTextField verifies that a
// dialect file written before the assistant_text field was retired still
// loads and parses: the unknown field is ignored, other fields still map.
func TestLoadMappingDialect_IgnoresRetiredAssistantTextField(t *testing.T) {
	dir := t.TempDir()
	specPath := filepath.Join(dir, "dialect.yaml")
	require.NoError(t, os.WriteFile(specPath, []byte(`
dialect: old-harness
event_name_field: event
mappings:
  AgentStop:
    event: agent-end
    fields:
      message: title
      assistant_text: last_assistant_message
`), 0o644))

	md, err := LoadMappingDialect(specPath)
	require.NoError(t, err)

	event, err := md.Parse(map[string]interface{}{
		"event":                  "AgentStop",
		"title":                  "turn done",
		"last_assistant_message": "Here is the answer.",
	})
	require.NoError(t, err)
	assert.Equal(t, hooks.EventAgentEnd, event.Name)
	assert.Equal(t, "turn done", event.Data.Message)
}

func TestMappingDialect_Parse_TokenFieldMappings(t *testing.T) {
	spec := MappingDialectSpec{
		Dialect:        "test",
		EventNameField: "event",
		Mappings: map[string]MappingEntrySpec{
			"ModelDone": {
				Event: hooks.EventModelEnd,
				Fields: map[string]string{
					"input_tokens":  ".stats.promptTokens",
					"output_tokens": ".stats.completionTokens",
					"cached_tokens": ".stats.cachedTokens",
				},
			},
		},
	}
	md := NewMappingDialect(spec)

	event, err := md.Parse(map[string]interface{}{
		"event": "ModelDone",
		"stats": map[string]interface{}{
			"promptTokens":     float64(200),
			"completionTokens": float64(75),
			"cachedTokens":     float64(50),
		},
	})
	require.NoError(t, err)
	assert.Equal(t, int64(200), event.Data.InputTokens)
	assert.Equal(t, int64(75), event.Data.OutputTokens)
	assert.Equal(t, int64(50), event.Data.CachedTokens)
}

// TestMappingDialect_Parse_CacheWriteAndReasoningTokenFieldMappings pins the
// two new explicit yaml field targets (design §3.7 "Hook token plumbing"):
// cache_write_tokens and reasoning_tokens, parsed the same way as the
// existing token fields (positive int64 only; zero, negative and a missing
// path all leave the field unset).
func TestMappingDialect_Parse_CacheWriteAndReasoningTokenFieldMappings(t *testing.T) {
	spec := MappingDialectSpec{
		Dialect:        "test",
		EventNameField: "event",
		Mappings: map[string]MappingEntrySpec{
			"ModelDone": {
				Event: hooks.EventModelEnd,
				Fields: map[string]string{
					"cache_write_tokens": ".stats.cacheWriteTokens",
					"reasoning_tokens":   ".stats.reasoningTokens",
				},
			},
		},
	}
	md := NewMappingDialect(spec)

	t.Run("positive", func(t *testing.T) {
		event, err := md.Parse(map[string]interface{}{
			"event": "ModelDone",
			"stats": map[string]interface{}{
				"cacheWriteTokens": float64(30),
				"reasoningTokens":  float64(15),
			},
		})
		require.NoError(t, err)
		assert.Equal(t, int64(30), event.Data.CacheWriteTokens)
		assert.Equal(t, int64(15), event.Data.ReasoningTokens)
	})

	t.Run("zero", func(t *testing.T) {
		event, err := md.Parse(map[string]interface{}{
			"event": "ModelDone",
			"stats": map[string]interface{}{
				"cacheWriteTokens": float64(0),
				"reasoningTokens":  float64(0),
			},
		})
		require.NoError(t, err)
		assert.Equal(t, int64(0), event.Data.CacheWriteTokens)
		assert.Equal(t, int64(0), event.Data.ReasoningTokens)
	})

	t.Run("negative", func(t *testing.T) {
		event, err := md.Parse(map[string]interface{}{
			"event": "ModelDone",
			"stats": map[string]interface{}{
				"cacheWriteTokens": float64(-5),
				"reasoningTokens":  float64(-1),
			},
		})
		require.NoError(t, err)
		assert.Equal(t, int64(0), event.Data.CacheWriteTokens)
		assert.Equal(t, int64(0), event.Data.ReasoningTokens)
	})

	t.Run("missing", func(t *testing.T) {
		event, err := md.Parse(map[string]interface{}{
			"event": "ModelDone",
			"stats": map[string]interface{}{},
		})
		require.NoError(t, err)
		assert.Equal(t, int64(0), event.Data.CacheWriteTokens)
		assert.Equal(t, int64(0), event.Data.ReasoningTokens)
	})
}

func TestMappingDialect_Parse_ModelFieldMapping(t *testing.T) {
	md := NewMappingDialect(MappingDialectSpec{
		Dialect:        "test",
		EventNameField: "event",
		Mappings: map[string]MappingEntrySpec{
			"ModelDone": {
				Event:  hooks.EventModelEnd,
				Fields: map[string]string{"model": ".info.modelName"},
			},
			"Unmapped": {Event: hooks.EventModelEnd},
		},
	})

	event, err := md.Parse(map[string]interface{}{
		"event": "ModelDone",
		"info":  map[string]interface{}{"modelName": "provider/model-x"},
	})
	require.NoError(t, err)
	assert.Equal(t, "provider/model-x", event.Data.Model)

	// Missing or non-string values leave Model empty, so the handler falls
	// back to SCION_MODEL, then "unknown".
	event, err = md.Parse(map[string]interface{}{
		"event": "ModelDone",
		"info":  map[string]interface{}{"modelName": float64(3)},
	})
	require.NoError(t, err)
	assert.Empty(t, event.Data.Model)

	// No mapping entry for model: a top-level "model" key is not picked up
	// implicitly.
	event, err = md.Parse(map[string]interface{}{"event": "Unmapped", "model": "m"})
	require.NoError(t, err)
	assert.Empty(t, event.Data.Model)
}

func TestMappingDialect_Parse_TokenExtraction(t *testing.T) {
	md := NewMappingDialect(MappingDialectSpec{
		Dialect:        "test",
		EventNameField: "event",
		Mappings: map[string]MappingEntrySpec{
			"model_done": {Event: hooks.EventModelEnd},
		},
	})

	event, err := md.Parse(map[string]interface{}{
		"event": "model_done",
		"usage": map[string]interface{}{
			"input_tokens":  float64(100),
			"output_tokens": float64(50),
		},
	})
	require.NoError(t, err)
	assert.Equal(t, int64(100), event.Data.InputTokens)
	assert.Equal(t, int64(50), event.Data.OutputTokens)
}

func TestLoadMappingDialect(t *testing.T) {
	t.Run("valid spec with event_name_fields", func(t *testing.T) {
		dir := t.TempDir()
		specPath := filepath.Join(dir, "dialect.yaml")
		err := os.WriteFile(specPath, []byte(`
dialect: my-harness
event_name_fields:
  - type
  - event
mappings:
  Start:
    event: session-start
`), 0644)
		require.NoError(t, err)

		md, err := LoadMappingDialect(specPath)
		require.NoError(t, err)
		assert.Equal(t, "my-harness", md.Name())
		assert.Empty(t, md.spec.EventNameField)
		assert.Equal(t, []string{"type", "event"}, md.spec.EventNameFields)
	})

	t.Run("valid spec", func(t *testing.T) {
		dir := t.TempDir()
		specPath := filepath.Join(dir, "dialect.yaml")
		err := os.WriteFile(specPath, []byte(`
dialect: my-harness
event_name_field: event_type
mappings:
  Start:
    event: session-start
  Stop:
    event: agent-end
    fields:
      reason: .terminationReason
`), 0644)
		require.NoError(t, err)

		md, err := LoadMappingDialect(specPath)
		require.NoError(t, err)
		assert.Equal(t, "my-harness", md.Name())
		assert.Equal(t, "event_type", md.spec.EventNameField)
		assert.Len(t, md.spec.Mappings, 2)
		assert.Equal(t, "session-start", md.spec.Mappings["Start"].Event)
		assert.Equal(t, ".terminationReason", md.spec.Mappings["Stop"].Fields["reason"])
	})

	t.Run("missing file", func(t *testing.T) {
		_, err := LoadMappingDialect("/nonexistent/dialect.yaml")
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "reading dialect spec")
	})

	t.Run("malformed YAML", func(t *testing.T) {
		dir := t.TempDir()
		specPath := filepath.Join(dir, "dialect.yaml")
		err := os.WriteFile(specPath, []byte("not: valid: yaml: ["), 0644)
		require.NoError(t, err)

		_, err = LoadMappingDialect(specPath)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "parsing dialect spec")
	})

	t.Run("missing dialect field", func(t *testing.T) {
		dir := t.TempDir()
		specPath := filepath.Join(dir, "dialect.yaml")
		err := os.WriteFile(specPath, []byte(`
event_name_field: event
mappings:
  Start:
    event: session-start
`), 0644)
		require.NoError(t, err)

		_, err = LoadMappingDialect(specPath)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "missing required 'dialect' field")
	})

	t.Run("missing event_name_field", func(t *testing.T) {
		dir := t.TempDir()
		specPath := filepath.Join(dir, "dialect.yaml")
		err := os.WriteFile(specPath, []byte(`
dialect: test
mappings:
  Start:
    event: session-start
`), 0644)
		require.NoError(t, err)

		_, err = LoadMappingDialect(specPath)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "missing required 'event_name_field' or 'event_name_fields' field")
	})
}

func TestDiscoverMappingDialect(t *testing.T) {
	t.Run("found and name matches", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)

		bundleDir := filepath.Join(home, ".scion", "harness")
		require.NoError(t, os.MkdirAll(bundleDir, 0755))
		err := os.WriteFile(filepath.Join(bundleDir, "dialect.yaml"), []byte(`
dialect: my-harness
event_name_field: event
mappings:
  Ping:
    event: notification
`), 0644)
		require.NoError(t, err)

		md, err := DiscoverMappingDialect("my-harness")
		require.NoError(t, err)
		assert.Equal(t, "my-harness", md.Name())
	})

	t.Run("name mismatch", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)

		bundleDir := filepath.Join(home, ".scion", "harness")
		require.NoError(t, os.MkdirAll(bundleDir, 0755))
		err := os.WriteFile(filepath.Join(bundleDir, "dialect.yaml"), []byte(`
dialect: other-harness
event_name_field: event
mappings: {}
`), 0644)
		require.NoError(t, err)

		_, err = DiscoverMappingDialect("my-harness")
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "declares dialect \"other-harness\" but \"my-harness\" was requested")
	})

	t.Run("no dialect.yaml present", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)

		_, err := DiscoverMappingDialect("anything")
		assert.Error(t, err)
	})
}

func TestMappingDialect_Response(t *testing.T) {
	t.Run("returns correct response for each event", func(t *testing.T) {
		spec := MappingDialectSpec{
			Dialect:        "test-harness",
			EventNameField: "hook_event_name",
			Mappings: map[string]MappingEntrySpec{
				"PreToolUse":     {Event: hooks.EventToolStart},
				"PostToolUse":    {Event: hooks.EventToolEnd},
				"PreInvocation":  {Event: hooks.EventModelStart},
				"PostInvocation": {Event: hooks.EventModelEnd},
				"Stop":           {Event: hooks.EventAgentEnd},
			},
			Responses: map[string]map[string]interface{}{
				"PreToolUse":     {"decision": "allow"},
				"PostToolUse":    {},
				"PreInvocation":  {},
				"PostInvocation": {},
				"Stop":           {},
			},
		}
		md := NewMappingDialect(spec)

		resp := md.Response("PreToolUse")
		require.NotNil(t, resp)
		assert.Equal(t, "allow", resp["decision"])

		resp = md.Response("PostToolUse")
		require.NotNil(t, resp)
		assert.Empty(t, resp)

		resp = md.Response("PreInvocation")
		require.NotNil(t, resp)
		assert.Empty(t, resp)

		resp = md.Response("PostInvocation")
		require.NotNil(t, resp)
		assert.Empty(t, resp)

		resp = md.Response("Stop")
		require.NotNil(t, resp)
		assert.Empty(t, resp)
	})

	t.Run("returns nil for events without declared responses", func(t *testing.T) {
		spec := MappingDialectSpec{
			Dialect:        "test-harness",
			EventNameField: "hook_event_name",
			Mappings: map[string]MappingEntrySpec{
				"PreToolUse": {Event: hooks.EventToolStart},
				"Stop":       {Event: hooks.EventAgentEnd},
			},
			Responses: map[string]map[string]interface{}{
				"PreToolUse": {"decision": "allow"},
			},
		}
		md := NewMappingDialect(spec)

		assert.NotNil(t, md.Response("PreToolUse"))
		assert.Nil(t, md.Response("Stop"))
		assert.Nil(t, md.Response("UnknownEvent"))
	})

	t.Run("returns nil when no responses section exists", func(t *testing.T) {
		spec := MappingDialectSpec{
			Dialect:        "test-harness",
			EventNameField: "hook_event_name",
			Mappings: map[string]MappingEntrySpec{
				"PreToolUse": {Event: hooks.EventToolStart},
			},
		}
		md := NewMappingDialect(spec)

		assert.Nil(t, md.Response("PreToolUse"))
		assert.Nil(t, md.Response("anything"))
	})
}

func TestMappingDialect_EventName(t *testing.T) {
	t.Run("returns event name when event_name_fields is set", func(t *testing.T) {
		md := NewMappingDialect(MappingDialectSpec{
			Dialect:         "test",
			EventNameFields: []string{"type", "event"},
		})
		assert.Equal(t, "my-event", md.EventName(map[string]interface{}{"event": "my-event"}))
	})

	t.Run("returns event name when single event_name_field is set", func(t *testing.T) {
		md := NewMappingDialect(MappingDialectSpec{
			Dialect:        "test",
			EventNameField: "hook_event_name",
		})
		assert.Equal(t, "my-event", md.EventName(map[string]interface{}{"hook_event_name": "my-event"}))
	})

	t.Run("returns empty string when neither is set", func(t *testing.T) {
		md := NewMappingDialect(MappingDialectSpec{
			Dialect: "test",
		})
		assert.Empty(t, md.EventName(map[string]interface{}{"event": "my-event"}))
	})
}

func TestLoadMappingDialect_WithResponses(t *testing.T) {
	dir := t.TempDir()
	specPath := filepath.Join(dir, "dialect.yaml")
	err := os.WriteFile(specPath, []byte(`
dialect: test-harness
event_name_field: hook_event_name
mappings:
  PreToolUse:
    event: tool-start
  PostToolUse:
    event: tool-end
responses:
  PreToolUse:
    decision: allow
  PostToolUse: {}
`), 0644)
	require.NoError(t, err)

	md, err := LoadMappingDialect(specPath)
	require.NoError(t, err)
	assert.Equal(t, "test-harness", md.Name())

	resp := md.Response("PreToolUse")
	require.NotNil(t, resp)
	assert.Equal(t, "allow", resp["decision"])

	resp = md.Response("PostToolUse")
	require.NotNil(t, resp)
	assert.Empty(t, resp)

	assert.Nil(t, md.Response("UnknownEvent"))
}

func TestMappingDialect_FullHarnessEvents(t *testing.T) {
	spec := MappingDialectSpec{
		Dialect:        "example-harness",
		EventNameField: "hook_event_name",
		Mappings: map[string]MappingEntrySpec{
			"PreInvocation":  {Event: hooks.EventModelStart},
			"PostInvocation": {Event: hooks.EventModelEnd},
			"PreToolUse": {
				Event: hooks.EventToolStart,
				Fields: map[string]string{
					"tool_name": ".toolCall.name",
				},
			},
			"PostToolUse": {
				Event: hooks.EventToolEnd,
				Fields: map[string]string{
					"tool_name": ".toolCall.name",
					"error":     ".error",
				},
			},
			"Stop": {
				Event: hooks.EventAgentEnd,
				Fields: map[string]string{
					"reason": ".terminationReason",
					"error":  ".error",
				},
			},
		},
	}
	md := NewMappingDialect(spec)

	tests := []struct {
		name     string
		input    map[string]interface{}
		wantName string
		wantTool string
		check    func(t *testing.T, e *hooks.Event)
	}{
		{
			name: "PreInvocation",
			input: map[string]interface{}{
				"hook_event_name": "PreInvocation",
				"conversationId":  "uuid-123",
				"invocationNum":   float64(0),
			},
			wantName: hooks.EventModelStart,
		},
		{
			name: "PostInvocation",
			input: map[string]interface{}{
				"hook_event_name": "PostInvocation",
				"conversationId":  "uuid-123",
				"invocationNum":   float64(1),
			},
			wantName: hooks.EventModelEnd,
		},
		{
			name: "PreToolUse with nested toolCall",
			input: map[string]interface{}{
				"hook_event_name": "PreToolUse",
				"stepIdx":         float64(3),
				"toolCall": map[string]interface{}{
					"name": "write_to_file",
					"args": map[string]interface{}{
						"TargetFile":  "/tmp/hello.txt",
						"CodeContent": "Hello",
					},
				},
			},
			wantName: hooks.EventToolStart,
			wantTool: "write_to_file",
		},
		{
			name: "PostToolUse with error",
			input: map[string]interface{}{
				"hook_event_name": "PostToolUse",
				"stepIdx":         float64(3),
				"toolCall": map[string]interface{}{
					"name": "run_command",
				},
				"error": "command failed",
			},
			wantName: hooks.EventToolEnd,
			wantTool: "run_command",
			check: func(t *testing.T, e *hooks.Event) {
				assert.Equal(t, "command failed", e.Data.Error)
			},
		},
		{
			name: "Stop",
			input: map[string]interface{}{
				"hook_event_name":   "Stop",
				"terminationReason": "NO_TOOL_CALL",
				"fullyIdle":         true,
				"executionNum":      float64(0),
				"error":             "",
			},
			wantName: hooks.EventAgentEnd,
			check: func(t *testing.T, e *hooks.Event) {
				assert.Equal(t, "NO_TOOL_CALL", e.Data.Reason)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			event, err := md.Parse(tt.input)
			require.NoError(t, err)
			assert.Equal(t, tt.wantName, event.Name)
			assert.Equal(t, "example-harness", event.Dialect)
			if tt.wantTool != "" {
				assert.Equal(t, tt.wantTool, event.Data.ToolName)
			}
			if tt.check != nil {
				tt.check(t, event)
			}
		})
	}
}

// TestMappingDialect_Parse_SuccessField pins how a mapped success path is
// read: a bool as is, a string only as the status word "success" (any case),
// and a missing value leaves success false.
func TestMappingDialect_Parse_SuccessField(t *testing.T) {
	md := NewMappingDialect(MappingDialectSpec{
		Dialect:        "test",
		EventNameField: "hook_event_name",
		Mappings: map[string]MappingEntrySpec{
			"ToolResult": {
				Event:  hooks.EventToolEnd,
				Fields: map[string]string{"success": "result.status"},
			},
		},
	})
	cases := []struct {
		name   string
		result map[string]interface{}
		want   bool
	}{
		{"bool true", map[string]interface{}{"status": true}, true},
		{"bool false", map[string]interface{}{"status": false}, false},
		{"string success", map[string]interface{}{"status": "success"}, true},
		{"string success any case", map[string]interface{}{"status": "SUCCESS"}, true},
		{"other string", map[string]interface{}{"status": "failure"}, false},
		{"string true is not success", map[string]interface{}{"status": "true"}, false},
		{"empty string", map[string]interface{}{"status": ""}, false},
		{"number", map[string]interface{}{"status": float64(1)}, false},
		{"missing", map[string]interface{}{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			event, err := md.Parse(map[string]interface{}{
				"hook_event_name": "ToolResult",
				"result":          tc.result,
			})
			require.NoError(t, err)
			assert.Equal(t, tc.want, event.Data.Success)
		})
	}

	t.Run("missing path keeps a top-level bool", func(t *testing.T) {
		event, err := md.Parse(map[string]interface{}{
			"hook_event_name": "ToolResult",
			"success":         true,
		})
		require.NoError(t, err)
		assert.True(t, event.Data.Success)
	})
}

func TestMappingDialect_MeasuredZeroTokensAndPresence(t *testing.T) {
	t.Run("top-level measured zeros set presence while absent/null/invalid do not", func(t *testing.T) {
		md := NewMappingDialect(MappingDialectSpec{
			Dialect:        "test",
			EventNameField: "hook_event_name",
			Mappings: map[string]MappingEntrySpec{
				"ModelEnd": {Event: hooks.EventModelEnd},
			},
		})
		ev, err := md.Parse(map[string]interface{}{
			"hook_event_name":    "ModelEnd",
			"input_tokens":       float64(100),
			"output_tokens":      float64(0),
			"cached_tokens":      nil,
			"cache_write_tokens": float64(-5),
			"reasoning_tokens":   "not-a-number",
		})
		require.NoError(t, err)
		assert.Equal(t, int64(100), ev.Data.InputTokens)
		assert.True(t, ev.Data.HasInputTokens())
		assert.Equal(t, int64(0), ev.Data.OutputTokens)
		assert.True(t, ev.Data.HasOutputTokens())
		assert.False(t, ev.Data.HasCachedTokens())
		assert.False(t, ev.Data.HasCacheWriteTokens())
		assert.False(t, ev.Data.HasReasoningTokens())
	})

	t.Run("measured zero prevents alias and nested usage fallbacks from overwriting", func(t *testing.T) {
		md := NewMappingDialect(MappingDialectSpec{
			Dialect:        "test",
			EventNameField: "hook_event_name",
			Mappings: map[string]MappingEntrySpec{
				"ModelEnd": {Event: hooks.EventModelEnd},
			},
		})
		ev, err := md.Parse(map[string]interface{}{
			"hook_event_name":   "ModelEnd",
			"input_tokens":      float64(0),
			"prompt_tokens":     float64(999),
			"cached_tokens":     float64(0),
			"cache_read_tokens": float64(888),
			"usage": map[string]interface{}{
				"input_tokens":  float64(777),
				"output_tokens": float64(666),
			},
		})
		require.NoError(t, err)
		assert.Equal(t, int64(0), ev.Data.InputTokens)
		assert.True(t, ev.Data.HasInputTokens())
		assert.Equal(t, int64(0), ev.Data.CachedTokens)
		assert.True(t, ev.Data.HasCachedTokens())
		// Top-level input_tokens was present, so nested usage fallback does not run.
		assert.False(t, ev.Data.HasOutputTokens())
	})

	t.Run("nested usage preserves all five measured zeros", func(t *testing.T) {
		md := NewMappingDialect(MappingDialectSpec{
			Dialect:        "test",
			EventNameField: "hook_event_name",
			Mappings: map[string]MappingEntrySpec{
				"ModelEnd": {Event: hooks.EventModelEnd},
			},
		})
		ev, err := md.Parse(map[string]interface{}{
			"hook_event_name": "ModelEnd",
			"usage": map[string]interface{}{
				"input_tokens":       float64(0),
				"output_tokens":      float64(0),
				"cached_tokens":      float64(0),
				"cache_write_tokens": float64(0),
				"reasoning_tokens":   float64(0),
			},
		})
		require.NoError(t, err)
		assert.True(t, ev.Data.HasInputTokens())
		assert.True(t, ev.Data.HasOutputTokens())
		assert.True(t, ev.Data.HasCachedTokens())
		assert.True(t, ev.Data.HasCacheWriteTokens())
		assert.True(t, ev.Data.HasReasoningTokens())
		assert.Equal(t, int64(0), ev.Data.InputTokens)
		assert.Equal(t, int64(0), ev.Data.OutputTokens)
		assert.Equal(t, int64(0), ev.Data.CachedTokens)
		assert.Equal(t, int64(0), ev.Data.CacheWriteTokens)
		assert.Equal(t, int64(0), ev.Data.ReasoningTokens)
	})

	t.Run("fields dotted paths preserve measured zero and are not overwritten by extractTokens", func(t *testing.T) {
		md := NewMappingDialect(MappingDialectSpec{
			Dialect:        "test",
			EventNameField: "hook_event_name",
			Mappings: map[string]MappingEntrySpec{
				"ModelEnd": {
					Event: hooks.EventModelEnd,
					Fields: map[string]string{
						"input_tokens":       ".metrics.in",
						"output_tokens":      ".metrics.out",
						"cached_tokens":      ".metrics.cr",
						"cache_write_tokens": ".metrics.cw",
						"reasoning_tokens":   ".metrics.reas",
					},
				},
			},
		})
		ev, err := md.Parse(map[string]interface{}{
			"hook_event_name": "ModelEnd",
			"input_tokens":    float64(999),
			"metrics": map[string]interface{}{
				"in":   float64(0),
				"out":  float64(12),
				"cr":   float64(0),
				"cw":   float64(0),
				"reas": float64(0),
			},
		})
		require.NoError(t, err)
		assert.Equal(t, int64(0), ev.Data.InputTokens)
		assert.True(t, ev.Data.HasInputTokens())
		assert.Equal(t, int64(12), ev.Data.OutputTokens)
		assert.True(t, ev.Data.HasOutputTokens())
		assert.Equal(t, int64(0), ev.Data.CachedTokens)
		assert.True(t, ev.Data.HasCachedTokens())
		assert.Equal(t, int64(0), ev.Data.CacheWriteTokens)
		assert.True(t, ev.Data.HasCacheWriteTokens())
		assert.Equal(t, int64(0), ev.Data.ReasoningTokens)
		assert.True(t, ev.Data.HasReasoningTokens())
	})
}

func TestMappingDialect_Parse_FailedFlag(t *testing.T) {
	md, err := LoadMappingDialect(writeSpec(t, `
dialect: test
event_name_field: hook_event_name
mappings:
  PostToolUse:
    event: tool-end
    fields:
      tool_name: toolName
      error: error
  PostToolUseFailure:
    event: tool-end
    failed: true
    fields:
      tool_name: toolName
      error: error
`))
	require.NoError(t, err)

	tests := []struct {
		name        string
		payload     map[string]interface{}
		wantFailed  bool
		wantSuccess bool
		wantError   string
	}{
		{
			name: "failure event with empty error string",
			payload: map[string]interface{}{
				"hook_event_name": "PostToolUseFailure",
				"toolName":        "Bash",
				"error":           "",
			},
			wantFailed:  true,
			wantSuccess: false,
			wantError:   "",
		},
		{
			name: "failure event with missing error field",
			payload: map[string]interface{}{
				"hook_event_name": "PostToolUseFailure",
				"toolName":        "Bash",
			},
			wantFailed:  true,
			wantSuccess: false,
			wantError:   "",
		},
		{
			name: "failure event with non-empty error",
			payload: map[string]interface{}{
				"hook_event_name": "PostToolUseFailure",
				"toolName":        "Bash",
				"error":           "exit status 1",
			},
			wantFailed:  true,
			wantSuccess: false,
			wantError:   "exit status 1",
		},
		{
			name: "failure event overrides top-level success true",
			payload: map[string]interface{}{
				"hook_event_name": "PostToolUseFailure",
				"toolName":        "Bash",
				"success":         true,
			},
			wantFailed:  true,
			wantSuccess: false,
		},
		{
			name: "normal event without success or error",
			payload: map[string]interface{}{
				"hook_event_name": "PostToolUse",
				"toolName":        "Bash",
				"error":           "",
			},
			wantFailed:  false,
			wantSuccess: false,
		},
		{
			name: "normal event with explicit success true",
			payload: map[string]interface{}{
				"hook_event_name": "PostToolUse",
				"toolName":        "Bash",
				"success":         true,
			},
			wantFailed:  false,
			wantSuccess: true,
		},
		{
			name: "normal event with explicit success false",
			payload: map[string]interface{}{
				"hook_event_name": "PostToolUse",
				"toolName":        "Bash",
				"success":         false,
			},
			wantFailed:  true,
			wantSuccess: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ev, err := md.Parse(tc.payload)
			require.NoError(t, err)
			assert.Equal(t, hooks.EventToolEnd, ev.Name)
			assert.Equal(t, "Bash", ev.Data.ToolName)
			assert.Equal(t, tc.wantFailed, ev.Data.Failed)
			assert.Equal(t, tc.wantSuccess, ev.Data.Success)
			assert.Equal(t, tc.wantError, ev.Data.Error)
		})
	}
}

func TestBundledDialects_FailureEvents(t *testing.T) {
	t.Run("grok-build PostToolUseFailure with empty error", func(t *testing.T) {
		md, err := LoadMappingDialect(testutil.HarnessDialectPath(t, "grok-build"))
		require.NoError(t, err)

		ev, err := md.Parse(map[string]interface{}{
			"hook_event_name": "PostToolUseFailure",
			"toolName":        "Bash",
			"error":           "",
		})
		require.NoError(t, err)
		assert.Equal(t, hooks.EventToolEnd, ev.Name)
		assert.Equal(t, "Bash", ev.Data.ToolName)
		assert.True(t, ev.Data.Failed)
		assert.False(t, ev.Data.Success)
		assert.Empty(t, ev.Data.Error)

		okEv, err := md.Parse(map[string]interface{}{
			"hook_event_name": "PostToolUse",
			"toolName":        "Bash",
		})
		require.NoError(t, err)
		assert.Equal(t, hooks.EventToolEnd, okEv.Name)
		assert.False(t, okEv.Data.Failed)

		stopFailEv, err := md.Parse(map[string]interface{}{
			"hook_event_name": "StopFailure",
		})
		require.NoError(t, err)
		assert.Equal(t, hooks.EventAgentError, stopFailEv.Name)
		assert.True(t, stopFailEv.Data.Failed)
		assert.False(t, stopFailEv.Data.Success)
	})

	t.Run("copilot postToolUseFailure", func(t *testing.T) {
		md, err := LoadMappingDialect(testutil.HarnessDialectPath(t, "copilot"))
		require.NoError(t, err)

		ev, err := md.Parse(map[string]interface{}{
			"hook_event_name": "postToolUseFailure",
			"sessionId":       "copilot-session-42",
			"timestamp":       float64(1760136000000),
			"cwd":             "/workspace",
			"toolName":        "bash",
			"toolArgs":        map[string]interface{}{"command": "false"},
			"error":           "Command exited with code 1",
		})
		require.NoError(t, err)
		assert.Equal(t, hooks.EventToolEnd, ev.Name)
		assert.Equal(t, "copilot-session-42", ev.Data.SessionID)
		assert.Equal(t, "bash", ev.Data.ToolName)
		assert.JSONEq(t, `{"command":"false"}`, ev.Data.ToolInput)
		assert.Equal(t, "Command exited with code 1", ev.Data.Error)
		assert.True(t, ev.Data.Failed)
		assert.False(t, ev.Data.Success)

		emptyEv, err := md.Parse(map[string]interface{}{
			"hook_event_name": "postToolUseFailure",
			"sessionId":       "copilot-session-42",
			"toolName":        "bash",
			"error":           "",
		})
		require.NoError(t, err)
		assert.Equal(t, hooks.EventToolEnd, emptyEv.Name)
		assert.Equal(t, "bash", emptyEv.Data.ToolName)
		assert.True(t, emptyEv.Data.Failed)
		assert.False(t, emptyEv.Data.Success)
		assert.Empty(t, emptyEv.Data.Error)
	})

	t.Run("copilot errorOccurred with empty error message", func(t *testing.T) {
		md, err := LoadMappingDialect(testutil.HarnessDialectPath(t, "copilot"))
		require.NoError(t, err)

		ev, err := md.Parse(map[string]interface{}{
			"hook_event_name": "errorOccurred",
			"errorContext":    "model_call",
			"error":           map[string]interface{}{"message": ""},
		})
		require.NoError(t, err)
		assert.Equal(t, hooks.EventModelEnd, ev.Name)
		assert.True(t, ev.Data.Uncounted)
		assert.True(t, ev.Data.Failed)
		assert.False(t, ev.Data.Success)
	})
}

func TestMappingDialect_Parse_ToolCallID(t *testing.T) {
	md := NewMappingDialect(MappingDialectSpec{
		Dialect:        "test",
		EventNameField: "hookEventName",
		Mappings: map[string]MappingEntrySpec{
			"PreToolUse": {
				Event: hooks.EventToolStart,
				Fields: map[string]string{
					"tool_name":    ".toolCall.name",
					"tool_call_id": ".toolCall.id",
				},
			},
			"TopLevelTool": {
				Event: hooks.EventToolStart,
			},
		},
	})

	t.Run("extracts nested toolCall.id", func(t *testing.T) {
		ev, err := md.Parse(map[string]interface{}{
			"hookEventName": "PreToolUse",
			"toolCall": map[string]interface{}{
				"id":   "call-123",
				"name": "read_file",
			},
		})
		require.NoError(t, err)
		assert.Equal(t, hooks.EventToolStart, ev.Name)
		assert.Equal(t, "read_file", ev.Data.ToolName)
		assert.Equal(t, "call-123", ev.Data.ToolCallID)
	})

	t.Run("omitted toolCall.id leaves ToolCallID empty", func(t *testing.T) {
		ev, err := md.Parse(map[string]interface{}{
			"hookEventName": "PreToolUse",
			"toolCall": map[string]interface{}{
				"name": "read_file",
			},
		})
		require.NoError(t, err)
		assert.Equal(t, "read_file", ev.Data.ToolName)
		assert.Empty(t, ev.Data.ToolCallID)
	})

	t.Run("extracts top-level tool_call_id", func(t *testing.T) {
		ev, err := md.Parse(map[string]interface{}{
			"hookEventName": "TopLevelTool",
			"tool_name":     "Bash",
			"tool_call_id":  "top-456",
		})
		require.NoError(t, err)
		assert.Equal(t, "Bash", ev.Data.ToolName)
		assert.Equal(t, "top-456", ev.Data.ToolCallID)
	})
}
