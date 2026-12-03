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

	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/spf13/cobra"
)

var bundleValidateJSON bool

var projectBundleValidateCmd = &cobra.Command{
	Use:   "validate <file|dir>",
	Short: "Validate a project template bundle archive or directory offline",
	Long: `Validate a project template bundle (.scion-project.tgz archive or unpacked
directory) completely offline without contacting a Hub.

Runs structural checks against the bundle:
  - Size, file count, path length, and per-kind file limits
  - Strict YAML decoding (no unknown fields, anchors, aliases, merge keys,
    custom tags, or multi-document streams)
  - Supported apiVersion and required manifest metadata
  - Integrity verification of every file (sha256, size, mode) against the
    manifest files index

Prints a manifest summary and canonical content digest on success.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runProjectBundleValidate(args[0], bundleValidateJSON || isJSONOutput(), cmd.OutOrStdout())
	},
}

func init() {
	projectBundleValidateCmd.Flags().BoolVar(&bundleValidateJSON, "json", false, "Output in JSON format")
}

type bundleValidateSummary struct {
	APIVersion          string   `json:"apiVersion"`
	Name                string   `json:"name"`
	DisplayName         string   `json:"displayName,omitempty"`
	Version             string   `json:"version,omitempty"`
	Description         string   `json:"description,omitempty"`
	License             string   `json:"license,omitempty"`
	Homepage            string   `json:"homepage,omitempty"`
	Tags                []string `json:"tags,omitempty"`
	TemplateCount       int      `json:"templateCount"`
	HarnessConfigCount  int      `json:"harnessConfigCount"`
	SkillCount          int      `json:"skillCount"`
	SkillInjectionCount int      `json:"skillInjectionCount"`
	EnvVarCount         int      `json:"envVarCount"`
	RequiredSecretCount int      `json:"requiredSecretCount"`
	SettingCount        int      `json:"settingCount"`
	HasPreStartHook     bool     `json:"hasPreStartHook"`
	HasReadme           bool     `json:"hasReadme"`
	FileCount           int      `json:"fileCount"`
}

type bundleValidateResult struct {
	Valid     bool                   `json:"valid"`
	Path      string                 `json:"path"`
	Source    string                 `json:"source,omitempty"` // "file" or "directory"
	Digest    string                 `json:"digest,omitempty"`
	Manifest  *bundleValidateSummary `json:"manifest,omitempty"`
	Error     string                 `json:"error,omitempty"`
	ErrorCode string                 `json:"errorCode,omitempty"`
	ErrorPath string                 `json:"errorPath,omitempty"`
}

func runProjectBundleValidate(target string, jsonOut bool, out io.Writer) error {
	if out == nil {
		out = os.Stdout
	}

	info, err := os.Stat(target)
	if err != nil {
		return emitBundleValidateError(out, target, "", jsonOut, fmt.Errorf("stat bundle path %s: %w", target, err))
	}

	var (
		source string
		bundle *projectbundle.Bundle
	)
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
	_, _ = fmt.Fprintf(out, "  Contents:    %d templates, %d harness configs, %d skills, %d skill injections, %d env vars, %d required secrets, %d settings",
		summary.TemplateCount, summary.HarnessConfigCount, summary.SkillCount,
		summary.SkillInjectionCount, summary.EnvVarCount, summary.RequiredSecretCount,
		summary.SettingCount)
	if summary.HasPreStartHook {
		_, _ = fmt.Fprint(out, ", pre-start hook")
	}
	_, _ = fmt.Fprintf(out, " (%d files)\n", summary.FileCount)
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
