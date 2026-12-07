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
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Assign picker status (ptone/scion#3329 phase 4c). A project-scope list of
// GCP service accounts can annotate each account with whether it is mapped
// on one broker profile, from the same decision the dispatch refusal uses
// (profileSAMappingDecision). It is opt-in: without the query parameters
// below the list response is unchanged. Nothing is filtered: every account
// is returned with its state, and unknown is never folded into not_mapped.

// Query parameters that turn on the assign status. assignStatus=true asks
// for it with neither profile nor broker; either of those also asks for it.
const (
	assignStatusQueryParam  = "assignStatus"
	assignProfileQueryParam = "profile"
	assignBrokerQueryParam  = "broker"
)

// GCPServiceAccountAssignStatus is one account's mapping state on the chosen
// broker profile. Reason is set only when State is unknown. Message is
// human-readable and names no account or project: those are in the fields.
type GCPServiceAccountAssignStatus struct {
	State      string `json:"state"`
	Reason     string `json:"reason,omitempty"`
	Message    string `json:"message"`
	BrokerID   string `json:"brokerId,omitempty"`
	BrokerName string `json:"brokerName,omitempty"`
	Profile    string `json:"profile,omitempty"`
	Namespace  string `json:"namespace,omitempty"`
}

// assignStatusRequest is the parsed opt-in.
type assignStatusRequest struct {
	profile string
	broker  string
}

// parseAssignStatusRequest returns the request, or nil when the caller did
// not ask for the assign status.
func parseAssignStatusRequest(r *http.Request) *assignStatusRequest {
	q := r.URL.Query()
	req := &assignStatusRequest{
		profile: strings.TrimSpace(q.Get(assignProfileQueryParam)),
		broker:  strings.TrimSpace(q.Get(assignBrokerQueryParam)),
	}
	if q.Get(assignStatusQueryParam) != "true" && req.profile == "" && req.broker == "" {
		return nil
	}
	return req
}

// authorizeAssignStatus applies the per-account status view's read gate
// (getGCPServiceAccountStatus) to a list that asked for the assign status,
// because the status exposes provider broker and profile names and the
// report's namespace. An agent may ask only from its own project; a user
// must be able to read the project. On denial it writes 403 and returns
// false. Called only when the caller asked for the assign status, so a list
// without the parameters is unchanged.
func (s *gcpService) authorizeAssignStatus(w http.ResponseWriter, r *http.Request, projectID string) bool {
	if s == nil || s.d == nil || s.d.Store() == nil {
		writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable, "Service unavailable", nil)
		return false
	}
	ctx := r.Context()
	if agent := s.agentIdentityFromContext(ctx); agent != nil {
		if agent.ProjectID() != projectID {
			Forbidden(w)
			return false
		}
		return true
	}
	project, err := s.d.Store().GetProject(ctx, projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Project")
			return false
		}
		writeErrorFromErr(w, err, "")
		return false
	}
	return s.d.Authorize(w, r, projectResource(project), ActionRead)
}

// assignStatusBroker is the broker the picker's status is decided against.
// broker is nil when none is known; missingMessage then says why.
type assignStatusBroker struct {
	broker         *store.RuntimeBroker
	missingMessage string
}

//nolint:unused // used by staying pkg/hub tests across the pkg/hub/gcp boundary
func assignStatusBrokerFor(b *store.RuntimeBroker) assignStatusBroker {
	return assignStatusBroker{broker: b}
}

// resolveAssignStatusBroker picks the broker the status is decided against,
// following agent creation's selection order (resolveRuntimeBroker) without
// its availability and permission checks, which are about dispatch rather
// than mapping:
//
//  1. the requested broker, when it names a provider of the project by id,
//     name or slug;
//  2. the project's default broker, when it is a provider (a default that is
//     not a provider gives no broker, as creation refuses it);
//  3. the hub's default broker, when it is a provider;
//  4. the project's only provider.
//
// It never fails the request: no broker gives unknown/no_broker. Only
// providers are considered, so a broker that does not serve the project is
// never described.
func (s *gcpService) resolveAssignStatusBroker(ctx context.Context, projectID, requested string) assignStatusBroker {
	if s == nil || s.d == nil || s.d.Store() == nil {
		return assignStatusBroker{missingMessage: "The project's brokers could not be read."}
	}
	st := s.d.Store()
	providers, err := st.GetProjectProviders(ctx, projectID)
	if err != nil {
		slog.Debug("assign status: listing project providers failed", "project_id", projectID, "error", err)
		return assignStatusBroker{missingMessage: "The project's brokers could not be read."}
	}
	load := func(id string) assignStatusBroker {
		b, err := st.GetRuntimeBroker(ctx, id)
		if err != nil || b == nil {
			slog.Debug("assign status: broker unavailable", "broker", id, "error", err)
			return assignStatusBroker{missingMessage: "The broker could not be read."}
		}
		return assignStatusBroker{broker: b}
	}
	// findProvider matches ref against the providers by exact id, then by the
	// live broker record's name and slug (ptone/scion#10491).
	findProvider := func(ref string) (assignStatusBroker, bool) {
		id, b, err, ok := s.d.MatchProjectProviderBroker(ctx, providers, ref)
		if !ok {
			return assignStatusBroker{}, false
		}
		if err != nil || b == nil {
			slog.Debug("assign status: broker unavailable", "broker", id, "error", err)
			return assignStatusBroker{missingMessage: "The broker could not be read."}, true
		}
		return assignStatusBroker{broker: b}, true
	}
	if requested != "" {
		if b, ok := findProvider(requested); ok {
			return b
		}
		return assignStatusBroker{missingMessage: "The requested broker is not a provider for this project."}
	}
	project, err := st.GetProject(ctx, projectID)
	if err == nil && project != nil && project.DefaultRuntimeBrokerID != "" {
		for _, p := range providers {
			if p.BrokerID == project.DefaultRuntimeBrokerID {
				return load(p.BrokerID)
			}
		}
		return assignStatusBroker{missingMessage: "The project's default broker is not one of its providers."}
	}
	if hubDefault := s.d.HubAgentDefaults().DefaultRuntimeBroker; hubDefault != "" {
		if b, ok := findProvider(hubDefault); ok {
			return b
		}
	}
	if len(providers) == 1 {
		return load(providers[0].BrokerID)
	}
	return assignStatusBroker{missingMessage: "No broker chosen, and the project has no default broker and more than one provider (or none)."}
}

// assignStatusMessages holds the fixed message for each state and reason.
var assignStatusMessages = map[string]string{
	SAMappingStateMapped: "Mapped: the broker's latest report for this profile lists a Kubernetes service account for it. " +
		"The Workload Identity IAM binding is not checked.",
	SAMappingStateCreatable: "KSA created at start: the broker creates the conventional Kubernetes service account on first start for this hub-minted account.",
	SAMappingStateNotMapped: "Not mapped: the broker's latest complete report for this profile lists no Kubernetes service account for it. " +
		"An agent assigned it on this profile is refused at start until a broker operator maps it.",
	SAMappingStateNotRequired: "No mapping needed: this profile's runtime is not Kubernetes.",

	SAMappingReasonNoProfile:           "Unknown: no profile chosen.",
	SAMappingReasonNoAccount:           "Unknown: the account has no email.",
	SAMappingReasonProfileNotOnBroker:  "Unknown: the broker has not registered a profile of this name.",
	SAMappingReasonRuntimeUnrecognized: "Unknown: the hub does not recognise this profile's runtime type, so it cannot tell whether a mapping is needed.",
	SAMappingReasonReportMissing:       "Unknown: the broker has not reported service account mappings for this profile.",
	SAMappingReasonReportIncomplete:    "Unknown: the broker's report for this profile is incomplete.",
	SAMappingReasonReportOldVersion:    "Unknown: the broker's report predates the current report version.",
	SAMappingReasonReportStale:         "Unknown: the broker's report for this profile is not recent.",
	SAMappingReasonAmbiguousMapping:    "Unknown: more than one Kubernetes service account is annotated for it; the broker decides.",
}

// assignStatusForWithCreate builds the status for one account.
func assignStatusForWithCreate(b assignStatusBroker, profile, email string, allowCreate bool, now time.Time) *GCPServiceAccountAssignStatus {
	d := profileSAMappingDecisionWithCreate(b.broker, profile, email, allowCreate, now)
	st := &GCPServiceAccountAssignStatus{
		State:      d.State,
		Reason:     d.Reason,
		BrokerName: d.Broker,
		Profile:    d.Profile,
		Namespace:  d.Namespace,
	}
	if b.broker != nil {
		st.BrokerID = b.broker.ID
	}
	switch {
	case d.Reason == SAMappingReasonNoBroker:
		st.Message = "Unknown: " + b.missingMessage
	case d.Reason != "":
		st.Message = assignStatusMessages[d.Reason]
	default:
		st.Message = assignStatusMessages[d.State]
	}
	return st
}

// annotateGCPSAAssignStatus sets the assign status on every listed account
// when req is non-nil. The broker and its profiles are read once.
func (s *gcpService) annotateGCPSAAssignStatus(ctx context.Context, items []GCPServiceAccountWithCapabilities, projectID string, req *assignStatusRequest) {
	if s == nil || s.d == nil || req == nil || len(items) == 0 {
		return
	}
	b := s.resolveAssignStatusBroker(ctx, projectID, req.broker)
	expOn := s.d.ExperimentEnabled(experiments.K8sWorkloadIdentitySetup)
	now := time.Now()
	for i := range items {
		allowCreate := expOn && items[i].Managed
		items[i].AssignStatus = assignStatusForWithCreate(b, req.profile, items[i].Email, allowCreate, now)
	}
}
