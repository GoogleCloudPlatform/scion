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

//go:build unix

package voiceclient

import (
	"context"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

func TestSystemAudioProvider_MissingToolsReturnsUnavailable(t *testing.T) {
	p := &SystemAudioProvider{
		lookPath: func(string) (string, error) {
			return "", exec.ErrNotFound
		},
	}

	_, err := p.OpenCapture(context.Background(), voiceproto.DefaultAudioFormat())
	require.ErrorIs(t, err, ErrAudioUnavailable)

	_, err = p.OpenPlayback(context.Background(), voiceproto.DefaultAudioFormat())
	require.ErrorIs(t, err, ErrAudioUnavailable)
}

func TestSystemAudioProvider_CommandSelection(t *testing.T) {
	format := voiceproto.DefaultAudioFormat()

	t.Run("prefers rec and play when available", func(t *testing.T) {
		p := &SystemAudioProvider{
			lookPath: func(name string) (string, error) {
				if name == "rec" || name == "play" {
					return "/usr/bin/" + name, nil
				}
				return "", exec.ErrNotFound
			},
		}
		bin, args, ok := p.captureCommand(format)
		require.True(t, ok)
		assert.Equal(t, "/usr/bin/rec", bin)
		assert.Contains(t, args, "24000")

		bin, args, ok = p.playbackCommand(format)
		require.True(t, ok)
		assert.Equal(t, "/usr/bin/play", bin)
		assert.Contains(t, args, "24000")
	})

	t.Run("falls back to parec/paplay and arecord/aplay", func(t *testing.T) {
		p := &SystemAudioProvider{
			lookPath: func(name string) (string, error) {
				if name == "parec" || name == "aplay" {
					return "/usr/bin/" + name, nil
				}
				return "", exec.ErrNotFound
			},
		}
		bin, args, ok := p.captureCommand(format)
		require.True(t, ok)
		assert.Equal(t, "/usr/bin/parec", bin)
		assert.Contains(t, args, "--rate=24000")

		bin, args, ok = p.playbackCommand(format)
		require.True(t, ok)
		assert.Equal(t, "/usr/bin/aplay", bin)
		assert.Contains(t, args, "S16_LE")
	})
}

func TestCmdPlaybackStream_FlushAndCloseUnblockStalledWriter(t *testing.T) {
	sleepBin, err := exec.LookPath("sleep")
	require.NoError(t, err, "sleep binary required on unix")

	for _, op := range []string{"flush", "close"} {
		t.Run(op, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			stream, err := startCmdPlayback(ctx, sleepBin, []string{"30"})
			require.NoError(t, err)
			defer func() { _ = stream.Close() }()

			// Pump 8 KiB chunks until the OS pipe buffer fills and WriteFrame blocks.
			chunk := make([]byte, 8192)
			writeDone := make(chan error, 1)
			go func() {
				for i := 0; i < 64; i++ {
					if err := stream.WriteFrame(ctx, chunk); err != nil {
						writeDone <- err
						return
					}
				}
				writeDone <- nil
			}()

			// Give the writer goroutine enough time to fill the 64 KiB pipe and block.
			time.Sleep(50 * time.Millisecond)

			stopDone := make(chan error, 1)
			go func() {
				if op == "flush" {
					stopDone <- stream.Flush()
				} else {
					stopDone <- stream.Close()
				}
			}()

			select {
			case err := <-stopDone:
				require.NoError(t, err)
			case <-time.After(2 * time.Second):
				t.Fatalf("%s blocked behind stalled WriteFrame", op)
			}

			select {
			case err := <-writeDone:
				require.Error(t, err, "stalled WriteFrame should unblock with an error after %s", op)
			case <-time.After(2 * time.Second):
				t.Fatalf("WriteFrame did not unblock after %s", op)
			}
		})
	}
}

func TestSystemAudioProvider_StartFailureReturnsUntypedNil(t *testing.T) {
	p := &SystemAudioProvider{
		lookPath: func(name string) (string, error) {
			if name == "rec" || name == "play" {
				return "/nonexistent/scion-voice-missing-" + name, nil
			}
			return "", exec.ErrNotFound
		},
	}

	capStream, err := p.OpenCapture(context.Background(), voiceproto.DefaultAudioFormat())
	require.ErrorIs(t, err, ErrAudioUnavailable)
	assert.True(t, capStream == nil, "OpenCapture must return untyped nil interface on start failure")

	pbStream, err := p.OpenPlayback(context.Background(), voiceproto.DefaultAudioFormat())
	require.ErrorIs(t, err, ErrAudioUnavailable)
	assert.True(t, pbStream == nil, "OpenPlayback must return untyped nil interface on start failure")

	// Also verify playbackHandle degrades cleanly when stream is nil.
	pb := &playbackHandle{stream: pbStream}
	require.NoError(t, pb.writeFrame(context.Background(), 0, make([]byte, 32)))
	pb.stop(true)
}
