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

// Contract: the hub Dockerfiles do not drift apart again.
//
//   - Dockerfile.hub was a byte-identical copy of the repo-root Dockerfile that
//     went stale once the root file gained stages. It is removed; build with
//     `-f Dockerfile` (the default target is the same image).
//   - scripts/cloudrun/Dockerfile (built by scripts/cloudrun/deploy.sh) uses
//     the same Node major and the same exact Go version as the root Dockerfile,
//     so the scripted Cloud Run path and the root build compile with the same
//     toolchain.
//   - Its final stage is named, so the default build target can be pinned with
//     --target.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const cloudRunDockerfile = "scripts/cloudrun/Dockerfile"

// imageNameTag splits a lower-cased FROM base such as "node:22-alpine" into
// its repository name and tag. A digest suffix is dropped.
func imageNameTag(base string) (name, tag string) {
	base, _, _ = strings.Cut(base, "@")
	i := strings.LastIndex(base, ":")
	if i < 0 || strings.Contains(base[i:], "/") {
		return base, ""
	}
	return base[:i], base[i+1:]
}

// stageImageVersion returns the version part of the tag (the tag up to the
// first "-", so "1.26.1-alpine" gives "1.26.1") of the first stage whose base
// image repository is image, or "" if no stage uses it.
func stageImageVersion(stages []dockerfileStage, image string) string {
	for _, st := range stages {
		name, tag := imageNameTag(st.base)
		if name == image || name == "docker.io/library/"+image {
			v, _, _ := strings.Cut(tag, "-")
			return v
		}
	}
	return ""
}

// majorOf returns the leading dotted component of a version ("22.1" -> "22").
func majorOf(v string) string {
	m, _, _ := strings.Cut(v, ".")
	return m
}

// checkCloudRunDockerfileContract returns the contract violations of the
// Cloud Run Dockerfile against the repo-root Dockerfile.
func checkCloudRunDockerfileContract(t *testing.T, root, cloudRun string) []string {
	t.Helper()
	rootStages := parseDockerfileStages(t, root)
	crStages := parseDockerfileStages(t, cloudRun)
	var errs []string

	rootNode, crNode := stageImageVersion(rootStages, "node"), stageImageVersion(crStages, "node")
	switch {
	case rootNode == "" || crNode == "":
		errs = append(errs, "both Dockerfiles must have a node:<version> frontend stage (root "+rootNode+", cloudrun "+crNode+")")
	case majorOf(rootNode) != majorOf(crNode):
		errs = append(errs, cloudRunDockerfile+" uses Node "+majorOf(crNode)+" but the repo-root Dockerfile uses Node "+majorOf(rootNode)+"; keep the majors equal")
	}

	rootGo, crGo := stageImageVersion(rootStages, "golang"), stageImageVersion(crStages, "golang")
	switch {
	case rootGo == "" || crGo == "":
		errs = append(errs, "both Dockerfiles must have a golang:<version> builder stage (root "+rootGo+", cloudrun "+crGo+")")
	case rootGo != crGo:
		errs = append(errs, cloudRunDockerfile+" uses golang:"+crGo+" but the repo-root Dockerfile uses golang:"+rootGo+"; pin the same exact Go version")
	}

	if len(crStages) > 0 {
		last := crStages[len(crStages)-1]
		if last.name == "" && findStage(crStages[:len(crStages)-1], last.base) == nil {
			errs = append(errs, cloudRunDockerfile+": the final stage must be named (FROM <image> AS <name>), or be FROM a named stage, so the default target can be pinned with --target")
		}
	}

	builder := findStage(crStages, "go-builder")
	if builder == nil {
		errs = append(errs, cloudRunDockerfile+": no stage named go-builder")
	} else {
		builderArgs := map[string]bool{}
		foundGoBuild := false
		for _, in := range builder.instrs {
			switch in.cmd {
			case "ARG":
				for _, k := range envOrArgKeys(in.args) {
					builderArgs[k] = true
				}
			case "RUN":
				norm := strings.Join(strings.Fields(in.args), " ")
				if !strings.Contains(norm, "go build") {
					continue
				}
				foundGoBuild = true
				for _, argName := range []string{"GIT_COMMIT", "VERSION", "BUILD_TIME"} {
					if !builderArgs[argName] {
						errs = append(errs, cloudRunDockerfile+": go-builder stage must declare ARG "+argName+" before `go build`")
					}
				}
				if !strings.Contains(norm, "-buildvcs=false") {
					errs = append(errs, cloudRunDockerfile+": go-builder stage `go build` must pass -buildvcs=false")
				}
				for _, sym := range []string{
					"-X github.com/GoogleCloudPlatform/scion/pkg/version.Version=${VERSION}",
					"-X github.com/GoogleCloudPlatform/scion/pkg/version.Commit=${GIT_COMMIT}",
					"-X github.com/GoogleCloudPlatform/scion/pkg/version.BuildTime=${BUILD_TIME}",
				} {
					if !strings.Contains(norm, sym) {
						errs = append(errs, cloudRunDockerfile+": go-builder stage `go build` must pass ldflags `"+sym+"`")
					}
				}
			}
		}
		if !foundGoBuild {
			errs = append(errs, cloudRunDockerfile+": go-builder stage must run `go build`")
		}
	}
	return errs
}

const cloudRunDeployScript = "scripts/cloudrun/deploy.sh"

// stripShellComment removes an unquoted `# ...` comment from a shell line.
// In POSIX shell, `#` starts a comment only at the start of a word (index 0 or
// preceded by whitespace) outside single and double quotes.
func stripShellComment(line string) string {
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' && !inSingle {
			escaped = true
			continue
		}
		if c == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if c == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if c == '#' && !inSingle && !inDouble && (i == 0 || line[i-1] == ' ' || line[i-1] == '\t') {
			return line[:i]
		}
	}
	return line
}

// hasShellLineContinuation reports whether an uncommented, CR-stripped shell
// line ends with an unescaped backslash line continuation.
func hasShellLineContinuation(line string) bool {
	bs := 0
	for i := len(line) - 1; i >= 0 && line[i] == '\\'; i-- {
		bs++
	}
	return bs%2 == 1
}

// shellLogicalCommands splits a shell script into whitespace-normalized logical
// commands with comments stripped and backslash line continuations joined.
func shellLogicalCommands(content string) []string {
	var cmds []string
	var cur strings.Builder
	for _, raw := range strings.Split(content, "\n") {
		uncommented := strings.TrimSuffix(stripShellComment(raw), "\r")
		isContinuation := hasShellLineContinuation(uncommented)
		trimmed := strings.TrimSpace(uncommented)
		if trimmed == "" {
			if cur.Len() > 0 {
				cmds = append(cmds, strings.Join(strings.Fields(cur.String()), " "))
				cur.Reset()
			}
			continue
		}
		if isContinuation {
			cur.WriteString(strings.TrimSuffix(trimmed, "\\"))
			cur.WriteString(" ")
			continue
		}
		cur.WriteString(trimmed)
		cmds = append(cmds, strings.Join(strings.Fields(cur.String()), " "))
		cur.Reset()
	}
	if cur.Len() > 0 {
		cmds = append(cmds, strings.Join(strings.Fields(cur.String()), " "))
	}
	return cmds
}

// checkCloudRunDeployScriptContract verifies that scripts/cloudrun/deploy.sh
// passes GIT_COMMIT, VERSION, and BUILD_TIME build args on the
// `docker build ... -f "${SCRIPT_DIR}/Dockerfile"` invocation so binaries built
// by the Cloud Run deploy script carry version info.
func checkCloudRunDeployScriptContract(content string) []string {
	var buildCmd string
	for _, cmd := range shellLogicalCommands(content) {
		isDockerBuild := strings.HasPrefix(cmd, "docker build ") || strings.HasPrefix(cmd, "docker buildx build ")
		if !isDockerBuild {
			continue
		}
		if strings.Contains(cmd, `-f "${SCRIPT_DIR}/Dockerfile"`) ||
			strings.Contains(cmd, `-f="${SCRIPT_DIR}/Dockerfile"`) ||
			strings.Contains(cmd, `--file "${SCRIPT_DIR}/Dockerfile"`) ||
			strings.Contains(cmd, `--file="${SCRIPT_DIR}/Dockerfile"`) {
			buildCmd = cmd
			break
		}
	}
	if buildCmd == "" {
		return []string{cloudRunDeployScript + `: no docker build -f "${SCRIPT_DIR}/Dockerfile" invocation found`}
	}
	var errs []string
	for _, want := range []string{
		`--build-arg "GIT_COMMIT=${GIT_COMMIT}"`,
		`--build-arg "VERSION=${VERSION}"`,
		`--build-arg "BUILD_TIME=${BUILD_TIME}"`,
	} {
		if !strings.Contains(buildCmd, want) {
			errs = append(errs, cloudRunDeployScript+": docker build must pass "+want)
		}
	}
	return errs
}

func TestHubDockerfileDuplicateRemoved(t *testing.T) {
	_, err := os.Stat(filepath.Join("..", "Dockerfile.hub"))
	if err == nil {
		t.Error("Dockerfile.hub must not exist: it duplicated the repo-root Dockerfile and went stale; build with -f Dockerfile")
	} else if !os.IsNotExist(err) {
		t.Fatalf("stat Dockerfile.hub: %v", err)
	}
}

func TestCloudRunDockerfileTracksRootToolchain(t *testing.T) {
	for _, e := range checkCloudRunDockerfileContract(t, readRepoFile(t, "Dockerfile"), readRepoFile(t, cloudRunDockerfile)) {
		t.Error(e)
	}
}

func TestCloudRunDeployScriptStampsVersion(t *testing.T) {
	for _, e := range checkCloudRunDeployScriptContract(readRepoFile(t, cloudRunDeployScript)) {
		t.Error(e)
	}
}

func TestSubstrateReadmePassesVersionBuildArgs(t *testing.T) {
	readme := readRepoFile(t, "deploy/substrate/README.md")
	_, rest, ok := strings.Cut(readme, "## Building the broker image")
	if !ok {
		t.Fatal("deploy/substrate/README.md: section `## Building the broker image` not found")
	}
	section, _, _ := strings.Cut(rest, "\n## ")
	for _, want := range []string{
		"--build-arg GIT_COMMIT=",
		"--build-arg VERSION=",
	} {
		if !strings.Contains(section, want) {
			t.Errorf("deploy/substrate/README.md (## Building the broker image): must include %q", want)
		}
	}
}

func TestCloudRunDockerfileContractDetectsViolations(t *testing.T) {
	root := readRepoFile(t, "Dockerfile")
	cr := readRepoFile(t, cloudRunDockerfile)
	mutations := []struct{ name, src, want string }{
		{"older node major", mustReplace(t, cr, "FROM node:22-slim", "FROM node:20-slim"), "uses Node 20"},
		{"floating go minor", mustReplace(t, cr, "FROM golang:1.26.11 ", "FROM golang:1.26 "), "uses golang:1.26 "},
		{"older go", mustReplace(t, cr, "FROM golang:1.26.11 ", "FROM golang:1.25 "), "uses golang:1.25 "},
		{"unnamed final stage", mustReplace(t, cr, "FROM debian:bookworm-slim AS runtime", "FROM debian:bookworm-slim"), "final stage must be named"},
		{"no node stage", mustReplace(t, cr, "FROM node:22-slim", "FROM debian:bookworm-slim"), "node:<version> frontend stage"},
		{"missing ARG GIT_COMMIT", mustReplace(t, cr, "ARG GIT_COMMIT=\"\"\n", ""), "must declare ARG GIT_COMMIT"},
		{"missing ARG VERSION", mustReplace(t, cr, "ARG VERSION=\"\"\n", ""), "must declare ARG VERSION"},
		{"missing ARG BUILD_TIME", mustReplace(t, cr, "ARG BUILD_TIME=\"\"\n", ""), "must declare ARG BUILD_TIME"},
		{"missing Commit ldflag", mustReplace(t, cr, "pkg/version.Commit=${GIT_COMMIT}", "pkg/version.GitCommit=${GIT_COMMIT}"), "pkg/version.Commit=${GIT_COMMIT}"},
		{"missing Version ldflag", mustReplace(t, cr, "pkg/version.Version=${VERSION}", "pkg/version.Ver=${VERSION}"), "pkg/version.Version=${VERSION}"},
		{"missing BuildTime ldflag", mustReplace(t, cr, "pkg/version.BuildTime=${BUILD_TIME}", "pkg/version.Time=${BUILD_TIME}"), "pkg/version.BuildTime=${BUILD_TIME}"},
	}
	for _, m := range mutations {
		expectViolation(t, m.name, checkCloudRunDockerfileContract(t, root, m.src), m.want)
	}

	deploy := readRepoFile(t, cloudRunDeployScript)
	deployWithoutCommit := mustReplace(t, deploy, "    --build-arg \"GIT_COMMIT=${GIT_COMMIT}\" \\\n", "")
	expectViolation(t, "deploy missing GIT_COMMIT build-arg",
		checkCloudRunDeployScriptContract(deployWithoutCommit),
		"GIT_COMMIT")
	expectViolation(t, "deploy missing VERSION build-arg",
		checkCloudRunDeployScriptContract(mustReplace(t, deploy, "    --build-arg \"VERSION=${VERSION}\" \\\n", "")),
		"VERSION")
	expectViolation(t, "deploy missing BUILD_TIME build-arg",
		checkCloudRunDeployScriptContract(mustReplace(t, deploy, "    --build-arg \"BUILD_TIME=${BUILD_TIME}\" \\\n", "")),
		"BUILD_TIME")
	expectViolation(t, "deploy GIT_COMMIT build-arg only in comment",
		checkCloudRunDeployScriptContract("# --build-arg \"GIT_COMMIT=${GIT_COMMIT}\"\n"+deployWithoutCommit),
		"GIT_COMMIT")
	expectViolation(t, "deploy GIT_COMMIT build-arg on different command",
		checkCloudRunDeployScriptContract(deployWithoutCommit+"\necho --build-arg \"GIT_COMMIT=${GIT_COMMIT}\"\n"),
		"GIT_COMMIT")
	expectViolation(t, "deploy missing docker build invocation",
		checkCloudRunDeployScriptContract(mustReplace(t, deploy, `-f "${SCRIPT_DIR}/Dockerfile"`, `-f "${SCRIPT_DIR}/Other"`)),
		`no docker build -f "${SCRIPT_DIR}/Dockerfile" invocation found`)

	valid := map[string]string{
		"trailing FROM of a named stage": cr + "\nFROM runtime\n",
		"node with a minor version":      mustReplace(t, cr, "FROM node:22-slim", "FROM node:22.11-slim"),
	}
	for name, src := range valid {
		if errs := checkCloudRunDockerfileContract(t, root, src); len(errs) != 0 {
			t.Errorf("%s: valid Dockerfile reported violations: %q", name, errs)
		}
	}
}

func TestShellLogicalCommandsLineContinuations(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want []string
	}{
		{
			name: "LF line continuation",
			src:  "docker build \\\n  --build-arg A=1\n",
			want: []string{"docker build --build-arg A=1"},
		},
		{
			name: "CRLF line continuation",
			src:  "docker build \\\r\n  --build-arg A=1\r\n",
			want: []string{"docker build --build-arg A=1"},
		},
		{
			name: "trailing space after backslash is not a continuation",
			src:  "docker build \\ \n  --build-arg A=1\n",
			want: []string{`docker build \`, "--build-arg A=1"},
		},
		{
			name: "trailing tab after backslash is not a continuation",
			src:  "docker build \\\t\n  --build-arg A=1\n",
			want: []string{`docker build \`, "--build-arg A=1"},
		},
		{
			name: "comment after backslash is not a continuation",
			src:  "docker build \\ # keep going\n  --build-arg A=1\n",
			want: []string{`docker build \`, "--build-arg A=1"},
		},
		{
			name: "escaped backslash at end of line is not a continuation",
			src:  "echo foo\\\\\n  bar\n",
			want: []string{`echo foo\\`, "bar"},
		},
		{
			name: "odd backslashes at end of line is a continuation",
			src:  "echo foo\\\\\\\n  bar\n",
			want: []string{`echo foo\\ bar`},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := shellLogicalCommands(tc.src)
			if len(got) != len(tc.want) {
				t.Fatalf("shellLogicalCommands(%q) = %q, want %q", tc.src, got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Errorf("cmd[%d] = %q, want %q", i, got[i], tc.want[i])
				}
			}
		})
	}
}
