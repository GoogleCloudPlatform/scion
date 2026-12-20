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

//go:build !unix

package voiceclient

import (
	"context"
	"fmt"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

type unsupportedAudioProvider struct{}

// NewSystemAudioProvider returns a fail-closed AudioProvider on non-Unix
// platforms until a native backend is implemented.
func NewSystemAudioProvider() AudioProvider {
	return unsupportedAudioProvider{}
}

func (unsupportedAudioProvider) OpenCapture(_ context.Context, _ voiceproto.AudioFormat) (CaptureStream, error) {
	return nil, fmt.Errorf("audio capture: %w on this platform", ErrAudioUnsupported)
}

func (unsupportedAudioProvider) OpenPlayback(_ context.Context, _ voiceproto.AudioFormat) (PlaybackStream, error) {
	return nil, fmt.Errorf("audio playback: %w on this platform", ErrAudioUnsupported)
}
