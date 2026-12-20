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
