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
	"io/fs"
	"path"
	"testing"

	"github.com/GoogleCloudPlatform/scion/resources"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func readDefaultResourceZshrc(t *testing.T) []byte {
	t.Helper()
	for _, tmpl := range resources.BuiltinTemplates() {
		if tmpl.Name != "default" {
			continue
		}
		p := path.Join(tmpl.Root, "home/.zshrc")
		data, err := fs.ReadFile(tmpl.FS, p)
		require.NoError(t, err, "read %s from builtin default template", p)
		return data
	}
	t.Fatal("builtin default template not found in resources.BuiltinTemplates()")
	return nil
}

func TestDefaultTemplateZshrc_DoesNotSourceBashrc(t *testing.T) {
	embedBytes, err := EmbedsFS.ReadFile("embeds/templates/default/home/.zshrc")
	require.NoError(t, err)
	resourceBytes := readDefaultResourceZshrc(t)

	assert.Equal(t, string(embedBytes), string(resourceBytes),
		"pkg/config/embeds/templates/default/home/.zshrc and resources/templates/default/home/.zshrc must stay in sync")

	content := string(embedBytes)
	assert.Contains(t, content, "~/.scion/scion-env",
		"default .zshrc must source ~/.scion/scion-env")
	assert.NotContains(t, content, ".bashrc",
		"default .zshrc must not source bash-only ~/.bashrc (breaks zsh with shopt errors and raw bash PS1)")
}
