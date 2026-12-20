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
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
	"github.com/GoogleCloudPlatform/scion/pkg/transportauth/adcsource"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceclient"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

var (
	liveWSPath       string
	liveSampleRate   int
	liveFrameMs      int
	liveCreditWindow int
	liveAudioBackend string
)

// liveTransportSource resolves optional Hub transport-layer auth (test seam).
var liveTransportSource = func(ts *transportauth.TransportSettings) (transportauth.TokenSource, transportauth.HeaderMode, error) {
	return transportauth.FromSettingsPreferADC(ts, adcsource.New)
}

// liveAudioProviderFactory resolves the audio backend for scion live (test seam).
var liveAudioProviderFactory = defaultLiveAudioProvider

func defaultLiveAudioProvider(backend string) (voiceclient.AudioProvider, error) {
	switch strings.ToLower(strings.TrimSpace(backend)) {
	case "", "auto":
		return voiceclient.NewSystemAudioProvider(), nil
	case "none", "disabled":
		return voiceclient.DisabledAudioProvider{Reason: "audio disabled via --audio-backend=none"}, nil
	default:
		return nil, newUsageError("unsupported --audio-backend %q (expected auto or none)", backend)
	}
}

var liveCmd = &cobra.Command{
	Use:   "live",
	Short: "Start an interactive Voice Mode push-to-talk session",
	Long: `Start an interactive Voice Mode push-to-talk session connected to the Hub.

Requires the hub.voice_mode experiment to be enabled on the target Hub.
This command is available in human mode only.

Controls:
  Space / t   Start push-to-talk (Sending) or release to send (Mic off)
  s / Enter   Stop capture and send
  c / Esc     Cancel capture and discard audio
  x           Stop current audio playback
  q / Ctrl+C  Quit and release audio devices`,
	Example: `  scion live
  scion live --hub https://hub.example.com
  scion live --sample-rate 24000 --frame-ms 20`,
	Args: cobra.NoArgs,
	RunE: runLive,
}

func init() {
	liveCmd.Flags().StringVar(&liveWSPath, "ws-path", voiceclient.DefaultVoiceWSPath, "Hub Voice Mode WebSocket path")
	liveCmd.Flags().IntVar(&liveSampleRate, "sample-rate", voiceproto.DefaultSampleRateHz, "PCM16 audio sample rate in Hz (16000, 24000, or 48000)")
	liveCmd.Flags().IntVar(&liveFrameMs, "frame-ms", voiceproto.DefaultFrameDurationMs, "Audio frame duration in milliseconds (10-60)")
	liveCmd.Flags().IntVar(&liveCreditWindow, "credit-window", voiceproto.DefaultCreditWindowFrames, "Requested playback credit window in frames (1-64)")
	liveCmd.Flags().StringVar(&liveAudioBackend, "audio-backend", "auto", "Audio device backend (auto or none)")
	rootCmd.AddCommand(liveCmd)
}

func runLive(cmd *cobra.Command, _ []string) error {
	format := voiceproto.AudioFormat{
		Encoding:        voiceproto.AudioEncodingPCM16,
		SampleRateHz:    liveSampleRate,
		Channels:        voiceproto.DefaultChannels,
		FrameDurationMs: liveFrameMs,
	}
	if err := format.Validate(); err != nil {
		return newUsageError("invalid audio format: %v", err)
	}
	if liveCreditWindow < voiceproto.MinCreditWindowFrames || liveCreditWindow > voiceproto.MaxCreditWindowFrames {
		return newUsageError("--credit-window must be between %d and %d",
			voiceproto.MinCreditWindowFrames, voiceproto.MaxCreditWindowFrames)
	}

	audioProvider, err := liveAudioProviderFactory(liveAudioBackend)
	if err != nil {
		return err
	}

	endpoint := invocationHubEndpoint()
	if endpoint == "" {
		return errors.New("no hub endpoint: pass --hub or select a hub with 'scion use --hub <name>'")
	}
	if err := checkUserHubTransport(endpoint); err != nil {
		return err
	}

	token := getHubAccessToken(endpoint)
	if token == "" {
		return fmt.Errorf("not authenticated for hub %s: run 'scion login' first", config.RedactURLsIn(endpoint))
	}

	wsURL, err := voiceclient.BuildWebSocketURL(endpoint, liveWSPath)
	if err != nil {
		return err
	}

	src, mode, err := liveTransportSource(hubTransportSettingsWithEndpoint(endpoint))
	if err != nil {
		return fmt.Errorf("resolving transport auth: %w", err)
	}
	var applyHeaders func(http.Header) error
	if src != nil {
		applyHeaders = func(h http.Header) error { return transportauth.ApplyHeaders(h, src, mode) }
	}

	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	ui := voiceclient.NewTerminalUI(cmd.OutOrStdout(), cmd.ErrOrStderr(), false)
	client, err := voiceclient.Connect(ctx, voiceclient.Config{
		WSURL:                 wsURL,
		BearerToken:           token,
		ApplyHeaders:          applyHeaders,
		Audio:                 audioProvider,
		Format:                format,
		RequestedCreditWindow: liveCreditWindow,
		Callbacks:             ui.Callbacks(),
	})
	if err != nil {
		return err
	}

	return voiceclient.RunTerminalLoop(ctx, client, ui, voiceclient.TerminalConfig{
		In:      cmd.InOrStdin(),
		Out:     cmd.OutOrStdout(),
		ErrOut:  cmd.ErrOrStderr(),
		RawMode: true,
	})
}
