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

package messagepolicy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone"
)

// Evaluator compiles, caches, invalidates, and evaluates message_policy CEL
// rules over a shared *ruleengine.Engine. It owns no cel.Env or program cache
// of its own.
type Evaluator struct {
	engine        *ruleengine.Engine
	batchObserver atomic.Pointer[func(context.Context, ruleengine.BatchReport)]
}

// SetBatchReportObserver installs an optional observer invoked after each
// scheduler round that executes one or more batched dialect calls (O-7).
// Passing nil clears the observer.
func (e *Evaluator) SetBatchReportObserver(fn func(ctx context.Context, report ruleengine.BatchReport)) {
	if e == nil {
		return
	}
	if fn == nil {
		e.batchObserver.Store(nil)
		return
	}
	e.batchObserver.Store(&fn)
}

func (e *Evaluator) notifyBatchReport(ctx context.Context, report ruleengine.BatchReport) {
	if e == nil || len(report.Entries) == 0 {
		return
	}
	if p := e.batchObserver.Load(); p != nil && *p != nil {
		(*p)(ctx, report)
	}
}

// Engine aliases Evaluator for callers referencing *messagepolicy.Engine.
type Engine = Evaluator

// New wraps a shared *ruleengine.Engine on which ConsumerName ("message_policy")
// is admitted to DialectCEL and the "message_policy_chain" CEL environment is registered.
func New(engine *ruleengine.Engine) (*Evaluator, error) {
	if engine == nil {
		return nil, errors.New("messagepolicy: nil ruleengine.Engine")
	}
	d, err := engine.DialectFor(ConsumerName, ruleengine.DialectCEL)
	if err != nil {
		return nil, fmt.Errorf("messagepolicy: engine does not support dialect %q for consumer %q: %w", ruleengine.DialectCEL, ConsumerName, err)
	}
	if cd, isCEL := d.(*ruleengine.CELDialect); isCEL {
		if _, hasEnv := cd.CELEngine(ChainEnvironmentName); !hasEnv {
			return nil, fmt.Errorf("messagepolicy: CEL dialect is missing environment %q", ChainEnvironmentName)
		}
	}
	// Register the consumer-local synthetic IO dialect for /test and admit it
	// exclusively for TestConsumerName ("message_policy_test"), never for
	// ConsumerName ("message_policy") or triggers (P4+P5 §1.5).
	if !slices.Contains(engine.Dialects(), SyntheticDialectName) {
		if err := engine.Register(&syntheticSystemOneDialect{}); err != nil {
			return nil, fmt.Errorf("messagepolicy: register synthetic dialect: %w", err)
		}
	}
	if err := engine.AllowConsumerDialects(TestConsumerName, ruleengine.GrantIO(SyntheticDialectName)); err != nil {
		return nil, fmt.Errorf("messagepolicy: grant synthetic dialect to test consumer: %w", err)
	}
	return &Evaluator{engine: engine}, nil
}

// NewSendBudget creates a 250ms aggregate per-send BudgetTracker (brief §1).
func NewSendBudget() *ruleengine.BudgetTracker {
	return ruleengine.NewBudgetTracker(DefaultSendBudget)
}

// ScopeForPolicy builds the CacheScope for a persisted message policy at revision.
func ScopeForPolicy(policyID string, revision int64) celengine.CacheScope {
	return celengine.CacheScope{
		Consumer: ConsumerName,
		ID:       policyID,
		Revision: revision,
	}
}

// CompileChainStep validates and compiles a CEL step expression against the
// message_policy_chain v2 CEL environment without populating the runtime LRU
// cache.
func (e *Evaluator) CompileChainStep(ctx context.Context, expr string) (ruleengine.Compiled, error) {
	if strings.TrimSpace(expr) == "" {
		return ruleengine.Compiled{}, errors.New("messagepolicy: step expr must not be empty")
	}
	return e.engine.Compile(ctx, ruleengine.DialectCEL, expr, ruleengine.KindFilter, ChainStepEnvironmentRef())
}

// CompileSystemOne validates and compiles a System One judgments rule JSON
// against the message_policy v1 ContentEnvironment via ruleengine.Engine.
func (e *Evaluator) CompileSystemOne(ctx context.Context, rawRule string) (ruleengine.Compiled, error) {
	if strings.TrimSpace(rawRule) == "" {
		return ruleengine.Compiled{}, errors.New("messagepolicy: system_one rule must not be empty")
	}
	return e.engine.Compile(ctx, systemone.DialectName, rawRule, KindJudgments, SystemOneEnvironmentRef())
}

func (e *Evaluator) classifySystemOneCompileError(err error) Classification {
	// When hub.system_one is turned off after a policy was authored,
	// Dialect.Compile returns UnsupportedDialectError{Reason: unknown_dialect}
	// even though the dialect is registered and admitted for message_policy.
	// Surface that as FailedError{Reason: dialect_disabled} (without
	// AdmissionError) so on_failed_reasons["dialect_disabled"] is reachable
	// on the real evaluation path while authoring stays 400 unsupported_dialect.
	var unsup *ruleengine.UnsupportedDialectError
	if errors.As(err, &unsup) &&
		unsup.Dialect == systemone.DialectName &&
		unsup.Reason == ruleengine.ReasonUnknownDialect &&
		e.engine.Supports(ConsumerName, systemone.DialectName) {
		return ClassifyError(&ruleengine.FailedError{
			Reason: systemone.ReasonDialectDisabled,
			Cause:  err,
		})
	}
	return ClassifyError(err)
}

// Invalidate removes cached compiled program bindings for policyID at or below
// revision, always populating Consumer: "message_policy" so ruleengine's
// consumer-admitted Invalidate takes effect (brief §1a, target 5).
func (e *Evaluator) Invalidate(policyID string, revision int64) {
	e.InvalidateScope(ScopeForPolicy(policyID, revision))
}

// InvalidateScope removes cached compiled program bindings for scope in the
// message_policy_chain v2 CEL environment, ensuring scope.Consumer is
// ConsumerName ("message_policy").
func (e *Evaluator) InvalidateScope(scope celengine.CacheScope) {
	scope.Consumer = ConsumerName
	e.engine.Invalidate(ruleengine.DialectCEL, ChainEnvironmentName, scope)
}

// EvalOption configures per-evaluation bounds on chain evaluation helpers.
type EvalOption func(*evalConfig)

type evalConfig struct {
	tracker     *ruleengine.BudgetTracker
	maxEvalTime time.Duration
}

// WithBudget attaches an aggregate per-send BudgetTracker (see NewSendBudget).
func WithBudget(tracker *ruleengine.BudgetTracker) EvalOption {
	return func(c *evalConfig) {
		c.tracker = tracker
	}
}

// WithMaxEvalTime lowers the single-rule evaluation timeout ceiling for this call.
func WithMaxEvalTime(d time.Duration) EvalOption {
	return func(c *evalConfig) {
		c.maxEvalTime = d
	}
}

func applyEvalOpts(opts []EvalOption) evalConfig {
	var cfg evalConfig
	for _, o := range opts {
		if o != nil {
			o(&cfg)
		}
	}
	return cfg
}
