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

package replyrender

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// FakeGenerator is a deterministic, offline TextGenerator for unit tests and
// synthetic proof harnesses.
type FakeGenerator struct {
	Provider string
	Model    string
	Delay    time.Duration
	Pricing  ModelPricing

	// Handler optionally overrides fixed Response/Usage/Err per call.
	Handler func(ctx context.Context, systemInstruction, userPayload string, maxOutputTokens int) (string, Usage, error)

	Response string
	Usage    Usage
	Err      error

	calls atomic.Int64

	mu              sync.Mutex
	lastSystem      string
	lastUserPayload string
	lastMaxTokens   int
}

func (f *FakeGenerator) ProviderName() string {
	if f.Provider != "" {
		return f.Provider
	}
	return "fake"
}

func (f *FakeGenerator) ModelName() string {
	if f.Model != "" {
		return f.Model
	}
	return "fake-text-model"
}

func (f *FakeGenerator) Calls() int64 {
	return f.calls.Load()
}

func (f *FakeGenerator) LastRequest() (system, userPayload string, maxTokens int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastSystem, f.lastUserPayload, f.lastMaxTokens
}

func (f *FakeGenerator) Generate(ctx context.Context, systemInstruction, userPayload string, maxOutputTokens int) (string, Usage, error) {
	f.calls.Add(1)
	f.mu.Lock()
	f.lastSystem = systemInstruction
	f.lastUserPayload = userPayload
	f.lastMaxTokens = maxOutputTokens
	f.mu.Unlock()

	if f.Delay > 0 {
		timer := time.NewTimer(f.Delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", Usage{Provider: f.ProviderName(), Model: f.ModelName()}, ctx.Err()
		case <-timer.C:
		}
	}

	if f.Handler != nil {
		return f.Handler(ctx, systemInstruction, userPayload, maxOutputTokens)
	}
	usage := f.Usage
	if usage.Provider == "" {
		usage.Provider = f.ProviderName()
	}
	if usage.Model == "" {
		usage.Model = f.ModelName()
	}
	if usage.TotalTokens == 0 && (usage.PromptTokens > 0 || usage.OutputTokens > 0) {
		usage.TotalTokens = usage.PromptTokens + usage.OutputTokens
	}
	if usage.EstimatedCostMicroUSD == 0 && (usage.PromptTokens > 0 || usage.OutputTokens > 0) {
		usage.EstimatedCostMicroUSD = EstimateCostMicroUSD(usage.PromptTokens, usage.OutputTokens, f.Pricing)
	}
	return f.Response, usage, f.Err
}
