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

package transportauth

import (
	"fmt"
	"os"
	"strings"
)

// ADCSourceConstructor is a function that creates a TokenSource from ADC.
// It is injected by the caller (e.g. from the adcsource subpackage) to avoid
// linking the Google API client libraries into the lean sciontool binary.
type ADCSourceConstructor func(audience string) (TokenSource, error)

// BrokerTransportConfig holds per-connection transport auth settings for a
// Runtime Broker (typically loaded from BrokerCredentials or CLI flags).
type BrokerTransportConfig struct {
	Mode           string
	Audience       string
	ServiceAccount string
	IAPMethod      string
	HubEndpoint    string
}

// ValidateBrokerTransportConfig validates per-connection broker transport
// configuration without requiring live ADC credentials. It checks service
// account email syntax, IAP method validity and mode compatibility, and
// audience requirements when ServiceAccount or IAPMethod is configured.
func ValidateBrokerTransportConfig(cfg BrokerTransportConfig) error {
	mode := strings.TrimSpace(cfg.Mode)
	audience := strings.TrimSpace(cfg.Audience)
	sa := strings.TrimSpace(cfg.ServiceAccount)
	iapMethod := strings.TrimSpace(cfg.IAPMethod)

	if sa == "" {
		if iapMethod != "" {
			return fmt.Errorf("broker transport: %s / transportIAPMethod requires %s / transportSA to be set", EnvTransportIAPMethod, EnvTransportSA)
		}
		return nil
	}

	if err := ValidateTargetServiceAccount(sa); err != nil {
		return fmt.Errorf("broker transport: %w", err)
	}
	if mode == "" {
		mode = "iap"
	}
	method, err := ResolveIAPMethod(mode, iapMethod, audience)
	if err != nil {
		return fmt.Errorf("broker transport: %w", err)
	}
	if audience != "" {
		if err := ValidateTokenAudience(audience); err != nil {
			return fmt.Errorf("broker transport: %w", err)
		}
		return nil
	}
	if method == IAPMethodSignJWT {
		if DefaultSignJWTAudience(cfg.HubEndpoint) == "" {
			return fmt.Errorf("broker transport: IAM signJwt transport auth requires a target service URL audience (%s)", EnvTransportAudience)
		}
		return nil
	}
	return fmt.Errorf("broker transport: IAM generateIdToken transport auth requires an OAuth client ID audience (%s)", EnvTransportAudience)
}

// ResolveBrokerTransport resolves transport auth config for a broker connection
// using a two-level precedence: env vars override credentials-file values.
// Returns (nil, 0, nil) when no transport config is present.
//
// This wrapper keeps the two-argument signature intact for callers that do not
// carry per-connection ServiceAccount, IAPMethod, or HubEndpoint fields; it
// delegates to ResolveBrokerTransportConfig, which also honors
// SCION_TRANSPORT_SA and SCION_TRANSPORT_IAP_METHOD from the environment.
func ResolveBrokerTransport(transportMode, transportAudience string, adcNew ADCSourceConstructor) (TokenSource, HeaderMode, error) {
	return ResolveBrokerTransportConfig(BrokerTransportConfig{
		Mode:     transportMode,
		Audience: transportAudience,
	}, adcNew)
}

// ResolveBrokerTransportConfig resolves transport auth config for a broker
// connection using a two-level precedence: env vars override per-connection
// config values. Returns (nil, 0, nil) when no transport config is present.
//
// Unlike FromEnv(), this function never checks SCION_TRANSPORT_TOKEN (injected
// mode) — brokers always originate their own transport tokens.
//
// When a service account is configured (via SCION_TRANSPORT_SA or
// cfg.ServiceAccount), an in-memory IAM Credentials TokenSource
// (IAMSignJWTSource or IAMIDTokenSource) is created via NewIAMTransportSource:
//   - An empty mode defaults to "iap" (HeaderProxyAuthorization), matching
//     FromEnv().
//   - For signjwt, an empty audience defaults to
//     DefaultSignJWTAudience(cfg.HubEndpoint).
//   - Resolution fails closed: any config, method, audience, or ADC access
//     token provider error is returned without falling back to MetadataSource
//     or unauthenticated transport.
//
// Without a service account, brokers use MetadataSource on GCE/GKE (when
// SCION_METADATA_MODE is not redirected), falling back to adcNew off-GCP.
func ResolveBrokerTransportConfig(cfg BrokerTransportConfig, adcNew ADCSourceConstructor) (TokenSource, HeaderMode, error) {
	mode := strings.TrimSpace(os.Getenv(EnvTransportMode))
	audience := strings.TrimSpace(os.Getenv(EnvTransportAudience))
	sa := strings.TrimSpace(os.Getenv(EnvTransportSA))
	iapMethod := strings.TrimSpace(os.Getenv(EnvTransportIAPMethod))

	if mode == "" {
		mode = strings.TrimSpace(cfg.Mode)
	}
	if audience == "" {
		audience = strings.TrimSpace(cfg.Audience)
	}
	if sa == "" {
		sa = strings.TrimSpace(cfg.ServiceAccount)
	}
	if iapMethod == "" {
		iapMethod = strings.TrimSpace(cfg.IAPMethod)
	}

	return resolveBrokerTransport(BrokerTransportConfig{
		Mode:           mode,
		Audience:       audience,
		ServiceAccount: sa,
		IAPMethod:      iapMethod,
		HubEndpoint:    cfg.HubEndpoint,
	}, adcNew)
}

// ResolveBrokerTransportExplicit resolves transport auth directly from cfg
// without reading SCION_TRANSPORT_* environment variables. Intended for CLI
// paths such as 'runtime-broker join' that already merged CLI flags over
// environment variables before resolving.
func ResolveBrokerTransportExplicit(cfg BrokerTransportConfig, adcNew ADCSourceConstructor) (TokenSource, HeaderMode, error) {
	return resolveBrokerTransport(BrokerTransportConfig{
		Mode:           strings.TrimSpace(cfg.Mode),
		Audience:       strings.TrimSpace(cfg.Audience),
		ServiceAccount: strings.TrimSpace(cfg.ServiceAccount),
		IAPMethod:      strings.TrimSpace(cfg.IAPMethod),
		HubEndpoint:    cfg.HubEndpoint,
	}, adcNew)
}

func resolveBrokerTransport(cfg BrokerTransportConfig, adcNew ADCSourceConstructor) (TokenSource, HeaderMode, error) {
	mode := cfg.Mode
	audience := cfg.Audience
	sa := cfg.ServiceAccount
	iapMethod := cfg.IAPMethod

	if sa != "" {
		if mode == "" {
			// Default service-account transport auth to IAP (Proxy-Authorization)
			// so an inner Authorization header never suppresses the transport JWT,
			// matching FromEnv().
			mode = "iap"
		}
		src, err := NewIAMTransportSource(mode, sa, iapMethod, audience, cfg.HubEndpoint, nil)
		if err != nil {
			return nil, 0, fmt.Errorf("broker transport: %w", err)
		}
		return src, ModeFromString(mode), nil
	}

	if iapMethod != "" {
		return nil, 0, fmt.Errorf("broker transport: %s / transportIAPMethod requires %s / transportSA to be set", EnvTransportIAPMethod, EnvTransportSA)
	}

	if mode == "" && audience == "" {
		return nil, 0, nil
	}

	if audience == "" {
		return nil, 0, fmt.Errorf("transport audience is required when transport auth is enabled")
	}

	headerMode := ModeFromString(mode)

	// Prefer the metadata server when on GCE. SCION_METADATA_MODE is normally
	// unset in the broker's own host environment (it is a per-agent-container
	// signal set by pkg/runtimebroker/start_context.go, not something the
	// broker process itself runs under), but using the same
	// IsMetadataRedirected check as the agent-facing paths keeps this
	// function consistent with them if that ever changes.
	if IsOnGCEFunc() {
		if metaMode := os.Getenv(EnvMetadataMode); !IsMetadataRedirected(metaMode) {
			return NewMetadataSource(audience), headerMode, nil
		}
	}

	// Fall back to ADC for off-GCP brokers with SA keys.
	if adcNew != nil {
		src, err := adcNew(audience)
		if err != nil {
			return nil, 0, fmt.Errorf("broker transport: %w", err)
		}
		return src, headerMode, nil
	}

	return nil, 0, nil
}
