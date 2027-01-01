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
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apiratelimit"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/notifsecrets"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

// startupLayer1Values holds the startup (bootstrap) values of the Layer-1
// settings whose saved value can be cleared. ApplySnapshot returns to these
// values when a snapshot leaves the setting unset, so clearing a saved key
// reverts the running hub to what it would use after a restart rather than
// keeping the last saved value (ptone/scion#3904).
//
// New records them from ServerConfig before any snapshot is applied. A
// Server built without New (tests) has zero startup values.
type startupLayer1Values struct {
	SoftDeleteRetention    time.Duration
	SoftDeleteRetainFiles  bool
	TelemetryDefault       *bool
	AutoExposePortsDefault *bool
	TelemetryConfig        *api.TelemetryConfig
	// TelemetryProjectID is the startup metrics dashboard GCP project ID
	// (from settings.yaml or the scion-telemetry-gcp-credentials secret).
	TelemetryProjectID string
	// GitHubApp holds the non-secret GitHub App fields only. The private
	// key and webhook secret are never part of a snapshot.
	GitHubApp githubAppPublicConfig
	// AuthorizedDomains is the sign-in domain list from settings.yaml and
	// SCION_SERVER_* (ptone/scion#6000).
	AuthorizedDomains []string
	// Branding is the Hub-wide UI branding from startup config.
	Branding *config.BrandingConfig
	// Uploads holds the web upload limits from startup config.
	Uploads config.HubUploadsConfig
	// APIRateLimits holds the HTTP API rate limits from startup config.
	APIRateLimits config.HubAPIRateLimitsConfig
}

// githubAppPublicConfig is the part of GitHubAppServerConfig that the
// github_app settings section owns.
type githubAppPublicConfig struct {
	AppID                 int64
	APIBaseURL            string
	WebhooksEnabled       bool
	InstallationURL       string
	PrivateKeyPath        string
	AppSlug               string
	CommandMentionAliases []string
	ExtraReposPolicy      string
}

func (a githubAppPublicConfig) equal(b githubAppPublicConfig) bool {
	return a.AppID == b.AppID &&
		a.APIBaseURL == b.APIBaseURL &&
		a.WebhooksEnabled == b.WebhooksEnabled &&
		a.InstallationURL == b.InstallationURL &&
		a.PrivateKeyPath == b.PrivateKeyPath &&
		a.AppSlug == b.AppSlug &&
		slices.Equal(a.CommandMentionAliases, b.CommandMentionAliases) &&
		a.ExtraReposPolicy == b.ExtraReposPolicy
}

func githubAppPublicFrom(c GitHubAppServerConfig) githubAppPublicConfig {
	return githubAppPublicConfig{
		AppID:                 c.AppID,
		APIBaseURL:            c.APIBaseURL,
		WebhooksEnabled:       c.WebhooksEnabled,
		InstallationURL:       c.InstallationURL,
		PrivateKeyPath:        c.PrivateKeyPath,
		AppSlug:               c.AppSlug,
		CommandMentionAliases: slices.Clone(c.CommandMentionAliases),
		ExtraReposPolicy:      c.ExtraReposPolicy,
	}
}

// setGitHubAppPublicLocked writes the non-secret GitHub App fields into
// s.config. It reports whether anything changed. Callers hold s.mu.
func (s *Server) setGitHubAppPublicLocked(g githubAppPublicConfig) bool {
	prev := githubAppPublicFrom(s.config.GitHubAppConfig)
	if prev.equal(g) {
		return false
	}
	s.config.GitHubAppConfig.AppID = g.AppID
	s.config.GitHubAppConfig.APIBaseURL = g.APIBaseURL
	s.config.GitHubAppConfig.WebhooksEnabled = g.WebhooksEnabled
	s.config.GitHubAppConfig.InstallationURL = g.InstallationURL
	s.config.GitHubAppConfig.PrivateKeyPath = g.PrivateKeyPath
	s.config.GitHubAppConfig.AppSlug = g.AppSlug
	s.config.GitHubAppConfig.CommandMentionAliases = slices.Clone(g.CommandMentionAliases)
	s.config.GitHubAppConfig.ExtraReposPolicy = g.ExtraReposPolicy
	if prev.AppID != g.AppID || prev.APIBaseURL != g.APIBaseURL || prev.PrivateKeyPath != g.PrivateKeyPath {
		s.githubAppIdentity.reset()
	}
	return true
}

// recordStartupLayer1Values captures the startup values ApplySnapshot
// reverts to. Called once by New, before any snapshot is applied.
func (s *Server) recordStartupLayer1Values() {
	s.startupLayer1 = startupLayer1Values{
		SoftDeleteRetention:    s.config.SoftDeleteRetention,
		SoftDeleteRetainFiles:  s.config.SoftDeleteRetainFiles,
		TelemetryDefault:       copyBoolPtr(s.config.TelemetryDefault),
		AutoExposePortsDefault: copyBoolPtr(s.config.AutoExposePortsDefault),
		TelemetryConfig:        s.config.TelemetryConfig,
		TelemetryProjectID:     s.config.TelemetryProjectID,
		GitHubApp:              githubAppPublicFrom(s.config.GitHubAppConfig),
		AuthorizedDomains:      slices.Clone(s.config.AuthorizedDomains),
		Branding:               s.config.Branding.Clone(),
		Uploads:                s.config.Uploads,
		APIRateLimits:          s.config.APIRateLimits,
	}
}

func apiRateLimitConfigFrom(c config.HubAPIRateLimitsConfig) apiratelimit.Config {
	return apiratelimit.Config{
		HubRequestsPerMinute:            c.HubRequestsPerMinute,
		HubBurst:                        c.HubBurst,
		DefaultProjectRequestsPerMinute: c.DefaultProjectRequestsPerMinute,
		DefaultProjectBurst:             c.DefaultProjectBurst,
		MaxProjectRequestsPerMinute:     c.MaxProjectRequestsPerMinute,
	}
}

func projectAPIRateConfigFromAnnotations(annotations map[string]string) apiratelimit.ProjectRateConfig {
	var out apiratelimit.ProjectRateConfig
	if len(annotations) == 0 {
		return out
	}
	if rpm := countLimitAnnotation(annotations, projectSettingAPIRateLimitRequestsPerMinute); rpm != nil {
		out.HasRPM = true
		out.RPM = *rpm
	}
	if burst := countLimitAnnotation(annotations, projectSettingAPIRateLimitBurst); burst != nil {
		out.HasBurst = true
		out.Burst = *burst
	}
	return out
}

func newProjectAPIRateConfigLoader(st store.Store) apiratelimit.ProjectConfigLoader {
	if st == nil {
		return nil
	}
	return func(ctx context.Context, projectID string) (apiratelimit.ProjectRateConfig, error) {
		proj, err := st.GetProject(ctx, projectID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				proj, err = st.GetProjectBySlug(ctx, projectID)
				if err != nil {
					if errors.Is(err, store.ErrNotFound) {
						return apiratelimit.ProjectRateConfig{}, nil
					}
					return apiratelimit.ProjectRateConfig{}, err
				}
			} else {
				return apiratelimit.ProjectRateConfig{}, err
			}
		}
		if proj == nil {
			return apiratelimit.ProjectRateConfig{}, nil
		}
		cfg := projectAPIRateConfigFromAnnotations(proj.Annotations)
		cfg.CanonicalID = proj.ID
		return cfg, nil
	}
}

// isAPIRateLimitPlatformAdmin reports whether ctx holds an unscoped local
// platform admin (using real stored admin status so an admin in view-as-member
// cannot lock themselves out of /api/v1/admin/* rate-limit recovery).
func isAPIRateLimitPlatformAdmin(ctx context.Context) bool {
	user := GetUserIdentityFromContext(ctx)
	if isNilIdentity(user) {
		return false
	}
	return IsUnscopedLocalPlatformAdmin(unclampedUserForMaintenance(user))
}

// ResolvedUploads returns the current effective web upload limits (from live
// Layer-1 operational settings section "uploads", falling back to startup
// config). Safe for concurrent request handlers.
func (s *Server) ResolvedUploads() config.HubUploadsConfig {
	s.mu.RLock()
	u := s.config.Uploads
	s.mu.RUnlock()
	return u
}

// telemetryGCPProjectFromAPI returns the explicit telemetry.cloud.gcp_project_id
// value from cfg, trimmed of surrounding whitespace, or "" if unset.
func telemetryGCPProjectFromAPI(cfg *api.TelemetryConfig) string {
	if cfg == nil || cfg.Cloud == nil || cfg.Cloud.GCPProjectID == nil {
		return ""
	}
	return strings.TrimSpace(*cfg.Cloud.GCPProjectID)
}

// effectiveMetricsProjectLocked returns the GCP project ID the metrics
// dashboard should query for telemetryConfig, following the priority chain:
//  1. Explicit telemetry.cloud.gcp_project_id in telemetryConfig
//  2. Startup TelemetryProjectID (settings.yaml or SA credentials secret)
//  3. Hub GCPProjectID fallback
//
// Callers hold s.mu (or run during single-goroutine Server init).
func (s *Server) effectiveMetricsProjectLocked(telemetryConfig *api.TelemetryConfig) string {
	if pid := telemetryGCPProjectFromAPI(telemetryConfig); pid != "" {
		return pid
	}
	if pid := strings.TrimSpace(s.startupLayer1.TelemetryProjectID); pid != "" {
		return pid
	}
	return strings.TrimSpace(s.config.GCPProjectID)
}

// ResolvedBranding returns the running Hub's validated UI branding snapshot.
// Never returns nil; an uninitialized Server returns DefaultResolvedBranding().
func (s *Server) ResolvedBranding() *config.ResolvedBranding {
	if s != nil {
		if r := s.resolvedBranding.Load(); r != nil {
			return r
		}
	}
	return config.DefaultResolvedBranding()
}

// packageHarnessIconDefault holds a validated package-supplied default badge
// logo derived from an active global harness_configs row.
type packageHarnessIconDefault struct {
	DataURI    string
	ServingURL string
	ConfigID   string
	ConfigName string
	ConfigSlug string
	LogoPath   string
}

const packageHarnessIconRefreshInterval = 30 * time.Second

// isBuiltinHarnessKey reports whether key is a built-in harness identifier
// whose hub-wide badge cannot be hijacked by a non-canonical global config
// variant (slug != key).
func isBuiltinHarnessKey(key string) bool {
	return harness.Vendor(key) != "" || key == "generic" || key == "shell"
}

// packageHarnessIconURIMapLocked builds the key -> data URI map from
// s.packageHarnessIcons. Callers hold s.mu.
func packageHarnessIconURIMapLocked(s *Server) map[string]string {
	if len(s.packageHarnessIcons) == 0 {
		return nil
	}
	out := make(map[string]string, len(s.packageHarnessIcons))
	for k, v := range s.packageHarnessIcons {
		out[k] = v.DataURI
	}
	return out
}

// refreshPackageHarnessIcons reloads active global harness configs from the
// store, computes the deterministic package-supplied badge defaults, and
// re-resolves s.resolvedBranding if anything changed.
func refreshPackageHarnessIcons(s *Server, ctx context.Context) {
	if s == nil || s.store == nil {
		return
	}
	res, err := s.store.ListHarnessConfigs(ctx, store.HarnessConfigFilter{
		Scope:  store.HarnessConfigScopeGlobal,
		Status: store.HarnessConfigStatusActive,
	}, store.ListOptions{Limit: 1000})
	if err != nil {
		logging.Subsystem("hub.settings").Warn("failed to refresh package harness badge defaults", "error", err)
		return
	}

	byKey := make(map[string][]store.HarnessConfig)
	for _, hc := range res.Items {
		if hc.BadgeLogoDataURI == "" {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(hc.Harness))
		if !config.IsValidBrandHarnessKey(key) {
			continue
		}
		if isBuiltinHarnessKey(key) && hc.Slug != key {
			continue
		}
		byKey[key] = append(byKey[key], hc)
	}

	next := make(map[string]packageHarnessIconDefault, len(byKey))
	for key, candidates := range byKey {
		sort.Slice(candidates, func(i, j int) bool {
			iCanon := candidates[i].Slug == key
			jCanon := candidates[j].Slug == key
			if iCanon != jCanon {
				return iCanon
			}
			if candidates[i].Slug != candidates[j].Slug {
				return candidates[i].Slug < candidates[j].Slug
			}
			return candidates[i].ID < candidates[j].ID
		})
		if len(candidates) > 1 {
			slugs := make([]string, len(candidates))
			ids := make([]string, len(candidates))
			for i, c := range candidates {
				slugs[i] = c.Slug
				ids[i] = c.ID
			}
			logging.Subsystem("hub.settings").Warn("multiple global harness configs supply a badge logo for the same harness key; selecting deterministic winner",
				"harness_key", key, "winner_slug", candidates[0].Slug, "winner_id", candidates[0].ID,
				"colliding_slugs", slugs, "colliding_ids", ids)
		}
		winner := candidates[0]
		u, _, _, _, infoErr := config.BrandHarnessDataURIInfo(winner.BadgeLogoDataURI, key)
		if infoErr != nil {
			logging.Subsystem("hub.settings").Warn("skipping invalid stored package harness badge default",
				"harness_key", key, "config_id", winner.ID, "error", infoErr)
			continue
		}
		next[key] = packageHarnessIconDefault{
			DataURI:    winner.BadgeLogoDataURI,
			ServingURL: u,
			ConfigID:   winner.ID,
			ConfigName: winner.Name,
			ConfigSlug: winner.Slug,
			LogoPath:   winner.BadgeLogoPath,
		}
	}
	if len(next) == 0 {
		next = nil
	}

	s.mu.Lock()
	if !reflect.DeepEqual(s.packageHarnessIcons, next) {
		s.packageHarnessIcons = next
		s.applyBrandingLocked(s.config.Branding)
	}
	s.mu.Unlock()
}

// runPackageHarnessIconRefreshLoop periodically refreshes package-supplied
// global harness badge defaults so multi-replica hubs stay consistent.
func runPackageHarnessIconRefreshLoop(s *Server, ctx context.Context) {
	ticker := time.NewTicker(packageHarnessIconRefreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			refreshPackageHarnessIcons(s, ctx)
		}
	}
}

// applyBrandingLocked resolves next and updates s.config.Branding and
// s.resolvedBranding, returning true when the effective branding config
// changed. Malformed configs log a warning and fall back to stock Scion
// defaults. Callers hold s.mu (or run during single-goroutine Server init).
func (s *Server) applyBrandingLocked(next *config.BrandingConfig) bool {
	cloned := next.Clone()
	changed := !reflect.DeepEqual(s.config.Branding, cloned)
	s.config.Branding = cloned
	resolved, errs := config.ResolveBrandingWithDefaults(cloned, packageHarnessIconURIMapLocked(s))
	if len(errs) > 0 {
		logging.Subsystem("hub.settings").Warn("invalid server.hub.branding configuration; falling back to default Scion branding",
			"errors", errs)
	}
	s.resolvedBranding.Store(resolved)
	return changed
}

// softDeleteSettings returns the running soft-delete retention and the
// retain-files switch. Both are Layer-1 settings that ApplySnapshot
// rewrites while the hub runs, so every consumer reads them here, under
// s.mu, rather than from a value captured at startup.
func (s *Server) softDeleteSettings() (retention time.Duration, retainFiles bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.config.SoftDeleteRetention, s.config.SoftDeleteRetainFiles
}

// notificationChannelConfigs converts the settings form of the
// notification channels to the registry form.
func notificationChannelConfigs(channels []config.V1NotificationChannelConfig) []ChannelConfig {
	out := make([]ChannelConfig, len(channels))
	for i, c := range channels {
		out[i] = ChannelConfig{
			Type:             c.Type,
			Params:           c.Params,
			FilterTypes:      c.FilterTypes,
			FilterUrgentOnly: c.FilterUrgentOnly,
		}
	}
	return out
}

// NewChannelRegistryFromSettings builds a notification channel registry from
// the settings form of the channels. It returns nil when there are none.
func NewChannelRegistryFromSettings(channels []config.V1NotificationChannelConfig) *ChannelRegistry {
	r, _ := newChannelRegistryFromSettings(channels)
	return r
}

// newChannelRegistryFromSettings is NewChannelRegistryFromSettings that also
// returns the indexes of the channels it skipped (ptone/scion#4466).
func newChannelRegistryFromSettings(channels []config.V1NotificationChannelConfig) (*ChannelRegistry, []int) {
	if len(channels) == 0 {
		return nil, nil
	}
	return newChannelRegistry(notificationChannelConfigs(channels), logging.Subsystem("hub.notification-channels"))
}

// currentChannelRegistry returns the notification channel registry in use,
// or nil. The registry is immutable once built; ApplySnapshot replaces it
// as a whole (SetChannelRegistry), so a caller may dispatch on the value it
// got while a new registry is swapped in.
func (s *Server) currentChannelRegistry() *ChannelRegistry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.channelRegistry
}

// notificationChannelsApplyState records the notification channels the
// running registry was last built from, and the indexes of those it
// skipped because they failed validation.
const notificationSecretLoadTimeout = 20 * time.Second

type notificationChannelsApplyState struct {
	mu             sync.Mutex
	applied        bool
	needsRetry     bool
	channels       []config.V1NotificationChannelConfig
	secretVersions map[string]map[string]int
	skipped        []int
}

func (st *notificationChannelsApplyState) pendingRetry() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.needsRetry
}

// applyNotificationChannels rebuilds the notification channel registry from
// channels (resolving sensitive params from the Hub secret store using
// secretVersions) and swaps it in, unless the registry was already built from
// the same list and secret versions without a transient secret-load failure.
// The new registry is complete before the swap, and the old one is never
// changed, so a dispatch in progress is unaffected. An empty list removes the
// registry. It reports whether the registry was replaced.
func (s *Server) applyNotificationChannels(channels []config.V1NotificationChannelConfig, secretVersions map[string]map[string]int) bool {
	if len(channels) == 0 {
		channels = nil
	}
	if len(secretVersions) == 0 {
		secretVersions = nil
	}
	st := &s.notificationApply
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.applied && !st.needsRetry && reflect.DeepEqual(st.channels, channels) && reflect.DeepEqual(st.secretVersions, secretVersions) {
		return false
	}

	var registry *ChannelRegistry
	var skipped []int
	hasTransientErr := false
	if len(channels) > 0 {
		hs := notifsecrets.HubSecretStore{
			Backend:       s.secretBackend,
			Store:         s.store,
			HubID:         s.hubID,
			Cipher:        s.cipher,
			OpenHubSecret: s.openHubSecret,
		}
		loadCtx, cancel := context.WithTimeout(context.Background(), notificationSecretLoadTimeout)
		defer cancel()

		var validConfigs []config.V1NotificationChannelConfig
		var validOrigIdx []int
		for i, ch := range channels {
			resolved := ch
			if ch.Params != nil {
				resolved.Params = make(map[string]string, len(ch.Params))
				for k, v := range ch.Params {
					resolved.Params[k] = v
				}
			}
			if ch.FilterTypes != nil {
				resolved.FilterTypes = append([]string(nil), ch.FilterTypes...)
			}

			failed := false
			if ch.ID != "" {
				if vers := secretVersions[ch.ID]; len(vers) > 0 {
					if resolved.Params == nil {
						resolved.Params = make(map[string]string, len(vers))
					}
					keys := make([]string, 0, len(vers))
					for k := range vers {
						keys = append(keys, k)
					}
					sort.Strings(keys)
					for _, k := range keys {
						val, err := notifsecrets.LoadParam(loadCtx, hs, ch.ID, k)
						if err != nil {
							if !errors.Is(err, store.ErrNotFound) && !errors.Is(err, secret.ErrPlaintextNotAdmitted) {
								hasTransientErr = true
							}
							slog.Warn("notification channel: failed to load secret param; skipping channel",
								"channel_id", ch.ID,
								"type", ch.Type,
								"param_key", k,
								"error", err,
							)
							failed = true
							break
						}
						resolved.Params[k] = val
					}
				}
			}
			if failed {
				skipped = append(skipped, i)
				continue
			}
			validConfigs = append(validConfigs, resolved)
			validOrigIdx = append(validOrigIdx, i)
		}

		if len(validConfigs) > 0 {
			var regSkipped []int
			registry, regSkipped = newChannelRegistryFromSettings(validConfigs)
			for _, rs := range regSkipped {
				if rs >= 0 && rs < len(validOrigIdx) {
					skipped = append(skipped, validOrigIdx[rs])
				}
			}
			sort.Ints(skipped)
		}
	}

	s.SetChannelRegistry(registry)
	st.applied = true
	st.needsRetry = hasTransientErr
	st.channels = cloneNotificationChannels(channels)
	st.secretVersions = cloneNotificationSecretVersions(secretVersions)
	st.skipped = skipped
	return true
}

func cloneNotificationChannels(channels []config.V1NotificationChannelConfig) []config.V1NotificationChannelConfig {
	if channels == nil {
		return nil
	}
	out := make([]config.V1NotificationChannelConfig, len(channels))
	for i, ch := range channels {
		cp := ch
		if ch.Params != nil {
			cp.Params = make(map[string]string, len(ch.Params))
			for k, v := range ch.Params {
				cp.Params[k] = v
			}
		}
		if ch.FilterTypes != nil {
			cp.FilterTypes = append([]string(nil), ch.FilterTypes...)
		}
		out[i] = cp
	}
	return out
}

func cloneNotificationSecretVersions(sv map[string]map[string]int) map[string]map[string]int {
	if sv == nil {
		return nil
	}
	out := make(map[string]map[string]int, len(sv))
	for chID, m := range sv {
		cp := make(map[string]int, len(m))
		for k, v := range m {
			cp[k] = v
		}
		out[chID] = cp
	}
	return out
}

// Reasons a federation configuration was not installed by ApplySnapshot.
// They name no configured value.
const (
	federationSkipInvalid       = "The federation settings failed validation and are not in use."
	federationSkipBuildFailed   = "The federation settings could not be applied and are not in use."
	federationSkipTestAdminTier = "Federation is not in use while the test admin tier is on."
)

// federationApplyState records why the federation configuration of the
// last ApplySnapshot was not installed; skipReason is empty when it was
// installed or federation is off.
type federationApplyState struct {
	mu         sync.Mutex
	skipReason string
}

func (s *Server) setFederationSkipReason(reason string) {
	s.federationApply.mu.Lock()
	s.federationApply.skipReason = reason
	s.federationApply.mu.Unlock()
}

// layer1ApplySkips is what the last ApplySnapshot did not apply
// (ptone/scion#4466).
type layer1ApplySkips struct {
	// ChannelCount is the number of notification channels last applied,
	// and SkippedChannels the indexes of those that were skipped.
	ChannelCount    int
	SkippedChannels []int
	// FederationReason is set when the federation configuration was not
	// installed.
	FederationReason string
	// AuthorizedDomainsPinned is set when a SCION_SERVER_* variable pins
	// authorized_domains on this node, so a saved list is not applied
	// (ptone/scion#6000).
	AuthorizedDomainsPinned bool
}

// layer1ApplySkips returns the items the last ApplySnapshot skipped.
func (s *Server) layer1ApplySkips() layer1ApplySkips {
	var out layer1ApplySkips
	st := &s.notificationApply
	st.mu.Lock()
	if st.applied {
		out.ChannelCount = len(st.channels)
		out.SkippedChannels = append([]int(nil), st.skipped...)
	}
	st.mu.Unlock()
	s.federationApply.mu.Lock()
	out.FederationReason = s.federationApply.skipReason
	s.federationApply.mu.Unlock()
	if ops := s.GetOperationalSettings(); ops != nil {
		out.AuthorizedDomainsPinned = slices.Contains(ops.EnvOverriddenKeys(), authorizedDomainsKey)
	}
	return out
}
