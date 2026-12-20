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
	"errors"
	"fmt"
	"net/http"
	"path/filepath"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hostedguard"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	scionrt "github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

// checkHostedRequestConfig refuses member-written config in a create or
// start request (a create's config volumes and its inline config, a start's
// inline config) on a hosted Runtime Broker. A create's config env is not
// checked: its values are used literally (never expanded or passed through
// from the broker's environment), and the broker drops or refuses the
// reserved names it must not take from it where it reads them. runtimeName
// returns the runtime the agent will run in; it is called only when there
// are volumes to check. A workstation broker checks nothing.
func (s *Server) checkHostedRequestConfig(runtimeName func() string, cfgs ...*api.ScionConfig) error {
	if s.config.WorkstationMode || !anyMemberContent(cfgs) {
		return nil
	}
	kind := ""
	if anyVolumes(cfgs) {
		kind = runtimeName()
		if isKubernetesRuntimeName(kind) {
			kind = hostedguard.RuntimeKubernetes
		}
	}
	for _, cfg := range cfgs {
		if err := hostedguard.CheckMemberConfig(cfg, hostedguard.Origin{Kind: hostedguard.OriginAgentConfig}, kind); err != nil {
			return err
		}
	}
	return nil
}

// anyMemberContent reports whether any of cfgs holds content hostedguard
// checks: volumes, env or a hub block.
func anyMemberContent(cfgs []*api.ScionConfig) bool {
	for _, cfg := range cfgs {
		if cfg != nil && (len(cfg.Volumes) > 0 || len(cfg.Env) > 0 || cfg.Hub != nil) {
			return true
		}
	}
	return false
}

func anyVolumes(cfgs []*api.ScionConfig) bool {
	for _, cfg := range cfgs {
		if cfg != nil && len(cfg.Volumes) > 0 {
			return true
		}
	}
	return false
}

// writeHostedConfigRefusal writes refused member config as a 400 with the
// hosted_config_refused code. The message names the field and the entry
// as requested, never a host path or a value.
func writeHostedConfigRefusal(w http.ResponseWriter, err error) {
	writeError(w, http.StatusBadRequest, hostedguard.ErrorCode, err.Error(), nil)
}

// hostedConfigRefusalFrom reports whether err is (or wraps) refused member
// config raised inside Manager.Preflight, Provision or Start (a harness
// config's volumes on a hosted broker).
func hostedConfigRefusalFrom(err error) (*hostedguard.RefusalError, bool) {
	var re *hostedguard.RefusalError
	if errors.As(err, &re) {
		return re, true
	}
	return nil, false
}

// writeHostedConfigRefusalDetails writes re as writeHostedConfigRefusal
// does, with the operation's error details. Only re's own text is sent:
// what wraps it can name broker paths.
func writeHostedConfigRefusalDetails(w http.ResponseWriter, re *hostedguard.RefusalError, details map[string]interface{}) {
	writeError(w, http.StatusBadRequest, hostedguard.ErrorCode, re.Error(), details)
}

// workspaceNotPermittedFrom reports whether err is (or wraps) a typed
// workspace_not_permitted LaunchFailure raised on a hosted broker and returns
// its normalized safe reason code (or "" if unset/unrecognized).
func workspaceNotPermittedFrom(err error) (string, bool) {
	var lf *scionrt.LaunchFailure
	if !errors.As(err, &lf) || lf.Code != api.LaunchCodeWorkspaceNotPermitted {
		return "", false
	}
	return api.NormalizeWorkspaceNotPermittedReason(lf.Reason), true
}

// writeWorkspaceNotPermitted writes a hosted explicit-workspace refusal as a
// 400 with the workspace_not_permitted code, a safe reason code in details
// (when known), and fixed public text (never leaking broker host paths).
func writeWorkspaceNotPermitted(w http.ResponseWriter, reason string, details map[string]interface{}) {
	norm := api.NormalizeWorkspaceNotPermittedReason(reason)
	out := details
	if norm != "" {
		out = make(map[string]interface{}, len(details)+1)
		for k, v := range details {
			out[k] = v
		}
		out[api.BrokerErrDetailReason] = norm
	}
	writeError(w, http.StatusBadRequest, api.LaunchCodeWorkspaceNotPermitted, api.WorkspaceNotPermittedMessage(norm), out)
}

// hostedWorkspaceValidationProjectPath derives the target project's root path
// for early hosted explicit-workspace validation before any filesystem side
// effects. It fails closed whenever the target project is missing or ambiguous.
func (s *Server) hostedWorkspaceValidationProjectPath(req CreateAgentRequest) (string, error) {
	if req.ProjectPath != "" {
		return req.ProjectPath, nil
	}
	slug, isGlobal := splitHubGlobalSlug(req.ProjectPath, req.ProjectSlug)
	if isGlobal {
		globalDir, err := config.GetGlobalDir()
		if err != nil {
			return "", fmt.Errorf("resolve global dir for hosted workspace validation: %w", err)
		}
		return globalDir, nil
	}
	if slug == "" {
		return "", errors.New("hosted workspace validation: target project is not specified")
	}
	if s.config.StorageLayout.Backend.Shared() {
		if req.ProjectID == "" {
			return "", errors.New("hosted workspace validation: missing project ID for shared storage project")
		}
		root, err := s.config.StorageLayout.ProjectRoot(req.ProjectID)
		if err != nil {
			return "", fmt.Errorf("resolve shared project root for hosted workspace validation: %w", err)
		}
		return root.HostPath, nil
	}
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		return "", fmt.Errorf("resolve global dir for hosted workspace validation: %w", err)
	}
	return filepath.Join(globalDir, projectkeys.ProjectsDir, slug), nil
}

// templatePreflightErrorFrom reports whether err is (or wraps) a
// *config.TemplatePreflightError raised inside Manager.Preflight, Provision,
// or Start (for example a template carrying a removed top-level 'harness'
// field or invalid volumes/services/mcp_servers/clone_depth/sparse_paths/message_mode).
func templatePreflightErrorFrom(err error) (*config.TemplatePreflightError, bool) {
	var tpe *config.TemplatePreflightError
	if errors.As(err, &tpe) {
		return tpe, true
	}
	return nil, false
}

// writeTemplatePreflightError writes a template preflight refusal as a 422
// template_error naming the offending template config field, never leaking
// broker filesystem paths.
func writeTemplatePreflightError(w http.ResponseWriter, op string, tpe *config.TemplatePreflightError, details map[string]interface{}) {
	out := make(map[string]interface{}, len(details)+1)
	for k, v := range details {
		out[k] = v
	}
	if tpe.Field != "" {
		out["field"] = tpe.Field
	}
	if len(out) == 0 {
		out = nil
	}
	writeError(w, http.StatusUnprocessableEntity, ErrCodeTemplateError, failedOpText(op)+": "+tpe.PublicMessage(), out)
}
