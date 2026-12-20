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
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceclient"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

type cmdFakeAudio struct {
	captureActive  atomic.Int32
	captureClosed  atomic.Int32
	playbackActive atomic.Int32
	playbackClosed atomic.Int32
}

func (f *cmdFakeAudio) OpenCapture(_ context.Context, format voiceproto.AudioFormat) (voiceclient.CaptureStream, error) {
	f.captureActive.Add(1)
	return &cmdFakeCapture{parent: f, frameSize: format.BytesPerFrame(), closedCh: make(chan struct{})}, nil
}

func (f *cmdFakeAudio) OpenPlayback(_ context.Context, _ voiceproto.AudioFormat) (voiceclient.PlaybackStream, error) {
	f.playbackActive.Add(1)
	return &cmdFakePlayback{parent: f}, nil
}

type cmdFakeCapture struct {
	parent    *cmdFakeAudio
	frameSize int
	closeOnce sync.Once
	closedCh  chan struct{}
}

func (c *cmdFakeCapture) ReadFrame(ctx context.Context) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.closedCh:
		return nil, io.EOF
	case <-time.After(5 * time.Millisecond):
		return make([]byte, c.frameSize), nil
	}
}

func (c *cmdFakeCapture) Close() error {
	c.closeOnce.Do(func() {
		close(c.closedCh)
		c.parent.captureActive.Add(-1)
		c.parent.captureClosed.Add(1)
	})
	return nil
}

type cmdFakePlayback struct {
	parent    *cmdFakeAudio
	closeOnce sync.Once
}

func (p *cmdFakePlayback) WriteFrame(_ context.Context, _ []byte) error { return nil }
func (p *cmdFakePlayback) Drain(_ context.Context) error                { return p.Close() }
func (p *cmdFakePlayback) Flush() error                                 { return nil }
func (p *cmdFakePlayback) Close() error {
	p.closeOnce.Do(func() {
		p.parent.playbackActive.Add(-1)
		p.parent.playbackClosed.Add(1)
	})
	return nil
}

func resetLiveFlags(t *testing.T) {
	t.Helper()
	origWSPath := liveWSPath
	origSampleRate := liveSampleRate
	origFrameMs := liveFrameMs
	origCreditWindow := liveCreditWindow
	origAudioBackend := liveAudioBackend
	origAudioFactory := liveAudioProviderFactory
	origTransport := liveTransportSource
	origHubEndpoint := hubEndpoint
	t.Cleanup(func() {
		liveWSPath = origWSPath
		liveSampleRate = origSampleRate
		liveFrameMs = origFrameMs
		liveCreditWindow = origCreditWindow
		liveAudioBackend = origAudioBackend
		liveAudioProviderFactory = origAudioFactory
		liveTransportSource = origTransport
		hubEndpoint = origHubEndpoint
	})
	liveWSPath = voiceclient.DefaultVoiceWSPath
	liveSampleRate = voiceproto.DefaultSampleRateHz
	liveFrameMs = voiceproto.DefaultFrameDurationMs
	liveCreditWindow = voiceproto.DefaultCreditWindowFrames
	liveAudioBackend = "auto"
	liveTransportSource = func(*transportauth.TransportSettings) (transportauth.TokenSource, transportauth.HeaderMode, error) {
		var zeroMode transportauth.HeaderMode
		return nil, zeroMode, nil
	}
}

type syncBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestRunLive_SimulatorRoundTrip(t *testing.T) {
	resetLiveFlags(t)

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
		SessionID:          "cli-live-sess",
		CreditWindowFrames: 4,
		IdleTimeout:        30 * time.Second,
	})

	var (
		gotAuth     string
		gotAuthMu   sync.Mutex
		msgCursor   int
		frameCursor int
	)
	upgrader := websocket.Upgrader{
		CheckOrigin:  func(*http.Request) bool { return true },
		Subprotocols: []string{voiceclient.VoiceSubprotocol},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != voiceclient.DefaultVoiceWSPath {
			http.NotFound(w, r)
			return
		}
		gotAuthMu.Lock()
		gotAuth = r.Header.Get("Authorization")
		gotAuthMu.Unlock()

		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		sess.BeginTransportConnect()
		defer sess.Disconnect()

		flush := func() {
			for msgs := sess.OutboundMessages(); msgCursor < len(msgs); msgCursor++ {
				raw, err := voiceproto.MarshalMessage(msgs[msgCursor])
				if err == nil {
					_ = conn.WriteMessage(websocket.TextMessage, raw)
				}
			}
			for frames := sess.OutboundFrames(); frameCursor < len(frames); frameCursor++ {
				raw, err := voiceproto.EncodeAudioFrame(frames[frameCursor])
				if err == nil {
					_ = conn.WriteMessage(websocket.BinaryMessage, raw)
				}
			}
		}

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
				return
			}
			switch m := msg.(type) {
			case voiceproto.SessionHelloMessage:
				_, _ = sess.HandleHello(r.Context(), m)
			case voiceproto.ActivityUpdateMessage:
				_ = sess.HandleActivityUpdate(r.Context(), m)
			case voiceproto.InputStartMessage:
				_ = sess.HandleInputStart(m, "req-cli-1", "Ask the build agent what failed")
			case voiceproto.InputEndMessage:
				_ = sess.HandleInputEnd(r.Context(), m)
			case voiceproto.PlaybackAckMessage:
				_ = sess.HandlePlaybackAck(r.Context(), m)
			case voiceproto.SessionCloseMessage:
				_ = sess.HandleClose(m)
				flush()
				return
			}
			flush()
		}
	}))
	defer srv.Close()

	fakeAudio := &cmdFakeAudio{}
	liveAudioProviderFactory = func(string) (voiceclient.AudioProvider, error) {
		return fakeAudio, nil
	}
	hubEndpoint = srv.URL
	t.Setenv("SCION_HUB_TOKEN", "cli-test-token")

	pr, pw := io.Pipe()
	var stdout, stderr syncBuf
	cmd := &cobra.Command{Use: "live"}
	cmd.SetContext(context.Background())
	cmd.SetIn(pr)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)

	done := make(chan error, 1)
	go func() {
		done <- runLive(cmd, nil)
	}()

	require.Eventually(t, func() bool {
		return strings.Contains(stdout.String(), "[Mic off]")
	}, 3*time.Second, 15*time.Millisecond)

	_, _ = io.WriteString(pw, "start\n")
	require.Eventually(t, func() bool {
		return strings.Contains(stdout.String(), "[Sending]")
	}, 3*time.Second, 15*time.Millisecond)

	_, _ = io.WriteString(pw, "stop\n")
	require.Eventually(t, func() bool {
		return strings.Contains(stdout.String(), "Sent to build-agent")
	}, 3*time.Second, 15*time.Millisecond)

	_, _ = io.WriteString(pw, "quit\n")
	_ = pw.Close()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for runLive to exit")
	}

	gotAuthMu.Lock()
	assert.Equal(t, "Bearer cli-test-token", gotAuth)
	gotAuthMu.Unlock()
	assert.Equal(t, int32(0), fakeAudio.captureActive.Load(), "capture device must be released on exit")
	assert.Equal(t, int32(0), fakeAudio.playbackActive.Load(), "playback device must be released on exit")
	assert.GreaterOrEqual(t, fakeAudio.captureClosed.Load(), int32(1))
}

func TestRunLive_ExperimentDisabled(t *testing.T) {
	resetLiveFlags(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"code":"experiment_disabled","message":"hub.voice_mode is not enabled"}`))
	}))
	defer srv.Close()

	hubEndpoint = srv.URL
	t.Setenv("SCION_HUB_TOKEN", "cli-test-token")

	cmd := &cobra.Command{Use: "live"}
	cmd.SetContext(context.Background())
	err := runLive(cmd, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "hub.voice_mode")
}

func TestRunLive_FlagValidation(t *testing.T) {
	t.Run("invalid sample rate", func(t *testing.T) {
		resetLiveFlags(t)
		liveSampleRate = 11025
		cmd := &cobra.Command{Use: "live"}
		cmd.SetContext(context.Background())
		err := runLive(cmd, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "sample_rate_hz")
	})

	t.Run("invalid credit window", func(t *testing.T) {
		resetLiveFlags(t)
		liveCreditWindow = 0
		cmd := &cobra.Command{Use: "live"}
		cmd.SetContext(context.Background())
		err := runLive(cmd, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--credit-window")
	})

	t.Run("invalid audio backend", func(t *testing.T) {
		resetLiveFlags(t)
		liveAudioBackend = "bogus"
		cmd := &cobra.Command{Use: "live"}
		cmd.SetContext(context.Background())
		err := runLive(cmd, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--audio-backend")
	})
}

func TestLiveCommand_WindowsGated(t *testing.T) {
	assert.False(t, windowsAllowed["live"], "live must stay gated off Windows until native Windows audio backend is supported")
}
