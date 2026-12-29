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

package desktops

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Guest credentials (ptone/scion#13141).
//
// A managed desktop guest authenticates to the Hub's Conduit with two opaque
// credentials, never an agent JWT and never a user identity:
//
//   - a one-use bootstrap ("dgb1.<binding>.<secret>") the Hub issues for one
//     pending launch, exchanged exactly once for
//   - a short-lived workload token ("dgw1.<binding>.<secret>"), rotated by
//     refresh, which admits the guest's Conduit session.
//
// A credential carries no claims. The binding row, joined at every use with
// the authoritative desktop row and durable create intent, is the only
// authority, so a well-formed or complete target alone proves nothing. The
// credentials confer no media, shell, input, lifecycle or generic transport
// right: S2 issues no capture grant.
const (
	// GuestBootstrapPrefix and GuestTokenPrefix are the credential kinds.
	GuestBootstrapPrefix = "dgb1"
	GuestTokenPrefix     = "dgw1"

	// DefaultGuestBootstrapTTL bounds how long a pending bootstrap may wait
	// for a slow guest.
	DefaultGuestBootstrapTTL = 15 * time.Minute
	// DefaultGuestTokenTTL is the workload token lifetime; the guest must
	// refresh before it, and the Hub enforces expiry on every use.
	DefaultGuestTokenTTL = 10 * time.Minute

	// GuestRedeemPath and GuestRefreshPath are the credential-authenticated
	// guest routes.
	GuestRedeemPath  = "/api/v1/desktop-guest/redeem"
	GuestRefreshPath = "/api/v1/desktop-guest/refresh"
)

// ErrGuestDenied is every refusal of a guest credential. Callers answer the
// holder with one generic denial; Cause is for logs and tests only.
var ErrGuestDenied = errors.New("desktop guest credential denied")

// GuestDenial carries the refusal cause.
type GuestDenial struct{ Cause store.DesktopGuestRefusal }

func (d *GuestDenial) Error() string { return "desktop guest credential denied: " + string(d.Cause) }

// Unwrap lets errors.Is match ErrGuestDenied.
func (d *GuestDenial) Unwrap() error { return ErrGuestDenied }

// GuestCause returns the refusal cause of err ("" when err is not a denial).
func GuestCause(err error) store.DesktopGuestRefusal {
	var d *GuestDenial
	if errors.As(err, &d) {
		return d.Cause
	}
	return ""
}

// GuestCredentials issues, redeems, refreshes and verifies guest credentials.
type GuestCredentials struct {
	Store        store.DesktopGuestStore
	Now          func() time.Time
	BootstrapTTL time.Duration
	TokenTTL     time.Duration
	// CurrentEpoch, when set, returns the relay registry's authoritative
	// connection epoch for a desktop allocation (the durable per-principal
	// counter). BindEpoch then binds only exactly that epoch, so a direct
	// Bind with a lower (or any other) epoch is refused even when it
	// bypasses the relay's admission path.
	CurrentEpoch func(ctx context.Context, allocationID string) (int64, error)
}

// NewGuestCredentials returns a service over st with default lifetimes.
func NewGuestCredentials(st store.DesktopGuestStore) *GuestCredentials {
	return &GuestCredentials{Store: st}
}

func (g *GuestCredentials) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

func (g *GuestCredentials) bootstrapTTL() time.Duration {
	if g.BootstrapTTL > 0 {
		return g.BootstrapTTL
	}
	return DefaultGuestBootstrapTTL
}

func (g *GuestCredentials) tokenTTL() time.Duration {
	if g.TokenTTL > 0 {
		return g.TokenTTL
	}
	return DefaultGuestTokenTTL
}

func hashGuestSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

func newGuestSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// formatGuestCredential and parseGuestCredential use "<prefix>.<id>.<secret>".
// The id and secret never contain a dot.
func formatGuestCredential(prefix, id, secret string) string {
	return prefix + "." + id + "." + secret
}

func parseGuestCredential(prefix, cred string) (id, secretHash string, ok bool) {
	parts := strings.Split(cred, ".")
	if len(parts) != 3 || parts[0] != prefix || parts[1] == "" || parts[2] == "" {
		return "", "", false
	}
	return parts[1], hashGuestSecret(parts[2]), true
}

// IsGuestToken reports whether bearer has the workload token shape. It is a
// routing hint only; authority comes from AdmitConnection.
func IsGuestToken(bearer string) bool { return strings.HasPrefix(bearer, GuestTokenPrefix+".") }

// IsGuestBootstrap reports whether bearer has the bootstrap shape.
func IsGuestBootstrap(bearer string) bool { return strings.HasPrefix(bearer, GuestBootstrapPrefix+".") }

// LaunchOfDesktop is the launch identity of a desktop row and its durable
// intent: the identifiers every guest operation must match.
func LaunchOfDesktop(d *store.Desktop) store.DesktopGuestLaunch {
	return store.DesktopGuestLaunch{
		ProjectID: d.ProjectID, DesktopID: d.ID, AllocationID: d.AllocationID,
		Incarnation: d.Incarnation, OperationID: d.OperationID, BrokerID: d.BrokerID,
		Scope: store.DesktopGuestScopeConduit,
	}
}

// LaunchOfBinding is the launch a binding was issued for.
func LaunchOfBinding(b *store.DesktopGuestBinding) store.DesktopGuestLaunch {
	return store.DesktopGuestLaunch{
		ProjectID: b.ProjectID, DesktopID: b.DesktopID, AllocationID: b.AllocationID,
		Incarnation: b.Incarnation, OperationID: b.OperationID, BrokerID: b.BrokerID, Scope: b.Scope,
	}
}

func denied(c store.DesktopGuestRefusal) error { return &GuestDenial{Cause: c} }

// mapGuestErr turns a store refusal into a GuestDenial and passes every
// other error (an unevaluated read) through unchanged.
func mapGuestErr(err error) error {
	if err == nil {
		return nil
	}
	if c := store.DesktopGuestRefusalOf(err); c != "" {
		return denied(c)
	}
	if errors.Is(err, store.ErrNotFound) {
		return denied(store.DesktopGuestUnknown)
	}
	return err
}

// IssueBootstrap issues the launch's one-use bootstrap. It verifies the
// authoritative pending launch for d (project, desktop, allocation,
// incarnation, operation, broker and scope, and that the durable intent still
// wants it running) and that no guest has redeemed it. Calling it again
// before redemption rotates the secret.
func (g *GuestCredentials) IssueBootstrap(ctx context.Context, d *store.Desktop) (string, error) {
	secret, err := newGuestSecret()
	if err != nil {
		return "", err
	}
	now := g.now()
	b, err := g.Store.IssueDesktopGuestBootstrap(ctx, store.DesktopGuestIssue{
		BindingID: uuid.NewString(), Launch: LaunchOfDesktop(d), SecretHash: hashGuestSecret(secret),
		ExpiresAt: now.Add(g.bootstrapTTL()), Now: now,
	})
	if err != nil {
		return "", mapGuestErr(err)
	}
	return formatGuestCredential(GuestBootstrapPrefix, b.ID, secret), nil
}

// GuestToken is a freshly minted workload token.
type GuestToken struct {
	Token     string
	ExpiresAt time.Time
	Binding   *store.DesktopGuestBinding
}

func (g *GuestCredentials) binding(ctx context.Context, id string) (*store.DesktopGuestBinding, error) {
	b, err := g.Store.GetDesktopGuestBinding(ctx, id)
	if err != nil {
		return nil, mapGuestErr(err)
	}
	return b, nil
}

// Redeem consumes a bootstrap exactly once and mints the workload token. Of
// any number of concurrent presentations at most one succeeds.
func (g *GuestCredentials) Redeem(ctx context.Context, bootstrap string) (*GuestToken, error) {
	id, hash, ok := parseGuestCredential(GuestBootstrapPrefix, bootstrap)
	if !ok {
		return nil, denied(store.DesktopGuestUnknown)
	}
	b, err := g.binding(ctx, id)
	if err != nil {
		return nil, err
	}
	secret, err := newGuestSecret()
	if err != nil {
		return nil, err
	}
	now := g.now()
	exp := now.Add(g.tokenTTL())
	nb, err := g.Store.RedeemDesktopGuestBootstrap(ctx, store.DesktopGuestRedeem{
		BindingID: id, Launch: LaunchOfBinding(b), SecretHash: hash,
		TokenHash: hashGuestSecret(secret), TokenExpiresAt: exp, Now: now,
	})
	if err != nil {
		return nil, mapGuestErr(err)
	}
	return &GuestToken{Token: formatGuestCredential(GuestTokenPrefix, id, secret), ExpiresAt: exp, Binding: nb}, nil
}

// Refresh rotates the workload token after re-verifying the live binding:
// project, desktop, allocation, incarnation, operation, broker and scope, an
// unexpired token and a launch that is still wanted. The old token stops
// working at once.
func (g *GuestCredentials) Refresh(ctx context.Context, token string) (*GuestToken, error) {
	id, hash, ok := parseGuestCredential(GuestTokenPrefix, token)
	if !ok {
		return nil, denied(store.DesktopGuestUnknown)
	}
	b, err := g.binding(ctx, id)
	if err != nil {
		return nil, err
	}
	secret, err := newGuestSecret()
	if err != nil {
		return nil, err
	}
	now := g.now()
	exp := now.Add(g.tokenTTL())
	nb, err := g.Store.RefreshDesktopGuestToken(ctx, store.DesktopGuestRefresh{
		BindingID: id, Launch: LaunchOfBinding(b), TokenHash: hash,
		NewTokenHash: hashGuestSecret(secret), NewTokenExpiresAt: exp, Now: now,
	})
	if err != nil {
		return nil, mapGuestErr(err)
	}
	return &GuestToken{Token: formatGuestCredential(GuestTokenPrefix, id, secret), ExpiresAt: exp, Binding: nb}, nil
}

// AdmitConnection verifies the workload token against the live launch and
// records sessionID as the binding's connection, replacing any older one.
func (g *GuestCredentials) AdmitConnection(ctx context.Context, token, sessionID string) (*store.DesktopGuestBinding, error) {
	id, hash, ok := parseGuestCredential(GuestTokenPrefix, token)
	if !ok {
		return nil, denied(store.DesktopGuestUnknown)
	}
	b, err := g.binding(ctx, id)
	if err != nil {
		return nil, err
	}
	nb, err := g.Store.AdmitDesktopGuestConnection(ctx, store.DesktopGuestAdmit{
		BindingID: id, Launch: LaunchOfBinding(b), TokenHash: hash, SessionID: sessionID, Now: g.now(),
	})
	return nb, mapGuestErr(err)
}

// CheckSession re-verifies, for an in-band renewal, that token is the live
// token of the binding and sessionID is its currently bound connection. A
// superseded connection is refused.
func (g *GuestCredentials) CheckSession(ctx context.Context, bindingID, sessionID, token string) (*store.DesktopGuestBinding, error) {
	id, hash, ok := parseGuestCredential(GuestTokenPrefix, token)
	if !ok || id != bindingID {
		return nil, denied(store.DesktopGuestUnknown)
	}
	b, err := g.binding(ctx, id)
	if err != nil {
		return nil, err
	}
	nb, err := g.Store.CheckDesktopGuestSession(ctx, id, sessionID, hash, LaunchOfBinding(b), g.now())
	return nb, mapGuestErr(err)
}

// BindEpoch records the relay-assigned epoch of the admitted connection. It
// fails when sessionID is no longer the bound connection.
func (g *GuestCredentials) BindEpoch(ctx context.Context, bindingID, sessionID string, epoch int64) error {
	b, err := g.binding(ctx, bindingID)
	if err != nil {
		return err
	}
	if g.CurrentEpoch != nil {
		cur, err := g.CurrentEpoch(ctx, b.AllocationID)
		if err != nil {
			return err
		}
		if epoch <= 0 || epoch != cur {
			return denied(store.DesktopGuestStaleEpoch)
		}
	}
	_, err = g.Store.BindDesktopGuestEpoch(ctx, bindingID, sessionID, epoch, LaunchOfBinding(b))
	return mapGuestErr(err)
}

// Release records a disconnect of sessionID. A stale disconnect (the
// connection was replaced) changes nothing and never touches the launch.
func (g *GuestCredentials) Release(ctx context.Context, bindingID, sessionID string) (bool, error) {
	return g.Store.ReleaseDesktopGuestConnection(ctx, bindingID, sessionID)
}

// Revoke revokes every live binding of the desktop (of one allocation when
// allocationID is set). Stop, delete and replacement call it so pending and
// active authority ends at once.
func (g *GuestCredentials) Revoke(ctx context.Context, desktopID, allocationID, reason string) (int, error) {
	return g.Store.RevokeDesktopGuestBindings(ctx, desktopID, allocationID, reason)
}

// Media joins the provider observation of the launch with the bound
// connection. S2 only states the precondition; it issues no grant.
func (g *GuestCredentials) Media(ctx context.Context, bindingID, sessionID string, epoch int64) (store.DesktopGuestMedia, error) {
	b, err := g.binding(ctx, bindingID)
	if err != nil {
		return store.DesktopGuestMedia{Reason: GuestCause(err)}, nil
	}
	return g.Store.EvaluateDesktopGuestMedia(ctx, bindingID, sessionID, epoch, LaunchOfBinding(b), g.now())
}

// bearerOf extracts the bearer credential of r.
func bearerOf(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) < 8 || !strings.EqualFold(h[:7], "bearer ") {
		return ""
	}
	return strings.TrimSpace(h[7:])
}

type guestTokenResponse struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

func (g *GuestCredentials) serve(w http.ResponseWriter, r *http.Request, op string, do func(context.Context, string) (*GuestToken, error), prefix string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeErr(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required")
		return
	}
	cred := bearerOf(r)
	if !strings.HasPrefix(cred, prefix+".") {
		// An agent, user or any other credential is never accepted here.
		writeErr(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	tok, err := do(r.Context(), cred)
	switch {
	case err == nil:
	case errors.Is(err, ErrGuestDenied):
		slog.Warn("Desktop guest credential refused", "op", op, "cause", string(GuestCause(err)))
		writeErr(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	default:
		slog.Warn("Desktop guest credential could not be evaluated", "op", op, "error", err)
		writeErr(w, http.StatusServiceUnavailable, "unavailable", "try again")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, guestTokenResponse{Token: tok.Token, ExpiresAt: tok.ExpiresAt})
}

// HandleRedeem serves POST GuestRedeemPath: the bootstrap in the bearer
// header is exchanged once for a workload token.
func (g *GuestCredentials) HandleRedeem(w http.ResponseWriter, r *http.Request) {
	g.serve(w, r, "redeem", g.Redeem, GuestBootstrapPrefix)
}

// HandleRefresh serves POST GuestRefreshPath: the live workload token in the
// bearer header is rotated.
func (g *GuestCredentials) HandleRefresh(w http.ResponseWriter, r *http.Request) {
	g.serve(w, r, "refresh", g.Refresh, GuestTokenPrefix)
}

// GuestSessionCloser is implemented by a Deps that holds live guest Conduit
// sessions. The store revokes the binding atomically with the deletion; this
// closes the already-open connection at once rather than at its next renewal.
type GuestSessionCloser interface {
	CloseDesktopGuestSessions(ctx context.Context, d *store.Desktop)
}

func (h *Handlers) closeGuestSessions(ctx context.Context, d *store.Desktop) {
	if c, ok := h.deps.(GuestSessionCloser); ok && d != nil {
		c.CloseDesktopGuestSessions(ctx, d)
	}
}
