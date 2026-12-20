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

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	"github.com/spf13/cobra"
)

type sharedDirKind string

const (
	sharedDirKindProject     sharedDirKind = "project"
	sharedDirKindApplication sharedDirKind = "application"
	sharedDirKindVolume      sharedDirKind = "volume"
)

// sharedDirListItem represents one entry returned by `scion shared-dir list`
// and `scion shared-dir info`.
type sharedDirListItem struct {
	Name        string        `json:"name"`
	Kind        sharedDirKind `json:"kind"`
	ReadOnly    bool          `json:"read_only"`
	InWorkspace bool          `json:"in_workspace"`
	Mount       string        `json:"mount"`
	HostPath    string        `json:"host_path,omitempty"`
	Exists      bool          `json:"exists"`

	// provisionedKnown is true when Exists was verified against disk
	// (either a container mount path or a local host path).
	provisionedKnown bool
}

type sharedDirResolveEnv struct {
	inContainer       bool
	crossProject      bool
	volumesRoot       string
	workspaceRoots    []string
	appDir            string
	sharedDirPathsEnv string
	procMountsPath    string
	fetchHubDirs      func(ctx context.Context) ([]hubclient.SharedDirEntry, bool, error)
	loadLocalDirs     func() ([]config.SharedDirInfo, error)
}

func isSharedDirContainerContext() bool {
	return resolveMode() == ModeAgent ||
		os.Getenv("SCION_AGENT_NAME") != "" ||
		os.Getenv("SCION_VOLUMES") != "" ||
		os.Getenv("SCION_SHARED_DIR_PATHS") != "" ||
		os.Getenv("SCION_APP_DIR") != ""
}

func defaultSharedDirResolveEnv(cmd *cobra.Command) sharedDirResolveEnv {
	volumesRoot := os.Getenv("SCION_VOLUMES")
	if volumesRoot == "" {
		volumesRoot = "/scion-volumes"
	}
	wsRoots := []string{"/workspace"}
	if cwd, err := os.Getwd(); err == nil && cwd != "" && filepath.Clean(cwd) != "/workspace" {
		wsRoots = append(wsRoots, cwd)
	}
	return sharedDirResolveEnv{
		inContainer:       isSharedDirContainerContext(),
		crossProject:      detectCrossProjectTarget(cmd) != "",
		volumesRoot:       volumesRoot,
		workspaceRoots:    wsRoots,
		appDir:            os.Getenv("SCION_APP_DIR"),
		sharedDirPathsEnv: os.Getenv("SCION_SHARED_DIR_PATHS"),
		procMountsPath:    "/proc/mounts",
		fetchHubDirs: func(ctx context.Context) ([]hubclient.SharedDirEntry, bool, error) {
			hubCtx, err := requireHubWith(projectPath, true)
			if err != nil {
				return nil, false, err
			}
			projectID, err := GetProjectID(hubCtx)
			if err != nil || projectID == "" {
				return nil, false, err
			}
			dirs, err := hubCtx.Client.Projects().ListSharedDirs(ctx, projectID)
			if err != nil {
				return nil, false, err
			}
			return dirs, true, nil
		},
		loadLocalDirs: func() ([]config.SharedDirInfo, error) {
			projectDir, err := config.GetResolvedProjectDir(projectPath)
			if err != nil {
				return nil, fmt.Errorf("failed to resolve project: %w", err)
			}
			settings, _, err := config.LoadEffectiveSettings(projectDir)
			if err != nil {
				return nil, fmt.Errorf("failed to load settings: %w", err)
			}
			if len(settings.SharedDirs) == 0 {
				return nil, nil
			}
			infos, err := config.GetSharedDirInfos(projectDir, settings.SharedDirs)
			if err != nil {
				return nil, fmt.Errorf("failed to get shared dir info: %w", err)
			}
			return infos, nil
		},
	}
}

func resolveSharedDirItems(ctx context.Context, env sharedDirResolveEnv) ([]sharedDirListItem, error) {
	byName := make(map[string]*sharedDirListItem)
	scanContainer := env.inContainer && !env.crossProject

	var mountRO map[string]bool
	if scanContainer && env.procMountsPath != "" {
		mountRO = readMountReadOnlyMap(env.procMountsPath)
	}

	hubOK := false
	if env.fetchHubDirs != nil {
		if hubDirs, ok, err := env.fetchHubDirs(ctx); err == nil && ok {
			hubOK = true
			for _, d := range hubDirs {
				mount := d.Target
				if mount == "" {
					mount = projectfs.SharedDirTarget(d.Name, d.InWorkspace, "")
				}
				item := &sharedDirListItem{
					Name:        d.Name,
					Kind:        sharedDirKindProject,
					ReadOnly:    d.ReadOnly,
					InWorkspace: d.InWorkspace,
					Mount:       mount,
				}
				if scanContainer {
					item.Exists = isExistingDir(mount)
					item.provisionedKnown = true
					if ro, ok := mountRO[filepath.Clean(mount)]; ok && ro {
						item.ReadOnly = true
					}
				}
				byName[d.Name] = item
			}
		}
	}

	if env.loadLocalDirs != nil {
		localInfos, localErr := env.loadLocalDirs()
		if localErr == nil {
			for _, info := range localInfos {
				if existing, ok := byName[info.Name]; ok {
					if !env.inContainer {
						existing.HostPath = info.HostPath
						existing.Exists = info.Exists
						existing.provisionedKnown = true
					}
					continue
				}
				mount := projectfs.SharedDirTarget(info.Name, info.InWorkspace, "")
				item := &sharedDirListItem{
					Name:        info.Name,
					Kind:        sharedDirKindProject,
					ReadOnly:    info.ReadOnly,
					InWorkspace: info.InWorkspace,
					Mount:       mount,
				}
				if scanContainer {
					item.Exists = isExistingDir(mount)
					item.provisionedKnown = true
					if ro, ok := mountRO[filepath.Clean(mount)]; ok && ro {
						item.ReadOnly = true
					}
				} else {
					item.HostPath = info.HostPath
					item.Exists = info.Exists
					item.provisionedKnown = true
				}
				byName[info.Name] = item
			}
		} else if !hubOK && !env.inContainer {
			return nil, localErr
		}
	}

	if scanContainer {
		// 1. Project shared dirs declared via SCION_SHARED_DIR_PATHS (e.g. Kubernetes NFS claims).
		for _, pair := range parseSharedDirPathsEnv(env.sharedDirPathsEnv) {
			cleanPath := filepath.Clean(pair.mount)
			inWS := strings.Contains(filepath.ToSlash(cleanPath), "/.scion-volumes/")
			if existing, ok := byName[pair.name]; ok {
				existing.Mount = cleanPath
				existing.InWorkspace = existing.InWorkspace || inWS
				existing.Exists = isExistingDir(cleanPath)
				existing.provisionedKnown = true
				if ro, ok := mountRO[cleanPath]; ok && ro {
					existing.ReadOnly = true
				}
			} else {
				byName[pair.name] = &sharedDirListItem{
					Name:             pair.name,
					Kind:             sharedDirKindProject,
					ReadOnly:         mountRO[cleanPath],
					InWorkspace:      inWS,
					Mount:            cleanPath,
					Exists:           isExistingDir(cleanPath),
					provisionedKnown: true,
				}
			}
		}

		// 2. Scion Application snapshot mounted at SCION_APP_DIR (always read-only).
		cleanAppDir := ""
		if env.appDir != "" {
			cleanAppDir = filepath.Clean(env.appDir)
			appName := filepath.Base(cleanAppDir)
			if appName != "" && appName != "." && appName != "/" && isExistingDir(cleanAppDir) {
				byName[appName] = &sharedDirListItem{
					Name:             appName,
					Kind:             sharedDirKindApplication,
					ReadOnly:         true,
					InWorkspace:      false,
					Mount:            cleanAppDir,
					Exists:           true,
					provisionedKnown: true,
				}
			}
		}

		// 3. Mounted directories under /scion-volumes and <workspace>/.scion-volumes.
		scanRoot := func(root string, inWorkspace bool) {
			if root == "" {
				return
			}
			entries, err := os.ReadDir(root)
			if err != nil {
				return
			}
			for _, e := range entries {
				name := e.Name()
				if strings.HasPrefix(name, ".") {
					continue
				}
				fullPath := filepath.Clean(filepath.Join(root, name))
				if !isExistingDir(fullPath) {
					continue
				}
				if cleanAppDir != "" && fullPath == cleanAppDir {
					continue
				}
				if existing, ok := byName[name]; ok {
					existing.Exists = true
					existing.provisionedKnown = true
					if existing.Mount == "" {
						existing.Mount = fullPath
					}
					if ro, ok := mountRO[fullPath]; ok && ro {
						existing.ReadOnly = true
					}
					continue
				}
				byName[name] = &sharedDirListItem{
					Name:             name,
					Kind:             sharedDirKindVolume,
					ReadOnly:         mountRO[fullPath],
					InWorkspace:      inWorkspace,
					Mount:            fullPath,
					Exists:           true,
					provisionedKnown: true,
				}
			}
		}

		scanRoot(env.volumesRoot, false)
		seenWS := make(map[string]bool)
		for _, ws := range env.workspaceRoots {
			if ws == "" {
				continue
			}
			wsVolRoot := filepath.Clean(filepath.Join(ws, ".scion-volumes"))
			if seenWS[wsVolRoot] {
				continue
			}
			seenWS[wsVolRoot] = true
			scanRoot(wsVolRoot, true)
		}
	}

	items := make([]sharedDirListItem, 0, len(byName))
	for _, item := range byName {
		items = append(items, *item)
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].Name < items[j].Name
	})
	return items, nil
}

type sharedDirPathPair struct {
	name  string
	mount string
}

func parseSharedDirPathsEnv(raw string) []sharedDirPathPair {
	if raw == "" {
		return nil
	}
	var out []sharedDirPathPair
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		name, mount, ok := strings.Cut(entry, "=")
		name = strings.TrimSpace(name)
		mount = strings.TrimSpace(mount)
		if !ok || name == "" || mount == "" {
			continue
		}
		out = append(out, sharedDirPathPair{name: name, mount: mount})
	}
	return out
}

func isExistingDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// readMountReadOnlyMap parses a Linux /proc/mounts-formatted file and returns a
// map from cleaned mount point path to whether it is mounted read-only ("ro").
// On non-Linux platforms or when the file cannot be read, returns an empty map.
func readMountReadOnlyMap(path string) map[string]bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	result := make(map[string]bool)
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		mountPoint := filepath.Clean(unescapeProcMountPath(fields[1]))
		ro := false
		for _, opt := range strings.Split(fields[3], ",") {
			if opt == "ro" {
				ro = true
				break
			}
		}
		result[mountPoint] = ro
	}
	return result
}

func unescapeProcMountPath(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func formatSharedDirList(out io.Writer, items []sharedDirListItem, jsonOut bool) error {
	if len(items) == 0 {
		if jsonOut {
			return writeJSONTo(out, []sharedDirListItem{})
		}
		_, _ = fmt.Fprintln(out, "No shared directories configured.")
		return nil
	}
	if jsonOut {
		return writeJSONTo(out, items)
	}

	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "NAME\tKIND\tMODE\tMOUNT\tPROVISIONED")
	for _, info := range items {
		mode := "read-write"
		if info.ReadOnly {
			mode = "read-only"
		}
		mount := info.Mount
		if mount == "" {
			mount = projectfs.SharedDirTarget(info.Name, info.InWorkspace, "")
		}
		provisioned := "-"
		if info.provisionedKnown {
			if info.Exists {
				provisioned = "yes"
			} else {
				provisioned = "no"
			}
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", info.Name, info.Kind, mode, mount, provisioned)
	}
	return tw.Flush()
}

func formatSharedDirInfo(out io.Writer, info sharedDirListItem, jsonOut bool) error {
	if jsonOut {
		return writeJSONTo(out, info)
	}

	_, _ = fmt.Fprintf(out, "Name:         %s\n", info.Name)
	_, _ = fmt.Fprintf(out, "Kind:         %s\n", info.Kind)
	if info.ReadOnly {
		_, _ = fmt.Fprintln(out, "Mode:         read-only")
	} else {
		_, _ = fmt.Fprintln(out, "Mode:         read-write")
	}
	mount := info.Mount
	if mount == "" {
		mount = projectfs.SharedDirTarget(info.Name, info.InWorkspace, "")
	}
	_, _ = fmt.Fprintf(out, "Mount:        %s\n", mount)
	if info.HostPath != "" {
		_, _ = fmt.Fprintf(out, "Host path:    %s\n", info.HostPath)
	}
	if info.provisionedKnown {
		if info.Exists {
			_, _ = fmt.Fprintln(out, "Provisioned:  yes")
		} else {
			_, _ = fmt.Fprintln(out, "Provisioned:  no")
		}
	}
	return nil
}

var sharedDirCmd = &cobra.Command{
	Use:     "shared-dir",
	Aliases: []string{"sd"},
	Short:   "Manage project shared directories",
	Long:    `Shared directories provide filesystem-level state sharing between agents in a project.`,
}

var sharedDirListCmd = &cobra.Command{
	Use:   "list",
	Short: "List shared directories and mounted shared volumes",
	Long: `List shared directories for the current project.

Inside an agent container, also lists mounted shared volumes under
/scion-volumes and <workspace>/.scion-volumes with their kind labelled
(project, application, or volume).`,
	RunE: func(cmd *cobra.Command, args []string) error {
		parentCtx := cmd.Context()
		if parentCtx == nil {
			parentCtx = context.Background()
		}
		ctx, cancel := context.WithTimeout(parentCtx, 15*time.Second)
		defer cancel()

		items, err := resolveSharedDirItems(ctx, defaultSharedDirResolveEnv(cmd))
		if err != nil {
			return err
		}

		jsonOut := isJSONOutput() || rootOptions(cmd).JSONOutput()
		return formatSharedDirList(cmd.OutOrStdout(), items, jsonOut)
	},
}

var sharedDirCreateCmd = &cobra.Command{
	Use:   "create <name>",
	Short: "Create a new shared directory",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		name := args[0]

		// Validate the name
		if err := api.ValidateSharedDirs([]api.SharedDir{{Name: name}}); err != nil {
			return err
		}

		projectDir, err := config.GetResolvedProjectDir(projectPath)
		if err != nil {
			return fmt.Errorf("failed to resolve project: %w", err)
		}

		sdReadOnly, _ := cmd.Flags().GetBool("read-only")
		sdInWorkspace, _ := cmd.Flags().GetBool("in-workspace")

		newDir := api.SharedDir{
			Name:        name,
			ReadOnly:    sdReadOnly,
			InWorkspace: sdInWorkspace,
		}

		// The duplicate check and the append run under the settings lock,
		// from the read to the write, so a concurrent change is not lost.
		errExists := fmt.Errorf("shared directory %q already exists", name)
		if err := config.LoadModifySaveVersionedSettings(projectDir, func(vs *config.VersionedSettings) error {
			for _, d := range vs.SharedDirs {
				if d.Name == name {
					return errExists
				}
			}
			vs.SharedDirs = append(vs.SharedDirs, newDir)
			return nil
		}); err != nil {
			if errors.Is(err, errExists) {
				return err
			}
			return fmt.Errorf("failed to save settings: %w", err)
		}

		// Create the host-side directory
		if err := config.EnsureSharedDirs(projectDir, []api.SharedDir{newDir}); err != nil {
			return fmt.Errorf("failed to provision shared directory: %w", err)
		}

		if isJSONOutput() {
			return outputJSON(ActionResult{
				Status:  "success",
				Command: "shared-dir create",
				Message: fmt.Sprintf("Shared directory '%s' created.", name),
				Details: map[string]interface{}{
					"name":         name,
					"read_only":    sdReadOnly,
					"in_workspace": sdInWorkspace,
				},
			})
		}

		fmt.Printf("Shared directory '%s' created.\n", name)
		return nil
	},
}

var sharedDirRemoveCmd = &cobra.Command{
	Use:   "remove <name>",
	Short: "Remove a shared directory",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		name := args[0]

		projectDir, err := config.GetResolvedProjectDir(projectPath)
		if err != nil {
			return fmt.Errorf("failed to resolve project: %w", err)
		}

		vs, err := config.LoadSingleFileVersioned(projectDir)
		if err != nil {
			return fmt.Errorf("failed to load settings: %w", err)
		}

		found := false
		for _, d := range vs.SharedDirs {
			if d.Name == name {
				found = true
				break
			}
		}

		if !found {
			return fmt.Errorf("shared directory %q not found", name)
		}

		if !autoConfirm {
			fmt.Printf("Remove shared directory '%s' and all its contents? [y/N] ", name)
			var response string
			_, _ = fmt.Scanln(&response)
			if response != "y" && response != "Y" {
				fmt.Println("Cancelled.")
				return nil
			}
		}

		// Re-read under the settings lock (the prompt above is not held
		// under it) and remove the entry from the current file, so a
		// concurrent change is not lost.
		errGone := fmt.Errorf("shared directory %q not found", name)
		if err := config.LoadModifySaveVersionedSettings(projectDir, func(vs *config.VersionedSettings) error {
			kept := vs.SharedDirs[:0:0]
			for _, d := range vs.SharedDirs {
				if d.Name != name {
					kept = append(kept, d)
				}
			}
			if len(kept) == len(vs.SharedDirs) {
				return errGone
			}
			vs.SharedDirs = kept
			return nil
		}); err != nil {
			if errors.Is(err, errGone) {
				return err
			}
			return fmt.Errorf("failed to save settings: %w", err)
		}

		if err := config.RemoveSharedDir(projectDir, name); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to remove host directory: %v\n", err)
		}

		if isJSONOutput() {
			return outputJSON(ActionResult{
				Status:  "success",
				Command: "shared-dir remove",
				Message: fmt.Sprintf("Shared directory '%s' removed.", name),
			})
		}

		fmt.Printf("Shared directory '%s' removed.\n", name)
		return nil
	},
}

var sharedDirInfoCmd = &cobra.Command{
	Use:   "info <name>",
	Short: "Show details about a shared directory or mounted shared volume",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		name := args[0]

		parentCtx := cmd.Context()
		if parentCtx == nil {
			parentCtx = context.Background()
		}
		ctx, cancel := context.WithTimeout(parentCtx, 15*time.Second)
		defer cancel()

		items, err := resolveSharedDirItems(ctx, defaultSharedDirResolveEnv(cmd))
		if err != nil {
			return err
		}

		var target *sharedDirListItem
		for i := range items {
			if items[i].Name == name {
				target = &items[i]
				break
			}
		}
		if target == nil {
			return fmt.Errorf("shared directory %q not found", name)
		}

		jsonOut := isJSONOutput() || rootOptions(cmd).JSONOutput()
		return formatSharedDirInfo(cmd.OutOrStdout(), *target, jsonOut)
	},
}

func init() {
	rootCmd.AddCommand(sharedDirCmd)
	sharedDirCmd.AddCommand(sharedDirListCmd)
	sharedDirCmd.AddCommand(sharedDirCreateCmd)
	sharedDirCmd.AddCommand(sharedDirRemoveCmd)
	sharedDirCmd.AddCommand(sharedDirInfoCmd)

	sharedDirCreateCmd.Flags().Bool("read-only", false, "Mount as read-only for agents")
	sharedDirCreateCmd.Flags().Bool("in-workspace", false, "Mount inside the workspace tree instead of /scion-volumes")
}
