/*
Copyright 2025 The Scion Authors.
*/

package logging

import (
	"context"
	"errors"
	"log/slog"

	"github.com/GoogleCloudPlatform/scion/pkg/util/cloudrunenv"
	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/otel/log"
)

// multiHandler sends logs to multiple handlers.
type multiHandler struct {
	handlers []slog.Handler
}

// newMultiHandler creates a handler that writes to all provided handlers.
func newMultiHandler(handlers ...slog.Handler) *multiHandler {
	// Filter out nil handlers
	filtered := make([]slog.Handler, 0, len(handlers))
	for _, h := range handlers {
		if h != nil {
			filtered = append(filtered, h)
		}
	}
	return &multiHandler{handlers: filtered}
}

// Enabled implements slog.Handler.
func (m *multiHandler) Enabled(ctx context.Context, level slog.Level) bool {
	for _, h := range m.handlers {
		if h.Enabled(ctx, level) {
			return true
		}
	}
	return false
}

// Handle implements slog.Handler. Every enabled child handler is invoked,
// even after an earlier child fails; the children's errors are returned
// joined (nil when all succeed). slog.Logger methods ignore this error, so
// only direct Handle callers (for example auditevent.SlogSink) observe it.
func (m *multiHandler) Handle(ctx context.Context, r slog.Record) error {
	var errs []error
	for _, h := range m.handlers {
		if h.Enabled(ctx, r.Level) {
			if err := h.Handle(ctx, r); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// WithAttrs implements slog.Handler.
func (m *multiHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	handlers := make([]slog.Handler, len(m.handlers))
	for i, h := range m.handlers {
		handlers[i] = h.WithAttrs(attrs)
	}
	return &multiHandler{handlers: handlers}
}

// WithGroup implements slog.Handler.
func (m *multiHandler) WithGroup(name string) slog.Handler {
	handlers := make([]slog.Handler, len(m.handlers))
	for i, h := range m.handlers {
		handlers[i] = h.WithGroup(name)
	}
	return &multiHandler{handlers: handlers}
}

// OTelConfig holds configuration for OTel logging integration.
type OTelConfig struct {
	// Endpoint is the OTLP endpoint for logs.
	Endpoint string
	// Protocol is the transport protocol ("grpc" or "http").
	Protocol string
	// Insecure selects plaintext transport (no TLS).
	Insecure bool
	// SkipTLSVerify keeps TLS but does not verify the endpoint certificate.
	SkipTLSVerify bool
	// CAFile is a PEM CA bundle for verifying the endpoint.
	CAFile string
	// CertFile and KeyFile are a PEM client certificate and key for mTLS.
	// Set both or neither.
	CertFile string
	KeyFile  string
	// Headers are sent with every export request.
	Headers map[string]string
	// ProjectID is the GCP project ID.
	ProjectID string
	// ServiceName is exported as the resource's service.name (for example
	// "scion-hub"), so a backend can tell the components apart; Grafana
	// Loki indexes it as the service_name label. Empty keeps the SDK
	// default resource.
	ServiceName string
}

// NewOTelHandler creates an slog handler that bridges to OTel logs, with
// error-valued attributes rendered as sanitized strings. Returns nil if lp
// is nil.
func NewOTelHandler(component string, lp log.LoggerProvider) slog.Handler {
	if lp == nil {
		return nil
	}
	return WithSanitizedErrorAttrs(otelslog.NewHandler(component, otelslog.WithLoggerProvider(lp)))
}

// newLogBridgeHandler returns the OTel bridge handler for one of the
// server's logs (ServerLogID, MessageLogID or ArtifactLogID): every record
// carries the log's name under AttrLogName and the hub name under AttrHub
// (see withHubAttr). A non-nil level drops the records below it; the server
// log leaves it nil, as the shared level filter gates its whole chain. It
// returns nil when lp is nil.
func newLogBridgeHandler(component, logName, hubName string, lp log.LoggerProvider, level slog.Leveler) slog.Handler {
	h := NewOTelHandler(component, lp)
	if h == nil {
		return nil
	}
	h = withHubAttr(h.WithAttrs([]slog.Attr{slog.String(AttrLogName, logName)}), hubName)
	if level != nil {
		h = &minLevelHandler{inner: h, level: level}
	}
	return h
}

// minLevelHandler passes on only the records at or above level, which it
// consults on every record so a level that changes at run time applies.
type minLevelHandler struct {
	inner slog.Handler
	level slog.Leveler
}

func (h *minLevelHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return level >= h.level.Level() && h.inner.Enabled(ctx, level)
}

func (h *minLevelHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Level < h.level.Level() {
		return nil
	}
	return h.inner.Handle(ctx, r)
}

func (h *minLevelHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &minLevelHandler{inner: h.inner.WithAttrs(attrs), level: h.level}
}

func (h *minLevelHandler) WithGroup(name string) slog.Handler {
	return &minLevelHandler{inner: h.inner.WithGroup(name), level: h.level}
}

// levelOrInfo returns level, or info when it is nil.
func levelOrInfo(level slog.Leveler) slog.Leveler {
	if level == nil {
		return slog.LevelInfo
	}
	return level
}

// SetupWithOTel initializes the global logger with optional OTel bridge.
// If lp is nil, falls back to standard Setup behavior.
// Extra handlers (e.g., CloudHandler) are appended to the handler chain.
func SetupWithOTel(component, hubName string, debug bool, useGCP bool, lp log.LoggerProvider, extraHandlers ...slog.Handler) {
	ApplyDebugFlag(debug)

	// Collect all handlers
	var handlers []slog.Handler

	// On Cloud Run (K_SERVICE set), stdout is automatically captured and
	// forwarded to Cloud Logging by the runtime. When a direct Cloud Logging
	// handler is also present in extraHandlers, including the stdout base
	// handler would produce duplicate entries. Skip it in that case.
	onCloudRun := cloudrunenv.IsService()
	cloudHandlerPresent := hasCloudHandler(extraHandlers)
	if !onCloudRun || !cloudHandlerPresent {
		baseHandler := createBaseHandler(component, useGCP, hubName)
		handlers = append(handlers, baseHandler)
	}

	if lp != nil {
		handlers = append(handlers, newLogBridgeHandler(component, ServerLogID, hubName, lp, nil))
	}

	handlers = append(handlers, extraHandlers...)

	var handler slog.Handler
	if len(handlers) == 1 {
		handler = handlers[0]
	} else {
		handler = newMultiHandler(handlers...)
	}

	// Gate the whole chain with the shared level state so every sink
	// honours SCION_LOG_LEVEL, including per-component levels.
	logger := slog.New(newLevelFilter(handler))
	slog.SetDefault(logger)
}

// hasCloudHandler reports whether the slice contains at least one Cloud Logging handler.
func hasCloudHandler(handlers []slog.Handler) bool {
	for _, h := range handlers {
		if isCloudHandler(h) {
			return true
		}
	}
	return false
}

// isCloudHandler reports whether h is a Cloud Logging handler.
// It unwraps circuitGatedHandler to inspect the inner handler.
func isCloudHandler(h slog.Handler) bool {
	if h == nil {
		return false
	}
	switch h.(type) {
	case *CloudHandler, *messageCloudHandler:
		return true
	}
	if cg, ok := h.(*circuitGatedHandler); ok {
		return isCloudHandler(cg.inner)
	}
	return false
}
