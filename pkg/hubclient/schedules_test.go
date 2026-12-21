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

package hubclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"
)

func TestSchedule_JSON(t *testing.T) {
	t.Run("unmarshal legacy groveId field is not honored", func(t *testing.T) {
		jsonData := `{"id": "sc1", "groveId": "p1"}`
		var s Schedule
		if err := json.Unmarshal([]byte(jsonData), &s); err != nil {
			t.Fatalf("Unmarshal failed: %v", err)
		}
		if s.ProjectID != "" {
			t.Errorf("ProjectID = %q, want empty (legacy groveId must not be honored)", s.ProjectID)
		}
	})

	t.Run("marshal emits only canonical fields", func(t *testing.T) {
		s := Schedule{ID: "sc1", ProjectID: "p1"}
		data, err := json.Marshal(s)
		if err != nil {
			t.Fatalf("Marshal failed: %v", err)
		}

		var m map[string]interface{}
		if err := json.Unmarshal(data, &m); err != nil {
			t.Fatalf("Unmarshal back failed: %v", err)
		}

		if m["projectId"] != "p1" {
			t.Errorf("projectId = %v, want %q", m["projectId"], "p1")
		}
		if _, ok := m["groveId"]; ok {
			t.Errorf("legacy 'groveId' key present in marshal output, want absent: %v", m["groveId"])
		}
	})
}

func TestScheduleService_ExecRoundTrip(t *testing.T) {
	exitZero := 0
	dur := int64(310)
	outBytes := int64(128)
	startedAt := time.Date(2026, 11, 15, 9, 0, 0, 0, time.UTC)
	finishedAt := time.Date(2026, 11, 15, 9, 0, 1, 0, time.UTC)

	var gotCreateBody map[string]any

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/schedules":
			if err := json.NewDecoder(r.Body).Decode(&gotCreateBody); err != nil {
				t.Fatalf("decode create body: %v", err)
			}
			_ = json.NewEncoder(w).Encode(Schedule{
				ID:        "sch-1",
				ProjectID: "proj-1",
				Name:      "nightly-gc",
				CronExpr:  "0 3 * * *",
				EventType: "exec",
				Status:    "active",
				Payload:   `{"agentId":"a-1","agentName":"worker","command":["/usr/local/bin/gc","--dry-run"],"timeoutSeconds":300}`,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/schedules/sch-1/history":
			_ = json.NewEncoder(w).Encode(ListScheduledEventsResponse{
				Events: []ScheduledEvent{
					{
						ID:         "evt-h1",
						ProjectID:  "proj-1",
						ScheduleID: "sch-1",
						EventType:  "exec",
						Status:     "fired",
						ExecSummary: &ExecSummary{
							Outcome:     "ok",
							ExitCode:    &exitZero,
							DurationMS:  &dur,
							OutputBytes: &outBytes,
							StartedAt:   startedAt,
							FinishedAt:  &finishedAt,
						},
					},
				},
				TotalCount: 1,
				ServerTime: finishedAt,
			})
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	c, err := New(server.URL)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	svc := c.Schedules("proj-1")

	created, err := svc.Create(context.Background(), &CreateScheduleRequest{
		Name:           "nightly-gc",
		CronExpr:       "0 3 * * *",
		EventType:      "exec",
		AgentName:      "worker",
		Command:        []string{"/usr/local/bin/gc", "--dry-run"},
		TimeoutSeconds: 300,
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if created.ID != "sch-1" || created.EventType != "exec" {
		t.Errorf("unexpected created schedule: %+v", created)
	}
	wantCreateCmd := []any{"/usr/local/bin/gc", "--dry-run"}
	if !reflect.DeepEqual(gotCreateBody["command"], wantCreateCmd) {
		t.Errorf("create command = %v, want %v", gotCreateBody["command"], wantCreateCmd)
	}
	if gotCreateBody["timeoutSeconds"] != float64(300) {
		t.Errorf("create timeoutSeconds = %v, want 300", gotCreateBody["timeoutSeconds"])
	}

	hist, err := svc.History(context.Background(), "sch-1", nil)
	if err != nil {
		t.Fatalf("History failed: %v", err)
	}
	if len(hist.Events) != 1 || hist.Events[0].ExecSummary == nil {
		t.Fatalf("expected 1 history event with ExecSummary, got %+v", hist.Events)
	}
	if hist.Events[0].ExecSummary.Outcome != "ok" || *hist.Events[0].ExecSummary.ExitCode != 0 {
		t.Errorf("unexpected history ExecSummary: %+v", hist.Events[0].ExecSummary)
	}
}

func TestScheduleService_Run(t *testing.T) {
	now := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)

	t.Run("200 OK synchronous message run", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/api/v1/projects/proj-1/schedules/sch-1/run" {
				t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(ScheduledEvent{
				ID:         "evt-1",
				ProjectID:  "proj-1",
				ScheduleID: "sch-1",
				EventType:  "message",
				Status:     "fired",
				Manual:     true,
				FireAt:     now,
				FiredAt:    &now,
			})
		}))
		defer server.Close()

		c, err := New(server.URL)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		evt, err := c.Schedules("proj-1").Run(context.Background(), "sch-1")
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if evt.ID != "evt-1" || evt.Status != "fired" || !evt.Manual {
			t.Errorf("unexpected event: %+v", evt)
		}
	})

	t.Run("202 Accepted detached exec run", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/api/v1/projects/proj-1/schedules/sch-2/run" {
				t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(ScheduledEvent{
				ID:         "evt-2",
				ProjectID:  "proj-1",
				ScheduleID: "sch-2",
				EventType:  "exec",
				Status:     "fired",
				Manual:     true,
				FireAt:     now,
				FiredAt:    &now,
			})
		}))
		defer server.Close()

		c, err := New(server.URL)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		evt, err := c.Schedules("proj-1").Run(context.Background(), "sch-2")
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if evt.ID != "evt-2" || evt.EventType != "exec" || !evt.Manual {
			t.Errorf("unexpected event: %+v", evt)
		}
	})

	t.Run("403 forbidden error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":"forbidden","message":"Insufficient permissions"}}`))
		}))
		defer server.Close()

		c, err := New(server.URL)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_, err = c.Schedules("proj-1").Run(context.Background(), "sch-3")
		if err == nil {
			t.Fatal("expected error for 403 response")
		}
	})
}

func TestScheduleService_UpdateWake(t *testing.T) {
	var bodies []map[string]any

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch || r.URL.Path != "/api/v1/projects/proj-1/schedules/sch-1" {
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode patch body: %v", err)
		}
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(Schedule{
			ID:        "sch-1",
			ProjectID: "proj-1",
			EventType: "exec",
			Status:    "active",
		})
	}))
	defer server.Close()

	c, err := New(server.URL)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	svc := c.Schedules("proj-1")

	wakeTrue := true
	if _, err := svc.Update(context.Background(), "sch-1", &UpdateScheduleRequest{Wake: &wakeTrue}); err != nil {
		t.Fatalf("Update(wake=true) failed: %v", err)
	}

	wakeFalse := false
	if _, err := svc.Update(context.Background(), "sch-1", &UpdateScheduleRequest{Wake: &wakeFalse}); err != nil {
		t.Fatalf("Update(wake=false) failed: %v", err)
	}

	if _, err := svc.Update(context.Background(), "sch-1", &UpdateScheduleRequest{Name: "renamed"}); err != nil {
		t.Fatalf("Update(wake=nil) failed: %v", err)
	}

	if len(bodies) != 3 {
		t.Fatalf("got %d PATCH requests, want 3", len(bodies))
	}
	if bodies[0]["wake"] != true {
		t.Errorf("patch[0] wake = %v, want true", bodies[0]["wake"])
	}
	if v, ok := bodies[1]["wake"]; !ok || v != false {
		t.Errorf("patch[1] wake = %v (present=%v), want explicit false", v, ok)
	}
	if _, ok := bodies[2]["wake"]; ok {
		t.Errorf("patch[2] wake unexpectedly present when nil: %v", bodies[2])
	}
}
