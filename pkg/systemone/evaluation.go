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

package systemone

import (
	"context"
	"maps"
	"slices"

	"github.com/GoogleCloudPlatform/scion/pkg/systemone/metrics"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/runtime"
)

// DialectName is the ruleengine dialect identifier ("system_one").
const DialectName = runtime.DialectName

// Class aliases runtime.Class ("success" | "uncertain" | "failed").
type Class = runtime.Class

const (
	ClassSuccess   = runtime.ClassSuccess
	ClassUncertain = runtime.ClassUncertain
	ClassFailed    = runtime.ClassFailed
)

// Root provenance, input, and error type aliases re-exported from runtime so
// consumers and the ruleengine dialect (P1b/P1-reg) share one canonical type
// without circular imports (runtime-design §§4.1, 5, 6.3, 8.1; P1 brief §5).
type (
	Evaluation          = runtime.Evaluation
	EvaluationError     = runtime.EvaluationError
	AuthProvenance      = runtime.AuthProvenance
	SecretRefProvenance = runtime.SecretRefProvenance
	RuleRef             = runtime.RuleRef
	AnswerRecord        = runtime.AnswerRecord
	ThresholdCheck      = runtime.ThresholdCheck
	Attempt             = runtime.Attempt
	FieldFingerprint    = runtime.FieldFingerprint
	InputFingerprint    = runtime.InputFingerprint
	Input               = runtime.Input
	Decision            = runtime.Decision
)

// Request wraps a System One Input with consumer-authorized evaluation context
// for ruleengine.Input.Payload (t2-p2-trigger-binding-amendment §2.2, I3).
//
// Consumers evaluating rules through the ruleengine.Dialect pass Request in
// ruleengine.Input.Payload so the dialect forwards ProjectID, RuleID,
// Revision, and optional ElementIndex into runtime.EvalOptions and evaluation
// provenance. Dialect evaluations always enforce RequireProject: true (so a
// bare Input fails closed); Hub admin probes call Runtime.Evaluate directly.
//
// Security contract: ProjectID MUST come from the consumer's authorized
// context (for example a Hub-owned trigger or message-policy record), never
// from untrusted caller input. The runtime trusts the ProjectID supplied here
// when resolving project-scoped named secrets and recording provenance.
type Request struct {
	Input Input
	// ProjectID is the consumer-authorized project ID for this evaluation.
	// Must come from the consumer's authorized context, never caller input.
	ProjectID string
	// RuleID identifies the consumer rule (for example a trigger or policy ID).
	RuleID string
	// Revision is the consumer rule's revision (for example authorization_revision).
	Revision int64
	// ElementIndex optionally records the 0-based element position inside an
	// ordered mixed-rule list for provenance only (never part of cache keys).
	ElementIndex *int
}

// ProbeInput constructs a single-field Input for the built-in P1 synthetic
// probe environment ("probe.text").
func ProbeInput(text string) Input {
	return runtime.ProbeInput(text)
}

// WithProjectID attaches a consumer-authorized project ID to ctx so authoring
// (Compile) and runtime calls can enforce per-project instance allowlists
// (t2-p2-trigger-binding-amendment D1) and project-scoped secret resolution.
func WithProjectID(ctx context.Context, projectID string) context.Context {
	return runtime.WithEvalProjectID(ctx, projectID)
}

// ProjectIDFromContext returns the validated project ID attached by
// WithProjectID or runtime.WithEvalProjectID, or "" when unset.
func ProjectIDFromContext(ctx context.Context) string {
	return runtime.EvalProjectIDFromContext(ctx)
}

// WithHubScopedCredentialsOnly marks ctx so the System One runtime refuses any
// instance whose credential resolution can consult a project-scoped secret,
// failing closed with no_eligible_instance before credential resolution.
func WithHubScopedCredentialsOnly(ctx context.Context) context.Context {
	return runtime.WithHubScopedCredentialsOnly(ctx)
}

// HubScopedCredentialsOnlyFromContext reports whether ctx requires
// hub-scoped-only credentials via WithHubScopedCredentialsOnly.
func HubScopedCredentialsOnlyFromContext(ctx context.Context) bool {
	return runtime.HubScopedCredentialsOnlyFromContext(ctx)
}

// EvaluationFrom extracts the *Evaluation provenance record from err via
// errors.As, traversing any outer error wrapping (runtime-design §5, P1 brief §5).
func EvaluationFrom(err error) (*Evaluation, bool) {
	return runtime.EvaluationFrom(err)
}

// PortableMetricDecl aliases metrics.PortableMetricDecl so consumers like
// pkg/messagepolicy can read the authoritative portable metric table via
// pkg/systemone without adding extra subpackage imports.
type PortableMetricDecl = metrics.PortableMetricDecl

// PortableMetricDecls returns the authoritative list of Scion-computed portable
// metrics (delegates to metrics.PortableMetricDecls).
func PortableMetricDecls() []PortableMetricDecl {
	return metrics.PortableMetricDecls()
}

// LookupPortableMetricDecl looks up a portable metric declaration by name
// (delegates to metrics.LookupPortableMetricDecl).
func LookupPortableMetricDecl(name string) (PortableMetricDecl, bool) {
	return metrics.LookupPortableMetricDecl(name)
}

// RetryableLater reports whether a consumer-level deferred retry (such as a
// durable trigger queue retry with backoff) may recover from reason
// (runtime-design §6.3).
func RetryableLater(reason provider.FailReason) bool {
	return reason.RetryableLater()
}

// CloneEvaluation returns an alias-free deep copy of src, preserving all fields
// including EvalID, Rule, Usage, Auth, Answers, Uncertainty, Notes, Attempts,
// and Input.Fields. Returns nil when src is nil.
func CloneEvaluation(src *Evaluation) *Evaluation {
	if src == nil {
		return nil
	}
	cp := *src
	if src.Rule.ElementIndex != nil {
		idx := *src.Rule.ElementIndex
		cp.Rule.ElementIndex = &idx
	}
	if src.Usage != nil {
		u := *src.Usage
		cp.Usage = &u
	}
	if src.Auth != nil {
		authCp := *src.Auth
		if src.Auth.SecretRef != nil {
			sr := *src.Auth.SecretRef
			authCp.SecretRef = &sr
		}
		if src.Auth.Scopes != nil {
			authCp.Scopes = slices.Clone(src.Auth.Scopes)
		}
		cp.Auth = &authCp
	}
	if src.Answers != nil {
		cp.Answers = make(map[string]AnswerRecord, len(src.Answers))
		for k, ans := range src.Answers {
			ansCp := ans
			if ans.Bool != nil {
				v := *ans.Bool
				ansCp.Bool = &v
			}
			if ans.Choice != nil {
				v := *ans.Choice
				ansCp.Choice = &v
			}
			if ans.Level != nil {
				v := *ans.Level
				ansCp.Level = &v
			}
			if ans.ExpectedIndex != nil {
				v := *ans.ExpectedIndex
				ansCp.ExpectedIndex = &v
			}
			if ans.Distribution != nil {
				ansCp.Distribution = make(map[string]float64, len(ans.Distribution))
				maps.Copy(ansCp.Distribution, ans.Distribution)
			}
			if ans.Metrics != nil {
				ansCp.Metrics = maps.Clone(ans.Metrics)
			}
			if ans.NativeMetrics != nil {
				ansCp.NativeMetrics = maps.Clone(ans.NativeMetrics)
			}
			if ans.Notes != nil {
				ansCp.Notes = slices.Clone(ans.Notes)
			}
			cp.Answers[k] = ansCp
		}
	}
	if src.Uncertainty != nil {
		cp.Uncertainty = slices.Clone(src.Uncertainty)
	}
	if src.Notes != nil {
		cp.Notes = slices.Clone(src.Notes)
	}
	if src.Attempts != nil {
		cp.Attempts = slices.Clone(src.Attempts)
	}
	if src.Input.Fields != nil {
		cp.Input.Fields = slices.Clone(src.Input.Fields)
	}
	return &cp
}
