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

package voice

import (
	"context"
	"os"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
	replyrendergemini "github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender/gemini"
	replyrenderopenai "github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender/openai"
)

const (
	// EnvReplyRendererProvider selects the dedicated text-only reply renderer
	// provider ("gemini" or "openai"). Empty = disabled / unconfigured.
	EnvReplyRendererProvider = "SCION_HUB_VOICE_REPLY_RENDERER_PROVIDER"
	// EnvReplyRendererGeminiModel sets the Gemini text model (NO default).
	EnvReplyRendererGeminiModel = "SCION_HUB_VOICE_REPLY_RENDERER_GEMINI_MODEL"
	// EnvReplyRendererGeminiEndpoint sets an operator-only Gemini HTTPS base URL.
	EnvReplyRendererGeminiEndpoint = "SCION_HUB_VOICE_REPLY_RENDERER_GEMINI_ENDPOINT"
	// EnvReplyRendererGeminiAPIKey is the dedicated deploy-time Gemini text API key.
	// Never falls back to GEMINI_API_KEY or voice.provider.gemini.api_key.
	EnvReplyRendererGeminiAPIKey = "SCION_HUB_VOICE_REPLY_RENDERER_GEMINI_API_KEY"
	// EnvReplyRendererOpenAIModel sets the OpenAI text model (NO default).
	EnvReplyRendererOpenAIModel = "SCION_HUB_VOICE_REPLY_RENDERER_OPENAI_MODEL"
	// EnvReplyRendererOpenAIEndpoint sets an operator-only OpenAI HTTPS base URL.
	EnvReplyRendererOpenAIEndpoint = "SCION_HUB_VOICE_REPLY_RENDERER_OPENAI_ENDPOINT"
	// EnvReplyRendererOpenAIAPIKey is the dedicated deploy-time OpenAI text API key.
	// Never falls back to OPENAI_API_KEY or voice.provider.openai.api_key.
	EnvReplyRendererOpenAIAPIKey = "SCION_HUB_VOICE_REPLY_RENDERER_OPENAI_API_KEY"

	// DefaultHubReplyRendererBudgetTokens bounds Hub-wide rolling-window token
	// usage for single-reply text summarization when no explicit cap is supplied.
	DefaultHubReplyRendererBudgetTokens = 250_000
	// DefaultHubReplyRendererBudgetMicroUSD is the target Hub-wide
	// rolling-window modeled spend cap ($0.50/hr) for reply summarization.
	// Currently inert / not enforced: BuildReplyRenderer does not yet wire
	// ModelPricing, so EstimateCostMicroUSD returns 0 and only
	// DefaultHubReplyRendererBudgetTokens is active until pricing is wired
	// (tracked in ptone/scion#12726).
	DefaultHubReplyRendererBudgetMicroUSD int64 = 500_000
)

// ReplyRendererProviderConfig carries the resolved settings for one text-only
// reply renderer provider.
type ReplyRendererProviderConfig struct {
	Model            string
	EndpointBase     string
	CredentialLookup func(ctx context.Context) (string, error)
}

// ReplyRendererConfig carries the resolved, strictly isolated configuration
// for constructing the Hub's optional single-reply ReplyRenderer.
type ReplyRendererConfig struct {
	Provider                     string // "" | "gemini" | "openai"
	Gemini                       ReplyRendererProviderConfig
	OpenAI                       ReplyRendererProviderConfig
	Timeout                      time.Duration
	MaxConcurrent                int
	PerUserPerMinute             int
	PerUserBurst                 int
	BudgetMicroUSD               int64
	BudgetTokens                 int
	AllowInsecureLoopbackForTest bool
}

// EffectiveReplyRendererSnapshot describes the resolved effective ReplyRenderer
// configuration and precedence sources without exposing any secret values.
type EffectiveReplyRendererSnapshot struct {
	EffectiveProvider            string // "" | "gemini" | "openai"
	ProviderSource               string // "database" | "environment" | "default"
	EffectiveGeminiModel         string // "" when unset (NO default model)
	GeminiModelSource            string // "database" | "environment" | "unconfigured"
	EffectiveGeminiEndpoint      string
	GeminiEndpointSource         string // "environment" | "default"
	GeminiCredentialSource       string // "system_secret" | "environment" | "unconfigured"
	GeminiCredentialConfigured   bool
	GeminiSystemSecretConfigured bool
	EffectiveOpenAIModel         string // "" when unset (NO default model)
	OpenAIModelSource            string // "database" | "environment" | "unconfigured"
	EffectiveOpenAIEndpoint      string
	OpenAIEndpointSource         string // "environment" | "default"
	OpenAICredentialSource       string // "system_secret" | "environment" | "unconfigured"
	OpenAICredentialConfigured   bool
	OpenAISystemSecretConfigured bool
}

// ResolveEffectiveReplyRendererSnapshot computes the effective ReplyRenderer
// configuration with strict provider and credential isolation:
//   - No default text model for either provider.
//   - No fallback to Realtime API keys (GEMINI_API_KEY / OPENAI_API_KEY /
//     voice.provider.{gemini,openai}.api_key) or Realtime WS endpoints.
//   - No automatic fallback from Gemini to OpenAI or vice versa.
func ResolveEffectiveReplyRendererSnapshot(
	ctx context.Context,
	stored opsettings.VoiceSettings,
	hasReplyRendererSystemSecret func(context.Context, string) bool,
) EffectiveReplyRendererSnapshot {
	snap := EffectiveReplyRendererSnapshot{}

	envProvider := strings.ToLower(strings.TrimSpace(os.Getenv(EnvReplyRendererProvider)))
	envGeminiModel := strings.TrimSpace(os.Getenv(EnvReplyRendererGeminiModel))
	envGeminiEndpoint := strings.TrimSpace(os.Getenv(EnvReplyRendererGeminiEndpoint))
	envHasGeminiKey := strings.TrimSpace(os.Getenv(EnvReplyRendererGeminiAPIKey)) != ""
	envOpenAIModel := strings.TrimSpace(os.Getenv(EnvReplyRendererOpenAIModel))
	envOpenAIEndpoint := strings.TrimSpace(os.Getenv(EnvReplyRendererOpenAIEndpoint))
	envHasOpenAIKey := strings.TrimSpace(os.Getenv(EnvReplyRendererOpenAIAPIKey)) != ""

	switch {
	case stored.ReplyRendererProvider != "":
		snap.EffectiveProvider = stored.ReplyRendererProvider
		snap.ProviderSource = "database"
	case envProvider == opsettings.VoiceProviderGemini || envProvider == opsettings.VoiceProviderOpenAI:
		snap.EffectiveProvider = envProvider
		snap.ProviderSource = "environment"
	default:
		snap.EffectiveProvider = opsettings.VoiceProviderUnconfigured
		snap.ProviderSource = "default"
	}

	// Gemini text model: database -> dedicated env -> unconfigured (NO default).
	switch {
	case stored.ReplyRendererGeminiModel != "":
		snap.EffectiveGeminiModel = stored.ReplyRendererGeminiModel
		snap.GeminiModelSource = "database"
	case envGeminiModel != "":
		snap.EffectiveGeminiModel = envGeminiModel
		snap.GeminiModelSource = "environment"
	default:
		snap.EffectiveGeminiModel = ""
		snap.GeminiModelSource = "unconfigured"
	}

	if envGeminiEndpoint != "" {
		snap.EffectiveGeminiEndpoint = envGeminiEndpoint
		snap.GeminiEndpointSource = "environment"
	} else {
		snap.EffectiveGeminiEndpoint = replyrendergemini.DefaultEndpointBase
		snap.GeminiEndpointSource = "default"
	}

	geminiSys := hasReplyRendererSystemSecret != nil && hasReplyRendererSystemSecret(ctx, opsettings.VoiceProviderGemini)
	switch {
	case geminiSys:
		snap.GeminiSystemSecretConfigured = true
		snap.GeminiCredentialSource = "system_secret"
		snap.GeminiCredentialConfigured = true
	case envHasGeminiKey:
		snap.GeminiCredentialSource = "environment"
		snap.GeminiCredentialConfigured = true
	default:
		snap.GeminiCredentialSource = "unconfigured"
		snap.GeminiCredentialConfigured = false
	}

	// OpenAI text model: database -> dedicated env -> unconfigured (NO default).
	switch {
	case stored.ReplyRendererOpenAIModel != "":
		snap.EffectiveOpenAIModel = stored.ReplyRendererOpenAIModel
		snap.OpenAIModelSource = "database"
	case envOpenAIModel != "":
		snap.EffectiveOpenAIModel = envOpenAIModel
		snap.OpenAIModelSource = "environment"
	default:
		snap.EffectiveOpenAIModel = ""
		snap.OpenAIModelSource = "unconfigured"
	}

	if envOpenAIEndpoint != "" {
		snap.EffectiveOpenAIEndpoint = envOpenAIEndpoint
		snap.OpenAIEndpointSource = "environment"
	} else {
		snap.EffectiveOpenAIEndpoint = replyrenderopenai.DefaultEndpointBase
		snap.OpenAIEndpointSource = "default"
	}

	openaiSys := hasReplyRendererSystemSecret != nil && hasReplyRendererSystemSecret(ctx, opsettings.VoiceProviderOpenAI)
	switch {
	case openaiSys:
		snap.OpenAISystemSecretConfigured = true
		snap.OpenAICredentialSource = "system_secret"
		snap.OpenAICredentialConfigured = true
	case envHasOpenAIKey:
		snap.OpenAICredentialSource = "environment"
		snap.OpenAICredentialConfigured = true
	default:
		snap.OpenAICredentialSource = "unconfigured"
		snap.OpenAICredentialConfigured = false
	}

	return snap
}

// BuildReplyRenderer constructs a bounded, fail-closed ReplyRenderer for cfg.
// If the provider is unconfigured, the selected provider's text model is empty,
// or its dedicated CredentialLookup is nil, BuildReplyRenderer fails closed
// (returning an unconfigured Renderer with nil Generator so Session seamlessly
// falls back to the sanitized full reply with zero network calls).
func BuildReplyRenderer(cfg ReplyRendererConfig) replyrender.ReplyRenderer {
	var gen replyrender.TextGenerator
	switch strings.ToLower(strings.TrimSpace(cfg.Provider)) {
	case opsettings.VoiceProviderGemini:
		if strings.TrimSpace(cfg.Gemini.Model) != "" && cfg.Gemini.CredentialLookup != nil {
			adapter, err := replyrendergemini.NewAdapter(replyrendergemini.Config{
				Model:                        cfg.Gemini.Model,
				EndpointBase:                 cfg.Gemini.EndpointBase,
				CredentialLookup:             cfg.Gemini.CredentialLookup,
				AllowInsecureLoopbackForTest: cfg.AllowInsecureLoopbackForTest,
			})
			if err == nil {
				gen = adapter
			}
		}
	case opsettings.VoiceProviderOpenAI:
		if strings.TrimSpace(cfg.OpenAI.Model) != "" && cfg.OpenAI.CredentialLookup != nil {
			adapter, err := replyrenderopenai.NewAdapter(replyrenderopenai.Config{
				Model:                        cfg.OpenAI.Model,
				EndpointBase:                 cfg.OpenAI.EndpointBase,
				CredentialLookup:             cfg.OpenAI.CredentialLookup,
				AllowInsecureLoopbackForTest: cfg.AllowInsecureLoopbackForTest,
			})
			if err == nil {
				gen = adapter
			}
		}
	}
	return replyrender.NewRenderer(replyrender.Config{
		Generator:        gen,
		Timeout:          cfg.Timeout,
		MaxConcurrent:    cfg.MaxConcurrent,
		PerUserPerMinute: cfg.PerUserPerMinute,
		PerUserBurst:     cfg.PerUserBurst,
		BudgetMicroUSD:   cfg.BudgetMicroUSD,
		BudgetTokens:     cfg.BudgetTokens,
	})
}
