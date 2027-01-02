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
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// explicitDispatchImage returns the image the USER explicitly chose for this
// agent — the request-level image (`--image`, or `image` in the create
// request's config), or a later explicit edit of it — and "" when the user
// never chose one. It is what a dispatch sends as the broker's top-tier
// image (opts.Image).
//
// It deliberately does NOT read AppliedConfig.Image. That field is
// dual-purpose: resolveDerivedConfig fills it from the template when the
// request set no image, and applyBrokerAgentConfig overwrites it with
// whatever image the broker resolved. Sending it as the top tier made a
// template's image unbeatable (even by an explicit profile
// harness_overrides.<hc>.image) and froze a once-resolved image across later
// dispatches (ptone/scion#1799). A template's image instead reaches the
// broker through the template itself, which the broker hydrates and resolves
// at the template tier on create and restart alike.
//
// Source of truth: CreateInputs.InlineConfig.Image, which buildAppliedConfig
// captures from the request and recordExplicitEdits updates only on a
// genuine (non-echo) edit. Agents written before CreateInputs existed fall
// back to the live InlineConfig.Image, which buildAppliedConfig set from the
// same request config.
func explicitDispatchImage(ac *store.AgentAppliedConfig) string {
	if ac == nil {
		return ""
	}
	if ac.CreateInputs != nil {
		if ac.CreateInputs.InlineConfig != nil {
			return ac.CreateInputs.InlineConfig.Image
		}
		return ""
	}
	if ac.InlineConfig != nil {
		return ac.InlineConfig.Image
	}
	return ""
}

// dispatchImageForBroker is explicitDispatchImage with imageTag (the
// dispatch's image_tag, dispatchImageTag, resolved once per dispatch) and
// the image registry for the agent's broker and profile applied
// (config.RewriteImageRef, tag first): the form every dispatch sends. The
// broker applies the same tag again (it also arrives as
// HubAgentDefaults.ImageTag); both rewrites are idempotent. With no tag
// this is exactly the image_registry rewrite (ptone/scion#6625).
func (d *HTTPAgentDispatcher) dispatchImageForBroker(agent *store.Agent, imageTag string) string {
	return d.dispatchImageForBrokerWithDigests(agent, imageTag, d.dispatchImageDigests())
}

// dispatchImageForBrokerWithDigests is dispatchImageForBroker with a
// pre-resolved deploy-time digest map (ptone/scion#6858 Phase 4) applied
// before image_tag and image_registry.
func (d *HTTPAgentDispatcher) dispatchImageForBrokerWithDigests(agent *store.Agent, imageTag string, imageDigests map[string]string) string {
	image := explicitDispatchImage(agent.AppliedConfig)
	if image == "" {
		return ""
	}
	return config.RewriteImageRefWithDigests(image, d.ImageRegistryFor(agentImageRegistryTarget(agent)), imageTag, imageDigests)
}

// dropEchoedInlineImage keeps a configure-page echo of the live image out of
// the live InlineConfig. The configure page pre-fills `image` from
// AppliedConfig.Image (the template's or the broker-resolved image), and
// applyAgentUpdate copies every key present in the request's config into
// InlineConfig (mergePresentInlineFields). Without this, one untouched Save
// would write that derived image into InlineConfig.Image, where it ranks as
// an inline image on every later start and — for an agent with no
// CreateInputs — as the explicit image explicitDispatchImage sends at the
// top tier, re-freezing the image (ptone/scion#1799). An echo is detected
// exactly as recordExplicitEdits detects it (both sides
// registry-canonicalised); on an echo, cfg keeps the image the live
// InlineConfig already had (possibly none).
func dropEchoedInlineImage(cfg *api.ScionConfig, old *store.AgentAppliedConfig, imageRegistry string) {
	if cfg == nil || old == nil || cfg.Image == "" {
		return
	}
	if config.RewriteImageRegistry(cfg.Image, imageRegistry) != config.RewriteImageRegistry(old.Image, imageRegistry) {
		return // a genuine edit
	}
	prev := ""
	if old.InlineConfig != nil {
		prev = old.InlineConfig.Image
	}
	cfg.Image = prev
}

// explicitDispatchHarnessAuth returns the harness auth method that should be
// sent as the broker's top-tier Config.HarnessAuth on create/provision/
// reprovision dispatches, or "" when the broker should auto-detect live.
//
// It deliberately does NOT read bare AppliedConfig.HarnessAuth. That field
// records whatever auth method the broker resolved, for display
// (store.ApplyBrokerAgentConfig and heartbeat backfill). Sending it back as
// Config.HarnessAuth pinned an auto-detected auth type (e.g. api-key) across
// later dispatches even after credentials changed (ptone/scion#12337).
//
// Precedence: explicit user choice (CreateInputs.HarnessAuth /
// CreateInputs.InlineConfig.AuthSelectedType, or legacy
// InlineConfig.AuthSelectedType), then no-auth sentinel ("none" when
// NoAuth && HarnessAuth=="none", or "" when NoAuth without "none"), then
// project default, then hub operational default.
func explicitDispatchHarnessAuth(ac *store.AgentAppliedConfig, projectDefault, hubDefault string) string {
	if ac == nil {
		return ""
	}
	if ac.CreateInputs != nil {
		if ac.CreateInputs.HarnessAuth != "" {
			return ac.CreateInputs.HarnessAuth
		}
		if ac.CreateInputs.InlineConfig != nil && ac.CreateInputs.InlineConfig.AuthSelectedType != "" {
			return ac.CreateInputs.InlineConfig.AuthSelectedType
		}
	} else if ac.InlineConfig != nil && ac.InlineConfig.AuthSelectedType != "" {
		return ac.InlineConfig.AuthSelectedType
	}
	if ac.NoAuth {
		if harness.IsNoAuthType(ac.HarnessAuth) {
			return harness.AuthTypeNone
		}
		return ""
	}
	if projectDefault != "" {
		return projectDefault
	}
	return hubDefault
}

// dropEchoedInlineHarnessAuth keeps a configure-page echo of the live
// (possibly broker-auto-detected) AppliedConfig.HarnessAuth out of the live
// InlineConfig.AuthSelectedType. Without this, saving an unrelated field on
// the configure page would write the echoed auth type into InlineConfig,
// pinning it on every later start/resume (ptone/scion#12337).
func dropEchoedInlineHarnessAuth(cfg *api.ScionConfig, old *store.AgentAppliedConfig) {
	if cfg == nil || old == nil || cfg.AuthSelectedType == "" {
		return
	}
	if cfg.AuthSelectedType != old.HarnessAuth {
		return // a genuine edit
	}
	prev := ""
	if old.InlineConfig != nil {
		prev = old.InlineConfig.AuthSelectedType
	}
	cfg.AuthSelectedType = prev
}
