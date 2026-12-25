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

// Package gemini implements a turn-based Gemini Live (BidiGenerateContent)
// provider adapter behind the frozen v1 pkg/voiceproto Provider boundary.
//
// All Gemini-specific wire types, WebSocket framing, and credential handling
// remain strictly inside this package so vendor details never cross the
// client-facing voiceproto contract.
package gemini

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/util/ssrfclient"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/catalog"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/memory"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

const (
	// DefaultModel is the primary verified turn-based Gemini Live model.
	DefaultModel = "gemini-4-live"

	// DefaultEndpointURL is the Gemini Live BidiGenerateContent WebSocket endpoint.
	// Credentials are supplied strictly via server-side HTTP headers, never in the URL.
	DefaultEndpointURL = "wss://generativelanguage.googleapis.com/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent"

	// CanonicalHost is the canonical Google Gemini Live API host.
	CanonicalHost = "generativelanguage.googleapis.com"

	// MaxModelLength caps configured Gemini Live model identifiers.
	MaxModelLength = 128

	// MaxVoiceNameLength caps Gemini prebuilt preset voice identifiers.
	MaxVoiceNameLength = 64

	// DefaultCredentialEnvVar is the server-side environment variable used by
	// EnvCredentialLookup when no custom env var name is supplied.
	DefaultCredentialEnvVar = "GEMINI_API_KEY"

	// DefaultTurnTimeout bounds a single turn-based provider round-trip.
	DefaultTurnTimeout = 30 * time.Second

	// DefaultThinkingLevel configures built-in Gemini Live reasoning depth.
	DefaultThinkingLevel = "MINIMAL"

	// DefaultMaxWSReadBytes caps individual WebSocket messages read from the
	// upstream Gemini Live endpoint.
	DefaultMaxWSReadBytes int64 = 4 * 1024 * 1024

	// DefaultMaxTurnAudioBytes caps total decoded PCM16 audio accumulated per
	// provider turn.
	DefaultMaxTurnAudioBytes = 8 * 1024 * 1024

	// DefaultMaxAudioCacheEntries caps entries retained in audioCache.
	DefaultMaxAudioCacheEntries = 16

	// DefaultMaxAudioCacheBytes caps total PCM16 bytes retained in audioCache.
	DefaultMaxAudioCacheBytes = 8 * 1024 * 1024

	// DefaultMaxMissingAudioEntries caps entries retained in missingAudio.
	DefaultMaxMissingAudioEntries = 64

	// DefaultMaxConcurrentSyntheses caps concurrent isolated delayed-reply
	// synthesis connections per adapter.
	DefaultMaxConcurrentSyntheses = 2

	// DefaultAudioChunkBytes is the bounded PCM16 chunk size (sample-aligned)
	// used when streaming committed audio via realtimeInput.audio.
	DefaultAudioChunkBytes = 32 * 1024
)

var (
	// ErrMissingCredentials is returned (fail-closed) when server-side
	// credentials are not configured or resolve to an empty value.
	ErrMissingCredentials = voiceproto.ErrMissingCredentials

	// ErrInvalidConfig is returned when Config fails validation.
	ErrInvalidConfig = voiceproto.ErrInvalidConfig

	// ErrUnexpectedToolCall is returned if the provider emits a tool call
	// during an operation that forbids tool invocation (such as delayed-reply synthesis).
	ErrUnexpectedToolCall = voiceproto.ErrUnexpectedToolCall

	// ErrSpeechUnavailable is returned when no valid speech audio is available
	// (e.g., provider receipt output violated the hard receipt invariant and no
	// CanonicalSynthesizer is configured, or the provider returned text-only /
	// zero audio bytes). Callers treat this as a recoverable no-speech outcome
	// while preserving visible Hub receipts and reply cards.
	ErrSpeechUnavailable = voiceproto.ErrSpeechUnavailable

	// ErrReceiptAudioMissing refines ErrSpeechUnavailable: the provider
	// returned text-only or empty PCM for a turn.
	ErrReceiptAudioMissing = voiceproto.ErrReceiptAudioMissing

	// ErrReceiptInvariantSuppressed refines ErrSpeechUnavailable: provider PCM
	// was discarded because the spoken text violated the receipt invariant.
	ErrReceiptInvariantSuppressed = voiceproto.ErrReceiptInvariantSuppressed
)

// ReceiptInvariantError wraps ErrReceiptInvariantSuppressed with a closed,
// content-free Reason. It carries no transcript text or labels.
type ReceiptInvariantError = voiceproto.ReceiptInvariantError

// CredentialLookup resolves a server-side Gemini API credential at connect time.
// Callers in the Hub should inject a server-side secret store lookup or
// EnvCredentialLookup; credentials must never originate from clients.
type CredentialLookup func(ctx context.Context) (string, error)

// EnvCredentialLookup returns a server-side CredentialLookup that reads from
// the named environment variable (defaulting to DefaultCredentialEnvVar).
// It fails closed with ErrMissingCredentials when the variable is unset or blank.
func EnvCredentialLookup(envVar string) CredentialLookup {
	name := strings.TrimSpace(envVar)
	if name == "" {
		name = DefaultCredentialEnvVar
	}
	return func(_ context.Context) (string, error) {
		val := strings.TrimSpace(os.Getenv(name))
		if val == "" {
			return "", fmt.Errorf("%w (env %s not set)", ErrMissingCredentials, name)
		}
		return val, nil
	}
}

// StaticCredentialLookup returns a CredentialLookup backed by an in-memory value.
// Intended for server-side secret injection and offline loopback tests.
// Fails closed with ErrMissingCredentials if the value is empty or whitespace.
func StaticCredentialLookup(secret string) CredentialLookup {
	trimmed := strings.TrimSpace(secret)
	return func(_ context.Context) (string, error) {
		if trimmed == "" {
			return "", ErrMissingCredentials
		}
		return trimmed, nil
	}
}

// WaitingCueHook is invoked when quiet routing suppresses pre-receipt speech
// and WaitingCueEnabled is true. It receives a short, non-verbal PCM16 cue
// payload that callers may forward as a PlaybackKindCue stream.
type WaitingCueHook func(ctx context.Context, requestID string, cuePCM []byte)

// CanonicalSynthesizer optionally synthesizes real speech audio for an approved
// canonical receipt caption when provider audio was discarded or missing.
// When nil (or on error), the adapter fails closed with ErrSpeechUnavailable
// rather than fabricating synthetic counter frames.
type CanonicalSynthesizer func(ctx context.Context, text string, format voiceproto.AudioFormat) ([][]byte, error)

// Config configures the Gemini Live turn-based provider adapter.
type Config struct {
	// EndpointURL is the Gemini Live WebSocket URL (ws:// or wss://).
	// Defaults to DefaultEndpointURL. Must not contain embedded credentials or
	// API key query parameters.
	EndpointURL string

	// Model is the Gemini Live model ID (defaults to DefaultModel).
	Model string

	// VoiceName is an optional Gemini prebuilt preset voice identifier
	// (e.g. "Aoede"). Empty string selects the provider default voice.
	VoiceName string

	// ThinkingLevel sets optional built-in thinking depth (e.g. "MINIMAL", "LOW").
	// Defaults to DefaultThinkingLevel.
	ThinkingLevel string

	// CredentialLookup resolves server-side credentials. Required; nil fails closed.
	CredentialLookup CredentialLookup

	// Directory lists the agents the user may route to. Passed to the model
	// with equal standing unless DefaultProject is explicitly provided.
	Directory []voiceproto.DirectoryAgent

	// DefaultProject optionally identifies the user's active project context
	// (e.g. "this project"). Leave empty for neutral/equal-standing ambiguity.
	DefaultProject string

	// MemoryEnabled controls whether the propose_memory tool and Rule 5 personal
	// memory instructions are advertised to Gemini Live.
	MemoryEnabled bool

	// Memory holds the bounded, live-authorized startup personal memory snapshot
	// injected into the Gemini Live system instruction.
	Memory memory.Snapshot

	// Catalog optionally supplies the Hub-owned immutable session capability
	// Snapshot. When non-nil, read_context kinds, memory tools, request_help,
	// and compact capability instructions derive strictly from Catalog.
	Catalog *catalog.Snapshot

	// AudioFormat sets the expected PCM16 output framing format.
	// Defaults to voiceproto.DefaultAudioFormat().
	AudioFormat voiceproto.AudioFormat

	// WaitingCueEnabled enables emitting a short non-verbal waiting cue when
	// quiet routing suppresses pre-receipt speech during tool dispatch.
	WaitingCueEnabled bool

	// OnWaitingCue is called when WaitingCueEnabled is true and a routing turn
	// enters tool dispatch.
	OnWaitingCue WaitingCueHook

	// CanonicalSynthesizer optionally renders valid speech for an approved
	// canonical receipt text when provider audio was overridden or absent.
	// If nil, no-speech outcomes return ErrSpeechUnavailable while preserving
	// truthful visible Hub status.
	CanonicalSynthesizer CanonicalSynthesizer

	// RecallEnabled declares the read-only read_context tool and its rules to
	// the model. Set only for connections that negotiated the recall
	// subprotocol; otherwise the tool is never declared.
	RecallEnabled bool

	// SpokenPlayTool declares the local, send-free play_pending_reply tool.
	// Set only when the Hub enables spoken playback of pending replies.
	SpokenPlayTool bool

	// ReadKinds restricts which read_context kinds are declared. Empty with
	// RecallEnabled means the four legacy kinds. Inbox appears only when listed.
	ReadKinds []recall.Kind

	// TurnTimeout bounds individual WebSocket turn exchanges.
	// Defaults to DefaultTurnTimeout.
	TurnTimeout time.Duration

	// RequireTLS rejects plaintext ws:// endpoints (including loopback).
	// Production Hub wiring sets this to true; offline loopback tests leave it false.
	RequireTLS bool

	// MaxWSReadBytes caps upstream WebSocket message size (defaults to DefaultMaxWSReadBytes).
	MaxWSReadBytes int64

	// MaxTurnAudioBytes caps decoded PCM16 bytes accumulated in a single turn
	// (defaults to DefaultMaxTurnAudioBytes).
	MaxTurnAudioBytes int

	// MaxAudioCacheEntries caps entries in the per-session audio cache.
	MaxAudioCacheEntries int

	// MaxAudioCacheBytes caps total bytes in the per-session audio cache.
	MaxAudioCacheBytes int

	// MaxMissingAudioEntries caps entries in the missing-audio marker map.
	MaxMissingAudioEntries int

	// MaxConcurrentSyntheses caps concurrent isolated delayed-reply synthesis connections.
	MaxConcurrentSyntheses int
}

func isLoopbackHost(host string) bool {
	h := host
	if splitHost, _, err := net.SplitHostPort(host); err == nil {
		h = splitHost
	}
	h = strings.TrimPrefix(strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), "]"), "[")
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// ValidateModel checks that a non-empty Gemini model identifier uses only safe
// identifier characters (ASCII letters, digits, '.', '_', '-', ':') and fits
// within MaxModelLength. An empty string is valid and selects DefaultModel.
func ValidateModel(model string) error {
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return nil
	}
	if len(trimmed) > MaxModelLength {
		return fmt.Errorf("%w: model length %d exceeds maximum %d", ErrInvalidConfig, len(trimmed), MaxModelLength)
	}
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' || c == ':' {
			continue
		}
		return fmt.Errorf("%w: model contains invalid character %q", ErrInvalidConfig, c)
	}
	return nil
}

// isValidVoiceID reports whether id is a non-empty bounded ASCII preset voice
// identifier matching ^[A-Za-z0-9._-]{1,64}$.
func isValidVoiceID(id string) bool {
	if len(id) == 0 || len(id) > MaxVoiceNameLength {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

// ValidateVoiceName checks that a non-empty Gemini preset voice identifier
// matches ^[A-Za-z0-9._-]{1,64}$. An empty string is valid and selects the
// provider default voice.
func ValidateVoiceName(name string) error {
	trimmed := strings.Trim(name, " ")
	if trimmed == "" {
		return nil
	}
	if len(trimmed) > MaxVoiceNameLength {
		return fmt.Errorf("%w: voice name length %d exceeds maximum %d", ErrInvalidConfig, len(trimmed), MaxVoiceNameLength)
	}
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
			continue
		}
		return fmt.Errorf("%w: voice name contains invalid character %q", ErrInvalidConfig, c)
	}
	return nil
}

func hasCredentialQueryParam(q url.Values) bool {
	for k := range q {
		if strings.EqualFold(k, "key") || strings.EqualFold(k, "api_key") {
			return true
		}
	}
	return false
}

// IsCanonicalEndpointURL reports whether rawURL is a valid wss:// URL targeting
// the canonical Gemini Live host with no embedded credentials or query keys.
func IsCanonicalEndpointURL(rawURL string) bool {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return true
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme != "wss" || parsed.Host == "" || parsed.User != nil {
		return false
	}
	if hasCredentialQueryParam(parsed.Query()) {
		return false
	}
	return strings.EqualFold(parsed.Hostname(), CanonicalHost)
}

// Validate checks configuration invariants and returns a normalized copy.
func (c Config) normalized() (Config, error) {
	out := c
	out.EndpointURL = strings.TrimSpace(out.EndpointURL)
	if out.EndpointURL == "" {
		out.EndpointURL = DefaultEndpointURL
	}
	parsed, err := url.Parse(out.EndpointURL)
	if err != nil {
		return Config{}, fmt.Errorf("%w: parse endpoint url: %v", ErrInvalidConfig, err)
	}
	if parsed.Scheme != "ws" && parsed.Scheme != "wss" {
		return Config{}, fmt.Errorf("%w: endpoint url scheme %q must be ws or wss", ErrInvalidConfig, parsed.Scheme)
	}
	if parsed.Host == "" {
		return Config{}, fmt.Errorf("%w: endpoint url missing host", ErrInvalidConfig)
	}
	if parsed.Scheme == "ws" {
		if out.RequireTLS || !isLoopbackHost(parsed.Host) {
			return Config{}, fmt.Errorf("%w: plaintext ws:// endpoint is not permitted for host %q", ErrInvalidConfig, parsed.Host)
		}
	}
	if parsed.User != nil {
		return Config{}, fmt.Errorf("%w: endpoint url must not contain embedded user credentials", ErrInvalidConfig)
	}
	if hasCredentialQueryParam(parsed.Query()) {
		return Config{}, fmt.Errorf("%w: endpoint url must not pass credentials in query parameters", ErrInvalidConfig)
	}
	if out.RequireTLS {
		hostname := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
		if hostname == "localhost" || strings.HasSuffix(hostname, ".localhost") {
			return Config{}, fmt.Errorf("%w: loopback host %q is not permitted when TLS is required", ErrInvalidConfig, hostname)
		}
		if ip := net.ParseIP(hostname); ip != nil && ssrfclient.IsBlockedPrivateOrLocal(ip) {
			return Config{}, fmt.Errorf("%w: endpoint host %q is in a blocked private, loopback, or link-local range", ErrInvalidConfig, hostname)
		}
	}

	out.Model = strings.TrimSpace(out.Model)
	if err := ValidateModel(out.Model); err != nil {
		return Config{}, err
	}
	if out.Model == "" {
		out.Model = DefaultModel
	}
	out.VoiceName = strings.Trim(out.VoiceName, " ")
	if err := ValidateVoiceName(out.VoiceName); err != nil {
		return Config{}, err
	}
	if strings.TrimSpace(out.ThinkingLevel) == "" {
		out.ThinkingLevel = DefaultThinkingLevel
	}
	if out.AudioFormat == (voiceproto.AudioFormat{}) {
		out.AudioFormat = voiceproto.DefaultAudioFormat()
	}
	if err := out.AudioFormat.Validate(); err != nil {
		return Config{}, fmt.Errorf("%w: audio format: %v", ErrInvalidConfig, err)
	}
	if out.TurnTimeout <= 0 {
		out.TurnTimeout = DefaultTurnTimeout
	}
	if out.MaxWSReadBytes <= 0 {
		out.MaxWSReadBytes = DefaultMaxWSReadBytes
	}
	if out.MaxTurnAudioBytes <= 0 {
		out.MaxTurnAudioBytes = DefaultMaxTurnAudioBytes
	}
	if out.MaxAudioCacheEntries <= 0 {
		out.MaxAudioCacheEntries = DefaultMaxAudioCacheEntries
	}
	if out.MaxAudioCacheBytes <= 0 {
		out.MaxAudioCacheBytes = DefaultMaxAudioCacheBytes
	}
	if out.MaxMissingAudioEntries <= 0 {
		out.MaxMissingAudioEntries = DefaultMaxMissingAudioEntries
	}
	if out.MaxConcurrentSyntheses <= 0 {
		out.MaxConcurrentSyntheses = DefaultMaxConcurrentSyntheses
	}
	if len(c.Directory) > 0 {
		out.Directory = make([]voiceproto.DirectoryAgent, len(c.Directory))
		copy(out.Directory, c.Directory)
	}
	out.Memory = c.Memory.Clone()
	return out, nil
}

// resolveCredential invokes server-side CredentialLookup and fails closed if
// missing, errored, or empty.
func (c Config) resolveCredential(ctx context.Context) (string, error) {
	if c.CredentialLookup == nil {
		return "", ErrMissingCredentials
	}
	secret, err := c.CredentialLookup(ctx)
	if err != nil {
		if errors.Is(err, ErrMissingCredentials) {
			return "", err
		}
		return "", fmt.Errorf("%w: %v", ErrMissingCredentials, err)
	}
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return "", ErrMissingCredentials
	}
	return secret, nil
}

// redactSecret scrubs any occurrence of secret from s so credentials cannot
// leak into error messages or logs.
func redactSecret(s, secret string) string {
	if secret == "" || s == "" {
		return s
	}
	return strings.ReplaceAll(s, secret, "[REDACTED]")
}
