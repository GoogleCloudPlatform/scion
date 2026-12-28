// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package voiceproto

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/spoken"
)

// Offline, synthetic cross-source controls for the selected-speech-only rule:
// speech comes only from the selected, speech-capable source; a source that
// cannot or does not speak never lets another source (or bundled audio) speak
// in its place; the truthful outcome is shown with the display-only status.

// markerSource is a scripted voice source. Its synthesized audio is filled with
// one distinct int16 sample value so every frame can be attributed to exactly
// one source by bytes alone.
type markerSource struct {
	*scriptedSpokenProvider
	name   string
	marker int16
}

func newMarkerSource(name string, marker int16, verified bool) *markerSource {
	m := &markerSource{scriptedSpokenProvider: &scriptedSpokenProvider{verified: verified}, name: name, marker: marker}
	return m
}

// SynthesizeSpeech overrides the embedded zero-filled synthesis with marker audio.
func (m *markerSource) SynthesizeSpeech(ctx context.Context, ref, text string, format AudioFormat, frameCount int) ([][]byte, error) {
	frames, err := m.scriptedSpokenProvider.SynthesizeSpeech(ctx, ref, text, format, frameCount)
	if err != nil {
		return nil, err
	}
	for _, f := range frames {
		for i := 0; i+1 < len(f); i += 2 {
			binary.LittleEndian.PutUint16(f[i:], uint16(m.marker))
		}
	}
	return frames, nil
}

func (m *markerSource) SynthesizeSpeechWithTranscript(ctx context.Context, ref, text string, format AudioFormat, frameCount int) ([][]byte, string, error) {
	frames, err := m.SynthesizeSpeech(ctx, ref, text, format, frameCount)
	if err != nil {
		return nil, "", err
	}
	return frames, text, nil
}

// textOnlySummarizer plans turns but cannot speak: every synthesis attempt is
// refused. It stands in for a selected text summarizer.
type textOnlySummarizer struct {
	*scriptedSpokenProvider
}

func (t textOnlySummarizer) SynthesizeSpeech(_ context.Context, _, _ string, _ AudioFormat, _ int) ([][]byte, error) {
	t.mu.Lock()
	t.synth++
	t.mu.Unlock()
	return nil, ErrSpeechUnavailable
}

func (t textOnlySummarizer) SynthesizeSpeechWithTranscript(ctx context.Context, ref, text string, format AudioFormat, frameCount int) ([][]byte, string, error) {
	frames, err := t.SynthesizeSpeech(ctx, ref, text, format, frameCount)
	return frames, "", err
}

// useProvider swaps the harness's selected provider, keeping the harness's
// scripted planning (plans stay on h.prov).
func (h *spokenHarness) useProvider(p Provider) {
	h.sess.mu.Lock()
	h.sess.provider = p
	h.sess.mu.Unlock()
}

type transcriptSpeaker interface {
	Provider
	TranscriptSynthesizer
}

type selectedSpeaker struct {
	transcriptSpeaker
	planner *scriptedSpokenProvider
}

func (d selectedSpeaker) PlanUtterance(ctx context.Context, r UtteranceRequest) (ProviderPlan, error) {
	return d.planner.PlanUtterance(ctx, r)
}
func (d selectedSpeaker) HasVerifiedSpeechInput() bool { return d.planner.HasVerifiedSpeechInput() }

func (h *spokenHarness) selectSpeaker(s transcriptSpeaker) {
	h.useProvider(selectedSpeaker{transcriptSpeaker: s, planner: h.prov})
}

// markerOf reports which int16 value fills a frame, or false if mixed.
func markerOf(payload []byte) (int16, bool) {
	if len(payload) < 2 {
		return 0, false
	}
	v := int16(binary.LittleEndian.Uint16(payload))
	for i := 0; i+1 < len(payload); i += 2 {
		if int16(binary.LittleEndian.Uint16(payload[i:])) != v {
			return 0, false
		}
	}
	return v, true
}

type crossSourceOutcome struct {
	captions   []string
	starts     int
	frames     []AudioFrame
	sessionErr int
}

func (h *spokenHarness) outcome() crossSourceOutcome {
	var o crossSourceOutcome
	for _, m := range h.sess.OutboundMessages() {
		switch mm := m.(type) {
		case CaptionUpdateMessage:
			if mm.Speaker == CaptionSpeakerAssistant {
				o.captions = append(o.captions, mm.Text)
			}
		case PlaybackStartMessage:
			o.starts++
		case SessionErrorMessage:
			o.sessionErr++
		}
	}
	o.frames = h.sess.OutboundFrames()
	return o
}

func countStatus(captions []string) int {
	n := 0
	for _, c := range captions {
		n += strings.Count(c, SpokenAudioUnavailableCaption)
	}
	return n
}

// The selected adapters. Each has a distinct marker; the OpenAI-style source
// verifies independent input evidence and the Gemini-style source is driven
// through the same session seam.
var crossSourceAdapters = []struct {
	name   string
	marker int16
}{
	{"openai", 0x1111},
	{"gemini", 0x2222},
}

// Positive control: the selected adapter speaks the readback with its own
// marker only, the other adapter is never consulted, and no status is shown.
func TestSelectedSpeechCrossSource_SelectedAdapterMarkerOnly(t *testing.T) {
	for _, a := range crossSourceAdapters {
		t.Run(a.name, func(t *testing.T) {
			h := newSpokenHarness(t, true, spoken.ModeOn)
			selected := newMarkerSource(a.name, a.marker, true)
			other := newMarkerSource("other", 0x3333, true)
			h.selectSpeaker(selected)
			h.say(spokenSendPlan(sayTellScout, true, "scout", "atlas", "the build passed"))
			o := h.outcome()
			if o.starts != 1 || len(o.frames) == 0 {
				t.Fatalf("starts=%d frames=%d, want one playback with frames", o.starts, len(o.frames))
			}
			for i, f := range o.frames {
				if m, ok := markerOf(f.Payload); !ok || m != a.marker {
					t.Fatalf("frame %d marker=%#x ok=%v, want only %#x", i, m, ok, a.marker)
				}
				if bytes.Contains(f.Payload, speechUnavailableCuePCM[:64]) {
					t.Fatalf("frame %d carries bundled audio", i)
				}
			}
			if selected.synthCalls() != 1 || other.synthCalls() != 0 {
				t.Fatalf("selected=%d other=%d synthesis calls", selected.synthCalls(), other.synthCalls())
			}
			if n := countStatus(o.captions); n != 0 {
				t.Fatalf("status shown %d times beside played speech: %q", n, o.captions)
			}
			if h.sent() != 0 {
				t.Fatalf("sent=%d before confirmation", h.sent())
			}
		})
	}
}

// When the selected adapter fails synthesis the outcome is identical for both
// adapters: truthful caption with the status once, no frames, no playback, no
// retry, no other source's audio, nothing armed or sent.
func TestSelectedSpeechCrossSource_SelectedAdapterFailureHasNoFallback(t *testing.T) {
	for _, a := range crossSourceAdapters {
		t.Run(a.name, func(t *testing.T) {
			h := newSpokenHarness(t, true, spoken.ModeOn)
			selected := newMarkerSource(a.name, a.marker, true)
			selected.synthHook = func(int) error { return errors.New("synthetic synthesis failure") }
			other := newMarkerSource("other", 0x3333, true)
			h.selectSpeaker(selected)
			h.say(spokenSendPlan(sayTellScout, true, "scout", "atlas", "the build passed"))
			o := h.outcome()
			if len(o.frames) != 0 || o.starts != 0 {
				t.Fatalf("frames=%d starts=%d, want none", len(o.frames), o.starts)
			}
			if selected.synthCalls() != 1 || other.synthCalls() != 0 {
				t.Fatalf("selected=%d other=%d synthesis calls, want 1 and 0", selected.synthCalls(), other.synthCalls())
			}
			if len(o.captions) != 1 || o.captions[0] != SpokenReadbackUnavailableText+" "+SpokenAudioUnavailableCaption {
				t.Fatalf("captions = %q", o.captions)
			}
			if o.sessionErr != 0 || h.sent() != 0 || h.sess.SpokenPending() {
				t.Fatalf("sessionErr=%d sent=%d pending=%v", o.sessionErr, h.sent(), h.sess.SpokenPending())
			}
		})
	}
}

// A selected text-only summarizer cannot speak: zero speech frames, no
// playback, no silent switch to the other provider, truthful caption with the
// status exactly once.
func TestSelectedSpeechCrossSource_TextOnlySummarizerNeverSpeaks(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOn)
	summarizer := textOnlySummarizer{h.prov}
	unselected := newMarkerSource("provider", 0x1111, true)
	h.selectSpeaker(summarizer)
	h.say(spokenSendPlan(sayTellScout, true, "scout", "atlas", "the build passed"))
	o := h.outcome()
	if len(o.frames) != 0 || o.starts != 0 {
		t.Fatalf("frames=%d starts=%d, want none from a text-only summarizer", len(o.frames), o.starts)
	}
	if unselected.synthCalls() != 0 {
		t.Fatalf("unselected provider synthesized %d times", unselected.synthCalls())
	}
	// The readback and the fixed limitation each get one attempt on the
	// selected source and none elsewhere.
	if got := h.prov.synthCalls(); got < 1 || got > 2 {
		t.Fatalf("selected synthesis attempts = %d, want 1 or 2", got)
	}
	if len(o.captions) != 1 || o.captions[0] != SpokenReadbackUnavailableText+" "+SpokenAudioUnavailableCaption {
		t.Fatalf("captions = %q, want the limitation with the status once", o.captions)
	}
	if h.sent() != 0 || h.sess.SpokenPending() {
		t.Fatalf("sent=%d pending=%v", h.sent(), h.sess.SpokenPending())
	}
	// A later confirmation phrase must not send anything.
	h.afterEchoGuard()
	h.say(spokenEvidencePlan("send it", true))
	if h.sent() != 0 {
		t.Fatalf("stale confirmation sent %d", h.sent())
	}
}

// The only bundled PCM left is the nonverbal bottle_decay cue: no prerecorded
// speech assets and no other embedded audio in the package sources.
func TestSelectedSpeechCrossSource_OnlyNonverbalBundledAudioRemains(t *testing.T) {
	entries, err := os.ReadDir("assets")
	if err != nil {
		t.Fatal(err)
	}
	var pcm []string
	for _, e := range entries {
		if strings.HasSuffix(strings.ToLower(e.Name()), ".pcm") {
			pcm = append(pcm, e.Name())
		}
	}
	if len(pcm) != 1 || pcm[0] != "bottle_decay_24k.pcm" {
		t.Fatalf("bundled PCM assets = %v, want only bottle_decay_24k.pcm", pcm)
	}
	embed := regexp.MustCompile(`(?m)^\s*//go:embed\s+(.*)$`)
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range embed.FindAllStringSubmatch(string(src), -1) {
			if !strings.Contains(m[1], "assets/bottle_decay_24k.pcm") || strings.Contains(m[1], " ") {
				t.Fatalf("%s embeds %q, want only assets/bottle_decay_24k.pcm", f, m[1])
			}
		}
	}
}
