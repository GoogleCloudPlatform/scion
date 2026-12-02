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

import "github.com/GoogleCloudPlatform/scion/pkg/store"

// workloadClass identifies the class of a linked federated workload account.
type workloadClass string

const (
	workloadClassService workloadClass = "service"
	workloadClassAgent   workloadClass = "agent"
)

// VisitorIdentity is a user or registered workload of a trusted external
// issuer whose verified (issuer, subject) pair is linked to an active local
// federated account (store.UserKindFederated). ID() is that account's local
// user ID, so role bindings, DM keys and audit records key it like any user.
//
// It implements UserIdentity and FederatedIdentity. It is never a session,
// interactive or user access credential identity: credentialContextForIdentity
// classifies it as CredentialKindFederation, and principalContextForIdentity
// as PrincipalKindVisitor (store principal type "user" for binding lookups,
// see NormalizePrincipalType). Only the federated branch of the auth
// middleware constructs one, and only while the federation.project_visitors
// experiment is on.
type VisitorIdentity struct {
	userID      string
	issuerURL   string
	subject     string
	email       string
	displayName string
	workload    workloadClass
}

// NewVisitorIdentity constructs a VisitorIdentity for the federated account
// userID, linked to (issuerURL, subject). email is the user's email as
// verified by the issuer (the account's federated email), never the
// account's synthetic address.
func NewVisitorIdentity(userID, issuerURL, subject, email, displayName string) *VisitorIdentity {
	return &VisitorIdentity{
		userID:      userID,
		issuerURL:   issuerURL,
		subject:     subject,
		email:       email,
		displayName: displayName,
	}
}

// NewWorkloadVisitorIdentity constructs a VisitorIdentity for a registered
// federated workload account (ptone/scion#10377). Email() is always empty so
// the synthetic workload marker is never exposed.
func NewWorkloadVisitorIdentity(userID, issuerURL, subject, displayName string, class workloadClass) *VisitorIdentity {
	return &VisitorIdentity{
		userID:      userID,
		issuerURL:   issuerURL,
		subject:     subject,
		displayName: displayName,
		workload:    class,
	}
}

// IsWorkload reports whether this visitor identity represents a registered
// federated workload rather than a person visitor.
func (v *VisitorIdentity) IsWorkload() bool { return v != nil && v.workload != "" }

// WorkloadClass returns the workload class ("service" or "agent"), or "" for a
// person visitor.
func (v *VisitorIdentity) WorkloadClass() string {
	if v == nil {
		return ""
	}
	return string(v.workload)
}

// ID returns the local user ID of the federated account.
func (v *VisitorIdentity) ID() string { return v.userID }

// Type returns the identity type ("visitor"). Informational only.
func (v *VisitorIdentity) Type() string { return "visitor" }

// Email returns the user's email as verified by the issuer.
func (v *VisitorIdentity) Email() string { return v.email }

// DisplayName returns the display name from the issuer's token.
func (v *VisitorIdentity) DisplayName() string { return v.displayName }

// Role returns "viewer": a visitor holds no hub role.
func (v *VisitorIdentity) Role() string { return "viewer" }

// IssuerURL returns the trusted issuer's URL.
func (v *VisitorIdentity) IssuerURL() string { return v.issuerURL }

// Subject returns the issuer's subject claim.
func (v *VisitorIdentity) Subject() string { return v.subject }

// isVisitorIdentity reports whether identity is a non-nil *VisitorIdentity.
func isVisitorIdentity(identity Identity) bool {
	v, ok := identity.(*VisitorIdentity)
	return ok && v != nil
}

// visitorIdentityFromUser rebuilds a *VisitorIdentity from a stored federated
// user row u (for paths such as decision author resolution and held-message
// redrive that reconstruct the sender's identity from the database rather than
// a live federation token). For a workload account it returns a workload
// VisitorIdentity with an empty email so the synthetic workload marker is
// never exposed, deriving the workload class from the account's HomeIssuer
// configuration (falling back to workloadClassService when the issuer is not
// currently configured); for a person account it returns a person
// VisitorIdentity with the account's federated email.
func (s *Server) visitorIdentityFromUser(u *store.User) *VisitorIdentity {
	issuer := ""
	if u.HomeIssuer != nil {
		issuer = *u.HomeIssuer
	}
	if u.IsFederatedWorkload() {
		class := workloadClassService
		if s != nil && issuer != "" {
			if _, c, ok := s.federatedWorkloadIssuer(store.NormalizeFederatedIssuer(issuer)); ok {
				class = c
			}
		}
		return NewWorkloadVisitorIdentity(u.ID, issuer, u.ID, u.DisplayName, class)
	}
	email := u.Email
	if u.FederatedEmail != nil && *u.FederatedEmail != "" {
		email = *u.FederatedEmail
	}
	return NewVisitorIdentity(u.ID, issuer, u.ID, email, u.DisplayName)
}
