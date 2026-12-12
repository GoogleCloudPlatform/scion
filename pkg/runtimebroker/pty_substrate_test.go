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
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/wsprotocol"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

type fakePTYStream struct {
	outR      *io.PipeReader
	outW      *io.PipeWriter
	inCh      chan []byte
	resizeCh  chan [2]int
	cleanExit atomic.Bool
	closed    chan struct{}
	closeOnce sync.Once
}

func newFakePTYStream() *fakePTYStream {
	r, w := io.Pipe()
	return &fakePTYStream{
		outR:     r,
		outW:     w,
		inCh:     make(chan []byte, 8),
		resizeCh: make(chan [2]int, 8),
		closed:   make(chan struct{}),
	}
}

func (f *fakePTYStream) Read(p []byte) (int, error) { return f.outR.Read(p) }

func (f *fakePTYStream) Write(p []byte) (int, error) {
	select {
	case <-f.closed:
		return 0, io.ErrClosedPipe
	default:
	}
	cp := append([]byte(nil), p...)
	f.inCh <- cp
	return len(p), nil
}

func (f *fakePTYStream) Resize(cols, rows int) error {
	select {
	case <-f.closed:
		return io.ErrClosedPipe
	default:
	}
	f.resizeCh <- [2]int{cols, rows}
	return nil
}

func (f *fakePTYStream) CleanExit() bool { return f.cleanExit.Load() }

func (f *fakePTYStream) finishClean() {
	f.cleanExit.Store(true)
	_ = f.outW.Close()
}

func (f *fakePTYStream) finishDrop(err error) {
	_ = f.outW.CloseWithError(err)
}

func (f *fakePTYStream) Close() error {
	f.closeOnce.Do(func() {
		close(f.closed)
		_ = f.outW.Close()
		_ = f.outR.Close()
	})
	return nil
}

type fakePTYDialerRuntime struct {
	runtime.MockRuntime
	execFn func(ctx context.Context, id string, cmd []string) (string, error)
	dialFn func(ctx context.Context, id string, cols, rows int) (runtime.PTYStream, error)
}

func (r *fakePTYDialerRuntime) Name() string { return "substrate" }

func (r *fakePTYDialerRuntime) Exec(ctx context.Context, id string, cmd []string) (string, error) {
	if r.execFn != nil {
		return r.execFn(ctx, id, cmd)
	}
	return "", nil
}

func (r *fakePTYDialerRuntime) DialPTY(ctx context.Context, id string, cols, rows int) (runtime.PTYStream, error) {
	return r.dialFn(ctx, id, cols, rows)
}

func TestClassifyProbeErr_RecognizesRuntimeCommandExitError(t *testing.T) {
	ctx := context.Background()
	if got := classifyProbeErr(ctx, nil); got != probeAlive {
		t.Errorf("nil err = %v, want probeAlive", got)
	}
	exitErr := &runtime.CommandExitError{Runtime: "substrate", Target: "p/a", Code: 1, Output: "can't find session"}
	if got := classifyProbeErr(ctx, exitErr); got != probeAbsent {
		t.Errorf("CommandExitError = %v, want probeAbsent", got)
	}
	if got := classifyProbeErr(ctx, errors.New("router unreachable")); got != probeUnknown {
		t.Errorf("transport err = %v, want probeUnknown", got)
	}
}

func TestLocalPTYSession_RunPTYDialer_RoundTripResizeAndClassify(t *testing.T) {
	client, peer, cleanup := newRawWSPair(t)
	defer cleanup()

	stream := newFakePTYStream()
	var sessionAlive atomic.Bool
	sessionAlive.Store(true)

	rt := &fakePTYDialerRuntime{
		execFn: func(_ context.Context, _ string, cmd []string) (string, error) {
			if len(cmd) >= 2 && cmd[0] == "tmux" && cmd[1] == "display-message" {
				return "agent\n", nil
			}
			if !sessionAlive.Load() {
				return "", &runtime.CommandExitError{Runtime: "substrate", Target: "p/a", Code: 1}
			}
			return "", nil
		},
		dialFn: func(_ context.Context, id string, cols, rows int) (runtime.PTYStream, error) {
			require.Equal(t, "scion-p1/actor-1", id)
			require.Equal(t, 100, cols)
			require.Equal(t, 30, rows)
			return stream, nil
		},
	}

	s := newLocalPTYSession(context.Background(), "agent-1", "scion-p1/actor-1", "substrate", "scion", "", client, 100, 30, nil, nil)
	s.rt = rt

	done := make(chan error, 1)
	go func() {
		done <- s.Run()
	}()

	// Expect initial activeWindowOSC frame from queryTmuxActiveWindowWithRuntime.
	_ = peer.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, raw, err := peer.ReadMessage()
	require.NoError(t, err)
	var first wsprotocol.PTYDataMessage
	require.NoError(t, json.Unmarshal(raw, &first))
	require.Equal(t, string(activeWindowOSC("agent")), string(first.Data))

	// Remote PTY -> client WS.
	_, err = stream.outW.Write([]byte("prompt$ "))
	require.NoError(t, err)
	_, raw, err = peer.ReadMessage()
	require.NoError(t, err)
	var out wsprotocol.PTYDataMessage
	require.NoError(t, json.Unmarshal(raw, &out))
	require.Equal(t, "prompt$ ", string(out.Data))

	// Client WS -> remote PTY input and resize.
	require.NoError(t, peer.WriteJSON(wsprotocol.NewPTYDataMessage([]byte("ls\n"))))
	require.Equal(t, "ls\n", string(<-stream.inCh))

	require.NoError(t, peer.WriteJSON(wsprotocol.NewPTYResizeMessage(140, 45)))
	require.Equal(t, [2]int{140, 45}, <-stream.resizeCh)

	// Clean detach -> cleanExit == true -> classifyAttachEnd returns 1000.
	stream.finishClean()
	runErr := <-done
	requireCleanExitErr(t, runErr)
	require.True(t, s.cleanExit)

	prober := &attachEndProber{
		runtimeCmd:  "substrate",
		containerID: "scion-p1/actor-1",
		execUser:    "scion",
		rt:          rt,
	}
	code, reason := classifyAttachEnd(context.Background(), s.startErr, s.cleanExit, prober)
	require.Equal(t, wsprotocol.ClosePTYNormal, code)
	require.Equal(t, "", reason)
}

func TestStreamPTYHandler_BridgePTYStream_CleanAndDrop(t *testing.T) {
	newHandler := func(streamID string, rt runtime.Runtime) *StreamPTYHandler {
		h := &StreamHandler{
			streamID: streamID,
			slug:     "sub-stream-fixture",
			dataCh:   make(chan []byte, 4),
			resizeCh: make(chan [2]int, 4),
			closeCh:  make(chan struct{}),
		}
		client := &ControlChannelClient{}
		p := NewStreamPTYHandler(client, h, "scion-p1/actor-1", "substrate", "scion", "", 80, 24, nil, nil)
		p.rt = rt
		return p
	}

	t.Run("clean detach sets cleanExit true and forwards input/resize", func(t *testing.T) {
		stream := newFakePTYStream()
		rt := &fakePTYDialerRuntime{
			dialFn: func(_ context.Context, _ string, _, _ int) (runtime.PTYStream, error) {
				return stream, nil
			},
		}
		p := newHandler("stream-clean", rt)
		done := make(chan error, 1)
		go func() { done <- p.bridgePTYStream(stream) }()

		p.handler.dataCh <- []byte("echo hi\n")
		require.Equal(t, "echo hi\n", string(<-stream.inCh))

		p.handler.resizeCh <- [2]int{120, 40}
		require.Equal(t, [2]int{120, 40}, <-stream.resizeCh)

		stream.finishClean()
		err := <-done
		requireCleanExitErr(t, err)
		require.True(t, p.cleanExit)
	})

	t.Run("transport drop leaves cleanExit false and classifies as 4503 when tmux alive", func(t *testing.T) {
		stream := newFakePTYStream()
		rt := &fakePTYDialerRuntime{
			execFn: func(_ context.Context, _ string, _ []string) (string, error) { return "", nil },
			dialFn: func(_ context.Context, _ string, _, _ int) (runtime.PTYStream, error) { return stream, nil },
		}
		p := newHandler("stream-drop", rt)
		done := make(chan error, 1)
		go func() { done <- p.bridgePTYStream(stream) }()

		stream.finishDrop(errors.New("router dropped"))
		err := <-done
		require.Error(t, err)
		require.False(t, p.cleanExit)

		prober := &attachEndProber{
			runtimeCmd:  "substrate",
			containerID: "scion-p1/actor-1",
			execUser:    "scion",
			rt:          rt,
		}
		code, reason := classifyAttachEnd(context.Background(), p.startErr, p.cleanExit, prober)
		require.Equal(t, wsprotocol.ClosePTYUpstreamUnavailable, code)
		require.Equal(t, wsprotocol.CloseReasonRuntimeStreamDropped, reason)
	})

	t.Run("session ended classifies as 4410 when tmux probe exits non-zero", func(t *testing.T) {
		stream := newFakePTYStream()
		rt := &fakePTYDialerRuntime{
			execFn: func(_ context.Context, _ string, _ []string) (string, error) {
				return "", &runtime.CommandExitError{Runtime: "substrate", Target: "scion-p1/actor-1", Code: 1}
			},
			dialFn: func(_ context.Context, _ string, _, _ int) (runtime.PTYStream, error) { return stream, nil },
		}
		p := newHandler("stream-ended", rt)
		done := make(chan error, 1)
		go func() { done <- p.bridgePTYStream(stream) }()

		stream.finishDrop(errors.New("session ended"))
		require.Error(t, <-done)

		prober := &attachEndProber{
			lookup:      &fixedAgentLookup{result: &AgentLookupResult{ContainerID: "scion-p1/actor-1", RuntimeName: "substrate", Runtime: rt}},
			slug:        "agent-1",
			runtimeCmd:  "substrate",
			containerID: "scion-p1/actor-1",
			execUser:    "scion",
			rt:          rt,
		}
		code, reason := classifyAttachEnd(context.Background(), p.startErr, p.cleanExit, prober)
		require.Equal(t, wsprotocol.ClosePTYSessionGone, code)
		require.Equal(t, wsprotocol.CloseReasonSessionEnded, reason)
	})
}

func TestSubstrateAttach_RefusesSuspendedAndStoppingWithoutRouterDial(t *testing.T) {
	for _, phase := range []state.Phase{state.PhaseSuspended, state.PhaseStopping} {
		t.Run("prober_"+string(phase), func(t *testing.T) {
			var execCalls atomic.Int32
			rt := &fakePTYDialerRuntime{
				execFn: func(_ context.Context, _ string, _ []string) (string, error) {
					execCalls.Add(1)
					return "", nil
				},
				dialFn: func(_ context.Context, _ string, _, _ int) (runtime.PTYStream, error) {
					t.Fatal("DialPTY must not be called")
					return nil, nil
				},
			}
			lookup := &fixedAgentLookup{
				result: &AgentLookupResult{
					ContainerID: "scion-p1/actor-susp",
					RuntimeName: "substrate",
					Runtime:     rt,
					Phase:       string(phase),
				},
			}
			prober := &attachEndProber{
				lookup:      lookup,
				slug:        "agent-susp",
				runtimeCmd:  "substrate",
				containerID: "scion-p1/actor-susp",
				execUser:    "scion",
				rt:          rt,
			}

			// Post-exit probe must return probeAbsent without calling rt.Exec (which would auto-resume via router).
			require.Equal(t, probeAbsent, prober.probeHasSession(context.Background()))
			require.Equal(t, int32(0), execCalls.Load(), "probeHasSession must not dial router on %s actor", phase)

			// containerRunningState must report runningNo so startErr maps to 4410 agent_stopped.
			require.Equal(t, runningNo, prober.containerRunningState(context.Background()))
			code, reason := classifyAttachEnd(context.Background(), errors.New("start failed"), false, prober)
			require.Equal(t, wsprotocol.ClosePTYSessionGone, code)
			require.Equal(t, wsprotocol.CloseReasonAgentStopped, reason)
			require.Equal(t, int32(0), execCalls.Load())
		})

		t.Run("direct_attach_"+string(phase), func(t *testing.T) {
			var execCalls, dialCalls atomic.Int32
			agentInfo := api.AgentInfo{
				Name:        "agent-susp",
				ID:          "scion-p1/actor-susp",
				ContainerID: "scion-p1/actor-susp",
				Phase:       string(phase),
				Labels:      map[string]string{"scion.name": "agent-susp"},
			}
			rt := &fakePTYDialerRuntime{
				MockRuntime: runtime.MockRuntime{
					ListFunc: func(_ context.Context, _ map[string]string) ([]api.AgentInfo, error) {
						return []api.AgentInfo{agentInfo}, nil
					},
				},
				execFn: func(_ context.Context, _ string, _ []string) (string, error) {
					execCalls.Add(1)
					return "", nil
				},
				dialFn: func(_ context.Context, _ string, _, _ int) (runtime.PTYStream, error) {
					dialCalls.Add(1)
					return nil, nil
				},
			}
			mgr := &mockManager{agents: []api.AgentInfo{agentInfo}}
			srv := New(DefaultServerConfig(), mgr, rt, config.RuntimeBuildRecord{})
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				srv.handleAgentAttach(w, r)
			}))
			defer ts.Close()

			wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/agents/agent-susp/attach"
			conn, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
			require.NoError(t, err)
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			defer func() { _ = conn.Close() }()

			_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
			_, _, err = conn.ReadMessage()
			var closeErr *websocket.CloseError
			require.ErrorAs(t, err, &closeErr)
			require.Equal(t, wsprotocol.ClosePTYSessionGone, closeErr.Code)
			require.Equal(t, wsprotocol.CloseReasonAgentStopped, closeErr.Text)
			require.Equal(t, int32(0), execCalls.Load(), "handleAgentAttach must not dial router on %s actor", phase)
			require.Equal(t, int32(0), dialCalls.Load(), "handleAgentAttach must not call DialPTY on %s actor", phase)
		})

		t.Run("control_channel_"+string(phase), func(t *testing.T) {
			var execCalls, dialCalls atomic.Int32
			rt := &fakePTYDialerRuntime{
				execFn: func(_ context.Context, _ string, _ []string) (string, error) {
					execCalls.Add(1)
					return "", nil
				},
				dialFn: func(_ context.Context, _ string, _, _ int) (runtime.PTYStream, error) {
					dialCalls.Add(1)
					return nil, nil
				},
			}
			lookup := &fixedAgentLookup{result: &AgentLookupResult{
				ContainerID: "scion-p1/actor-susp",
				RuntimeName: "substrate",
				ExecUser:    "scion",
				Runtime:     rt,
				Phase:       string(phase),
			}}
			brokerConn, hubConn, cleanup := newWSPair(t)
			defer cleanup()
			client := &ControlChannelClient{
				conn:        brokerConn,
				connected:   true,
				streams:     make(map[string]*StreamHandler),
				agentLookup: lookup,
				log:         slog.New(slog.NewTextHandler(io.Discard, nil)),
				ctx:         context.Background(),
			}

			closedCh := make(chan ptyClassifierCloseMsg, 1)
			readerDone := make(chan struct{})
			go func() {
				defer close(readerDone)
				var m ptyClassifierCloseMsg
				if err := hubConn.ReadJSON(&m); err == nil {
					closedCh <- m
				}
			}()
			defer func() { _ = hubConn.Close(); <-readerDone }()

			handler := &StreamHandler{streamID: "susp-" + string(phase), slug: "agent-susp", dataCh: make(chan []byte, 1), resizeCh: make(chan [2]int, 1), closeCh: make(chan struct{})}
			client.streamMu.Lock()
			client.streams[handler.streamID] = handler
			client.streamMu.Unlock()

			done := make(chan struct{})
			go func() { defer close(done); client.handlePTYStream(handler, 80, 24) }()

			select {
			case msg := <-closedCh:
				require.Equal(t, wsprotocol.ClosePTYSessionGone, msg.Code)
				require.Equal(t, wsprotocol.CloseReasonAgentStopped, msg.Reason)
			case <-time.After(5 * time.Second):
				t.Fatal("no stream_close received")
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				close(handler.closeCh)
				t.Fatal("handlePTYStream did not return")
			}
			require.Equal(t, int32(0), execCalls.Load(), "handlePTYStream must not dial router on %s actor", phase)
			require.Equal(t, int32(0), dialCalls.Load(), "handlePTYStream must not call DialPTY on %s actor", phase)
		})
	}
}

func TestClassifyAttachEnd_ErrPTYUnsupported(t *testing.T) {
	unsupportedErr := fmt.Errorf("substrate: PTY attach failed (status 404): %w", runtime.ErrPTYUnsupported)

	t.Run("running actor returns 4501 attach_unsupported", func(t *testing.T) {
		prober := &fakeAttachProber{
			lookup:  lookupResolves,
			running: runningYes,
		}
		code, reason := classifyAttachEnd(context.Background(), unsupportedErr, false, prober)
		require.Equal(t, wsprotocol.ClosePTYAttachUnsupported, code)
		require.Equal(t, wsprotocol.CloseReasonAttachUnsupported, reason)
	})

	t.Run("deleted actor returns 4410 container_removed", func(t *testing.T) {
		prober := &fakeAttachProber{
			lookup: lookupAbsent,
		}
		code, reason := classifyAttachEnd(context.Background(), unsupportedErr, false, prober)
		require.Equal(t, wsprotocol.ClosePTYSessionGone, code)
		require.Equal(t, wsprotocol.CloseReasonContainerRemoved, reason)
	})

	t.Run("unknown running state stays retryable 4503 session_not_ready", func(t *testing.T) {
		prober := &fakeAttachProber{
			lookup:  lookupResolves,
			running: runningUnknown,
		}
		code, reason := classifyAttachEnd(context.Background(), unsupportedErr, false, prober)
		require.Equal(t, wsprotocol.ClosePTYUpstreamUnavailable, code)
		require.Equal(t, wsprotocol.CloseReasonSessionNotReady, reason)
	})
}

func TestBridgePTYStream_WriteErrorDoesNotRaceCleanExit(t *testing.T) {
	stream := newFakePTYStream()
	// Simulate remote write returning EIO just before stream.Read delivers trailing bytes + clean EOF.
	failingWriteStream := &writeErrPTYStream{
		fakePTYStream: stream,
		writeFailed:   make(chan struct{}),
	}

	h := &StreamHandler{
		streamID: "stream-write-race",
		slug:     "sub-write-race",
		dataCh:   make(chan []byte, 4),
		resizeCh: make(chan [2]int, 4),
		closeCh:  make(chan struct{}),
	}
	p := NewStreamPTYHandler(&ControlChannelClient{}, h, "scion-p1/actor-1", "substrate", "scion", "", 80, 24, nil, nil)

	done := make(chan error, 1)
	go func() { done <- p.bridgePTYStream(failingWriteStream) }()

	// Push input that fails Write on the remote PTY; bridge must NOT tear down stream before Read finishes.
	h.dataCh <- []byte("late-keystroke")
	<-failingWriteStream.writeFailed

	stream.finishClean()
	err := <-done
	requireCleanExitErr(t, err)
	require.True(t, p.cleanExit, "cleanExit must remain true when remote PTY finishes cleanly after a late Write error")
}

type writeErrPTYStream struct {
	*fakePTYStream
	writeFailedOnce sync.Once
	writeFailed     chan struct{}
}

func (w *writeErrPTYStream) Write(_ []byte) (int, error) {
	w.writeFailedOnce.Do(func() {
		if w.writeFailed != nil {
			close(w.writeFailed)
		}
	})
	return 0, io.ErrClosedPipe
}

// TestRawRuntimePhase_MultiProjectSameSlugSubstrate verifies that LookupAgent's
// rawRuntimePhase passes projectID via scopedNameFilter first so runtimes that
// omit ambiguous unscoped same-slug actors across projects (SubstrateRuntime)
// still report the authoritative phase. Without this, all three Substrate PTY
// guards (pre-attach suspended refusal, post-exit probe no-resume, and
// ErrPTYUnsupported 4501 classification) silently fail open when two projects
// share an agent slug.
func TestRawRuntimePhase_MultiProjectSameSlugSubstrate(t *testing.T) {
	newTwoProjectServer := func(phaseA, phaseB string) (*Server, *fakePTYDialerRuntime, *atomic.Int32, *atomic.Int32) {
		var execCalls, dialCalls atomic.Int32
		agentA := api.AgentInfo{
			Name:        "dev",
			ID:          "scion-projA/projA--dev",
			ContainerID: "scion-projA/projA--dev",
			Phase:       phaseA,
			Labels: map[string]string{
				"scion.name":               "dev",
				projectkeys.LabelProjectID: "projA",
			},
		}
		agentB := api.AgentInfo{
			Name:        "dev",
			ID:          "scion-projB/projB--dev",
			ContainerID: "scion-projB/projB--dev",
			Phase:       phaseB,
			Labels: map[string]string{
				"scion.name":               "dev",
				projectkeys.LabelProjectID: "projB",
			},
		}
		all := []api.AgentInfo{agentA, agentB}

		// Emulate SubstrateRuntime.List's ambiguity guard: when no project
		// scope is supplied and multiple projects share the requested slug,
		// return empty; when projectID is supplied, return only that project's
		// actor.
		listFn := func(_ context.Context, filter map[string]string) ([]api.AgentInfo, error) {
			proj := filter[projectkeys.LabelProjectID]
			if proj == "" {
				return nil, nil
			}
			var out []api.AgentInfo
			for _, a := range all {
				if a.Labels[projectkeys.LabelProjectID] == proj && (filter["scion.name"] == "" || a.Labels["scion.name"] == filter["scion.name"]) {
					out = append(out, a)
				}
			}
			return out, nil
		}

		rt := &fakePTYDialerRuntime{
			MockRuntime: runtime.MockRuntime{
				ListFunc: listFn,
			},
			execFn: func(_ context.Context, _ string, _ []string) (string, error) {
				execCalls.Add(1)
				return "", nil
			},
			dialFn: func(_ context.Context, _ string, _, _ int) (runtime.PTYStream, error) {
				dialCalls.Add(1)
				return nil, nil
			},
		}
		mgr := &filteringMockManager{}
		mgr.agents = all
		srv := New(DefaultServerConfig(), mgr, rt, config.RuntimeBuildRecord{})
		return srv, rt, &execCalls, &dialCalls
	}

	t.Run("suspended actor in projA with running same-slug actor in projB refuses attach without router dial", func(t *testing.T) {
		srv, rt, execCalls, dialCalls := newTwoProjectServer(string(state.PhaseSuspended), string(state.PhaseRunning))

		res, err := srv.LookupAgent(context.Background(), "dev", "projA")
		require.NoError(t, err)
		require.Equal(t, "scion-projA/projA--dev", res.ContainerID)
		require.Equal(t, string(state.PhaseSuspended), res.Phase)

		// Direct attach must refuse with 4410 agent_stopped without touching Exec or DialPTY.
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			srv.handleAgentAttach(w, r)
		}))
		defer ts.Close()

		wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/agents/dev/attach?projectId=projA"
		conn, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
		require.NoError(t, err)
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		defer func() { _ = conn.Close() }()

		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		_, _, err = conn.ReadMessage()
		var closeErr *websocket.CloseError
		require.ErrorAs(t, err, &closeErr)
		require.Equal(t, wsprotocol.ClosePTYSessionGone, closeErr.Code)
		require.Equal(t, wsprotocol.CloseReasonAgentStopped, closeErr.Text)
		require.Equal(t, int32(0), execCalls.Load())
		require.Equal(t, int32(0), dialCalls.Load())

		// Post-exit probe must also return probeAbsent without calling rt.Exec.
		prober := &attachEndProber{
			lookup:      srv,
			slug:        "dev",
			projectID:   "projA",
			runtimeCmd:  "substrate",
			containerID: "scion-projA/projA--dev",
			execUser:    "scion",
			rt:          rt,
		}
		require.Equal(t, probeAbsent, prober.probeHasSession(context.Background()))
		require.Equal(t, int32(0), execCalls.Load())
	})

	t.Run("running actor in projA with same-slug actor in projB classifies ErrPTYUnsupported as 4501", func(t *testing.T) {
		srv, rt, _, _ := newTwoProjectServer(string(state.PhaseRunning), string(state.PhaseRunning))

		prober := &attachEndProber{
			lookup:      srv,
			slug:        "dev",
			projectID:   "projA",
			runtimeCmd:  "substrate",
			containerID: "scion-projA/projA--dev",
			execUser:    "scion",
			rt:          rt,
		}
		unsupportedErr := fmt.Errorf("substrate: PTY attach failed (status 404): %w", runtime.ErrPTYUnsupported)
		code, reason := classifyAttachEnd(context.Background(), unsupportedErr, false, prober)
		require.Equal(t, wsprotocol.ClosePTYAttachUnsupported, code)
		require.Equal(t, wsprotocol.CloseReasonAttachUnsupported, reason)
	})
}
