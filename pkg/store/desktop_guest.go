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

package store

import (
	"context"
	"errors"
	"time"
)

// DesktopGuestScopeConduit is the only scope a desktop guest credential
// carries: the guest's own Conduit session. It names no stream, shell or
// transport right.
const DesktopGuestScopeConduit = "desktop.guest.conduit"

// DesktopGuestBinding states.
const (
	DesktopGuestPending  = "pending"  // bootstrap issued, not redeemed
	DesktopGuestRedeemed = "redeemed" // bootstrap consumed, workload token minted
	DesktopGuestRevoked  = "revoked"  // terminal
)

// ErrDesktopGuestRefused is returned when a guest credential operation is
// refused. The wrapped reason is one of the DesktopGuestRefusal values; the
// caller must not surface it to the credential holder beyond a generic denial.
var ErrDesktopGuestRefused = errors.New("desktop guest credential refused")

// DesktopGuestRefusal is the cause of an ErrDesktopGuestRefused.
type DesktopGuestRefusal string

// Refusal causes.
const (
	DesktopGuestNoLaunch        DesktopGuestRefusal = "no_live_launch"        // desktop missing, deleted, stopped or in a state that cannot run a guest
	DesktopGuestBindingMismatch DesktopGuestRefusal = "binding_mismatch"      // project, desktop, allocation, incarnation, operation, broker or scope differ
	DesktopGuestCancelled       DesktopGuestRefusal = "launch_cancelled"      // the durable intent no longer wants the desktop running
	DesktopGuestUnknown         DesktopGuestRefusal = "unknown_credential"    // no such binding or hash mismatch
	DesktopGuestConsumed        DesktopGuestRefusal = "bootstrap_consumed"    // replay of a one-use credential
	DesktopGuestExpired         DesktopGuestRefusal = "expired"               // bootstrap or token past its expiry
	DesktopGuestRevokedState    DesktopGuestRefusal = "revoked"               // binding revoked
	DesktopGuestNotRedeemed     DesktopGuestRefusal = "not_redeemed"          // token use before redemption
	DesktopGuestStaleSession    DesktopGuestRefusal = "stale_session"         // connection is not the bound one
	DesktopGuestStaleEpoch      DesktopGuestRefusal = "stale_epoch"           // epoch is not the bound one
	DesktopGuestAlreadyIssued   DesktopGuestRefusal = "bootstrap_unavailable" // the launch already has a redeemed or revoked binding
)

// DesktopGuestRefusalError carries a refusal cause.
type DesktopGuestRefusalError struct{ Cause DesktopGuestRefusal }

func (e *DesktopGuestRefusalError) Error() string {
	return "desktop guest credential refused: " + string(e.Cause)
}

// Unwrap lets errors.Is match ErrDesktopGuestRefused.
func (e *DesktopGuestRefusalError) Unwrap() error { return ErrDesktopGuestRefused }

// DesktopGuestRefusalOf returns the cause of err, or "" when err is not a
// guest refusal.
func DesktopGuestRefusalOf(err error) DesktopGuestRefusal {
	var r *DesktopGuestRefusalError
	if errors.As(err, &r) {
		return r.Cause
	}
	return ""
}

// DesktopGuestBinding is the durable authority record of one guest's Conduit
// credential, bound to exactly one launch (ptone/scion#13141). It carries
// only credential hashes.
type DesktopGuestBinding struct {
	ID           string `json:"id"`
	ProjectID    string `json:"project_id"`
	DesktopID    string `json:"desktop_id"`
	AllocationID string `json:"allocation_id"`
	Incarnation  int64  `json:"incarnation"`
	OperationID  string `json:"operation_id"`
	BrokerID     string `json:"broker_id"`
	Scope        string `json:"scope"`
	State        string `json:"state"`

	BootstrapHash      string     `json:"-"`
	BootstrapExpiresAt time.Time  `json:"bootstrap_expires_at"`
	TokenHash          string     `json:"-"`
	TokenExpiresAt     *time.Time `json:"token_expires_at,omitempty"`

	// SessionID and ConnectionEpoch identify the admitted connection. The
	// epoch is zero until the relay has assigned it.
	SessionID       string     `json:"session_id,omitempty"`
	ConnectionEpoch int64      `json:"connection_epoch"`
	RedeemedAt      *time.Time `json:"redeemed_at,omitempty"`
	RevokedAt       *time.Time `json:"revoked_at,omitempty"`
	RevokeReason    string     `json:"revoke_reason,omitempty"`
	Revision        int64      `json:"revision"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
}

// DesktopGuestLaunch names the exact launch a guest credential operation is
// for. Every field is compared against the authoritative desktop row and
// durable create intent; a complete value is not authority by itself.
type DesktopGuestLaunch struct {
	ProjectID    string
	DesktopID    string
	AllocationID string
	Incarnation  int64
	OperationID  string
	BrokerID     string
	Scope        string
}

// DesktopGuestIssue is the first issuance (or pre-redemption rotation) of the
// one-use bootstrap credential.
type DesktopGuestIssue struct {
	BindingID string
	Launch    DesktopGuestLaunch
	// SecretHash is the SHA-256 hex of the bootstrap secret.
	SecretHash string
	ExpiresAt  time.Time
	Now        time.Time
}

// DesktopGuestRedeem consumes the bootstrap and installs the workload token.
type DesktopGuestRedeem struct {
	BindingID      string
	Launch         DesktopGuestLaunch
	SecretHash     string
	TokenHash      string
	TokenExpiresAt time.Time
	Now            time.Time
}

// DesktopGuestAdmit binds a connection to a redeemed binding.
type DesktopGuestAdmit struct {
	BindingID string
	Launch    DesktopGuestLaunch
	TokenHash string
	SessionID string
	Now       time.Time
}

// DesktopGuestRefresh rotates the workload token.
type DesktopGuestRefresh struct {
	BindingID         string
	Launch            DesktopGuestLaunch
	TokenHash         string
	NewTokenHash      string
	NewTokenExpiresAt time.Time
	Now               time.Time
}

// DesktopGuestMedia is the Hub-derived media eligibility of one admitted
// guest connection. Neither provider confirmation nor redemption alone makes
// it eligible; S2 issues no capture grant, this only states the precondition.
type DesktopGuestMedia struct {
	Eligible bool
	// ProviderConfirmed reports that the current provider observation owns
	// this launch (dispatch confirmed and not quarantined).
	ProviderConfirmed bool
	// Connected reports that the binding is redeemed and the given
	// connection and epoch are the bound, current ones.
	Connected bool
	Reason    DesktopGuestRefusal
}

// DesktopGuestStore persists desktop guest credential bindings.
type DesktopGuestStore interface {
	// IssueDesktopGuestBootstrap creates the launch's binding with a fresh
	// one-use bootstrap, or rotates the secret of a still-pending one. It
	// verifies the authoritative pending launch under the desktop row lock.
	IssueDesktopGuestBootstrap(ctx context.Context, in DesktopGuestIssue) (*DesktopGuestBinding, error)
	// RedeemDesktopGuestBootstrap atomically consumes the bootstrap: at most
	// one caller succeeds.
	RedeemDesktopGuestBootstrap(ctx context.Context, in DesktopGuestRedeem) (*DesktopGuestBinding, error)
	// AdmitDesktopGuestConnection records the admitted connection. A newer
	// connection replaces an older one.
	AdmitDesktopGuestConnection(ctx context.Context, in DesktopGuestAdmit) (*DesktopGuestBinding, error)
	// BindDesktopGuestEpoch records the relay-assigned epoch of sessionID.
	BindDesktopGuestEpoch(ctx context.Context, bindingID, sessionID string, epoch int64, launch DesktopGuestLaunch) (*DesktopGuestBinding, error)
	// RefreshDesktopGuestToken rotates the workload token after re-verifying
	// the live binding.
	RefreshDesktopGuestToken(ctx context.Context, in DesktopGuestRefresh) (*DesktopGuestBinding, error)
	// ReleaseDesktopGuestConnection clears the bound connection only when
	// sessionID is still the bound one; a stale disconnect changes nothing
	// and reports released=false.
	ReleaseDesktopGuestConnection(ctx context.Context, bindingID, sessionID string) (released bool, err error)
	// RevokeDesktopGuestBindings revokes every live binding of desktopID
	// (and, when allocationID is non-empty, only that allocation's).
	RevokeDesktopGuestBindings(ctx context.Context, desktopID, allocationID, reason string) (int, error)
	// CheckDesktopGuestSession re-verifies the live binding for an in-band
	// renewal: the launch, the workload token and that sessionID is the
	// connection currently bound. A superseded connection fails.
	CheckDesktopGuestSession(ctx context.Context, bindingID, sessionID, tokenHash string, launch DesktopGuestLaunch, now time.Time) (*DesktopGuestBinding, error)
	GetDesktopGuestBinding(ctx context.Context, id string) (*DesktopGuestBinding, error)
	// GetDesktopGuestBindingByLaunch returns the binding of one launch.
	GetDesktopGuestBindingByLaunch(ctx context.Context, allocationID string, incarnation int64) (*DesktopGuestBinding, error)
	// EvaluateDesktopGuestMedia joins the guest connection with the current
	// provider observation of the same launch.
	EvaluateDesktopGuestMedia(ctx context.Context, bindingID, sessionID string, epoch int64, launch DesktopGuestLaunch, now time.Time) (DesktopGuestMedia, error)
}
