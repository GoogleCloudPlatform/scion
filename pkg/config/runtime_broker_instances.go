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

package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
	yamlv3 "gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

// Flat Runtime Broker instance settings (.design/flat-runtime-brokers-contract.md
// section 2).

// RuntimeBrokerInstanceKeyPattern is the frozen shape of an instance key.
const RuntimeBrokerInstanceKeyPattern = `^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`

var runtimeBrokerInstanceKeyRe = regexp.MustCompile(RuntimeBrokerInstanceKeyPattern)

// Runtime target types accepted in server.broker.instances.
const (
	RuntimeTargetTypeDocker     = "docker"
	RuntimeTargetTypeKubernetes = "kubernetes"
	RuntimeTargetTypeCloudRun   = "cloudrun"
)

// Workload classes accepted by flat Runtime Broker instances.
const (
	BrokerWorkloadAgents   = "agents"
	BrokerWorkloadDesktops = "desktops"
)

// IsValidBrokerWorkload reports whether w is a recognized broker workload class.
func IsValidBrokerWorkload(w string) bool {
	return w == BrokerWorkloadAgents || w == BrokerWorkloadDesktops
}

// EffectiveBrokerWorkloads resolves the effective supported and enabled
// workload sets for a flat Runtime Broker instance. Unspecified (nil) sets
// default to agent-only (["agents"]); an explicit non-nil empty slice stays
// empty.
func EffectiveBrokerWorkloads(supported, enabled []string) (effSupported, effEnabled []string) {
	if supported == nil {
		effSupported = []string{BrokerWorkloadAgents}
	} else {
		effSupported = slices.Clone(supported)
	}
	if enabled == nil {
		effEnabled = []string{BrokerWorkloadAgents}
	} else {
		effEnabled = slices.Clone(enabled)
	}
	return effSupported, effEnabled
}

// BrokerWorkloadEligible reports whether workload is both technically
// supported and locally enabled on a broker instance.
func BrokerWorkloadEligible(supported, enabled []string, workload string) bool {
	effSupported, effEnabled := EffectiveBrokerWorkloads(supported, enabled)
	return slices.Contains(effSupported, workload) && slices.Contains(effEnabled, workload)
}

func validateBrokerWorkloadList(path string, workloads []string) []ValidationError {
	var errs []ValidationError
	seen := make(map[string]bool, len(workloads))
	for i, w := range workloads {
		if !IsValidBrokerWorkload(w) {
			errs = append(errs, ValidationError{
				Path:    fmt.Sprintf("%s[%d]", path, i),
				Message: fmt.Sprintf("unsupported workload %q (supported: agents, desktops)", w),
			})
			continue
		}
		if seen[w] {
			errs = append(errs, ValidationError{
				Path:    fmt.Sprintf("%s[%d]", path, i),
				Message: fmt.Sprintf("duplicate workload %q", w),
			})
			continue
		}
		seen[w] = true
	}
	return errs
}

// ErrRuntimeBrokerInstancesInServerYAML is returned by LoadGlobalConfig when a
// legacy server.yaml configures runtimeBroker.instances.
var ErrRuntimeBrokerInstancesInServerYAML = errors.New(
	"runtimeBroker.instances is only supported under server.broker.instances in settings.yaml")

// RuntimeBrokerHostingError is the fail-closed refusal of a flat instance
// whose Hub is not in the same process and whose remote activation the host
// did not validate (runtimebroker.FlatInstanceConfig.RemoteCredentials). Its
// message is the frozen text of contract section 2; validated remote hosting
// never reaches it.
type RuntimeBrokerHostingError struct {
	InstanceKey string
}

// Code returns the frozen error code.
func (e *RuntimeBrokerHostingError) Code() string {
	return api.ErrCodeFlatRuntimeBrokerRemoteUnsupported
}

func (e *RuntimeBrokerHostingError) Error() string {
	return "server.broker.instances requires the Hub in the same process in this release; " +
		"remote flat Runtime Broker hosting arrives in P2 (ptone/scion#3271). " +
		"Remove server.broker.instances to run this host as a legacy Runtime Broker"
}

// ValidateRuntimeBrokerInstances checks server.broker.instances and returns
// one ValidationError per problem, each naming its settings path. There is
// no policy limit on the number of instances (P2.1); each key must be
// unique.
func ValidateRuntimeBrokerInstances(instances []V1RuntimeBrokerInstanceConfig) []ValidationError {
	var errs []ValidationError
	firstIndex := map[string]int{}
	for i, inst := range instances {
		p := fmt.Sprintf("server.broker.instances[%d]", i)
		if inst.Key == "" || !runtimeBrokerInstanceKeyRe.MatchString(inst.Key) {
			errs = append(errs, ValidationError{Path: p + ".key",
				Message: fmt.Sprintf("invalid instance key %q (must match %s)", inst.Key, RuntimeBrokerInstanceKeyPattern)})
		} else if j, dup := firstIndex[inst.Key]; dup {
			errs = append(errs, duplicateInstanceKeyError(i, j, inst.Key))
		} else {
			firstIndex[inst.Key] = i
		}
		if inst.Name == "" {
			errs = append(errs, ValidationError{Path: p + ".name", Message: "name is required"})
		}
		if d := inst.AgentDefaults; d != nil {
			errs = append(errs, validateInstanceAgentDefaults(p+".agent_defaults", d)...)
		}
		errs = append(errs, validateBrokerWorkloadList(p+".supported_workloads", inst.SupportedWorkloads)...)
		errs = append(errs, validateBrokerWorkloadList(p+".enabled_workloads", inst.EnabledWorkloads)...)
		t := inst.RuntimeTarget
		if t == nil || t.Type == "" {
			errs = append(errs, ValidationError{Path: p + ".runtime_target.type", Message: "runtime_target.type is required"})
			continue
		}
		switch t.Type {
		case RuntimeTargetTypeDocker:
			errs = append(errs, fieldsNotValidFor(p, t.Type, kubernetesOnlyFieldsSet(t))...)
			errs = append(errs, fieldsNotValidFor(p, t.Type, cloudRunOnlyFieldsSet(t))...)
			errs = append(errs, validateInstanceRemovedStorageOverrides(p, t)...)
		case RuntimeTargetTypeKubernetes:
			errs = append(errs, fieldsNotValidFor(p, t.Type, dockerOnlyFieldsSet(t))...)
			errs = append(errs, fieldsNotValidFor(p, t.Type, cloudRunOnlyFieldsSet(t))...)
			if t.Kubeconfig != "" && !validInstanceKubeconfigPath(t.Kubeconfig) {
				errs = append(errs, ValidationError{Path: p + ".runtime_target.kubeconfig",
					Message: fmt.Sprintf("kubeconfig must be one absolute local file path (no ~, environment variables or path list): %q", t.Kubeconfig)})
			}
			if t.KubernetesBlockServiceAccount != "" {
				if err := ValidateKubernetesBlockServiceAccount(t.KubernetesBlockServiceAccount); err != nil {
					errs = append(errs, ValidationError{Path: p + ".runtime_target.kubernetes_block_service_account", Message: err.Error()})
				}
			}
			if err := ValidateKubernetesServiceAccountMappings(t.KubernetesServiceAccountMappings); err != nil {
				errs = append(errs, ValidationError{Path: p + ".runtime_target.kubernetes_service_account_mappings", Message: err.Error()})
			}
			if err := ValidateWorkloadIdentityPool(t.WorkloadIdentityPool); err != nil {
				errs = append(errs, ValidationError{Path: p + ".runtime_target.workload_identity_pool", Message: err.Error()})
			}
			if t.GCPServiceAccount != "" {
				if err := validateKubernetesGCPServiceAccount(t.GCPServiceAccount); err != nil {
					errs = append(errs, ValidationError{Path: p + ".runtime_target.gcp_service_account", Message: err.Error()})
				}
			}
			if err := ValidateSharedDirSize(t.SharedDirSize); err != nil {
				errs = append(errs, ValidationError{Path: p + ".runtime_target.shared_dir_size", Message: err.Error()})
			}
			if t.PriorityClassName != "" {
				if verrs := validation.IsDNS1123Subdomain(t.PriorityClassName); len(verrs) > 0 {
					errs = append(errs, ValidationError{Path: p + ".runtime_target.priority_class_name",
						Message: fmt.Sprintf("%q is not a valid Kubernetes PriorityClass name: %s", t.PriorityClassName, strings.Join(verrs, "; "))})
				}
			}
			errs = append(errs, ValidatePlacementFields(p+".runtime_target", t.NodeSelector, t.Tolerations, t.RuntimeClassName)...)
			errs = append(errs, validateInstanceRemovedStorageOverrides(p, t)...)
		case RuntimeTargetTypeCloudRun:
			errs = append(errs, fieldsNotValidFor(p, t.Type, dockerOnlyFieldsSet(t))...)
			errs = append(errs, fieldsNotValidFor(p, t.Type, kubernetesOnlyFieldsSet(t))...)
			errs = append(errs, validateCloudRunTarget(p+".runtime_target", t)...)
			errs = append(errs, validateInstanceRemovedStorageOverrides(p, t)...)
		default:
			errs = append(errs, ValidationError{Path: p + ".runtime_target.type",
				Message: fmt.Sprintf("unsupported runtime target type %q (supported: docker, kubernetes, cloudrun)", t.Type)})
		}
	}
	sort.SliceStable(errs, func(a, b int) bool { return errs[a].Path < errs[b].Path })
	return errs
}

// dockerOnlyFieldsSet returns the settings names of the Docker-only
// runtime_target fields t sets, in a fixed order. hardened false is unset;
// true is set.
func dockerOnlyFieldsSet(t *V1RuntimeTargetConfig) []string {
	var set []string
	if t.Hardened {
		set = append(set, "hardened")
	}
	return set
}

// kubernetesOnlyFieldsSet returns the settings names of the Kubernetes-only
// runtime_target fields t sets, in a fixed order. gke false and an absent
// safe_to_evict are unset; any other value of them is set.
func kubernetesOnlyFieldsSet(t *V1RuntimeTargetConfig) []string {
	var set []string
	for _, f := range []struct {
		field string
		set   bool
	}{{"context", t.Context != ""}, {"namespace", t.Namespace != ""}, {"kubeconfig", t.Kubeconfig != ""},
		{"kubernetes_block_service_account", t.KubernetesBlockServiceAccount != ""},
		{"shared_dir_storage_class", t.SharedDirStorageClass != ""}, {"shared_dir_size", t.SharedDirSize != ""},
		{"priority_class_name", t.PriorityClassName != ""}, {"runtime_class_name", t.RuntimeClassName != ""},
		{"kubernetes_service_account_mappings", len(t.KubernetesServiceAccountMappings) > 0},
		{"workload_identity_pool", t.WorkloadIdentityPool != ""},
		{"create_service_accounts", t.CreateServiceAccounts},
		{"gcp_service_account", t.GCPServiceAccount != ""},
		{"gke", t.GKE}, {"safe_to_evict", t.SafeToEvict != nil},
		{"node_selector", len(t.NodeSelector) > 0}, {"tolerations", len(t.Tolerations) > 0}} {
		if f.set {
			set = append(set, f.field)
		}
	}
	return set
}

// cloudRunOnlyFieldsSet returns the settings names of the Cloud-Run-only
// runtime_target fields t sets, in a fixed order.
func cloudRunOnlyFieldsSet(t *V1RuntimeTargetConfig) []string {
	var set []string
	for _, f := range []struct {
		field string
		set   bool
	}{
		{"project_id", t.ProjectID != ""},
		{"region", t.Region != ""},
		{"service_account", t.ServiceAccount != ""},
		{"block_service_account", t.BlockServiceAccount != ""},
		{"assignable_service_accounts", len(t.AssignableServiceAccounts) > 0},
		{"network", t.Network != ""},
		{"subnetwork", t.Subnetwork != ""},
		{"credentials_file", t.CredentialsFile != ""},
	} {
		if f.set {
			set = append(set, f.field)
		}
	}
	return set
}

// fieldsNotValidFor reports each named runtime_target field as not valid
// for runtime target type typ.
func fieldsNotValidFor(p, typ string, fields []string) []ValidationError {
	var errs []ValidationError
	for _, f := range fields {
		errs = append(errs, ValidationError{Path: p + ".runtime_target." + f,
			Message: "field not valid for runtime target type " + typ})
	}
	return errs
}

// Cloud Run runtime_target forms (contract amendment P5-CR, CR2). The JSON
// schema mirrors each pattern, so scion config validate agrees with
// ValidateRuntimeBrokerInstances.
var (
	cloudRunProjectIDRe = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)
	cloudRunRegionRe    = regexp.MustCompile(`^[a-z]+-[a-z]+[0-9]+$`)
	// cloudRunServiceAccountRe is a user-managed service account:
	// <name>@<project_id>.iam.gserviceaccount.com, both parts in GCP ID form.
	cloudRunServiceAccountRe = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]@[a-z][a-z0-9-]{4,28}[a-z0-9]\.iam\.gserviceaccount\.com$`)
	// cloudRunServiceAgentRe is a Google-managed service agent that the
	// user-managed form would also match: service-<project number>@... or
	// any account in a gcp-sa-* domain.
	cloudRunServiceAgentRe = regexp.MustCompile(`^service-[0-9]+@|@gcp-sa-`)
	// cloudRunComputeDefaultSARe is a project's default compute service
	// account. It is matched against the lower-cased address.
	cloudRunComputeDefaultSARe = regexp.MustCompile(`^[0-9]+-compute@developer\.gserviceaccount\.com$`)
)

// cloudRunAppEngineDefaultSADomain is the domain of a project's App Engine
// default service account, <project_id>@appspot.gserviceaccount.com.
const cloudRunAppEngineDefaultSADomain = "@appspot.gserviceaccount.com"

const cloudRunIAMServiceAccountSuffix = ".iam.gserviceaccount.com"

// FlatCloudRunGCPHostPair parses the normalized GCP host service account email
// and project ID from a flat Cloud Run instance's runtime_target.service_account
// (<name>@<project>.iam.gserviceaccount.com). Non-cloudrun targets, nil targets,
// and empty or malformed addresses return ("", "") without panicking.
func FlatCloudRunGCPHostPair(inst V1RuntimeBrokerInstanceConfig) (email, projectID string) {
	if inst.RuntimeTarget == nil || inst.RuntimeTarget.Type != RuntimeTargetTypeCloudRun {
		return "", ""
	}
	normalized := strings.ToLower(strings.TrimSpace(inst.RuntimeTarget.ServiceAccount))
	if normalized == "" {
		return "", ""
	}
	name, domain, ok := strings.Cut(normalized, "@")
	if !ok || name == "" || !strings.HasSuffix(domain, cloudRunIAMServiceAccountSuffix) {
		return "", ""
	}
	proj := strings.TrimSuffix(domain, cloudRunIAMServiceAccountSuffix)
	if proj == "" {
		return "", ""
	}
	return normalized, proj
}

// FlatKubernetesGCPHostPair parses and validates the normalized GCP host
// service account email and project ID from a flat Kubernetes instance's
// runtime_target.gcp_service_account (<name>@<project>.iam.gserviceaccount.com).
// Non-kubernetes targets, nil targets, empty addresses, default Compute Engine
// and App Engine service accounts, Google-managed service agents, and malformed
// addresses return ("", "") without panicking.
func FlatKubernetesGCPHostPair(inst V1RuntimeBrokerInstanceConfig) (email, projectID string) {
	if inst.RuntimeTarget == nil || inst.RuntimeTarget.Type != RuntimeTargetTypeKubernetes {
		return "", ""
	}
	normalized := strings.ToLower(strings.TrimSpace(inst.RuntimeTarget.GCPServiceAccount))
	if normalized == "" {
		return "", ""
	}
	if err := validateKubernetesGCPServiceAccount(normalized); err != nil {
		return "", ""
	}
	_, domain, ok := strings.Cut(normalized, "@")
	if !ok || !strings.HasSuffix(domain, cloudRunIAMServiceAccountSuffix) {
		return "", ""
	}
	proj := strings.TrimSuffix(domain, cloudRunIAMServiceAccountSuffix)
	if proj == "" {
		return "", ""
	}
	return normalized, proj
}

// validateKubernetesGCPServiceAccount checks runtime_target.gcp_service_account
// for a flat Kubernetes instance: only a lower-case user-managed custom IAM
// service account (<name>@<project_id>.iam.gserviceaccount.com, excluding
// Google-managed service agents) is accepted. Default Compute Engine
// (*-compute@developer.gserviceaccount.com) and App Engine
// (*@appspot.gserviceaccount.com) service accounts are explicitly refused.
func validateKubernetesGCPServiceAccount(sa string) error {
	lower := strings.ToLower(strings.TrimSpace(sa))
	switch {
	case cloudRunComputeDefaultSARe.MatchString(lower) || strings.HasSuffix(lower, cloudRunAppEngineDefaultSADomain):
		return errors.New("the project default service accounts are not allowed")
	case !cloudRunServiceAccountRe.MatchString(sa) || cloudRunServiceAgentRe.MatchString(sa):
		return errors.New("gcp_service_account must be a user-managed service account (name@project.iam.gserviceaccount.com)")
	default:
		return nil
	}
}

// cloudRunDefaultServiceAccount reports whether sa is one of the two project
// default service account forms of contract amendment P5-CR, CR2: the
// compute default (<number>-compute@developer.gserviceaccount.com) or the
// instance project's App Engine default (<projectID>@appspot.gserviceaccount.com).
// The comparison ignores case. Every other address, other appspot addresses
// included, is left to the user-managed form check, which refuses it.
func cloudRunDefaultServiceAccount(sa, projectID string) bool {
	lower := strings.ToLower(strings.TrimSpace(sa))
	return cloudRunComputeDefaultSARe.MatchString(lower) ||
		(projectID != "" && lower == strings.ToLower(projectID)+cloudRunAppEngineDefaultSADomain)
}

const maxCloudRunAssignableServiceAccounts = 64

// validateCloudRunServiceAccountForm checks one Cloud Run service account
// address against contract amendment P5-CR, CR2: neither project default
// service account is allowed, and only a lower-case user-managed service
// account (<name>@<project_id>.iam.gserviceaccount.com, excluding Google
// service agents) is accepted. Callers check emptiness first because each
// field has its own required message.
func validateCloudRunServiceAccountForm(fieldLabel, sa, projectID string) error {
	switch {
	case cloudRunDefaultServiceAccount(sa, projectID):
		return errors.New("the project default service accounts are not allowed")
	case !cloudRunServiceAccountRe.MatchString(sa) || cloudRunServiceAgentRe.MatchString(sa):
		return fmt.Errorf("%s must be a user-managed service account (name@project.iam.gserviceaccount.com)", fieldLabel)
	default:
		return nil
	}
}

// validateCloudRunTarget checks the Cloud Run fields of a cloudrun
// runtime_target at path (server.broker.instances[<i>].runtime_target).
// Only the form is checked here; the credentials file itself (existence,
// type, owner, mode, parse), project resolution and region validity are
// checked on the host when the instance activates.
func validateCloudRunTarget(path string, t *V1RuntimeTargetConfig) []ValidationError {
	var errs []ValidationError
	add := func(field, msg string) {
		errs = append(errs, ValidationError{Path: path + "." + field, Message: msg})
	}
	switch {
	case t.ProjectID == "":
		add("project_id", "project_id is required for runtime target type cloudrun")
	case strings.Contains(t.ProjectID, ":"):
		add("project_id", fmt.Sprintf("domain-scoped project IDs are not supported: %q", t.ProjectID))
	case !cloudRunProjectIDRe.MatchString(t.ProjectID):
		add("project_id", fmt.Sprintf("project_id must be a GCP project ID (6 to 30 lower-case letters, digits or hyphens, starting with a letter): %q", t.ProjectID))
	}
	switch {
	case t.Region == "":
		add("region", "region is required for runtime target type cloudrun (e.g. us-central1)")
	case !cloudRunRegionRe.MatchString(t.Region):
		add("region", fmt.Sprintf("region must be a Cloud Run region (e.g. us-central1): %q", t.Region))
	}
	if t.ServiceAccount == "" {
		add("service_account", "service_account is required for runtime target type cloudrun; the platform default compute identity is never implied")
	} else if err := validateCloudRunServiceAccountForm("service_account", t.ServiceAccount, t.ProjectID); err != nil {
		add("service_account", err.Error())
	}
	if t.BlockServiceAccount == "" {
		add("block_service_account", path+".block_service_account is required: agents with no GCP identity run as this no-role account")
	} else if err := validateCloudRunServiceAccountForm("block_service_account", t.BlockServiceAccount, t.ProjectID); err != nil {
		add("block_service_account", err.Error())
	}
	if len(t.AssignableServiceAccounts) > maxCloudRunAssignableServiceAccounts {
		add("assignable_service_accounts", fmt.Sprintf("assignable_service_accounts accepts at most %d entries (got %d)", maxCloudRunAssignableServiceAccounts, len(t.AssignableServiceAccounts)))
	} else {
		seen := make(map[string]int, len(t.AssignableServiceAccounts))
		for i, sa := range t.AssignableServiceAccounts {
			elemField := fmt.Sprintf("assignable_service_accounts[%d]", i)
			if sa == "" {
				add(elemField, elemField+" must be a user-managed service account (name@project.iam.gserviceaccount.com)")
				continue
			}
			if err := validateCloudRunServiceAccountForm(elemField, sa, t.ProjectID); err != nil {
				add(elemField, err.Error())
				continue
			}
			lower := strings.ToLower(sa)
			if prev, dup := seen[lower]; dup {
				add(elemField, fmt.Sprintf("duplicate service account %q in assignable_service_accounts (also at index %d)", sa, prev))
				continue
			}
			seen[lower] = i
		}
	}
	errs = append(errs, cloudRunServiceAccountOverlapErrors(path, t)...)
	if t.Network == "" && t.Subnetwork == "" {
		add("network", "a VPC network or subnetwork is required: Cloud Run agents mount the NFS share over the VPC")
	}
	switch {
	case t.CredentialsFile == "":
		add("credentials_file", "credentials_file is required for runtime target type cloudrun")
	case !validInstanceCredentialsFilePath(t.CredentialsFile):
		add("credentials_file", fmt.Sprintf("credentials_file must be one clean absolute local file path (no ~, environment variables, path list, \"//\", \".\" or \"..\" element or trailing \"/\"): %q", t.CredentialsFile))
	}
	return errs
}

// cloudRunServiceAccountOverlapErrors reports cross-field Cloud Run
// service-account errors that the JSON schema cannot express: a form-valid
// block_service_account must differ from service_account and must not appear
// among unique, form-valid assignable_service_accounts entries.
func cloudRunServiceAccountOverlapErrors(path string, t *V1RuntimeTargetConfig) []ValidationError {
	if t == nil || t.Type != RuntimeTargetTypeCloudRun || t.BlockServiceAccount == "" {
		return nil
	}
	if validateCloudRunServiceAccountForm("block_service_account", t.BlockServiceAccount, t.ProjectID) != nil {
		return nil
	}
	var errs []ValidationError
	if t.ServiceAccount != "" && strings.EqualFold(t.BlockServiceAccount, t.ServiceAccount) {
		errs = append(errs, ValidationError{
			Path:    path + ".block_service_account",
			Message: "block_service_account must differ from service_account: agents with no GCP identity run as this no-role account",
		})
	}
	if len(t.AssignableServiceAccounts) <= maxCloudRunAssignableServiceAccounts {
		seen := make(map[string]struct{}, len(t.AssignableServiceAccounts))
		for i, sa := range t.AssignableServiceAccounts {
			elemField := fmt.Sprintf("assignable_service_accounts[%d]", i)
			if sa == "" || validateCloudRunServiceAccountForm(elemField, sa, t.ProjectID) != nil {
				continue
			}
			lower := strings.ToLower(sa)
			if _, dup := seen[lower]; dup {
				continue
			}
			seen[lower] = struct{}{}
			if strings.EqualFold(sa, t.BlockServiceAccount) {
				errs = append(errs, ValidationError{
					Path:    path + "." + elemField,
					Message: "block_service_account must not appear in assignable_service_accounts",
				})
			}
		}
	}
	return errs
}

// RuntimeBrokerInstanceCloudRunServiceAccounts reports cross-field Cloud Run
// service-account errors that the JSON schema cannot express (block account
// equal to service_account or listed in assignable_service_accounts), so
// ValidateSettings and LoadRuntimeBrokerInstances stay in parity.
func RuntimeBrokerInstanceCloudRunServiceAccounts(instances []V1RuntimeBrokerInstanceConfig) []ValidationError {
	var errs []ValidationError
	for i, inst := range instances {
		errs = append(errs, cloudRunServiceAccountOverlapErrors(
			fmt.Sprintf("server.broker.instances[%d].runtime_target", i),
			inst.RuntimeTarget,
		)...)
	}
	return errs
}

// validInstanceCredentialsFilePath reports whether p is one absolute local
// file path: it starts with "/", names more than the root, has no ~, $
// (environment syntax) or path-list separator (":" or ";"), and is already
// clean (no "//", "." or ".." element and no trailing "/"), so the path that
// is checked and logged is the path that is opened. It is never expanded;
// the file itself is checked when the instance activates.
func validInstanceCredentialsFilePath(p string) bool {
	return strings.HasPrefix(p, "/") && !strings.ContainsAny(p, "~$:;") && strings.Trim(p, "/") != "" && path.Clean(p) == p
}

// validateInstanceRemovedStorageOverrides reports the removed storage overrides
// (shared_dir_storage_backend, shared_dir_storage_backends,
// home_storage_backend, home_storage_leaf) an instance's runtime_target
// sets (RemovedStorageOverrideErrors).
func validateInstanceRemovedStorageOverrides(p string, t *V1RuntimeTargetConfig) []ValidationError {
	return RemovedStorageOverrideErrors(nil, nil, map[string]V1RuntimeTargetConfig{p + ".runtime_target": *t})
}

// validInstanceKubeconfigPath reports whether p is one absolute local file
// path. It is never expanded (~, environment variables) and never a path
// list; the file itself is checked when the instance's runtime is built.
func validInstanceKubeconfigPath(p string) bool {
	return strings.HasPrefix(p, "/") && !strings.ContainsRune(p, filepath.ListSeparator) && strings.Trim(p, "/") != ""
}

func duplicateInstanceKeyError(i, j int, key string) ValidationError {
	return ValidationError{Path: fmt.Sprintf("server.broker.instances[%d].key", i),
		Message: fmt.Sprintf("duplicate instance key %q (also at index %d)", key, j)}
}

// RuntimeBrokerInstanceDuplicateKeys reports every repeated instance key.
// The JSON schema cannot express key uniqueness, so scion config validate
// (ValidateSettings) runs this after the schema pass, keeping the schema and
// ValidateRuntimeBrokerInstances in agreement.
func RuntimeBrokerInstanceDuplicateKeys(instances []V1RuntimeBrokerInstanceConfig) []ValidationError {
	var errs []ValidationError
	firstIndex := map[string]int{}
	for i, inst := range instances {
		if j, dup := firstIndex[inst.Key]; dup {
			errs = append(errs, duplicateInstanceKeyError(i, j, inst.Key))
		} else {
			firstIndex[inst.Key] = i
		}
	}
	return errs
}

// RuntimeBrokerInstanceSharedDirSizes reports every runtime_target
// shared_dir_size that is not a positive Kubernetes quantity, which the JSON
// schema cannot express; scion config validate (ValidateSettings) runs it
// after the schema pass, as ValidateRuntimeBrokerInstances does at load.
func RuntimeBrokerInstanceSharedDirSizes(instances []V1RuntimeBrokerInstanceConfig) []ValidationError {
	var errs []ValidationError
	for i, inst := range instances {
		if inst.RuntimeTarget == nil {
			continue
		}
		if err := ValidateSharedDirSize(inst.RuntimeTarget.SharedDirSize); err != nil {
			errs = append(errs, ValidationError{Path: fmt.Sprintf("server.broker.instances[%d].runtime_target.shared_dir_size", i), Message: err.Error()})
		}
	}
	return errs
}

// RuntimeBrokerInstanceTargets returns the runtime_target of each instance
// that has one, keyed by its settings path
// (server.broker.instances[<i>].runtime_target).
func RuntimeBrokerInstanceTargets(instances []V1RuntimeBrokerInstanceConfig) map[string]V1RuntimeTargetConfig {
	out := map[string]V1RuntimeTargetConfig{}
	for i, inst := range instances {
		if inst.RuntimeTarget != nil {
			out[fmt.Sprintf("server.broker.instances[%d].runtime_target", i)] = *inst.RuntimeTarget
		}
	}
	return out
}

// CheckRuntimeBrokerInstanceHosting is the P1 fail-closed gate: a non-empty
// instances list requires the Hub in the same process. hubInProcess must be
// exactly the predicate that admits the embedded registration
// (colocatedBrokerRegisters at startup), so a remote or simulated-remote
// Runtime Broker with instances is refused. Saved credentials of any kind
// never change the answer. Legacy hosting (no instances) is always allowed.
func CheckRuntimeBrokerInstanceHosting(instances []V1RuntimeBrokerInstanceConfig, hubInProcess bool) error {
	if len(instances) == 0 || hubInProcess {
		return nil
	}
	return &RuntimeBrokerHostingError{InstanceKey: instances[0].Key}
}

// LoadRuntimeBrokerInstances strictly loads and validates
// server.broker.instances from the settings.yaml the server reads: the global
// settings.yaml if it exists and has a raw "server" key (whether or not that
// section unmarshals), otherwise the --config directory's settings.yaml under
// the same rule, otherwise none. A global settings.yaml that exists but is
// not valid YAML is an error. Unknown keys and type errors are errors, unlike
// the lenient settings loaders.
func LoadRuntimeBrokerInstances(configPath string) ([]V1RuntimeBrokerInstanceConfig, error) {
	globalDir, err := GetGlobalDir()
	if err != nil {
		return nil, err
	}
	raw, found, err := readServerSectionStrict(globalDir)
	if err != nil {
		return nil, err
	}
	if !found && configPath != "" {
		if info, statErr := os.Stat(configPath); statErr == nil {
			dir := configPath
			if !info.IsDir() {
				dir = filepath.Dir(configPath)
			}
			if dir != globalDir {
				raw, found, err = readServerSectionStrict(dir)
				if err != nil {
					return nil, err
				}
			}
		}
	}
	if !found {
		return nil, nil
	}
	return instancesFromServerSection(raw)
}

// instancesFromServerSection strictly decodes and validates
// server.broker.instances from the raw server section of a settings file.
func instancesFromServerSection(raw map[string]interface{}) ([]V1RuntimeBrokerInstanceConfig, error) {
	brokerVal, present := raw["broker"]
	if !present || brokerVal == nil {
		return nil, nil
	}
	brokerRaw, ok := brokerVal.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("server.broker must be a mapping")
	}
	instRaw, ok := brokerRaw["instances"]
	if !ok || instRaw == nil {
		return nil, nil
	}
	if err := checkInstanceScalarsAreStrings(instRaw); err != nil {
		return nil, err
	}
	if err := checkInstanceKeys(instRaw); err != nil {
		return nil, err
	}
	data, err := yamlv3.Marshal(instRaw)
	if err != nil {
		return nil, fmt.Errorf("server.broker.instances: %w", err)
	}
	dec := yamlv3.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var instances []V1RuntimeBrokerInstanceConfig
	if err := dec.Decode(&instances); err != nil {
		return nil, fmt.Errorf("server.broker.instances: %w", err)
	}
	applyImageVolumeReadOnlyDefaults(instances, instRaw)
	if errs := ValidateRuntimeBrokerInstances(instances); len(errs) > 0 {
		return nil, joinValidationErrors(errs)
	}
	return instances, nil
}

// checkInstanceScalarsAreStrings rejects non-string scalars where the schema
// requires strings (for example key: 123), which the YAML decoder would
// otherwise coerce into strings.
func checkInstanceScalarsAreStrings(instRaw interface{}) error {
	list, ok := instRaw.([]interface{})
	if !ok {
		return fmt.Errorf("server.broker.instances must be a list")
	}
	// A present null is refused too: the schema types these fields as
	// strings, with no null, while the decoder would store "" (unset).
	checkStrings := func(path string, m map[string]interface{}, keys ...string) error {
		for _, k := range keys {
			if v, present := m[k]; present {
				if _, isString := v.(string); !isString {
					return fmt.Errorf("%s.%s must be a string", path, k)
				}
			}
		}
		return nil
	}
	for i, e := range list {
		p := fmt.Sprintf("server.broker.instances[%d]", i)
		m, ok := e.(map[string]interface{})
		if !ok {
			return fmt.Errorf("%s must be a mapping", p)
		}
		if err := checkStrings(p, m, "key", "name"); err != nil {
			return err
		}
		if t, present := m["runtime_target"]; present && t != nil {
			tm, ok := t.(map[string]interface{})
			if !ok {
				return fmt.Errorf("%s.runtime_target must be a mapping", p)
			}
			if err := checkStrings(p+".runtime_target", tm, "type", "display_name", "context", "namespace", "kubeconfig",
				"kubernetes_block_service_account", "workload_identity_pool", "gcp_service_account",
				"shared_dir_storage_class", "shared_dir_size", "priority_class_name", "runtime_class_name",
				"shared_dir_storage_backend", "home_storage_backend", "home_storage_leaf",
				"project_id", "region", "service_account", "block_service_account", "network", "subnetwork", "credentials_file"); err != nil {
				return err
			}
			if v, present := tm["assignable_service_accounts"]; present {
				items, isList := v.([]interface{})
				if !isList {
					return fmt.Errorf("%s.runtime_target.assignable_service_accounts must be a list", p)
				}
				for j, elem := range items {
					if _, isString := elem.(string); !isString {
						return fmt.Errorf("%s.runtime_target.assignable_service_accounts[%d] must be a string", p, j)
					}
				}
			}
			// The YAML decoder would turn a string such as "yes" into a
			// bool, so only a YAML boolean is accepted, as in the schema:
			// gke must be true or false; safe_to_evict may also be null
			// (unset).
			if v, present := tm["hardened"]; present {
				if _, isBool := v.(bool); !isBool {
					return fmt.Errorf("%s.runtime_target.hardened must be true or false", p)
				}
			}
			if v, present := tm["gke"]; present {
				if _, isBool := v.(bool); !isBool {
					return fmt.Errorf("%s.runtime_target.gke must be true or false", p)
				}
			}
			if v, present := tm["create_service_accounts"]; present {
				if _, isBool := v.(bool); !isBool {
					return fmt.Errorf("%s.runtime_target.create_service_accounts must be true or false", p)
				}
			}
			if v, present := tm["safe_to_evict"]; present && v != nil {
				if _, isBool := v.(bool); !isBool {
					return fmt.Errorf("%s.runtime_target.safe_to_evict must be true, false or null", p)
				}
			}
			// The two mapping fields must be mappings when present: the
			// schema types them as objects, with no null, while the
			// decoder would store a nil map (unset).
			for _, k := range []string{"kubernetes_service_account_mappings", "shared_dir_storage_backends"} {
				if v, present := tm[k]; present {
					if _, isMap := v.(map[string]interface{}); !isMap {
						return fmt.Errorf("%s.runtime_target.%s must be a mapping", p, k)
					}
				}
			}
			// The decoder would also turn a number or bool into a string
			// map value; the schema requires strings. The error names the
			// value as kubernetes_service_account_mappings[<email>], as the
			// validator does, because the email's own dots would make a
			// dotted path ambiguous.
			if m, ok := tm["kubernetes_service_account_mappings"].(map[string]interface{}); ok {
				for _, gsa := range rawMapKeys(m) {
					if _, isString := m[gsa].(string); !isString {
						return fmt.Errorf("%s.runtime_target.kubernetes_service_account_mappings[%s] must be a string", p, gsa)
					}
				}
			}
			if err := checkRawPlacement(p+".runtime_target", tm); err != nil {
				return err
			}
		}
		if d, present := m["agent_defaults"]; present && d != nil {
			dm, ok := d.(map[string]interface{})
			if !ok {
				return fmt.Errorf("%s.agent_defaults must be a mapping", p)
			}
			if err := checkStrings(p+".agent_defaults", dm, "default_harness_config", "image_registry"); err != nil {
				return err
			}
			overrides, _ := dm["harness_overrides"].(map[string]interface{})
			names := make([]string, 0, len(overrides))
			for name := range overrides {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				om, _ := overrides[name].(map[string]interface{})
				op := p + ".agent_defaults.harness_overrides." + name
				if err := checkStrings(op, om, "image", "image_pull_policy", "user", "auth_selected_type"); err != nil {
					return err
				}
				env, _ := om["env"].(map[string]interface{})
				envKeys := make([]string, 0, len(env))
				for k := range env {
					envKeys = append(envKeys, k)
				}
				sort.Strings(envKeys)
				if err := checkStrings(op+".env", env, envKeys...); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// rawTolerationKeys are the only keys of a raw toleration entry.
var rawTolerationKeys = map[string]bool{"key": true, "operator": true, "value": true, "effect": true}

// checkRawPlacement checks the raw placement fields of a runtime_target
// mapping before the decoder can coerce or drop them: node_selector must be
// a mapping of strings (an entry is named by its index in key order, so a
// malformed key is never echoed), and tolerations a list of mappings with
// only key, operator, value and effect, each a string. Malformed placement
// is refused, never read as no placement.
func checkRawPlacement(path string, tm map[string]interface{}) error {
	if v, present := tm["node_selector"]; present {
		m, isMap := v.(map[string]interface{})
		if !isMap {
			return fmt.Errorf("%s.node_selector must be a mapping", path)
		}
		for i, k := range rawMapKeys(m) {
			if _, isString := m[k].(string); !isString {
				return fmt.Errorf("%s.node_selector entry %d (in key order) must have a string value", path, i)
			}
		}
	}
	if v, present := tm["tolerations"]; present {
		list, isList := v.([]interface{})
		if !isList {
			return fmt.Errorf("%s.tolerations must be a list", path)
		}
		for i, e := range list {
			em, isMap := e.(map[string]interface{})
			if !isMap {
				return fmt.Errorf("%s.tolerations[%d] must be a mapping", path, i)
			}
			for _, k := range rawMapKeys(em) {
				if !rawTolerationKeys[k] {
					return fmt.Errorf("%s.tolerations[%d]: only key, operator, value and effect are supported", path, i)
				}
				if _, isString := em[k].(string); !isString {
					return fmt.Errorf("%s.tolerations[%d].%s must be a string", path, i, k)
				}
			}
		}
	}
	return nil
}

// rawMapKeys returns the keys of m in sorted order.
func rawMapKeys(m map[string]interface{}) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// reservedInstanceKeys and reservedRuntimeTargetKeys are keys of the frozen
// instance schema (.design/flat-runtime-brokers/contract-appendix-p3.md
// FC1) that this release does not apply yet. The strict loader refuses each
// with an explicit error rather than reporting it as unknown or dropping
// it, so a key is never accepted without its effect. A change that wires a
// key removes it here, adds the Go field and adds it to the JSON schema.
var (
	// Every frozen instance and runtime_target key is wired.
	reservedInstanceKeys      []string
	reservedRuntimeTargetKeys []string
)

// knownYAMLKeys returns the yaml keys of struct type v's fields.
func knownYAMLKeys(v interface{}) map[string]bool {
	keys := map[string]bool{}
	t := reflect.TypeOf(v)
	for i := 0; i < t.NumField(); i++ {
		if name, _, _ := strings.Cut(t.Field(i).Tag.Get("yaml"), ","); name != "" && name != "-" {
			keys[name] = true
		}
	}
	return keys
}

var (
	knownInstanceKeys      = knownYAMLKeys(V1RuntimeBrokerInstanceConfig{})
	knownRuntimeTargetKeys = knownYAMLKeys(V1RuntimeTargetConfig{})
	knownAgentDefaultsKeys = knownYAMLKeys(V1InstanceAgentDefaults{})
	knownHarnessOverKeys   = knownYAMLKeys(V1HarnessOverride{})
	knownVolumeMountKeys   = knownYAMLKeys(api.VolumeMount{})
	knownSecretKeys        = knownYAMLKeys(api.RequiredSecret{})
	knownResourceSpecKeys  = knownYAMLKeys(api.ResourceSpec{})
	knownResourceListKeys  = knownYAMLKeys(api.ResourceList{})
)

// checkInstanceKeys refuses every key of an instance entry or its
// runtime_target that the strict decode would not apply, naming its
// settings path: a reserved key (frozen, not yet supported) or an unknown
// one. Keys are checked in sorted order so the first error is stable.
func checkInstanceKeys(instRaw interface{}) error {
	list, _ := instRaw.([]interface{})
	check := func(path string, m map[string]interface{}, known map[string]bool, reserved []string) error {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if known[k] {
				continue
			}
			for _, r := range reserved {
				if k == r {
					return fmt.Errorf("%s.%s: this key is reserved for flat Runtime Broker instances but not supported in this release; remove it", path, k)
				}
			}
			return fmt.Errorf("%s.%s: unknown key", path, k)
		}
		return nil
	}
	for i, e := range list {
		p := fmt.Sprintf("server.broker.instances[%d]", i)
		m, _ := e.(map[string]interface{})
		if err := check(p, m, knownInstanceKeys, reservedInstanceKeys); err != nil {
			return err
		}
		if tm, ok := m["runtime_target"].(map[string]interface{}); ok {
			if err := check(p+".runtime_target", tm, knownRuntimeTargetKeys, reservedRuntimeTargetKeys); err != nil {
				return err
			}
		}
		if dm, ok := m["agent_defaults"].(map[string]interface{}); ok {
			if err := checkAgentDefaultsKeys(p+".agent_defaults", dm, check); err != nil {
				return err
			}
		}
	}
	return nil
}

// readServerSectionStrict reads settings.yaml in dir. It reports found only
// when the file has a raw "server" key; a missing file is not an error, an
// unparseable one is.
func readServerSectionStrict(dir string) (map[string]interface{}, bool, error) {
	path := filepath.Join(dir, "settings.yaml")
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("read %s: %w", path, err)
	}
	return parseServerSectionStrict(data, path)
}

// parseServerSectionStrict returns the raw server section of the settings
// file data (named path in errors), as readServerSectionStrict does.
func parseServerSectionStrict(data []byte, path string) (map[string]interface{}, bool, error) {
	var doc map[string]interface{}
	if err := unmarshalSettingsYAML(data, &doc); err != nil {
		return nil, false, fmt.Errorf("parse %s: %w", path, err)
	}
	serverRaw, ok := doc["server"]
	if !ok || serverRaw == nil {
		return nil, false, nil
	}
	server, ok := serverRaw.(map[string]interface{})
	if !ok {
		return nil, true, fmt.Errorf("%s: server must be a mapping", path)
	}
	return server, true, nil
}

func joinValidationErrors(errs []ValidationError) error {
	all := make([]error, 0, len(errs))
	for _, e := range errs {
		all = append(all, e)
	}
	return errors.Join(all...)
}

var (
	agentDefaultsSchemaOnce sync.Once
	agentDefaultsSchema     *jsonschema.Schema
	agentDefaultsSchemaErr  error
)

// validateInstanceAgentDefaults checks d against the settings schema's
// $defs/instanceAgentDefaults, which reuses the definitions profiles are
// validated with (scion config validate): harnessOverride, volumeMount,
// requiredSecret, resourceSpec and the clone_depth pattern. For example an
// out-of-range image_pull_policy, auth_selected_type, volume type or secret
// type is refused. A volume target and a secret key, which the schema
// requires but a marshalled struct always carries, must be non-empty. Each
// problem is one ValidationError whose path is under path.
func validateInstanceAgentDefaults(path string, d *V1InstanceAgentDefaults) []ValidationError {
	var errs []ValidationError
	for i, v := range d.Volumes {
		if v.Target == "" {
			errs = append(errs, ValidationError{Path: fmt.Sprintf("%s.volumes[%d].target", path, i), Message: "target is required"})
		}
	}
	for i, sec := range d.Secrets {
		if sec.Key == "" {
			errs = append(errs, ValidationError{Path: fmt.Sprintf("%s.secrets[%d].key", path, i), Message: "key is required"})
		}
	}
	if err := api.ValidateSparsePaths(d.SparsePaths); err != nil {
		errs = append(errs, ValidationError{Path: path + ".sparse_paths", Message: err.Error()})
	}
	names := make([]string, 0, len(d.HarnessOverrides))
	for name := range d.HarnessOverrides {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		for i, v := range d.HarnessOverrides[name].Volumes {
			if v.Target == "" {
				errs = append(errs, ValidationError{Path: fmt.Sprintf("%s.harness_overrides.%s.volumes[%d].target", path, name, i), Message: "target is required"})
			}
		}
	}

	agentDefaultsSchemaOnce.Do(func() {
		schemaPath := settingsSchemaFiles["1"]
		data, err := schemasFS.ReadFile(schemaPath)
		if err != nil {
			agentDefaultsSchemaErr = err
			return
		}
		var doc interface{}
		if err := json.Unmarshal(data, &doc); err != nil {
			agentDefaultsSchemaErr = err
			return
		}
		compiler := jsonschema.NewCompiler()
		if err := compiler.AddResource(schemaPath, doc); err != nil {
			agentDefaultsSchemaErr = err
			return
		}
		agentDefaultsSchema, agentDefaultsSchemaErr = compiler.Compile(schemaPath + "#/$defs/instanceAgentDefaults")
	})
	if agentDefaultsSchemaErr != nil {
		return append(errs, ValidationError{Path: path, Message: "cannot load the agent_defaults schema: " + agentDefaultsSchemaErr.Error()})
	}
	raw, err := json.Marshal(d)
	if err != nil {
		return append(errs, ValidationError{Path: path, Message: err.Error()})
	}
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return append(errs, ValidationError{Path: path, Message: err.Error()})
	}
	if err := agentDefaultsSchema.Validate(inst); err != nil {
		for _, e := range ExtractValidationErrors(err) {
			e.Path = path + settingsPathSuffix(inst, e.Path)
			errs = append(errs, e)
		}
	}
	return errs
}

// settingsPathSuffix turns a JSON pointer without its leading "/" (for
// example "harness_overrides/claude/volumes/0/type") into the settings path
// style the loader's other errors use (".harness_overrides.claude.volumes[0].type").
// doc is the decoded JSON document the pointer points into. Only an index
// into a list is bracketed; a map key made of digits stays a dotted segment
// (".env.123"), so the path names the key as written.
func settingsPathSuffix(doc interface{}, pointer string) string {
	if pointer == "" {
		return ""
	}
	var b strings.Builder
	cur := doc
	for _, seg := range strings.Split(pointer, "/") {
		seg = strings.ReplaceAll(strings.ReplaceAll(seg, "~1", "/"), "~0", "~")
		switch c := cur.(type) {
		case []interface{}:
			b.WriteString("[" + seg + "]")
			cur = nil
			if i, err := strconv.Atoi(seg); err == nil && i >= 0 && i < len(c) {
				cur = c[i]
			}
		case map[string]interface{}:
			b.WriteString("." + seg)
			cur = c[seg]
		default:
			b.WriteString("." + seg)
			cur = nil
		}
	}
	return b.String()
}

// checkAgentDefaultsKeys refuses every unknown key of an instance's
// agent_defaults, of each of its harness overrides, and of each resources
// block, volume and secret declaration in them, naming its settings path.
func checkAgentDefaultsKeys(path string, dm map[string]interface{}, check func(string, map[string]interface{}, map[string]bool, []string) error) error {
	if err := check(path, dm, knownAgentDefaultsKeys, nil); err != nil {
		return err
	}
	checkList := func(path string, v interface{}, known map[string]bool) error {
		list, _ := v.([]interface{})
		for i, e := range list {
			if em, ok := e.(map[string]interface{}); ok {
				if err := check(fmt.Sprintf("%s[%d]", path, i), em, known, nil); err != nil {
					return err
				}
			}
		}
		return nil
	}
	checkResources := func(path string, v interface{}) error {
		rm, ok := v.(map[string]interface{})
		if !ok {
			return nil
		}
		if err := check(path, rm, knownResourceSpecKeys, nil); err != nil {
			return err
		}
		for _, list := range []string{"limits", "requests"} {
			if lm, ok := rm[list].(map[string]interface{}); ok {
				if err := check(path+"."+list, lm, knownResourceListKeys, nil); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := checkResources(path+".resources", dm["resources"]); err != nil {
		return err
	}
	if err := checkList(path+".volumes", dm["volumes"], knownVolumeMountKeys); err != nil {
		return err
	}
	if err := checkList(path+".secrets", dm["secrets"], knownSecretKeys); err != nil {
		return err
	}
	overrides, _ := dm["harness_overrides"].(map[string]interface{})
	names := make([]string, 0, len(overrides))
	for name := range overrides {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		om, ok := overrides[name].(map[string]interface{})
		if !ok {
			continue
		}
		op := path + ".harness_overrides." + name
		if err := check(op, om, knownHarnessOverKeys, nil); err != nil {
			return err
		}
		if err := checkResources(op+".resources", om["resources"]); err != nil {
			return err
		}
		if err := checkList(op+".volumes", om["volumes"], knownVolumeMountKeys); err != nil {
			return err
		}
	}
	return nil
}

// applyImageVolumeReadOnlyDefaults sets ReadOnly=true on decoded type "image"
// volume mounts whose raw YAML mapping omitted the read_only key (leaving
// explicit false or null as false for validation).
func applyImageVolumeReadOnlyDefaults(instances []V1RuntimeBrokerInstanceConfig, instRaw any) {
	list, ok := instRaw.([]any)
	if !ok {
		return
	}
	applyList := func(vols []api.VolumeMount, raw any) {
		rawList, ok := raw.([]any)
		if !ok {
			return
		}
		for i := 0; i < len(vols) && i < len(rawList); i++ {
			if !vols[i].IsOCIImage() {
				continue
			}
			m, ok := rawList[i].(map[string]any)
			if !ok {
				continue
			}
			hasReadOnly := false
			for key := range m {
				if strings.EqualFold(key, "read_only") {
					hasReadOnly = true
					break
				}
			}
			if !hasReadOnly {
				vols[i].ReadOnly = true
			}
		}
	}
	for i := 0; i < len(instances) && i < len(list); i++ {
		im, ok := list[i].(map[string]any)
		if !ok || instances[i].AgentDefaults == nil {
			continue
		}
		dm, ok := im["agent_defaults"].(map[string]any)
		if !ok {
			continue
		}
		applyList(instances[i].AgentDefaults.Volumes, dm["volumes"])
		if overrides, ok := dm["harness_overrides"].(map[string]any); ok {
			for name, rawOv := range overrides {
				om, ok := rawOv.(map[string]any)
				if !ok {
					continue
				}
				ov, exists := instances[i].AgentDefaults.HarnessOverrides[name]
				if !exists {
					continue
				}
				applyList(ov.Volumes, om["volumes"])
			}
		}
	}
}

// v1InstancesToGlobal deep-copies settings instances into server-config form.
func v1InstancesToGlobal(in []V1RuntimeBrokerInstanceConfig) []RuntimeBrokerInstanceConfig {
	if len(in) == 0 {
		return nil
	}
	out := make([]RuntimeBrokerInstanceConfig, 0, len(in))
	for _, i := range in {
		o := RuntimeBrokerInstanceConfig{Key: i.Key, Name: i.Name}
		if i.RuntimeTarget != nil {
			o.RuntimeTarget = &RuntimeTargetConfig{
				Type:                             i.RuntimeTarget.Type,
				DisplayName:                      i.RuntimeTarget.DisplayName,
				Hardened:                         i.RuntimeTarget.Hardened,
				Context:                          i.RuntimeTarget.Context,
				Namespace:                        i.RuntimeTarget.Namespace,
				Kubeconfig:                       i.RuntimeTarget.Kubeconfig,
				KubernetesBlockServiceAccount:    i.RuntimeTarget.KubernetesBlockServiceAccount,
				KubernetesServiceAccountMappings: copyStringMap(i.RuntimeTarget.KubernetesServiceAccountMappings),
				WorkloadIdentityPool:             i.RuntimeTarget.WorkloadIdentityPool,
				CreateServiceAccounts:            i.RuntimeTarget.CreateServiceAccounts,
				SharedDirStorageClass:            i.RuntimeTarget.SharedDirStorageClass,
				SharedDirSize:                    i.RuntimeTarget.SharedDirSize,
				GKE:                              i.RuntimeTarget.GKE,
				PriorityClassName:                i.RuntimeTarget.PriorityClassName,
				SafeToEvict:                      copyBoolPtr(i.RuntimeTarget.SafeToEvict),
				NodeSelector:                     copyStringMap(i.RuntimeTarget.NodeSelector),
				Tolerations:                      slices.Clone(i.RuntimeTarget.Tolerations),
				RuntimeClassName:                 i.RuntimeTarget.RuntimeClassName,
				SharedDirStorageBackend:          i.RuntimeTarget.SharedDirStorageBackend,
				SharedDirStorageBackends:         copyStringMap(i.RuntimeTarget.SharedDirStorageBackends),
				HomeStorageBackend:               i.RuntimeTarget.HomeStorageBackend,
				HomeStorageLeaf:                  i.RuntimeTarget.HomeStorageLeaf,
				ProjectID:                        i.RuntimeTarget.ProjectID,
				Region:                           i.RuntimeTarget.Region,
				ServiceAccount:                   i.RuntimeTarget.ServiceAccount,
				BlockServiceAccount:              i.RuntimeTarget.BlockServiceAccount,
				AssignableServiceAccounts:        slices.Clone(i.RuntimeTarget.AssignableServiceAccounts),
				Network:                          i.RuntimeTarget.Network,
				Subnetwork:                       i.RuntimeTarget.Subnetwork,
				CredentialsFile:                  i.RuntimeTarget.CredentialsFile,
			}
		}
		if d := copyInstanceAgentDefaults(i.AgentDefaults); d != nil {
			o.AgentDefaults = &InstanceAgentDefaultsConfig{
				DefaultHarnessConfig: d.DefaultHarnessConfig,
				ImageRegistry:        d.ImageRegistry,
				Volumes:              d.Volumes,
				Resources:            d.Resources,
				HarnessOverrides:     d.HarnessOverrides,
				Secrets:              d.Secrets,
				CloneDepth:           d.CloneDepth,
				SparsePaths:          d.SparsePaths,
			}
		}
		out = append(out, o)
	}
	return out
}

// globalInstancesToV1 deep-copies server-config instances into settings form.
func globalInstancesToV1(in []RuntimeBrokerInstanceConfig) []V1RuntimeBrokerInstanceConfig {
	if len(in) == 0 {
		return nil
	}
	out := make([]V1RuntimeBrokerInstanceConfig, 0, len(in))
	for _, i := range in {
		o := V1RuntimeBrokerInstanceConfig{Key: i.Key, Name: i.Name}
		if i.RuntimeTarget != nil {
			o.RuntimeTarget = &V1RuntimeTargetConfig{
				Type:                             i.RuntimeTarget.Type,
				DisplayName:                      i.RuntimeTarget.DisplayName,
				Hardened:                         i.RuntimeTarget.Hardened,
				Context:                          i.RuntimeTarget.Context,
				Namespace:                        i.RuntimeTarget.Namespace,
				Kubeconfig:                       i.RuntimeTarget.Kubeconfig,
				KubernetesBlockServiceAccount:    i.RuntimeTarget.KubernetesBlockServiceAccount,
				KubernetesServiceAccountMappings: copyStringMap(i.RuntimeTarget.KubernetesServiceAccountMappings),
				WorkloadIdentityPool:             i.RuntimeTarget.WorkloadIdentityPool,
				CreateServiceAccounts:            i.RuntimeTarget.CreateServiceAccounts,
				SharedDirStorageClass:            i.RuntimeTarget.SharedDirStorageClass,
				SharedDirSize:                    i.RuntimeTarget.SharedDirSize,
				GKE:                              i.RuntimeTarget.GKE,
				PriorityClassName:                i.RuntimeTarget.PriorityClassName,
				SafeToEvict:                      copyBoolPtr(i.RuntimeTarget.SafeToEvict),
				NodeSelector:                     copyStringMap(i.RuntimeTarget.NodeSelector),
				Tolerations:                      slices.Clone(i.RuntimeTarget.Tolerations),
				RuntimeClassName:                 i.RuntimeTarget.RuntimeClassName,
				SharedDirStorageBackend:          i.RuntimeTarget.SharedDirStorageBackend,
				SharedDirStorageBackends:         copyStringMap(i.RuntimeTarget.SharedDirStorageBackends),
				HomeStorageBackend:               i.RuntimeTarget.HomeStorageBackend,
				HomeStorageLeaf:                  i.RuntimeTarget.HomeStorageLeaf,
				ProjectID:                        i.RuntimeTarget.ProjectID,
				Region:                           i.RuntimeTarget.Region,
				ServiceAccount:                   i.RuntimeTarget.ServiceAccount,
				BlockServiceAccount:              i.RuntimeTarget.BlockServiceAccount,
				AssignableServiceAccounts:        slices.Clone(i.RuntimeTarget.AssignableServiceAccounts),
				Network:                          i.RuntimeTarget.Network,
				Subnetwork:                       i.RuntimeTarget.Subnetwork,
				CredentialsFile:                  i.RuntimeTarget.CredentialsFile,
			}
		}
		if i.AgentDefaults != nil {
			o.AgentDefaults = copyInstanceAgentDefaults(&V1InstanceAgentDefaults{
				DefaultHarnessConfig: i.AgentDefaults.DefaultHarnessConfig,
				ImageRegistry:        i.AgentDefaults.ImageRegistry,
				Volumes:              i.AgentDefaults.Volumes,
				Resources:            i.AgentDefaults.Resources,
				HarnessOverrides:     i.AgentDefaults.HarnessOverrides,
				Secrets:              i.AgentDefaults.Secrets,
				CloneDepth:           i.AgentDefaults.CloneDepth,
				SparsePaths:          i.AgentDefaults.SparsePaths,
			})
		}
		out = append(out, o)
	}
	return out
}

// RuntimeBrokerInstancesToGlobal maps settings instances to the server-config
// form exactly as ConvertV1ServerToGlobalConfig does, for the startup
// comparison against GlobalConfig.RuntimeBroker.Instances.
func RuntimeBrokerInstancesToGlobal(in []V1RuntimeBrokerInstanceConfig) []RuntimeBrokerInstanceConfig {
	return v1InstancesToGlobal(in)
}

// copyInstanceAgentDefaults returns a deep copy of d (nil for nil): no map,
// slice or pointer is shared with d. Empty maps and slices copy as nil.
func copyInstanceAgentDefaults(d *V1InstanceAgentDefaults) *V1InstanceAgentDefaults {
	if d == nil {
		return nil
	}
	out := *d
	out.Volumes = copyVolumeMounts(d.Volumes)
	out.Resources = copyResourceSpec(d.Resources)
	out.Secrets = copyRequiredSecrets(d.Secrets)
	if len(d.SparsePaths) > 0 {
		out.SparsePaths = slices.Clone(d.SparsePaths)
	} else {
		out.SparsePaths = nil
	}
	out.HarnessOverrides = nil
	if len(d.HarnessOverrides) > 0 {
		out.HarnessOverrides = make(map[string]V1HarnessOverride, len(d.HarnessOverrides))
		for name, o := range d.HarnessOverrides {
			o.Env = copyStringMap(o.Env)
			o.Volumes = copyVolumeMounts(o.Volumes)
			o.Resources = copyResourceSpec(o.Resources)
			out.HarnessOverrides[name] = o
		}
	}
	return &out
}

func copyVolumeMounts(v []api.VolumeMount) []api.VolumeMount {
	if len(v) == 0 {
		return nil
	}
	return append([]api.VolumeMount(nil), v...)
}

func copyResourceSpec(r *api.ResourceSpec) *api.ResourceSpec {
	if r == nil {
		return nil
	}
	cpy := *r
	return &cpy
}

func copyRequiredSecrets(s []api.RequiredSecret) []api.RequiredSecret {
	if len(s) == 0 {
		return nil
	}
	out := make([]api.RequiredSecret, len(s))
	for i, sec := range s {
		if len(sec.AlternativeEnvKeys) > 0 {
			sec.AlternativeEnvKeys = append([]string(nil), sec.AlternativeEnvKeys...)
		} else {
			sec.AlternativeEnvKeys = nil
		}
		out[i] = sec
	}
	return out
}

// copyStringMap returns a copy of m (nil for an empty map).
func copyStringMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
