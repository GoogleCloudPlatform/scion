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

package runtimebroker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

// suspenderRuntime is a MockRuntime with the optional runtime.Suspender
// capability. supported is what SuspendSupported reports.
type suspenderRuntime struct {
	*runtime.MockRuntime
	supported  bool
	suspendErr error

	mu       sync.Mutex
	suspends []runtime.RunRef
}

func (r *suspenderRuntime) SuspendSupported() bool { return r.supported }

func (r *suspenderRuntime) Suspend(_ context.Context, ref runtime.RunRef) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.suspends = append(r.suspends, ref)
	return r.suspendErr
}

func (r *suspenderRuntime) Resume(context.Context, runtime.RunRef) error { return nil }

func (r *suspenderRuntime) suspendCalls() []runtime.RunRef {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]runtime.RunRef(nil), r.suspends...)
}

var _ runtime.Suspender = (*suspenderRuntime)(nil)

// devEntryRuntime returns a MockRuntime named name that lists one "dev"
// entry of projectID, with containerID and run runID, and records Stops.
func devEntryRuntime(name, containerID, runID, projectID string, stops *stopRecorder) *runtime.MockRuntime {
	return &runtime.MockRuntime{
		NameFunc: func() string { return name },
		ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) {
			return []api.AgentInfo{{
				Name:        "dev",
				ContainerID: containerID,
				RunID:       runID,
				Phase:       "running",
				Labels: map[string]string{
					"scion.name":               "dev",
					projectkeys.LabelProjectID: projectID,
					api.LabelRunID:             runID,
				},
			}}, nil
		},
		StopFunc: stops.stop,
	}
}

// newBrokerWithDefault returns a broker whose default runtime is rt.
func newBrokerWithDefault(t *testing.T, rt runtime.Runtime) *Server {
	t.Helper()
	mgr := agent.NewManager(rt)
	t.Cleanup(mgr.Close)
	return New(DefaultServerConfig(), mgr, rt, config.RuntimeBuildRecord{})
}

// doAction sends POST /api/v1/agents/dev/<action>[?runId=runID] through
// handleAgentAction, as the router does.
func doAction(srv *Server, action, runID string) *httptest.ResponseRecorder {
	path := "/api/v1/agents/dev/" + action
	if runID != "" {
		path += "?runId=" + runID
	}
	w := httptest.NewRecorder()
	srv.handleAgentAction(w, httptest.NewRequest(http.MethodPost, path, nil), "dev", stopLookupProjectID, action)
	return w
}

func assertNativeSuspend(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s, want 200", w.Code, w.Body.String())
	}
	var body map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %q: %v", w.Body.String(), err)
	}
	if len(body) != 1 || body["suspendMode"] != "native" {
		t.Fatalf("body = %v, want {\"suspendMode\":\"native\"}", body)
	}
}

// A run-scoped suspend on a native-suspend runtime checkpoints the resolved
// entry with the requested run, and never stops it.
func TestSuspend_NativeSuspender_RunScoped(t *testing.T) {
	stops := &stopRecorder{}
	rt := &suspenderRuntime{MockRuntime: devEntryRuntime("substrate", "c-dev", "run-1", stopLookupProjectID, stops), supported: true}
	srv := newBrokerWithDefault(t, rt)

	w := doAction(srv, api.AgentActionSuspend, "run-1")
	assertNativeSuspend(t, w)
	got := rt.suspendCalls()
	if len(got) != 1 || got[0].ID != "c-dev" || got[0].RunID != "run-1" {
		t.Fatalf("Suspend calls = %+v, want one {ID:c-dev RunID:run-1}", got)
	}
	if s := stops.calls(); len(s) != 0 {
		t.Errorf("Stop calls = %v, want none", s)
	}
}

// A legacy suspend (no runId) checkpoints the resolved entry with that
// entry's own run, as a legacy stop does.
func TestSuspend_NativeSuspender_Legacy(t *testing.T) {
	stops := &stopRecorder{}
	rt := &suspenderRuntime{MockRuntime: devEntryRuntime("substrate", "c-dev", "run-1", stopLookupProjectID, stops), supported: true}
	srv := newBrokerWithDefault(t, rt)

	assertNativeSuspend(t, doAction(srv, api.AgentActionSuspend, ""))
	if got := rt.suspendCalls(); len(got) != 1 || got[0].ID != "c-dev" || got[0].RunID != "run-1" {
		t.Fatalf("Suspend calls = %+v, want one {ID:c-dev RunID:run-1}", got)
	}
}

// On a broker with no native suspender (docker-like), POST /suspend is
// POST /stop: same status, headers and bytes, and the entry is stopped.
// A runtime that implements Suspender but reports SuspendSupported false
// is the same.
func TestSuspend_NoNativeSuspender_ByteIdenticalToStop(t *testing.T) {
	for _, tc := range []struct {
		name  string
		runID string
		newRT func(stops *stopRecorder) runtime.Runtime
	}{
		{"docker legacy", "", func(s *stopRecorder) runtime.Runtime {
			return devEntryRuntime("docker", "c-dev", "run-1", stopLookupProjectID, s)
		}},
		{"docker run-scoped", "run-1", func(s *stopRecorder) runtime.Runtime {
			return devEntryRuntime("docker", "c-dev", "run-1", stopLookupProjectID, s)
		}},
		{"docker run mismatch", "run-2", func(s *stopRecorder) runtime.Runtime {
			return devEntryRuntime("docker", "c-dev", "run-1", stopLookupProjectID, s)
		}},
		{"docker other project", "", func(s *stopRecorder) runtime.Runtime {
			return devEntryRuntime("docker", "c-dev", "run-1", "11111111-2222-3333-4444-555555555555", s)
		}},
		{"suspender unsupported", "run-1", func(s *stopRecorder) runtime.Runtime {
			return &suspenderRuntime{MockRuntime: devEntryRuntime("substrate", "c-dev", "run-1", stopLookupProjectID, s)}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stopStops, suspendStops := &stopRecorder{}, &stopRecorder{}
			stopSrv := newBrokerWithDefault(t, tc.newRT(stopStops))
			suspendRT := tc.newRT(suspendStops)
			suspendSrv := newBrokerWithDefault(t, suspendRT)

			stopW := doAction(stopSrv, api.AgentActionStop, tc.runID)
			suspendW := doAction(suspendSrv, api.AgentActionSuspend, tc.runID)
			if suspendW.Code != stopW.Code {
				t.Errorf("suspend status=%d, stop status=%d", suspendW.Code, stopW.Code)
			}
			if suspendW.Body.String() != stopW.Body.String() {
				t.Errorf("suspend body=%q, stop body=%q", suspendW.Body.String(), stopW.Body.String())
			}
			if g, w := suspendW.Header().Get("Content-Type"), stopW.Header().Get("Content-Type"); g != w {
				t.Errorf("suspend Content-Type=%q, stop Content-Type=%q", g, w)
			}
			if g, w := suspendStops.calls(), stopStops.calls(); len(g) != len(w) {
				t.Errorf("suspend Stop calls=%v, stop Stop calls=%v", g, w)
			}
			if sr, ok := suspendRT.(*suspenderRuntime); ok && len(sr.suspendCalls()) != 0 {
				t.Errorf("Suspend called %+v on an unsupported suspender", sr.suspendCalls())
			}
		})
	}
}

// A suspend is project-scoped and run-checked like a stop: an entry of
// another project is not found (the stop's idempotent 202, no suspendMode),
// and a runId the entry does not hold answers 404; neither is suspended.
func TestSuspend_NativeSuspender_ScopingAndRunMismatch(t *testing.T) {
	t.Run("other project", func(t *testing.T) {
		stops := &stopRecorder{}
		rt := &suspenderRuntime{MockRuntime: devEntryRuntime("substrate", "c-dev", "run-1", "11111111-2222-3333-4444-555555555555", stops), supported: true}
		srv := newBrokerWithDefault(t, rt)
		w := doAction(srv, api.AgentActionSuspend, "")
		if w.Code != http.StatusAccepted {
			t.Fatalf("status=%d body=%s, want 202 (not found in project)", w.Code, w.Body.String())
		}
		if got := rt.suspendCalls(); len(got) != 0 {
			t.Errorf("Suspend calls = %+v, want none", got)
		}
	})
	t.Run("run mismatch", func(t *testing.T) {
		stops := &stopRecorder{}
		rt := &suspenderRuntime{MockRuntime: devEntryRuntime("substrate", "c-dev", "run-1", stopLookupProjectID, stops), supported: true}
		srv := newBrokerWithDefault(t, rt)
		w := doAction(srv, api.AgentActionSuspend, "run-2")
		if w.Code != http.StatusNotFound {
			t.Fatalf("status=%d body=%s, want 404", w.Code, w.Body.String())
		}
		if got := rt.suspendCalls(); len(got) != 0 {
			t.Errorf("Suspend calls = %+v, want none", got)
		}
		if s := stops.calls(); len(s) != 0 {
			t.Errorf("Stop calls = %v, want none", s)
		}
	})
}

// On a mixed broker, the runtime holding the entry decides: an entry on a
// native-suspend auxiliary runtime is suspended; an entry on a plain
// auxiliary runtime of a broker whose default suspends natively is
// stopped, with the stop's response.
func TestSuspend_MixedBroker_RuntimeOfEntryDecides(t *testing.T) {
	t.Run("suspender aux holds entry", func(t *testing.T) {
		defaultStops, auxStops := &stopRecorder{}, &stopRecorder{}
		srv := newPlainDockerBroker(t, defaultStops)
		aux := &suspenderRuntime{MockRuntime: devEntryRuntime("substrate", "c-dev", "run-1", stopLookupProjectID, auxStops), supported: true}
		addAuxRuntime(t, srv, "substrate", aux)

		assertNativeSuspend(t, doAction(srv, api.AgentActionSuspend, "run-1"))
		if got := aux.suspendCalls(); len(got) != 1 || got[0].ID != "c-dev" || got[0].RunID != "run-1" {
			t.Fatalf("Suspend calls = %+v, want one {ID:c-dev RunID:run-1}", got)
		}
		if a, d := auxStops.calls(), defaultStops.calls(); len(a) != 0 || len(d) != 0 {
			t.Errorf("Stop calls aux=%v default=%v, want none", a, d)
		}
	})
	t.Run("plain aux holds entry", func(t *testing.T) {
		defaultStops, auxStops := &stopRecorder{}, &stopRecorder{}
		def := &suspenderRuntime{MockRuntime: &runtime.MockRuntime{
			NameFunc: func() string { return "substrate" },
			ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) { return nil, nil },
			StopFunc: defaultStops.stop,
		}, supported: true}
		srv := newBrokerWithDefault(t, def)
		addAuxRuntime(t, srv, "docker", devEntryRuntime("docker", "c-dev", "run-1", stopLookupProjectID, auxStops))

		w := doAction(srv, api.AgentActionSuspend, "run-1")
		if w.Code != http.StatusAccepted {
			t.Fatalf("status=%d body=%s, want 202 (stopped)", w.Code, w.Body.String())
		}
		var body map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if _, ok := body["suspendMode"]; ok || body["message"] != "Stop operation accepted" {
			t.Errorf("body = %v, want the stop response with no suspendMode", body)
		}
		if a := auxStops.calls(); len(a) != 1 || a[0] != "c-dev" {
			t.Errorf("aux Stop calls = %v, want [c-dev]", a)
		}
		if got := def.suspendCalls(); len(got) != 0 {
			t.Errorf("Suspend calls = %+v, want none", got)
		}
	})
}

// A Suspend that reports the typed ErrSuspendTargetGone sentinel is treated
// like a stop that found the target gone (202, no suspendMode); every real
// gRPC/DNS/precondition error (even if its text contains "no such host",
// "not found", or "not running") surfaces as a 5xx runtime error and is NEVER
// swallowed as HTTP 202.
func TestSuspend_NativeSuspender_Errors(t *testing.T) {
	t.Run("typed target gone sentinel returns 202", func(t *testing.T) {
		stops := &stopRecorder{}
		rt := &suspenderRuntime{MockRuntime: devEntryRuntime("substrate", "c-dev", "run-1", stopLookupProjectID, stops),
			supported: true, suspendErr: runtime.ErrSuspendTargetGone}
		srv := newBrokerWithDefault(t, rt)
		w := doAction(srv, api.AgentActionSuspend, "run-1")
		if w.Code != http.StatusAccepted {
			t.Fatalf("status=%d body=%s, want 202", w.Code, w.Body.String())
		}
	})
	t.Run("run mismatch from runtime", func(t *testing.T) {
		stops := &stopRecorder{}
		rt := &suspenderRuntime{MockRuntime: devEntryRuntime("substrate", "c-dev", "run-1", stopLookupProjectID, stops),
			supported: true, suspendErr: runtime.ErrRunMismatch}
		srv := newBrokerWithDefault(t, rt)
		w := doAction(srv, api.AgentActionSuspend, "run-1")
		if w.Code != http.StatusNotFound {
			t.Fatalf("status=%d body=%s, want 404", w.Code, w.Body.String())
		}
	})
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"checkpoint failure", errors.New("checkpoint failed")},
		{"CoreDNS no such host", errors.New("lookup ate-api: no such host")},
		{"FailedPrecondition actor is not running", errors.New("FailedPrecondition: actor is not running")},
		{"Unimplemented method not found", errors.New("rpc error: code = Unimplemented desc = method SuspendActor not found")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stops := &stopRecorder{}
			rt := &suspenderRuntime{MockRuntime: devEntryRuntime("substrate", "c-dev", "run-1", stopLookupProjectID, stops),
				supported: true, suspendErr: tc.err}
			srv := newBrokerWithDefault(t, rt)
			w := doAction(srv, api.AgentActionSuspend, "run-1")
			if w.Code < 500 {
				t.Fatalf("status=%d body=%s, want a 5xx runtime error (never 202)", w.Code, w.Body.String())
			}
			if s := stops.calls(); len(s) != 0 {
				t.Errorf("Stop calls = %v, want none: a failed suspend never falls back to a stop", s)
			}
		})
	}
}
