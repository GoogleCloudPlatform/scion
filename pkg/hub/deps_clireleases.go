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
	"log/slog"
	"net/http"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/clireleases"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/maintenance"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
)

// cliReleasesDeps bridges *Server to pkg/hub/clireleases without exposing
// *Server to the area package.
type cliReleasesDeps struct {
	s *Server
}

var (
	_ clireleases.Deps        = cliReleasesDeps{}
	_ clireleases.HandlerDeps = cliReleasesDeps{}
)

func (d cliReleasesDeps) ExperimentEnabled(name string) bool {
	return d.s.experimentEnabled(name)
}

func (d cliReleasesDeps) Store() clireleases.HubSettingStore {
	return d.s.store
}

func (d cliReleasesDeps) Storage() storage.Storage {
	return d.s.GetStorage()
}

func (d cliReleasesDeps) HubVersion() string {
	return version.Version
}

func (d cliReleasesDeps) GitHubRepo() string {
	return d.s.config.MaintenanceConfig.GitHubRepo
}

func (d cliReleasesDeps) ReleaseSource() maintenance.ReleaseSource {
	return d.s.updateReleaseSource()
}

func (d cliReleasesDeps) DownloadClient() *http.Client {
	return nil
}

func (d cliReleasesDeps) Audit(ctx context.Context, ev *clireleases.AuditEvent) {
	if d.s.auditLogger == nil || ev == nil {
		return
	}
	hubEv := &CLIReleaseEvent{
		Kind:      CLIReleaseEventKind(ev.Kind),
		Actor:     ev.Actor,
		ActorID:   ev.ActorID,
		Tag:       ev.Tag,
		OS:        ev.OS,
		Arch:      ev.Arch,
		SHA256:    ev.SHA256,
		Size:      ev.Size,
		Origin:    ev.Origin,
		Force:     ev.Force,
		Error:     clireleases.RedactErrorString(ev.Error),
		Timestamp: ev.Timestamp,
	}
	if err := d.s.auditLogger.LogCLIReleaseEvent(ctx, hubEv); err != nil && d.s.maintenanceLog != nil {
		d.s.maintenanceLog.Warn("Failed to emit CLI release audit event", "kind", ev.Kind, "error", err)
	}
}

func (d cliReleasesDeps) Logger() *slog.Logger {
	return d.s.maintenanceLog
}

func (d cliReleasesDeps) Now() time.Time {
	return time.Now().UTC()
}

func isAllowedCLIReleaseCredentialKind(k CredentialKind) bool {
	switch k {
	case CredentialKindInteractive, CredentialKindDev, CredentialKindUAT:
		return true
	default:
		return false
	}
}

// RequireUserIdentity enforces that client-facing /api/v1/cli-releases/*
// endpoints are accessed exclusively by authenticated human/CLI UserIdentity
// callers with an allowlisted user credential kind, returning 401 when
// unauthenticated and 403 for all other identities or credential kinds.
func (d cliReleasesDeps) RequireUserIdentity(w http.ResponseWriter, r *http.Request) (clireleases.Caller, bool) {
	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		Unauthorized(w)
		return clireleases.Caller{}, false
	}
	if _, isOBO := BrokerOnBehalfOfFromContext(ctx); isOBO {
		Forbidden(w)
		return clireleases.Caller{}, false
	}
	if isDelegatedAgentIdentity(identity) {
		Forbidden(w)
		return clireleases.Caller{}, false
	}
	user, ok := identity.(UserIdentity)
	if !ok || user == nil {
		Forbidden(w)
		return clireleases.Caller{}, false
	}
	if !isAllowedCLIReleaseCredentialKind(credentialContextForIdentity(identity).Kind) {
		Forbidden(w)
		return clireleases.Caller{}, false
	}
	if reqCred := GetCredentialContextFromContext(ctx); reqCred.Kind != "" && !isAllowedCLIReleaseCredentialKind(reqCred.Kind) {
		Forbidden(w)
		return clireleases.Caller{}, false
	}
	return clireleases.Caller{UserID: user.ID(), Email: user.Email()}, true
}

func (d cliReleasesDeps) AdminCaller(r *http.Request) clireleases.Caller {
	if user := GetUserIdentityFromContext(r.Context()); user != nil {
		return clireleases.Caller{UserID: user.ID(), Email: user.Email()}
	}
	return clireleases.Caller{}
}

func (s *Server) cliReleasesService() *clireleases.Service {
	s.cliReleasesOnce.Do(func() {
		s.cliReleasesSvc = clireleases.NewService(cliReleasesDeps{s})
	})
	return s.cliReleasesSvc
}

func (s *Server) cliReleasesHandlers() *clireleases.Handlers {
	d := cliReleasesDeps{s}
	return clireleases.NewHandlers(s.cliReleasesService(), d)
}

func cliReleaseVersionHeadersMiddleware(s *Server) func(http.Handler) http.Handler {
	svc := s.cliReleasesService()
	return clireleases.VersionHeadersMiddleware(
		func(r *http.Request) bool { return GetIdentityFromContext(r.Context()) != nil },
		version.Short,
		svc.IsHostingEnabled,
	)
}
