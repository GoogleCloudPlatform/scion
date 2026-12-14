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

package hub

import (
	"context"
	"errors"
	"log/slog"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// OTelConduitBrokerRPCMetrics counts routed broker request events:
//   - scion.hub.conduit.broker_rpc_fallback (attributes reason:
//     registry_unavailable or broker_unreadable, and operation)
//   - scion.hub.conduit.broker_rpc_draining_stale_route (attributes outcome:
//     reroute, fallback, or no_eligible_draining, and operation)
//   - scion.hub.conduit.broker_rpc_path (attributes path: conduit_routed,
//     legacy_control_channel, direct_http, or unavailable, operation, and
//     fallback_reason when path is not conduit_routed)
type OTelConduitBrokerRPCMetrics struct {
	total              metric.Int64Counter
	drainingStaleRoute metric.Int64Counter
	rpcPath            metric.Int64Counter
}

// NewOTelConduitBrokerRPCMetrics creates the counters.
func NewOTelConduitBrokerRPCMetrics(mp metric.MeterProvider) (*OTelConduitBrokerRPCMetrics, error) {
	if mp == nil {
		return nil, errors.New("otel conduit broker rpc metrics: nil MeterProvider")
	}
	meter := mp.Meter(instrumentationScope)
	c, err := meter.Int64Counter("scion.hub.conduit.broker_rpc_fallback",
		metric.WithUnit("{request}"))
	if err != nil {
		return nil, err
	}
	d, err := meter.Int64Counter("scion.hub.conduit.broker_rpc_draining_stale_route",
		metric.WithUnit("{request}"))
	if err != nil {
		return nil, err
	}
	p, err := meter.Int64Counter("scion.hub.conduit.broker_rpc_path",
		metric.WithUnit("{request}"))
	if err != nil {
		return nil, err
	}
	return &OTelConduitBrokerRPCMetrics{total: c, drainingStaleRoute: d, rpcPath: p}, nil
}

// RecordBrokerRPCFallback counts one fallback.
func (m *OTelConduitBrokerRPCMetrics) RecordBrokerRPCFallback(reason, operation string) {
	m.total.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("reason", reason), attribute.String("operation", operation)))
}

// RecordBrokerRPCDrainingStaleRoute counts one broker RPC attempt that
// resolved to a draining session (outcome: "reroute", "fallback", or
// "no_eligible_draining").
func (m *OTelConduitBrokerRPCMetrics) RecordBrokerRPCDrainingStaleRoute(outcome, operation string) {
	m.drainingStaleRoute.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("outcome", outcome), attribute.String("operation", operation)))
}

// RecordBrokerRPCPath counts one transient broker RPC by the path that served
// it ("conduit_routed", "legacy_control_channel", "direct_http", or
// "unavailable") and, when not conduit_routed, the reason Conduit did not
// serve it.
func (m *OTelConduitBrokerRPCMetrics) RecordBrokerRPCPath(path, operation, fallbackReason string) {
	attrs := []attribute.KeyValue{
		attribute.String("path", path),
		attribute.String("operation", operation),
	}
	if fallbackReason != "" {
		attrs = append(attrs, attribute.String("fallback_reason", fallbackReason))
	}
	m.rpcPath.Add(context.Background(), 1, metric.WithAttributes(attrs...))
}

// SetConduitBrokerRPCMetrics wires the broker RPC counters. Until it is set,
// events are logged but not counted.
func (s *Server) SetConduitBrokerRPCMetrics(m *OTelConduitBrokerRPCMetrics) {
	s.conduitBrokerRPCMetrics.Store(m)
}

// recordBrokerRPCFallback logs and counts a routed broker request that used
// the fallback because of a hub-side fault.
func (s *Server) recordBrokerRPCFallback(brokerID, op, reason string, err error) {
	slog.Warn("Conduit broker request used the fallback path: hub-side fault",
		"broker_id", brokerID, "operation", op, "reason", reason, "error", err)
	if m := s.conduitBrokerRPCMetrics.Load(); m != nil {
		m.RecordBrokerRPCFallback(reason, op)
	}
}

// recordBrokerRPCDrainingStaleRoute logs at Info and counts a routed broker
// RPC attempt that hit a draining session and was re-routed or fell back.
func (s *Server) recordBrokerRPCDrainingStaleRoute(brokerID, sessionID, relayID, op, outcome string) {
	recordBrokerRPCDrainingStaleRouteEvent(s.conduitBrokerRPCMetrics.Load(), brokerID, sessionID, relayID, op, outcome, true)
}

// recordBrokerRPCDrainingStaleRouteEvent logs at Info (when logInfo is true)
// and increments the draining_stale_route counter.
func recordBrokerRPCDrainingStaleRouteEvent(m *OTelConduitBrokerRPCMetrics, brokerID, sessionID, relayID, op, outcome string, logInfo bool) {
	if logInfo {
		slog.Info("Conduit broker RPC resolved to draining session",
			"broker_id", brokerID,
			"session_id", sessionID,
			"relay_id", relayID,
			"operation", op,
			"outcome", outcome,
		)
	}
	if m != nil {
		m.RecordBrokerRPCDrainingStaleRoute(outcome, op)
	}
}

// recordBrokerRPCPath logs per-RPC path attribution at Info and increments
// the scion.hub.conduit.broker_rpc_path counter when metrics are wired.
func recordBrokerRPCPath(m *OTelConduitBrokerRPCMetrics, brokerID, op, path, sessionID, relayID string, local bool, fallbackReason string) {
	if path == brokerRPCPathConduitRouted {
		slog.Info("Conduit broker RPC path",
			"path", path,
			"broker_id", brokerID,
			"operation", op,
			"session_id", sessionID,
			"relay_id", relayID,
			"local", local,
		)
	} else {
		slog.Info("Conduit broker RPC path",
			"path", path,
			"broker_id", brokerID,
			"operation", op,
			"fallback_reason", fallbackReason,
		)
	}
	if m != nil {
		m.RecordBrokerRPCPath(path, op, fallbackReason)
	}
}
