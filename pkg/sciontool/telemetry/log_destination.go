/*
Copyright 2026 The Scion Authors.
*/

package telemetry

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"strings"
	"time"

	scionlog "github.com/GoogleCloudPlatform/scion/pkg/util/logging"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// Log destination protocols (EnvLogProtocol).
const (
	logProtocolGRPC = "grpc"
	logProtocolHTTP = "http"
)

// Bounds of an OTLP/HTTP log export.
const (
	logHTTPTimeout          = 30 * time.Second
	maxLogHTTPResponseBytes = 1 << 20
	maxLogHTTPErrorBytes    = 256
)

// logDestination is the log-only OTLP destination (EnvLogEndpoint). It takes
// the agent's logs in place of the cloud destination, over OTLP/HTTP or
// gRPC, and stamps every resource for a backend that keeps all of Scion's
// logs together, such as Grafana Loki: service.namespace and log_name mark
// the agent log apart from the server's logs, and hub names the hub, as the
// GCP exporter's hub label does.
type logDestination struct {
	stamp []*commonpb.KeyValue

	httpURL    string
	httpClient *http.Client
	headers    map[string]string

	grpcConn   *grpc.ClientConn
	grpcClient collogspb.LogsServiceClient
}

// newLogDestination builds the destination config.LogEndpoint names.
func newLogDestination(config *Config) (*logDestination, error) {
	if config.logHeadersErr != nil {
		return nil, fmt.Errorf("invalid %s: %w", EnvLogHeaders, config.logHeadersErr)
	}
	d := &logDestination{
		stamp:   logDestinationStamp(os.Getenv("SCION_HUB_NAME")),
		headers: maps.Clone(config.LogHeaders),
	}
	switch strings.ToLower(config.LogProtocol) {
	case logProtocolHTTP, "http/protobuf":
		endpoint, _, err := scionlog.OTLPHTTPLogsURL(config.LogEndpoint, config.LogInsecure)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", EnvLogEndpoint, err)
		}
		d.httpURL = endpoint
		d.httpClient = scionlog.NewOTLPHTTPClient(nil, logHTTPTimeout)
	case "", logProtocolGRPC:
		if strings.Contains(config.LogEndpoint, "://") {
			return nil, fmt.Errorf("%s: a gRPC log endpoint is host:port, without a URL scheme (set %s=http for an OTLP/HTTP URL)", EnvLogEndpoint, EnvLogProtocol)
		}
		creds := credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12})
		if config.LogInsecure {
			creds = insecure.NewCredentials()
		}
		opts := []grpc.DialOption{grpc.WithTransportCredentials(creds)}
		if len(d.headers) > 0 {
			opts = append(opts, otlpGRPCHeadersDialOption(d.headers))
		}
		conn, err := grpc.NewClient(config.LogEndpoint, opts...)
		if err != nil {
			return nil, fmt.Errorf("creating OTLP gRPC log client: %w", err)
		}
		d.grpcConn = conn
		d.grpcClient = collogspb.NewLogsServiceClient(conn)
	default:
		return nil, fmt.Errorf("unsupported %s %q: use %q or %q", EnvLogProtocol, config.LogProtocol, logProtocolGRPC, logProtocolHTTP)
	}
	return d, nil
}

// logDestinationStamp returns the resource attributes the destination sets
// on every batch.
func logDestinationStamp(hubName string) []*commonpb.KeyValue {
	stamp := []*commonpb.KeyValue{
		{Key: "service.namespace", Value: stringProtoValue(scionlog.OTelServiceNamespace)},
		{Key: scionlog.AttrLogName, Value: stringProtoValue(scionlog.AgentLogID)},
	}
	if hubName != "" {
		stamp = append(stamp, &commonpb.KeyValue{Key: scionlog.AttrHub, Value: stringProtoValue(hubName)})
	}
	return stamp
}

// lokiAttributeName returns the name Grafana Loki stores an OTLP attribute
// under: every character other than a letter, digit or underscore becomes
// an underscore, so scion.agent.id is scion_agent_id.
func lokiAttributeName(key string) string {
	return strings.Map(func(r rune) rune {
		if r == '_' || ('a' <= r && r <= 'z') || ('A' <= r && r <= 'Z') || ('0' <= r && r <= '9') {
			return r
		}
		return '_'
	}, key)
}

// reservedLogNames are the Loki names of the attributes a producer cannot
// set on the agent log: the ones the destination stamps and the identity
// the receiver policy stamps (reservedIdentityAttributes). Loki keeps
// resource, scope and record attributes in one namespace, so a record
// attribute log_name="scion-messages" or scion_agent_id would otherwise
// pass the record off as another log's or another agent's.
var reservedLogNames = func() map[string]bool {
	names := map[string]bool{
		lokiAttributeName("service.namespace"):  true,
		lokiAttributeName(scionlog.AttrLogName): true,
		lokiAttributeName(scionlog.AttrHub):     true,
	}
	for key := range reservedIdentityAttributes {
		names[lokiAttributeName(key)] = true
	}
	return names
}()

// withoutReserved returns attrs without the attributes whose Loki name is
// reserved, except the receiver policy's own identity keys when keepIdentity
// is set (on the resource, where the policy put the authoritative values).
func withoutReserved(attrs []*commonpb.KeyValue, keepIdentity bool) []*commonpb.KeyValue {
	out := attrs[:0:0]
	for _, kv := range attrs {
		if kv == nil {
			continue
		}
		if _, identity := reservedIdentityAttributes[kv.Key]; identity && keepIdentity {
			out = append(out, kv)
			continue
		}
		if reservedLogNames[lokiAttributeName(kv.Key)] {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// stampLogs returns a copy of rls with every resource stamped and the
// reserved attributes dropped from resources, scopes and records.
func (d *logDestination) stampLogs(rls []*logspb.ResourceLogs) []*logspb.ResourceLogs {
	out := make([]*logspb.ResourceLogs, 0, len(rls))
	for _, source := range rls {
		if source == nil {
			continue
		}
		rl := proto.Clone(source).(*logspb.ResourceLogs)
		if rl.Resource == nil {
			rl.Resource = &resourcepb.Resource{}
		}
		rl.Resource.Attributes = append(withoutReserved(rl.Resource.Attributes, true), cloneKeyValues(d.stamp)...)
		for _, sl := range rl.GetScopeLogs() {
			if sl.GetScope() != nil {
				sl.Scope.Attributes = withoutReserved(sl.Scope.Attributes, false)
			}
			for _, lr := range sl.GetLogRecords() {
				if lr != nil {
					lr.Attributes = withoutReserved(lr.Attributes, false)
				}
			}
		}
		out = append(out, rl)
	}
	return out
}

// export sends one batch to the destination. Its errors are gRPC status
// errors, an HTTP status mapped as the OTLP/HTTP specification maps it, so
// the pipeline's retry and auth classification apply as for the cloud
// destination; a partial success is a partialSuccessError.
func (d *logDestination) export(ctx context.Context, rls []*logspb.ResourceLogs) error {
	req := &collogspb.ExportLogsServiceRequest{ResourceLogs: d.stampLogs(rls)}
	var resp *collogspb.ExportLogsServiceResponse
	var err error
	if d.grpcClient != nil {
		resp, err = d.grpcClient.Export(ctx, req)
	} else {
		resp, err = d.exportHTTP(ctx, req)
	}
	if err != nil {
		return err
	}
	if partial := resp.GetPartialSuccess(); partial != nil && partial.GetRejectedLogRecords() != 0 {
		return &partialSuccessError{
			message:  fmt.Sprintf("OTLP log destination partial success: %d rejected records", partial.GetRejectedLogRecords()),
			rejected: partial.GetRejectedLogRecords(),
		}
	}
	return nil
}

// exportHTTP posts req to the OTLP/HTTP logs URL.
func (d *logDestination) exportHTTP(ctx context.Context, req *collogspb.ExportLogsServiceRequest) (*collogspb.ExportLogsServiceResponse, error) {
	body, err := proto.Marshal(req)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "encoding OTLP log request: %v", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, d.httpURL, bytes.NewReader(body))
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "building OTLP/HTTP log request: %v", err)
	}
	for k, v := range d.headers {
		httpReq.Header.Set(k, v)
	}
	httpReq.Header.Set("Content-Type", "application/x-protobuf")
	httpResp, err := d.httpClient.Do(httpReq)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, status.Errorf(codes.Unavailable, "OTLP/HTTP log export: %v", err)
	}
	defer func() { _ = httpResp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(httpResp.Body, maxLogHTTPResponseBytes))
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "reading OTLP/HTTP log response: %v", err)
	}
	if httpResp.StatusCode < 200 || httpResp.StatusCode > 299 {
		detail := strings.Join(strings.Fields(string(data[:min(len(data), maxLogHTTPErrorBytes)])), " ")
		return nil, status.Errorf(httpStatusCode(httpResp.StatusCode), "OTLP/HTTP log export: HTTP %d: %s", httpResp.StatusCode, detail)
	}
	resp := &collogspb.ExportLogsServiceResponse{}
	if len(data) > 0 && strings.HasPrefix(httpResp.Header.Get("Content-Type"), "application/x-protobuf") {
		if err := proto.Unmarshal(data, resp); err != nil {
			return nil, status.Errorf(codes.Internal, "decoding OTLP/HTTP log response: %v", err)
		}
	}
	return resp, nil
}

// httpStatusCode maps an OTLP/HTTP response status to the gRPC code the
// pipeline classifies: 429, 502, 503 and 504 are retryable, as the OTLP
// specification has it, as is any other 5xx; 401 and 403 are auth
// failures; other 4xx, and redirects, which are not followed, are permanent.
func httpStatusCode(code int) codes.Code {
	switch {
	case code == http.StatusUnauthorized:
		return codes.Unauthenticated
	case code == http.StatusForbidden:
		return codes.PermissionDenied
	case code == http.StatusNotFound:
		return codes.NotFound
	case code == http.StatusTooManyRequests:
		return codes.ResourceExhausted
	case code == http.StatusBadGateway, code == http.StatusServiceUnavailable, code == http.StatusGatewayTimeout:
		return codes.Unavailable
	case code >= 500:
		return codes.Internal
	default:
		return codes.InvalidArgument
	}
}

// shutdown closes the destination's connections.
func (d *logDestination) shutdown() error {
	if d == nil {
		return nil
	}
	if d.httpClient != nil {
		d.httpClient.CloseIdleConnections()
	}
	if d.grpcConn == nil {
		return nil
	}
	err := d.grpcConn.Close()
	d.grpcConn = nil
	return err
}
