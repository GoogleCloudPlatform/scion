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

//go:build s1b_docker && !no_sqlite

package desktops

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
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/desktop/dockermgmt"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/usagereservation"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	// s1bDockerAPIVersion pins the controlled Slice 1b test suite to Docker
	// Engine API v1.41 (without altering dockermgmt's production default).
	s1bDockerAPIVersion   = "v1.41"
	rawDockerMaxBodyBytes = 4 << 20
)

var (
	validFullContainerIDPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	validS1BRunIDPattern        = regexp.MustCompile(`^s1b-[A-Za-z0-9][A-Za-z0-9._-]{7,59}$`)
	unsafeRunNameChars          = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
	validDockerAPIVerNumPattern = regexp.MustCompile(`^[0-9]{1,3}\.[0-9]{1,3}$`)
	errRawDockerBodyTooLarge    = errors.New("docker response exceeded maximum allowed size")
	errRawDockerDisallowedRedir = errors.New("docker endpoint returned disallowed redirect")
)

// newS1BDockerMgmtConfig is the shared dockermgmt.Config factory used by both
// the Slice 1b acceptance suite and the offline v1.41 wire-contract suite.
func newS1BDockerMgmtConfig(runID, imageID, socketPath string, onCreated func(string), opts ...func(*dockermgmt.Config)) dockermgmt.Config {
	cfg := dockermgmt.Config{
		RunID:              runID,
		ImageID:            imageID,
		SocketPath:         socketPath,
		APIVersion:         s1bDockerAPIVersion,
		OnContainerCreated: onCreated,
	}
	for _, fn := range opts {
		fn(&cfg)
	}
	return cfg
}

// sanitizedTransportErrorCategory maps HTTP/transport errors to a fixed
// bounded category so helper errors never interpolate raw daemon bodies,
// headers, argv, or transport text.
func sanitizedTransportErrorCategory(err error) string {
	switch {
	case errors.Is(err, errRawDockerBodyTooLarge):
		return "response_too_large"
	case errors.Is(err, errRawDockerDisallowedRedir):
		return "disallowed_redirect"
	case errors.Is(err, context.Canceled):
		return "context_canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "context_deadline_exceeded"
	default:
		return "transport_error"
	}
}

// runContainerNamePrefix derives the exact detection prefix emitted by
// dockermgmt.ContainerName(runID, ...): "scion-desktop-<sanitized_24_seg>-".
// Used strictly to veto occupied namespaces or residual containers — never
// to establish cleanup authority or delete by prefix.
func runContainerNamePrefix(runID string) string {
	cleaned := unsafeRunNameChars.ReplaceAllString(runID, "-")
	cleaned = strings.Trim(cleaned, ".-_")
	if cleaned == "" {
		cleaned = "x"
	}
	if len(cleaned) > 24 {
		cleaned = cleaned[:24]
		cleaned = strings.TrimRight(cleaned, ".-_")
		if cleaned == "" {
			cleaned = "x"
		}
	}
	return "scion-desktop-" + cleaned + "-"
}

// ownedIDLedger records ONLY full 64-hex container IDs returned by HTTP 201
// creation receipts from this run (never observed conflict IDs).
type ownedIDLedger struct {
	mu       sync.Mutex
	ids      map[string]struct{}
	filePath string
}

func newOwnedIDLedger(filePath string) *ownedIDLedger {
	return &ownedIDLedger{
		ids:      make(map[string]struct{}),
		filePath: strings.TrimSpace(filePath),
	}
}

func (l *ownedIDLedger) recordReceipt(id string) error {
	if !validFullContainerIDPattern.MatchString(id) {
		return fmt.Errorf("refusing to record non-64-hex container ID %q", id)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, exists := l.ids[id]; exists {
		return nil
	}
	l.ids[id] = struct{}{}
	if l.filePath != "" {
		f, err := os.OpenFile(l.filePath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return fmt.Errorf("open S1B_OWNED_IDS_FILE: %w", err)
		}
		_, werr := fmt.Fprintln(f, id)
		cerr := f.Close()
		if werr != nil {
			return fmt.Errorf("write S1B_OWNED_IDS_FILE: %w", werr)
		}
		if cerr != nil {
			return fmt.Errorf("close S1B_OWNED_IDS_FILE: %w", cerr)
		}
	}
	return nil
}

func (l *ownedIDLedger) has(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, ok := l.ids[id]
	return ok
}

func (l *ownedIDLedger) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, 0, len(l.ids))
	for id := range l.ids {
		out = append(out, id)
	}
	return out
}

// rawDockerHelper talks strictly to the local Docker Engine Unix socket over
// net/http (zero subprocess execution) for test-only daemon inspection,
// negative controls, A->B replacement fixtures, and verified fixture cleanup.
type rawDockerHelper struct {
	hc         *http.Client
	socketPath string
	apiVersion string
	ledger     *ownedIDLedger
}

func newRawDockerHelper(socketPath string, ledger *ownedIDLedger) *rawDockerHelper {
	if socketPath == "" {
		socketPath = "/var/run/docker.sock"
	}
	dialer := &net.Dialer{}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socketPath)
		},
	}
	return &rawDockerHelper{
		hc: &http.Client{
			Transport: tr,
			Timeout:   20 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		socketPath: socketPath,
		apiVersion: s1bDockerAPIVersion,
		ledger:     ledger,
	}
}

func (d *rawDockerHelper) doURL(ctx context.Context, method, fullURL string, body any) (int, []byte, error) {
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		r = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, fullURL, r)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := d.hc.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return resp.StatusCode, nil, fmt.Errorf("%w: status %d", errRawDockerDisallowedRedir, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, rawDockerMaxBodyBytes+1))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if len(data) > rawDockerMaxBodyBytes {
		return resp.StatusCode, nil, errRawDockerBodyTooLarge
	}
	return resp.StatusCode, data, nil
}

func (d *rawDockerHelper) do(ctx context.Context, method, path string, body any) (int, []byte, error) {
	return d.doURL(ctx, method, "http://docker/"+d.apiVersion+path, body)
}

func parseDockerAPIVerNum(raw string) (major, minor int, ok bool) {
	if !validDockerAPIVerNumPattern.MatchString(raw) {
		return 0, 0, false
	}
	majStr, minStr, found := strings.Cut(raw, ".")
	if !found {
		return 0, 0, false
	}
	maj, err1 := strconv.Atoi(majStr)
	mn, err2 := strconv.Atoi(minStr)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return maj, mn, true
}

func compareAPIVer(majA, minA, majB, minB int) int {
	if majA != majB {
		if majA < majB {
			return -1
		}
		return 1
	}
	if minA < minB {
		return -1
	}
	if minA > minB {
		return 1
	}
	return 0
}

// verifyDaemonAPIVersion queries GET /version on the same explicit Unix socket
// before any mutation and enforces MinAPIVersion <= expectedVersion <= ApiVersion.
// Errors report only sanitized numeric bounds or fixed categories (never raw bodies).
func (d *rawDockerHelper) verifyDaemonAPIVersion(ctx context.Context, expectedVersion string) error {
	wantStr := strings.TrimPrefix(expectedVersion, "v")
	wantMaj, wantMin, ok := parseDockerAPIVerNum(wantStr)
	if !ok {
		return fmt.Errorf("invalid expected docker API version %q", expectedVersion)
	}
	code, data, err := d.doURL(ctx, http.MethodGet, "http://docker/version", nil)
	if err != nil {
		return fmt.Errorf("daemon /version request failed (status=%d): %w", code, err)
	}
	if code != http.StatusOK {
		return fmt.Errorf("daemon /version returned unexpected status %d", code)
	}
	var payload struct {
		APIVersion    string `json:"ApiVersion"`
		MinAPIVersion string `json:"MinAPIVersion"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return fmt.Errorf("daemon /version returned malformed JSON")
	}
	minMaj, minMin, minOK := parseDockerAPIVerNum(payload.MinAPIVersion)
	maxMaj, maxMin, maxOK := parseDockerAPIVerNum(payload.APIVersion)
	if !minOK || !maxOK {
		return fmt.Errorf("daemon /version missing or malformed numeric ApiVersion/MinAPIVersion")
	}
	if compareAPIVer(minMaj, minMin, maxMaj, maxMin) > 0 {
		return fmt.Errorf("daemon /version bounds inverted (min=%d.%d > max=%d.%d)", minMaj, minMin, maxMaj, maxMin)
	}
	if compareAPIVer(minMaj, minMin, wantMaj, wantMin) > 0 || compareAPIVer(wantMaj, wantMin, maxMaj, maxMin) > 0 {
		return fmt.Errorf("daemon /version range [%d.%d, %d.%d] does not support required %d.%d", minMaj, minMin, maxMaj, maxMin, wantMaj, wantMin)
	}
	return nil
}

func (d *rawDockerHelper) inspectJSON(ctx context.Context, id string) (map[string]any, int, error) {
	code, data, err := d.do(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/json", nil)
	if err != nil || code != http.StatusOK {
		return nil, code, err
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, code, err
	}
	return out, code, nil
}

func (d *rawDockerHelper) isRunning(ctx context.Context, id string) bool {
	info, code, err := d.inspectJSON(ctx, id)
	if err != nil || code != http.StatusOK {
		return false
	}
	st, _ := info["State"].(map[string]any)
	running, _ := st["Running"].(bool)
	return running
}

func (d *rawDockerHelper) isAbsent(ctx context.Context, id string) (bool, error) {
	_, code, err := d.inspectJSON(ctx, id)
	if err != nil {
		return false, err
	}
	return code == http.StatusNotFound, nil
}

func (d *rawDockerHelper) forceRemoveChecked(ctx context.Context, id string) error {
	if !validFullContainerIDPattern.MatchString(id) {
		return fmt.Errorf("refusing to delete non-64-hex container ID %q", id)
	}
	code, _, err := d.do(ctx, http.MethodDelete, "/containers/"+url.PathEscape(id)+"?force=true&v=true", nil)
	if err != nil {
		return fmt.Errorf("delete container %s failed (status=%d): %s", id, code, sanitizedTransportErrorCategory(err))
	}
	if code != http.StatusNoContent && code != http.StatusNotFound {
		return fmt.Errorf("delete container %s returned status %d", id, code)
	}
	return nil
}

type daemonContainerRow struct {
	ID     string            `json:"Id"`
	Names  []string          `json:"Names"`
	Image  string            `json:"Image"`
	Labels map[string]string `json:"Labels"`
}

func (d *rawDockerHelper) listAllContainers(ctx context.Context) ([]daemonContainerRow, error) {
	code, data, err := d.do(ctx, http.MethodGet, "/containers/json?all=true", nil)
	if err != nil {
		return nil, fmt.Errorf("list containers failed (status=%d): %w", code, err)
	}
	if code != http.StatusOK {
		return nil, fmt.Errorf("list containers returned unexpected status %d", code)
	}
	var items []daemonContainerRow
	if err := json.Unmarshal(data, &items); err != nil {
		return nil, fmt.Errorf("list containers returned malformed JSON")
	}
	if items == nil {
		return nil, fmt.Errorf("list containers returned null array")
	}
	return items, nil
}

// listRunOccupants returns every container carrying label scion.desktop.run_id=runID
// OR a name matching the run's deterministic container name prefix.
func (d *rawDockerHelper) listRunOccupants(ctx context.Context, runID string) ([]daemonContainerRow, error) {
	all, err := d.listAllContainers(ctx)
	if err != nil {
		return nil, err
	}
	namePrefix := runContainerNamePrefix(runID)
	var out []daemonContainerRow
	for _, c := range all {
		matched := c.Labels[dockermgmt.LabelRunID] == runID
		if !matched {
			for _, n := range c.Names {
				if strings.HasPrefix(strings.TrimPrefix(n, "/"), namePrefix) {
					matched = true
					break
				}
			}
		}
		if matched {
			out = append(out, c)
		}
	}
	return out, nil
}

// verifiedCleanup removes ONLY verified run-owned full 64-hex container IDs
// recorded in d.ledger, fails closed on any foreign/unrecorded occupant or
// ownership mismatch, and confirms 0 remaining containers and 404 on every
// recorded ID.
func (d *rawDockerHelper) verifiedCleanup(ctx context.Context, runID, imageID string) error {
	occupants, err := d.listRunOccupants(ctx, runID)
	if err != nil {
		return fmt.Errorf("list run occupants before cleanup: %w", err)
	}
	for _, occ := range occupants {
		if !validFullContainerIDPattern.MatchString(occ.ID) {
			return fmt.Errorf("cleanup ambiguity: non-64-hex container ID %q in run %s", occ.ID, runID)
		}
		if !d.ledger.has(occ.ID) {
			return fmt.Errorf("cleanup ambiguity: unrecorded/foreign container %s in run namespace %s (refusing blind delete)", occ.ID, runID)
		}
		info, code, ierr := d.inspectJSON(ctx, occ.ID)
		if ierr != nil {
			return fmt.Errorf("inspect %s before cleanup: %w", occ.ID, ierr)
		}
		if code == http.StatusNotFound {
			continue
		}
		if code != http.StatusOK {
			return fmt.Errorf("inspect %s before cleanup returned status %d", occ.ID, code)
		}
		gotID, _ := info["Id"].(string)
		gotImg, _ := info["Image"].(string)
		cfgMap, _ := info["Config"].(map[string]any)
		labelsMap, _ := cfgMap["Labels"].(map[string]any)
		managed, _ := labelsMap[dockermgmt.LabelManaged].(string)
		gotRun, _ := labelsMap[dockermgmt.LabelRunID].(string)
		if gotID != occ.ID || gotImg != imageID || managed != "true" || gotRun != runID {
			return fmt.Errorf("cleanup ownership mismatch for %s (image=%q managed=%q run=%q)", occ.ID, gotImg, managed, gotRun)
		}
		if err := d.forceRemoveChecked(ctx, occ.ID); err != nil {
			return err
		}
	}

	// Verify every recorded ID is absent (HTTP 404).
	for _, id := range d.ledger.snapshot() {
		absent, err := d.isAbsent(ctx, id)
		if err != nil {
			return fmt.Errorf("verify absence of recorded ID %s: %w", id, err)
		}
		if !absent {
			return fmt.Errorf("recorded container %s is still present after cleanup", id)
		}
	}

	// Verify zero occupants remain in the run namespace.
	remaining, err := d.listRunOccupants(ctx, runID)
	if err != nil {
		return fmt.Errorf("verify zero occupants after cleanup: %w", err)
	}
	if len(remaining) > 0 {
		ids := make([]string, 0, len(remaining))
		for _, r := range remaining {
			ids = append(ids, r.ID)
		}
		return fmt.Errorf("residual containers remain after cleanup for %s: %v", runID, ids)
	}
	return nil
}

func (d *rawDockerHelper) runExec(ctx context.Context, containerID, user string, env, cmd []string, detach bool) (string, error) {
	code, data, err := d.do(ctx, http.MethodPost, "/containers/"+url.PathEscape(containerID)+"/exec", map[string]any{
		"User":         user,
		"AttachStdin":  false,
		"AttachStdout": !detach,
		"AttachStderr": !detach,
		"Tty":          false,
		"Env":          env,
		"Cmd":          cmd,
	})
	if err != nil {
		return "", fmt.Errorf("create exec failed (status=%d): %s", code, sanitizedTransportErrorCategory(err))
	}
	if code != http.StatusCreated {
		return "", fmt.Errorf("create exec returned status %d", code)
	}
	var created struct {
		ID string `json:"Id"`
	}
	if err := json.Unmarshal(data, &created); err != nil {
		return "", fmt.Errorf("create exec returned malformed JSON")
	}
	code, raw, err := d.do(ctx, http.MethodPost, "/exec/"+url.PathEscape(created.ID)+"/start", map[string]any{
		"Detach": detach,
		"Tty":    false,
	})
	if err != nil {
		return "", fmt.Errorf("start exec failed (status=%d): %s", code, sanitizedTransportErrorCategory(err))
	}
	if code != http.StatusOK {
		return "", fmt.Errorf("start exec returned status %d", code)
	}
	if detach {
		return "", nil
	}
	var stdout bytes.Buffer
	pos := 0
	for pos+8 <= len(raw) {
		stype := raw[pos]
		n := int(binary.BigEndian.Uint32(raw[pos+4 : pos+8]))
		pos += 8
		if pos+n > len(raw) {
			break
		}
		if stype == 1 {
			stdout.Write(raw[pos : pos+n])
		}
		pos += n
	}
	return strings.TrimSpace(stdout.String()), nil
}

func (d *rawDockerHelper) countFootProcs(ctx context.Context, containerID string) (int, error) {
	out, err := d.runExec(ctx, containerID, "10001:10003",
		[]string{"HOME=/home/desktop", "XDG_RUNTIME_DIR=/run/user/10001"},
		[]string{"/usr/bin/python3", "-c", `
import glob, os
count = 0
for p in glob.glob("/proc/[0-9]*/exe"):
    try:
        if os.readlink(p) == "/usr/bin/foot":
            count += 1
    except OSError:
        pass
print(count)
`}, false)
	if err != nil {
		return -1, err
	}
	return strconv.Atoi(strings.TrimSpace(out))
}

func (d *rawDockerHelper) createRawServiceContainer(ctx context.Context, imageID, name string, labels map[string]string) (string, error) {
	code, data, err := d.do(ctx, http.MethodPost, "/containers/create?name="+url.QueryEscape(name), map[string]any{
		"Image":  imageID,
		"User":   "10002:10002",
		"Env":    []string{"HOME=/home/scion-capture", "XDG_RUNTIME_DIR=/run/user/10002"},
		"Cmd":    []string{"service"},
		"Labels": labels,
		"HostConfig": map[string]any{
			"NetworkMode": "none",
			"CapDrop":     []string{"ALL"},
			"SecurityOpt": []string{"no-new-privileges:true"},
			"GroupAdd":    []string{"10003"},
			"Privileged":  false,
		},
	})
	if err != nil {
		return "", fmt.Errorf("create raw container failed (status=%d): %s", code, sanitizedTransportErrorCategory(err))
	}
	if code != http.StatusCreated {
		return "", fmt.Errorf("create raw container returned status %d", code)
	}
	var resp struct {
		ID string `json:"Id"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return "", fmt.Errorf("create raw container returned malformed JSON")
	}
	if err := d.ledger.recordReceipt(resp.ID); err != nil {
		return "", err
	}
	code, _, err = d.do(ctx, http.MethodPost, "/containers/"+url.PathEscape(resp.ID)+"/start", nil)
	if err != nil {
		return "", fmt.Errorf("start raw container failed (status=%d): %s", code, sanitizedTransportErrorCategory(err))
	}
	if code != http.StatusNoContent && code != http.StatusNotModified {
		return "", fmt.Errorf("start raw container returned status %d", code)
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		out, execErr := d.runExec(ctx, resp.ID, "10002:10002",
			[]string{"HOME=/home/scion-capture", "XDG_RUNTIME_DIR=/run/user/10002"},
			[]string{"/usr/bin/python3", "-c", `import glob, os; print("OK" if os.path.exists("/run/scion-wayland/wayland-1") and glob.glob("/run/user/10002/sway-ipc.*.sock") else "WAIT")`},
			false)
		if execErr == nil && out == "OK" {
			return resp.ID, nil
		}
		time.Sleep(150 * time.Millisecond)
	}
	return resp.ID, fmt.Errorf("timed out waiting for raw service container %s display", resp.ID)
}

func decodeErrorCode(resp *http.Response) string {
	if resp == nil || resp.Body == nil {
		return ""
	}
	defer func() { _ = resp.Body.Close() }()
	var payload struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&payload)
	return payload.Error.Code
}

// hookManagementProvider wraps dockermgmt.Provider to inject a deterministic
// before-DestroyInstance callback for the during-destroy A->B race fixture.
type hookManagementProvider struct {
	desktop.ManagementProvider
	beforeDestroy func(ctx context.Context, instanceID string, expected desktop.ManagementInstanceIdentity)
}

func (h *hookManagementProvider) DestroyInstance(ctx context.Context, instanceID string, expected desktop.ManagementInstanceIdentity) error {
	if h.beforeDestroy != nil {
		h.beforeDestroy(ctx, instanceID, expected)
	}
	return h.ManagementProvider.DestroyInstance(ctx, instanceID, expected)
}

func TestS1B_DockerManagementOnlyAcceptance(t *testing.T) {
	runID := strings.TrimSpace(os.Getenv("S1B_RUN_ID"))
	imageID := strings.TrimSpace(os.Getenv("S1B_IMAGE_ID"))
	ownedIDsFile := strings.TrimSpace(os.Getenv("S1B_OWNED_IDS_FILE"))
	socketPath := strings.TrimSpace(os.Getenv("S1B_DOCKER_SOCK"))
	if socketPath == "" {
		socketPath = "/var/run/docker.sock"
	}

	require.NotEmpty(t, runID, "S1B_RUN_ID must be set")
	require.NotEqual(t, "local", runID, "S1B_RUN_ID must not be placeholder 'local'")
	require.NotEqual(t, "s1b-local", runID, "S1B_RUN_ID must not be placeholder 's1b-local'")
	require.True(t, validS1BRunIDPattern.MatchString(runID), "S1B_RUN_ID %q must match %s", runID, validS1BRunIDPattern.String())
	require.NoError(t, dockermgmt.ValidateImageID(imageID), "S1B_IMAGE_ID must be a valid immutable sha256:... image ID")

	ctx := context.Background()
	ledger := newOwnedIDLedger(ownedIDsFile)
	raw := newRawDockerHelper(socketPath, ledger)

	// Pre-flight checks BEFORE registering cleanup or mutating Docker daemon:
	// 1. Verify daemon /version bounds include s1bDockerAPIVersion (v1.41).
	// 2. Verify complete non-null v1.41 inventory shows zero run occupants
	//    (an occupied namespace MUST fail immediately without pre-cleaning).
	require.NoError(t, raw.verifyDaemonAPIVersion(ctx, s1bDockerAPIVersion), "preflight daemon /version compatibility check failed")
	preOccupants, err := raw.listRunOccupants(ctx, runID)
	require.NoError(t, err, "preflight daemon query failed")
	require.Empty(t, preOccupants, "preflight refused: run namespace %s is already occupied (must not pre-clean)", runID)

	// Register verified final cleanup only after preflight succeeds.
	t.Cleanup(func() {
		if cerr := raw.verifiedCleanup(context.Background(), runID, imageID); cerr != nil {
			t.Errorf("final verified cleanup failed: %v", cerr)
		}
	})

	expectedSubtests := []string{
		"1_healthy_create_and_mapped_foot",
		"2_negative_controls_concurrent_dup_and_interruptions",
		"3_fault_after_foot_cold_reconstruction_and_exact_retry",
		"4_cancellation_competing_admission_and_authority",
		"5a_same_label_replacement_before_destroy",
		"5b_same_label_replacement_during_destroy",
		"6_matched_teardown_and_actual_last_slot_reuse",
	}
	fixtures := make(map[string]any, len(expectedSubtests))
	var fixturesMu sync.Mutex

	recordFixture := func(t *testing.T, key, scope string, daemonChecks, hubLedgerChecks map[string]any) {
		t.Helper()
		entry := map[string]any{
			"scope":                 scope,
			"pass":                  !t.Failed() && !t.Skipped(),
			"failed":                t.Failed(),
			"skipped":               t.Skipped(),
			"daemon_checks":         daemonChecks,
			"hub_and_ledger_checks": hubLedgerChecks,
		}
		fixturesMu.Lock()
		fixtures[key] = entry
		fixturesMu.Unlock()
	}

	cleanupFixture := func(t *testing.T) {
		t.Helper()
		if cerr := raw.verifiedCleanup(context.Background(), runID, imageID); cerr != nil {
			t.Errorf("fixture verified cleanup failed: %v", cerr)
		}
	}

	newProvider := func(t *testing.T, opts ...func(*dockermgmt.Config)) *dockermgmt.Provider {
		t.Helper()
		cfg := newS1BDockerMgmtConfig(runID, imageID, socketPath, func(cid string) {
			if rerr := ledger.recordReceipt(cid); rerr != nil {
				t.Errorf("record creation receipt %q: %v", cid, rerr)
			}
		}, opts...)
		p, err := dockermgmt.New(cfg)
		require.NoError(t, err)
		return p
	}

	setupHubEnv := func(t *testing.T, maxDesktops int, mp desktop.ManagementProvider) (*intentEnv, *desktop.BrokerDesktopManager, *controlledDualModeAdapter) {
		t.Helper()
		ie := newIntentEnv(t, maxDesktops)
		mgr := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
			BrokerID:           ie.broker.ID,
			TargetID:           "linux:" + ie.broker.ID,
			SupportedWorkloads: []string{"desktops"},
			EnabledWorkloads:   []string{"desktops"},
			MaxDesktops:        maxDesktops,
			ManagementProvider: mp,
		})
		adapter := newControlledDualModeAdapter(ie.adapter)
		adapter.RegisterBroker(ie.broker.ID, mgr)
		adapter.setSelected(ie.broker.ID, true)
		ie.deps.setAdapter(adapter)
		_, err := ie.handler.ReconcileBroker(ctx, ie.broker.ID)
		require.NoError(t, err)
		return ie, mgr, adapter
	}

	// -------------------------------------------------------------------------
	// Fixture 1: Healthy Create + Exact Mapped Process Proof
	// -------------------------------------------------------------------------
	t.Run("1_healthy_create_and_mapped_foot", func(t *testing.T) {
		daemonChecks := map[string]any{}
		hubChecks := map[string]any{}
		defer func() {
			cleanupFixture(t)
			recordFixture(t, "1_healthy_create_and_mapped_foot", "signed_hub_and_sqlite_ledger", daemonChecks, hubChecks)
		}()

		mp := newProvider(t)
		ie, mgr, _ := setupHubEnv(t, 1, mp)

		resp := ie.create(t, "owner-1", CreateDesktopRequest{Name: "S1B-Healthy", RequestID: "req-s1b-1"})
		require.Equal(t, http.StatusCreated, resp.StatusCode)
		dID := stringID(t, decodeBody(t, resp))
		row, err := ie.st.GetDesktop(ctx, dID)
		require.NoError(t, err)

		alloc, ok := mgr.GetByDesktopID(dID)
		require.True(t, ok)
		require.NotEmpty(t, alloc.InstanceID)
		assert.Nil(t, alloc.Mux, "management-only mode must have nil Mux")
		assert.False(t, mgr.SourceVerified())

		info, code, err := raw.inspectJSON(ctx, alloc.InstanceID)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, code)
		assert.Equal(t, imageID, info["Image"])
		hc, _ := info["HostConfig"].(map[string]any)
		require.NotNil(t, hc, "HostConfig must be present in container inspect")
		assert.Equal(t, "none", hc["NetworkMode"])
		assert.Equal(t, false, hc["Privileged"])

		capDrop := jsonStringSlice(hc["CapDrop"])
		secOpt := jsonStringSlice(hc["SecurityOpt"])
		groupAdd := jsonStringSlice(hc["GroupAdd"])
		binds := jsonStringSlice(hc["Binds"])
		hcMounts, _ := hc["Mounts"].([]any)
		topMounts, _ := info["Mounts"].([]any)

		hasCapDropAll := sliceContains(capDrop, "ALL")
		hasNoNewPrivs := sliceContains(secOpt, "no-new-privileges:true") || sliceContains(secOpt, "no-new-privileges")
		hasGroup10003 := sliceContains(groupAdd, "10003")
		zeroHostMounts := len(binds) == 0 && len(hcMounts) == 0 && len(topMounts) == 0
		assert.True(t, hasCapDropAll, "HostConfig.CapDrop must contain ALL, got %v", capDrop)
		assert.True(t, hasNoNewPrivs, "HostConfig.SecurityOpt must enforce no-new-privileges, got %v", secOpt)
		assert.True(t, hasGroup10003, "HostConfig.GroupAdd must contain 10003, got %v", groupAdd)
		assert.True(t, zeroHostMounts, "container must have zero host binds/mounts")

		cfgMap, _ := info["Config"].(map[string]any)
		require.NotNil(t, cfgMap)
		assert.Equal(t, "10002:10002", cfgMap["User"])

		st, err := mp.Inspect(ctx, alloc.InstanceID)
		require.NoError(t, err)
		assert.True(t, st.Running)
		assert.True(t, st.NonRootApp)
		assert.True(t, st.ProtectedDisplayReady)
		assert.True(t, st.InteractiveAppRunning)

		footCount, err := raw.countFootProcs(ctx, alloc.InstanceID)
		require.NoError(t, err)
		assert.Equal(t, 1, footCount)

		used, _, rel := mgr.CapacitySnapshot()
		charges, releases, held := ie.ledger.snapshot()
		assert.Equal(t, 1, used)
		assert.Zero(t, rel)
		assert.Equal(t, 1, charges)
		assert.Zero(t, releases)
		assert.Equal(t, 1, held)

		daemonChecks["instance_id"] = alloc.InstanceID
		daemonChecks["api_version"] = s1bDockerAPIVersion
		daemonChecks["image_pinned_ok"] = info["Image"] == imageID
		daemonChecks["network_none"] = hc["NetworkMode"] == "none"
		daemonChecks["privileged_false"] = hc["Privileged"] == false
		daemonChecks["cap_drop_all"] = hasCapDropAll
		daemonChecks["no_new_privileges"] = hasNoNewPrivs
		daemonChecks["group_add_10003"] = hasGroup10003
		daemonChecks["zero_host_mounts"] = zeroHostMounts
		daemonChecks["service_user_10002"] = cfgMap["User"] == "10002:10002"
		daemonChecks["app_non_root_uid_10001"] = st.NonRootApp && st.InteractiveAppRunning
		daemonChecks["foot_procs"] = footCount
		daemonChecks["interactive_app_running"] = st.InteractiveAppRunning
		hubChecks["mux_nil"] = alloc.Mux == nil
		hubChecks["source_verified"] = mgr.SourceVerified()
		hubChecks["operation_id"] = row.OperationID
		hubChecks["used"] = used
		hubChecks["charges"] = charges
		hubChecks["releases"] = releases
		hubChecks["held"] = held
	})

	// -------------------------------------------------------------------------
	// Fixture 2: Negative Controls, Concurrent Duplicate Create & Interruptions
	//            (Daemon + Provider layer only; explicitly labeled)
	// -------------------------------------------------------------------------
	t.Run("2_negative_controls_concurrent_dup_and_interruptions", func(t *testing.T) {
		daemonChecks := map[string]any{}
		defer func() {
			cleanupFixture(t)
			recordFixture(t, "2_negative_controls_concurrent_dup_and_interruptions", "daemon_provider_only", daemonChecks, nil)
		}()

		mp := newProvider(t)

		// 2a. Missing foot (blank compositor) -> InteractiveAppRunning == false.
		blankLabels := map[string]string{
			dockermgmt.LabelManaged:      "true",
			dockermgmt.LabelRunID:        runID,
			dockermgmt.LabelProjectID:    "proj-neg",
			dockermgmt.LabelDesktopID:    "desk-neg-blank",
			dockermgmt.LabelAllocationID: "alloc-neg-blank",
			dockermgmt.LabelOperationID:  "op-neg-blank",
			dockermgmt.LabelIncarnation:  "1",
		}
		blankID, err := raw.createRawServiceContainer(ctx, imageID, dockermgmt.ContainerName(runID, "alloc-neg-blank"), blankLabels)
		require.NoError(t, err)
		stBlank, err := mp.Inspect(ctx, blankID)
		require.NoError(t, err)
		assert.True(t, stBlank.ProtectedDisplayReady)
		assert.False(t, stBlank.InteractiveAppRunning, "missing foot must withhold readiness")
		assert.Equal(t, desktop.ReasonAppNotReady, stBlank.ReasonCode)

		// 2b. Wrong-UID mapped foot (running as 10002:10002 instead of 10001:10003).
		_, err = raw.runExec(ctx, blankID, "10002:10002",
			[]string{"HOME=/home/scion-capture", "XDG_RUNTIME_DIR=/run/user/10002", "WAYLAND_DISPLAY=wayland-1"},
			[]string{"/usr/bin/foot", "/bin/sh"}, true)
		require.NoError(t, err)
		time.Sleep(800 * time.Millisecond)
		stWrongUID, err := mp.Inspect(ctx, blankID)
		require.NoError(t, err)
		assert.False(t, stWrongUID.InteractiveAppRunning, "wrong-UID foot node must withhold readiness")
		require.NoError(t, raw.forceRemoveChecked(ctx, blankID))

		// 2c. Unmapped foot (valid 10001 foot moved to scratchpad -> visible=false).
		reqUnmap := desktop.ManagementCreateRequest{
			OperationID: "op-unmap", AllocationID: "alloc-unmap", Incarnation: 1,
			ProjectID: "proj-neg", DesktopID: "desk-unmap", Name: "Unmap",
		}
		stLive, err := mp.Create(ctx, reqUnmap)
		require.NoError(t, err)
		assert.True(t, stLive.InteractiveAppRunning)
		_, err = raw.runExec(ctx, stLive.InstanceID, "10002:10002",
			[]string{"HOME=/home/scion-capture", "XDG_RUNTIME_DIR=/run/user/10002"},
			[]string{"/usr/bin/python3", "-c", `import glob, subprocess; s=sorted(glob.glob("/run/user/10002/sway-ipc.*.sock"))[0]; subprocess.run(["/usr/bin/swaymsg", "-s", s, "move", "scratchpad"], check=True)`},
			false)
		require.NoError(t, err)
		stUnmapped, err := mp.Inspect(ctx, stLive.InstanceID)
		require.NoError(t, err)
		assert.False(t, stUnmapped.InteractiveAppRunning, "unmapped foot must withhold readiness")
		require.NoError(t, raw.forceRemoveChecked(ctx, stLive.InstanceID))

		// 2d. Concurrent duplicate Create -> winning creator launches 1 foot,
		// observer inspects ONLY (either recovers same ID or hits correlated
		// daemon 409 -> same-name 404 publication race), followed by exact
		// operation recovery proving inspection-only convergence and 1 foot.
		reqDup := desktop.ManagementCreateRequest{
			OperationID: "op-dup", AllocationID: "alloc-dup", Incarnation: 1,
			ProjectID: "proj-neg", DesktopID: "desk-dup", Name: "Dup",
		}
		expectedDupName := dockermgmt.ContainerName(runID, reqDup.AllocationID)
		recTr := newUnixStatusRecordingTransport(socketPath)
		recHTTPClient := &http.Client{
			Transport: recTr,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		var dupAppDispatches atomic.Int64
		mpDup := newProvider(t, func(c *dockermgmt.Config) {
			c.HTTPClient = recHTTPClient
			c.BeforeAppDispatch = func(context.Context, string, desktop.ManagementCreateRequest) error {
				dupAppDispatches.Add(1)
				return nil
			}
		})

		var wg sync.WaitGroup
		var dupRes [2]desktop.ManagementInstanceStatus
		var dupErr [2]error
		startCh := make(chan struct{})
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-startCh
				cctx := context.WithValue(ctx, dupCallerCtxKey{}, idx)
				dupRes[idx], dupErr[idx] = mpDup.Create(cctx, reqDup)
			}(i)
		}
		close(startCh)
		wg.Wait()

		winnerID, obsMode, vErr := verifyConcurrentDuplicateOutcomes(
			expectedDupName, dupRes, dupErr, recTr.snapshot(), int(dupAppDispatches.Load()),
		)
		require.NoError(t, vErr, "concurrent duplicate Create violated attribution contract")

		// Exact operation recovery must hit one same-name POST -> 409, inspect the
		// original full ID, and perform 0 additional 201 creates / starts / app launches / deletes.
		stRecoveredDup, err := mpDup.Create(context.WithValue(ctx, dupCallerCtxKey{}, 2), reqDup)
		require.NoError(t, err, "exact operation recovery after concurrent duplicate Create must succeed")
		assert.Equal(t, winnerID, stRecoveredDup.InstanceID)
		assert.True(t, stRecoveredDup.InteractiveAppRunning)
		assert.Equal(t, int64(1), dupAppDispatches.Load(), "recovery must never dispatch a second app launch")
		var recCreate409, recCreate201, recInspectWinner int
		for _, call := range recTr.snapshot() {
			if call.Caller != 2 {
				continue
			}
			if call.Method == http.MethodPost && call.Path == "/"+s1bDockerAPIVersion+"/containers/create" && call.QueryName == expectedDupName {
				switch call.Status {
				case http.StatusConflict:
					recCreate409++
				case http.StatusCreated:
					recCreate201++
				}
			}
			if call.Method == http.MethodGet && call.Path == "/"+s1bDockerAPIVersion+"/containers/"+winnerID+"/json" && call.Status == http.StatusOK {
				recInspectWinner++
			}
			assert.False(t, call.Method == http.MethodPost && strings.HasSuffix(call.Path, "/start") && strings.Contains(call.Path, "/containers/"),
				"recovery caller must never start container")
			assert.NotEqual(t, http.MethodDelete, call.Method, "recovery caller must never delete container")
		}
		assert.Equal(t, 1, recCreate409, "recovery must observe exactly one same-name 409 create")
		assert.Zero(t, recCreate201, "recovery must perform zero 201 creates")
		assert.GreaterOrEqual(t, recInspectWinner, 1, "recovery must inspect the original full container ID")
		dupInv, err := mpDup.Inventory(ctx)
		require.NoError(t, err)
		require.Len(t, dupInv, 1)
		assert.Equal(t, winnerID, dupInv[0].InstanceID)
		dupFootCount, err := raw.countFootProcs(ctx, winnerID)
		require.NoError(t, err)
		assert.Equal(t, 1, dupFootCount, "concurrent duplicate Create must launch exactly 1 foot")
		require.NoError(t, raw.forceRemoveChecked(ctx, winnerID))

		// 2e. Interruption BEFORE app dispatch -> retry inspects ONLY (0 foot procs).
		mpBefore := newProvider(t, func(c *dockermgmt.Config) {
			c.BeforeAppDispatch = func(context.Context, string, desktop.ManagementCreateRequest) error {
				return errors.New("interrupted before app dispatch")
			}
		})
		reqPre := desktop.ManagementCreateRequest{
			OperationID: "op-pre", AllocationID: "alloc-pre", Incarnation: 1,
			ProjectID: "proj-neg", DesktopID: "desk-pre", Name: "Pre",
		}
		stPre, err := mpBefore.Create(ctx, reqPre)
		require.ErrorIs(t, err, desktop.ErrProviderUnconfirmed)
		require.NotEmpty(t, stPre.InstanceID)
		mpShort := newProvider(t, func(c *dockermgmt.Config) { c.AppMapTimeout = 600 * time.Millisecond })
		_, err = mpShort.Create(ctx, reqPre)
		require.ErrorIs(t, err, desktop.ErrProviderUnconfirmed)
		preFootCount, err := raw.countFootProcs(ctx, stPre.InstanceID)
		require.NoError(t, err)
		assert.Zero(t, preFootCount, "retry after pre-dispatch interruption must NOT launch foot")
		require.NoError(t, raw.forceRemoveChecked(ctx, stPre.InstanceID))

		// 2f. Interruption AFTER app dispatch BEFORE mapping -> retry recovers via inspect ONLY (1 foot proc).
		mpAfter := newProvider(t, func(c *dockermgmt.Config) {
			c.AfterAppDispatch = func(context.Context, string, desktop.ManagementCreateRequest) error {
				return errors.New("interrupted after app dispatch")
			}
		})
		reqPost := desktop.ManagementCreateRequest{
			OperationID: "op-post", AllocationID: "alloc-post", Incarnation: 1,
			ProjectID: "proj-neg", DesktopID: "desk-post", Name: "Post",
		}
		stPost, err := mpAfter.Create(ctx, reqPost)
		require.ErrorIs(t, err, desktop.ErrProviderUnconfirmed)
		require.NotEmpty(t, stPost.InstanceID)
		stRecovered, err := mp.Create(ctx, reqPost)
		require.NoError(t, err)
		assert.Equal(t, stPost.InstanceID, stRecovered.InstanceID)
		postFootCount, err := raw.countFootProcs(ctx, stPost.InstanceID)
		require.NoError(t, err)
		assert.Equal(t, 1, postFootCount)
		require.NoError(t, raw.forceRemoveChecked(ctx, stPost.InstanceID))

		daemonChecks["blank_withheld"] = !stBlank.InteractiveAppRunning
		daemonChecks["wrong_uid_withheld"] = !stWrongUID.InteractiveAppRunning
		daemonChecks["unmapped_withheld"] = !stUnmapped.InteractiveAppRunning
		daemonChecks["concurrent_dup_observer_mode"] = obsMode
		daemonChecks["concurrent_dup_app_dispatches"] = dupAppDispatches.Load()
		daemonChecks["concurrent_dup_foots"] = dupFootCount
		daemonChecks["pre_interrupt_foots"] = preFootCount
		daemonChecks["post_interrupt_foots"] = postFootCount
	})

	// -------------------------------------------------------------------------
	// Fixture 3: Fault After App Launch -> Cold Manager & Provider Reconstruction
	//            -> Signed ReconcileBroker -> Exact Retry (1 Launch, 1 Slot, 1 Charge)
	// -------------------------------------------------------------------------
	t.Run("3_fault_after_foot_cold_reconstruction_and_exact_retry", func(t *testing.T) {
		daemonChecks := map[string]any{}
		hubChecks := map[string]any{}
		defer func() {
			cleanupFixture(t)
			recordFixture(t, "3_fault_after_foot_cold_reconstruction_and_exact_retry", "signed_hub_and_sqlite_ledger", daemonChecks, hubChecks)
		}()

		var faultedID string
		mp1 := newProvider(t, func(c *dockermgmt.Config) {
			c.AfterAppDispatch = func(_ context.Context, cid string, _ desktop.ManagementCreateRequest) error {
				faultedID = cid
				return errors.New("simulated lost reply after foot dispatch")
			}
		})
		ie, mgr1, adapter := setupHubEnv(t, 1, mp1)

		resp1 := ie.create(t, "owner-1", CreateDesktopRequest{Name: "S1B-Cold", RequestID: "req-s1b-cold"})
		assert.Equal(t, http.StatusBadGateway, resp1.StatusCode)
		_ = resp1.Body.Close()
		require.NotEmpty(t, faultedID)

		// Discard ALL manager AND provider memory (cold in-process reconstruction
		// from Docker daemon + signed Hub expectations; reported separately from
		// an OS process restart).
		mgr1.Close()
		mp2 := newProvider(t)
		mgr2 := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
			BrokerID:           ie.broker.ID,
			TargetID:           "linux:" + ie.broker.ID,
			SupportedWorkloads: []string{"desktops"},
			EnabledWorkloads:   []string{"desktops"},
			MaxDesktops:        1,
			ManagementProvider: mp2,
		})
		adapter.RegisterBroker(ie.broker.ID, mgr2)

		require.Eventually(t, func() bool {
			st, err := mp2.Inspect(ctx, faultedID)
			return err == nil && st.InteractiveAppRunning
		}, 10*time.Second, 150*time.Millisecond)

		rep, err := ie.handler.ReconcileBroker(ctx, ie.broker.ID)
		require.NoError(t, err)
		require.Len(t, rep.Outcomes, 1)
		assert.Equal(t, desktop.StateLive, rep.Outcomes[0].State)

		resp2 := ie.create(t, "owner-1", CreateDesktopRequest{Name: "S1B-Cold", RequestID: "req-s1b-cold"})
		require.Equal(t, http.StatusOK, resp2.StatusCode)
		dID := stringID(t, decodeBody(t, resp2))

		inv, err := mp2.Inventory(ctx)
		require.NoError(t, err)
		require.Len(t, inv, 1)
		assert.Equal(t, faultedID, inv[0].InstanceID)
		footCount, err := raw.countFootProcs(ctx, faultedID)
		require.NoError(t, err)
		assert.Equal(t, 1, footCount)

		used, _, _ := mgr2.CapacitySnapshot()
		charges, releases, held := ie.ledger.snapshot()
		assert.Equal(t, 1, used)
		assert.Equal(t, 1, charges)
		assert.Zero(t, releases)
		assert.Equal(t, 1, held)

		daemonChecks["instance_id"] = faultedID
		daemonChecks["inventory_count"] = len(inv)
		daemonChecks["foot_procs"] = footCount
		hubChecks["reconstruction_mode"] = "cold_in_process_manager_and_provider_discard"
		hubChecks["desktop_id"] = dID
		hubChecks["reconcile_state"] = string(rep.Outcomes[0].State)
		hubChecks["used"] = used
		hubChecks["charges"] = charges
		hubChecks["releases"] = releases
		hubChecks["held"] = held
	})

	// -------------------------------------------------------------------------
	// Fixture 4: Partial Cancellation, Exact Daemon Absence, Competing Launch
	//            During Unresolved Startup, No Resurrection & Authority Checks
	// -------------------------------------------------------------------------
	t.Run("4_cancellation_competing_admission_and_authority", func(t *testing.T) {
		daemonChecks := map[string]any{}
		hubChecks := map[string]any{}
		defer func() {
			cleanupFixture(t)
			recordFixture(t, "4_cancellation_competing_admission_and_authority", "signed_hub_and_sqlite_ledger", daemonChecks, hubChecks)
		}()

		const barrierTimeout = 30 * time.Second
		entered := make(chan string, 1)
		release := make(chan struct{})
		var enterOnce, relOnce sync.Once
		unblock := func() { relOnce.Do(func() { close(release) }) }
		defer unblock()

		mp := newProvider(t, func(c *dockermgmt.Config) {
			c.BeforeAppDispatch = func(bctx context.Context, cid string, _ desktop.ManagementCreateRequest) error {
				enterOnce.Do(func() {
					entered <- cid
					select {
					case <-release:
					case <-bctx.Done():
					}
				})
				return bctx.Err()
			}
		})
		ie, mgr, adapter := setupHubEnv(t, 1, mp)

		createCh := make(chan *http.Response, 1)
		go func() {
			createCh <- ie.create(t, "owner-1", CreateDesktopRequest{Name: "S1B-Cancel", RequestID: "req-s1b-cancel"})
		}()

		var cancelledCID string
		select {
		case cancelledCID = <-entered:
		case earlyResp := <-createCh:
			t.Fatalf("Create exited before BeforeAppDispatch barrier: status=%d", earlyResp.StatusCode)
		case <-time.After(barrierTimeout):
			t.Fatalf("timed out after %s waiting for BeforeAppDispatch barrier", barrierTimeout)
		}
		require.True(t, validFullContainerIDPattern.MatchString(cancelledCID), "captured cancelledCID must be full 64-hex")

		rows, err := ie.st.ListDesktopsByBroker(ctx, ie.broker.ID)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		dID := rows[0].ID

		intentA, err := ie.st.GetDesktopCreateIntent(ctx, ie.proj.ID, store.DesktopPrincipalHuman, "owner-1", "req-s1b-cancel")
		require.NoError(t, err)
		require.NotEmpty(t, intentA.DesktopID)
		require.Equal(t, dID, intentA.DesktopID, "intent A DesktopID must match barrier desktop")

		// Before competition: Desktop A alone holds 1 unreleased CPU + 1 unreleased memory row (1/0/1).
		const wantCPUMillis, wantMemMiB int64 = 1000, 2048
		pairsPre, err := loadDesktopReservationPairs(ctx, ie.ledger.client, ie.broker.ID)
		require.NoError(t, err)
		require.Len(t, pairsPre, 1)
		pairAPre, err := verifyDesktopReservationPair(pairsPre, intentA.DesktopID, ie.broker.ID, wantCPUMillis, wantMemMiB, false)
		require.NoError(t, err, "Desktop A must hold unreleased CPU+memory pair before competition")
		cPre, rPre, hPre := ie.ledger.snapshot()
		assert.Equal(t, 1, cPre)
		assert.Zero(t, rPre)
		assert.Equal(t, 1, hPre)

		// Competing launch B WHILE startup of A is unresolved (MaxDesktops=1) must be
		// refused with exact HTTP 409 + desktop_capacity_exhausted, B's CPU+memory pair
		// released immediately, A's exact CPU+memory rows still unreleased, aggregate 2/1/1,
		// and zero extra containers created.
		rCompeteUnresolved := ie.create(t, "owner-1", CreateDesktopRequest{
			Name: "S1B-CompeteUnresolved", RequestID: "req-s1b-compete-unresolved",
		})
		competeUnresolvedStatus := rCompeteUnresolved.StatusCode
		competeUnresolvedCode := decodeErrorCode(rCompeteUnresolved)
		assert.Equal(t, http.StatusConflict, competeUnresolvedStatus, "competing launch during unresolved startup must return 409 Conflict")
		assert.Equal(t, "desktop_capacity_exhausted", competeUnresolvedCode, "competing launch must return desktop_capacity_exhausted")

		intentB, err := ie.st.GetDesktopCreateIntent(ctx, ie.proj.ID, store.DesktopPrincipalHuman, "owner-1", "req-s1b-compete-unresolved")
		require.NoError(t, err)
		require.NotEmpty(t, intentB.DesktopID)
		require.NotEqual(t, intentA.DesktopID, intentB.DesktopID, "competing intent B must have a distinct DesktopID")
		bID := intentB.DesktopID

		invDuringUnresolved, err := mp.Inventory(ctx)
		require.NoError(t, err)
		require.Len(t, invDuringUnresolved, 1, "refused competing launch must create zero extra containers")
		assert.Equal(t, cancelledCID, invDuringUnresolved[0].InstanceID)

		pairsMid, err := loadDesktopReservationPairs(ctx, ie.ledger.client, ie.broker.ID)
		require.NoError(t, err)
		require.Len(t, pairsMid, 2, "expected distinct SQLite UsageReservation pairs for Desktop A and refused Desktop B")
		pairAMid, err := verifyDesktopReservationPair(pairsMid, intentA.DesktopID, ie.broker.ID, wantCPUMillis, wantMemMiB, false)
		require.NoError(t, err, "Desktop A CPU+memory pair must remain unreleased after B refusal")
		require.NoError(t, verifyReservationPairRowContinuity(pairAPre, pairAMid, false), "Desktop A row IDs and amounts must remain unchanged across B refusal")
		pairBMid, err := verifyDesktopReservationPair(pairsMid, bID, ie.broker.ID, wantCPUMillis, wantMemMiB, true)
		require.NoError(t, err, "refused Desktop B CPU+memory pair (bound by intentB.DesktopID) must both be released")

		uMid, _, _ := mgr.CapacitySnapshot()
		cMid, rMid, hMid := ie.ledger.snapshot()
		assert.Equal(t, 1, uMid)
		assert.Equal(t, 2, cMid)
		assert.Equal(t, 1, rMid)
		assert.Equal(t, 1, hMid)

		delCh := make(chan int, 1)
		go func() {
			delCh <- ie.deleteDesktopHTTP(t, dID)
		}()
		require.Eventually(t, func() bool {
			cur, gerr := ie.st.GetDesktop(ctx, dID)
			return gerr == nil && cur.DeletedAt != nil
		}, 5*time.Second, 20*time.Millisecond, "Hub DELETE did not commit DeletedAt before barrier release")

		unblock()

		var cResp *http.Response
		select {
		case cResp = <-createCh:
		case <-time.After(barrierTimeout):
			t.Fatalf("timed out after %s waiting for cancelled Create response", barrierTimeout)
		}
		var dStatus int
		select {
		case dStatus = <-delCh:
		case <-time.After(barrierTimeout):
			t.Fatalf("timed out after %s waiting for concurrent Delete response", barrierTimeout)
		}

		// Assert exact terminal cancellation contract: 410 Gone + desktop_deleted.
		cancelErrCode := decodeErrorCode(cResp)
		assert.Equal(t, http.StatusGone, cResp.StatusCode, "late Create after cancellation must return 410 Gone")
		assert.Equal(t, ErrCodeDesktopDeleted, cancelErrCode, "late Create must return ErrCodeDesktopDeleted")
		assert.Equal(t, http.StatusOK, dStatus)

		// Assert durable DB terminal state and manager absence.
		curRow, err := ie.st.GetDesktop(ctx, dID)
		require.NoError(t, err)
		assert.NotNil(t, curRow.DeletedAt)
		assert.Equal(t, store.DesktopStatusDeleted, curRow.Status)
		assert.True(t, curRow.CapacityReleased)
		_, stillInMgr := mgr.GetByDesktopID(dID)
		assert.False(t, stillInMgr, "cancelled desktop must not remain live in manager")

		// Assert exact daemon 404 absence AND empty Inventory BEFORE releasing/reusing capacity.
		cancelledAbsent, err := raw.isAbsent(ctx, cancelledCID)
		require.NoError(t, err)
		assert.True(t, cancelledAbsent, "cancelled container %s must be HTTP 404 absent on daemon before capacity reuse", cancelledCID)
		invAfterCancel, err := mp.Inventory(ctx)
		require.NoError(t, err)
		assert.Empty(t, invAfterCancel, "Inventory must be empty after confirmed cancellation cleanup")

		used, _, rel := mgr.CapacitySnapshot()
		charges, releases, held := ie.ledger.snapshot()
		assert.Zero(t, used)
		assert.Equal(t, 1, rel)
		assert.Equal(t, 2, charges)
		assert.Equal(t, 2, releases)
		assert.Zero(t, held)

		pairsAfterCancel, err := loadDesktopReservationPairs(ctx, ie.ledger.client, ie.broker.ID)
		require.NoError(t, err)
		require.Len(t, pairsAfterCancel, 2)
		pairAAfterCancel, err := verifyDesktopReservationPair(pairsAfterCancel, dID, ie.broker.ID, wantCPUMillis, wantMemMiB, true)
		require.NoError(t, err, "Desktop A CPU+memory pair must both be released after confirmed cancellation")
		require.NoError(t, verifyReservationPairRowContinuity(pairAMid, pairAAfterCancel, true), "Desktop A row IDs and amounts must remain identical with only ReleasedAt transitioning nil->non-nil")
		pairBAfterCancel, err := verifyDesktopReservationPair(pairsAfterCancel, bID, ie.broker.ID, wantCPUMillis, wantMemMiB, true)
		require.NoError(t, err, "Desktop B CPU+memory pair must remain released after A cancellation")
		require.NoError(t, verifyReservationPairSnapshotUnchanged(pairBMid, pairBAfterCancel))

		// Replay cancelled RequestID A -> terminal deduplication (410 Gone + desktop_deleted),
		// exact same A & B reservation rows and ReleasedAt timestamps unchanged, aggregate 2/2/0.
		rReplay := ie.create(t, "owner-1", CreateDesktopRequest{Name: "S1B-Cancel", RequestID: "req-s1b-cancel"})
		replayCode := decodeErrorCode(rReplay)
		assert.Equal(t, http.StatusGone, rReplay.StatusCode, "replay of cancelled Create must return 410 Gone")
		assert.Equal(t, ErrCodeDesktopDeleted, replayCode)
		cAfterReplay, rAfterReplay, hAfterReplay := ie.ledger.snapshot()
		assert.Equal(t, 2, cAfterReplay)
		assert.Equal(t, 2, rAfterReplay)
		assert.Zero(t, hAfterReplay)
		pairsAfterReplay, err := loadDesktopReservationPairs(ctx, ie.ledger.client, ie.broker.ID)
		require.NoError(t, err)
		require.Len(t, pairsAfterReplay, 2)
		pairAAfterReplay, err := verifyDesktopReservationPair(pairsAfterReplay, dID, ie.broker.ID, wantCPUMillis, wantMemMiB, true)
		require.NoError(t, err)
		pairBAfterReplay, err := verifyDesktopReservationPair(pairsAfterReplay, bID, ie.broker.ID, wantCPUMillis, wantMemMiB, true)
		require.NoError(t, err)
		require.NoError(t, verifyReservationPairSnapshotUnchanged(pairAAfterCancel, pairAAfterReplay))
		require.NoError(t, verifyReservationPairSnapshotUnchanged(pairBAfterCancel, pairBAfterReplay))

		// Explicitly replay refused RequestID B after A's confirmed cleanup (before any reuse):
		// must return the exact same typed refusal (409 + desktop_capacity_exhausted),
		// leave A & B reservation rows/timestamps unchanged (2/2/0), empty Inventory, used == 0.
		rReplayB := ie.create(t, "owner-1", CreateDesktopRequest{
			Name: "S1B-CompeteUnresolved", RequestID: "req-s1b-compete-unresolved",
		})
		replayBStatus := rReplayB.StatusCode
		replayBCode := decodeErrorCode(rReplayB)
		assert.Equal(t, http.StatusConflict, replayBStatus, "replay of refused competing Create B must return 409 Conflict")
		assert.Equal(t, "desktop_capacity_exhausted", replayBCode, "replay of refused competing Create B must return desktop_capacity_exhausted")
		cAfterReplayB, rAfterReplayB, hAfterReplayB := ie.ledger.snapshot()
		assert.Equal(t, 2, cAfterReplayB)
		assert.Equal(t, 2, rAfterReplayB)
		assert.Zero(t, hAfterReplayB)
		pairsAfterReplayB, err := loadDesktopReservationPairs(ctx, ie.ledger.client, ie.broker.ID)
		require.NoError(t, err)
		require.Len(t, pairsAfterReplayB, 2)
		pairAAfterReplayB, err := verifyDesktopReservationPair(pairsAfterReplayB, dID, ie.broker.ID, wantCPUMillis, wantMemMiB, true)
		require.NoError(t, err)
		pairBAfterReplayB, err := verifyDesktopReservationPair(pairsAfterReplayB, bID, ie.broker.ID, wantCPUMillis, wantMemMiB, true)
		require.NoError(t, err)
		require.NoError(t, verifyReservationPairSnapshotUnchanged(pairAAfterCancel, pairAAfterReplayB))
		require.NoError(t, verifyReservationPairSnapshotUnchanged(pairBAfterCancel, pairBAfterReplayB))
		invAfterReplayB, err := mp.Inventory(ctx)
		require.NoError(t, err)
		assert.Empty(t, invAfterReplayB, "replay of refused B must create zero workloads")
		usedAfterReplayB, _, _ := mgr.CapacitySnapshot()
		assert.Zero(t, usedAfterReplayB, "replay of refused B must leave broker used == 0")

		// Now verify missing/conflicting authority on a live desktop retains occupancy.
		mpClean := newProvider(t)
		mgr.Close()
		mgrClean := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
			BrokerID:           ie.broker.ID,
			TargetID:           "linux:" + ie.broker.ID,
			SupportedWorkloads: []string{"desktops"},
			EnabledWorkloads:   []string{"desktops"},
			MaxDesktops:        1,
			ManagementProvider: mpClean,
		})
		adapter.RegisterBroker(ie.broker.ID, mgrClean)
		_, err = ie.handler.ReconcileBroker(ctx, ie.broker.ID)
		require.NoError(t, err)

		rLive := ie.create(t, "owner-1", CreateDesktopRequest{Name: "S1B-Live", RequestID: "req-s1b-live4"})
		require.Equal(t, http.StatusCreated, rLive.StatusCode)
		liveID := stringID(t, decodeBody(t, rLive))
		liveRow, err := ie.st.GetDesktop(ctx, liveID)
		require.NoError(t, err)

		// Missing authority (OperationID omitted) -> quarantined, occupancy retained.
		adapter.setSelected(ie.broker.ID, false)
		repNoAuth, err := ie.handler.ReconcileBroker(ctx, ie.broker.ID)
		require.NoError(t, err)
		require.Len(t, repNoAuth.Outcomes, 1)
		assert.Equal(t, desktop.StateQuarantined, repNoAuth.Outcomes[0].State, "missing OperationID must quarantine workload")
		usedNoAuth, _, _ := mgrClean.CapacitySnapshot()
		assert.Equal(t, 1, usedNoAuth)

		// Conflicting OperationID on Delete -> rejected, occupancy retained.
		adapter.setSelected(ie.broker.ID, true)
		_, err = adapter.Manage(ctx, ie.broker.ID, desktop.ManagementCommand{
			Verb: desktop.VerbDelete, ProjectID: liveRow.ProjectID, DesktopID: liveRow.ID,
			AllocationID: liveRow.AllocationID, Incarnation: liveRow.Incarnation,
			Revision: liveRow.Revision + 1, OperationID: "op-wrong",
		})
		require.Error(t, err)
		usedWrongAuth, _, _ := mgrClean.CapacitySnapshot()
		assert.Equal(t, 1, usedWrongAuth)

		daemonChecks["cancelled_instance_id"] = cancelledCID
		daemonChecks["daemon_absent_before_reuse"] = cancelledAbsent
		daemonChecks["inventory_empty_after_cancel"] = len(invAfterCancel) == 0
		hubChecks["cancel_http_status"] = cResp.StatusCode
		hubChecks["cancel_error_code"] = cancelErrCode
		hubChecks["replay_http_status"] = rReplay.StatusCode
		hubChecks["replay_error_code"] = replayCode
		hubChecks["b_replay_http_status"] = replayBStatus
		hubChecks["b_replay_error_code"] = replayBCode
		hubChecks["competing_during_unresolved_status"] = competeUnresolvedStatus
		hubChecks["competing_during_unresolved_code"] = competeUnresolvedCode
		hubChecks["desktop_a_id"] = dID
		hubChecks["desktop_b_id"] = bID
		hubChecks["after_cancel_charges"] = charges
		hubChecks["after_cancel_releases"] = releases
		hubChecks["after_cancel_held"] = held
		hubChecks["missing_auth_state"] = string(repNoAuth.Outcomes[0].State)
		hubChecks["occupancy_retained_on_auth"] = usedNoAuth == 1 && usedWrongAuth == 1
	})

	// -------------------------------------------------------------------------
	// Fixture 5a (SEPARATE): Same-Label A->B Replacement BEFORE DestroyInstance
	// -------------------------------------------------------------------------
	t.Run("5a_same_label_replacement_before_destroy", func(t *testing.T) {
		daemonChecks := map[string]any{}
		hubChecks := map[string]any{}
		defer func() {
			cleanupFixture(t)
			recordFixture(t, "5a_same_label_replacement_before_destroy", "signed_hub_and_sqlite_ledger", daemonChecks, hubChecks)
		}()

		mp := newProvider(t)
		ie, mgr, _ := setupHubEnv(t, 1, mp)

		resp := ie.create(t, "owner-1", CreateDesktopRequest{Name: "S1B-A5a", RequestID: "req-s1b-5a"})
		require.Equal(t, http.StatusCreated, resp.StatusCode)
		dID := stringID(t, decodeBody(t, resp))
		row, err := ie.st.GetDesktop(ctx, dID)
		require.NoError(t, err)
		allocA, ok := mgr.GetByDesktopID(dID)
		require.True(t, ok)
		idA := allocA.InstanceID

		// Replace A with distinct B carrying identical logical labels BEFORE Delete.
		require.NoError(t, raw.forceRemoveChecked(ctx, idA))
		idB, err := raw.createRawServiceContainer(ctx, imageID, dockermgmt.ContainerName(runID, row.AllocationID), map[string]string{
			dockermgmt.LabelManaged:      "true",
			dockermgmt.LabelRunID:        runID,
			dockermgmt.LabelProjectID:    row.ProjectID,
			dockermgmt.LabelDesktopID:    row.ID,
			dockermgmt.LabelAllocationID: row.AllocationID,
			dockermgmt.LabelOperationID:  row.OperationID,
			dockermgmt.LabelIncarnation:  strconv.FormatInt(row.Incarnation, 10),
			dockermgmt.LabelName:         row.Name,
		})
		require.NoError(t, err)
		require.NotEqual(t, idA, idB)

		delStatus := ie.deleteDesktopHTTP(t, dID)
		assert.Equal(t, http.StatusServiceUnavailable, delStatus)
		bAlive := raw.isRunning(ctx, idB)
		assert.True(t, bAlive, "replacement B must remain alive (zero destruction of B)")
		used, _, rel := mgr.CapacitySnapshot()
		charges, releases, held := ie.ledger.snapshot()
		assert.Equal(t, 1, used)
		assert.Zero(t, rel)
		assert.Equal(t, 1, charges)
		assert.Zero(t, releases)
		assert.Equal(t, 1, held)

		rCompete := ie.create(t, "owner-1", CreateDesktopRequest{Name: "S1B-Compete5a", RequestID: "req-s1b-5a-compete"})
		competeStatus := rCompete.StatusCode
		_ = rCompete.Body.Close()
		assert.GreaterOrEqual(t, competeStatus, 400, "last slot must remain unavailable while B is alive")

		daemonChecks["id_a"] = idA
		daemonChecks["id_b"] = idB
		daemonChecks["b_alive_before_cleanup"] = bAlive
		hubChecks["delete_status"] = delStatus
		hubChecks["used"] = used
		hubChecks["charges"] = charges
		hubChecks["releases"] = releases
		hubChecks["held"] = held
		hubChecks["last_slot_compete_status"] = competeStatus
	})

	// -------------------------------------------------------------------------
	// Fixture 5b (SEPARATE): Same-Label A->B Replacement DURING DestroyInstance
	// -------------------------------------------------------------------------
	t.Run("5b_same_label_replacement_during_destroy", func(t *testing.T) {
		daemonChecks := map[string]any{}
		hubChecks := map[string]any{}
		defer func() {
			cleanupFixture(t)
			recordFixture(t, "5b_same_label_replacement_during_destroy", "signed_hub_and_sqlite_ledger", daemonChecks, hubChecks)
		}()

		baseMP := newProvider(t)
		var (
			idA        string
			idB        string
			swapErr    error
			targetSeen string
			swapOnce   sync.Once
			rowLabels  map[string]string
			rowAllocID string
		)

		hookedMP := &hookManagementProvider{
			ManagementProvider: baseMP,
			beforeDestroy: func(dctx context.Context, targetID string, _ desktop.ManagementInstanceIdentity) {
				swapOnce.Do(func() {
					targetSeen = targetID
					if rerr := raw.forceRemoveChecked(dctx, idA); rerr != nil {
						swapErr = rerr
						return
					}
					idB, swapErr = raw.createRawServiceContainer(dctx, imageID, dockermgmt.ContainerName(runID, rowAllocID), rowLabels)
				})
			},
		}
		ie, mgr, _ := setupHubEnv(t, 1, hookedMP)

		resp := ie.create(t, "owner-1", CreateDesktopRequest{Name: "S1B-A5b", RequestID: "req-s1b-5b"})
		require.Equal(t, http.StatusCreated, resp.StatusCode)
		dID := stringID(t, decodeBody(t, resp))
		row, err := ie.st.GetDesktop(ctx, dID)
		require.NoError(t, err)
		allocA, ok := mgr.GetByDesktopID(dID)
		require.True(t, ok)
		idA = allocA.InstanceID
		rowAllocID = row.AllocationID
		rowLabels = map[string]string{
			dockermgmt.LabelManaged:      "true",
			dockermgmt.LabelRunID:        runID,
			dockermgmt.LabelProjectID:    row.ProjectID,
			dockermgmt.LabelDesktopID:    row.ID,
			dockermgmt.LabelAllocationID: row.AllocationID,
			dockermgmt.LabelOperationID:  row.OperationID,
			dockermgmt.LabelIncarnation:  strconv.FormatInt(row.Incarnation, 10),
			dockermgmt.LabelName:         row.Name,
		}

		delStatus := ie.deleteDesktopHTTP(t, dID)
		require.NoError(t, swapErr, "A->B swap hook failed")
		assert.Equal(t, idA, targetSeen, "conditional destroy must target exact A only")
		assert.Equal(t, http.StatusServiceUnavailable, delStatus)
		require.NotEmpty(t, idB)
		require.NotEqual(t, idA, idB)
		bAlive := raw.isRunning(ctx, idB)
		assert.True(t, bAlive, "replacement B must remain alive (vanished A cannot settle B)")
		used, _, rel := mgr.CapacitySnapshot()
		charges, releases, held := ie.ledger.snapshot()
		assert.Equal(t, 1, used)
		assert.Zero(t, rel)
		assert.Equal(t, 1, charges)
		assert.Zero(t, releases)
		assert.Equal(t, 1, held)

		rCompete := ie.create(t, "owner-1", CreateDesktopRequest{Name: "S1B-Compete5b", RequestID: "req-s1b-5b-compete"})
		competeStatus := rCompete.StatusCode
		_ = rCompete.Body.Close()
		assert.GreaterOrEqual(t, competeStatus, 400, "last slot must remain unavailable while B is alive")

		daemonChecks["id_a"] = idA
		daemonChecks["id_b"] = idB
		daemonChecks["destroy_target_was_a"] = targetSeen == idA
		daemonChecks["b_alive_before_cleanup"] = bAlive
		hubChecks["delete_status"] = delStatus
		hubChecks["used"] = used
		hubChecks["charges"] = charges
		hubChecks["releases"] = releases
		hubChecks["held"] = held
		hubChecks["last_slot_compete_status"] = competeStatus
	})

	// -------------------------------------------------------------------------
	// Fixture 6 (SEPARATE): Unchanged-A Matched Teardown + Actual MaxDesktops=1 Reuse
	// -------------------------------------------------------------------------
	t.Run("6_matched_teardown_and_actual_last_slot_reuse", func(t *testing.T) {
		daemonChecks := map[string]any{}
		hubChecks := map[string]any{}
		defer func() {
			cleanupFixture(t)
			recordFixture(t, "6_matched_teardown_and_actual_last_slot_reuse", "signed_hub_and_sqlite_ledger", daemonChecks, hubChecks)
		}()

		mp := newProvider(t)
		ie, mgr, _ := setupHubEnv(t, 1, mp)

		resp1 := ie.create(t, "owner-1", CreateDesktopRequest{Name: "S1B-Reuse-1", RequestID: "req-s1b-6a"})
		require.Equal(t, http.StatusCreated, resp1.StatusCode)
		d1ID := stringID(t, decodeBody(t, resp1))
		alloc1, ok := mgr.GetByDesktopID(d1ID)
		require.True(t, ok)
		idA := alloc1.InstanceID

		// Matched teardown of unchanged A: verify exact daemon HTTP 404 absence.
		require.Equal(t, http.StatusOK, ie.deleteDesktopHTTP(t, d1ID))
		aAbsent, err := raw.isAbsent(ctx, idA)
		require.NoError(t, err)
		assert.True(t, aAbsent, "A must be HTTP 404 absent on Docker daemon after matched teardown")
		inv, err := mp.Inventory(ctx)
		require.NoError(t, err)
		assert.Empty(t, inv)
		usedAfterDel, _, relAfterDel := mgr.CapacitySnapshot()
		c1, r1, h1 := ie.ledger.snapshot()
		assert.Zero(t, usedAfterDel)
		assert.Equal(t, 1, relAfterDel)
		assert.Equal(t, 1, c1)
		assert.Equal(t, 1, r1)
		assert.Zero(t, h1)

		// Actual last-slot reuse on MaxDesktops=1 (alloc-2 succeeds BEFORE cleanup).
		resp2 := ie.create(t, "owner-1", CreateDesktopRequest{Name: "S1B-Reuse-2", RequestID: "req-s1b-6b"})
		require.Equal(t, http.StatusCreated, resp2.StatusCode)
		d2ID := stringID(t, decodeBody(t, resp2))
		alloc2, ok := mgr.GetByDesktopID(d2ID)
		require.True(t, ok)
		require.NotEqual(t, idA, alloc2.InstanceID)

		st2, err := mp.Inspect(ctx, alloc2.InstanceID)
		require.NoError(t, err)
		assert.True(t, st2.InteractiveAppRunning)
		usedReuse, _, _ := mgr.CapacitySnapshot()
		c2, r2, h2 := ie.ledger.snapshot()
		assert.Equal(t, 1, usedReuse)
		assert.Equal(t, 2, c2)
		assert.Equal(t, 1, r2)
		assert.Equal(t, 1, h2)

		daemonChecks["id_a_destroyed"] = idA
		daemonChecks["id_a_absent_404"] = aAbsent
		daemonChecks["id_reuse_created"] = alloc2.InstanceID
		daemonChecks["reuse_interactive_app_running"] = st2.InteractiveAppRunning
		hubChecks["after_delete_used"] = usedAfterDel
		hubChecks["after_delete_releases"] = r1
		hubChecks["after_delete_held"] = h1
		hubChecks["after_reuse_used"] = usedReuse
		hubChecks["after_reuse_charges"] = c2
		hubChecks["after_reuse_releases"] = r2
		hubChecks["after_reuse_held"] = h2
	})

	// Emit provisional structured fixture evidence. Final acceptance is NOT
	// certified here — it is enforced externally after t.Cleanup and the runner's
	// verified cleanup trap complete.
	report := map[string]any{
		"run_id":            runID,
		"image_id":          imageID,
		"expected_subtests": expectedSubtests,
		"fixtures":          fixtures,
	}
	rawReport, err := json.MarshalIndent(report, "", "  ")
	require.NoError(t, err)
	fmt.Printf("S1B_RESULT_JSON_BEGIN\n%s\nS1B_RESULT_JSON_END\n", string(rawReport))
}

// TestS1B_RunOccupantNamePrefixParityOffline verifies runContainerNamePrefix,
// listRunOccupants, and verifiedCleanup against actual dockermgmt.ContainerName
// outputs over a local Unix-socket mock Docker Engine (no Docker daemon needed).
func TestS1B_RunOccupantNamePrefixParityOffline(t *testing.T) {
	const testImage = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	newMockUnixEngine := func(t *testing.T, initial []daemonContainerRow) (string, *[]string, *sync.Mutex) {
		t.Helper()
		var mu sync.Mutex
		rows := append([]daemonContainerRow(nil), initial...)
		var deletes []string

		sockPath := filepath.Join(t.TempDir(), "docker.sock")
		ln, err := net.Listen("unix", sockPath)
		require.NoError(t, err)

		const apiPrefix = "/" + s1bDockerAPIVersion + "/containers/"
		srv := &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/"+s1bDockerAPIVersion+"/containers/json" && r.URL.Query().Get("all") == "true":
					_ = json.NewEncoder(w).Encode(rows)
				case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, apiPrefix) && r.URL.Query().Get("force") == "true" && r.URL.Query().Get("v") == "true":
					id := strings.TrimPrefix(r.URL.Path, apiPrefix)
					if !validFullContainerIDPattern.MatchString(id) {
						t.Errorf("unexpected non-64-hex delete path: %s", r.URL.Path)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					deletes = append(deletes, id)
					w.WriteHeader(http.StatusNoContent)
				case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, apiPrefix) && strings.HasSuffix(r.URL.Path, "/json"):
					id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, apiPrefix), "/json")
					for _, row := range rows {
						if row.ID == id {
							_ = json.NewEncoder(w).Encode(map[string]any{
								"Id":     row.ID,
								"Image":  row.Image,
								"Config": map[string]any{"Labels": row.Labels},
							})
							return
						}
					}
					w.WriteHeader(http.StatusNotFound)
				default:
					t.Errorf("unexpected mock docker request: %s %s (expected /%s/...)", r.Method, r.URL.Path, s1bDockerAPIVersion)
					w.WriteHeader(http.StatusNotFound)
				}
			}),
		}
		go func() { _ = srv.Serve(ln) }()
		t.Cleanup(func() {
			_ = srv.Close()
			_ = ln.Close()
		})
		return sockPath, &deletes, &mu
	}

	t.Run("prefix_parity_with_container_name", func(t *testing.T) {
		cases := []struct {
			name         string
			runID        string
			containerRun string
			withSlash    bool
			wantMatch    bool
		}{
			{
				name:         "real_cloud_build_uuid",
				runID:        "s1b-12345678-1234-4000-8000-123456789abc",
				containerRun: "s1b-12345678-1234-4000-8000-123456789abc",
				withSlash:    true,
				wantMatch:    true,
			},
			{
				name:         "exact_position_24_hyphen",
				runID:        "s1b-abcdefghijklmnopqrs-uvwx-yz",
				containerRun: "s1b-abcdefghijklmnopqrs-uvwx-yz",
				withSlash:    true,
				wantMatch:    true,
			},
			{
				name:         "short_id_le_24_chars",
				runID:        "s1b-abcd1234",
				containerRun: "s1b-abcd1234",
				withSlash:    false,
				wantMatch:    true,
			},
			{
				name:         "repeated_trailing_hyphens_at_24_boundary",
				runID:        "s1b-abcdefghijklmnopqr--uvwx",
				containerRun: "s1b-abcdefghijklmnopqr--uvwx",
				withSlash:    true,
				wantMatch:    true,
			},
			{
				name:         "unrelated_prefix_negative_control",
				runID:        "s1b-12345678-1234-4000-8000-123456789abc",
				containerRun: "s1b-other999999",
				withSlash:    true,
				wantMatch:    false,
			},
			{
				name:         "same_24_char_prefix_distinct_full_run_id_collision",
				runID:        "s1b-12345678-1234-4000-8000-bbbbbbbbbbbb",
				containerRun: "s1b-12345678-1234-4000-8000-aaaaaaaaaaaa",
				withSlash:    true,
				wantMatch:    true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cname := dockermgmt.ContainerName(tc.containerRun, "alloc-1")
				if tc.withSlash {
					cname = "/" + cname
				}
				foreignID := strings.Repeat("a", 64)
				sock, deletes, mu := newMockUnixEngine(t, []daemonContainerRow{{
					ID:     foreignID,
					Names:  []string{cname},
					Image:  testImage,
					Labels: map[string]string{}, // empty labels: prove match is strictly via name-prefix parity
				}})

				raw := newRawDockerHelper(sock, newOwnedIDLedger(""))
				occupants, err := raw.listRunOccupants(context.Background(), tc.runID)
				require.NoError(t, err)
				if tc.wantMatch {
					require.Len(t, occupants, 1, "expected name %q to match prefix %q", cname, runContainerNamePrefix(tc.runID))
					assert.Equal(t, foreignID, occupants[0].ID)
				} else {
					assert.Empty(t, occupants, "expected unrelated name %q not to match prefix %q", cname, runContainerNamePrefix(tc.runID))
				}

				mu.Lock()
				assert.Empty(t, *deletes, "listRunOccupants must never issue DELETE")
				mu.Unlock()
			})
		}
	})

	t.Run("preflight_and_cleanup_veto_without_deleting_foreign_occupant", func(t *testing.T) {
		// Distinct full run IDs sharing the exact same 24-char sanitized prefix.
		foreignRun := "s1b-12345678-1234-4000-8000-aaaaaaaaaaaa"
		ourRun := "s1b-12345678-1234-4000-8000-bbbbbbbbbbbb"
		foreignID := strings.Repeat("b", 64)
		foreignName := "/" + dockermgmt.ContainerName(foreignRun, "alloc-foreign")

		sock, deletes, mu := newMockUnixEngine(t, []daemonContainerRow{{
			ID:    foreignID,
			Names: []string{foreignName},
			Image: testImage,
			// Foreign container carries its own run label (not ourRun).
			Labels: map[string]string{
				dockermgmt.LabelManaged: "true",
				dockermgmt.LabelRunID:   foreignRun,
			},
		}})

		ledger := newOwnedIDLedger("")
		raw := newRawDockerHelper(sock, ledger)

		// 1. Preflight detects the colliding prefix and vetoes without deleting.
		pre, err := raw.listRunOccupants(context.Background(), ourRun)
		require.NoError(t, err)
		require.Len(t, pre, 1)
		assert.Equal(t, foreignID, pre[0].ID)

		// 2. Between-fixture / post-cleanup verifiedCleanup rejects unrecorded
		//    name-prefix occupant and issues ZERO DELETE calls.
		err = raw.verifiedCleanup(context.Background(), ourRun, testImage)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unrecorded/foreign container")

		mu.Lock()
		assert.Empty(t, *deletes, "foreign name-prefix occupant must NEVER be deleted")
		mu.Unlock()
	})
}

func jsonStringSlice(v any) []string {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func sliceContains(items []string, want string) bool {
	for _, it := range items {
		if it == want {
			return true
		}
	}
	return false
}

// TestS1B_DockerAPIVersionPreflightAndRouteControlsOffline verifies bounded
// same-socket /version bounds checking, redirect/oversize/null-inventory
// rejection, and exact /v1.41/ routing across rawDockerHelper and
// dockermgmt.Provider (including cold reconstruction) without a Docker daemon.
func TestS1B_DockerAPIVersionPreflightAndRouteControlsOffline(t *testing.T) {
	const testImage = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	startUnixMock := func(t *testing.T, handler http.HandlerFunc) (string, *int, *sync.Mutex) {
		t.Helper()
		var mu sync.Mutex
		mutatingCalls := 0
		sockPath := filepath.Join(t.TempDir(), "docker.sock")
		ln, err := net.Listen("unix", sockPath)
		require.NoError(t, err)
		srv := &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost || r.Method == http.MethodDelete || r.Method == http.MethodPut || r.Method == http.MethodPatch {
					mu.Lock()
					mutatingCalls++
					mu.Unlock()
				}
				handler(w, r)
			}),
		}
		go func() { _ = srv.Serve(ln) }()
		t.Cleanup(func() {
			_ = srv.Close()
			_ = ln.Close()
		})
		return sockPath, &mutatingCalls, &mu
	}

	t.Run("positive_version_bounds", func(t *testing.T) {
		cases := []struct {
			name   string
			minVer string
			maxVer string
		}{
			{name: "cloud_build_1.12_to_1.41", minVer: "1.12", maxVer: "1.41"},
			{name: "newer_daemon_1.24_to_1.47", minVer: "1.24", maxVer: "1.47"},
			{name: "exact_boundary_1.41_to_1.41", minVer: "1.41", maxVer: "1.41"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				sock, mutCalls, mu := startUnixMock(t, func(w http.ResponseWriter, r *http.Request) {
					assert.Equal(t, http.MethodGet, r.Method)
					assert.Equal(t, "/version", r.URL.Path)
					_ = json.NewEncoder(w).Encode(map[string]string{
						"MinAPIVersion": tc.minVer,
						"ApiVersion":    tc.maxVer,
					})
				})
				raw := newRawDockerHelper(sock, newOwnedIDLedger(""))
				require.NoError(t, raw.verifyDaemonAPIVersion(context.Background(), s1bDockerAPIVersion))
				mu.Lock()
				assert.Zero(t, *mutCalls)
				mu.Unlock()
			})
		}
	})

	t.Run("negative_version_bounds_and_transport_guards", func(t *testing.T) {
		const secretSentinel = "DO_NOT_LEAK_RAW_DAEMON_BODY_SENTINEL"
		cases := []struct {
			name    string
			handler http.HandlerFunc
		}{
			{
				name: "missing_min_api_version",
				handler: func(w http.ResponseWriter, _ *http.Request) {
					_, _ = w.Write([]byte(`{"ApiVersion":"1.41","Note":"` + secretSentinel + `"}`))
				},
			},
			{
				name: "missing_api_version",
				handler: func(w http.ResponseWriter, _ *http.Request) {
					_, _ = w.Write([]byte(`{"MinAPIVersion":"1.12","Note":"` + secretSentinel + `"}`))
				},
			},
			{
				name: "malformed_version_string",
				handler: func(w http.ResponseWriter, _ *http.Request) {
					_, _ = w.Write([]byte(`{"MinAPIVersion":"v1.12","ApiVersion":"1.41.0","Note":"` + secretSentinel + `"}`))
				},
			},
			{
				name: "inverted_bounds_1.45_to_1.40",
				handler: func(w http.ResponseWriter, _ *http.Request) {
					_, _ = w.Write([]byte(`{"MinAPIVersion":"1.45","ApiVersion":"1.40"}`))
				},
			},
			{
				name: "incompatible_max_1.12_to_1.40",
				handler: func(w http.ResponseWriter, _ *http.Request) {
					_, _ = w.Write([]byte(`{"MinAPIVersion":"1.12","ApiVersion":"1.40"}`))
				},
			},
			{
				name: "incompatible_min_1.42_to_1.47",
				handler: func(w http.ResponseWriter, _ *http.Request) {
					_, _ = w.Write([]byte(`{"MinAPIVersion":"1.42","ApiVersion":"1.47"}`))
				},
			},
			{
				name: "http_400_bad_request",
				handler: func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"message":"` + secretSentinel + `"}`))
				},
			},
			{
				name: "http_500_internal_error",
				handler: func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = w.Write([]byte(`{"message":"` + secretSentinel + `"}`))
				},
			},
			{
				name: "http_302_redirect_refused",
				handler: func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Location", "http://docker/v1.45/version")
					w.WriteHeader(http.StatusFound)
				},
			},
			{
				name: "oversized_limit_plus_one_body",
				handler: func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write(bytes.Repeat([]byte("a"), rawDockerMaxBodyBytes+1))
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				sock, mutCalls, mu := startUnixMock(t, tc.handler)
				raw := newRawDockerHelper(sock, newOwnedIDLedger(""))
				err := raw.verifyDaemonAPIVersion(context.Background(), s1bDockerAPIVersion)
				require.Error(t, err)
				assert.NotContains(t, err.Error(), secretSentinel, "error must not dump raw daemon body")
				mu.Lock()
				assert.Zero(t, *mutCalls, "negative preflight must perform zero mutating calls")
				mu.Unlock()
			})
		}

		t.Run("json_null_inventory_rejected", func(t *testing.T) {
			sock, mutCalls, mu := startUnixMock(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/"+s1bDockerAPIVersion+"/containers/json", r.URL.Path)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("null"))
			})
			raw := newRawDockerHelper(sock, newOwnedIDLedger(""))
			_, err := raw.listAllContainers(context.Background())
			require.Error(t, err)
			assert.Contains(t, err.Error(), "null")
			mu.Lock()
			assert.Zero(t, *mutCalls)
			mu.Unlock()
		})
	})

	t.Run("complete_v141_wire_contract_and_cold_recovery_without_relaunch", func(t *testing.T) {
		const (
			runID   = "s1b-12345678-1234-4000-8000-123456789abc"
			alloc1  = "alloc-wire-1"
			alloc2  = "alloc-wire-raw"
			cid1    = "1111111111111111111111111111111111111111111111111111111111111111"
			cid2    = "2222222222222222222222222222222222222222222222222222222222222222"
			wantVer = "/" + s1bDockerAPIVersion
		)
		name1 := dockermgmt.ContainerName(runID, alloc1)
		name2 := dockermgmt.ContainerName(runID, alloc2)

		encodeStdout := func(payload []byte) []byte {
			var buf bytes.Buffer
			hdr := make([]byte, 8)
			hdr[0] = 1
			binary.BigEndian.PutUint32(hdr[4:8], uint32(len(payload)))
			buf.Write(hdr)
			buf.Write(payload)
			return buf.Bytes()
		}

		type fakeCtr struct {
			id      string
			name    string
			image   string
			labels  map[string]string
			running bool
			footOn  bool
		}
		type fakeExec struct {
			cid    string
			user   string
			cmd    []string
			detach bool
		}

		var stateMu sync.Mutex
		ctrs := map[string]*fakeCtr{}
		byName := map[string]string{}
		execs := map[string]*fakeExec{}
		nextExec := 0
		counts := map[string]int{}

		sock, _, _ := startUnixMock(t, func(w http.ResponseWriter, r *http.Request) {
			stateMu.Lock()
			defer stateMu.Unlock()

			q := r.URL.Query()
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/version" && len(q) == 0:
				counts["version"]++
				_ = json.NewEncoder(w).Encode(map[string]string{
					"MinAPIVersion": "1.12",
					"ApiVersion":    "1.41",
				})

			case r.Method == http.MethodGet && r.URL.Path == wantVer+"/containers/json" && q.Get("all") == "true":
				var filterLabels []string
				if rawF := q.Get("filters"); rawF != "" {
					var f map[string][]string
					if err := json.Unmarshal([]byte(rawF), &f); err != nil {
						t.Errorf("invalid filters JSON: %q", rawF)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					filterLabels = f["label"]
					assert.Contains(t, filterLabels, dockermgmt.LabelManaged+"=true")
					assert.Contains(t, filterLabels, dockermgmt.LabelRunID+"="+runID)
					counts["list_filtered"]++
				} else {
					counts["list"]++
				}
				out := make([]map[string]any, 0, len(ctrs))
				for _, c := range ctrs {
					ok := true
					for _, kv := range filterLabels {
						k, v, _ := strings.Cut(kv, "=")
						if c.labels[k] != v {
							ok = false
							break
						}
					}
					if !ok {
						continue
					}
					st := "exited"
					if c.running {
						st = "running"
					}
					out = append(out, map[string]any{
						"Id":      c.id,
						"Names":   []string{"/" + c.name},
						"Image":   c.image,
						"ImageID": c.image,
						"State":   st,
						"Labels":  c.labels,
					})
				}
				_ = json.NewEncoder(w).Encode(out)

			case r.Method == http.MethodPost && r.URL.Path == wantVer+"/containers/create" && (q.Get("name") == name1 || q.Get("name") == name2):
				counts["create"]++
				cname := q.Get("name")
				if _, exists := byName[cname]; exists {
					w.WriteHeader(http.StatusConflict)
					_, _ = w.Write([]byte(`{"message":"conflict"}`))
					return
				}
				var req struct {
					Image  string            `json:"Image"`
					Labels map[string]string `json:"Labels"`
				}
				require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
				cid := cid1
				if cname == name2 {
					cid = cid2
				}
				ctrs[cid] = &fakeCtr{id: cid, name: cname, image: req.Image, labels: req.Labels}
				byName[cname] = cid
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]string{"Id": cid})

			case r.Method == http.MethodPost && (r.URL.Path == wantVer+"/containers/"+cid1+"/start" || r.URL.Path == wantVer+"/containers/"+cid2+"/start") && len(q) == 0:
				counts["start"]++
				cid := cid1
				if strings.Contains(r.URL.Path, cid2) {
					cid = cid2
				}
				if c := ctrs[cid]; c != nil {
					c.running = true
					w.WriteHeader(http.StatusNoContent)
					return
				}
				w.WriteHeader(http.StatusNotFound)

			case r.Method == http.MethodGet && (r.URL.Path == wantVer+"/containers/"+cid1+"/json" || r.URL.Path == wantVer+"/containers/"+cid2+"/json" || r.URL.Path == wantVer+"/containers/"+name1+"/json") && len(q) == 0:
				counts["inspect"]++
				key := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, wantVer+"/containers/"), "/json")
				c := ctrs[key]
				if c == nil {
					if id, ok := byName[key]; ok {
						c = ctrs[id]
					}
				}
				if c == nil {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Id":     c.id,
					"Image":  c.image,
					"Name":   "/" + c.name,
					"State":  map[string]any{"Running": c.running, "Status": "running"},
					"Config": map[string]any{"Image": c.image, "User": "10002:10002", "Labels": c.labels},
				})

			case r.Method == http.MethodPost && (r.URL.Path == wantVer+"/containers/"+cid1+"/exec" || r.URL.Path == wantVer+"/containers/"+cid2+"/exec") && len(q) == 0:
				counts["exec_create"]++
				cid := cid1
				if strings.Contains(r.URL.Path, cid2) {
					cid = cid2
				}
				var req struct {
					User string   `json:"User"`
					Cmd  []string `json:"Cmd"`
				}
				require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
				nextExec++
				eid := fmt.Sprintf("exec-%d", nextExec)
				execs[eid] = &fakeExec{cid: cid, user: req.User, cmd: req.Cmd}
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]string{"Id": eid})

			case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, wantVer+"/exec/") && strings.HasSuffix(r.URL.Path, "/start") && len(q) == 0:
				eid := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, wantVer+"/exec/"), "/start")
				ex := execs[eid]
				if ex == nil {
					t.Errorf("unknown exec start %s", eid)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				var sreq struct {
					Detach bool `json:"Detach"`
				}
				_ = json.NewDecoder(r.Body).Decode(&sreq)
				ex.detach = sreq.Detach
				c := ctrs[ex.cid]
				if sreq.Detach {
					counts["exec_start_detached"]++
					if c != nil && len(ex.cmd) > 0 && ex.cmd[0] == "/usr/bin/foot" {
						c.footOn = true
						counts["app_exec_launch"]++
					}
					w.WriteHeader(http.StatusOK)
					return
				}
				counts["exec_start_attached"]++
				var out []byte
				cmdJoined := strings.Join(ex.cmd, " ")
				switch {
				case strings.Contains(cmdJoined, `print("OK"`):
					out = []byte("OK\n")
				case strings.Contains(cmdJoined, "print(count)"):
					out = []byte("1\n")
				case ex.user == "10002:10002":
					nodes := []map[string]any{}
					if c != nil && c.footOn {
						nodes = append(nodes, map[string]any{
							"pid": 42, "app_id": "foot", "visible": true,
							"width": 1280, "height": 800,
							"uid_real": 10001, "uid_eff": 10001,
							"gid_real": 10003, "gid_eff": 10003, "state": "S",
						})
					}
					out, _ = json.Marshal(map[string]any{
						"display_ready": true, "sway_ipc_ok": true, "nodes": nodes,
					})
				case ex.user == "10001:10003":
					out, _ = json.Marshal(map[string]any{
						"procs": []map[string]any{{
							"pid": 42, "readable": true,
							"uid_real": 10001, "uid_eff": 10001, "state": "S",
							"exe": "/usr/bin/foot", "wayland_display": "/run/scion-wayland/wayland-1",
						}},
					})
				}
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(encodeStdout(out))

			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, wantVer+"/exec/") && strings.HasSuffix(r.URL.Path, "/json") && len(q) == 0:
				counts["exec_inspect"]++
				_ = json.NewEncoder(w).Encode(map[string]any{"ID": "ok", "Running": false, "ExitCode": 0})

			case r.Method == http.MethodDelete && (r.URL.Path == wantVer+"/containers/"+cid1 || r.URL.Path == wantVer+"/containers/"+cid2) && q.Get("force") == "true" && q.Get("v") == "true":
				counts["delete"]++
				cid := strings.TrimPrefix(r.URL.Path, wantVer+"/containers/")
				if c := ctrs[cid]; c != nil {
					delete(byName, c.name)
					delete(ctrs, cid)
				}
				w.WriteHeader(http.StatusNoContent)

			default:
				counts["unknown"]++
				t.Errorf("disallowed wire call: %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
				w.WriteHeader(http.StatusBadRequest)
			}
		})

		ctx := context.Background()
		ledger := newOwnedIDLedger("")
		raw := newRawDockerHelper(sock, ledger)

		// 1. Preflight /version + full list.
		require.NoError(t, raw.verifyDaemonAPIVersion(ctx, s1bDockerAPIVersion))
		occ, err := raw.listRunOccupants(ctx, runID)
		require.NoError(t, err)
		assert.Empty(t, occ)

		// 2. Fresh allocation via shared config factory (Create -> start -> exec -> inspect).
		mp1, err := dockermgmt.New(newS1BDockerMgmtConfig(runID, testImage, sock, func(id string) {
			require.NoError(t, ledger.recordReceipt(id))
		}, func(c *dockermgmt.Config) {
			c.PollInterval = 5 * time.Millisecond
		}))
		require.NoError(t, err)
		req1 := desktop.ManagementCreateRequest{
			OperationID: "op-wire-1", AllocationID: alloc1, Incarnation: 1,
			ProjectID: "proj-wire", DesktopID: "desk-wire-1", Name: "Wire1",
		}
		st1, err := mp1.Create(ctx, req1)
		require.NoError(t, err)
		assert.Equal(t, cid1, st1.InstanceID)
		assert.True(t, st1.InteractiveAppRunning)
		assert.True(t, ledger.has(cid1))

		// 3. Cold reconstruction on retained daemon state: Inventory + Inspect +
		//    exact retry (409 conflict observer) MUST recover WITHOUT relaunch.
		stateMu.Lock()
		startsBeforeCold := counts["start"]
		appExecsBeforeCold := counts["app_exec_launch"]
		stateMu.Unlock()

		mp2, err := dockermgmt.New(newS1BDockerMgmtConfig(runID, testImage, sock, func(id string) {
			t.Errorf("cold recovery must not record a new creation receipt (%s)", id)
		}, func(c *dockermgmt.Config) {
			c.PollInterval = 5 * time.Millisecond
		}))
		require.NoError(t, err)
		inv, err := mp2.Inventory(ctx)
		require.NoError(t, err)
		require.Len(t, inv, 1)
		assert.Equal(t, cid1, inv[0].InstanceID)
		stCold, err := mp2.Inspect(ctx, cid1)
		require.NoError(t, err)
		assert.True(t, stCold.InteractiveAppRunning)
		stRetry, err := mp2.Create(ctx, req1)
		require.NoError(t, err)
		assert.Equal(t, cid1, stRetry.InstanceID)

		stateMu.Lock()
		assert.Equal(t, startsBeforeCold, counts["start"], "cold recovery must not call start")
		assert.Equal(t, appExecsBeforeCold, counts["app_exec_launch"], "cold recovery must not relaunch foot")
		stateMu.Unlock()

		// 4. Exact-instance conditional DestroyInstance.
		require.NoError(t, mp2.DestroyInstance(ctx, cid1, desktop.ManagementInstanceIdentity{
			InstanceID: cid1, AllocationID: alloc1, DesktopID: "desk-wire-1",
			ProjectID: "proj-wire", Incarnation: 1, OperationID: "op-wire-1",
		}))

		// 5. Helper raw container create + countFootProcs + forceRemoveChecked.
		rawID, err := raw.createRawServiceContainer(ctx, testImage, name2, map[string]string{
			dockermgmt.LabelManaged: "true", dockermgmt.LabelRunID: runID,
		})
		require.NoError(t, err)
		assert.Equal(t, cid2, rawID)
		fc, err := raw.countFootProcs(ctx, rawID)
		require.NoError(t, err)
		assert.Equal(t, 1, fc)
		require.NoError(t, raw.forceRemoveChecked(ctx, rawID))

		// 6. Verify every required wire-contract operation was observed and zero unknown calls occurred.
		stateMu.Lock()
		defer stateMu.Unlock()
		for _, op := range []string{
			"version", "list", "list_filtered", "inspect", "create", "start",
			"exec_create", "exec_start_detached", "exec_start_attached", "exec_inspect", "delete",
		} {
			assert.Greater(t, counts[op], 0, "expected wire-contract operation %q to be exercised", op)
		}
		assert.Equal(t, 1, counts["app_exec_launch"], "exactly 1 detached foot launch across warm + cold recovery")
		assert.Zero(t, counts["unknown"], "zero unknown/off-contract wire calls permitted")
	})

	t.Run("sanitized_helper_errors_zero_sentinel_leak", func(t *testing.T) {
		const (
			delSentinel    = "SECRET_DELETE_DAEMON_BODY_991"
			execSentinel   = "SECRET_EXEC_DAEMON_BODY_992"
			createSentinel = "SECRET_CREATE_DAEMON_BODY_993"
			cid            = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		)
		var startCalled, execStartCalled int
		var mu sync.Mutex

		sock, _, _ := startUnixMock(t, func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case r.Method == http.MethodDelete && r.URL.Path == "/"+s1bDockerAPIVersion+"/containers/"+cid:
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"message":"` + delSentinel + `"}`))
			case r.Method == http.MethodPost && r.URL.Path == "/"+s1bDockerAPIVersion+"/containers/"+cid+"/exec":
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"message":"` + execSentinel + `"}`))
			case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/"+s1bDockerAPIVersion+"/exec/") && strings.HasSuffix(r.URL.Path, "/start"):
				execStartCalled++
				w.WriteHeader(http.StatusOK)
			case r.Method == http.MethodPost && r.URL.Path == "/"+s1bDockerAPIVersion+"/containers/create":
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"message":"` + createSentinel + `"}`))
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/start"):
				startCalled++
				w.WriteHeader(http.StatusNoContent)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		ctx := context.Background()
		ledger := newOwnedIDLedger("")
		raw := newRawDockerHelper(sock, ledger)

		// 1. forceRemoveChecked failure path.
		err := raw.forceRemoveChecked(ctx, cid)
		require.Error(t, err)
		assert.Equal(t, fmt.Sprintf("delete container %s returned status 500", cid), err.Error())
		assert.NotContains(t, err.Error(), delSentinel)

		// 2. runExec create failure path.
		_, err = raw.runExec(ctx, cid, "10002:10002", nil, []string{"/usr/bin/python3", "-c", "print(1)"}, false)
		require.Error(t, err)
		assert.Equal(t, "create exec returned status 500", err.Error())
		assert.NotContains(t, err.Error(), execSentinel)

		// 3. createRawServiceContainer failure path.
		_, err = raw.createRawServiceContainer(ctx, testImage, "scion-desktop-test-raw", map[string]string{})
		require.Error(t, err)
		assert.Equal(t, "create raw container returned status 500", err.Error())
		assert.NotContains(t, err.Error(), createSentinel)

		// Zero follow-on start calls and zero spurious creation receipts.
		mu.Lock()
		assert.Zero(t, startCalled, "failed create must not invoke container start")
		assert.Zero(t, execStartCalled, "failed exec create must not invoke exec start")
		mu.Unlock()
		assert.Empty(t, ledger.snapshot(), "failed create must not record a creation receipt")
	})
}

type dupCallerCtxKey struct{}

type recordedDockerCall struct {
	Caller    int
	Method    string
	Path      string
	QueryName string
	Status    int
}

// statusRecordingTransport is a test-only pass-through Unix-socket RoundTripper
// recording strictly {caller, method, path, queryName, status} with zero replay,
// zero raw body logging, and unchanged request deadlines.
type statusRecordingTransport struct {
	base    http.RoundTripper
	mu      sync.Mutex
	records []recordedDockerCall
}

func newUnixStatusRecordingTransport(socketPath string) *statusRecordingTransport {
	if socketPath == "" {
		socketPath = "/var/run/docker.sock"
	}
	dialer := &net.Dialer{}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socketPath)
		},
	}
	return &statusRecordingTransport{base: tr}
}

func (t *statusRecordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	caller := -1
	if v, ok := req.Context().Value(dupCallerCtxKey{}).(int); ok {
		caller = v
	}
	resp, err := t.base.RoundTrip(req)
	status := 0
	if resp != nil {
		status = resp.StatusCode
	}
	t.mu.Lock()
	t.records = append(t.records, recordedDockerCall{
		Caller:    caller,
		Method:    req.Method,
		Path:      req.URL.Path,
		QueryName: req.URL.Query().Get("name"),
		Status:    status,
	})
	t.mu.Unlock()
	return resp, err
}

func (t *statusRecordingTransport) snapshot() []recordedDockerCall {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]recordedDockerCall, len(t.records))
	copy(out, t.records)
	return out
}

// verifyConcurrentDuplicateOutcomes enforces the Fixture 2d concurrent-duplicate
// contract independent of caller index (0 vs 1):
//   - Exactly one creating winner (POST /v1.41/containers/create?name=<expectedName> -> 201)
//     returning err == nil, valid 64-hex InstanceID, and mapped readiness.
//   - Exactly one app dispatch total (appDispatchCount == 1).
//   - The conflict observer never calls container start or DELETE, and returns either:
//     (a) err == nil with the exact same InstanceID, OR
//     (b) ErrProviderUnconfirmed corroborated by POST .../create?name=<expectedName> -> 409
//     followed in order by GET /v1.41/containers/<expectedName>/json -> 404.
func verifyConcurrentDuplicateOutcomes(
	expectedName string,
	res [2]desktop.ManagementInstanceStatus,
	errs [2]error,
	calls []recordedDockerCall,
	appDispatchCount int,
) (winnerID string, observerMode string, err error) {
	if appDispatchCount != 1 {
		return "", "", fmt.Errorf("expected exactly 1 app dispatch across concurrent Create, got %d", appDispatchCount)
	}

	createPath := "/" + s1bDockerAPIVersion + "/containers/create"
	inspectNamePath := "/" + s1bDockerAPIVersion + "/containers/" + url.PathEscape(expectedName) + "/json"

	winners := map[int]bool{}
	for _, c := range calls {
		if c.Caller != 0 && c.Caller != 1 {
			continue
		}
		if c.Method == http.MethodPost && c.Path == createPath && c.QueryName == expectedName && c.Status == http.StatusCreated {
			winners[c.Caller] = true
		}
	}
	if len(winners) != 1 {
		return "", "", fmt.Errorf("expected exactly 1 caller with 201 create for %q, got %d", expectedName, len(winners))
	}
	var winnerIdx, observerIdx int
	for idx := range winners {
		winnerIdx = idx
	}
	observerIdx = 1 - winnerIdx

	if errs[winnerIdx] != nil {
		return "", "", fmt.Errorf("creating winner caller %d returned error: %v", winnerIdx, errs[winnerIdx])
	}
	if !validFullContainerIDPattern.MatchString(res[winnerIdx].InstanceID) {
		return "", "", fmt.Errorf("creating winner caller %d returned invalid instance ID %q", winnerIdx, res[winnerIdx].InstanceID)
	}
	if !res[winnerIdx].InteractiveAppRunning {
		return "", "", fmt.Errorf("creating winner caller %d did not reach mapped InteractiveAppRunning", winnerIdx)
	}
	winnerID = res[winnerIdx].InstanceID

	// Observer must never start or delete a container, and must observe 409 on create.
	saw409 := false
	sawSameName404After409 := false
	for _, c := range calls {
		if c.Caller != observerIdx {
			continue
		}
		if c.Method == http.MethodPost && strings.Contains(c.Path, "/containers/") && strings.HasSuffix(c.Path, "/start") {
			return "", "", fmt.Errorf("conflict observer caller %d illegally invoked container start (%s)", observerIdx, c.Path)
		}
		if c.Method == http.MethodDelete {
			return "", "", fmt.Errorf("conflict observer caller %d illegally invoked DELETE (%s)", observerIdx, c.Path)
		}
		if c.Method == http.MethodPost && c.Path == createPath && c.QueryName == expectedName && c.Status == http.StatusConflict {
			saw409 = true
		} else if saw409 && c.Method == http.MethodGet && c.Path == inspectNamePath && c.Status == http.StatusNotFound {
			sawSameName404After409 = true
		}
	}
	if !saw409 {
		return "", "", fmt.Errorf("conflict observer caller %d missing corroborated 409 create for %q", observerIdx, expectedName)
	}

	if errs[observerIdx] == nil {
		if res[observerIdx].InstanceID != winnerID {
			return "", "", fmt.Errorf("conflict observer caller %d returned mismatched instance ID %q (winner %q)", observerIdx, res[observerIdx].InstanceID, winnerID)
		}
		return winnerID, "conflict_inspect_recovered", nil
	}

	if !errors.Is(errs[observerIdx], desktop.ErrProviderUnconfirmed) {
		return "", "", fmt.Errorf("conflict observer caller %d returned non-ErrProviderUnconfirmed error: %v", observerIdx, errs[observerIdx])
	}
	if !sawSameName404After409 {
		return "", "", fmt.Errorf("conflict observer caller %d returned ErrProviderUnconfirmed without corroborated 409 -> same-name 404 (%s)", observerIdx, inspectNamePath)
	}
	return winnerID, "conflict_409_then_same_name_404", nil
}

type desktopReservationPair struct {
	DesktopID   string
	ResourceID  string
	BrokerID    string
	CPURowID    string
	CPUReserved int64
	CPUReleased *time.Time
	MemRowID    string
	MemReserved int64
	MemReleased *time.Time
}

func loadDesktopReservationPairs(ctx context.Context, client *ent.Client, brokerID string) (map[string]desktopReservationPair, error) {
	rows, err := client.UsageReservation.Query().
		Where(
			usagereservation.ResourceIDHasPrefix("desktop:"),
			usagereservation.ScopeID(brokerID),
		).
		WithLimitDefinition().
		All(ctx)
	if err != nil {
		return nil, err
	}
	pairs := make(map[string]desktopReservationPair)
	for _, r := range rows {
		if r.Edges.LimitDefinition == nil {
			return nil, fmt.Errorf("reservation %s missing LimitDefinition edge", r.ID)
		}
		deskID := strings.TrimPrefix(r.ResourceID, "desktop:")
		p := pairs[deskID]
		p.DesktopID = deskID
		p.ResourceID = r.ResourceID
		p.BrokerID = r.ScopeID
		switch r.Edges.LimitDefinition.Name {
		case store.LimitBrokerBudgetCPUMillis:
			if p.CPURowID != "" {
				return nil, fmt.Errorf("duplicate CPU reservation row for %s", r.ResourceID)
			}
			p.CPURowID = r.ID.String()
			p.CPUReserved = r.Reserved
			p.CPUReleased = r.ReleasedAt
		case store.LimitBrokerBudgetMemoryMiB:
			if p.MemRowID != "" {
				return nil, fmt.Errorf("duplicate memory reservation row for %s", r.ResourceID)
			}
			p.MemRowID = r.ID.String()
			p.MemReserved = r.Reserved
			p.MemReleased = r.ReleasedAt
		default:
			return nil, fmt.Errorf("unexpected limit definition %q for %s", r.Edges.LimitDefinition.Name, r.ResourceID)
		}
		pairs[deskID] = p
	}
	return pairs, nil
}

func verifyDesktopReservationPair(
	pairs map[string]desktopReservationPair,
	desktopID, wantBrokerID string,
	wantCPU, wantMem int64,
	wantReleased bool,
) (desktopReservationPair, error) {
	p, ok := pairs[desktopID]
	if !ok {
		return desktopReservationPair{}, fmt.Errorf("missing reservation pair for desktop %s", desktopID)
	}
	if p.BrokerID != wantBrokerID {
		return desktopReservationPair{}, fmt.Errorf("desktop %s broker mismatch: got %q want %q", desktopID, p.BrokerID, wantBrokerID)
	}
	if p.CPURowID == "" || p.MemRowID == "" {
		return desktopReservationPair{}, fmt.Errorf("desktop %s incomplete reservation pair (cpu=%q mem=%q)", desktopID, p.CPURowID, p.MemRowID)
	}
	if p.CPUReserved != wantCPU || p.MemReserved != wantMem {
		return desktopReservationPair{}, fmt.Errorf("desktop %s reserved mismatch: got cpu=%d mem=%d want cpu=%d mem=%d", desktopID, p.CPUReserved, p.MemReserved, wantCPU, wantMem)
	}
	cpuRel := p.CPUReleased != nil
	memRel := p.MemReleased != nil
	if cpuRel != wantReleased || memRel != wantReleased {
		return desktopReservationPair{}, fmt.Errorf("desktop %s release state mismatch: got cpu_released=%v mem_released=%v want %v", desktopID, cpuRel, memRel, wantReleased)
	}
	return p, nil
}

func equalTimePtr(a, b *time.Time) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.Equal(*b)
}

func verifyReservationPairSnapshotUnchanged(before, after desktopReservationPair) error {
	if before.DesktopID != after.DesktopID ||
		before.ResourceID != after.ResourceID ||
		before.BrokerID != after.BrokerID ||
		before.CPURowID != after.CPURowID ||
		before.MemRowID != after.MemRowID ||
		before.CPUReserved != after.CPUReserved ||
		before.MemReserved != after.MemReserved ||
		!equalTimePtr(before.CPUReleased, after.CPUReleased) ||
		!equalTimePtr(before.MemReleased, after.MemReleased) {
		return fmt.Errorf("reservation pair drifted for desktop %s", before.DesktopID)
	}
	return nil
}

func verifyReservationPairRowContinuity(before, after desktopReservationPair, wantTransitionToReleased bool) error {
	if before.DesktopID != after.DesktopID ||
		before.ResourceID != after.ResourceID ||
		before.BrokerID != after.BrokerID ||
		before.CPURowID != after.CPURowID ||
		before.MemRowID != after.MemRowID ||
		before.CPUReserved != after.CPUReserved ||
		before.MemReserved != after.MemReserved {
		return fmt.Errorf("reservation row identity changed for desktop %s (cpu %s->%s, mem %s->%s)",
			before.DesktopID, before.CPURowID, after.CPURowID, before.MemRowID, after.MemRowID)
	}
	if before.CPUReleased != nil || before.MemReleased != nil {
		return fmt.Errorf("expected unreleased before-state for desktop %s", before.DesktopID)
	}
	if wantTransitionToReleased {
		if after.CPUReleased == nil || after.MemReleased == nil {
			return fmt.Errorf("expected both CPU and memory rows released for desktop %s", before.DesktopID)
		}
	} else {
		if after.CPUReleased != nil || after.MemReleased != nil {
			return fmt.Errorf("expected both CPU and memory rows still unreleased for desktop %s", before.DesktopID)
		}
	}
	return nil
}

// TestS1B_ConcurrentDuplicateAttributionOffline exercises verifyConcurrentDuplicateOutcomes
// without Docker across both winner orders, both legal observer modes, and negative controls.
func TestS1B_ConcurrentDuplicateAttributionOffline(t *testing.T) {
	const (
		cid        = "1111111111111111111111111111111111111111111111111111111111111111"
		cname      = "scion-desktop-s1b-test-alloc-dup-abcdef123456"
		createPath = "/" + s1bDockerAPIVersion + "/containers/create"
		inspPath   = "/" + s1bDockerAPIVersion + "/containers/" + cname + "/json"
	)
	healthy := desktop.ManagementInstanceStatus{
		InstanceID: cid, Present: true, Running: true,
		NonRootApp: true, ProtectedDisplayReady: true, InteractiveAppRunning: true,
	}

	for _, winnerIdx := range []int{0, 1} {
		obsIdx := 1 - winnerIdx
		t.Run(fmt.Sprintf("winner_%d_observer_recovers_200", winnerIdx), func(t *testing.T) {
			var res [2]desktop.ManagementInstanceStatus
			var errs [2]error
			res[winnerIdx] = healthy
			res[obsIdx] = healthy
			calls := []recordedDockerCall{
				{Caller: winnerIdx, Method: http.MethodPost, Path: createPath, QueryName: cname, Status: http.StatusCreated},
				{Caller: obsIdx, Method: http.MethodPost, Path: createPath, QueryName: cname, Status: http.StatusConflict},
				{Caller: obsIdx, Method: http.MethodGet, Path: inspPath, Status: http.StatusOK},
			}
			gotID, mode, err := verifyConcurrentDuplicateOutcomes(cname, res, errs, calls, 1)
			require.NoError(t, err)
			assert.Equal(t, cid, gotID)
			assert.Equal(t, "conflict_inspect_recovered", mode)
		})

		t.Run(fmt.Sprintf("winner_%d_observer_corroborated_409_then_404", winnerIdx), func(t *testing.T) {
			var res [2]desktop.ManagementInstanceStatus
			var errs [2]error
			res[winnerIdx] = healthy
			errs[obsIdx] = fmt.Errorf("%w: inspect conflicting container: status 404", desktop.ErrProviderUnconfirmed)
			calls := []recordedDockerCall{
				{Caller: winnerIdx, Method: http.MethodPost, Path: createPath, QueryName: cname, Status: http.StatusCreated},
				{Caller: obsIdx, Method: http.MethodPost, Path: createPath, QueryName: cname, Status: http.StatusConflict},
				{Caller: obsIdx, Method: http.MethodGet, Path: inspPath, Status: http.StatusNotFound},
			}
			gotID, mode, err := verifyConcurrentDuplicateOutcomes(cname, res, errs, calls, 1)
			require.NoError(t, err)
			assert.Equal(t, cid, gotID)
			assert.Equal(t, "conflict_409_then_same_name_404", mode)
		})
	}

	t.Run("negative_controls_rejected", func(t *testing.T) {
		baseRes := [2]desktop.ManagementInstanceStatus{healthy, {}}
		baseErrs := [2]error{nil, fmt.Errorf("%w: inspect", desktop.ErrProviderUnconfirmed)}

		// 1. 409 -> 500 (not 404) rejected.
		_, _, err := verifyConcurrentDuplicateOutcomes(cname, baseRes, baseErrs, []recordedDockerCall{
			{Caller: 0, Method: http.MethodPost, Path: createPath, QueryName: cname, Status: http.StatusCreated},
			{Caller: 1, Method: http.MethodPost, Path: createPath, QueryName: cname, Status: http.StatusConflict},
			{Caller: 1, Method: http.MethodGet, Path: inspPath, Status: http.StatusInternalServerError},
		}, 1)
		require.Error(t, err)

		// 2. Mismatched inspect name rejected.
		_, _, err = verifyConcurrentDuplicateOutcomes(cname, baseRes, baseErrs, []recordedDockerCall{
			{Caller: 0, Method: http.MethodPost, Path: createPath, QueryName: cname, Status: http.StatusCreated},
			{Caller: 1, Method: http.MethodPost, Path: createPath, QueryName: cname, Status: http.StatusConflict},
			{Caller: 1, Method: http.MethodGet, Path: "/" + s1bDockerAPIVersion + "/containers/wrong-name/json", Status: http.StatusNotFound},
		}, 1)
		require.Error(t, err)

		// 3. Missing 409 corroboration rejected.
		_, _, err = verifyConcurrentDuplicateOutcomes(cname, baseRes, baseErrs, []recordedDockerCall{
			{Caller: 0, Method: http.MethodPost, Path: createPath, QueryName: cname, Status: http.StatusCreated},
			{Caller: 1, Method: http.MethodGet, Path: inspPath, Status: http.StatusNotFound},
		}, 1)
		require.Error(t, err)

		// 4. Duplicate app launch (appDispatchCount == 2) rejected.
		_, _, err = verifyConcurrentDuplicateOutcomes(cname, [2]desktop.ManagementInstanceStatus{healthy, healthy}, [2]error{}, []recordedDockerCall{
			{Caller: 0, Method: http.MethodPost, Path: createPath, QueryName: cname, Status: http.StatusCreated},
			{Caller: 1, Method: http.MethodPost, Path: createPath, QueryName: cname, Status: http.StatusConflict},
		}, 2)
		require.Error(t, err)

		// 5. Observer issuing container start rejected.
		_, _, err = verifyConcurrentDuplicateOutcomes(cname, [2]desktop.ManagementInstanceStatus{healthy, healthy}, [2]error{}, []recordedDockerCall{
			{Caller: 0, Method: http.MethodPost, Path: createPath, QueryName: cname, Status: http.StatusCreated},
			{Caller: 1, Method: http.MethodPost, Path: createPath, QueryName: cname, Status: http.StatusConflict},
			{Caller: 1, Method: http.MethodPost, Path: "/" + s1bDockerAPIVersion + "/containers/" + cid + "/start", Status: http.StatusNoContent},
		}, 1)
		require.Error(t, err)
	})
}

// TestS1B_SQLiteReservationAttributionOffline exercises real SQLite
// UsageReservation A/B pair attribution and negative controls (swapped release,
// partial CPU/memory pair release, and replay timestamp drift) without Docker.
func TestS1B_SQLiteReservationAttributionOffline(t *testing.T) {
	ctx := context.Background()
	ie := newIntentEnv(t, 1)

	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce, relOnce sync.Once
	unblock := func() { relOnce.Do(func() { close(release) }) }
	defer unblock()

	mgmtProv := newHubMgmtProvider()
	mgmtProv.onCreate = func(desktop.ManagementCreateRequest) {
		enterOnce.Do(func() {
			close(entered)
			<-release
		})
	}
	mgr := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID: ie.broker.ID, TargetID: "linux:" + ie.broker.ID,
		SupportedWorkloads: []string{"desktops"}, EnabledWorkloads: []string{"desktops"},
		MaxDesktops: 1, ManagementProvider: mgmtProv,
	})
	adapter := newControlledDualModeAdapter(ie.adapter)
	adapter.RegisterBroker(ie.broker.ID, mgr)
	adapter.setSelected(ie.broker.ID, true)
	ie.deps.setAdapter(adapter)
	_, err := ie.handler.ReconcileBroker(ctx, ie.broker.ID)
	require.NoError(t, err)

	createCh := make(chan *http.Response, 1)
	go func() {
		createCh <- ie.create(t, "owner-1", CreateDesktopRequest{Name: "A", RequestID: "req-off-a"})
	}()
	<-entered

	rows, err := ie.st.ListDesktopsByBroker(ctx, ie.broker.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	idA := rows[0].ID

	intentA, err := ie.st.GetDesktopCreateIntent(ctx, ie.proj.ID, store.DesktopPrincipalHuman, "owner-1", "req-off-a")
	require.NoError(t, err)
	require.Equal(t, idA, intentA.DesktopID)

	pairsPre, err := loadDesktopReservationPairs(ctx, ie.ledger.client, ie.broker.ID)
	require.NoError(t, err)
	require.Len(t, pairsPre, 1)
	pairAPre, err := verifyDesktopReservationPair(pairsPre, idA, ie.broker.ID, 1000, 2048, false)
	require.NoError(t, err)

	// Competing B hits 409 desktop_capacity_exhausted; B released, A unreleased.
	rB := ie.create(t, "owner-1", CreateDesktopRequest{Name: "B", RequestID: "req-off-b"})
	assert.Equal(t, http.StatusConflict, rB.StatusCode)
	assert.Equal(t, "desktop_capacity_exhausted", decodeErrorCode(rB))

	intentB, err := ie.st.GetDesktopCreateIntent(ctx, ie.proj.ID, store.DesktopPrincipalHuman, "owner-1", "req-off-b")
	require.NoError(t, err)
	require.NotEmpty(t, intentB.DesktopID)
	require.NotEqual(t, idA, intentB.DesktopID)
	idB := intentB.DesktopID

	pairsMid, err := loadDesktopReservationPairs(ctx, ie.ledger.client, ie.broker.ID)
	require.NoError(t, err)
	require.Len(t, pairsMid, 2)

	pairA, err := verifyDesktopReservationPair(pairsMid, idA, ie.broker.ID, 1000, 2048, false)
	require.NoError(t, err)
	require.NoError(t, verifyReservationPairRowContinuity(pairAPre, pairA, false))
	pairB, err := verifyDesktopReservationPair(pairsMid, idB, ie.broker.ID, 1000, 2048, true)
	require.NoError(t, err)

	// Negative control 1: swapped release (asserting A released / B unreleased) MUST fail.
	_, err = verifyDesktopReservationPair(pairsMid, idA, ie.broker.ID, 1000, 2048, true)
	require.Error(t, err)
	_, err = verifyDesktopReservationPair(pairsMid, idB, ie.broker.ID, 1000, 2048, false)
	require.Error(t, err)

	// Negative control 2: substituted B resource key (wrong intentB.DesktopID at equal counts) MUST fail.
	_, err = verifyDesktopReservationPair(pairsMid, "substituted-desktop-b-id", ie.broker.ID, 1000, 2048, true)
	require.Error(t, err)

	// Negative control 3: partial pair (only CPU released, memory still held) MUST fail both checks.
	now := time.Now().UTC()
	partial := map[string]desktopReservationPair{
		idA: {
			DesktopID: idA, ResourceID: "desktop:" + idA, BrokerID: ie.broker.ID,
			CPURowID: pairA.CPURowID, CPUReserved: 1000, CPUReleased: &now,
			MemRowID: pairA.MemRowID, MemReserved: 2048, MemReleased: nil,
		},
	}
	_, err = verifyDesktopReservationPair(partial, idA, ie.broker.ID, 1000, 2048, true)
	require.Error(t, err)
	_, err = verifyDesktopReservationPair(partial, idA, ie.broker.ID, 1000, 2048, false)
	require.Error(t, err)

	// Negative control 4: changed A row ID between pre -> mid -> cancel at equal counts MUST fail.
	changedMid := pairA
	changedMid.CPURowID = "mutated-cpu-row-id"
	require.Error(t, verifyReservationPairRowContinuity(pairAPre, changedMid, false))

	changedCancel := pairA
	changedCancel.MemRowID = "mutated-mem-row-id"
	changedCancel.CPUReleased = &now
	changedCancel.MemReleased = &now
	require.Error(t, verifyReservationPairRowContinuity(pairA, changedCancel, true))

	// Cancel A while blocked -> verify mid -> cancel row continuity + A & B replay immutability.
	delCh := make(chan int, 1)
	go func() { delCh <- ie.deleteDesktopHTTP(t, idA) }()
	require.Eventually(t, func() bool {
		cur, gerr := ie.st.GetDesktop(ctx, idA)
		return gerr == nil && cur.DeletedAt != nil
	}, 5*time.Second, 10*time.Millisecond)
	unblock()
	rA := <-createCh
	assert.Equal(t, http.StatusGone, rA.StatusCode)
	assert.Equal(t, ErrCodeDesktopDeleted, decodeErrorCode(rA))
	assert.Equal(t, http.StatusOK, <-delCh)

	pairsCancel, err := loadDesktopReservationPairs(ctx, ie.ledger.client, ie.broker.ID)
	require.NoError(t, err)
	require.Len(t, pairsCancel, 2)
	pairACancel, err := verifyDesktopReservationPair(pairsCancel, idA, ie.broker.ID, 1000, 2048, true)
	require.NoError(t, err)
	require.NoError(t, verifyReservationPairRowContinuity(pairA, pairACancel, true))
	pairBCancel, err := verifyDesktopReservationPair(pairsCancel, idB, ie.broker.ID, 1000, 2048, true)
	require.NoError(t, err)
	require.NoError(t, verifyReservationPairSnapshotUnchanged(pairB, pairBCancel))

	// Replay A and replay B: both must preserve exact rows & timestamps (2/2/0).
	rReplayA := ie.create(t, "owner-1", CreateDesktopRequest{Name: "A", RequestID: "req-off-a"})
	assert.Equal(t, http.StatusGone, rReplayA.StatusCode)
	assert.Equal(t, ErrCodeDesktopDeleted, decodeErrorCode(rReplayA))

	rReplayB := ie.create(t, "owner-1", CreateDesktopRequest{Name: "B", RequestID: "req-off-b"})
	assert.Equal(t, http.StatusConflict, rReplayB.StatusCode)
	assert.Equal(t, "desktop_capacity_exhausted", decodeErrorCode(rReplayB))

	pairsAfterReplays, err := loadDesktopReservationPairs(ctx, ie.ledger.client, ie.broker.ID)
	require.NoError(t, err)
	require.Len(t, pairsAfterReplays, 2)
	require.NoError(t, verifyReservationPairSnapshotUnchanged(pairACancel, pairsAfterReplays[idA]))
	require.NoError(t, verifyReservationPairSnapshotUnchanged(pairBCancel, pairsAfterReplays[idB]))

	// Negative control 5: replay drift (row ID or ReleasedAt timestamp change on A or B) MUST fail.
	driftedA := pairACancel
	driftedA.CPURowID = "recreated-row-on-replay"
	require.Error(t, verifyReservationPairSnapshotUnchanged(pairACancel, driftedA))

	driftedB := pairBCancel
	later := pairBCancel.CPUReleased.Add(time.Second)
	driftedB.CPUReleased = &later
	require.Error(t, verifyReservationPairSnapshotUnchanged(pairBCancel, driftedB))
}
