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
	"encoding/json"
	"fmt"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
)

const (
	serviceUserSpec        = "10002:10002"
	appUserSpec            = "10001:10003"
	displayGroupGID        = 10003
	appExpectedUID         = 10001
	protectedDisplayAlias  = "/run/scion-wayland/wayland-1"
	protectedDisplaySocket = "/run/user/10002/wayland-1"
	expectedAppExecutable  = "/usr/bin/foot"
	expectedAppID          = "foot"
)

// serviceInspectScript runs read-only as 10002:10002 inside the target
// container. It checks the protected Wayland display alias (socket, mode 0660,
// gid 10003, hardlink inode match with /run/user/10002/wayland-1), queries
// /usr/bin/swaymsg -t get_tree over the private 10002 IPC socket, and reads
// world-readable /proc/<pid>/status for each mapped window node.
const serviceInspectScript = `
import glob, json, os, stat, subprocess, sys

alias_path = "/run/scion-wayland/wayland-1"
real_path = "/run/user/10002/wayland-1"
out = {
    "display_ready": False,
    "sway_ipc_ok": False,
    "nodes": [],
}

try:
    ast = os.stat(alias_path)
    rst = os.stat(real_path)
    if (
        stat.S_ISSOCK(ast.st_mode)
        and stat.S_IMODE(ast.st_mode) == 0o660
        and ast.st_gid == 10003
        and (ast.st_dev, ast.st_ino) == (rst.st_dev, rst.st_ino)
    ):
        out["display_ready"] = True
except OSError:
    pass

socks = sorted(glob.glob("/run/user/10002/sway-ipc.*.sock"))
if socks:
    try:
        proc = subprocess.run(
            ["/usr/bin/swaymsg", "-s", socks[0], "-t", "get_tree"],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            timeout=5.0,
            check=False,
        )
        if proc.returncode == 0 and proc.stdout.strip():
            tree = json.loads(proc.stdout)
            out["sway_ipc_ok"] = True

            def read_status(pid):
                info = {"uid_real": -1, "uid_eff": -1, "gid_real": -1, "gid_eff": -1, "state": ""}
                try:
                    with open(f"/proc/{pid}/status", "r", encoding="utf-8") as fh:
                        for line in fh:
                            if line.startswith("Uid:"):
                                parts = line.split()[1:]
                                if len(parts) >= 2:
                                    info["uid_real"] = int(parts[0])
                                    info["uid_eff"] = int(parts[1])
                            elif line.startswith("Gid:"):
                                parts = line.split()[1:]
                                if len(parts) >= 2:
                                    info["gid_real"] = int(parts[0])
                                    info["gid_eff"] = int(parts[1])
                            elif line.startswith("State:"):
                                parts = line.split()
                                if len(parts) >= 2:
                                    info["state"] = parts[1][:1]
                except OSError:
                    pass
                return info

            def walk(node):
                if not isinstance(node, dict):
                    return
                pid = node.get("pid")
                ntype = node.get("type")
                rect = node.get("rect") or {}
                w = int(rect.get("width") or 0)
                h = int(rect.get("height") or 0)
                if isinstance(pid, int) and pid > 0 and ntype in ("con", "floating_con") and w > 0 and h > 0:
                    st = read_status(pid)
                    out["nodes"].append({
                        "pid": pid,
                        "app_id": str(node.get("app_id") or ""),
                        "visible": bool(node.get("visible", False)),
                        "width": w,
                        "height": h,
                        "uid_real": st["uid_real"],
                        "uid_eff": st["uid_eff"],
                        "gid_real": st["gid_real"],
                        "gid_eff": st["gid_eff"],
                        "state": st["state"],
                    })
                for child in node.get("nodes") or []:
                    walk(child)
                for child in node.get("floating_nodes") or []:
                    walk(child)

            walk(tree)
    except Exception:
        pass

print(json.dumps(out))
`

// appProcInspectScript runs read-only as 10001:10003 inside the target
// container. Running under UID 10001 permits reading /proc/<pid>/{status,exe,environ}
// for UID 10001's own processes without CAP_SYS_PTRACE or elevated privileges,
// and fails with EACCES for any process owned by another UID.
const appProcInspectScript = `
import errno, json, os, sys

pids_arg = sys.argv[1] if len(sys.argv) > 1 else ""
procs = []
for raw in pids_arg.split(","):
    raw = raw.strip()
    if not raw.isdigit():
        continue
    pid = int(raw)
    entry = {
        "pid": pid,
        "readable": False,
        "uid_real": -1,
        "uid_eff": -1,
        "state": "",
        "exe": "",
        "wayland_display": "",
    }
    try:
        with open(f"/proc/{pid}/status", "r", encoding="utf-8") as fh:
            for line in fh:
                if line.startswith("Uid:"):
                    parts = line.split()[1:]
                    if len(parts) >= 2:
                        entry["uid_real"] = int(parts[0])
                        entry["uid_eff"] = int(parts[1])
                elif line.startswith("State:"):
                    parts = line.split()
                    if len(parts) >= 2:
                        entry["state"] = parts[1][:1]
        entry["exe"] = os.readlink(f"/proc/{pid}/exe")
        with open(f"/proc/{pid}/environ", "rb") as fh:
            for item in fh.read().split(b"\x00"):
                if item.startswith(b"WAYLAND_DISPLAY="):
                    entry["wayland_display"] = item[len(b"WAYLAND_DISPLAY="):].decode("utf-8", errors="replace")
                    break
        entry["readable"] = True
    except OSError as exc:
        entry["error"] = errno.errorcode.get(exc.errno, str(exc.errno))
    procs.append(entry)

print(json.dumps({"procs": procs}))
`

type serviceInspectResult struct {
	DisplayReady bool               `json:"display_ready"`
	SwayIPCOK    bool               `json:"sway_ipc_ok"`
	Nodes        []mappedWindowNode `json:"nodes"`
}

type mappedWindowNode struct {
	PID     int    `json:"pid"`
	AppID   string `json:"app_id"`
	Visible bool   `json:"visible"`
	Width   int    `json:"width"`
	Height  int    `json:"height"`
	UIDReal int    `json:"uid_real"`
	UIDEff  int    `json:"uid_eff"`
	GIDReal int    `json:"gid_real"`
	GIDEff  int    `json:"gid_eff"`
	State   string `json:"state"`
}

type appProcInspectResult struct {
	Procs []appProcInfo `json:"procs"`
}

type appProcInfo struct {
	PID            int    `json:"pid"`
	Readable       bool   `json:"readable"`
	UIDReal        int    `json:"uid_real"`
	UIDEff         int    `json:"uid_eff"`
	State          string `json:"state"`
	Exe            string `json:"exe"`
	WaylandDisplay string `json:"wayland_display"`
	Error          string `json:"error,omitempty"`
}

func parseServiceInspect(raw []byte) (serviceInspectResult, error) {
	var res serviceInspectResult
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return res, fmt.Errorf("empty service inspection output")
	}
	if err := json.Unmarshal([]byte(trimmed), &res); err != nil {
		return res, fmt.Errorf("decode service inspection output: %w", err)
	}
	return res, nil
}

func parseAppProcInspect(raw []byte) (appProcInspectResult, error) {
	var res appProcInspectResult
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return res, fmt.Errorf("empty app proc inspection output")
	}
	if err := json.Unmarshal([]byte(trimmed), &res); err != nil {
		return res, fmt.Errorf("decode app proc inspection output: %w", err)
	}
	return res, nil
}

func isLiveProcState(state string) bool {
	return state != "" && state != "Z" && state != "X" && state != "x"
}

// evaluateInspection translates the 10002 Sway/display observation and the
// 10001 /proc/<pid>/{status,exe,environ} observation into exact
// ManagementInstanceStatus readiness booleans and a controlled reason code.
func evaluateInspection(svc serviceInspectResult, procs appProcInspectResult) (protectedDisplayReady, nonRootApp, interactiveAppRunning bool, reasonCode string) {
	if !svc.DisplayReady || !svc.SwayIPCOK {
		return false, true, false, desktop.ReasonDisplayNotReady
	}

	// Index 10001 proc observations by PID.
	byPID := make(map[int]appProcInfo, len(procs.Procs))
	for _, p := range procs.Procs {
		byPID[p.PID] = p
	}

	sawRootNode := false
	for _, node := range svc.Nodes {
		if node.PID <= 0 || !node.Visible || node.Width <= 0 || node.Height <= 0 {
			continue
		}
		if node.UIDReal == 0 || node.UIDEff == 0 {
			sawRootNode = true
			continue
		}
		if node.AppID != expectedAppID {
			continue
		}
		if node.UIDReal != appExpectedUID || node.UIDEff != appExpectedUID || !isLiveProcState(node.State) {
			continue
		}
		p, ok := byPID[node.PID]
		if !ok || !p.Readable {
			continue
		}
		if p.UIDReal != appExpectedUID || p.UIDEff != appExpectedUID || !isLiveProcState(p.State) {
			continue
		}
		if p.Exe != expectedAppExecutable {
			continue
		}
		if p.WaylandDisplay != protectedDisplayAlias {
			continue
		}
		return true, true, true, ""
	}

	if sawRootNode {
		return true, false, false, desktop.ReasonAppNotNonRoot
	}
	return true, true, false, desktop.ReasonAppNotReady
}
