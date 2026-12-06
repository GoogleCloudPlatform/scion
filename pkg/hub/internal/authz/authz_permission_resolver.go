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

package authz

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
)

// Permission resolution for requests that name a resource type and action but
// no explicit permission (ptone/scion#2119).
//
// ResolveResourcePermission is table driven and fails closed: a pair maps to a
// permission ID only when exactly one registry entry has that (Resource,
// Action), or when the pair is listed in UnregisteredResourcePermissions.
// Every other pair returns an error and Decide denies with reason
// "unresolvable permission". Callers whose pair is ambiguous (for example
// hub + read) must pass AuthzRequest.Permission.

// ErrUnresolvablePermission is returned for a (resource type, action) pair
// that does not name exactly one permission.
var ErrUnresolvablePermission = errors.New("unresolvable permission")

// UnresolvablePermissionReason is the Decide deny reason for a request whose
// permission cannot be resolved.
const UnresolvablePermissionReason = "unresolvable permission"

type ResourceActionKey struct {
	ResourceType string
	Action       authzkernel.Action
}

// UnregisteredResourcePermissions lists (resource type, action) pairs that
// production call sites evaluate without an explicit permission and that have
// no registry entry. Each maps to the permission ID role definitions and
// relationship rows use for it. Adding an entry requires naming its call
// sites; a newly registered permission should be used instead.
//
// The set is empty: runtime broker records, their env/secret material and
// the heartbeat user path are all checked on the registry's broker type
// (BrokerResource), so one permission family covers a broker.
var UnregisteredResourcePermissions = map[ResourceActionKey]string{}

type resourcePermissionEntry struct {
	id        string
	ambiguous []string
}

var resourcePermissionTable = buildResourcePermissionTable(permissions.Registry, UnregisteredResourcePermissions)

func buildResourcePermissionTable(registry []permissions.Permission, unregistered map[ResourceActionKey]string) map[ResourceActionKey]resourcePermissionEntry {
	ids := map[ResourceActionKey][]string{}
	for _, p := range registry {
		k := ResourceActionKey{ResourceType: p.Resource, Action: authzkernel.Action(p.Action)}
		ids[k] = append(ids[k], p.ID)
	}
	table := make(map[ResourceActionKey]resourcePermissionEntry, len(ids)+len(unregistered))
	for k, list := range ids {
		if len(list) == 1 {
			table[k] = resourcePermissionEntry{id: list[0]}
			continue
		}
		sorted := append([]string(nil), list...)
		sort.Strings(sorted)
		table[k] = resourcePermissionEntry{ambiguous: sorted}
	}
	for k, id := range unregistered {
		if _, exists := table[k]; exists {
			// A registered pair always takes the registry answer; the
			// consistency test rejects such an entry.
			continue
		}
		table[k] = resourcePermissionEntry{id: id}
	}
	return table
}

// ResolveResourcePermission returns the permission ID for (resourceType,
// action), or an error wrapping ErrUnresolvablePermission when the pair is
// unknown or names more than one permission.
func ResolveResourcePermission(resourceType string, action authzkernel.Action) (string, error) {
	entry, ok := resourcePermissionTable[ResourceActionKey{ResourceType: resourceType, Action: action}]
	if !ok {
		return "", fmt.Errorf("%w: no permission registered for %s/%s", ErrUnresolvablePermission, resourceType, action)
	}
	if len(entry.ambiguous) > 0 {
		return "", fmt.Errorf("%w: %s/%s names %d permissions (%s); pass an explicit permission",
			ErrUnresolvablePermission, resourceType, action, len(entry.ambiguous), strings.Join(entry.ambiguous, ", "))
	}
	return entry.id, nil
}
