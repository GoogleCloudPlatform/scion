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

package runtimebroker

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// kubernetesBlockIdentity is the result of resolving a GCP identity "block"
// dispatch on the Kubernetes runtime. The zero value (nil Identity) means
// the dispatch is not one.
type kubernetesBlockIdentity struct {
	// Identity is threaded onto StartOptions.KubernetesBlockIdentity.
	Identity *api.KubernetesBlockIdentity
	// Selection is the profile and runtime entry the block ServiceAccount
	// was read from. The start and restart handlers compare it with their
	// own later resolution.
	Selection dispatchProfileSelection
}

// resolveKubernetesBlockIdentity resolves how a GCP identity "block"
// dispatch on the Kubernetes runtime runs (ptone/scion#4034). It returns a
// zero value and nil error when the dispatch is not a Kubernetes "block"
// dispatch.
//
// GKE cannot give a single pod "no GCP identity" on a Workload Identity node
// pool, so block on Kubernetes means a zero-privilege identity: the pod runs
// as the operator's block ServiceAccount (kubernetes_block_service_account
// on the selected profile, then its runtime entry), or, when none is
// configured, as the namespace's default ServiceAccount, deferring to the
// namespace admin for what that account may do. Either way the Kubernetes
// runtime also turns off the API token mount and requires Workload Identity
// nodes. Block never falls back to passthrough.
//
// Like the "assign" mapping, the setting is read only from the broker's own
// global settings and the DB-backed overlay, never from a project's
// settings.yaml: it decides which identity the pod gets.
func (s *Server) resolveKubernetesBlockIdentity(in startContextInputs, isKubernetes bool, gcpMetadataMode, profile string) (kubernetesBlockIdentity, *startContextError) {
	if !isKubernetes || gcpMetadataMode != store.GCPMetadataModeBlock {
		return kubernetesBlockIdentity{}, nil
	}

	sel, err := s.resolveDispatchProfileSelectionWithError(api.StartOptions{
		ProjectPath: in.ProjectPath,
		Profile:     profile,
	})
	if err != nil {
		return kubernetesBlockIdentity{}, &startContextError{
			Status:  http.StatusInternalServerError,
			Message: fmt.Sprintf("loading the project's settings to select the profile and runtime entry for GCP identity mode %q: %v", store.GCPMetadataModeBlock, err),
		}
	}

	var ksaName string
	var configured bool
	var operatorNamespace string
	if s.isFlat() {
		// A flat instance's block ServiceAccount is its own (the instance
		// snapshot); omitted means the namespace's default ServiceAccount.
		ksaName, configured = s.flatK8sIdentity.blockAccount()
		operatorNamespace = s.flatInstanceNamespace()
	} else {
		vs, _, err := config.LoadGlobalSettingsWithOverlay()
		if err != nil {
			return kubernetesBlockIdentity{}, &startContextError{
				Status:  http.StatusInternalServerError,
				Message: "loading the broker's global settings for the Kubernetes block ServiceAccount: " + err.Error(),
			}
		}
		ksaName, configured = vs.ResolveKubernetesBlockServiceAccountForSelection(sel.ProfileName, sel.RuntimeEntryName)
		operatorNamespace = resolveAssignNamespace(vs, sel.RuntimeEntryName)
	}
	if configured {
		// settings.yaml can be hand-edited without the schema validator.
		if err := config.ValidateKubernetesBlockServiceAccount(ksaName); err != nil {
			return kubernetesBlockIdentity{}, &startContextError{Status: http.StatusBadRequest, Message: err.Error()}
		}
	}

	// A request-level serviceAccountName that differs from the block
	// ServiceAccount is refused rather than silently replaced: the caller
	// asked for both no GCP identity and a specific Kubernetes identity.
	// A request-level namespace that differs from the operator runtime
	// namespace is likewise refused so a block-mode pod cannot escape into
	// another namespace and inherit that namespace's default or same-named
	// KSA Workload Identity bindings.
	explicitKSA, explicitNamespace := explicitKubernetesIdentity(in)
	if explicitKSA != "" && explicitKSA != ksaName {
		want := fmt.Sprintf("the block ServiceAccount %q", ksaName)
		if !configured {
			want = "the namespace's default ServiceAccount, since no kubernetes_block_service_account is configured"
		}
		return kubernetesBlockIdentity{}, &startContextError{
			Status: http.StatusBadRequest,
			Message: fmt.Sprintf(
				"explicit Kubernetes ServiceAccount %q conflicts with GCP identity mode %q, which runs the pod as %s; remove the explicit serviceAccountName",
				explicitKSA, store.GCPMetadataModeBlock, want),
		}
	}
	if ns := strings.TrimSpace(explicitNamespace); ns != "" && ns != strings.TrimSpace(operatorNamespace) {
		if s.isFlat() {
			return kubernetesBlockIdentity{}, &startContextError{
				Status: http.StatusBadRequest,
				Message: fmt.Sprintf(
					"explicit Kubernetes namespace %q does not match the namespace %q of this flat Runtime Broker instance for GCP identity mode %q; remove the explicit namespace, or select an instance in that namespace",
					ns, operatorNamespace, store.GCPMetadataModeBlock),
			}
		}
		return kubernetesBlockIdentity{}, &startContextError{
			Status: http.StatusBadRequest,
			Message: fmt.Sprintf(
				"explicit Kubernetes namespace %q does not match the namespace %q from the broker's runtime settings for GCP identity mode %q; remove the explicit namespace, or select a runtime entry that sets it",
				ns, operatorNamespace, store.GCPMetadataModeBlock),
		}
	}

	return kubernetesBlockIdentity{
		Identity:  &api.KubernetesBlockIdentity{ServiceAccountName: ksaName},
		Selection: sel,
	}, nil
}

// rejectKubernetesBlockRuntimeChange refuses a start or restart whose later,
// authoritative resolution does not match what buildStartContext resolved
// the GCP identity "block" settings for:
//
//   - block settings were resolved for Kubernetes, but the later runtime is
//     not Kubernetes, or the later profile or runtime entry differs from the
//     one the block ServiceAccount was read from;
//   - the mode is "block", but no Kubernetes block settings were resolved
//     (buildStartContext classified a non-Kubernetes runtime) and the later
//     runtime is Kubernetes.
//
// Running either dispatch could start a block pod without the block
// ServiceAccount, the token-mount setting or the node selector, so it is
// refused before any side effect. Never falls back to passthrough.
func rejectKubernetesBlockRuntimeChange(opts api.StartOptions, early *dispatchProfileSelection, resolvedRuntimeType string, lateSelection func() dispatchProfileSelection) *startContextError {
	lateIsKubernetes := isKubernetesRuntimeName(resolvedRuntimeType)
	var msg string
	switch {
	case opts.KubernetesBlockIdentity != nil:
		var was dispatchProfileSelection
		if early != nil {
			was = *early
		}
		if !lateIsKubernetes {
			wasText, _, remedy := identityChangeWording(was, dispatchProfileSelection{}, ", ")
			msg = fmt.Sprintf(
				"GCP identity mode %q was resolved for the Kubernetes runtime (%s), but this dispatch now resolves to runtime %q; %s",
				store.GCPMetadataModeBlock, wasText, resolvedRuntimeType, remedy)
		} else if early != nil {
			if late := lateSelection(); late != was {
				wasText, lateText, remedy := identityChangeWording(was, late, " and ")
				msg = fmt.Sprintf(
					"GCP identity mode %q was resolved for %s, but this dispatch now resolves to %s; %s",
					store.GCPMetadataModeBlock, wasText, lateText, remedy)
			}
		}
	case opts.Env["SCION_METADATA_MODE"] == store.GCPMetadataModeBlock:
		if lateIsKubernetes {
			msg = fmt.Sprintf(
				"GCP identity mode %q was resolved for a non-Kubernetes runtime, but this dispatch now resolves to the Kubernetes runtime %q; %s",
				store.GCPMetadataModeBlock, resolvedRuntimeType, legacyIdentityChangeRemedy)
		}
	}
	if msg == "" {
		return nil
	}
	return &startContextError{Status: http.StatusConflict, Message: msg}
}
