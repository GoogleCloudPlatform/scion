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
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authctx"
	hubvoice "github.com/GoogleCloudPlatform/scion/pkg/hub/voice"
)

// voiceDeps implements hubvoice.Deps as a live view over *Server.
type voiceDeps struct {
	s *Server
}

var _ hubvoice.Deps = voiceDeps{}

func (d voiceDeps) ExperimentEnabled() bool {
	return d.s.experimentEnabled(experiments.VoiceMode)
}

func (d voiceDeps) CheckOrigin(r *http.Request) bool {
	return checkVoiceOrigin(r)
}

func (d voiceDeps) Logger() *slog.Logger {
	if d.s != nil && d.s.requestLogger != nil {
		return d.s.requestLogger
	}
	return slog.Default()
}

// checkVoiceOrigin enforces strict same-origin Origin and Sec-Fetch-Site
// validation across all auth modes (including proxy auth mode), while
// permitting authenticated non-browser CLI clients that present an explicit
// Authorization: Bearer header with neither Origin nor Sec-Fetch-Site.
func checkVoiceOrigin(r *http.Request) bool {
	if requestIsCrossSite(r) {
		return false
	}
	origin := r.Header.Get("Origin")
	secFetchSite := r.Header.Get("Sec-Fetch-Site")
	if origin != "" {
		// Defense in depth: even when Sec-Fetch-Site is "same-origin" or
		// "none", Origin must match r.Host (never X-Forwarded-Host).
		return originMatchesHost(origin, r.Host)
	}
	// Origin is absent: reject browsers sending Sec-Fetch-Site without Origin,
	// and reject cookie-bridged sessions lacking a valid same-origin Origin.
	if secFetchSite != "" || authctx.IsCookieBridged(r.Context()) {
		return false
	}
	return strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ")
}

func (d voiceDeps) AdmitRequest(r *http.Request) hubvoice.AdmitResult {
	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if isNilIdentity(identity) {
		return hubvoice.AdmitResult{
			Status:  http.StatusUnauthorized,
			Code:    ErrCodeUnauthorized,
			Message: "authentication required",
		}
	}

	if isDelegatedAgentIdentity(identity) {
		return hubvoice.AdmitResult{
			Status:  http.StatusForbidden,
			Code:    ErrCodeForbidden,
			Message: "voice mode requires an interactive human user session",
		}
	}

	switch u := identity.(type) {
	case *DevUser:
		return hubvoice.AdmitResult{
			Status: http.StatusOK,
			Snapshot: hubvoice.AuthSnapshot{
				UserID:    u.ID(),
				Identity:  u,
				IsDevUser: true,
			},
		}

	case *AuthenticatedUser:
		if d.s.store != nil {
			row, err := checkUserAccount(ctx, d.s.store, PrincipalContext{Kind: PrincipalKindUser, ID: u.ID()})
			switch classifyUserAccount(row, err) {
			case accountAllowed:
				if !row.IsHumanKind() || d.s.isTransportIdentity(row.Email) {
					return hubvoice.AdmitResult{
						Status:  http.StatusForbidden,
						Code:    ErrCodeForbidden,
						Message: "voice mode requires an active human user account",
					}
				}
			case accountMissing, accountLookupFault:
				return hubvoice.AdmitResult{
					Status:  http.StatusUnauthorized,
					Code:    ErrCodeUnauthorized,
					Message: "active user account could not be verified",
				}
			default:
				return hubvoice.AdmitResult{
					Status:  http.StatusForbidden,
					Code:    ErrCodeForbidden,
					Message: "user account is not active",
				}
			}
		}

		stamped, ok := conduitCaptureSessionGeneration(ctx, identity)
		if d.s.store != nil && requestAuthType(ctx) == AuthTypeJWT && !ok {
			return hubvoice.AdmitResult{
				Status:  http.StatusUnauthorized,
				Code:    ErrCodeUnauthorized,
				Message: "session generation missing for JWT credential",
			}
		}
		var gen int64
		var hasGen bool
		if ok {
			gen, hasGen = conduitCapturedSessionGeneration(stamped)
		}
		exp, hasExp := authctx.TokenExpiry(ctx)

		return hubvoice.AdmitResult{
			Status: http.StatusOK,
			Snapshot: hubvoice.AuthSnapshot{
				UserID:               u.ID(),
				Identity:             u,
				HasSessionGeneration: hasGen,
				SessionGeneration:    gen,
				HasTokenExpiry:       hasExp,
				TokenExpiry:          exp,
			},
		}

	default:
		// Reject AgentIdentity, BrokerIdentity, FederatedIdentity,
		// *ScopedUserIdentity (UATs / MCP OAuth), *VisitorIdentity, and any
		// unrecognized principal type.
		return hubvoice.AdmitResult{
			Status:  http.StatusForbidden,
			Code:    ErrCodeForbidden,
			Message: "voice mode requires an interactive human user session",
		}
	}
}

func (d voiceDeps) RecheckStanding(ctx context.Context, snap hubvoice.AuthSnapshot) hubvoice.StandingResult {
	if !d.s.experimentEnabled(experiments.VoiceMode) {
		return hubvoice.StandingExperimentDisabled
	}
	if snap.HasTokenExpiry && time.Now().After(snap.TokenExpiry) {
		return hubvoice.StandingTokenExpired
	}
	if snap.IsDevUser || d.s.store == nil {
		return hubvoice.StandingAllowed
	}

	user, err := checkUserAccount(ctx, d.s.store, PrincipalContext{Kind: PrincipalKindUser, ID: snap.UserID})
	switch classifyUserAccount(user, err) {
	case accountAllowed:
		if !user.IsHumanKind() || d.s.isTransportIdentity(user.Email) {
			return hubvoice.StandingForbidden
		}
		if snap.HasSessionGeneration && !conduitSessionGenerationCurrent(user.SessionGeneration, snap.SessionGeneration) {
			return hubvoice.StandingRevoked
		}
		return hubvoice.StandingAllowed
	case accountMissing:
		return hubvoice.StandingRevoked
	case accountLookupFault:
		return hubvoice.StandingError
	default:
		return hubvoice.StandingForbidden
	}
}

func (s *Server) ensureVoiceInitialized() {
	s.voiceOnce.Do(func() {
		if s.voiceHandler == nil {
			s.voiceHandler = hubvoice.NewHandler(voiceDeps{s}, hubvoice.DefaultConfig())
		}
	})
}

func (s *Server) voiceArea() *hubvoice.Handler {
	s.ensureVoiceInitialized()
	return s.voiceHandler
}

func (s *Server) handleVoiceWS(w http.ResponseWriter, r *http.Request) {
	s.voiceArea().ServeHTTP(w, r)
}
