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

package cmd

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	scionruntime "github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordingDoctorHub serves doctor's Hub endpoints and records every request path.
type recordingDoctorHub struct {
	healthzBody  string
	summaryBody  string
	brokersBody  string
	agentsBody   string
	projectsBody string

	mu    sync.Mutex
	paths []string
}

func (h *recordingDoctorHub) serve(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		h.paths = append(h.paths, r.URL.Path)
		h.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/healthz":
			body := h.healthzBody
			if body == "" {
				body = `{"status":"healthy","scionVersion":"1.4.0"}`
			}
			_, _ = io.WriteString(w, body)
		case "/api/v1/auth/me":
			_, _ = io.WriteString(w, `{"id":"u1","email":"admin@example.com"}`)
		case "/api/v1/admin/health/summary":
			_, _ = io.WriteString(w, h.summaryBody)
		case "/api/v1/runtime-brokers":
			body := h.brokersBody
			if body == "" {
				body = `{"brokers":[{"id":"b1","name":"b1","status":"online"}]}`
			}
			_, _ = io.WriteString(w, body)
		case "/api/v1/agents":
			body := h.agentsBody
			if body == "" {
				body = `{"agents":[]}`
			}
			_, _ = io.WriteString(w, body)
		case "/api/v1/projects":
			body := h.projectsBody
			if body == "" {
				body = `{"projects":[]}`
			}
			_, _ = io.WriteString(w, body)
		case "/api/v1/admin/server-config":
			_, _ = io.WriteString(w, `{}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (h *recordingDoctorHub) seen(path string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, p := range h.paths {
		if p == path {
			return true
		}
	}
	return false
}

func healthySummary() hubclient.HealthSummary {
	s := degradedSummary()
	s.Status = healthSummaryHealthy
	s.Attention = nil
	return s
}

func decodeDoctorJSON(t *testing.T, b []byte) map[string]json.RawMessage {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(b))
	var doc map[string]json.RawMessage
	require.NoError(t, dec.Decode(&doc), "stdout: %s", string(b))
	var extra json.RawMessage
	require.ErrorIs(t, dec.Decode(&extra), io.EOF, "nothing may follow the JSON object")
	return doc
}

func TestDoctorSectionFlag_Registered(t *testing.T) {
	f := doctorCmd.Flags().Lookup("section")
	require.NotNil(t, f, "doctorCmd must register --section flag")
	assert.Equal(t, "stringArray", f.Value.Type(), "--section must use StringArrayVar so empty values are not dropped")
}

func TestDoctorSectionFlag_Parse(t *testing.T) {
	parseArgs := func(t *testing.T, args ...string) (doctorSectionSet, error) {
		t.Helper()
		fs := pflag.NewFlagSet("doctor", pflag.ContinueOnError)
		var raw []string
		fs.StringArrayVar(&raw, "section", nil, "")
		require.NoError(t, fs.Parse(args))
		return parseDoctorSections(raw, fs.Changed("section"))
	}

	t.Run("default runs all sections", func(t *testing.T) {
		got, err := parseArgs(t)
		require.NoError(t, err)
		assert.Equal(t, allDoctorSections(), got)
	})

	t.Run("single sections", func(t *testing.T) {
		cases := map[string]doctorSectionSet{
			"general":  {general: true},
			"hub":      {hub: true},
			"platform": {platform: true},
			"runtime":  {runtime: true},
		}
		for name, want := range cases {
			got, err := parseArgs(t, "--section", name)
			require.NoError(t, err, name)
			assert.Equal(t, want, got, name)
		}
	})

	t.Run("repeatable flag", func(t *testing.T) {
		got, err := parseArgs(t, "--section", "hub", "--section", "platform")
		require.NoError(t, err)
		assert.Equal(t, doctorSectionSet{hub: true, platform: true}, got)
	})

	t.Run("comma-list flag", func(t *testing.T) {
		got, err := parseArgs(t, "--section", "general,runtime")
		require.NoError(t, err)
		assert.Equal(t, doctorSectionSet{general: true, runtime: true}, got)
	})

	t.Run("mixed repeatable, comma-list, whitespace, case, and duplicates", func(t *testing.T) {
		got, err := parseArgs(t, "--section", " general , Platform ", "--section", "platform")
		require.NoError(t, err)
		assert.Equal(t, doctorSectionSet{general: true, platform: true}, got)
	})

	t.Run("invalid values list valid sections", func(t *testing.T) {
		for _, args := range [][]string{
			{"--section", "bogus"},
			{"--section", "hub,bogus"},
			{"--section", ""},
			{"--section", "hub,"},
			{"--section", "hub", "--section", ""},
			{"--section", "", "--section", "hub"},
		} {
			_, err := parseArgs(t, args...)
			require.Error(t, err, "args: %v", args)
			for _, valid := range []string{"general", "hub", "platform", "runtime"} {
				assert.Contains(t, err.Error(), valid, "error for %v should list valid section %q", args, valid)
			}
		}
	})
}

func TestDoctorSections_SingleSections(t *testing.T) {
	makeDeps := func(t *testing.T, hub *recordingDoctorHub, srv *httptest.Server, generalRan, hubResolved, localRan, runtimeRan *bool) doctorDeps {
		t.Helper()
		return doctorDeps{
			generalChecks: func() []scionruntime.CheckResult {
				*generalRan = true
				return []scionruntime.CheckResult{
					{Name: "git", Status: "pass", Message: "git version 2.43.0"},
					{Name: "tmux", Status: "pass", Message: "tmux 3.4"},
				}
			},
			resolveHub: func() (string, hubclient.Client, string, string) {
				*hubResolved = true
				return srv.URL, newDoctorTestClient(t, srv.URL), hubAuthSourceEnvHubToken, ""
			},
			localSettingsChecks: func(r *doctorReport) {
				*localRan = true
				r.add(&r.HubChecks, scionruntime.CheckResult{Name: "local-check", Status: "pass", Message: "ok"})
			},
			runtimeSection: func(r *doctorReport) {
				*runtimeRan = true
				r.runtimeSection("docker", nil, scionruntime.DiagnosticOpts{})
			},
		}
	}

	t.Run("general only", func(t *testing.T) {
		hub := &recordingDoctorHub{summaryBody: summaryJSON(t, healthySummary())}
		srv := hub.serve(t)
		var generalRan, hubResolved, localRan, runtimeRan bool

		var buf bytes.Buffer
		r := &doctorReport{stdout: &buf, json: true, now: func() time.Time { return doctorTestNow }}
		require.NoError(t, r.execute(doctorSectionSet{general: true}, makeDeps(t, hub, srv, &generalRan, &hubResolved, &localRan, &runtimeRan)))

		assert.True(t, generalRan)
		assert.False(t, hubResolved, "hub should not be resolved when neither hub nor platform is selected")
		assert.False(t, localRan)
		assert.False(t, runtimeRan)
		assert.False(t, hub.seen("/healthz"))
		assert.False(t, hub.seen("/api/v1/admin/health/summary"))

		doc := decodeDoctorJSON(t, buf.Bytes())
		assert.Equal(t, []string{"formatVersion", "general", "generatedAt", "hubHealth", "platformHealth", "runtime", "status"}, sortedKeys(doc))
		assert.JSONEq(t, `"pass"`, string(doc["status"]))

		var gen, hh doctorJSONSection
		var rt doctorJSONRuntime
		var ph doctorJSONPlatformHealth
		require.NoError(t, json.Unmarshal(doc["general"], &gen))
		require.NoError(t, json.Unmarshal(doc["hubHealth"], &hh))
		require.NoError(t, json.Unmarshal(doc["runtime"], &rt))
		require.NoError(t, json.Unmarshal(doc["platformHealth"], &ph))

		assert.Len(t, gen.Checks, 2)
		assert.Empty(t, hh.Checks)
		assert.Empty(t, rt.Checks)
		assert.Empty(t, rt.Name)
		assert.Equal(t, doctorPHStateSkipped, ph.State)
		assert.Equal(t, doctorPHReasonNotSelected, ph.Reason)
		assert.Empty(t, ph.Status)
		assert.Zero(t, ph.HTTPStatus)
		assert.NotEmpty(t, ph.Message)
		assert.NotContains(t, ph.Message, "\n")
		assert.Empty(t, ph.Checks)
		assert.NotContains(t, doc, "healthSummary")
	})

	t.Run("hub only", func(t *testing.T) {
		hub := &recordingDoctorHub{summaryBody: summaryJSON(t, healthySummary())}
		srv := hub.serve(t)
		var generalRan, hubResolved, localRan, runtimeRan bool

		var buf bytes.Buffer
		r := &doctorReport{stdout: &buf, json: true, now: func() time.Time { return doctorTestNow }}
		require.NoError(t, r.execute(doctorSectionSet{hub: true}, makeDeps(t, hub, srv, &generalRan, &hubResolved, &localRan, &runtimeRan)))

		assert.False(t, generalRan)
		assert.True(t, hubResolved)
		assert.True(t, localRan)
		assert.False(t, runtimeRan)
		assert.True(t, hub.seen("/healthz"))
		assert.True(t, hub.seen("/api/v1/auth/me"))
		assert.True(t, hub.seen("/api/v1/runtime-brokers"))
		assert.True(t, hub.seen("/api/v1/agents"))
		assert.False(t, hub.seen("/api/v1/admin/health/summary"), "platform summary should not be fetched when platform is unselected")

		doc := decodeDoctorJSON(t, buf.Bytes())
		assert.Equal(t, []string{"formatVersion", "general", "generatedAt", "hub", "hubHealth", "platformHealth", "runtime", "status"}, sortedKeys(doc))

		var gen, hh doctorJSONSection
		var ph doctorJSONPlatformHealth
		require.NoError(t, json.Unmarshal(doc["general"], &gen))
		require.NoError(t, json.Unmarshal(doc["hubHealth"], &hh))
		require.NoError(t, json.Unmarshal(doc["platformHealth"], &ph))

		assert.Empty(t, gen.Checks)
		assert.NotEmpty(t, hh.Checks)
		assert.Equal(t, doctorPHStateSkipped, ph.State)
		assert.Equal(t, doctorPHReasonNotSelected, ph.Reason)
		assert.Empty(t, ph.Checks)
		assert.NotContains(t, doc, "healthSummary")

		// Hub context falls back to /healthz version.
		h := hubObject(t, doc)
		assert.JSONEq(t, `"healthz"`, string(h["source"]))
		assert.JSONEq(t, `"1.4.0"`, string(h["version"]))
	})

	t.Run("platform only", func(t *testing.T) {
		hub := &recordingDoctorHub{summaryBody: summaryJSON(t, degradedSummary())}
		srv := hub.serve(t)
		var generalRan, hubResolved, localRan, runtimeRan bool

		var buf bytes.Buffer
		r := &doctorReport{stdout: &buf, json: true, now: func() time.Time { return doctorTestNow }}
		require.NoError(t, r.execute(doctorSectionSet{platform: true}, makeDeps(t, hub, srv, &generalRan, &hubResolved, &localRan, &runtimeRan)))

		assert.False(t, generalRan)
		assert.True(t, hubResolved, "platform depends on the hub client")
		assert.False(t, localRan, "local settings checks belong to hub, not platform")
		assert.False(t, runtimeRan)
		assert.True(t, hub.seen("/healthz"))
		assert.True(t, hub.seen("/api/v1/admin/health/summary"))
		assert.False(t, hub.seen("/api/v1/auth/me"))
		assert.False(t, hub.seen("/api/v1/runtime-brokers"))
		assert.False(t, hub.seen("/api/v1/agents"))

		doc := decodeDoctorJSON(t, buf.Bytes())
		assert.Equal(t, []string{"formatVersion", "general", "generatedAt", "healthSummary", "hub", "hubHealth", "platformHealth", "runtime", "status"}, sortedKeys(doc))
		assert.JSONEq(t, `"warn"`, string(doc["status"]))

		var gen, hh doctorJSONSection
		var rt doctorJSONRuntime
		var ph doctorJSONPlatformHealth
		require.NoError(t, json.Unmarshal(doc["general"], &gen))
		require.NoError(t, json.Unmarshal(doc["hubHealth"], &hh))
		require.NoError(t, json.Unmarshal(doc["runtime"], &rt))
		require.NoError(t, json.Unmarshal(doc["platformHealth"], &ph))

		assert.Empty(t, gen.Checks)
		assert.Empty(t, hh.Checks)
		assert.Empty(t, rt.Checks)
		assert.Equal(t, doctorPHStateOK, ph.State)
		assert.Equal(t, "warn", ph.Status)
		assert.NotEmpty(t, ph.Checks)
		assert.Contains(t, doc, "healthSummary")

		h := hubObject(t, doc)
		assert.JSONEq(t, `"healthSummary"`, string(h["source"]))
		assert.JSONEq(t, `"1.4.0"`, string(h["version"]))
		assert.JSONEq(t, `"i1"`, string(h["instanceId"]))
	})

	t.Run("runtime only", func(t *testing.T) {
		hub := &recordingDoctorHub{summaryBody: summaryJSON(t, healthySummary())}
		srv := hub.serve(t)
		var generalRan, hubResolved, localRan, runtimeRan bool

		deps := makeDeps(t, hub, srv, &generalRan, &hubResolved, &localRan, &runtimeRan)
		deps.runtimeSection = func(r *doctorReport) {
			runtimeRan = true
			r.Runtime = "kubernetes"
			r.add(&r.Checks, scionruntime.CheckResult{Name: "runtime", Status: "pass", Message: "Active runtime: kubernetes"})
		}

		var buf bytes.Buffer
		r := &doctorReport{stdout: &buf, json: true, now: func() time.Time { return doctorTestNow }}
		require.NoError(t, r.execute(doctorSectionSet{runtime: true}, deps))

		assert.False(t, generalRan)
		assert.False(t, hubResolved)
		assert.False(t, localRan)
		assert.True(t, runtimeRan)

		doc := decodeDoctorJSON(t, buf.Bytes())
		assert.Equal(t, []string{"formatVersion", "general", "generatedAt", "hubHealth", "platformHealth", "runtime", "status"}, sortedKeys(doc))
		assert.JSONEq(t, `"pass"`, string(doc["status"]))

		var rt doctorJSONRuntime
		var ph doctorJSONPlatformHealth
		require.NoError(t, json.Unmarshal(doc["runtime"], &rt))
		require.NoError(t, json.Unmarshal(doc["platformHealth"], &ph))

		assert.Equal(t, "kubernetes", rt.Name)
		assert.Len(t, rt.Checks, 1)
		assert.Equal(t, doctorPHStateSkipped, ph.State)
		assert.Equal(t, doctorPHReasonNotSelected, ph.Reason)
		assert.Empty(t, ph.Checks)
	})
}

func TestDoctorSections_CombinationsAndTextOutput(t *testing.T) {
	hub := &recordingDoctorHub{summaryBody: summaryJSON(t, healthySummary())}
	srv := hub.serve(t)

	deps := doctorDeps{
		generalChecks: func() []scionruntime.CheckResult {
			return []scionruntime.CheckResult{{Name: "git", Status: "pass", Message: "git ok"}}
		},
		resolveHub: func() (string, hubclient.Client, string, string) {
			return srv.URL, newDoctorTestClient(t, srv.URL), hubAuthSourceEnvHubToken, ""
		},
		localSettingsChecks: func(r *doctorReport) {
			r.add(&r.HubChecks, scionruntime.CheckResult{Name: "local-check", Status: "pass", Message: "ok"})
		},
		runtimeSection: func(r *doctorReport) {
			r.Runtime = "docker"
			r.add(&r.Checks, scionruntime.CheckResult{Name: "runtime", Status: "pass", Message: "Active runtime: docker"})
		},
	}

	t.Run("hub and platform together behave like default hub+platform", func(t *testing.T) {
		var text bytes.Buffer
		r := &doctorReport{stdout: &text}
		require.NoError(t, r.execute(doctorSectionSet{hub: true, platform: true}, deps))

		out := text.String()
		assert.True(t, strings.HasPrefix(out, "Scion Doctor\n\nHub Health\n"), "no extra blank line when general is unselected; got %q", out)
		assert.NotContains(t, out, "\n\n\n")
		assert.NotContains(t, out, "General\n")
		assert.Contains(t, out, "Hub Health\n")
		assert.Contains(t, out, "Platform Health\n")
		assert.NotContains(t, out, "Runtime\n")
		assert.Equal(t, "skip", findCheck(t, r.HubChecks, "broker-connectivity").Status)
		assert.Equal(t, "skip", findCheck(t, r.HubChecks, "agent-health").Status)
		assert.Equal(t, doctorPHStateOK, r.platformState.State)
	})

	t.Run("general and runtime text headings only", func(t *testing.T) {
		var text bytes.Buffer
		r := &doctorReport{stdout: &text}
		require.NoError(t, r.execute(doctorSectionSet{general: true, runtime: true}, deps))

		out := text.String()
		assert.True(t, strings.HasPrefix(out, "Scion Doctor\n\nGeneral\n"), "default first-section spacing unchanged; got %q", out)
		assert.NotContains(t, out, "\n\n\n")
		assert.Contains(t, out, "General\n")
		assert.NotContains(t, out, "Hub Health\n")
		assert.NotContains(t, out, "Platform Health\n")
		assert.Contains(t, out, "Runtime\n")
	})
}

func TestDoctorSections_StatusScopedToSelected(t *testing.T) {
	hub := &recordingDoctorHub{summaryBody: summaryJSON(t, healthySummary())}
	srv := hub.serve(t)

	deps := doctorDeps{
		generalChecks: func() []scionruntime.CheckResult {
			return []scionruntime.CheckResult{{Name: "git", Status: "fail", Message: "git missing"}}
		},
		resolveHub: func() (string, hubclient.Client, string, string) {
			return srv.URL, newDoctorTestClient(t, srv.URL), hubAuthSourceEnvHubToken, ""
		},
		localSettingsChecks: func(r *doctorReport) {
			r.add(&r.HubChecks, scionruntime.CheckResult{Name: "local-check", Status: "warn", Message: "warn"})
		},
		runtimeSection: func(r *doctorReport) {
			r.Runtime = "docker"
			r.add(&r.Checks, scionruntime.CheckResult{Name: "runtime", Status: "warn", Message: "docker warn"})
		},
	}

	tests := []struct {
		name       string
		sections   doctorSectionSet
		wantStatus string
	}{
		{"platform only is pass", doctorSectionSet{platform: true}, "pass"},
		{"runtime only is warn", doctorSectionSet{runtime: true}, "warn"},
		{"hub only is warn", doctorSectionSet{hub: true}, "warn"},
		{"general only is fail", doctorSectionSet{general: true}, "fail"},
		{"platform and runtime is warn", doctorSectionSet{platform: true, runtime: true}, "warn"},
		{"all sections is fail", allDoctorSections(), "fail"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			r := &doctorReport{stdout: &buf, json: true, now: func() time.Time { return doctorTestNow }}
			require.NoError(t, r.execute(tt.sections, deps))
			doc := decodeDoctorJSON(t, buf.Bytes())
			assert.JSONEq(t, `"`+tt.wantStatus+`"`, string(doc["status"]))
		})
	}
}

func TestDoctorSections_PlatformOnlyEdgeCases(t *testing.T) {
	t.Run("no hub configured", func(t *testing.T) {
		var buf bytes.Buffer
		r := &doctorReport{stdout: &buf, json: true, now: func() time.Time { return doctorTestNow }}
		deps := doctorDeps{
			resolveHub: func() (string, hubclient.Client, string, string) {
				return "", nil, "", ""
			},
		}
		require.NoError(t, r.execute(doctorSectionSet{platform: true}, deps))
		doc := decodeDoctorJSON(t, buf.Bytes())
		assert.NotContains(t, doc, "hub")
		var ph doctorJSONPlatformHealth
		require.NoError(t, json.Unmarshal(doc["platformHealth"], &ph))
		assert.Equal(t, doctorPHStateSkipped, ph.State)
		assert.Equal(t, doctorPHReasonNoHubEndpoint, ph.Reason)
	})

	t.Run("hub unreachable", func(t *testing.T) {
		ep := closedServerURL()
		var buf bytes.Buffer
		r := &doctorReport{stdout: &buf, json: true, now: func() time.Time { return doctorTestNow }}
		deps := doctorDeps{
			resolveHub: func() (string, hubclient.Client, string, string) {
				return ep, newDoctorTestClient(t, ep), hubAuthSourceNone, ""
			},
		}
		require.NoError(t, r.execute(doctorSectionSet{platform: true}, deps))
		doc := decodeDoctorJSON(t, buf.Bytes())
		assert.Contains(t, doc, "hub")
		var hh doctorJSONSection
		var ph doctorJSONPlatformHealth
		require.NoError(t, json.Unmarshal(doc["hubHealth"], &hh))
		require.NoError(t, json.Unmarshal(doc["platformHealth"], &ph))
		assert.Empty(t, hh.Checks)
		assert.Equal(t, doctorPHStateSkipped, ph.State)
		assert.Equal(t, doctorPHReasonHubUnreachable, ph.Reason)
	})
}
