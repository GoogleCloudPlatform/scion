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
	"slices"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/auditevent"
	"github.com/GoogleCloudPlatform/scion/pkg/util/asyncwrite"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

// Reserved headroom kept free on the shared async audit writer when enqueuing
// unauthenticated scim/auth_failure envelopes. Leaving 75% of the default
// 2048-slot / 2 MiB queue reserved ensures unauthenticated SCIM floods cannot
// starve authenticated audit records.
const (
	scimUnauthenticatedReserveSlots = (asyncwrite.DefaultCapacity * 3) / 4       // 1536 of 2048
	scimUnauthenticatedReserveBytes = (asyncwrite.DefaultMaxQueuedBytes * 3) / 4 // 1.5 MiB of 2 MiB
)

const (
	scimAuditDropNoSink             = "no_sink"
	scimAuditDropMissingCorrelation = "missing_correlation"
	scimAuditDropInvalidEnvelope    = "invalid_envelope"
)

var defaultSCIMAuditDropWarner = newAuditDropWarner()

// wireSCIMAuditEnvelopes installs the SlogSink over the shared async audit
// writer's handler for SCIM family audit events, plus a reserved-headroom
// SlogSink (ah.WithReserve(1536, 1.5 MiB)) for unauthenticated scim/auth_failure
// events. Mirrors wireBrokerAuditEnvelopes.
func (s *Server) wireSCIMAuditEnvelopes() error {
	logger, ok := s.auditLogger.(*LogAuditLogger)
	if !ok || logger == nil || s.auditWriterHandler == nil {
		return nil
	}
	sink, err := auditevent.NewSlogSink(slog.New(s.auditWriterHandler))
	if err != nil {
		return err
	}
	logger.setSCIMEnvelopeSink(sink)
	if ah, ok := s.auditWriterHandler.(*logging.AsyncHandler); ok {
		unauthHandler := ah.WithReserve(scimUnauthenticatedReserveSlots, scimUnauthenticatedReserveBytes)
		unauthSink, err := auditevent.NewSlogSink(slog.New(unauthHandler))
		if err != nil {
			return err
		}
		logger.setSCIMUnauthenticatedEnvelopeSink(unauthSink)
	}
	return nil
}

// setSCIMEnvelopeSink installs the sink for authenticated SCIM events.
func (l *LogAuditLogger) setSCIMEnvelopeSink(sink auditevent.Sink) {
	l.scimEnvelopes = sink
}

// setSCIMUnauthenticatedEnvelopeSink installs the reserved-headroom sink for
// unauthenticated scim/auth_failure events.
func (l *LogAuditLogger) setSCIMUnauthenticatedEnvelopeSink(sink auditevent.Sink) {
	l.scimUnauthenticatedEnvelopes = sink
}

// emitSCIMAuditEvent builds and emits a scim family audit envelope through the
// server's LogAuditLogger when present. Request ID and validated credential
// attribution are populated from ctx when not already provided on input.
func (s *Server) emitSCIMAuditEvent(ctx context.Context, input auditevent.SCIMEventInput) {
	logger, ok := s.auditLogger.(*LogAuditLogger)
	if !ok || logger == nil {
		return
	}
	_ = logger.emitSCIMEnvelope(ctx, input)
}

func (l *LogAuditLogger) emitSCIMEnvelope(ctx context.Context, input auditevent.SCIMEventInput) error {
	if ctx == nil {
		ctx = context.Background()
	}
	sink := l.scimEnvelopes
	if input.Action == auditevent.SCIMActionAuthFailure && l.scimUnauthenticatedEnvelopes != nil {
		sink = l.scimUnauthenticatedEnvelopes
	}
	if sink == nil {
		l.warnSCIMAuditDrop(ctx, input.Action, scimAuditDropNoSink, input.FailureCode)
		return nil
	}
	if input.RequestID == "" {
		input.RequestID = logging.RequestIDFromContext(ctx)
	}
	if input.Credential == nil && !input.CredentialUnrepresentable {
		input.Credential, input.CredentialUnrepresentable = brokerEnvelopeCredential(ctx)
	}
	envelope, err := auditevent.BuildSCIMEvent(ctx, input)
	if err != nil {
		reason := scimAuditDropInvalidEnvelope
		var verr *auditevent.ValidationError
		if errors.As(err, &verr) && verr.Field == "operation_context" {
			reason = scimAuditDropMissingCorrelation
		}
		l.warnSCIMAuditDrop(ctx, input.Action, reason, input.FailureCode)
		return nil
	}
	return sink.Emit(ctx, envelope)
}

func (l *LogAuditLogger) warnSCIMAuditDrop(ctx context.Context, action auditevent.SCIMAction, reason string, code auditevent.SCIMFailureCode) {
	warner := l.scimDropWarn
	if warner == nil {
		warner = defaultSCIMAuditDropWarner
	}
	if !warner.allow(string(action) + "/" + reason) {
		return
	}
	attrs := []slog.Attr{
		slog.String("action", string(action)),
		slog.String("reason", reason),
	}
	if slices.Contains(auditevent.SCIMFailureCodes(), code) {
		attrs = append(attrs, slog.String("failure_code", string(code)))
	}
	l.logger().LogAttrs(ctx, slog.LevelWarn, "SCIM audit event dropped", attrs...)
}
