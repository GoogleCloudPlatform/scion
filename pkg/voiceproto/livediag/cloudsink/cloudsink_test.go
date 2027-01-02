// Copyright 2027 Google LLC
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

package cloudsink

import (
	"bytes"
	"context"
	"log"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/livediag"
)

const testProject = "synthetic-project-for-tests"

// fakeLogging is an in-process Cloud Logging API: nothing leaves the test.
type fakeLogging struct {
	loggingpb.UnimplementedLoggingServiceV2Server
	fail  bool
	block chan struct{}

	mu       sync.Mutex
	requests []*loggingpb.WriteLogEntriesRequest
}

func (f *fakeLogging) WriteLogEntries(ctx context.Context, r *loggingpb.WriteLogEntriesRequest) (*loggingpb.WriteLogEntriesResponse, error) {
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r)
	if f.fail {
		return nil, status.Error(codes.PermissionDenied, "denied")
	}
	return &loggingpb.WriteLogEntriesResponse{}, nil
}

func newSink(t *testing.T, fake *fakeLogging) *Sink {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	loggingpb.RegisterLoggingServiceV2Server(srv, fake)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	s, err := New(context.Background(), Config{
		ProjectID:     testProject,
		LogName:       livediag.LogName,
		ClientOptions: []option.ClientOption{option.WithGRPCConn(conn), option.WithoutAuthentication()},
	})
	require.NoError(t, err)
	return s
}

// instrumented records that the library's once-per-process entry was seen.
var instrumented bool

// This must stay the first test that writes: the client library adds its own
// entry to "diagnostic-log" on the first write of the process only.
func TestWritesOnlyToTheDedicatedLogWithAGlobalResource(t *testing.T) {
	fake := &fakeLogging{}
	s := newSink(t, fake)
	e := livediag.New(s, livediag.Options{Interval: time.Hour})
	e.Record(livediag.SignalGate, "quiet_hours")
	e.Record(livediag.SignalRecallSourceView, "access_denied")
	e.Close(10 * time.Second) // flushes and closes the client

	fake.mu.Lock()
	defer fake.mu.Unlock()
	var ours, library int
	for _, r := range fake.requests {
		assert.Equal(t, "global", r.GetResource().GetType())
		assert.Equal(t, map[string]string{"project_id": testProject}, r.GetResource().GetLabels())
		assert.Empty(t, r.GetLabels())
		for _, ent := range r.GetEntries() {
			assert.Nil(t, ent.GetResource())
			assert.Empty(t, ent.GetLabels())
			assert.Empty(t, ent.GetTrace())
			assert.Nil(t, ent.GetSourceLocation())
			assert.Nil(t, ent.GetHttpRequest())
			name := ent.GetLogName()
			if name == "" {
				name = r.GetLogName()
			}
			payload := ent.GetJsonPayload().AsMap()
			switch name {
			case "projects/" + testProject + "/logs/" + livediag.LogName:
				ours++
				assert.ElementsMatch(t, []string{"schema", "signal", "stage", "reason", "count"}, keys(payload))
				assert.Equal(t, livediag.Schema, payload["schema"])
			case "projects/" + testProject + "/logs/diagnostic-log":
				library++
				assert.Equal(t, []string{"logging.googleapis.com/diagnostic"}, keys(payload))
				raw := ent.GetJsonPayload().String()
				for _, app := range []string{livediag.Schema, "quiet_hours", "access_denied", testProject} {
					assert.False(t, strings.Contains(raw, app), "library entry carries %q", app)
				}
				t.Logf("library diagnostic-log payload: %v", payload)
			default:
				t.Errorf("unexpected log name %q", name)
			}
		}
	}
	assert.Equal(t, 2, ours)
	if !instrumented {
		assert.Equal(t, 1, library, "expected the library's instrumentation entry")
		instrumented = true
	}
	assert.Zero(t, s.Errors())
}

func keys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestDeliveryErrorIsCountedAndNeverLogged(t *testing.T) {
	var logged bytes.Buffer
	prevSlog, prevOut := slog.Default(), log.Writer()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	log.SetOutput(&logged)
	defer func() { slog.SetDefault(prevSlog); log.SetOutput(prevOut) }()

	s := newSink(t, &fakeLogging{fail: true})
	require.NoError(t, s.Write(livediag.Entry{Schema: livediag.Schema, Signal: livediag.SignalGate, Reason: "away", Count: 1}))
	_ = s.Close()
	require.Eventually(t, func() bool { return s.Errors() > 0 }, 5*time.Second, time.Millisecond)
	assert.Empty(t, logged.String())
}

func TestUnresponsiveServiceDoesNotBlockRecordOrShutdown(t *testing.T) {
	fake := &fakeLogging{block: make(chan struct{})}
	defer close(fake.block)
	e := livediag.New(newSink(t, fake), livediag.Options{Interval: time.Millisecond})
	start := time.Now()
	for range 5000 {
		e.Record(livediag.SignalGate, "quiet_hours")
	}
	e.Close(100 * time.Millisecond)
	assert.Less(t, time.Since(start), 5*time.Second)
}

func TestNewRejectsDestinationsOutsideTheNamespace(t *testing.T) {
	for _, name := range []string{"", "scion-server", "scion-messages", "diagnostic-log", "scion-live-diagnosticsX", "scion-live-diagnostics/../scion-server", "projects/p/logs/scion-live-diagnostics"} {
		assert.False(t, ValidLogName(name), name)
		_, err := New(context.Background(), Config{ProjectID: testProject, LogName: name})
		assert.Error(t, err, name)
	}
	assert.True(t, ValidLogName("scion-live-diagnostics"))
	assert.True(t, ValidLogName("scion-live-diagnostics-run2"))
	_, err := New(context.Background(), Config{LogName: livediag.LogName})
	assert.Error(t, err, "a project ID is required")
}
