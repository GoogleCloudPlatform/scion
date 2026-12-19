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
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/spf13/cobra"
)

var validateBundleSource bool

var projectBundleValidateCmd = &cobra.Command{
	Use:   "validate <file|dir>",
	Short: "Validate a project template bundle archive or directory offline",
	Long: `Validate a project template bundle (.scion-project.tgz archive or unpacked
directory) or a source-mode Scion Application directory (--source) completely
offline without contacting a Hub.

Runs structural checks against the bundle:
  - Size, file count, path length, and per-kind file limits
  - Strict YAML decoding (no unknown fields, anchors, aliases, merge keys,
    custom tags, or multi-document streams)
  - Supported apiVersion and required manifest metadata
  - Integrity verification of every file (sha256, size, mode) against the
    manifest files index (archive/directory mode)
  - Source-mode tree safety (no symlinks or hardlinks), control-plane vs
    data-plane indexing, skill version resolution, and hosted + default
    data-plane limits (--source mode)

Prints a manifest summary and canonical content digest on success.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runProjectBundleValidateWithOptions(args[0], projectBundleValidateOptions{
			Source:  validateBundleSource,
			JSONOut: isJSONOutput(),
			Out:     cmd.OutOrStdout(),
		})
	},
}

func init() {
	projectBundleValidateCmd.Flags().BoolVar(&validateBundleSource, "source", false, "Validate a source-mode Scion Application directory instead of a bundle archive")
}

type projectBundleValidateOptions struct {
	Source  bool
	JSONOut bool
	Out     io.Writer
}

type bundleValidateAppSummary struct {
	MountName   string   `json:"mountName"`
	PathEnabled bool     `json:"pathEnabled"`
	Platforms   []string `json:"platforms,omitempty"`
}

type bundleValidateSummary struct {
	APIVersion            string                    `json:"apiVersion"`
	Name                  string                    `json:"name"`
	DisplayName           string                    `json:"displayName,omitempty"`
	Version               string                    `json:"version,omitempty"`
	Description           string                    `json:"description,omitempty"`
	License               string                    `json:"license,omitempty"`
	Homepage              string                    `json:"homepage,omitempty"`
	Tags                  []string                  `json:"tags,omitempty"`
	TemplateCount         int                       `json:"templateCount"`
	HarnessConfigCount    int                       `json:"harnessConfigCount"`
	SkillCount            int                       `json:"skillCount"`
	SkillInjectionCount   int                       `json:"skillInjectionCount"`
	EnvVarCount           int                       `json:"envVarCount"`
	RequiredSecretCount   int                       `json:"requiredSecretCount"`
	SettingCount          int                       `json:"settingCount"`
	HasPreStartHook       bool                      `json:"hasPreStartHook"`
	HasReadme             bool                      `json:"hasReadme"`
	FileCount             int                       `json:"fileCount"`
	ControlPlaneFileCount *int                      `json:"controlPlaneFileCount,omitempty"`
	DataPlaneFileCount    *int                      `json:"dataPlaneFileCount,omitempty"`
	Application           *bundleValidateAppSummary `json:"application,omitempty"`
}

type bundleValidateResult struct {
	Valid     bool                   `json:"valid"`
	Path      string                 `json:"path"`
	Source    string                 `json:"source,omitempty"` // "file", "directory", or "source-directory"
	Digest    string                 `json:"digest,omitempty"`
	Manifest  *bundleValidateSummary `json:"manifest,omitempty"`
	Error     string                 `json:"error,omitempty"`
	ErrorCode string                 `json:"errorCode,omitempty"`
	ErrorPath string                 `json:"errorPath,omitempty"`
}

func runProjectBundleValidate(target string, jsonOut bool, out io.Writer) error {
	return runProjectBundleValidateWithOptions(target, projectBundleValidateOptions{
		JSONOut: jsonOut,
		Out:     out,
	})
}

func runProjectBundleValidateWithOptions(target string, opts projectBundleValidateOptions) error {
	out := opts.Out
	if out == nil {
		out = os.Stdout
	}
	jsonOut := opts.JSONOut

	info, err := os.Stat(target)
	if err != nil {
		return emitBundleValidateError(out, target, "", jsonOut, fmt.Errorf("stat bundle path %s: %w", target, err))
	}

	var (
		source   string
		bundle   *projectbundle.Bundle
		idx      projectbundle.Index
		hasIndex bool
	)
	if opts.Source {
		source = "source-directory"
		if !info.IsDir() {
			return emitBundleValidateError(out, target, source, jsonOut, &projectbundle.Error{
				Code:    projectbundle.ErrCodeInvalidBundle,
				Path:    target,
				Message: "--source requires a directory path",
			})
		}
		bundle, idx, err = projectbundle.ReadSourceDir(target, projectbundle.SourceLimits{
			Limits: projectbundle.HostedLimits(),
		})
		hasIndex = true
	} else {
		limits := projectbundle.WorkstationLimits()
		if info.IsDir() {
			source = "directory"
			bundle, err = projectbundle.ReadDir(target, limits)
		} else {
			source = "file"
			f, openErr := os.Open(target)
			if openErr != nil {
				return emitBundleValidateError(out, target, source, jsonOut, fmt.Errorf("open bundle file %s: %w", target, openErr))
			}
			bundle, err = projectbundle.Read(f, limits)
			_ = f.Close()
		}
	}
	if err != nil {
		return emitBundleValidateError(out, target, source, jsonOut, err)
	}
	defer func() { _ = bundle.Close() }()

	m := bundle.Manifest
	summary := &bundleValidateSummary{
		APIVersion:          m.APIVersion,
		Name:                m.Metadata.Name,
		DisplayName:         m.Metadata.DisplayName,
		Version:             m.Metadata.Version,
		Description:         m.Metadata.Description,
		License:             m.Metadata.License,
		Homepage:            m.Metadata.Homepage,
		Tags:                m.Metadata.Tags,
		TemplateCount:       len(m.Templates),
		HarnessConfigCount:  len(m.HarnessConfigs),
		SkillCount:          len(m.Skills),
		SkillInjectionCount: len(m.SkillInjections),
		EnvVarCount:         len(m.EnvVars),
		RequiredSecretCount: len(m.RequiredSecrets),
		SettingCount:        len(m.Settings),
		HasPreStartHook:     m.PreStartHook != nil,
		HasReadme:           bundle.Readme != "",
		FileCount:           len(m.Files),
	}
	if hasIndex {
		cpCount := len(idx.ControlPlane)
		dpCount := len(idx.DataPlane)
		summary.ControlPlaneFileCount = &cpCount
		summary.DataPlaneFileCount = &dpCount
	}
	if m.Application != nil {
		summary.Application = &bundleValidateAppSummary{
			MountName:   m.Application.EffectiveMountName(m.Metadata.Name),
			PathEnabled: m.Application.PathEnabled(),
			Platforms:   m.Application.Platforms,
		}
	}

	if jsonOut {
		return writeJSONTo(out, bundleValidateResult{
			Valid:    true,
			Path:     target,
			Source:   source,
			Digest:   bundle.Digest,
			Manifest: summary,
		})
	}

	_, _ = fmt.Fprintf(out, "Valid project template bundle (%s)\n", source)
	_, _ = fmt.Fprintf(out, "  API Version: %s\n", safeLine(summary.APIVersion))
	nameLine := safeLine(summary.Name)
	if summary.DisplayName != "" && summary.DisplayName != summary.Name {
		nameLine += fmt.Sprintf(" (%s)", safeLine(summary.DisplayName))
	}
	if summary.Version != "" {
		nameLine += " v" + safeLine(summary.Version)
	}
	_, _ = fmt.Fprintf(out, "  Bundle:      %s\n", nameLine)
	if summary.Description != "" {
		_, _ = fmt.Fprintf(out, "  Description: %s\n", safeLine(summary.Description))
	}
	_, _ = fmt.Fprintf(out, "  Digest:      %s\n", bundle.Digest)
	if summary.Application != nil {
		pathState := "disabled"
		if summary.Application.PathEnabled {
			pathState = "enabled"
		}
		appLine := fmt.Sprintf("mount /scion-volumes/%s, PATH %s", safeLine(summary.Application.MountName), pathState)
		if len(summary.Application.Platforms) > 0 {
			safePlats := make([]string, len(summary.Application.Platforms))
			for i, p := range summary.Application.Platforms {
				safePlats[i] = safeLine(p)
			}
			appLine += fmt.Sprintf(", platforms: %s", strings.Join(safePlats, ", "))
		}
		_, _ = fmt.Fprintf(out, "  Application: %s\n", appLine)
	}
	_, _ = fmt.Fprintf(out, "  Contents:    %d templates, %d harness configs, %d skills, %d skill injections, %d env vars, %d required secrets, %d settings",
		summary.TemplateCount, summary.HarnessConfigCount, summary.SkillCount,
		summary.SkillInjectionCount, summary.EnvVarCount, summary.RequiredSecretCount,
		summary.SettingCount)
	if summary.HasPreStartHook {
		_, _ = fmt.Fprint(out, ", pre-start hook")
	}
	if summary.ControlPlaneFileCount != nil && summary.DataPlaneFileCount != nil {
		_, _ = fmt.Fprintf(out, " (%d files: %d control-plane, %d data-plane)\n",
			summary.FileCount, *summary.ControlPlaneFileCount, *summary.DataPlaneFileCount)
	} else {
		_, _ = fmt.Fprintf(out, " (%d files)\n", summary.FileCount)
	}
	return nil
}

type sanitizedError struct {
	err error
}

func (e *sanitizedError) Error() string {
	return safeLine(e.err.Error())
}

func (e *sanitizedError) Unwrap() error {
	return e.err
}

func emitBundleValidateError(out io.Writer, target, source string, jsonOut bool, err error) error {
	if !jsonOut {
		return &sanitizedError{err: err}
	}
	res := bundleValidateResult{
		Valid:  false,
		Path:   target,
		Source: source,
		Error:  err.Error(),
	}
	var bErr *projectbundle.Error
	if errors.As(err, &bErr) {
		res.ErrorCode = bErr.Code
		res.ErrorPath = bErr.Path
	}
	if writeErr := writeJSONTo(out, res); writeErr != nil {
		return writeErr
	}
	return &jsonReportedError{msg: err.Error()}
}
