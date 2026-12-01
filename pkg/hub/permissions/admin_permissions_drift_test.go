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

package permissions

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

const webAdminPermissionsPath = "../../../web/src/lib/admin-permissions.ts"

// TestAdminPermissionsTSMatchesRegistry guards web/src/lib/admin-permissions.ts
// against permission ID drift (ptone/scion#1730). Every hard-coded permission
// ID in SETTINGS_PERMISSIONS, NAV_PERMISSION_MAP, ROUTE_PERMISSION_MAP, and
// TAB_PERMISSION_MAP must exist in Registry and must not be Reserved (a
// reserved permission can never be held, which would silently hide the gated
// UI surface). The reverse direction is intentionally not checked: most
// registry permissions gate API actions rather than UI navigation or tabs.
func TestAdminPermissionsTSMatchesRegistry(t *testing.T) {
	path := filepath.Clean(webAdminPermissionsPath)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	byConstant, err := extractAdminPermissionIDs(string(raw))
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}

	registered := make(map[string]Permission, len(Registry))
	for _, p := range Registry {
		registered[p.ID] = p
	}

	for _, name := range adminPermissionConstantOrder {
		ids := byConstant[name]
		if len(ids) == 0 {
			t.Fatalf("%s: %s yielded no permission IDs", path, name)
		}
		for _, id := range ids {
			p, ok := registered[id]
			if !ok {
				t.Errorf("%s: %s references unknown permission ID %q (not in permissions.Registry)", path, name, id)
				continue
			}
			if p.IsReserved() {
				t.Errorf("%s: %s references reserved permission ID %q (cannot be held by any role)", path, name, id)
			}
		}
	}
}

var adminPermissionConstantOrder = []string{
	"SETTINGS_PERMISSIONS",
	"NAV_PERMISSION_MAP",
	"ROUTE_PERMISSION_MAP",
	"TAB_PERMISSION_MAP",
}

// extractAdminPermissionIDs parses SETTINGS_PERMISSIONS (string array) and
// NAV_PERMISSION_MAP, ROUTE_PERMISSION_MAP, TAB_PERMISSION_MAP (Record<string,
// string[]>) from admin-permissions.ts, returning sorted unique permission IDs
// per constant.
func extractAdminPermissionIDs(src string) (map[string][]string, error) {
	stripped := stripTSComments(src)
	out := make(map[string][]string, len(adminPermissionConstantOrder))

	settingsBody, err := extractDelimitedBlock(stripped, "const SETTINGS_PERMISSIONS", '[', ']')
	if err != nil {
		return nil, fmt.Errorf("SETTINGS_PERMISSIONS: %w", err)
	}
	settingsIDs, err := extractQuotedStrings(settingsBody)
	if err != nil {
		return nil, fmt.Errorf("SETTINGS_PERMISSIONS: %w", err)
	}
	out["SETTINGS_PERMISSIONS"] = uniqueSorted(settingsIDs)

	for _, name := range []string{"NAV_PERMISSION_MAP", "ROUTE_PERMISSION_MAP", "TAB_PERMISSION_MAP"} {
		mapBody, err := extractDelimitedBlock(stripped, "const "+name, '{', '}')
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		ids, err := extractMapArrayStrings(mapBody)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		out[name] = uniqueSorted(ids)
	}
	return out, nil
}

// stripTSComments removes // line comments and /* ... */ block comments while
// preserving single- and double-quoted string literals.
func stripTSComments(src string) string {
	var b strings.Builder
	b.Grow(len(src))
	i := 0
	for i < len(src) {
		ch := src[i]
		if ch == '\'' || ch == '"' {
			quote := ch
			b.WriteByte(ch)
			i++
			for i < len(src) {
				c := src[i]
				b.WriteByte(c)
				i++
				if c == '\\' && i < len(src) {
					b.WriteByte(src[i])
					i++
					continue
				}
				if c == quote {
					break
				}
			}
			continue
		}
		if ch == '/' && i+1 < len(src) && src[i+1] == '/' {
			i += 2
			for i < len(src) && src[i] != '\n' {
				i++
			}
			continue
		}
		if ch == '/' && i+1 < len(src) && src[i+1] == '*' {
			i += 2
			for i+1 < len(src) && (src[i] != '*' || src[i+1] != '/') {
				i++
			}
			if i+1 < len(src) {
				i += 2
			}
			continue
		}
		b.WriteByte(ch)
		i++
	}
	return b.String()
}

// extractDelimitedBlock finds marker in src, advances to the "=" initializer,
// and returns the substring inside the matching open/close delimiter pair.
func extractDelimitedBlock(src, marker string, open, close byte) (string, error) {
	idx := strings.Index(src, marker)
	if idx < 0 {
		return "", fmt.Errorf("declaration %q not found", marker)
	}
	rest := src[idx+len(marker):]
	eq := strings.IndexByte(rest, '=')
	if eq < 0 {
		return "", fmt.Errorf("missing '=' after %q", marker)
	}
	rest = rest[eq+1:]
	start := strings.IndexByte(rest, open)
	if start < 0 {
		return "", fmt.Errorf("missing %q after '='", open)
	}
	depth := 0
	inQuote := byte(0)
	for i := start; i < len(rest); i++ {
		c := rest[i]
		if inQuote != 0 {
			if c == '\\' {
				i++
				continue
			}
			if c == inQuote {
				inQuote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			inQuote = c
			continue
		}
		switch c {
		case open:
			depth++
		case close:
			depth--
			if depth == 0 {
				return rest[start+1 : i], nil
			}
		}
	}
	return "", fmt.Errorf("unterminated %q...%q block", open, close)
}

// extractMapArrayStrings extracts all quoted string literals appearing inside
// [...] array values of an object literal body, ignoring object keys and
// non-array identifier values (such as SETTINGS_PERMISSIONS).
func extractMapArrayStrings(objBody string) ([]string, error) {
	var ids []string
	i := 0
	inQuote := byte(0)
	for i < len(objBody) {
		c := objBody[i]
		if inQuote != 0 {
			if c == '\\' {
				i += 2
				continue
			}
			if c == inQuote {
				inQuote = 0
			}
			i++
			continue
		}
		if c == '\'' || c == '"' {
			inQuote = c
			i++
			continue
		}
		if c == '[' {
			depth := 1
			q := byte(0)
			j := i + 1
			for j < len(objBody) && depth > 0 {
				cj := objBody[j]
				if q != 0 {
					if cj == '\\' {
						j += 2
						continue
					}
					if cj == q {
						q = 0
					}
					j++
					continue
				}
				switch cj {
				case '\'', '"':
					q = cj
				case '[':
					depth++
				case ']':
					depth--
				}
				j++
			}
			if depth != 0 {
				return nil, fmt.Errorf("unterminated '[' in object literal")
			}
			arrStrings, err := extractQuotedStrings(objBody[i+1 : j-1])
			if err != nil {
				return nil, err
			}
			ids = append(ids, arrStrings...)
			i = j
			continue
		}
		i++
	}
	return ids, nil
}

// extractQuotedStrings extracts all single- and double-quoted string literals
// from s.
func extractQuotedStrings(s string) ([]string, error) {
	var out []string
	i := 0
	for i < len(s) {
		c := s[i]
		if c != '\'' && c != '"' {
			i++
			continue
		}
		quote := c
		i++
		start := i
		closed := false
		for i < len(s) {
			if s[i] == '\\' {
				i += 2
				continue
			}
			if s[i] == quote {
				out = append(out, s[start:i])
				i++
				closed = true
				break
			}
			i++
		}
		if !closed {
			return nil, fmt.Errorf("unterminated string literal")
		}
	}
	return out, nil
}

func uniqueSorted(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

func TestExtractAdminPermissionIDs(t *testing.T) {
	const sample = `
const SETTINGS_PERMISSIONS: string[] = [
  // comment mentioning 'fake.from.comment'
  'hub.env_vars.read',
  "template.list",
];

export const NAV_PERMISSION_MAP: Record<string, string[]> = {
  '/settings': SETTINGS_PERMISSIONS,
  '/admin/users': ['user.read'],
};

export const ROUTE_PERMISSION_MAP: Record<string, string[]> = {
  'scion-page-settings': SETTINGS_PERMISSIONS,
  'scion-page-admin-users': ['user.read', 'group.read'],
};

export const TAB_PERMISSION_MAP: Record<string, string[]> = {
  /* block comment mentioning 'fake.block.comment' */
  secrets: [],
  'env-vars': ['hub.env_vars.read'],
};
`
	got, err := extractAdminPermissionIDs(sample)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := map[string][]string{
		"SETTINGS_PERMISSIONS": {"hub.env_vars.read", "template.list"},
		"NAV_PERMISSION_MAP":   {"user.read"},
		"ROUTE_PERMISSION_MAP": {"group.read", "user.read"},
		"TAB_PERMISSION_MAP":   {"hub.env_vars.read"},
	}
	for name, wantIDs := range want {
		if strings.Join(got[name], ",") != strings.Join(wantIDs, ",") {
			t.Errorf("%s: got %v, want %v", name, got[name], wantIDs)
		}
	}

	if _, err := extractAdminPermissionIDs("const OTHER = [];"); err == nil {
		t.Fatal("expected error when SETTINGS_PERMISSIONS is missing")
	}
}
