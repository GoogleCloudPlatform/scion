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

package runtime

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Why a sandbox is prepared before the agent starts.
//
// sbx enforces a read-only mount on the host only for a whole mount: a
// read-only directory nested in a writable one (the project's .scion in the
// workspace, the .git admin files Scion pins) is read-only only inside the
// VM, and so are the tmpfs masks and the single-file binds this runtime
// mounts there itself. Root in the VM holds every capability, CAP_SYS_ADMIN
// included, so root can unmount any of them and write through. In a Docker
// container root has no CAP_SYS_ADMIN, which is what keeps the same layout
// safe there; the agent images give the agent user passwordless sudo.
//
// So the agent must never be root in the sandbox. prepareSandbox, which runs
// as root before sciontool starts:
//   - removes every setuid and setgid bit and every file capability from the
//     sandbox's root filesystem, and checks none is left, so no process
//     started later as the agent user can gain privileges (sudo included);
//   - refuses a sandbox that runs a Docker Engine, whose socket is root;
//   - mounts the single-file binds and the tmpfs masks, and checks each.
//
// sciontool init then runs with no_new_privs and Docker's default capability
// bounding set (sbxAgentBoundingSet), so its own root work has the
// capabilities a Docker agent container's root has, and the agent processes
// it starts as the agent user have none.

// sbxAgentBoundingSet is the capability bounding set of sciontool init and so
// of the whole agent process tree: Docker's default capabilities without
// NET_RAW, the set a Docker agent container gets (buildCommonRunArgs drops
// NET_RAW). CAP_SYS_ADMIN is not in it, so nothing in the tree can mount or
// unmount.
const sbxAgentBoundingSet = "-all,+chown,+dac_override,+fowner,+fsetid,+kill,+setgid,+setuid,+setpcap,+net_bind_service,+sys_chroot,+mknod,+audit_write,+setfcap"

const (
	// sbxFilesDir is the root-only tmpfs in the sandbox that holds the copies
	// the single-file binds are mounted from.
	sbxFilesDir = "/run/scion/sbx-files"
	// sbxFileBindMax bounds one single-file bind source; sbxFilesMax bounds
	// them all, and is the size of the tmpfs.
	sbxFileBindMax = 1 << 20
	sbxFilesMax    = 16 << 20
	// sbxPrepareTimeout bounds the preparation exec.
	sbxPrepareTimeout = 2 * time.Minute
)

// sbxFileBind is a single-file bind: sbx mounts directories only, so the
// runtime copies the file into the sandbox and bind-mounts the copy,
// read-only, at Target. The copy is a snapshot taken at start: a later change
// to the host file is not seen in the sandbox.
type sbxFileBind struct {
	Source string
	Target string
	Data   []byte
}

// splitSbxMounts moves the single-file binds out of spec.Mounts, reading
// each source, and returns them. A bind source that is neither a directory
// nor a regular file, and a writable single-file bind, refuse the start.
func splitSbxMounts(spec *sbxSpec) ([]sbxFileBind, error) {
	var dirs []sbxMount
	var files []sbxFileBind
	total := 0
	for _, m := range spec.Mounts {
		fi, err := os.Stat(m.Source)
		if err != nil {
			return nil, fmt.Errorf("docker-sandbox: bind source %s: %w", m.Source, err)
		}
		switch {
		case fi.IsDir():
			dirs = append(dirs, m)
		case fi.Mode().IsRegular():
			if fi.Size() > sbxFileBindMax {
				return nil, sbxUnsupported("a single-file bind larger than %d bytes (%s)", sbxFileBindMax, m.Source)
			}
			if !m.ReadOnly {
				return nil, sbxUnsupported("a writable single-file bind (%s at %s)", m.Source, m.Target)
			}
			data, err := readSmallConfigFile(m.Source)
			if err != nil {
				return nil, fmt.Errorf("docker-sandbox: read bind source %s: %w", m.Source, err)
			}
			if data == nil {
				return nil, fmt.Errorf("docker-sandbox: bind source %s disappeared", m.Source)
			}
			total += len(data)
			files = append(files, sbxFileBind{Source: m.Source, Target: m.Target, Data: data})
		default:
			return nil, sbxUnsupported("a bind source that is neither a directory nor a regular file (%s)", m.Source)
		}
	}
	if total > sbxFilesMax {
		return nil, sbxUnsupported("single-file binds larger than %d bytes in all", sbxFilesMax)
	}
	spec.Mounts = dirs
	return files, nil
}

// sbxFilesTar returns a tar of the copies of files, named by their index,
// root-owned and readable by everyone (the agent user's uid can change when
// sciontool aligns it with the host's; the bind is read-only either way).
func sbxFilesTar(files []sbxFileBind) ([]byte, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for i, f := range files {
		hdr := &tar.Header{
			Name:     strconv.Itoa(i),
			Mode:     0o444,
			Size:     int64(len(f.Data)),
			Typeflag: tar.TypeReg,
			Uname:    "root",
			Gname:    "root",
			ModTime:  time.Unix(0, 0),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, err
		}
		if _, err := tw.Write(f.Data); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// sbxIDsMarker starts the line of the preparation output that gives the
// agent user's uid and gid in the image.
const sbxIDsMarker = "scion-sbx-ids"

// mountsEscape returns path as /proc/self/mounts writes it.
func mountsEscape(path string) string {
	return strings.NewReplacer(`\`, `\134`, " ", `\040`, "\t", `\011`, "\n", `\012`).Replace(path)
}

// sbxPrepareScript returns the shell script prepareSandbox runs as root in
// the sandbox: the confinement, then the single-file binds (from a tar on
// stdin when there are any), then the masks, each checked in the mount
// table; last, it prints user's uid and gid in the image. Every failure
// exits non-zero, which fails the start.
func sbxPrepareScript(user string, masks []string, files []sbxFileBind) string {
	var s strings.Builder
	s.WriteString(`set -eu
fail() { echo "docker-sandbox: $*" >&2; exit 1; }
# mounted TARGET OPTIONS_REGEX: a tmpfs (or a bind of a file on one) is
# mounted at TARGET with matching options.
mounted() { t="$1" o="$2" awk '$2==ENVIRON["t"] && $3=="tmpfs" && $4 ~ ENVIRON["o"] {f=1} END {exit !f}' /proc/self/mounts; }
command -v setpriv >/dev/null 2>&1 || fail "the image has no setpriv (util-linux), which the runtime confines the agent with"
for s in /var/run/docker.sock /run/docker.sock; do
  if [ -e "$s" ]; then fail "the sandbox runs a Docker Engine ($s), whose socket would give the agent root"; fi
done
find / -xdev -type f -perm /6000 -exec chmod ug-s {} +
[ -z "$(find / -xdev -type f -perm /6000 -print -quit)" ] || fail "setuid or setgid files remain in the sandbox"
command -v getcap >/dev/null 2>&1 && command -v setcap >/dev/null 2>&1 || fail "the image has no getcap and setcap (libcap), which the runtime removes file capabilities with"
find / -xdev -type f -perm /111 -exec getcap {} + | while IFS= read -r l; do
  f=${l%% = *}; [ "$f" != "$l" ] || f=${l% *}
  setcap -r "$f" || true
done
[ -z "$(find / -xdev -type f -perm /111 -exec getcap {} +)" ] || fail "file capabilities remain in the sandbox"
`)
	if len(files) > 0 {
		dir := shellQuote(sbxFilesDir)
		fmt.Fprintf(&s, "mkdir -p %s\nmount -t tmpfs -o mode=0700,size=%d tmpfs %s\nmounted %s '^rw' || fail %s\ntar -x -C %s\n",
			dir, sbxFilesMax, dir, dir, shellQuote("the tmpfs at "+sbxFilesDir+" is not in place"), dir)
		for i, f := range files {
			src := shellQuote(sbxFilesDir + "/" + strconv.Itoa(i))
			tgt := shellQuote(f.Target)
			fmt.Fprintf(&s, "mount --bind %s %s\nmount -o remount,bind,ro %s\nmounted %s '^ro(,|$)' || fail %s\n",
				src, tgt, tgt, shellQuote(mountsEscape(f.Target)), shellQuote("the read-only bind at "+f.Target+" is not in place"))
		}
	}
	for _, m := range masks {
		q := shellQuote(m)
		fmt.Fprintf(&s, "mount -t tmpfs -o mode=0755 tmpfs %s\nmounted %s '' || fail %s\n",
			q, shellQuote(mountsEscape(m)), shellQuote("the mask at "+m+" is not in place"))
	}
	u := shellQuote(user)
	fmt.Fprintf(&s, "uid=$(id -u %s) || fail %s\ngid=$(id -g %s) || fail %s\necho %s \"$uid\" \"$gid\"\n",
		u, shellQuote("no user "+user+" in the image"), u, shellQuote("no group for "+user), sbxIDsMarker)
	return s.String()
}

// parseSbxIDs returns the uid and gid sbxPrepareScript printed. A root
// agent user is refused: the agent must never be root in the sandbox.
func parseSbxIDs(out string) (uid, gid int, err error) {
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) != 3 || f[0] != sbxIDsMarker {
			continue
		}
		uid, uerr := strconv.Atoi(f[1])
		gid, gerr := strconv.Atoi(f[2])
		if uerr != nil || gerr != nil || uid < 0 || gid < 0 {
			return 0, 0, fmt.Errorf("docker-sandbox: unexpected agent user ids %q", line)
		}
		if uid == 0 {
			return 0, 0, sbxUnsupported("an agent user that is root in the image")
		}
		return uid, gid, nil
	}
	return 0, 0, fmt.Errorf("docker-sandbox: preparing the sandbox did not report the agent user's ids")
}

// prepareSandbox confines and prepares the running sandbox name before the
// agent starts (see the comment at the top of this file), and returns the
// uid and gid of user, the agent user, in the image.
func (r *DockerSandboxRuntime) prepareSandbox(ctx context.Context, name, user string, masks []string, files []sbxFileBind) (int, int, error) {
	ctx, cancel := context.WithTimeout(ctx, sbxPrepareTimeout)
	defer cancel()
	var stdin []byte
	if len(files) > 0 {
		var err error
		if stdin, err = sbxFilesTar(files); err != nil {
			return 0, 0, fmt.Errorf("docker-sandbox: pack single-file binds: %w", err)
		}
	}
	out, err := r.runSbxStdin(ctx, bytes.NewReader(stdin), "exec", "-i", "-u", "root", name,
		// An empty environment: tar, find and the rest must not take
		// options from the agent env.
		"/usr/bin/env", "-i", "PATH="+sbxRootPath, "/bin/sh", "-c", sbxPrepareScript(user, masks, files))
	if err != nil {
		if ctx.Err() != nil {
			return 0, 0, ctx.Err()
		}
		return 0, 0, sbxUnsupported("preparing the sandbox failed (%v: %s)", err, strings.TrimSpace(out))
	}
	return parseSbxIDs(out)
}
