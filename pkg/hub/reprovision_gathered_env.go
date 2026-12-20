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
	"maps"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// reprovisionGatheredEnv carries into the start that follows a reincarnation's
// reprovision or cross-broker move provision the names of the as_needed env
// keys that its env-gather resolved (ptone/scion#7757, ptone/scion#7909). It
// holds names only, never values.
//
// A start does not resolve as_needed env (selectDeliveryEnv skips it); only a
// create, provision or reprovision gather does. A hub-dispatched agent normally
// restarts with such values (for example the Vertex AI project and location)
// because the broker restores the auth secrets a prior start staged for that
// harness-config. On a reincarnation — whether a harness switch, an in-place
// reincarnation (the broker's record may be overwritten, or the hub values
// rotated), or a cross-broker move whose target broker has no prior record —
// the start leg needs the current as_needed values the gather just resolved.
//
// With a holder, the start admits the as_needed env vars and environment
// secrets stored under those names, through the same per-item delivery
// authorization as all other launch material (selectDeliveryEnvWith,
// selectDeliverySecretsWith), and fills only keys nothing else set. The
// broker's record of that start keeps the values for later restarts, as
// after a create.
type reprovisionGatheredEnv struct {
	// keys maps each stored key name the start may admit to the key the
	// broker asked for: a canonical key maps to itself, an alternative name
	// to its canonical key (as resolveAsNeededForKeys stores values).
	keys map[string]string
}

type reprovisionGatheredEnvKey struct{}

// withReprovisionGatheredEnv returns ctx with an empty holder. The reincarnate
// worker installs it for every reincarnation and passes the same ctx to the
// provision/reprovision leg and its start.
func withReprovisionGatheredEnv(ctx context.Context) context.Context {
	return context.WithValue(ctx, reprovisionGatheredEnvKey{}, &reprovisionGatheredEnv{})
}

// withSeededReprovisionGatheredEnv returns ctx with a holder pre-populated
// from agent's persisted AppliedConfig.GatheredAsNeededKeys so a pre-stop
// env check can add newly resolved key names without hiding previously
// gathered keys from the subsequent start leg (ptone/scion#6109).
func withSeededReprovisionGatheredEnv(ctx context.Context, agent *store.Agent) context.Context {
	return context.WithValue(ctx, reprovisionGatheredEnvKey{}, &reprovisionGatheredEnv{
		keys: agentGatheredAsNeededKeys(agent),
	})
}

// mergeReprovisionGatheredKeys merges storedKey -> canonical mappings into
// ctx's reprovisionGatheredEnv holder, if one is present. Values are never kept.
func mergeReprovisionGatheredKeys(ctx context.Context, keys map[string]string) {
	h := reprovisionGatheredEnvFrom(ctx)
	if h == nil || len(keys) == 0 {
		return
	}
	if h.keys == nil {
		h.keys = make(map[string]string, len(keys))
	}
	for storedKey, canonical := range keys {
		if existing, taken := h.keys[storedKey]; taken && existing == storedKey && canonical != storedKey {
			continue
		}
		h.keys[storedKey] = canonical
	}
}

func reprovisionGatheredEnvFrom(ctx context.Context) *reprovisionGatheredEnv {
	h, _ := ctx.Value(reprovisionGatheredEnvKey{}).(*reprovisionGatheredEnv)
	return h
}

// buildGatheredEnvKeys maps each stored key name (canonical or broker-accepted
// alternative) for the resolved as_needed env keys to its canonical key name.
// Values are never kept.
func buildGatheredEnvKeys(resolved map[string]string, alternatives map[string][]string) map[string]string {
	if len(resolved) == 0 {
		return nil
	}
	keys := make(map[string]string, len(resolved))
	for canonical := range resolved {
		keys[canonical] = canonical
	}
	for canonical := range resolved {
		for _, alt := range alternatives[canonical] {
			if _, taken := keys[alt]; !taken {
				keys[alt] = canonical
			}
		}
	}
	return keys
}

// recordReprovisionGatheredEnv records in ctx's holder, if it has one, the
// names of resolved (the as_needed env a gather resolved, keyed by canonical
// key), each with the alternative names the broker accepts for it. Values are
// not kept.
func recordReprovisionGatheredEnv(ctx context.Context, resolved map[string]string, alternatives map[string][]string) {
	h := reprovisionGatheredEnvFrom(ctx)
	if h == nil || len(resolved) == 0 {
		return
	}
	h.keys = buildGatheredEnvKeys(resolved, alternatives)
}

// mergeAgentGatheredAsNeededKeys merges keys (stored key name -> canonical key
// name) into agent.AppliedConfig.GatheredAsNeededKeys so later plain resumes
// re-admit the same create-time gathered as_needed set (ptone/scion#10706).
// Canonical self-mappings take precedence over alternative mappings.
func mergeAgentGatheredAsNeededKeys(agent *store.Agent, keys map[string]string) {
	if agent == nil || len(keys) == 0 {
		return
	}
	if agent.AppliedConfig == nil {
		agent.AppliedConfig = &store.AgentAppliedConfig{}
	}
	if agent.AppliedConfig.GatheredAsNeededKeys == nil {
		agent.AppliedConfig.GatheredAsNeededKeys = make(map[string]string, len(keys))
	}
	for storedKey, canonical := range keys {
		if existing, taken := agent.AppliedConfig.GatheredAsNeededKeys[storedKey]; taken && existing == storedKey && canonical != storedKey {
			continue
		}
		agent.AppliedConfig.GatheredAsNeededKeys[storedKey] = canonical
	}
}

// setAgentGatheredAsNeededKeys replaces agent.AppliedConfig.GatheredAsNeededKeys
// with a copy of keys (or nil when empty). Used by reincarnation reprovisions
// and moves so keys admitted for a previous harness do not carry over.
func setAgentGatheredAsNeededKeys(agent *store.Agent, keys map[string]string) {
	if agent == nil {
		return
	}
	if len(keys) == 0 {
		if agent.AppliedConfig != nil {
			agent.AppliedConfig.GatheredAsNeededKeys = nil
		}
		return
	}
	if agent.AppliedConfig == nil {
		agent.AppliedConfig = &store.AgentAppliedConfig{}
	}
	agent.AppliedConfig.GatheredAsNeededKeys = maps.Clone(keys)
}

// agentGatheredAsNeededKeys returns a copy of agent's persisted gathered
// as_needed key mapping, or nil when none is recorded.
func agentGatheredAsNeededKeys(agent *store.Agent) map[string]string {
	if agent == nil || agent.AppliedConfig == nil || len(agent.AppliedConfig.GatheredAsNeededKeys) == 0 {
		return nil
	}
	return maps.Clone(agent.AppliedConfig.GatheredAsNeededKeys)
}

// gatheredEnvForStart returns the gathered as_needed key names to admit during
// buildStartEnv: a reincarnation's in-context holder takes precedence (it holds
// the freshly gathered set for the new generation), falling back to the names
// persisted on agent.AppliedConfig from create or a prior reincarnation.
func gatheredEnvForStart(ctx context.Context, agent *store.Agent) *reprovisionGatheredEnv {
	if h := reprovisionGatheredEnvFrom(ctx); h != nil {
		return h
	}
	if agent != nil && agent.AppliedConfig != nil && len(agent.AppliedConfig.GatheredAsNeededKeys) > 0 {
		return &reprovisionGatheredEnv{keys: agent.AppliedConfig.GatheredAsNeededKeys}
	}
	return nil
}

// canonicalKey returns the key the broker asked for when name is one of the
// recorded names. A nil holder admits nothing.
func (h *reprovisionGatheredEnv) canonicalKey(name string) (canonical string, ok bool) {
	if h == nil {
		return "", false
	}
	canonical, ok = h.keys[name]
	return canonical, ok
}
