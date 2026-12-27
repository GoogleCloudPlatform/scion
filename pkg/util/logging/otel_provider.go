/*
Copyright 2025 The Scion Authors.
*/

package logging

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/GoogleCloudPlatform/scion/pkg/util/otlptls"
	"github.com/GoogleCloudPlatform/scion/pkg/util/urlredact"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploggrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/resource"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
)

// Environment variable names for OTel logging configuration. The TLS and
// header variables are the ones the agent-side exporter reads
// (pkg/sciontool/telemetry/config.go), so the server log bridge and the
// agent exporter take the same settings.
const (
	EnvOTelEndpoint      = "SCION_OTEL_ENDPOINT"
	EnvOTelInsecure      = "SCION_OTEL_INSECURE"
	EnvOTelLogEnable     = "SCION_OTEL_LOG_ENABLED"
	EnvOTelSkipTLSVerify = "SCION_OTEL_SKIP_TLS_VERIFY"
	EnvOTelCAFile        = "SCION_OTEL_CA_FILE"
	EnvOTelCertFile      = "SCION_OTEL_CERT_FILE"
	EnvOTelKeyFile       = "SCION_OTEL_KEY_FILE"
	EnvOTelHeaders       = "SCION_OTEL_HEADERS"
)

// Environment variables for a log-only OTLP destination. SCION_OTEL_ENDPOINT
// is shared with the hub's OTLP metrics sink, which accepts only gRPC
// (pkg/observability/hubmetrics), so a backend that takes only logs over
// OTLP/HTTP, such as Grafana Loki, needs its own endpoint. When
// SCION_OTEL_LOG_ENDPOINT is set, the log bridge reads only these variables:
// none of the shared SCION_OTEL_* headers or TLS settings, so a credential
// meant for the shared collector is never sent to the log destination.
const (
	EnvOTelLogEndpoint = "SCION_OTEL_LOG_ENDPOINT"
	EnvOTelLogProtocol = "SCION_OTEL_LOG_PROTOCOL"
	EnvOTelLogHeaders  = "SCION_OTEL_LOG_HEADERS"
	EnvOTelLogInsecure = "SCION_OTEL_LOG_INSECURE"
)

// OTLP log transport protocols accepted by NewLoggerProvider.
const (
	OTelProtocolGRPC = "grpc"
	OTelProtocolHTTP = "http"
)

// otelShutdownTimeout bounds the log provider's shutdown: the export of the
// records still buffered and the exporter's own shutdown. Both OTLP log
// exporters retry a failed export for up to a minute, so without a deadline
// an unreachable log destination would hold up the server's exit that long.
const otelShutdownTimeout = 5 * time.Second

// otlpLogsPath is the OTLP/HTTP path the exporter appends to a base
// endpoint URL, as for OTEL_EXPORTER_OTLP_ENDPOINT: "http://loki:3100/otlp"
// sends to "http://loki:3100/otlp/v1/logs".
const otlpLogsPath = "/v1/logs"

// normalizeOTelLogProtocol returns the canonical protocol name for p: empty
// and "grpc" select gRPC, "http" and "http/protobuf" select OTLP/HTTP. Any
// other value is an error.
func normalizeOTelLogProtocol(p string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case "", OTelProtocolGRPC:
		return OTelProtocolGRPC, nil
	case OTelProtocolHTTP, "http/protobuf":
		return OTelProtocolHTTP, nil
	default:
		return "", fmt.Errorf("unsupported OTLP log protocol %q: use %q or %q", p, OTelProtocolGRPC, OTelProtocolHTTP)
	}
}

// NewLoggerProvider creates an OTel LoggerProvider for the log bridge.
// Returns nil if configuration is missing or invalid.
//
// config.Protocol selects the transport: gRPC (the default) or OTLP/HTTP.
// TLS is built like the agent exporter's (otlptls.LoadClientConfig): the CA
// bundle, the client certificate and key (reloaded on each new handshake,
// so a rotated certificate is used by the next connection), and
// SkipTLSVerify. Plaintext together with any TLS option is an error.
//
// When config.ServiceName is set, the provider's resource carries it as
// service.name, with OTelServiceNamespace as service.namespace and the build
// version as service.version.
func NewLoggerProvider(ctx context.Context, config OTelConfig) (log.LoggerProvider, func(), error) {
	if config.Endpoint == "" {
		return nil, func() {}, nil
	}
	protocol, err := normalizeOTelLogProtocol(config.Protocol)
	if err != nil {
		return nil, nil, err
	}
	if config.Insecure && (config.SkipTLSVerify || config.CAFile != "" || config.CertFile != "" || config.KeyFile != "") {
		return nil, nil, fmt.Errorf("plaintext OTLP transport conflicts with TLS verification or client certificate options")
	}

	var exporter sdklog.Exporter
	if protocol == OTelProtocolHTTP {
		exporter, err = newHTTPLogExporter(ctx, config)
	} else {
		exporter, err = newGRPCLogExporter(ctx, config)
	}
	if err != nil {
		return nil, nil, err
	}

	opts := []sdklog.LoggerProviderOption{
		sdklog.WithProcessor(sdklog.NewBatchProcessor(exporter)),
	}
	if res := bridgeResource(config); res != nil {
		opts = append(opts, sdklog.WithResource(res))
	}
	provider := sdklog.NewLoggerProvider(opts...)

	cleanup := func() {
		// ctx may be cancelled by the time the server shuts down, and the
		// SDK drops the buffered records on a cancelled context, so the
		// shutdown keeps ctx's values but gets its own deadline.
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), otelShutdownTimeout)
		defer cancel()
		if err := provider.Shutdown(shutdownCtx); err != nil {
			// Log to stderr since the logger may be shutting down
			fmt.Fprintf(os.Stderr, "error shutting down log provider: %v\n", err)
		}
	}

	return provider, cleanup, nil
}

// bridgeResource returns the resource the log bridge exports with, or nil
// when config names no service (the SDK default resource then applies). It
// merges onto resource.Default so the SDK attributes stay.
func bridgeResource(config OTelConfig) *resource.Resource {
	if config.ServiceName == "" {
		return nil
	}
	ours := resource.NewSchemaless(
		attribute.String("service.name", config.ServiceName),
		attribute.String("service.namespace", OTelServiceNamespace),
		attribute.String("service.version", version.Short()),
	)
	merged, err := resource.Merge(resource.Default(), ours)
	if err != nil {
		// Only a schema URL conflict fails a merge; ours has none, so keep
		// ours alone rather than export without a service name.
		return ours
	}
	return merged
}

// tlsOptionsSet reports whether config sets any TLS verification or client
// certificate option.
func tlsOptionsSet(config OTelConfig) bool {
	return config.SkipTLSVerify || config.CAFile != "" || config.CertFile != "" || config.KeyFile != ""
}

// loadBridgeTLS builds the TLS client config from the TLS options.
func loadBridgeTLS(config OTelConfig) (*tls.Config, error) {
	tlsConfig, err := otlptls.LoadClientConfig(config.CAFile, config.CertFile, config.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("failed to load OTLP TLS config: %w", err)
	}
	tlsConfig.InsecureSkipVerify = config.SkipTLSVerify //nolint:gosec // explicit operator configuration
	return tlsConfig, nil
}

func newGRPCLogExporter(ctx context.Context, config OTelConfig) (sdklog.Exporter, error) {
	opts := []otlploggrpc.Option{otlploggrpc.WithEndpoint(config.Endpoint)}
	if config.Insecure {
		// An explicit credentials option: otlploggrpc applies its own
		// transport credentials after any dial option (default TLS), so a
		// plaintext dial option would be overridden. This also takes
		// priority over the OTEL_EXPORTER_OTLP_*CERTIFICATE variables.
		opts = append(opts, otlploggrpc.WithTLSCredentials(insecure.NewCredentials()))
	} else if tlsOptionsSet(config) {
		// With no TLS option set the exporter keeps its default TLS setup
		// (system roots, and the standard OTEL_EXPORTER_OTLP_* variables).
		tlsConfig, err := loadBridgeTLS(config)
		if err != nil {
			return nil, err
		}
		opts = append(opts, otlploggrpc.WithTLSCredentials(credentials.NewTLS(tlsConfig)))
	}
	if len(config.Headers) > 0 {
		opts = append(opts, otlploggrpc.WithHeaders(config.Headers))
	}
	exporter, err := otlploggrpc.New(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("creating OTLP log exporter: %w", err)
	}
	return exporter, nil
}

func newHTTPLogExporter(ctx context.Context, config OTelConfig) (sdklog.Exporter, error) {
	endpointURL, plaintext, err := OTLPHTTPLogsURL(config.Endpoint, config.Insecure)
	if err != nil {
		return nil, err
	}
	if plaintext && tlsOptionsSet(config) {
		return nil, fmt.Errorf("plaintext OTLP transport conflicts with TLS verification or client certificate options")
	}
	// WithEndpointURL takes the scheme into account: an http URL exports
	// in plaintext, an https URL over TLS.
	opts := []otlploghttp.Option{otlploghttp.WithEndpointURL(endpointURL)}
	if !plaintext && !tlsOptionsSet(config) {
		config = withStandardOTLPCertificates(config)
	}
	var tlsConfig *tls.Config
	if !plaintext && tlsOptionsSet(config) {
		if tlsConfig, err = loadBridgeTLS(config); err != nil {
			return nil, err
		}
	}
	// The exporter's own client follows redirects.
	opts = append(opts, otlploghttp.WithHTTPClient(NewOTLPHTTPClient(tlsConfig, otlpHTTPTimeout)))
	if len(config.Headers) > 0 {
		opts = append(opts, otlploghttp.WithHeaders(config.Headers))
	}
	exporter, err := otlploghttp.New(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("creating OTLP/HTTP log exporter: %w", err)
	}
	return exporter, nil
}

// otlpHTTPTimeout bounds one OTLP/HTTP log request of the server's log
// bridge; it is the exporter's default.
const otlpHTTPTimeout = 10 * time.Second

// withStandardOTLPCertificates sets the certificate files of config from the
// OpenTelemetry variables, the logs-specific ones first. The exporter reads
// them only for a client it makes itself.
func withStandardOTLPCertificates(config OTelConfig) OTelConfig {
	env := func(suffix string) string {
		if v := os.Getenv("OTEL_EXPORTER_OTLP_LOGS_" + suffix); v != "" {
			return v
		}
		return os.Getenv("OTEL_EXPORTER_OTLP_" + suffix)
	}
	config.CAFile = env("CERTIFICATE")
	config.CertFile = env("CLIENT_CERTIFICATE")
	config.KeyFile = env("CLIENT_KEY")
	return config
}

// NewOTLPHTTPClient returns the client for OTLP/HTTP log export, used by the
// server's log bridge and the agents' log destination. It does not follow
// redirects: on a 307 or 308, net/http would send the log batch and the
// configured headers, which may hold a credential, to another server. A nil
// tlsConfig means the system roots, with TLS 1.2 or later.
func NewOTLPHTTPClient(tlsConfig *tls.Config, timeout time.Duration) *http.Client {
	if tlsConfig == nil {
		tlsConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	// Another package may have replaced http.DefaultTransport.
	transport := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		ForceAttemptHTTP2:   true,
		MaxIdleConns:        100,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	if t, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = t.Clone()
	}
	transport.TLSClientConfig = tlsConfig
	return &http.Client{
		Transport:     transport,
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// shownEndpoint returns raw for an error message: its scheme, host and path,
// or only its scheme when a credential cannot be told apart from those.
func shownEndpoint(raw string) string {
	if u, ok := urlredact.HostAndPath(raw); ok {
		return u.String()
	}
	return urlredact.MaskWhole(raw, urlredact.Mask)
}

// OTLPHTTPLogsURL returns the full OTLP/HTTP logs URL for endpoint and
// whether it is plaintext. The server's log bridge and the agents' log
// destination (pkg/sciontool/telemetry) both use it.
//
// An endpoint with a scheme keeps it: http is plaintext, https is TLS, and
// insecure together with https is an error. An endpoint without a scheme
// ("host:port" or "host:port/path") is plaintext when insecure is set and
// TLS otherwise. The path gets /v1/logs appended unless it already ends with
// it, so both "http://loki:3100/otlp" and "http://loki:3100/otlp/v1/logs"
// export to Loki's OTLP endpoint.
func OTLPHTTPLogsURL(endpoint string, insecure bool) (string, bool, error) {
	raw := strings.TrimSpace(endpoint)
	if !strings.Contains(raw, "://") {
		scheme := "https"
		if insecure {
			scheme = "http"
		}
		raw = scheme + "://" + raw
	}
	// Errors name the endpoint only in redacted form: it may carry
	// credentials, which are refused below.
	u, err := url.Parse(raw)
	if err != nil {
		return "", false, fmt.Errorf("invalid OTLP/HTTP log endpoint: malformed URL")
	}
	shown := shownEndpoint(raw)
	if u.Hostname() == "" {
		return "", false, fmt.Errorf("invalid OTLP/HTTP log endpoint %q: no host", shown)
	}
	var plaintext bool
	switch u.Scheme {
	case "http":
		plaintext = true
	case "https":
		if insecure {
			return "", false, fmt.Errorf("plaintext OTLP transport conflicts with the https endpoint %q", shown)
		}
	default:
		return "", false, fmt.Errorf("invalid OTLP/HTTP log endpoint %q: scheme must be http or https", shown)
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", false, fmt.Errorf("invalid OTLP/HTTP log endpoint %q: credentials, query and fragment are not allowed (use headers)", shown)
	}
	path := strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(path, otlpLogsPath) {
		path += otlpLogsPath
	}
	u.Path = path
	u.RawPath = ""
	return u.String(), plaintext, nil
}

// InitOTelLogging sets up the full OTel logging pipeline.
// Returns the LoggerProvider, a cleanup function, and any error.
// If OTel logging is not configured, returns nil provider (not an error).
//
// Fields left empty in config are read from the environment. When
// SCION_OTEL_LOG_ENDPOINT is set, the destination is configured only by the
// SCION_OTEL_LOG_* variables (endpoint, protocol, headers, insecure);
// otherwise by the shared SCION_OTEL_* variables, over gRPC.
func InitOTelLogging(ctx context.Context, config OTelConfig) (log.LoggerProvider, func(), error) {
	// Check if OTel logging is enabled
	if !isOTelLogEnabled() {
		return nil, func() {}, nil
	}

	if config.Endpoint == "" {
		if logEndpoint := strings.TrimSpace(os.Getenv(EnvOTelLogEndpoint)); logEndpoint != "" {
			return NewLoggerProvider(ctx, logOnlyOTelConfig(config, logEndpoint))
		}
		config.Endpoint = os.Getenv(EnvOTelEndpoint)
	}
	if config.Endpoint == "" {
		return nil, func() {}, nil
	}

	if !config.Insecure {
		config.Insecure = util.ParseBoolEnv(EnvOTelInsecure, false)
	}
	if !config.SkipTLSVerify {
		config.SkipTLSVerify = util.ParseBoolEnv(EnvOTelSkipTLSVerify, false)
	}
	if config.CAFile == "" {
		config.CAFile = os.Getenv(EnvOTelCAFile)
	}
	if config.CertFile == "" && config.KeyFile == "" {
		config.CertFile = os.Getenv(EnvOTelCertFile)
		config.KeyFile = os.Getenv(EnvOTelKeyFile)
	}
	if config.Headers == nil {
		config.Headers = headersFromEnv(EnvOTelHeaders)
	}

	return NewLoggerProvider(ctx, config)
}

// logOnlyOTelConfig fills config for the log-only destination endpoint
// from the SCION_OTEL_LOG_* variables. Fields already set in config win.
func logOnlyOTelConfig(config OTelConfig, endpoint string) OTelConfig {
	config.Endpoint = endpoint
	if config.Protocol == "" {
		config.Protocol = os.Getenv(EnvOTelLogProtocol)
	}
	if !config.Insecure {
		config.Insecure = util.ParseBoolEnv(EnvOTelLogInsecure, false)
	}
	if config.Headers == nil {
		config.Headers = headersFromEnv(EnvOTelLogHeaders)
	}
	return config
}

// headersFromEnv parses the header list in the named variable. The logger
// is not set up yet; a bad value only drops the headers, it does not
// disable log export.
func headersFromEnv(name string) map[string]string {
	headers, err := otlptls.ParseHeaders(os.Getenv(name))
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: ignoring %s: %v\n", name, err)
	}
	return headers
}

// isOTelLogEnabled checks if OTel log bridging is enabled.
func isOTelLogEnabled() bool {
	val := os.Getenv(EnvOTelLogEnable)
	if val == "" {
		// Default to enabled if an OTel endpoint is set
		return os.Getenv(EnvOTelEndpoint) != "" || strings.TrimSpace(os.Getenv(EnvOTelLogEndpoint)) != ""
	}
	return val == "true" || val == "1" || val == "yes"
}
