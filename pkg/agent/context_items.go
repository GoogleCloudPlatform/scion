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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agenthome"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
)

const (
	contextManifestRel     = ".scion/context-manifest.json"
	contextManifestVersion = 1
	maxContextManifestSize = 256 * 1024 // 256 KiB
)

// contextManifest records the agent-home-relative paths Scion previously
// staged for mounted ContextItems, so removed entries are pruned on the next
// render without deleting unknown user files.
type contextManifest struct {
	Version int      `json:"version"`
	Mounted []string `json:"mounted,omitempty"`
}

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

// contextHTTPClient and contextGitRunner are package-level seams so unit tests
// can exercise URL and Git context handling deterministically without network.
var (
	contextHTTPClient = newContextHTTPClient

	contextGitRunner = func(ctx context.Context, args []string, env []string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Env = env
		return cmd.CombinedOutput()
	}
)

// newContextHTTPClient returns the default URL-context client. Its dialer
// refuses loopback, private, link-local, multicast, unspecified, and other
// non-public addresses so a template cannot use the broker as an SSRF proxy to
// cloud metadata or an internal network. Redirects are restricted to HTTPS and
// are subject to the same dialer check.
func newContextHTTPClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: timeout}
	transport := &http.Transport{
		// A configured proxy would resolve the target itself and bypass the
		// destination-IP check below.
		Proxy:                  nil,
		DialContext:            contextPublicDialContext(dialer),
		TLSHandshakeTimeout:    timeout,
		ResponseHeaderTimeout:  timeout,
		ExpectContinueTimeout:  time.Second,
		IdleConnTimeout:        30 * time.Second,
		MaxIdleConns:           4,
		MaxResponseHeaderBytes: 1 << 20,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= api.MaxContextURLRedirects {
				return fmt.Errorf("exceeded max redirects (%d)", api.MaxContextURLRedirects)
			}
			if strings.ToLower(req.URL.Scheme) != "https" {
				return errors.New("redirect to non-https scheme refused")
			}
			if req.URL.User != nil {
				return errors.New("redirect with embedded credentials refused")
			}
			return nil
		},
	}
}

func contextPublicDialContext(dialer *net.Dialer) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("invalid address")
		}
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("resolve host %q: %w", host, err)
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("host %q resolved to no addresses", host)
		}
		for _, ip := range ips {
			if !isPublicContextIP(ip.IP) {
				return nil, fmt.Errorf("refusing non-public address for host %q", host)
			}
		}
		var lastErr error
		for _, ip := range ips {
			if network == "tcp4" && ip.IP.To4() == nil {
				continue
			}
			if network == "tcp6" && ip.IP.To4() != nil {
				continue
			}
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.IP.String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		if lastErr == nil {
			lastErr = fmt.Errorf("no address usable on network %q", network)
		}
		return nil, lastErr
	}
}

// isPublicContextIP reports whether ip is a globally routable unicast address.
// It fails closed for loopback, private, link-local, multicast, unspecified,
// carrier-grade NAT, benchmarking, and NAT64 ranges.
func isPublicContextIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip4 := ip.To4(); ip4 != nil {
		ip = ip4
	}
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() ||
		ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() {
		return false
	}
	if ip4 := ip.To4(); ip4 != nil {
		switch {
		case ip4[0] == 0: // "this network"
			return false
		case ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127: // 100.64.0.0/10
			return false
		case ip4[0] == 198 && (ip4[1] == 18 || ip4[1] == 19): // 198.18.0.0/15
			return false
		}
	}
	// IPv6 transition ranges can carry or translate to an internal IPv4
	// destination: 64:ff9b::/96 (NAT64), 2002::/16 (6to4), and
	// 2001:0000::/32 (Teredo).
	if len(ip) == net.IPv6len {
		switch {
		case ip[0] == 0x00 && ip[1] == 0x64 && ip[2] == 0xff && ip[3] == 0x9b:
			return false
		case ip[0] == 0x20 && ip[1] == 0x02:
			return false
		case ip[0] == 0x20 && ip[1] == 0x01 && ip[2] == 0x00 && ip[3] == 0x00:
			return false
		}
	}
	return true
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

// mergedContextSourcesForRerender adds contexts present only in the resolved
// config (for example, an inline context persisted at create time) to the
// chain/inline sources. Without this fallback a prompt-only re-render would
// recompute the aggregated context from an empty source list and drop it.
func mergedContextSourcesForRerender(in rerenderInputs) []contextSourceItem {
	sources := collectMergedContextSources(in.Chain, in.Inline)
	if in.Config == nil || len(in.Config.Contexts) == 0 {
		return sources
	}
	seen := make(map[string]bool, len(sources))
	for _, src := range sources {
		seen[api.NormalizeContextName(src.item.Name)] = true
	}
	for _, item := range in.Config.Contexts {
		key := api.NormalizeContextName(item.Name)
		if seen[key] {
			continue
		}
		seen[key] = true
		sources = append(sources, contextSourceItem{item: item})
	}
	return sources
}

// collectMergedContextSources gathers ContextItems from each template in chain
// (in order) followed by inlineCfg, deduplicating by normalized Name with
// last-declaration-wins semantics. Disabled items remain in the merged slice
// until validation passes and are then skipped during staging/rendering.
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
// agentHome (confined via pkg/agenthome), prunes previously mounted paths
// recorded in contextManifestRel that are no longer active, and returns the
// aggregated XML-tagged markdown block for all active items without mount_path.
func stageAndAggregateContexts(
	ctx context.Context,
	agentHome *agenthome.Home,
	chain []*config.Template,
	inlineCfg *api.ScionConfig,
	meta contextRuntimeMetadata,
) ([]byte, error) {
	return stageAndAggregateContextSources(ctx, agentHome, collectMergedContextSources(chain, inlineCfg), meta)
}

func stageAndAggregateContextSources(
	ctx context.Context,
	agentHome *agenthome.Home,
	sources []contextSourceItem,
	meta contextRuntimeMetadata,
) ([]byte, error) {
	prevManifest := readContextManifest(agentHome)
	if len(sources) == 0 {
		if len(prevManifest.Mounted) > 0 {
			if err := pruneRemovedContextMounts(agentHome, prevManifest.Mounted, nil); err != nil {
				return nil, err
			}
			if err := writeContextManifest(agentHome, nil); err != nil {
				return nil, err
			}
		}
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
		newMounted   []string
		mountedBytes int64
	)

	for _, src := range sources {
		item := src.item
		if item.Disabled || item.MountPath == "" {
			continue
		}
		cleanMount := path.Clean(item.MountPath)
		if reserved, collides := collidesWithReservedHomePath(cleanMount); collides {
			err := fmt.Errorf("context %q: mount_path %q collides with reserved path %q", item.Name, item.MountPath, reserved)
			if item.Optional {
				addStartWarning(ctx, fmt.Sprintf("contexts: skipped optional item %q: %v", item.Name, err))
				continue
			}
			return nil, err
		}
		n, err := stageMountedContextItem(ctx, agentHome, src, cleanMount)
		if err != nil {
			if item.Optional {
				addStartWarning(ctx, fmt.Sprintf("contexts: skipped optional item %q: %v", item.Name, err))
				continue
			}
			return nil, fmt.Errorf("context %q: %w", item.Name, err)
		}
		newMounted = append(newMounted, cleanMount)
		mountedBytes += n
		if mountedBytes > api.MaxContextTotalBytes {
			return nil, fmt.Errorf("contexts: total staged size exceeds limit of %d bytes", api.MaxContextTotalBytes)
		}
	}

	blocks, aggregateBytes, err := aggregateContextSources(ctx, sources, meta)
	if err != nil {
		return nil, err
	}
	if mountedBytes+aggregateBytes > api.MaxContextTotalBytes {
		return nil, fmt.Errorf("contexts: total context size exceeds limit of %d bytes", api.MaxContextTotalBytes)
	}

	if len(prevManifest.Mounted) > 0 {
		if err := pruneRemovedContextMounts(agentHome, prevManifest.Mounted, newMounted); err != nil {
			return nil, err
		}
	}
	if len(newMounted) > 0 || len(prevManifest.Mounted) > 0 {
		if err := writeContextManifest(agentHome, newMounted); err != nil {
			return nil, err
		}
	}

	return blocks, nil
}

// aggregateContextSources returns the XML-tagged instruction block for every
// active item that is not mounted at a path. It is side-effect free apart from
// start warnings, so both provisioning and a prompt-only re-render can refresh
// aggregated context without staging or re-cloning mounted items.
func aggregateContextSources(ctx context.Context, sources []contextSourceItem, meta contextRuntimeMetadata) ([]byte, int64, error) {
	var (
		blocks     []string
		totalBytes int64
	)
	for _, src := range sources {
		item := src.item
		if item.Disabled || item.MountPath != "" {
			continue
		}
		content, err := resolveAggregatedContextContent(ctx, src, meta)
		if err != nil {
			if item.Optional {
				addStartWarning(ctx, fmt.Sprintf("contexts: skipped optional item %q: %v", item.Name, err))
				continue
			}
			return nil, 0, fmt.Errorf("context %q: %w", item.Name, err)
		}
		if len(content) > api.MaxContextItemBytes {
			return nil, 0, fmt.Errorf("context %q: content exceeds max size of %d bytes", item.Name, api.MaxContextItemBytes)
		}
		totalBytes += int64(len(content))
		if totalBytes > api.MaxContextTotalBytes {
			return nil, 0, fmt.Errorf("contexts: total context size exceeds limit of %d bytes", api.MaxContextTotalBytes)
		}
		if len(bytes.TrimSpace(content)) == 0 {
			continue
		}
		blocks = append(blocks, formatContextBlock(item.Name, content))
	}
	if len(blocks) == 0 {
		return nil, totalBytes, nil
	}
	return []byte(strings.Join(blocks, "\n\n")), totalBytes, nil
}

func readContextManifest(agentHome *agenthome.Home) contextManifest {
	if agentHome == nil {
		return contextManifest{Version: contextManifestVersion}
	}
	data, err := agentHome.ReadFile(contextManifestRel, maxContextManifestSize)
	if err != nil {
		return contextManifest{Version: contextManifestVersion}
	}
	var m contextManifest
	if err := json.Unmarshal(data, &m); err != nil || m.Version != contextManifestVersion {
		return contextManifest{Version: contextManifestVersion}
	}
	return m
}

func writeContextManifest(agentHome *agenthome.Home, mounted []string) error {
	sorted := slices.Clone(mounted)
	sort.Strings(sorted)
	m := contextManifest{
		Version: contextManifestVersion,
		Mounted: sorted,
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal context manifest: %w", err)
	}
	return writeContextFile(agentHome, contextManifestRel, data, 0o644)
}

func writeContextFile(agentHome *agenthome.Home, rel string, data []byte, mode os.FileMode) error {
	if dir := path.Dir(rel); dir != "." && dir != "" {
		if err := agentHome.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return agentHome.WriteFile(rel, data, mode)
}

func pruneRemovedContextMounts(agentHome *agenthome.Home, prevMounted, newMounted []string) error {
	keep := make(map[string]bool, len(newMounted))
	for _, p := range newMounted {
		keep[path.Clean(p)] = true
	}
	for _, p := range prevMounted {
		// The manifest lives in the agent-writable home, so treat it as
		// untrusted: a compromised agent could otherwise list "." or a
		// reserved control-plane path and get RemoveAll to delete it.
		if err := api.ValidateContextRelPath("context manifest path", p); err != nil {
			continue
		}
		clean := path.Clean(p)
		if keep[clean] {
			continue
		}
		// .scion is the control-plane directory; never let a manifest entry
		// delete a file there, even one not in the reserved list yet.
		if clean == ".scion" || strings.HasPrefix(clean, ".scion/") {
			continue
		}
		if _, collides := collidesWithReservedHomePath(clean); collides {
			continue
		}
		if pathOverlapsMounted(clean, keep) {
			// The old path is an ancestor or descendant of a new mount. The new
			// mount may hold content at the old path, so pruning must not delete it.
			continue
		}
		if err := agentHome.RemoveAll(clean); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("prune removed context path %q: %w", clean, err)
		}
	}
	return nil
}

func pathOverlapsMounted(clean string, keep map[string]bool) bool {
	prefix := clean + "/"
	for p := range keep {
		if strings.HasPrefix(p, prefix) || strings.HasPrefix(clean, p+"/") {
			return true
		}
	}
	return false
}

func resolveAggregatedContextContent(ctx context.Context, src contextSourceItem, meta contextRuntimeMetadata) ([]byte, error) {
	item := src.item
	switch item.Type {
	case api.ContextTypeText:
		return []byte(item.Text), nil
	case api.ContextTypeRuntime:
		return formatRuntimeContext(meta), nil
	case api.ContextTypeURL:
		return fetchContextURL(ctx, item.URL)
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

func stageMountedContextItem(ctx context.Context, agentHome *agenthome.Home, src contextSourceItem, cleanMount string) (int64, error) {
	item := src.item
	mode := os.FileMode(0o644)
	if item.FileMode != nil {
		mode = os.FileMode(*item.FileMode)
	}

	switch item.Type {
	case api.ContextTypeText:
		data := []byte(item.Text)
		if err := writeContextFile(agentHome, cleanMount, data, mode); err != nil {
			return 0, fmt.Errorf("failed to write mount_path %q: %w", cleanMount, err)
		}
		return int64(len(data)), nil

	case api.ContextTypeURL:
		data, err := fetchContextURL(ctx, item.URL)
		if err != nil {
			return 0, err
		}
		if err := writeContextFile(agentHome, cleanMount, data, mode); err != nil {
			return 0, fmt.Errorf("failed to write mount_path %q: %w", cleanMount, err)
		}
		return int64(len(data)), nil

	case api.ContextTypeGit:
		return cloneGitContextIntoHome(ctx, agentHome, item.Git, cleanMount)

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
			n, err := contextTreeBytes(tplDir, cleanPath, api.MaxContextTotalBytes)
			if err != nil {
				return 0, fmt.Errorf("directory %q: %w", item.Path, err)
			}
			lim := agenthome.Limits{
				MaxFiles: api.MaxContextMountFiles,
				MaxBytes: api.MaxContextTotalBytes,
				MaxDepth: 32,
			}
			if err := agentHome.InstallTreeFrom(tplDir, cleanPath, cleanMount, lim); err != nil {
				return 0, fmt.Errorf("failed to install directory %q to %q: %w", item.Path, cleanMount, err)
			}
			return n, nil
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
		if err := writeContextFile(agentHome, cleanMount, data, writeMode); err != nil {
			return 0, fmt.Errorf("failed to write mount_path %q: %w", cleanMount, err)
		}
		return int64(len(data)), nil

	default:
		return 0, fmt.Errorf("type %q does not support mount_path", item.Type)
	}
}

func fetchContextURL(ctx context.Context, cfg *api.ContextURL) ([]byte, error) {
	if cfg == nil {
		return nil, errors.New("missing url config")
	}
	parsed, err := url.Parse(strings.TrimSpace(cfg.Source))
	if err != nil || strings.ToLower(parsed.Scheme) != "https" || parsed.Hostname() == "" || parsed.User != nil {
		return nil, errors.New("invalid url.source (must be https without embedded credentials)")
	}
	timeout := api.DefaultContextURLTimeout
	if cfg.Timeout != "" {
		d, err := api.ParseDuration(cfg.Timeout)
		if err != nil || d <= 0 || d > api.MaxContextURLTimeout {
			return nil, fmt.Errorf("invalid url.timeout (must be > 0 and <= %s)", api.MaxContextURLTimeout)
		}
		timeout = d
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return nil, errors.New("failed to build context URL request")
	}
	client := contextHTTPClient(timeout)
	resp, err := client.Do(req)
	if err != nil {
		// Never echo the full URL (which could contain a query string with a
		// token). url.Error's message includes the URL, so report only the
		// underlying cause.
		return nil, fmt.Errorf("failed to fetch context URL from host %q: %v", parsed.Host, contextURLErrorCause(err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("context URL from host %q returned HTTP %d", parsed.Host, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, api.MaxContextItemBytes+1))
	if err != nil {
		return nil, fmt.Errorf("failed to read context URL body from host %q: %w", parsed.Host, err)
	}
	if len(data) > api.MaxContextItemBytes {
		return nil, fmt.Errorf("context URL body exceeds max size of %d bytes", api.MaxContextItemBytes)
	}
	return data, nil
}

func contextURLErrorCause(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		return urlErr.Err
	}
	return err
}

func cloneGitContextIntoHome(ctx context.Context, agentHome *agenthome.Home, cfg *api.ContextGit, cleanMount string) (int64, error) {
	if cfg == nil {
		return 0, errors.New("missing git config")
	}
	tmpRoot, err := os.MkdirTemp("", "scion-ctx-git-")
	if err != nil {
		return 0, fmt.Errorf("failed to create temp directory for git context: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpRoot) }()

	cloneDir := filepath.Join(tmpRoot, "repo")
	depth := cfg.Depth
	if depth <= 0 {
		depth = 1
	}
	args := []string{"clone", "--depth", strconv.Itoa(depth)}
	if cfg.Ref != "" {
		args = append(args, "--branch", cfg.Ref)
	}
	if cfg.RecurseSubmodules {
		args = append(args, "--recurse-submodules")
	}
	args = append(args, "--", cfg.Repository, cloneDir)

	env := contextGitEnv()
	if out, err := contextGitRunner(ctx, args, env); err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return 0, fmt.Errorf("git clone failed: %w: %s", err, msg)
		}
		return 0, fmt.Errorf("git clone failed: %w", err)
	}

	srcRel := "."
	if cfg.Subpath != "" {
		srcRel = path.Clean(cfg.Subpath)
	}
	srcHome, err := agenthome.Open(cloneDir)
	if err != nil {
		return 0, fmt.Errorf("failed to open cloned repository: %w", err)
	}
	defer func() { _ = srcHome.Close() }()

	if err := agenthome.CheckTree(srcHome, srcRel); err != nil {
		return 0, fmt.Errorf("refused cloned tree %q: %w", srcRel, err)
	}
	n, err := contextTreeBytes(srcHome, srcRel, api.MaxContextTotalBytes)
	if err != nil {
		return 0, fmt.Errorf("cloned tree %q: %w", srcRel, err)
	}
	lim := agenthome.Limits{
		MaxFiles: api.MaxContextMountFiles,
		MaxBytes: api.MaxContextTotalBytes,
		MaxDepth: 32,
	}
	if err := agentHome.InstallTreeFrom(srcHome, srcRel, cleanMount, lim); err != nil {
		return 0, fmt.Errorf("failed to install cloned repository to %q: %w", cleanMount, err)
	}
	return n, nil
}

// contextTreeBytes sums regular-file sizes below rel. It is called after
// CheckTree, so it can rely on a tree without links or special files.
func contextTreeBytes(home *agenthome.Home, rel string, max int64) (int64, error) {
	var total int64
	var walk func(string, int) error
	walk = func(p string, depth int) error {
		if depth > 32 {
			return errors.New("tree exceeds maximum depth")
		}
		fi, err := home.Lstat(p)
		if err != nil {
			return err
		}
		if fi.IsDir() {
			entries, err := home.ReadDir(p)
			if err != nil {
				return err
			}
			for _, entry := range entries {
				if agenthome.SkipCopyName(entry.Name(), entry.IsDir()) {
					continue
				}
				if err := walk(path.Join(p, entry.Name()), depth+1); err != nil {
					return err
				}
			}
			return nil
		}
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("%q is not a regular file", p)
		}
		total += fi.Size()
		if total > max {
			return fmt.Errorf("tree exceeds %d bytes", max)
		}
		return nil
	}
	if rel == "." {
		entries, err := home.ReadDir(".")
		if err != nil {
			return 0, err
		}
		for _, entry := range entries {
			if agenthome.SkipCopyName(entry.Name(), entry.IsDir()) {
				continue
			}
			if err := walk(entry.Name(), 1); err != nil {
				return 0, err
			}
		}
		return total, nil
	}
	if err := walk(rel, 0); err != nil {
		return 0, err
	}
	return total, nil
}

// contextGitEnv returns the host environment with the context clone's
// non-interactive overrides replacing, not shadowing, any inherited value.
func contextGitEnv() []string {
	hostEnv := os.Environ()
	env := make([]string, 0, len(hostEnv)+2)
	for _, entry := range hostEnv {
		if strings.HasPrefix(entry, "GIT_TERMINAL_PROMPT=") || strings.HasPrefix(entry, "GIT_PROTOCOL_FROM_USER=") {
			continue
		}
		env = append(env, entry)
	}
	return append(env, "GIT_TERMINAL_PROMPT=0", "GIT_PROTOCOL_FROM_USER=0")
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
