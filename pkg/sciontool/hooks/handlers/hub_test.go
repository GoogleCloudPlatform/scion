/*
Copyright 2025 The Scion Authors.
*/

package handlers

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks/dialects"
	"github.com/GoogleCloudPlatform/scion/pkg/testutil"
)

// agentIdentityEnvKeys lists the agent identity variables scrubHubEnv clears
// in addition to testutil.HubEnvKeys(). SCION_HARNESS, SCION_PROJECT and
// SCION_PROJECT_ID are values the container sets ambiently; handlers stamp
// some of them onto telemetry, so leaving them set would make results depend
// on where the tests run.
var agentIdentityEnvKeys = []string{
	"SCION_HARNESS",
	"SCION_PROJECT",
	projectkeys.EnvProjectID,
}

// scrubHubEnv clears all Hub-related and agent identity environment
// variables for the duration of the test, preventing accidental
// communication with a real Hub, and leakage of the ambient agent's
// identity into results, when tests run inside an agent container.
// See issue #123.
func scrubHubEnv(t *testing.T) {
	t.Helper()
	testutil.ScrubHubEnv(t)
	for _, key := range agentIdentityEnvKeys {
		t.Setenv(key, "")
	}
}

// TestHubHandler_EventMapping tests that events are correctly mapped to Hub status updates.
func TestHubHandler_EventMapping(t *testing.T) {
	tests := []struct {
		name           string
		eventName      string
		eventData      hooks.EventData
		expectCall     bool
		expectedStatus string
	}{
		{
			name:           "session start sends working (running phase)",
			eventName:      hooks.EventSessionStart,
			expectCall:     true,
			expectedStatus: "working",
		},
		{
			name:           "prompt submit sends thinking",
			eventName:      hooks.EventPromptSubmit,
			expectCall:     true,
			expectedStatus: "thinking",
		},
		{
			name:           "agent start sends thinking",
			eventName:      hooks.EventAgentStart,
			expectCall:     true,
			expectedStatus: "thinking",
		},
		{
			name:           "tool start sends executing",
			eventName:      hooks.EventToolStart,
			eventData:      hooks.EventData{ToolName: "Bash"},
			expectCall:     true,
			expectedStatus: "executing",
		},
		{
			name:           "tool end sends thinking",
			eventName:      hooks.EventToolEnd,
			expectCall:     true,
			expectedStatus: "thinking",
		},
		{
			name:           "agent end sends working",
			eventName:      hooks.EventAgentEnd,
			expectCall:     true,
			expectedStatus: "working",
		},
		{
			name:           "notification sends waiting_for_input",
			eventName:      hooks.EventNotification,
			eventData:      hooks.EventData{Message: "What should I do?"},
			expectCall:     true,
			expectedStatus: "waiting_for_input",
		},
		{
			name:           "session end sends stopped",
			eventName:      hooks.EventSessionEnd,
			expectCall:     true,
			expectedStatus: "stopped",
		},
		{
			name:       "pre start does not send",
			eventName:  hooks.EventPreStart,
			expectCall: false,
		},
		{
			name:       "post start does not send",
			eventName:  hooks.EventPostStart,
			expectCall: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpHome := t.TempDir()
			t.Setenv("HOME", tmpHome)

			var receivedStatus string
			var mu sync.Mutex
			callCount := 0

			// Create test server
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				callCount++

				var payload map[string]interface{}
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Errorf("Failed to decode request body: %v", err)
					http.Error(w, "bad request", http.StatusBadRequest)
					return
				}

				// Status field carries backward-compat value
				if status, ok := payload["status"].(string); ok {
					receivedStatus = status
				}

				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{}`))
			}))
			defer server.Close()

			// Clear real Hub env, then point at the test server (issue #123).
			scrubHubEnv(t)
			t.Setenv("SCION_HUB_ENDPOINT", server.URL)
			t.Setenv("SCION_AUTH_TOKEN", "test-token")
			t.Setenv("SCION_AGENT_ID", "test-agent-id")

			// Create handler
			handler := NewHubHandler()
			if handler == nil {
				t.Fatal("Expected handler to be created, got nil")
			}

			// Process event
			event := &hooks.Event{
				Name: tt.eventName,
				Data: tt.eventData,
			}

			err := handler.Handle(event)
			if err != nil {
				t.Errorf("Handle returned error: %v", err)
			}

			mu.Lock()
			gotCalls := callCount
			gotStatus := receivedStatus
			mu.Unlock()

			if tt.expectCall {
				if gotCalls != 1 {
					t.Errorf("Expected 1 call, got %d", gotCalls)
				}
				if gotStatus != tt.expectedStatus {
					t.Errorf("Expected status %q, got %q", tt.expectedStatus, gotStatus)
				}
			} else {
				if gotCalls != 0 {
					t.Errorf("Expected no calls, got %d", gotCalls)
				}
			}
		})
	}
}

// TestHubHandler_StepCompletedPayloads verifies that a parent tool-end reports
// thinking/"Processing" while sub-agent tool-end, agent-end, and model-end
// continue to report working/"Ready".
func TestHubHandler_StepCompletedPayloads(t *testing.T) {
	tests := []struct {
		name         string
		event        *hooks.Event
		wantActivity string
		wantMessage  string
	}{
		{
			name:         "parent tool-end reports thinking/Processing",
			event:        &hooks.Event{Name: hooks.EventToolEnd},
			wantActivity: "thinking",
			wantMessage:  "Processing",
		},
		{
			name: "sub-agent tool-end reports working/Ready",
			event: &hooks.Event{
				Name:    hooks.EventToolEnd,
				Dialect: "claude",
				Data: hooks.EventData{
					SessionID: "parent-1",
					Raw:       map[string]interface{}{"agent_id": "child-1"},
				},
			},
			wantActivity: "working",
			wantMessage:  "Ready",
		},
		{
			name:         "agent-end reports working/Ready",
			event:        &hooks.Event{Name: hooks.EventAgentEnd},
			wantActivity: "working",
			wantMessage:  "Ready",
		},
		{
			name:         "model-end reports working/Ready",
			event:        &hooks.Event{Name: hooks.EventModelEnd},
			wantActivity: "working",
			wantMessage:  "Ready",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())

			var mu sync.Mutex
			var got map[string]interface{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var payload map[string]interface{}
				_ = json.NewDecoder(r.Body).Decode(&payload)
				mu.Lock()
				got = payload
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{}`))
			}))
			defer server.Close()

			scrubHubEnv(t)
			t.Setenv("SCION_HUB_ENDPOINT", server.URL)
			t.Setenv("SCION_AUTH_TOKEN", "test-token")
			t.Setenv("SCION_AGENT_ID", "test-agent-id")

			handler := NewHubHandler()
			if handler == nil {
				t.Fatal("Expected handler to be created, got nil")
			}

			if err := handler.Handle(tt.event); err != nil {
				t.Fatalf("Handle returned error: %v", err)
			}

			mu.Lock()
			defer mu.Unlock()
			if got["activity"] != tt.wantActivity {
				t.Errorf("activity = %v, want %q", got["activity"], tt.wantActivity)
			}
			if got["status"] != tt.wantActivity {
				t.Errorf("status = %v, want %q", got["status"], tt.wantActivity)
			}
			if got["message"] != tt.wantMessage {
				t.Errorf("message = %v, want %q", got["message"], tt.wantMessage)
			}
		})
	}
}

// TestHubHandler_NotConfigured tests that nil handler doesn't panic.
func TestHubHandler_NotConfigured(t *testing.T) {
	// Clear environment to ensure client is not configured (issue #123).
	scrubHubEnv(t)

	handler := NewHubHandler()
	if handler != nil {
		t.Error("Expected handler to be nil when not configured")
	}

	// Nil handler should not panic when Handle is called
	var nilHandler *HubHandler
	err := nilHandler.Handle(&hooks.Event{Name: hooks.EventSessionStart})
	if err != nil {
		t.Errorf("Nil handler returned error: %v", err)
	}
}

// TestHubHandler_ReportMethods tests the explicit report methods.
func TestHubHandler_ReportMethods(t *testing.T) {
	var receivedPayload map[string]interface{}
	var mu sync.Mutex

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		_ = json.NewDecoder(r.Body).Decode(&receivedPayload)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()

	// Clear real Hub env, then point at the test server (issue #123).
	scrubHubEnv(t)
	t.Setenv("SCION_HUB_ENDPOINT", server.URL)
	t.Setenv("SCION_AUTH_TOKEN", "test-token")
	t.Setenv("SCION_AGENT_ID", "test-agent-id")

	handler := NewHubHandler()
	if handler == nil {
		t.Fatal("Expected handler to be created")
	}

	t.Run("ReportWaitingForInput", func(t *testing.T) {
		mu.Lock()
		receivedPayload = nil
		mu.Unlock()

		err := handler.ReportWaitingForInput("What should I do?")
		if err != nil {
			t.Errorf("ReportWaitingForInput returned error: %v", err)
		}

		mu.Lock()
		defer mu.Unlock()
		if receivedPayload["status"] != "waiting_for_input" {
			t.Errorf("Expected status 'waiting_for_input', got %v", receivedPayload["status"])
		}
		if receivedPayload["activity"] != "waiting_for_input" {
			t.Errorf("Expected activity 'waiting_for_input', got %v", receivedPayload["activity"])
		}
		if receivedPayload["message"] != "What should I do?" {
			t.Errorf("Expected message 'What should I do?', got %v", receivedPayload["message"])
		}
	})

	t.Run("ReportTaskCompleted", func(t *testing.T) {
		mu.Lock()
		receivedPayload = nil
		mu.Unlock()

		err := handler.ReportTaskCompleted("Fixed the bug")
		if err != nil {
			t.Errorf("ReportTaskCompleted returned error: %v", err)
		}

		mu.Lock()
		defer mu.Unlock()
		if receivedPayload["status"] != "completed" {
			t.Errorf("Expected status 'completed', got %v", receivedPayload["status"])
		}
		if receivedPayload["activity"] != "completed" {
			t.Errorf("Expected activity 'completed', got %v", receivedPayload["activity"])
		}
		if receivedPayload["taskSummary"] != "Fixed the bug" {
			t.Errorf("Expected taskSummary 'Fixed the bug', got %v", receivedPayload["taskSummary"])
		}
	})
}

// TestHubHandler_StickyStatus tests that the Hub handler respects sticky activities.
// When the local activity (written by StatusHandler) is waiting_for_input or completed,
// non-new-work events should not overwrite it on the Hub.
func TestHubHandler_StickyStatus(t *testing.T) {
	tests := []struct {
		name           string
		localActivity  string // activity in agent-info.json
		eventName      string
		eventData      hooks.EventData
		expectCall     bool
		expectedStatus string
	}{
		{
			name:          "tool-end skipped when local activity is waiting_for_input",
			localActivity: "waiting_for_input",
			eventName:     hooks.EventToolEnd,
			expectCall:    false,
		},
		{
			name:          "tool-end skipped when local activity is completed",
			localActivity: "completed",
			eventName:     hooks.EventToolEnd,
			expectCall:    false,
		},
		{
			name:           "tool-end sends thinking when local activity is working",
			localActivity:  "working",
			eventName:      hooks.EventToolEnd,
			expectCall:     true,
			expectedStatus: "thinking",
		},
		{
			name:          "agent-end skipped when local activity is waiting_for_input",
			localActivity: "waiting_for_input",
			eventName:     hooks.EventAgentEnd,
			expectCall:    false,
		},
		{
			name:          "model-end skipped when local activity is completed",
			localActivity: "completed",
			eventName:     hooks.EventModelEnd,
			expectCall:    false,
		},
		{
			name:          "model-start skipped when local activity is waiting_for_input",
			localActivity: "waiting_for_input",
			eventName:     hooks.EventModelStart,
			expectCall:    false,
		},
		{
			name:          "model-start skipped when local activity is completed",
			localActivity: "completed",
			eventName:     hooks.EventModelStart,
			expectCall:    false,
		},
		{
			name:           "model-start sends thinking when local activity is working",
			localActivity:  "working",
			eventName:      hooks.EventModelStart,
			expectCall:     true,
			expectedStatus: "thinking",
		},
		{
			name:          "tool-start skipped when local activity is completed",
			localActivity: "completed",
			eventName:     hooks.EventToolStart,
			eventData:     hooks.EventData{ToolName: "Bash"},
			expectCall:    false,
		},
		{
			name:           "tool-start sends executing when local activity is working",
			localActivity:  "working",
			eventName:      hooks.EventToolStart,
			eventData:      hooks.EventData{ToolName: "Bash"},
			expectCall:     true,
			expectedStatus: "executing",
		},
		{
			name:           "prompt-submit always sends thinking (clears sticky waiting_for_input)",
			localActivity:  "waiting_for_input",
			eventName:      hooks.EventPromptSubmit,
			expectCall:     true,
			expectedStatus: "thinking",
		},
		{
			name:           "agent-start always sends thinking (clears sticky completed)",
			localActivity:  "completed",
			eventName:      hooks.EventAgentStart,
			expectCall:     true,
			expectedStatus: "thinking",
		},
		{
			name:           "session-start always sends working (clears sticky)",
			localActivity:  "waiting_for_input",
			eventName:      hooks.EventSessionStart,
			expectCall:     true,
			expectedStatus: "working",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Set up a temp dir with agent-info.json containing the local activity
			tmpDir := t.TempDir()
			info := map[string]interface{}{"activity": tt.localActivity}
			data, _ := json.Marshal(info)
			_ = os.WriteFile(tmpDir+"/agent-info.json", data, 0644)

			// Point HOME to the temp dir so readLocalActivity finds our file
			t.Setenv("HOME", tmpDir)

			var mu sync.Mutex
			callCount := 0
			var receivedStatus string

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				callCount++

				var payload map[string]interface{}
				_ = json.NewDecoder(r.Body).Decode(&payload)
				if s, ok := payload["status"].(string); ok {
					receivedStatus = s
				}
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{}`))
			}))
			defer server.Close()

			// Clear real Hub env, then point at the test server (issue #123).
			scrubHubEnv(t)
			t.Setenv("SCION_HUB_ENDPOINT", server.URL)
			t.Setenv("SCION_AUTH_TOKEN", "test-token")
			t.Setenv("SCION_AGENT_ID", "test-agent-id")

			handler := NewHubHandler()
			if handler == nil {
				t.Fatal("Expected handler to be created")
			}

			err := handler.Handle(&hooks.Event{
				Name: tt.eventName,
				Data: tt.eventData,
			})
			if err != nil {
				t.Errorf("Handle returned error: %v", err)
			}

			mu.Lock()
			gotCalls := callCount
			gotStatus := receivedStatus
			mu.Unlock()

			if tt.expectCall {
				if gotCalls != 1 {
					t.Errorf("Expected 1 call, got %d", gotCalls)
				}
				if gotStatus != tt.expectedStatus {
					t.Errorf("Expected status %q, got %q", tt.expectedStatus, gotStatus)
				}
			} else {
				if gotCalls != 0 {
					t.Errorf("Expected no calls, got %d", gotCalls)
				}
			}
		})
	}
}

// TestHubHandler_SessionStart_WirePayloadShape pins the exact wire body a
// real Claude SessionStart hook produces, end to end through the dialect and
// HubHandler (not a hand-built JSON literal). pkg/hub's since_create_ms
// start-time attribution (handlers_agent_lifecycle.go's updateAgentStatus)
// keys on exactly this phase/activity/message combination to recognize the
// harness's SessionStart report; if this shape ever changes, that hub-side
// match needs to change with it — this test is the tripwire for that.
func TestHubHandler_SessionStart_WirePayloadShape(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	var mu sync.Mutex
	var body []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		b, _ := io.ReadAll(r.Body)
		body = b
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()

	scrubHubEnv(t)
	t.Setenv("SCION_HUB_ENDPOINT", server.URL)
	t.Setenv("SCION_AUTH_TOKEN", "test-token")
	t.Setenv("SCION_AGENT_ID", "test-agent")

	handler := NewHubHandler()
	if handler == nil {
		t.Fatal("expected HubHandler to be created")
	}

	// Parse the raw Claude Code hook payload through the real dialect, the
	// same way cmd/sciontool/commands/hook.go does for a live SessionStart
	// invocation, rather than constructing a hooks.Event by hand.
	dialect := dialects.NewClaudeDialect()
	raw := map[string]interface{}{
		"hook_event_name": "SessionStart",
		"session_id":      "sess-123",
		"source":          "startup",
	}
	event, err := dialect.Parse(raw)
	if err != nil {
		t.Fatalf("dialect.Parse: %v", err)
	}
	if event.Name != hooks.EventSessionStart {
		t.Fatalf("dialect.Parse normalized SessionStart to %q, want %q", event.Name, hooks.EventSessionStart)
	}

	if err := handler.Handle(event); err != nil {
		t.Fatalf("Handle: %v", err)
	}

	mu.Lock()
	got := body
	mu.Unlock()

	var payload struct {
		Phase    string `json:"phase"`
		Activity string `json:"activity"`
		Message  string `json:"message"`
	}
	if err := json.Unmarshal(got, &payload); err != nil {
		t.Fatalf("unmarshal wire body %s: %v", got, err)
	}

	if payload.Phase != "running" || payload.Activity != "working" || payload.Message != "Session started" {
		t.Errorf("SessionStart wire payload = %+v, want phase=running activity=working message=%q (pkg/hub's since_create_ms match depends on this exact shape)",
			payload, "Session started")
	}
}

// TestHubHandler_ModeBehavior verifies behavior differences between local and hub modes.
func TestHubHandler_ModeBehavior(t *testing.T) {
	t.Run("local mode: HubHandler is nil", func(t *testing.T) {
		// Clear hub env vars to simulate local mode (issue #123).
		scrubHubEnv(t)

		handler := NewHubHandler()
		if handler != nil {
			t.Error("HubHandler should be nil in local mode (no hub configured)")
		}
	})

	t.Run("local mode: StatusHandler always writes agent-info.json", func(t *testing.T) {
		// Even without a hub, the StatusHandler must write to agent-info.json
		// for local observability (defense-in-depth).
		tmpHome := t.TempDir()
		t.Setenv("HOME", tmpHome)

		// Clear hub env to ensure local mode (issue #123).
		scrubHubEnv(t)

		statusHandler := NewStatusHandler()
		event := &hooks.Event{
			Name: hooks.EventSessionStart,
		}
		err := statusHandler.Handle(event)
		if err != nil {
			t.Fatalf("StatusHandler.Handle returned error: %v", err)
		}

		// Verify agent-info.json was written
		infoPath := tmpHome + "/agent-info.json"
		data, err := os.ReadFile(infoPath)
		if err != nil {
			t.Fatalf("agent-info.json should exist in local mode: %v", err)
		}

		var info map[string]interface{}
		if err := json.Unmarshal(data, &info); err != nil {
			t.Fatalf("agent-info.json should be valid JSON: %v", err)
		}
	})

	t.Run("hub mode: HubHandler is active and sends updates", func(t *testing.T) {
		tmpHome := t.TempDir()
		t.Setenv("HOME", tmpHome)

		callCount := 0
		var mu sync.Mutex

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			callCount++
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		}))
		defer server.Close()

		// Clear real Hub env, then point at the test server (issue #123).
		scrubHubEnv(t)
		t.Setenv("SCION_HUB_ENDPOINT", server.URL)
		t.Setenv("SCION_AUTH_TOKEN", "test-token")
		t.Setenv("SCION_AGENT_ID", "test-agent")

		handler := NewHubHandler()
		if handler == nil {
			t.Fatal("HubHandler should be non-nil when hub is configured")
		}

		event := &hooks.Event{
			Name: hooks.EventSessionStart,
		}
		err := handler.Handle(event)
		if err != nil {
			t.Fatalf("Handle returned error: %v", err)
		}

		mu.Lock()
		got := callCount
		mu.Unlock()
		if got != 1 {
			t.Errorf("Expected 1 hub API call, got %d", got)
		}
	})

	t.Run("hub mode: StatusHandler still writes agent-info.json", func(t *testing.T) {
		// In hub mode, StatusHandler should still write locally for defense-in-depth.
		tmpHome := t.TempDir()
		t.Setenv("HOME", tmpHome)

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		}))
		defer server.Close()

		// Clear real Hub env, then point at the test server (issue #123).
		scrubHubEnv(t)
		t.Setenv("SCION_HUB_ENDPOINT", server.URL)
		t.Setenv("SCION_AUTH_TOKEN", "test-token")
		t.Setenv("SCION_AGENT_ID", "test-agent")

		statusHandler := NewStatusHandler()
		event := &hooks.Event{
			Name: hooks.EventSessionStart,
		}
		err := statusHandler.Handle(event)
		if err != nil {
			t.Fatalf("StatusHandler.Handle returned error: %v", err)
		}

		// Verify agent-info.json was still written (defense-in-depth)
		infoPath := tmpHome + "/agent-info.json"
		data, err := os.ReadFile(infoPath)
		if err != nil {
			t.Fatalf("agent-info.json should exist even in hub mode: %v", err)
		}

		var info map[string]interface{}
		if err := json.Unmarshal(data, &info); err != nil {
			t.Fatalf("agent-info.json should be valid JSON: %v", err)
		}
	})
}

// fakeHub is a test Hub that mirrors the real hub's outbound-message
// contract: a request naming no addressee (recipient, recipient_id or
// conversation_ref) is rejected with 400, as resolveOutboundRouting does.
// GET /api/v1/agents/{id} returns the configured creator attribution.
// outboundStatus, when set, scripts the status (and Retry-After) of
// successive outbound-message requests before falling back to 200.
// fakeHub records the requests a HubHandler makes.
type fakeHub struct {
	t *testing.T

	mu            sync.Mutex
	outboundCalls int
	selfCalls     int
	statusCalls   int
}

func (f *fakeHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/agents/test-agent-id":
		f.selfCalls++
		_, _ = w.Write([]byte(`{"id":"test-agent-id"}`))
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/agents/test-agent-id/outbound-message":
		f.outboundCalls++
		_, _ = w.Write([]byte(`{}`))
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/agents/test-agent-id/status":
		f.statusCalls++
		_, _ = w.Write([]byte(`{}`))
	default:
		f.t.Errorf("fakeHub: unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

// start points the hub client env at f and returns a HubHandler.
func (f *fakeHub) start() *HubHandler {
	f.t.Helper()
	f.t.Setenv("HOME", f.t.TempDir())
	server := httptest.NewServer(f)
	f.t.Cleanup(server.Close)

	// Clear real Hub env, then point at the test server (issue #123).
	scrubHubEnv(f.t)
	f.t.Setenv("SCION_HUB_ENDPOINT", server.URL)
	f.t.Setenv("SCION_AUTH_TOKEN", "test-token")
	f.t.Setenv("SCION_AGENT_ID", "test-agent-id")

	handler := NewHubHandler()
	if handler == nil {
		f.t.Fatal("Expected handler to be created")
	}
	return handler
}

// TestHubHandler_AgentEndSendsNoMessage verifies that an end-of-turn event
// carrying the assistant's final text only updates status: the hook no
// longer mirrors end-of-turn text to the hub as a message.
func TestHubHandler_AgentEndSendsNoMessage(t *testing.T) {
	fh := &fakeHub{t: t}
	handler := fh.start()

	payload := map[string]interface{}{
		"hook_event_name":        "Stop",
		"session_id":             "s1",
		"last_assistant_message": "Here is the final answer.",
	}
	event, err := dialects.NewClaudeDialect().Parse(payload)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if event.Name != hooks.EventAgentEnd {
		t.Fatalf("expected %s, got %s", hooks.EventAgentEnd, event.Name)
	}
	if err := handler.Handle(event); err != nil {
		t.Fatalf("Handle returned error: %v", err)
	}

	fh.mu.Lock()
	defer fh.mu.Unlock()
	if fh.outboundCalls != 0 || fh.selfCalls != 0 {
		t.Errorf("expected no outbound message or self lookup, got outbound=%d self=%d",
			fh.outboundCalls, fh.selfCalls)
	}
	if fh.statusCalls != 1 {
		t.Errorf("expected 1 status update, got %d", fh.statusCalls)
	}
}

// TestTruncateMessage tests the truncation helper function.
func TestTruncateMessage(t *testing.T) {
	tests := []struct {
		input    string
		maxLen   int
		expected string
	}{
		{"short", 10, "short"},
		{"exactly10!", 10, "exactly10!"},
		{"this is a longer message", 10, "this is..."},
		{"", 10, ""},
		// "é" is two bytes; a byte cut at 7 would split it.
		{"abcdefé-tail", 10, "abcdef..."},
		{"日本語のメッセージ", 10, "日本..."},
	}

	for _, tt := range tests {
		result := truncateMessage(tt.input, tt.maxLen)
		if result != tt.expected {
			t.Errorf("truncateMessage(%q, %d) = %q, want %q", tt.input, tt.maxLen, result, tt.expected)
		}
	}
}

// TestHubHandler_WaitingDefaultMessage checks the default status message
// sent for waiting_for_input, which the web UI shows as "Waiting on
// Parent". Only the display text is asserted here; the activity value
// stays waiting_for_input.
func TestHubHandler_WaitingDefaultMessage(t *testing.T) {
	tests := []struct {
		name        string
		event       hooks.Event
		wantMessage string
	}{
		{
			name:        "notification without message",
			event:       hooks.Event{Name: hooks.EventNotification},
			wantMessage: "Waiting on parent",
		},
		{
			name: "notification with message keeps detail",
			event: hooks.Event{
				Name: hooks.EventNotification,
				Data: hooks.EventData{Message: "What should I do?"},
			},
			wantMessage: "What should I do?",
		},
		{
			name: "claude AskUserQuestion",
			event: hooks.Event{
				Name:    hooks.EventToolStart,
				Dialect: "claude",
				Data:    hooks.EventData{ToolName: "AskUserQuestion"},
			},
			wantMessage: "Waiting on parent",
		},
		{
			name: "claude ExitPlanMode",
			event: hooks.Event{
				Name:    hooks.EventToolStart,
				Dialect: "claude",
				Data:    hooks.EventData{ToolName: "ExitPlanMode"},
			},
			wantMessage: "Waiting for plan approval",
		},
		{
			name: "antigravity ask_question",
			event: hooks.Event{
				Name:    hooks.EventToolStart,
				Dialect: "antigravity",
				Data:    hooks.EventData{ToolName: "ask_question"},
			},
			wantMessage: "Waiting on parent",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())

			var payload map[string]interface{}
			var mu sync.Mutex
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				_ = json.NewDecoder(r.Body).Decode(&payload)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{}`))
			}))
			defer server.Close()

			scrubHubEnv(t)
			t.Setenv("SCION_HUB_ENDPOINT", server.URL)
			t.Setenv("SCION_AUTH_TOKEN", "test-token")
			t.Setenv("SCION_AGENT_ID", "test-agent-id")

			handler := NewHubHandler()
			if handler == nil {
				t.Fatal("Expected handler to be created")
			}
			event := tt.event
			if err := handler.Handle(&event); err != nil {
				t.Fatalf("Handle returned error: %v", err)
			}

			mu.Lock()
			defer mu.Unlock()
			if payload["activity"] != "waiting_for_input" {
				t.Errorf("activity = %v, want waiting_for_input", payload["activity"])
			}
			if payload["message"] != tt.wantMessage {
				t.Errorf("message = %v, want %q", payload["message"], tt.wantMessage)
			}
		})
	}
}

// claudeSessionStart parses a claude SessionStart hook payload with source
// through the real dialect. An empty source leaves the field out.
func claudeSessionStart(t *testing.T, source string) *hooks.Event {
	t.Helper()
	raw := map[string]interface{}{
		"hook_event_name": "SessionStart",
		"session_id":      "sess-123",
	}
	if source != "" {
		raw["source"] = source
	}
	event, err := dialects.NewClaudeDialect().Parse(raw)
	if err != nil {
		t.Fatalf("dialect.Parse: %v", err)
	}
	if event.Name != hooks.EventSessionStart || event.Data.Source != source {
		t.Fatalf("dialect.Parse = %q source %q, want %q source %q", event.Name, event.Data.Source, hooks.EventSessionStart, source)
	}
	return event
}

// sessionStartStep runs one event through the StatusHandler and then the
// HubHandler (the hook process order) and returns the Hub updates this
// event sent and the local agent-info.json afterwards.
func sessionStartStep(t *testing.T, sh *StatusHandler, hh *HubHandler, sent func() []hubReport, event *hooks.Event) ([]hubReport, map[string]interface{}) {
	t.Helper()
	before := len(sent())
	if err := sh.Handle(event); err != nil {
		t.Fatalf("StatusHandler.Handle: %v", err)
	}
	if err := hh.Handle(event); err != nil {
		t.Fatalf("HubHandler.Handle: %v", err)
	}
	return sent()[before:], readAgentInfoMap(t, sh.StatusPath)
}

func TestHubHandler_AntigravitySubagentIsolation(t *testing.T) {
	t.Run("subagent events skip hub updates while parent holds sticky state", func(t *testing.T) {
		for _, raw := range []string{"PreToolUse", "PostToolUse", "PreInvocation", "PostInvocation", "Stop"} {
			t.Run(raw, func(t *testing.T) {
				sh, hh, sent := claudeHubSetup(t)
				parentHeldHold(t, sh, "ask_user")

				got, info := parentHeldStep(t, sh, hh, sent, antigravityEvent(t, raw, antigravitySubConvID, antigravityRootConvID, nil))
				if len(got) != 0 {
					t.Errorf("subagent %s sent unexpected hub updates: %v", raw, got)
				}
				if info["activity"] != "waiting_for_input" {
					t.Errorf("subagent %s overwrote activity to %v", raw, info["activity"])
				}
			})
		}
	})

	t.Run("subagent PreToolUse does not clear unmarked waiting_for_input while parent PreToolUse does", func(t *testing.T) {
		sh, hh, sent := claudeHubSetup(t)
		parentHeldHold(t, sh, "waiting_for_input")

		got, info := parentHeldStep(t, sh, hh, sent, antigravityEvent(t, "PreToolUse", antigravitySubConvID, antigravityRootConvID, nil))
		if len(got) != 0 {
			t.Errorf("subagent PreToolUse sent unexpected hub updates: %v", got)
		}
		if info["activity"] != "waiting_for_input" {
			t.Errorf("subagent PreToolUse overwrote activity to %v", info["activity"])
		}

		got, info = parentHeldStep(t, sh, hh, sent, antigravityEvent(t, "PreToolUse", antigravityRootConvID, antigravityRootConvID, nil))
		if len(got) != 1 || got[0] != "executing" {
			t.Errorf("parent PreToolUse hub updates = %v, want [executing]", got)
		}
		if info["activity"] != "executing" {
			t.Errorf("parent PreToolUse activity = %v, want executing", info["activity"])
		}
	})

	t.Run("subagent error stop sends no harness_error to hub while parent error stop does", func(t *testing.T) {
		sh, hh, sent := claudeHubSetup(t)
		parentHeldHold(t, sh, "blocked")

		subErr := antigravityEvent(t, "Stop", antigravitySubConvID, antigravityRootConvID, map[string]interface{}{
			"terminationReason": "ERROR",
			"error":             "Error 400, Message: FAILED_PRECONDITION",
			"fullyIdle":         true,
		})
		got, info := parentHeldStep(t, sh, hh, sent, subErr)
		if len(got) != 0 {
			t.Errorf("subagent error Stop sent unexpected hub updates: %v", got)
		}
		if info["activity"] != "blocked" {
			t.Errorf("subagent error Stop overwrote blocked activity to %v", info["activity"])
		}

		parentErr := antigravityEvent(t, "Stop", antigravityRootConvID, antigravityRootConvID, map[string]interface{}{
			"terminationReason": "ERROR",
			"error":             "Error 400, Message: FAILED_PRECONDITION",
			"fullyIdle":         true,
		})
		got, info = parentHeldStep(t, sh, hh, sent, parentErr)
		if len(got) != 1 || got[0] != "harness_error" {
			t.Errorf("parent error Stop hub updates = %v, want [harness_error]", got)
		}
		if info["activity"] != "harness_error" {
			t.Errorf("parent error Stop activity = %v, want harness_error", info["activity"])
		}
	})

	t.Run("parent stop fullyIdle releases subagent wait and reports working to hub", func(t *testing.T) {
		sh, hh, sent := claudeHubSetup(t)
		if err := sh.setWaitingFromNotificationFor(antigravitySubConvID); err != nil {
			t.Fatalf("setWaitingFromNotificationFor: %v", err)
		}

		parentNotIdle := antigravityEvent(t, "Stop", antigravityRootConvID, antigravityRootConvID, map[string]interface{}{
			"fullyIdle": false,
		})
		got, info := parentHeldStep(t, sh, hh, sent, parentNotIdle)
		if len(got) != 0 {
			t.Errorf("parent Stop (fullyIdle=false) sent unexpected hub updates: %v", got)
		}
		if info["activity"] != "waiting_for_input" {
			t.Errorf("parent Stop (fullyIdle=false) activity = %v, want waiting_for_input", info["activity"])
		}

		parentFullyIdle := antigravityEvent(t, "Stop", antigravityRootConvID, antigravityRootConvID, map[string]interface{}{
			"fullyIdle": true,
		})
		got, info = parentHeldStep(t, sh, hh, sent, parentFullyIdle)
		if len(got) != 1 || got[0] != "working" {
			t.Errorf("parent Stop (fullyIdle=true) hub updates = %v, want [working]", got)
		}
		if info["activity"] != "working" {
			t.Errorf("parent Stop (fullyIdle=true) activity = %v, want working", info["activity"])
		}
	})

	t.Run("legacy parent events without rootConversationId report normally", func(t *testing.T) {
		sh, hh, sent := claudeHubSetup(t)
		parentHeldHold(t, sh, "working")

		steps := []struct {
			raw  string
			want string
		}{
			{"PreInvocation", "thinking"},
			{"PreToolUse", "executing"},
			{"PostToolUse", "thinking"},
			{"Stop", "working"},
		}
		for _, tc := range steps {
			got, info := parentHeldStep(t, sh, hh, sent, antigravityEvent(t, tc.raw, antigravityRootConvID, "", nil))
			if len(got) != 1 || got[0] != tc.want {
				t.Errorf("legacy parent %s hub updates = %v, want [%s]", tc.raw, got, tc.want)
			}
			if info["activity"] != tc.want {
				t.Errorf("legacy parent %s activity = %v, want %s", tc.raw, info["activity"], tc.want)
			}
		}
	})
}

func TestHubHandler_AntigravityPostInvocationNoReadyFlash(t *testing.T) {
	post := func(t *testing.T) *hooks.Event {
		return antigravityEvent(t, "PostInvocation", antigravityRootConvID, antigravityRootConvID, nil)
	}
	for _, mid := range []string{"thinking", "executing"} {
		t.Run("mid-turn "+mid+" is kept", func(t *testing.T) {
			sh, hh, sent := claudeHubSetup(t)
			parentHeldHold(t, sh, mid)
			got, info := parentHeldStep(t, sh, hh, sent, post(t))
			if len(got) != 0 {
				t.Errorf("PostInvocation sent hub updates %v, want none", got)
			}
			if info["activity"] != mid {
				t.Errorf("activity = %v, want %s", info["activity"], mid)
			}
		})
	}
	t.Run("clears harness_error to working", func(t *testing.T) {
		sh, hh, sent := claudeHubSetup(t)
		parentHeldHold(t, sh, "harness_error")
		got, info := parentHeldStep(t, sh, hh, sent, post(t))
		if len(got) != 1 || got[0] != "working" || info["activity"] != "working" {
			t.Errorf("got %v / %v, want [working] / working", got, info["activity"])
		}
	})
	t.Run("Stop owns the end-of-turn working", func(t *testing.T) {
		sh, hh, sent := claudeHubSetup(t)
		parentHeldHold(t, sh, "thinking")
		parentHeldStep(t, sh, hh, sent, post(t))
		got, _ := parentHeldStep(t, sh, hh, sent, antigravityEvent(t, "Stop", antigravityRootConvID, antigravityRootConvID, nil))
		if len(got) != 1 || got[0] != "working" {
			t.Errorf("Stop hub updates = %v, want [working]", got)
		}
	})
	t.Run("other harnesses' model-end still reports working", func(t *testing.T) {
		for _, dialect := range []string{"claude", "codex", "gemini"} {
			sh, hh, sent := claudeHubSetup(t)
			parentHeldHold(t, sh, "thinking")
			ev := &hooks.Event{Name: hooks.EventModelEnd, Dialect: dialect, Data: hooks.EventData{SessionID: "s"}}
			got, info := parentHeldStep(t, sh, hh, sent, ev)
			if len(got) != 1 || got[0] != "working" || info["activity"] != "working" {
				t.Errorf("%s model-end = %v / %v, want [working] / working", dialect, got, info["activity"])
			}
		}
	})
}

func TestHubHandler_AntigravityStopReason(t *testing.T) {
	stop := func(t *testing.T, reason string) *hooks.Event {
		return antigravityEvent(t, "Stop", antigravityRootConvID, antigravityRootConvID, map[string]interface{}{"terminationReason": reason})
	}
	for reason, want := range map[string]string{
		"MAX_TOKEN_BUDGET_EXCEEDED": "Stopped: token budget exceeded",
		"MAX_INVOCATIONS":           "Stopped: max invocations reached",
		"MAX_FORCED_INVOCATIONS":    "Stopped: max forced invocations reached",
		"USER_CANCELED":             "Stopped: canceled by user",
		"TERMINAL_CUSTOM_HOOK":      "Stopped: terminated by hook",
		"NO_TOOL_CALL":              "",
	} {
		if got := antigravityStopMessage(stop(t, reason)); got != want {
			t.Errorf("antigravityStopMessage(%s) = %q, want %q", reason, got, want)
		}
	}
	// Other dialects never get an Antigravity stop message.
	if got := antigravityStopMessage(&hooks.Event{Name: hooks.EventAgentEnd, Dialect: "claude", Data: hooks.EventData{Reason: "USER_CANCELED"}}); got != "" {
		t.Errorf("claude stop message = %q, want empty", got)
	}

	// A non-normal reason replaces the generic "Ready"; a normal one keeps it.
	for reason, want := range map[string]string{
		"USER_CANCELED": "Stopped: canceled by user",
		"NO_TOOL_CALL":  "Ready",
	} {
		sh, hh, reports := hubRecorderSetup(t)
		parentHeldHold(t, sh, "thinking")
		ev := stop(t, reason)
		if err := sh.Handle(ev); err != nil {
			t.Fatal(err)
		}
		if err := hh.Handle(ev); err != nil {
			t.Fatal(err)
		}
		got := reports()
		if len(got) != 1 || got[0].Activity != "working" || got[0].Message != want {
			t.Errorf("%s hub reports = %+v, want one working %q", reason, got, want)
		}
	}
}
