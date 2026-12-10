/*
Copyright 2025 The Scion Authors.
*/

// Package telemetry provides OTLP telemetry collection and forwarding for sciontool.
// It enables agents to collect and forward traces to Google Cloud backend.
//
// Design references in this package (section N, Dn) are to
// .design/hosted/usage-telemetry.md (ptone/scion#2053).
package telemetry

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/GoogleCloudPlatform/scion/pkg/util/gcp"
	"github.com/GoogleCloudPlatform/scion/pkg/util/otlptls"
)

// Environment variable names for telemetry configuration.
const (
	// EnvEnabled controls whether telemetry collection is enabled.
	EnvEnabled = "SCION_TELEMETRY_ENABLED"
	// EnvCloudEnabled controls whether telemetry is forwarded to cloud backend.
	EnvCloudEnabled = "SCION_TELEMETRY_CLOUD_ENABLED"
	// EnvEndpoint is the cloud OTLP endpoint (required for cloud forwarding).
	EnvEndpoint = "SCION_OTEL_ENDPOINT"
	// EnvProtocol is the OTLP protocol to use (grpc or http).
	EnvProtocol = "SCION_OTEL_PROTOCOL"
	// EnvInsecure selects plaintext OTLP transport.
	EnvInsecure = "SCION_OTEL_INSECURE"
	// EnvSkipTLSVerify retains TLS transport while disabling certificate verification.
	EnvSkipTLSVerify = "SCION_OTEL_SKIP_TLS_VERIFY"
	// EnvCAFile is the path to a PEM-encoded CA bundle for OTLP TLS.
	EnvCAFile = "SCION_OTEL_CA_FILE"
	// EnvCertFile is the path to a PEM-encoded client certificate for OTLP mTLS.
	EnvCertFile = "SCION_OTEL_CERT_FILE"
	// EnvKeyFile is the path to the PEM-encoded private key for EnvCertFile.
	EnvKeyFile = "SCION_OTEL_KEY_FILE"
	// EnvHeaders is a JSON object mapping OTLP export header names to values.
	EnvHeaders = "SCION_OTEL_HEADERS"
	// EnvLogEndpoint is a log-only OTLP destination, such as Grafana Loki's
	// OTLP endpoint. When set, the agent's logs go there instead of to the
	// cloud destination, which keeps the traces and metrics. The
	// SCION_OTEL_LOG_* variables are the ones the server's log bridge reads
	// (pkg/util/logging); none of the cloud destination's headers or TLS
	// settings apply to this destination.
	EnvLogEndpoint = "SCION_OTEL_LOG_ENDPOINT"
	// EnvLogProtocol is the log destination's protocol: "grpc" (the
	// default) or "http" (OTLP/HTTP, which Loki requires).
	EnvLogProtocol = "SCION_OTEL_LOG_PROTOCOL"
	// EnvLogHeaders is a JSON object of headers sent to the log destination
	// (for example Loki's X-Scope-OrgID tenant).
	EnvLogHeaders = "SCION_OTEL_LOG_HEADERS"
	// EnvLogInsecure selects plaintext transport to the log destination.
	EnvLogInsecure = "SCION_OTEL_LOG_INSECURE"
	// EnvGRPCPort is the local gRPC receiver port.
	EnvGRPCPort = "SCION_OTEL_GRPC_PORT"
	// EnvHTTPPort is the local HTTP receiver port.
	EnvHTTPPort = "SCION_OTEL_HTTP_PORT"
	// EnvFilterExclude is a comma-separated list of event types to exclude.
	EnvFilterExclude = "SCION_TELEMETRY_FILTER_EXCLUDE"
	// EnvFilterInclude is a comma-separated list of event types to include.
	EnvFilterInclude = "SCION_TELEMETRY_FILTER_INCLUDE"
	// EnvProjectID is the GCP project ID for the exporter.
	EnvProjectID = "SCION_GCP_PROJECT_ID"
	// EnvRedactFields is a comma-separated list of fields to redact.
	EnvRedactFields = "SCION_TELEMETRY_REDACT"
	// EnvHashFields is a comma-separated list of fields to hash.
	EnvHashFields = "SCION_TELEMETRY_HASH"
	// EnvGCPCredentials is the path to a GCP service account key file
	// for authenticating OTLP exports. Injected by the broker runtime.
	EnvGCPCredentials = "SCION_OTEL_GCP_CREDENTIALS"
	// EnvCloudProvider identifies the cloud telemetry backend (e.g. "gcp").
	EnvCloudProvider = "SCION_TELEMETRY_CLOUD_PROVIDER"
	// EnvMetricsDebug enables verbose metrics normalization/export debugging.
	EnvMetricsDebug = "SCION_TELEMETRY_METRICS_DEBUG"
	// EnvMetadataMode is the GCP metadata server mode ("block", "assign",
	// or "passthrough"). Set by the broker runtime.
	EnvMetadataMode = "SCION_METADATA_MODE"
	// EnvUsageHubIngest is set to "1" by sciontool init when the Hub usage
	// capabilities probe succeeds, allowing hook subprocesses to write to the
	// analytics outbox even when no GCP exporter is configured.
	EnvUsageHubIngest = "SCION_USAGE_HUB_INGEST"
	// EnvNativeMeteringSupported is set to "1" by sciontool init after the
	// telemetry pipeline starts, advertising to harness provisioners that this
	// sciontool binary understands SCION_NATIVE_TELEMETRY_POLICY=metering.
	EnvNativeMeteringSupported = "SCION_NATIVE_METERING_SUPPORTED"
)

// metadataModeBlock mirrors store.GCPMetadataModeBlock without importing
// pkg/store into sciontool.
const metadataModeBlock = "block"

// Default configuration values.
const (
	DefaultGRPCPort = 4317
	DefaultHTTPPort = 4318
	DefaultProtocol = "grpc"
)

// Default event types to exclude for privacy.
var DefaultFilterExclude = []string{"agent.user.prompt"}

// Default fields to redact for privacy.
var DefaultRedactFields = []string{"prompt", "user.email", "tool_output", "tool_input", "log.body", "span.status.message"}

// Default fields to hash for privacy while maintaining correlation.
var DefaultHashFields = []string{"session_id"}

// Config holds the telemetry configuration.
type Config struct {
	// Enabled controls whether telemetry collection is active.
	Enabled bool
	// CloudEnabled controls whether data is forwarded to cloud backend.
	CloudEnabled bool
	// CloudEnabledExplicit records that CloudEnabled came from
	// SCION_TELEMETRY_CLOUD_ENABLED rather than the default. Pipeline.Start
	// treats a missing cloud destination as a misconfiguration only when
	// cloud export was asked for explicitly; under the default it just
	// leaves cloud export off (ptone/scion#7104).
	CloudEnabledExplicit bool
	// Endpoint is the cloud OTLP endpoint.
	Endpoint string
	// Protocol is the OTLP protocol ("grpc" or "http").
	Protocol string
	// Insecure selects plaintext OTLP transport if true.
	Insecure bool
	// SkipTLSVerify disables certificate verification without using plaintext.
	SkipTLSVerify bool
	// CAFile is the path to a PEM-encoded CA bundle for OTLP TLS.
	CAFile string
	// CertFile is the path to a PEM-encoded client certificate for OTLP mTLS.
	// It must be set together with KeyFile.
	CertFile string
	// KeyFile is the path to the PEM-encoded private key for CertFile.
	KeyFile string
	// Headers are extra OTLP export headers (e.g. auth headers) sent to the
	// configured cloud collector.
	Headers map[string]string
	// headersErr holds any parse error from EnvHeaders so NewCloudExporter
	// can fail with a clear error when cloud export is active.
	headersErr error
	// LogEndpoint is the log-only OTLP destination (EnvLogEndpoint); empty
	// sends the logs to the cloud destination.
	LogEndpoint string
	// LogProtocol is the log destination's protocol ("grpc" or "http").
	LogProtocol string
	// LogInsecure selects plaintext transport to the log destination.
	LogInsecure bool
	// LogHeaders are the headers sent to the log destination.
	LogHeaders map[string]string
	// logHeadersErr holds any parse error from EnvLogHeaders.
	logHeadersErr error
	// GRPCPort is the local gRPC receiver port.
	GRPCPort int
	// HTTPPort is the local HTTP receiver port.
	HTTPPort int
	// ProjectID is the GCP project ID for the exporter.
	ProjectID string
	// Filter contains the filtering configuration.
	Filter FilterConfig
	// Redaction contains the redaction/hashing configuration.
	Redaction RedactionConfig
	// GCPCredentialsFile is the path to a GCP service account key file.
	GCPCredentialsFile string
	// CloudProvider identifies the cloud telemetry backend (e.g. "gcp").
	CloudProvider string
	// MetricsDebug enables verbose metric normalization and export logging.
	MetricsDebug bool
	// MetadataMode is the GCP metadata mode from SCION_METADATA_MODE
	// ("block", "assign", "passthrough", or empty when unset).
	MetadataMode string
}

// FilterConfig holds include/exclude patterns for event filtering.
type FilterConfig struct {
	// Include is a list of event types to include (if empty, include all).
	Include []string
	// Exclude is a list of event types to exclude (always applied after include).
	Exclude []string
}

// WellKnownGCPCredentialsPath is the conventional path inside agent containers
// for the GCP telemetry service account key file. The broker writes this file
// via the secrets system and sets SCION_OTEL_GCP_CREDENTIALS to point to it.
// As a fallback, LoadConfig probes this path when the env var is absent.
const WellKnownGCPCredentialsPath = ".scion/telemetry-gcp-credentials.json"

// telemetryTestSandboxed reports whether the calling test has explicitly
// declared that it has sandboxed the telemetry environment. LoadConfig
// force-disables cloud export under `go test` unless this flag is set.
var telemetryTestSandboxed bool

// SetTelemetryTestSandboxed marks the current test as having properly
// sandboxed the telemetry environment. Returns a cleanup function.
func SetTelemetryTestSandboxed() func() {
	orig := telemetryTestSandboxed
	telemetryTestSandboxed = true
	return func() { telemetryTestSandboxed = orig }
}

// LoadConfig loads telemetry configuration from environment variables.
//
// Defense-in-depth: when running under `go test`, cloud telemetry export is
// force-disabled to prevent test code from accidentally exporting spans/logs
// to a real backend under a live agent identity. Local telemetry (receiver,
// pipeline) remains available for tests that need it.
func LoadConfig() *Config {
	headers, headersErr := otlptls.ParseHeaders(os.Getenv(EnvHeaders))
	logHeaders, logHeadersErr := otlptls.ParseHeaders(os.Getenv(EnvLogHeaders))
	cfg := &Config{
		Enabled:       util.ParseBoolEnv(EnvEnabled, true),
		CloudEnabled:  util.ParseBoolEnv(EnvCloudEnabled, true),
		Endpoint:      os.Getenv(EnvEndpoint),
		Protocol:      getEnvOrDefault(EnvProtocol, DefaultProtocol),
		Insecure:      util.ParseBoolEnv(EnvInsecure, false),
		SkipTLSVerify: util.ParseBoolEnv(EnvSkipTLSVerify, false),
		CAFile:        os.Getenv(EnvCAFile),
		CertFile:      os.Getenv(EnvCertFile),
		KeyFile:       os.Getenv(EnvKeyFile),
		Headers:       headers,
		headersErr:    headersErr,
		LogEndpoint:   strings.TrimSpace(os.Getenv(EnvLogEndpoint)),
		LogProtocol:   strings.TrimSpace(os.Getenv(EnvLogProtocol)),
		LogInsecure:   util.ParseBoolEnv(EnvLogInsecure, false),
		LogHeaders:    logHeaders,
		logHeadersErr: logHeadersErr,
		GRPCPort:      parseIntEnv(EnvGRPCPort, DefaultGRPCPort),
		HTTPPort:      parseIntEnv(EnvHTTPPort, DefaultHTTPPort),
		ProjectID:     os.Getenv(EnvProjectID),
		Filter: FilterConfig{
			Include: parseCSVEnv(EnvFilterInclude),
			Exclude: parseCSVEnv(EnvFilterExclude),
		},
		Redaction: RedactionConfig{
			Redact: parseCSVEnv(EnvRedactFields),
			Hash:   parseCSVEnv(EnvHashFields),
		},
		GCPCredentialsFile: os.Getenv(EnvGCPCredentials),
		CloudProvider:      os.Getenv(EnvCloudProvider),
		MetricsDebug:       util.ParseBoolEnv(EnvMetricsDebug, false),
		MetadataMode:       os.Getenv(EnvMetadataMode),
	}

	// Explicit only when the value parses: ParseBoolEnv returns each default
	// for an unset, empty or misspelt value, so the two calls agree only for a
	// recognised boolean. Uses only ParseBoolEnv, which the cmd/sciontool
	// exec-audit allowlist permits on the PID-1 path (no LookupBoolEnv there).
	cfg.CloudEnabledExplicit = util.ParseBoolEnv(EnvCloudEnabled, true) == util.ParseBoolEnv(EnvCloudEnabled, false)

	// Fallback: if SCION_OTEL_GCP_CREDENTIALS is not set, probe the
	// well-known path where the broker mounts the telemetry SA key file.
	// This handles cases where the file is present (e.g. mounted via a
	// volume or template) but the env var was not injected — for example,
	// when the secret is not in ResolvedSecrets but the file exists from
	// a prior provisioning step or manual placement.
	if cfg.GCPCredentialsFile == "" {
		if home, err := os.UserHomeDir(); err == nil {
			wellKnown := filepath.Join(home, WellKnownGCPCredentialsPath)
			if _, err := os.Stat(wellKnown); err == nil {
				cfg.GCPCredentialsFile = wellKnown
			}
		}
	}

	// Auto-detect GCP provider when credentials file is present but provider
	// is not explicitly set. The presence of SCION_OTEL_GCP_CREDENTIALS is a
	// strong signal that GCP-native export should be used.
	if cfg.CloudProvider == "" && cfg.GCPCredentialsFile != "" {
		cfg.CloudProvider = "gcp"
	}

	// Auto-resolve project ID from GCP credentials file if not explicitly set
	if cfg.ProjectID == "" && cfg.GCPCredentialsFile != "" {
		cfg.ProjectID = gcp.ExtractProjectID(cfg.GCPCredentialsFile)
	}

	// Apply default exclude list if not explicitly set
	if len(cfg.Filter.Exclude) == 0 && os.Getenv(EnvFilterExclude) == "" {
		cfg.Filter.Exclude = DefaultFilterExclude
	}

	// Apply default redact fields if not explicitly set
	if len(cfg.Redaction.Redact) == 0 && os.Getenv(EnvRedactFields) == "" {
		cfg.Redaction.Redact = DefaultRedactFields
	}

	// Apply default hash fields if not explicitly set
	if len(cfg.Redaction.Hash) == 0 && os.Getenv(EnvHashFields) == "" {
		cfg.Redaction.Hash = DefaultHashFields
	}

	// Defense-in-depth: force-disable cloud export under `go test` so that
	// a test running inside an agent container never ships spans to a real
	// backend under the container's agent identity. Tests that specifically
	// need to verify cloud config behavior should call SetTelemetryTestSandboxed.
	if testing.Testing() && !telemetryTestSandboxed {
		cfg.CloudEnabled = false
		cfg.Endpoint = ""
		cfg.GCPCredentialsFile = ""
		cfg.Headers = nil
		cfg.headersErr = nil
	}

	return cfg
}

// MetricsDebugEnabled returns true when verbose metrics debugging is enabled.
func MetricsDebugEnabled() bool {
	return util.ParseBoolEnv(EnvMetricsDebug, false)
}

// IsCloudConfigured returns true if cloud forwarding is properly configured.
// For GCP provider, no endpoint is required — GCP-native SDKs handle routing
// and support Application Default Credentials (ADC) when no explicit
// credentials file is provided.
// For generic OTLP, an endpoint must be specified.
func (c *Config) IsCloudConfigured() bool {
	if c == nil {
		return false
	}
	if !c.CloudEnabled {
		return false
	}
	// GCP mode: require a non-empty ProjectID so incomplete setups (e.g.
	// stale credentials file without a project ID) do not silently enable
	// cloud export and enter an indefinite retry loop. Also disable cloud
	// export when metadata mode is block and no explicit credentials file
	// is present, because ADC cannot obtain tokens from a blocked metadata
	// server (ptone/scion#8494).
	if c.CloudProvider == "gcp" {
		if c.isGCPBlockedWithoutCredentials() {
			return false
		}
		return c.ProjectID != ""
	}
	// Generic OTLP mode: an endpoint is required, the cloud destination's
	// or the log-only one.
	return c.Endpoint != "" || c.LogEndpoint != ""
}

// isGCPBlockedWithoutCredentials reports whether GCP-native cloud export
// cannot authenticate because the metadata server is in block mode and no
// explicit credentials file (SCION_OTEL_GCP_CREDENTIALS or the well-known
// path) is present.
func (c *Config) isGCPBlockedWithoutCredentials() bool {
	return c.IsGCP() && c.GCPCredentialsFile == "" && c.MetadataMode == metadataModeBlock
}

// IsGCP returns true if the cloud provider is configured for GCP-native export.
// GCP-native mode uses Cloud Trace, Cloud Monitoring, and Cloud Logging SDKs
// directly, which support both explicit credentials files and Application
// Default Credentials (ADC). An explicit credentials file is not required.
func (c *Config) IsGCP() bool {
	return c != nil && c.CloudProvider == "gcp"
}

// hasClientCertificate reports whether either OTLP client certificate path is set.
func (c *Config) hasClientCertificate() bool {
	return c != nil && (c.CertFile != "" || c.KeyFile != "")
}

// parseIntEnv parses an integer environment variable with a default value.
func parseIntEnv(key string, defaultVal int) int {
	val := os.Getenv(key)
	if val == "" {
		return defaultVal
	}
	intVal, err := strconv.Atoi(val)
	if err != nil {
		return defaultVal
	}
	return intVal
}

// getEnvOrDefault returns the environment variable value or a default.
func getEnvOrDefault(key, defaultVal string) string {
	val := os.Getenv(key)
	if val == "" {
		return defaultVal
	}
	return val
}

// parseCSVEnv parses a comma-separated environment variable into a slice.
func parseCSVEnv(key string) []string {
	val := os.Getenv(key)
	if val == "" {
		return nil
	}
	parts := strings.Split(val, ",")
	result := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			result = append(result, p)
		}
	}
	return result
}
