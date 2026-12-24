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

package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/agenthome"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
)

// contextSourceItem pairs a declared ContextItem with the template that
// declared it (nil for inline config entries), so type "file" resolves
// strictly against its declaring template directory.
type contextSourceItem struct {
	item   api.ContextItem
	tpl    *config.Template
	source string
}

// contextRuntimeMetadata supplies Scion-native fields for type "runtime"
// context items.
type contextRuntimeMetadata struct {
	AgentName         string
	ProjectDir        string
	TemplateName      string
	HarnessConfigName string
}

// contextSystemEnabled reports whether hub.context_system is enabled for this
// provisioning/start. Mirrors agentPluginsEnabled: in broker mode the hub's
// dispatch experiments decide; outside broker mode local_experiments decide.
func contextSystemEnabled(ctx context.Context, settings *config.VersionedSettings) bool {
	return experimentOn(ctx, settings)(experiments.ContextSystem)
}

// hasContextItems reports whether any template in chain or inlineCfg declares
// at least one context item.
func hasContextItems(chain []*config.Template, inlineCfg *api.ScionConfig) bool {
	if inlineCfg != nil && len(inlineCfg.Contexts) > 0 {
		return true
	}
	for _, tpl := range chain {
		if tpl == nil {
			continue
		}
		cfg, err := tpl.LoadConfig()
		if err == nil && cfg != nil && len(cfg.Contexts) > 0 {
			return true
		}
	}
	return false
}

// collectMergedContextSources gathers ContextItems from each template in chain
// (in order) followed by inlineCfg, deduplicating by normalized Name with
// last-declaration-wins semantics.
func collectMergedContextSources(chain []*config.Template, inlineCfg *api.ScionConfig) []contextSourceItem {
	var all []contextSourceItem
	for _, tpl := range chain {
		if tpl == nil {
			continue
		}
		cfg, err := tpl.LoadConfig()
		if err != nil || cfg == nil || len(cfg.Contexts) == 0 {
			continue
		}
		ref := templateRef(tpl)
		for _, item := range cfg.Contexts {
			if item.Scope == "" {
				item.Scope = "template"
			}
			all = append(all, contextSourceItem{
				item:   item,
				tpl:    tpl,
				source: ref,
			})
		}
	}
	if inlineCfg != nil && len(inlineCfg.Contexts) > 0 {
		for _, item := range inlineCfg.Contexts {
			if item.Scope == "" {
				item.Scope = "inline"
			}
			all = append(all, contextSourceItem{
				item:   item,
				tpl:    nil,
				source: "inline",
			})
		}
	}
	if len(all) == 0 {
		return nil
	}
	last := make(map[string]int, len(all))
	for i, s := range all {
		last[api.NormalizeContextName(s.item.Name)] = i
	}
	out := make([]contextSourceItem, 0, len(last))
	for i, s := range all {
		if last[api.NormalizeContextName(s.item.Name)] == i {
			out = append(out, s)
		}
	}
	return out
}

// stageAndAggregateContexts validates, stages mounted context items into
// agentHome (confined via pkg/agenthome), and returns the aggregated XML-tagged
// markdown block for all items without mount_path.
func stageAndAggregateContexts(
	ctx context.Context,
	agentHome *agenthome.Home,
	chain []*config.Template,
	inlineCfg *api.ScionConfig,
	meta contextRuntimeMetadata,
) ([]byte, error) {
	sources := collectMergedContextSources(chain, inlineCfg)
	if len(sources) == 0 {
		return nil, nil
	}

	items := make([]api.ContextItem, len(sources))
	for i, s := range sources {
		items[i] = s.item
	}
	if err := api.ValidateContexts(items); err != nil {
		return nil, fmt.Errorf("invalid contexts: %w", err)
	}

	var (
		blocks     []string
		totalBytes int64
	)

	for _, src := range sources {
		item := src.item
		if item.MountPath != "" {
			cleanMount := path.Clean(item.MountPath)
			if reserved, collides := collidesWithReservedHomePath(cleanMount); collides {
				err := fmt.Errorf("context %q: mount_path %q collides with reserved path %q", item.Name, item.MountPath, reserved)
				if item.Optional {
					addStartWarning(ctx, fmt.Sprintf("contexts: skipped optional item %q: %v", item.Name, err))
					continue
				}
				return nil, err
			}
			n, err := stageMountedContextItem(agentHome, src, cleanMount)
			if err != nil {
				if item.Optional {
					addStartWarning(ctx, fmt.Sprintf("contexts: skipped optional item %q: %v", item.Name, err))
					continue
				}
				return nil, fmt.Errorf("context %q: %w", item.Name, err)
			}
			totalBytes += n
			if totalBytes > api.MaxContextTotalBytes {
				return nil, fmt.Errorf("contexts: total staged size exceeds limit of %d bytes", api.MaxContextTotalBytes)
			}
			continue
		}

		content, err := resolveAggregatedContextContent(src, meta)
		if err != nil {
			if item.Optional {
				addStartWarning(ctx, fmt.Sprintf("contexts: skipped optional item %q: %v", item.Name, err))
				continue
			}
			return nil, fmt.Errorf("context %q: %w", item.Name, err)
		}
		if len(content) > api.MaxContextItemBytes {
			return nil, fmt.Errorf("context %q: content exceeds max size of %d bytes", item.Name, api.MaxContextItemBytes)
		}
		totalBytes += int64(len(content))
		if totalBytes > api.MaxContextTotalBytes {
			return nil, fmt.Errorf("contexts: total context size exceeds limit of %d bytes", api.MaxContextTotalBytes)
		}
		if len(bytes.TrimSpace(content)) == 0 {
			continue
		}
		blocks = append(blocks, formatContextBlock(item.Name, content))
	}

	if len(blocks) == 0 {
		return nil, nil
	}
	return []byte(strings.Join(blocks, "\n\n")), nil
}

func resolveAggregatedContextContent(src contextSourceItem, meta contextRuntimeMetadata) ([]byte, error) {
	item := src.item
	switch item.Type {
	case api.ContextTypeText:
		return []byte(item.Text), nil
	case api.ContextTypeRuntime:
		return formatRuntimeContext(meta), nil
	case api.ContextTypeFile:
		if src.tpl == nil {
			return nil, errors.New("type \"file\" is only supported from templates (no declaring template directory)")
		}
		tplDir, err := src.tpl.OpenDir()
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil, fmt.Errorf("template directory not found for %q", item.Path)
		case isLinkRefusal(err):
			return nil, errors.New("template directory is a symbolic link or sits below one")
		case err != nil:
			return nil, err
		}
		defer func() { _ = tplDir.Close() }()

		cleanPath := path.Clean(item.Path)
		fi, err := tplDir.Lstat(cleanPath)
		if err != nil {
			return nil, fmt.Errorf("failed to stat %q: %w", item.Path, err)
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return nil, fmt.Errorf("path %q is a symbolic link", item.Path)
		}
		if !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("path %q must be a regular file when mount_path is empty", item.Path)
		}
		if fi.Size() > api.MaxContextItemBytes {
			return nil, fmt.Errorf("file %q exceeds max size of %d bytes", item.Path, api.MaxContextItemBytes)
		}
		data, err := tplDir.ReadFile(cleanPath, api.MaxContextItemBytes)
		if err != nil {
			return nil, fmt.Errorf("failed to read %q: %w", item.Path, err)
		}
		return data, nil
	default:
		return nil, fmt.Errorf("unsupported context type %q", item.Type)
	}
}

func stageMountedContextItem(agentHome *agenthome.Home, src contextSourceItem, cleanMount string) (int64, error) {
	item := src.item
	mode := os.FileMode(0o644)
	if item.FileMode != nil {
		mode = os.FileMode(*item.FileMode)
	}

	switch item.Type {
	case api.ContextTypeText:
		data := []byte(item.Text)
		if err := agentHome.WriteFile(cleanMount, data, mode); err != nil {
			return 0, fmt.Errorf("failed to write mount_path %q: %w", cleanMount, err)
		}
		return int64(len(data)), nil

	case api.ContextTypeFile:
		if src.tpl == nil {
			return 0, errors.New("type \"file\" is only supported from templates (no declaring template directory)")
		}
		tplDir, err := src.tpl.OpenDir()
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return 0, fmt.Errorf("template directory not found for %q", item.Path)
		case isLinkRefusal(err):
			return 0, errors.New("template directory is a symbolic link or sits below one")
		case err != nil:
			return 0, err
		}
		defer func() { _ = tplDir.Close() }()

		cleanPath := path.Clean(item.Path)
		fi, err := tplDir.Lstat(cleanPath)
		if err != nil {
			return 0, fmt.Errorf("failed to stat %q: %w", item.Path, err)
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return 0, fmt.Errorf("path %q is a symbolic link", item.Path)
		}
		if fi.IsDir() {
			if err := agenthome.CheckTree(tplDir, cleanPath); err != nil {
				return 0, fmt.Errorf("refused tree %q: %w", item.Path, err)
			}
			lim := agenthome.Limits{
				MaxFiles: api.MaxContextMountFiles,
				MaxBytes: api.MaxContextTotalBytes,
				MaxDepth: 32,
			}
			if err := agentHome.InstallTreeFrom(tplDir, cleanPath, cleanMount, lim); err != nil {
				return 0, fmt.Errorf("failed to install directory %q to %q: %w", item.Path, cleanMount, err)
			}
			return 0, nil
		}
		if !fi.Mode().IsRegular() {
			return 0, fmt.Errorf("path %q must be a regular file or directory", item.Path)
		}
		if fi.Size() > api.MaxContextItemBytes {
			return 0, fmt.Errorf("file %q exceeds max size of %d bytes", item.Path, api.MaxContextItemBytes)
		}
		data, srcMode, err := tplDir.ReadFileMode(cleanPath, api.MaxContextItemBytes)
		if err != nil {
			return 0, fmt.Errorf("failed to read %q: %w", item.Path, err)
		}
		writeMode := mode
		if item.FileMode == nil {
			writeMode = agenthome.CopyFileMode(srcMode)
		}
		if err := agentHome.WriteFile(cleanMount, data, writeMode); err != nil {
			return 0, fmt.Errorf("failed to write mount_path %q: %w", cleanMount, err)
		}
		return int64(len(data)), nil

	default:
		return 0, fmt.Errorf("type %q does not support mount_path", item.Type)
	}
}

func formatContextBlock(name string, content []byte) string {
	escaped := strings.NewReplacer(
		"&", "&amp;",
		`"`, "&quot;",
		"<", "&lt;",
		">", "&gt;",
	).Replace(name)
	body := strings.TrimRight(string(content), "\n")
	return fmt.Sprintf("<context name=%q>\n%s\n</context>", escaped, body)
}

func formatRuntimeContext(meta contextRuntimeMetadata) []byte {
	var b strings.Builder
	b.WriteString("Scion runtime context:\n")
	if meta.AgentName != "" {
		fmt.Fprintf(&b, "- agent: %s\n", meta.AgentName)
	}
	if meta.TemplateName != "" {
		fmt.Fprintf(&b, "- template: %s\n", meta.TemplateName)
	}
	if meta.HarnessConfigName != "" {
		fmt.Fprintf(&b, "- harness_config: %s\n", meta.HarnessConfigName)
	}
	if meta.ProjectDir != "" {
		fmt.Fprintf(&b, "- project_dir: %s\n", meta.ProjectDir)
	}
	return []byte(strings.TrimRight(b.String(), "\n"))
}

// appendAggregatedContext appends aggregated <context> blocks to existing
// rendered instructions without clobbering either side.
func appendAggregatedContext(instructions, aggregatedContext []byte) []byte {
	if len(bytes.TrimSpace(aggregatedContext)) == 0 {
		return instructions
	}
	if len(bytes.TrimSpace(instructions)) == 0 {
		return aggregatedContext
	}
	out := make([]byte, 0, len(instructions)+2+len(aggregatedContext))
	out = append(out, instructions...)
	out = append(out, '\n', '\n')
	out = append(out, aggregatedContext...)
	return out
}
