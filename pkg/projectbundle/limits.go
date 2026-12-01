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

package projectbundle

const (
	mib = 1 << 20
	kib = 1 << 10
)

// Limits bounds the size, file counts, and YAML complexity of a project
// template bundle during both Write and Read.
type Limits struct {
	MaxCompressedBytes int64
	MaxUnpackedBytes   int64
	MaxFiles           int
	MaxPathBytes       int

	MaxManifestBytes int64
	MaxYAMLNodes     int
	MaxYAMLDepth     int

	MaxTemplateFileBytes      int64
	MaxHarnessConfigFileBytes int64
	MaxSkillFileBytes         int64
	MaxHookFileBytes          int64
	MaxReadmeBytes            int64

	MaxTemplates      int
	MaxHarnessConfigs int
	MaxSkills         int
	MaxEnvVars        int
}

// HostedLimits returns the default limits for hosted Hubs.
func HostedLimits() Limits {
	return Limits{
		MaxCompressedBytes:        32 * mib,
		MaxUnpackedBytes:          128 * mib,
		MaxFiles:                  2000,
		MaxPathBytes:              1024,
		MaxManifestBytes:          1 * mib,
		MaxYAMLNodes:              50000,
		MaxYAMLDepth:              32,
		MaxTemplateFileBytes:      1 * mib,
		MaxHarnessConfigFileBytes: 1 * mib,
		MaxSkillFileBytes:         10 * mib,
		MaxHookFileBytes:          64 * kib,
		MaxReadmeBytes:            256 * kib,
		MaxTemplates:              500,
		MaxHarnessConfigs:         500,
		MaxSkills:                 200,
		MaxEnvVars:                1000,
	}
}

// WorkstationLimits returns the default limits for workstation Hubs and the CLI.
func WorkstationLimits() Limits {
	l := HostedLimits()
	l.MaxCompressedBytes = 128 * mib
	l.MaxUnpackedBytes = 512 * mib
	l.MaxFiles = 20000
	l.MaxPathBytes = 4096
	return l
}

func (l Limits) withDefaults() Limits {
	def := HostedLimits()
	if l.MaxCompressedBytes <= 0 {
		l.MaxCompressedBytes = def.MaxCompressedBytes
	}
	if l.MaxUnpackedBytes <= 0 {
		l.MaxUnpackedBytes = def.MaxUnpackedBytes
	}
	if l.MaxFiles <= 0 {
		l.MaxFiles = def.MaxFiles
	}
	if l.MaxPathBytes <= 0 {
		l.MaxPathBytes = def.MaxPathBytes
	}
	if l.MaxManifestBytes <= 0 {
		l.MaxManifestBytes = def.MaxManifestBytes
	}
	if l.MaxYAMLNodes <= 0 {
		l.MaxYAMLNodes = def.MaxYAMLNodes
	}
	if l.MaxYAMLDepth <= 0 {
		l.MaxYAMLDepth = def.MaxYAMLDepth
	}
	if l.MaxTemplateFileBytes <= 0 {
		l.MaxTemplateFileBytes = def.MaxTemplateFileBytes
	}
	if l.MaxHarnessConfigFileBytes <= 0 {
		l.MaxHarnessConfigFileBytes = def.MaxHarnessConfigFileBytes
	}
	if l.MaxSkillFileBytes <= 0 {
		l.MaxSkillFileBytes = def.MaxSkillFileBytes
	}
	if l.MaxHookFileBytes <= 0 {
		l.MaxHookFileBytes = def.MaxHookFileBytes
	}
	if l.MaxReadmeBytes <= 0 {
		l.MaxReadmeBytes = def.MaxReadmeBytes
	}
	if l.MaxTemplates <= 0 {
		l.MaxTemplates = def.MaxTemplates
	}
	if l.MaxHarnessConfigs <= 0 {
		l.MaxHarnessConfigs = def.MaxHarnessConfigs
	}
	if l.MaxSkills <= 0 {
		l.MaxSkills = def.MaxSkills
	}
	if l.MaxEnvVars <= 0 {
		l.MaxEnvVars = def.MaxEnvVars
	}
	return l
}

func (l Limits) maxPerFileBytes() int64 {
	m := l.MaxTemplateFileBytes
	if l.MaxHarnessConfigFileBytes > m {
		m = l.MaxHarnessConfigFileBytes
	}
	if l.MaxSkillFileBytes > m {
		m = l.MaxSkillFileBytes
	}
	if l.MaxHookFileBytes > m {
		m = l.MaxHookFileBytes
	}
	if l.MaxManifestBytes > m {
		m = l.MaxManifestBytes
	}
	if l.MaxReadmeBytes > m {
		m = l.MaxReadmeBytes
	}
	return m
}
