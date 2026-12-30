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

package dockermgmt

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
)

const (
	defaultSocketPath = "/var/run/docker.sock"
	defaultBaseURL    = "http://docker"
	defaultAPIVersion = "v1.45"
	maxResponseBytes  = 4 << 20 // 4 MiB bound on Engine API responses
)

// apiError represents a non-2xx Docker Engine HTTP API response.
type apiError struct {
	StatusCode int
	Message    string
}

func (e *apiError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("docker api status %d: %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("docker api status %d", e.StatusCode)
}

func isStatus(err error, code int) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.StatusCode == code
}

// engineClient talks strictly to the Docker Engine HTTP API over a Unix domain
// socket (or an injected *http.Client for deterministic unit tests).
type engineClient struct {
	httpClient *http.Client
	baseURL    string
	apiVersion string
}

func newEngineClient(socketPath, baseURL, apiVersion string, custom *http.Client) *engineClient {
	if socketPath == "" {
		socketPath = defaultSocketPath
	}
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	baseURL = strings.TrimRight(baseURL, "/")
	if apiVersion == "" {
		apiVersion = defaultAPIVersion
	}
	apiVersion = strings.Trim(apiVersion, "/")

	hc := custom
	if hc == nil {
		dialer := &net.Dialer{}
		tr := &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, "unix", socketPath)
			},
		}
		hc = &http.Client{Transport: tr}
	}
	return &engineClient{
		httpClient: hc,
		baseURL:    baseURL,
		apiVersion: apiVersion,
	}
}

func (c *engineClient) endpoint(path string, query url.Values) string {
	u := c.baseURL + "/" + c.apiVersion + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	return u
}

func (c *engineClient) doJSON(ctx context.Context, method, path string, query url.Values, reqBody any, respOut any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("marshal docker request: %w", err)
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.endpoint(path, query), bodyReader)
	if err != nil {
		return fmt.Errorf("build docker request: %w", err)
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return fmt.Errorf("read docker response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return parseAPIError(resp.StatusCode, data)
	}
	if respOut != nil && len(data) > 0 {
		if err := json.Unmarshal(data, respOut); err != nil {
			return fmt.Errorf("decode docker response: %w", err)
		}
	}
	return nil
}

func (c *engineClient) doRaw(ctx context.Context, method, path string, query url.Values, reqBody any) ([]byte, error) {
	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return nil, fmt.Errorf("marshal docker request: %w", err)
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.endpoint(path, query), bodyReader)
	if err != nil {
		return nil, fmt.Errorf("build docker request: %w", err)
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("read docker response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, parseAPIError(resp.StatusCode, data)
	}
	return data, nil
}

func parseAPIError(status int, body []byte) error {
	var payload struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &payload); err == nil && payload.Message != "" {
		return &apiError{StatusCode: status, Message: payload.Message}
	}
	msg := strings.TrimSpace(string(body))
	if len(msg) > 256 {
		msg = msg[:256]
	}
	return &apiError{StatusCode: status, Message: msg}
}

// Docker Engine API wire types (subset used by dockermgmt).

type containerSummary struct {
	ID      string            `json:"Id"`
	Names   []string          `json:"Names"`
	Image   string            `json:"Image"`
	ImageID string            `json:"ImageID"`
	State   string            `json:"State"`
	Labels  map[string]string `json:"Labels"`
}

type containerInspect struct {
	ID    string `json:"Id"`
	Image string `json:"Image"`
	Name  string `json:"Name"`
	State struct {
		Status  string `json:"Status"`
		Running bool   `json:"Running"`
	} `json:"State"`
	Config struct {
		Image  string            `json:"Image"`
		User   string            `json:"User"`
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
}

type containerCreateRequest struct {
	Image      string              `json:"Image"`
	User       string              `json:"User"`
	Env        []string            `json:"Env,omitempty"`
	Cmd        []string            `json:"Cmd,omitempty"`
	Labels     map[string]string   `json:"Labels"`
	HostConfig containerHostConfig `json:"HostConfig"`
}

type containerHostConfig struct {
	NetworkMode string   `json:"NetworkMode"`
	CapDrop     []string `json:"CapDrop"`
	SecurityOpt []string `json:"SecurityOpt"`
	GroupAdd    []string `json:"GroupAdd,omitempty"`
	Privileged  bool     `json:"Privileged"`
}

type containerCreateResponse struct {
	ID string `json:"Id"`
}

type execCreateRequest struct {
	User         string   `json:"User"`
	AttachStdin  bool     `json:"AttachStdin"`
	AttachStdout bool     `json:"AttachStdout"`
	AttachStderr bool     `json:"AttachStderr"`
	Tty          bool     `json:"Tty"`
	Env          []string `json:"Env,omitempty"`
	Cmd          []string `json:"Cmd"`
}

type execCreateResponse struct {
	ID string `json:"Id"`
}

type execStartRequest struct {
	Detach bool `json:"Detach"`
	Tty    bool `json:"Tty"`
}

type execInspectResponse struct {
	ID       string `json:"ID"`
	Running  bool   `json:"Running"`
	ExitCode int    `json:"ExitCode"`
}

func (c *engineClient) listContainersByLabels(ctx context.Context, labels []string) ([]containerSummary, error) {
	filters, err := json.Marshal(map[string][]string{"label": labels})
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("all", "true")
	q.Set("filters", string(filters))
	var out []containerSummary
	if err := c.doJSON(ctx, http.MethodGet, "/containers/json", q, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *engineClient) inspectContainer(ctx context.Context, idOrName string) (*containerInspect, error) {
	var out containerInspect
	if err := c.doJSON(ctx, http.MethodGet, "/containers/"+url.PathEscape(idOrName)+"/json", nil, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *engineClient) createContainer(ctx context.Context, name string, req containerCreateRequest) (string, error) {
	q := url.Values{}
	if name != "" {
		q.Set("name", name)
	}
	var out containerCreateResponse
	if err := c.doJSON(ctx, http.MethodPost, "/containers/create", q, req, &out); err != nil {
		return "", err
	}
	return out.ID, nil
}

func (c *engineClient) startContainer(ctx context.Context, id string) error {
	return c.doJSON(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/start", nil, nil, nil)
}

func (c *engineClient) removeContainerForce(ctx context.Context, id string) error {
	q := url.Values{}
	q.Set("force", "true")
	q.Set("v", "true")
	return c.doJSON(ctx, http.MethodDelete, "/containers/"+url.PathEscape(id), q, nil, nil)
}

func (c *engineClient) createExec(ctx context.Context, containerID string, req execCreateRequest) (string, error) {
	var out execCreateResponse
	if err := c.doJSON(ctx, http.MethodPost, "/containers/"+url.PathEscape(containerID)+"/exec", nil, req, &out); err != nil {
		return "", err
	}
	return out.ID, nil
}

func (c *engineClient) startExecDetached(ctx context.Context, execID string) error {
	return c.doJSON(ctx, http.MethodPost, "/exec/"+url.PathEscape(execID)+"/start", nil, execStartRequest{Detach: true, Tty: false}, nil)
}

func (c *engineClient) runExecAttached(ctx context.Context, containerID string, req execCreateRequest) (stdout []byte, stderr []byte, exitCode int, err error) {
	req.AttachStdin = false
	req.AttachStdout = true
	req.AttachStderr = true
	req.Tty = false

	execID, err := c.createExec(ctx, containerID, req)
	if err != nil {
		return nil, nil, -1, err
	}
	raw, err := c.doRaw(ctx, http.MethodPost, "/exec/"+url.PathEscape(execID)+"/start", nil, execStartRequest{Detach: false, Tty: false})
	if err != nil {
		return nil, nil, -1, err
	}
	stdout, stderr, err = demuxDockerStream(raw)
	if err != nil {
		return nil, nil, -1, err
	}
	var insp execInspectResponse
	if err := c.doJSON(ctx, http.MethodGet, "/exec/"+url.PathEscape(execID)+"/json", nil, nil, &insp); err != nil {
		return stdout, stderr, -1, err
	}
	return stdout, stderr, insp.ExitCode, nil
}

// demuxDockerStream splits Docker's non-TTY multiplexed stream (8-byte header:
// [stream_type, 0, 0, 0, size_be32]) into stdout and stderr buffers.
func demuxDockerStream(raw []byte) (stdout []byte, stderr []byte, err error) {
	var outBuf, errBuf bytes.Buffer
	pos := 0
	for pos < len(raw) {
		if len(raw)-pos < 8 {
			return nil, nil, fmt.Errorf("truncated docker stream header (%d bytes remaining)", len(raw)-pos)
		}
		streamType := raw[pos]
		if raw[pos+1] != 0 || raw[pos+2] != 0 || raw[pos+3] != 0 {
			return nil, nil, fmt.Errorf("invalid docker stream header padding at offset %d", pos)
		}
		frameLen := int(binary.BigEndian.Uint32(raw[pos+4 : pos+8]))
		pos += 8
		if frameLen < 0 || len(raw)-pos < frameLen {
			return nil, nil, fmt.Errorf("truncated docker stream frame at offset %d (need %d, have %d)", pos, frameLen, len(raw)-pos)
		}
		payload := raw[pos : pos+frameLen]
		pos += frameLen
		switch streamType {
		case 1:
			outBuf.Write(payload)
		case 2:
			errBuf.Write(payload)
		}
	}
	return outBuf.Bytes(), errBuf.Bytes(), nil
}
