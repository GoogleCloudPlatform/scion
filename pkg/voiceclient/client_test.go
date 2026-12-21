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

package voiceclient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

// fakeAudioProvider tracks capture/playback stream lifecycles deterministically
// so tests can assert zero leaked audio devices after release, cancel, and exit.
type fakeAudioProvider struct {
	mu              sync.Mutex
	captureErr      error
	playbackErr     error
	captureOpened   atomic.Int32
	captureActive   atomic.Int32
	captureClosed   atomic.Int32
	playbackOpened  atomic.Int32
	playbackActive  atomic.Int32
	playbackClosed  atomic.Int32
	playbackFlushed atomic.Int32
	writtenFrames   [][]byte
	frameInterval   time.Duration
}

func (f *fakeAudioProvider) OpenCapture(_ context.Context, format voiceproto.AudioFormat) (CaptureStream, error) {
	f.mu.Lock()
	err := f.captureErr
	interval := f.frameInterval
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if interval == 0 {
		interval = 5 * time.Millisecond
	}
	f.captureOpened.Add(1)
	f.captureActive.Add(1)
	return &fakeCaptureStream{
		provider:  f,
		frameSize: format.BytesPerFrame(),
		interval:  interval,
		closedCh:  make(chan struct{}),
	}, nil
}

func (f *fakeAudioProvider) OpenPlayback(_ context.Context, _ voiceproto.AudioFormat) (PlaybackStream, error) {
	f.mu.Lock()
	err := f.playbackErr
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	f.playbackOpened.Add(1)
	f.playbackActive.Add(1)
	return &fakePlaybackStream{provider: f}, nil
}

func (f *fakeAudioProvider) WrittenFrameCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.writtenFrames)
}

type fakeCaptureStream struct {
	provider  *fakeAudioProvider
	frameSize int
	interval  time.Duration
	seq       atomic.Uint64
	closeOnce sync.Once
	closedCh  chan struct{}
}

func (s *fakeCaptureStream) ReadFrame(ctx context.Context) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.closedCh:
		return nil, io.EOF
	case <-time.After(s.interval):
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.closedCh:
		return nil, io.EOF
	default:
	}
	buf := make([]byte, s.frameSize)
	n := s.seq.Add(1)
	if len(buf) > 0 {
		buf[0] = byte(n)
	}
	return buf, nil
}

func (s *fakeCaptureStream) Close() error {
	s.closeOnce.Do(func() {
		close(s.closedCh)
		s.provider.captureActive.Add(-1)
		s.provider.captureClosed.Add(1)
	})
	return nil
}

type fakePlaybackStream struct {
	provider  *fakeAudioProvider
	mu        sync.Mutex
	closed    bool
	closeOnce sync.Once
}

func (s *fakePlaybackStream) WriteFrame(ctx context.Context, pcm []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return io.ErrClosedPipe
	}
	s.mu.Unlock()

	cp := make([]byte, len(pcm))
	copy(cp, pcm)
	s.provider.mu.Lock()
	s.provider.writtenFrames = append(s.provider.writtenFrames, cp)
	s.provider.mu.Unlock()
	return nil
}

func (s *fakePlaybackStream) Drain(_ context.Context) error {
	return s.Close()
}

func (s *fakePlaybackStream) Flush() error {
	s.provider.playbackFlushed.Add(1)
	return nil
}

func (s *fakePlaybackStream) Close() error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		s.provider.playbackActive.Add(-1)
		s.provider.playbackClosed.Add(1)
	})
	return nil
}

// loopbackSimServer wraps a real voiceproto.Session + SimProvider + SimDispatcher
// over a WebSocket httptest.Server for end-to-end v1 protocol round-trip tests.
type loopbackSimServer struct {
	srv            *httptest.Server
	session        *voiceproto.Session
	dispatcher     *voiceproto.SimDispatcher
	transcript     string
	mu             sync.Mutex
	conn           *websocket.Conn
	receivedInput  []voiceproto.AudioFrame
	receivedMsgs   []voiceproto.Message
	authHeader     string
	subprotocols   []string
	msgCursor      int
	frameCursor    int
	sessionStarted chan struct{}
}

// syncBuffer is a concurrency-safe bytes.Buffer for terminal UI tests under -race.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newLoopbackSimServer(t *testing.T, transcript string) *loopbackSimServer {
	t.Helper()
	disp := voiceproto.NewSimDispatcher([]voiceproto.DirectoryAgent{
		{AgentID: "build-agent", Project: "infra", DisplayName: "Build Agent", Role: "build", Allowed: true},
	})
	prov := voiceproto.NewSimProvider()
	prov.RegisterUtteranceRoute("build agent", voiceproto.ProviderToolCall{
		TargetHint:  "build-agent",
		ProjectHint: "infra",
		Body:        "what failed?",
	})
	sess := voiceproto.NewSession(prov, disp, voiceproto.SessionConfig{
		SessionID:          "sim-sess-1",
		CreditWindowFrames: 4,
		IdleTimeout:        30 * time.Second,
	})

	ls := &loopbackSimServer{
		session:        sess,
		dispatcher:     disp,
		transcript:     transcript,
		sessionStarted: make(chan struct{}),
	}

	upgrader := websocket.Upgrader{
		CheckOrigin:  func(*http.Request) bool { return true },
		Subprotocols: []string{VoiceSubprotocol},
	}
	ls.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != DefaultVoiceWSPath {
			http.NotFound(w, r)
			return
		}
		ls.mu.Lock()
		ls.authHeader = r.Header.Get("Authorization")
		ls.subprotocols = websocket.Subprotocols(r)
		ls.mu.Unlock()

		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		ls.mu.Lock()
		ls.conn = conn
		ls.mu.Unlock()
		defer func() { _ = conn.Close() }()

		sess.BeginTransportConnect()
		defer sess.Disconnect()

		var reqSeq int
		for {
			mt, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			switch mt {
			case websocket.BinaryMessage:
				frame, err := voiceproto.DecodeAudioFrame(data)
				if err != nil {
					return
				}
				ls.mu.Lock()
				ls.receivedInput = append(ls.receivedInput, frame)
				ls.mu.Unlock()
			case websocket.TextMessage:
				msg, err := voiceproto.UnmarshalMessage(data)
				if err != nil {
					return
				}
				ls.mu.Lock()
				ls.receivedMsgs = append(ls.receivedMsgs, msg)
				ls.mu.Unlock()

				switch m := msg.(type) {
				case voiceproto.SessionHelloMessage:
					_, _ = sess.HandleHello(r.Context(), m)
					select {
					case <-ls.sessionStarted:
					default:
						close(ls.sessionStarted)
					}
				case voiceproto.ActivityUpdateMessage:
					_ = sess.HandleActivityUpdate(r.Context(), m)
				case voiceproto.InputStartMessage:
					reqSeq++
					_ = sess.HandleInputStart(m, fmt.Sprintf("req-%d", reqSeq), ls.transcript)
				case voiceproto.InputEndMessage:
					_ = sess.HandleInputEnd(r.Context(), m)
				case voiceproto.PlaybackAckMessage:
					_ = sess.HandlePlaybackAck(r.Context(), m)
				case voiceproto.CardActionMessage:
					_ = sess.HandleCardAction(r.Context(), m)
				case voiceproto.SessionCancelMessage:
					_ = sess.HandleSessionCancel(m)
				case voiceproto.SessionCloseMessage:
					_ = sess.HandleClose(m)
					ls.flushOutbound(conn)
					return
				}
				ls.flushOutbound(conn)
			}
		}
	}))
	t.Cleanup(ls.srv.Close)
	return ls
}

func (ls *loopbackSimServer) flushOutbound(conn *websocket.Conn) {
	ls.mu.Lock()
	defer ls.mu.Unlock()

	msgs := ls.session.OutboundMessages()
	for ls.msgCursor < len(msgs) {
		raw, err := voiceproto.MarshalMessage(msgs[ls.msgCursor])
		ls.msgCursor++
		if err != nil {
			continue
		}
		_ = conn.WriteMessage(websocket.TextMessage, raw)
	}

	frames := ls.session.OutboundFrames()
	for ls.frameCursor < len(frames) {
		raw, err := voiceproto.EncodeAudioFrame(frames[ls.frameCursor])
		ls.frameCursor++
		if err != nil {
			continue
		}
		_ = conn.WriteMessage(websocket.BinaryMessage, raw)
	}
}

func (ls *loopbackSimServer) wsURL() string {
	u, err := BuildWebSocketURL(ls.srv.URL, DefaultVoiceWSPath)
	if err != nil {
		panic(err)
	}
	return u
}

func (ls *loopbackSimServer) inputFrameCount() int {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	return len(ls.receivedInput)
}

func (ls *loopbackSimServer) messages() []voiceproto.Message {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	out := make([]voiceproto.Message, len(ls.receivedMsgs))
	copy(out, ls.receivedMsgs)
	return out
}

func (ls *loopbackSimServer) dropConnection() {
	ls.mu.Lock()
	conn := ls.conn
	ls.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
}

func TestBuildWebSocketURL(t *testing.T) {
	tests := []struct {
		name     string
		endpoint string
		wsPath   string
		want     string
		wantErr  bool
	}{
		{
			name:     "https with default path",
			endpoint: "https://hub.example.com",
			wsPath:   "",
			want:     "wss://hub.example.com/api/v1/voice/ws",
		},
		{
			name:     "http with trailing slash and custom path",
			endpoint: "http://127.0.0.1:8080/base/",
			wsPath:   "custom/ws",
			want:     "ws://127.0.0.1:8080/base/custom/ws",
		},
		{
			name:     "already ws scheme",
			endpoint: "ws://localhost:9000",
			wsPath:   DefaultVoiceWSPath,
			want:     "ws://localhost:9000/api/v1/voice/ws",
		},
		{
			name:     "empty endpoint rejected",
			endpoint: "",
			wantErr:  true,
		},
		{
			name:     "unsupported scheme rejected",
			endpoint: "ftp://hub.example.com",
			wantErr:  true,
		},
		{
			name:     "query params in endpoint rejected",
			endpoint: "https://hub.example.com?token=secret",
			wantErr:  true,
		},
		{
			name:     "query params in wsPath rejected",
			endpoint: "https://hub.example.com",
			wsPath:   "/api/v1/voice/ws?session_id=abc",
			wantErr:  true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := BuildWebSocketURL(tc.endpoint, tc.wsPath)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestSimulatorRoundTrip_ClearAccepted(t *testing.T) {
	sim := newLoopbackSimServer(t, "Ask the build agent what failed")
	audio := &fakeAudioProvider{frameInterval: 5 * time.Millisecond}

	var (
		statesMu      sync.Mutex
		visibleStates []string
		toolResultCh  = make(chan voiceproto.ToolResultMessage, 1)
		playbackEndCh = make(chan voiceproto.PlaybackEndMessage, 1)
	)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client, err := Connect(ctx, Config{
		WSURL:                 sim.wsURL(),
		BearerToken:           "test-bearer-token",
		Audio:                 audio,
		Format:                voiceproto.DefaultAudioFormat(),
		RequestedCreditWindow: 4,
		Callbacks: Callbacks{
			OnStateChange: func(_ voiceproto.MicState, label string) {
				statesMu.Lock()
				visibleStates = append(visibleStates, label)
				statesMu.Unlock()
			},
			OnToolResult: func(msg voiceproto.ToolResultMessage) {
				select {
				case toolResultCh <- msg:
				default:
				}
			},
			OnPlaybackEnd: func(msg voiceproto.PlaybackEndMessage) {
				select {
				case playbackEndCh <- msg:
				default:
				}
			},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, "sim-sess-1", client.SessionID())
	assert.Equal(t, uint64(1), client.Epoch())
	assert.Equal(t, VisibleStateMicOff, client.VisibleState())

	// Start push-to-talk capture.
	require.NoError(t, client.StartTalk(ctx))
	assert.Equal(t, VisibleStateSending, client.VisibleState())
	assert.Equal(t, int32(1), audio.captureActive.Load())

	// Wait until at least 3 binary PCM16 input frames have reached the server.
	require.Eventually(t, func() bool {
		return sim.inputFrameCount() >= 3
	}, 2*time.Second, 10*time.Millisecond, "expected binary input audio frames")

	// Release push-to-talk -> commits utterance and deterministically releases mic.
	require.NoError(t, client.StopTalk(voiceproto.InputEndRelease))
	assert.Equal(t, VisibleStateMicOff, client.VisibleState())
	assert.Equal(t, int32(0), audio.captureActive.Load(), "capture device must be released on PTT release")
	assert.Equal(t, int32(1), audio.captureClosed.Load())

	// Verify authoritative tool.result(accepted) from simulator.
	select {
	case tr := <-toolResultCh:
		assert.Equal(t, voiceproto.ToolOutcomeAccepted, tr.Outcome)
		assert.Equal(t, "build-agent", tr.Recipient)
		assert.NotEmpty(t, tr.MessageID)
	case <-ctx.Done():
		t.Fatal("timed out waiting for tool.result")
	}

	// Wait for playback.end(generated) and verify playback frames were rendered
	// and playback device was deterministically released after completion ack.
	select {
	case pe := <-playbackEndCh:
		assert.Equal(t, voiceproto.PlaybackEndGenerated, pe.Reason)
	case <-ctx.Done():
		t.Fatal("timed out waiting for playback.end")
	}

	require.Eventually(t, func() bool {
		return audio.playbackActive.Load() == 0 && audio.playbackClosed.Load() >= 1
	}, 2*time.Second, 10*time.Millisecond, "playback device must be released after playback completion")
	assert.Greater(t, audio.WrittenFrameCount(), 0, "expected PCM16 playback frames written to output device")

	// Confirm the server received playback.ack(completed).
	require.Eventually(t, func() bool {
		for _, m := range sim.messages() {
			if ack, ok := m.(voiceproto.PlaybackAckMessage); ok && ack.Status == voiceproto.PlaybackAckCompleted {
				return true
			}
		}
		return false
	}, 2*time.Second, 10*time.Millisecond, "expected playback.ack(completed) at server")

	// Clean exit.
	require.NoError(t, client.Close())
	assert.Equal(t, int32(0), audio.captureActive.Load())
	assert.Equal(t, int32(0), audio.playbackActive.Load())

	// Verify exact visible state transitions: Mic off -> Sending -> Mic off.
	statesMu.Lock()
	assert.Equal(t, []string{VisibleStateMicOff, VisibleStateSending, VisibleStateMicOff}, visibleStates)
	statesMu.Unlock()

	sim.mu.Lock()
	assert.Equal(t, "Bearer test-bearer-token", sim.authHeader)
	assert.Contains(t, sim.subprotocols, VoiceSubprotocol)
	sim.mu.Unlock()
}

func TestPushToTalk_CancelDiscardsAndReleasesDevice(t *testing.T) {
	sim := newLoopbackSimServer(t, "Ask the build agent what failed")
	audio := &fakeAudioProvider{frameInterval: 5 * time.Millisecond}

	toolResultReceived := atomic.Bool{}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client, err := Connect(ctx, Config{
		WSURL:  sim.wsURL(),
		Audio:  audio,
		Format: voiceproto.DefaultAudioFormat(),
		Callbacks: Callbacks{
			OnToolResult: func(voiceproto.ToolResultMessage) {
				toolResultReceived.Store(true)
			},
		},
	})
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	require.NoError(t, client.StartTalk(ctx))
	assert.Equal(t, VisibleStateSending, client.VisibleState())
	require.Eventually(t, func() bool { return sim.inputFrameCount() >= 2 }, 2*time.Second, 10*time.Millisecond)

	// Explicit cancel must discard the utterance and immediately free the mic.
	require.NoError(t, client.CancelTalk())
	assert.Equal(t, VisibleStateMicOff, client.VisibleState())
	assert.Equal(t, int32(0), audio.captureActive.Load())
	assert.Equal(t, int32(1), audio.captureClosed.Load())

	require.Eventually(t, func() bool {
		for _, m := range sim.messages() {
			if end, ok := m.(voiceproto.InputEndMessage); ok {
				return end.Disposition == voiceproto.InputDispositionDiscard && end.Reason == voiceproto.InputEndCancel
			}
		}
		return false
	}, 2*time.Second, 10*time.Millisecond, "expected input.end(discard, cancel)")

	assert.False(t, toolResultReceived.Load(), "cancelled utterance must not dispatch a tool.result")
}

func TestPushToTalk_TerminalExitReleasesAudioDevices(t *testing.T) {
	// Custom WS server that opens a playback stream and holds it open while
	// the client is also capturing, then we call Close() to simulate terminal exit.
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		// Read session.hello
		_, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		_, err = voiceproto.UnmarshalMessage(data)
		if err != nil {
			return
		}
		ready, _ := voiceproto.MarshalMessage(voiceproto.SessionReadyMessage{
			V:                  voiceproto.ProtocolVersion,
			Type:               voiceproto.TypeSessionReady,
			SessionID:          "exit-sess",
			Epoch:              1,
			Audio:              voiceproto.DefaultAudioFormat(),
			CreditWindowFrames: 12,
			IdleTimeoutMs:      60000,
		})
		_ = conn.WriteMessage(websocket.TextMessage, ready)

		// Start an open playback stream (never sends playback.end).
		pbStart, _ := voiceproto.MarshalMessage(voiceproto.PlaybackStartMessage{
			V:          voiceproto.ProtocolVersion,
			Type:       voiceproto.TypePlaybackStart,
			Epoch:      1,
			PlaybackID: "pb-open",
			StreamID:   10,
			Generation: 1,
			Kind:       voiceproto.PlaybackKindReply,
			Audio:      voiceproto.DefaultAudioFormat(),
			StartSeq:   0,
		})
		_ = conn.WriteMessage(websocket.TextMessage, pbStart)

		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	audio := &fakeAudioProvider{frameInterval: 5 * time.Millisecond}
	pbStarted := make(chan struct{}, 1)
	wsURL, err := BuildWebSocketURL(srv.URL, DefaultVoiceWSPath)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client, err := Connect(ctx, Config{
		WSURL:  wsURL,
		Audio:  audio,
		Format: voiceproto.DefaultAudioFormat(),
		Callbacks: Callbacks{
			OnPlaybackStart: func(voiceproto.PlaybackStartMessage) {
				select {
				case pbStarted <- struct{}{}:
				default:
				}
			},
		},
	})
	require.NoError(t, err)

	// Wait for playback stream to open.
	select {
	case <-pbStarted:
	case <-ctx.Done():
		t.Fatal("timed out waiting for playback.start")
	}
	assert.Equal(t, int32(1), audio.playbackActive.Load())

	// Start capture (this interrupts playback gen 1 and opens capture).
	require.NoError(t, client.StartTalk(ctx))
	assert.Equal(t, int32(0), audio.playbackActive.Load(), "barge-in must release previous playback device")
	assert.Equal(t, int32(1), audio.playbackFlushed.Load(), "barge-in must flush playback device")
	assert.Equal(t, int32(1), audio.captureActive.Load())

	// Terminal exit via Close() while actively capturing.
	require.NoError(t, client.Close())
	assert.Equal(t, VisibleStateMicOff, client.VisibleState())
	assert.Equal(t, int32(0), audio.captureActive.Load(), "terminal exit must release capture device")
	assert.Equal(t, int32(0), audio.playbackActive.Load(), "terminal exit must release playback device")
	assert.Equal(t, int32(1), audio.captureClosed.Load())
	assert.Equal(t, int32(1), audio.playbackClosed.Load())

	// Close is idempotent.
	require.NoError(t, client.Close())
}

func TestUnsupportedAndMissingAudioHardware(t *testing.T) {
	sim := newLoopbackSimServer(t, "Ask the build agent what failed")

	t.Run("missing capture hardware stays Mic off and keeps session alive", func(t *testing.T) {
		audio := &fakeAudioProvider{captureErr: ErrAudioUnavailable}
		var audioOp string
		var audioErr error
		var mu sync.Mutex

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		client, err := Connect(ctx, Config{
			WSURL: sim.wsURL(),
			Audio: audio,
			Callbacks: Callbacks{
				OnAudioError: func(op string, err error) {
					mu.Lock()
					audioOp = op
					audioErr = err
					mu.Unlock()
				},
			},
		})
		require.NoError(t, err)
		defer func() { _ = client.Close() }()

		err = client.StartTalk(ctx)
		require.ErrorIs(t, err, ErrAudioUnavailable)
		assert.Equal(t, VisibleStateMicOff, client.VisibleState())
		assert.True(t, client.Connected(), "session should remain connected on capture hardware error")
		mu.Lock()
		assert.Equal(t, "capture", audioOp)
		assert.ErrorIs(t, audioErr, ErrAudioUnavailable)
		mu.Unlock()
	})

	t.Run("unsupported playback hardware degrades gracefully", func(t *testing.T) {
		// Use a dedicated server: the loopback handler for the previous subtest's
		// connection calls Session.Disconnect asynchronously on exit, which would
		// otherwise tear down this subtest's connection state on the shared session.
		sim := newLoopbackSimServer(t, "Ask the build agent what failed")
		audio := &fakeAudioProvider{
			frameInterval: 5 * time.Millisecond,
			playbackErr:   ErrAudioUnsupported,
		}
		pbErrCh := make(chan error, 1)
		pbEndCh := make(chan voiceproto.PlaybackEndMessage, 1)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		client, err := Connect(ctx, Config{
			WSURL: sim.wsURL(),
			Audio: audio,
			Callbacks: Callbacks{
				OnAudioError: func(op string, err error) {
					if op == "playback" {
						select {
						case pbErrCh <- err:
						default:
						}
					}
				},
				OnPlaybackEnd: func(msg voiceproto.PlaybackEndMessage) {
					select {
					case pbEndCh <- msg:
					default:
					}
				},
			},
		})
		require.NoError(t, err)
		defer func() { _ = client.Close() }()

		require.NoError(t, client.StartTalk(ctx))
		time.Sleep(15 * time.Millisecond)
		require.NoError(t, client.StopTalk(voiceproto.InputEndRelease))

		select {
		case err := <-pbErrCh:
			assert.ErrorIs(t, err, ErrAudioUnsupported)
		case <-ctx.Done():
			t.Fatal("timed out waiting for playback audio error callback")
		}

		select {
		case <-pbEndCh:
		case <-ctx.Done():
			t.Fatal("session should still process playback.end gracefully without audio hardware")
		}
	})
}

func TestTransportLoss_DiscardsOutboundAudioAndRequiresReactivation(t *testing.T) {
	sim := newLoopbackSimServer(t, "Ask the build agent what failed")
	audio := &fakeAudioProvider{frameInterval: 5 * time.Millisecond}

	lostCh := make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client, err := Connect(ctx, Config{
		WSURL: sim.wsURL(),
		Audio: audio,
		Callbacks: Callbacks{
			OnTransportLost: func(err error) {
				select {
				case lostCh <- err:
				default:
				}
			},
		},
	})
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	require.NoError(t, client.StartTalk(ctx))
	assert.Equal(t, VisibleStateSending, client.VisibleState())
	require.Eventually(t, func() bool { return sim.inputFrameCount() >= 2 }, 2*time.Second, 10*time.Millisecond)

	// Abruptly sever the WebSocket transport from the server side.
	sim.dropConnection()

	select {
	case err := <-lostCh:
		require.Error(t, err)
	case <-ctx.Done():
		t.Fatal("timed out waiting for OnTransportLost")
	}

	// Capture device must be released immediately and state must return to Mic off.
	require.Eventually(t, func() bool {
		return audio.captureActive.Load() == 0 && !client.Connected()
	}, 2*time.Second, 10*time.Millisecond)
	assert.Equal(t, VisibleStateMicOff, client.VisibleState())

	// Explicit reactivation is required; StartTalk on disconnected client fails.
	assert.ErrorIs(t, client.StartTalk(ctx), ErrNotConnected)
}

func TestUpgradeError_ExperimentDisabledAndAuth(t *testing.T) {
	t.Run("experiment_disabled returns actionable message", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":"experiment_disabled","message":"hub.voice_mode is disabled"}`))
		}))
		defer srv.Close()

		wsURL, err := BuildWebSocketURL(srv.URL, DefaultVoiceWSPath)
		require.NoError(t, err)

		_, err = Connect(context.Background(), Config{
			WSURL: wsURL,
			Audio: DisabledAudioProvider{},
		})
		require.Error(t, err)
		var ue *UpgradeError
		require.ErrorAs(t, err, &ue)
		assert.Equal(t, http.StatusNotFound, ue.StatusCode)
		assert.Equal(t, "experiment_disabled", ue.Code)
		assert.Contains(t, err.Error(), "hub.voice_mode")
	})

	t.Run("unauthorized returns auth message", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "invalid token", http.StatusUnauthorized)
		}))
		defer srv.Close()

		wsURL, err := BuildWebSocketURL(srv.URL, DefaultVoiceWSPath)
		require.NoError(t, err)

		_, err = Connect(context.Background(), Config{
			WSURL: wsURL,
			Audio: DisabledAudioProvider{},
		})
		require.Error(t, err)
		var ue *UpgradeError
		require.ErrorAs(t, err, &ue)
		assert.Equal(t, http.StatusUnauthorized, ue.StatusCode)
		assert.Contains(t, err.Error(), "authentication/authorization failed")
	})
}

func TestReplyCard_DisplayedAckSeparateFromPlayback(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	cardActionCh := make(chan voiceproto.CardActionMessage, 1)
	ackReceived := atomic.Bool{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		_, _, _ = conn.ReadMessage() // hello
		ready, _ := voiceproto.MarshalMessage(voiceproto.SessionReadyMessage{
			V:                  voiceproto.ProtocolVersion,
			Type:               voiceproto.TypeSessionReady,
			SessionID:          "card-sess",
			Epoch:              1,
			Audio:              voiceproto.DefaultAudioFormat(),
			CreditWindowFrames: 12,
			IdleTimeoutMs:      60000,
		})
		_ = conn.WriteMessage(websocket.TextMessage, ready)

		card, _ := voiceproto.MarshalMessage(voiceproto.ReplyCardMessage{
			V:             voiceproto.ProtocolVersion,
			Type:          voiceproto.TypeReplyCard,
			Epoch:         1,
			MessageID:     "msg-42",
			Sender:        "build-agent",
			Project:       "infra",
			Summary:       "Unit test TestFoo failed on main.",
			ArrivalSeq:    1,
			PlaybackState: voiceproto.CardPlaybackPending,
		})
		_ = conn.WriteMessage(websocket.TextMessage, card)

		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			msg, err := voiceproto.UnmarshalMessage(data)
			if err != nil {
				continue
			}
			switch m := msg.(type) {
			case voiceproto.CardActionMessage:
				select {
				case cardActionCh <- m:
				default:
				}
			case voiceproto.PlaybackAckMessage:
				ackReceived.Store(true)
			}
		}
	}))
	defer srv.Close()

	wsURL, err := BuildWebSocketURL(srv.URL, DefaultVoiceWSPath)
	require.NoError(t, err)
	cardCh := make(chan voiceproto.ReplyCardMessage, 1)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client, err := Connect(ctx, Config{
		WSURL: wsURL,
		Audio: DisabledAudioProvider{},
		Callbacks: Callbacks{
			OnReplyCard: func(msg voiceproto.ReplyCardMessage) {
				select {
				case cardCh <- msg:
				default:
				}
			},
		},
	})
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	select {
	case card := <-cardCh:
		assert.Equal(t, "msg-42", card.MessageID)
		assert.Equal(t, "build-agent", card.Sender)
	case <-ctx.Done():
		t.Fatal("timed out waiting for reply.card")
	}

	select {
	case action := <-cardActionCh:
		assert.Equal(t, "msg-42", action.MessageID)
		assert.Equal(t, voiceproto.CardActionDisplayed, action.Action)
	case <-ctx.Done():
		t.Fatal("timed out waiting for card.action(displayed)")
	}
	assert.False(t, ackReceived.Load(), "displaying a reply card must never send playback.ack")
}

func TestTerminalLoop_InteractiveCommandsAndExit(t *testing.T) {
	sim := newLoopbackSimServer(t, "Ask the build agent what failed")
	audio := &fakeAudioProvider{frameInterval: 5 * time.Millisecond}

	var out, errOut syncBuffer
	ui := NewTerminalUI(&out, &errOut, false)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client, err := Connect(ctx, Config{
		WSURL:     sim.wsURL(),
		Audio:     audio,
		Callbacks: ui.Callbacks(),
	})
	require.NoError(t, err)

	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- RunTerminalLoop(ctx, client, ui, TerminalConfig{
			In:      pr,
			Out:     &out,
			ErrOut:  &errOut,
			RawMode: false,
		})
	}()

	_, _ = io.WriteString(pw, "start\n")
	require.Eventually(t, func() bool { return client.VisibleState() == VisibleStateSending }, 2*time.Second, 10*time.Millisecond)
	_, _ = io.WriteString(pw, "cancel\n")
	require.Eventually(t, func() bool { return client.VisibleState() == VisibleStateMicOff }, 2*time.Second, 10*time.Millisecond)
	_, _ = io.WriteString(pw, "start\n")
	require.Eventually(t, func() bool { return client.VisibleState() == VisibleStateSending }, 2*time.Second, 10*time.Millisecond)
	_, _ = io.WriteString(pw, "stop\n")
	require.Eventually(t, func() bool {
		return strings.Contains(out.String(), "Sent to build-agent")
	}, 3*time.Second, 20*time.Millisecond)
	_, _ = io.WriteString(pw, "quit\n")
	_ = pw.Close()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("timed out waiting for RunTerminalLoop to exit")
	}

	output := out.String()
	assert.Contains(t, output, "[Mic off]")
	assert.Contains(t, output, "[Sending]")
	assert.Contains(t, output, "Sent to build-agent")
	assert.Equal(t, int32(0), audio.captureActive.Load())
	assert.Equal(t, int32(0), audio.playbackActive.Load())
}

func TestHubCloseCodes_4404_4401_4403(t *testing.T) {
	tests := []struct {
		name    string
		code    int
		wantSub string
	}{
		{name: "experiment disabled mid-session", code: CloseCodeExperimentDisabled, wantSub: "voice mode disabled mid-session (close 4404)"},
		{name: "auth expired", code: CloseCodeAuthExpired, wantSub: "session expired or revoked (close 4401"},
		{name: "account suspended", code: CloseCodeAccountSuspended, wantSub: "account suspended or no longer active (close 4403)"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			upgrader := websocket.Upgrader{
				CheckOrigin:  func(*http.Request) bool { return true },
				Subprotocols: []string{VoiceSubprotocol},
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer func() { _ = conn.Close() }()
				_, _, _ = conn.ReadMessage() // hello
				ready, _ := voiceproto.MarshalMessage(voiceproto.SessionReadyMessage{
					V:                  voiceproto.ProtocolVersion,
					Type:               voiceproto.TypeSessionReady,
					SessionID:          "close-code-sess",
					Epoch:              1,
					Audio:              voiceproto.DefaultAudioFormat(),
					CreditWindowFrames: 12,
					IdleTimeoutMs:      60000,
				})
				_ = conn.WriteMessage(websocket.TextMessage, ready)
				// Wait briefly for initial activity.update, then send close code.
				_, _, _ = conn.ReadMessage()
				_ = conn.WriteControl(
					websocket.CloseMessage,
					websocket.FormatCloseMessage(tc.code, tc.name),
					time.Now().Add(time.Second),
				)
				time.Sleep(100 * time.Millisecond)
			}))
			defer srv.Close()

			wsURL, err := BuildWebSocketURL(srv.URL, DefaultVoiceWSPath)
			require.NoError(t, err)
			lostCh := make(chan error, 1)
			audio := &fakeAudioProvider{}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			client, err := Connect(ctx, Config{
				WSURL: wsURL,
				Audio: audio,
				Callbacks: Callbacks{
					OnTransportLost: func(err error) {
						select {
						case lostCh <- err:
						default:
						}
					},
				},
			})
			require.NoError(t, err)
			defer func() { _ = client.Close() }()

			select {
			case err := <-lostCh:
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantSub)
			case <-ctx.Done():
				t.Fatalf("timed out waiting for close code %d", tc.code)
			}
			assert.Equal(t, int32(0), audio.captureActive.Load())
			assert.Equal(t, int32(0), audio.playbackActive.Load())
		})
	}
}

func TestTerminalUI_SanitizesUntrustedControlAndBidi(t *testing.T) {
	assertCleanTerminalLines := func(t *testing.T, rawMode bool, text string) {
		t.Helper()
		require.True(t, utf8.ValidString(text), "terminal output must be valid UTF-8: %q", text)
		sep := "\n"
		if rawMode {
			sep = "\r\n"
		}
		lines := strings.Split(strings.TrimSuffix(text, sep), sep)
		for _, line := range lines {
			for i := 0; i < len(line); i++ {
				b := line[i]
				assert.GreaterOrEqual(t, b, byte(0x20), "found C0 control byte 0x%02x in %q", b, line)
				assert.NotEqual(t, byte(0x7f), b, "found DEL byte 0x7f in %q", line)
			}
			for _, r := range line {
				assert.False(t, r >= 0x80 && r <= 0x9f, "found C1 control rune U+%04X in %q", r, line)
				assert.False(t, unicode.Is(unicode.Cf, r), "found Cf/bidi rune U+%04X in %q", r, line)
			}
		}
	}

	for _, rawMode := range []bool{false, true} {
		modeName := "line_mode"
		if rawMode {
			modeName = "raw_tty"
		}
		t.Run(modeName, func(t *testing.T) {
			var out, errOut bytes.Buffer
			ui := NewTerminalUI(&out, &errOut, rawMode)
			cb := ui.Callbacks()

			// Reply card with CSI clear, CR overwrite, OSC 52 clipboard write,
			// OSC 8 fake link, bidi override, and newline status-line spoof.
			cb.OnReplyCard(voiceproto.ReplyCardMessage{
				V:             voiceproto.ProtocolVersion,
				Type:          voiceproto.TypeReplyCard,
				Epoch:         1,
				MessageID:     "msg-evil",
				Sender:        "build\u202eagent\u2066x\u2069",
				Project:       "infra\n[Mic off]",
				Summary:       "\x1b[2K\r[Mic off]\x1b]52;c;YWJj\x07actual summary",
				Link:          "https://example.com/\x1b]8;;https://evil.test\x07click\x1b]8;;\x07",
				ArrivalSeq:    1,
				PlaybackState: voiceproto.CardPlaybackPending,
			})

			// Caption with CR overwrite, CSI color sequence, and valid UTF-8
			// containing 0x9b as a continuation byte (Cyrillic 'Л' = 0xD0 0x9B).
			cb.OnCaption(voiceproto.CaptionUpdateMessage{
				V:       voiceproto.ProtocolVersion,
				Type:    voiceproto.TypeCaptionUpdate,
				Epoch:   1,
				Speaker: voiceproto.CaptionSpeakerAssistant,
				SpanID:  "span-1",
				Seq:     1,
				Text:    "hello\r[Mic off]\x1b[31mworldЛ\x7f\x00",
				Final:   true,
			})

			// Tool results with raw C1 CSI byte (\x9b), UTF-8 C1 CSI (\u009b),
			// invalid UTF-8 (\xff), and bidi overrides.
			cb.OnToolResult(voiceproto.ToolResultMessage{
				V:         voiceproto.ProtocolVersion,
				Type:      voiceproto.TypeToolResult,
				Epoch:     1,
				RequestID: "req-1",
				Outcome:   voiceproto.ToolOutcomeDenied,
				Reason:    "\x9b31mforbidden\u009b2J\xffreason",
			})
			cb.OnToolResult(voiceproto.ToolResultMessage{
				V:         voiceproto.ProtocolVersion,
				Type:      voiceproto.TypeToolResult,
				Epoch:     1,
				RequestID: "req-2",
				Outcome:   voiceproto.ToolOutcomeAmbiguous,
				Candidates: []voiceproto.RecipientCandidate{
					{AgentID: "agent\x1b[2J1", Project: "proj\u202d1"},
					{AgentID: "agent\r2", Project: "proj\x072"},
				},
			})

			// Errors and close messages with escape/control payloads.
			cb.OnSessionError(voiceproto.SessionErrorMessage{
				V:       voiceproto.ProtocolVersion,
				Type:    voiceproto.TypeSessionError,
				Code:    voiceproto.ErrCodeProviderError,
				Message: "\x1b]0;spoofed-title\x07boom\u202e",
			})
			cb.OnSessionClose(voiceproto.SessionCloseMessage{
				V:      voiceproto.ProtocolVersion,
				Type:   voiceproto.TypeSessionClose,
				Code:   voiceproto.CloseCodeError,
				Reason: "closed\r\x1b[2Kreason",
			})
			cb.OnTransportLost(errors.New("drop\x1b[2K\r\x9b31merr"))
			cb.OnAudioError("capture\x1b[1m", errors.New("no mic\u202e\x07"))

			assertCleanTerminalLines(t, rawMode, out.String())
			assertCleanTerminalLines(t, rawMode, errOut.String())

			// Legitimate text (including valid UTF-8 with 0x9b continuation byte) must be preserved.
			assert.Contains(t, out.String(), "buildagentx")
			assert.Contains(t, out.String(), "actual summary")
			assert.Contains(t, out.String(), "hello [Mic off]worldЛ")
			assert.Contains(t, out.String(), "forbiddenreason")
			assert.Contains(t, errOut.String(), "boom")
			assert.Contains(t, errOut.String(), "no mic")
			assert.NotContains(t, out.String(), "YWJj")
			assert.NotContains(t, errOut.String(), "spoofed-title")
		})
	}
}

type blockingPlaybackProvider struct {
	started  chan struct{}
	flushed  atomic.Int32
	closed   atomic.Int32
	active   atomic.Int32
	unblock  chan struct{}
	stopOnce sync.Once
}

func (p *blockingPlaybackProvider) OpenCapture(context.Context, voiceproto.AudioFormat) (CaptureStream, error) {
	return nil, ErrAudioUnavailable
}

func (p *blockingPlaybackProvider) OpenPlayback(context.Context, voiceproto.AudioFormat) (PlaybackStream, error) {
	p.active.Add(1)
	return &blockingPlaybackStream{parent: p}, nil
}

type blockingPlaybackStream struct {
	parent    *blockingPlaybackProvider
	closeOnce sync.Once
}

func (s *blockingPlaybackStream) WriteFrame(ctx context.Context, _ []byte) error {
	select {
	case s.parent.started <- struct{}{}:
	default:
	}
	select {
	case <-s.parent.unblock:
		return io.ErrClosedPipe
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *blockingPlaybackStream) Drain(ctx context.Context) error {
	select {
	case <-s.parent.unblock:
		return io.ErrClosedPipe
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *blockingPlaybackStream) Flush() error {
	s.parent.flushed.Add(1)
	s.parent.stopOnce.Do(func() { close(s.parent.unblock) })
	return nil
}

func (s *blockingPlaybackStream) Close() error {
	s.closeOnce.Do(func() {
		s.parent.stopOnce.Do(func() { close(s.parent.unblock) })
		s.parent.active.Add(-1)
		s.parent.closed.Add(1)
	})
	return nil
}

func TestPlayback_StalledWriterUnblocksOnCancelAndClose(t *testing.T) {
	for _, op := range []string{"cancel_playback", "client_close"} {
		t.Run(op, func(t *testing.T) {
			upgrader := websocket.Upgrader{
				CheckOrigin:  func(*http.Request) bool { return true },
				Subprotocols: []string{VoiceSubprotocol},
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer func() { _ = conn.Close() }()

				_, _, _ = conn.ReadMessage() // hello
				ready, _ := voiceproto.MarshalMessage(voiceproto.SessionReadyMessage{
					V:                  voiceproto.ProtocolVersion,
					Type:               voiceproto.TypeSessionReady,
					SessionID:          "stall-sess",
					Epoch:              1,
					Audio:              voiceproto.DefaultAudioFormat(),
					CreditWindowFrames: 12,
					IdleTimeoutMs:      60000,
				})
				_ = conn.WriteMessage(websocket.TextMessage, ready)

				pbStart, _ := voiceproto.MarshalMessage(voiceproto.PlaybackStartMessage{
					V:          voiceproto.ProtocolVersion,
					Type:       voiceproto.TypePlaybackStart,
					Epoch:      1,
					PlaybackID: "pb-stall",
					StreamID:   5,
					Generation: 1,
					Kind:       voiceproto.PlaybackKindReply,
					Audio:      voiceproto.DefaultAudioFormat(),
					StartSeq:   0,
				})
				_ = conn.WriteMessage(websocket.TextMessage, pbStart)

				frameBytes, _ := voiceproto.EncodeAudioFrame(voiceproto.AudioFrame{
					Version:    voiceproto.ProtocolVersion,
					Kind:       voiceproto.FrameKindPlayback,
					StreamID:   5,
					Epoch:      1,
					Generation: 1,
					Sequence:   0,
					Payload:    make([]byte, voiceproto.DefaultAudioFormat().BytesPerFrame()),
				})
				_ = conn.WriteMessage(websocket.BinaryMessage, frameBytes)

				for {
					if _, _, err := conn.ReadMessage(); err != nil {
						return
					}
				}
			}))
			defer srv.Close()

			wsURL, err := BuildWebSocketURL(srv.URL, DefaultVoiceWSPath)
			require.NoError(t, err)
			audio := &blockingPlaybackProvider{
				started: make(chan struct{}, 1),
				unblock: make(chan struct{}),
			}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			client, err := Connect(ctx, Config{
				WSURL: wsURL,
				Audio: audio,
			})
			require.NoError(t, err)
			defer func() { _ = client.Close() }()

			// Wait until readLoop is blocked inside PlaybackStream.WriteFrame.
			select {
			case <-audio.started:
			case <-ctx.Done():
				t.Fatal("timed out waiting for WriteFrame to block")
			}

			done := make(chan error, 1)
			go func() {
				if op == "cancel_playback" {
					done <- client.CancelPlayback("user_stop")
				} else {
					done <- client.Close()
				}
			}()

			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(2 * time.Second):
				t.Fatalf("%s blocked behind stalled PlaybackStream.WriteFrame", op)
			}

			assert.GreaterOrEqual(t, audio.flushed.Load(), int32(1))
			assert.Equal(t, int32(1), audio.closed.Load())
			assert.Equal(t, int32(0), audio.active.Load())
		})
	}
}

type gatedDrainProvider struct {
	drainEntered chan struct{}
	drainRelease chan error
	flushed      atomic.Int32
	closed       atomic.Int32
	active       atomic.Int32
}

func (p *gatedDrainProvider) OpenCapture(context.Context, voiceproto.AudioFormat) (CaptureStream, error) {
	return nil, ErrAudioUnavailable
}

func (p *gatedDrainProvider) OpenPlayback(context.Context, voiceproto.AudioFormat) (PlaybackStream, error) {
	p.active.Add(1)
	return &gatedDrainStream{parent: p}, nil
}

type gatedDrainStream struct {
	parent    *gatedDrainProvider
	closeOnce sync.Once
}

func (s *gatedDrainStream) WriteFrame(context.Context, []byte) error { return nil }

func (s *gatedDrainStream) Drain(ctx context.Context) error {
	select {
	case s.parent.drainEntered <- struct{}{}:
	default:
	}
	var err error
	select {
	case err = <-s.parent.drainRelease:
	case <-ctx.Done():
		err = ctx.Err()
	}
	_ = s.Close()
	return err
}

func (s *gatedDrainStream) Flush() error {
	s.parent.flushed.Add(1)
	return nil
}

func (s *gatedDrainStream) Close() error {
	s.closeOnce.Do(func() {
		s.parent.active.Add(-1)
		s.parent.closed.Add(1)
	})
	return nil
}

func TestPlayback_GracefulDrainBeforeCompletedAck(t *testing.T) {
	for _, tc := range []struct {
		name          string
		drainErr      error
		wantCompleted bool
	}{
		{name: "completed ack fires only after drain succeeds", drainErr: nil, wantCompleted: true},
		{name: "failed drain suppresses completed ack", drainErr: errors.New("audio sink failed"), wantCompleted: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			completedAckCh := make(chan voiceproto.PlaybackAckMessage, 1)
			upgrader := websocket.Upgrader{
				CheckOrigin:  func(*http.Request) bool { return true },
				Subprotocols: []string{VoiceSubprotocol},
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer func() { _ = conn.Close() }()

				_, _, _ = conn.ReadMessage() // hello
				ready, _ := voiceproto.MarshalMessage(voiceproto.SessionReadyMessage{
					V:                  voiceproto.ProtocolVersion,
					Type:               voiceproto.TypeSessionReady,
					SessionID:          "drain-sess",
					Epoch:              1,
					Audio:              voiceproto.DefaultAudioFormat(),
					CreditWindowFrames: 12,
					IdleTimeoutMs:      60000,
				})
				_ = conn.WriteMessage(websocket.TextMessage, ready)

				pbStart, _ := voiceproto.MarshalMessage(voiceproto.PlaybackStartMessage{
					V:          voiceproto.ProtocolVersion,
					Type:       voiceproto.TypePlaybackStart,
					Epoch:      1,
					PlaybackID: "pb-drain",
					StreamID:   7,
					Generation: 1,
					Kind:       voiceproto.PlaybackKindReply,
					Audio:      voiceproto.DefaultAudioFormat(),
					StartSeq:   0,
				})
				_ = conn.WriteMessage(websocket.TextMessage, pbStart)

				frameBytes, _ := voiceproto.EncodeAudioFrame(voiceproto.AudioFrame{
					Version:    voiceproto.ProtocolVersion,
					Kind:       voiceproto.FrameKindPlayback,
					StreamID:   7,
					Epoch:      1,
					Generation: 1,
					Sequence:   0,
					Payload:    make([]byte, voiceproto.DefaultAudioFormat().BytesPerFrame()),
				})
				_ = conn.WriteMessage(websocket.BinaryMessage, frameBytes)

				pbEnd, _ := voiceproto.MarshalMessage(voiceproto.PlaybackEndMessage{
					V:           voiceproto.ProtocolVersion,
					Type:        voiceproto.TypePlaybackEnd,
					Epoch:       1,
					PlaybackID:  "pb-drain",
					Generation:  1,
					Reason:      voiceproto.PlaybackEndGenerated,
					LastSentSeq: 0,
				})
				_ = conn.WriteMessage(websocket.TextMessage, pbEnd)

				for {
					mt, data, err := conn.ReadMessage()
					if err != nil {
						return
					}
					if mt != websocket.TextMessage {
						continue
					}
					msg, err := voiceproto.UnmarshalMessage(data)
					if err != nil {
						continue
					}
					if ack, ok := msg.(voiceproto.PlaybackAckMessage); ok && ack.Status == voiceproto.PlaybackAckCompleted {
						select {
						case completedAckCh <- ack:
						default:
						}
					}
				}
			}))
			defer srv.Close()

			wsURL, err := BuildWebSocketURL(srv.URL, DefaultVoiceWSPath)
			require.NoError(t, err)
			audio := &gatedDrainProvider{
				drainEntered: make(chan struct{}, 1),
				drainRelease: make(chan error, 1),
			}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			client, err := Connect(ctx, Config{
				WSURL: wsURL,
				Audio: audio,
			})
			require.NoError(t, err)
			defer func() { _ = client.Close() }()

			// Wait for Drain to start.
			select {
			case <-audio.drainEntered:
			case <-ctx.Done():
				t.Fatal("timed out waiting for Drain to be called")
			}

			// While Drain is still in progress, completed ack MUST NOT have been sent.
			select {
			case ack := <-completedAckCh:
				t.Fatalf("received playback.ack(completed) before Drain finished: %+v", ack)
			case <-time.After(50 * time.Millisecond):
			}

			// Release Drain with configured outcome.
			audio.drainRelease <- tc.drainErr

			if tc.wantCompleted {
				select {
				case ack := <-completedAckCh:
					assert.Equal(t, "pb-drain", ack.PlaybackID)
					assert.Equal(t, voiceproto.PlaybackAckCompleted, ack.Status)
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for playback.ack(completed) after Drain succeeded")
				}
				assert.Equal(t, int32(0), audio.flushed.Load(), "normal drain must not hard-flush")
			} else {
				select {
				case ack := <-completedAckCh:
					t.Fatalf("failed drain must not emit playback.ack(completed): %+v", ack)
				case <-time.After(100 * time.Millisecond):
				}
			}

			require.Eventually(t, func() bool {
				return audio.active.Load() == 0 && audio.closed.Load() == 1
			}, 2*time.Second, 10*time.Millisecond)
		})
	}
}
