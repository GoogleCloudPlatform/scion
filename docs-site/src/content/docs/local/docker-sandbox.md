---
title: Docker Sandboxes Runtime (Experimental)
description: Run each agent in a Docker Sandboxes microVM through the local sbx CLI.
---

The `docker-sandbox` runtime runs each agent in a [Docker Sandboxes](https://docs.docker.com/ai/sandboxes/) microVM instead of a container. Each sandbox has its own kernel, so the agent is separated from the host by a VM boundary rather than by namespaces of the host kernel, and all of a sandbox's network traffic goes through a host proxy that denies by default. Docker Desktop is not required.

The runtime is experimental. It is gated by the `broker.docker_sandbox_runtime` [experiment](/scion/reference/experiments/), which is off by default.

## Requirements

- The `sbx` CLI on the Runtime Broker host's `PATH`, signed in (`sbx login`, or a personal access token for headless use). sbx runs on macOS 14 or later on Apple silicon, Windows 11 and Ubuntu 24.04 or later with KVM. Docker Desktop is not required.
- A global sbx network policy (`sbx policy init balanced`, for example). Scion adds one rule per sandbox for the Hub's port (see [Network](#network)); every other destination follows your policy.
- An agent image that sbx can pull from a registry. sbx keeps its own image store and does not use the host's Docker images: an image that exists only in the local Docker Engine has to be pushed to a registry, or saved and loaded with `sbx template load`. The first start of an image pulls it, which can take a few minutes.
- The image's own `setpriv`, `mount`, GNU `find`, `tar`, `id`, and `getcap` and `setcap` (libcap), which the runtime runs as root to prepare the sandbox (see [Agent privileges](#agent-privileges)). The Scion images have them.

## Enable it

1. Turn on the experiment, as a Hub admin, in the Experiments tab or with a startup override (see [Experiments](/scion/reference/experiments/)).
2. Add a runtime and a profile that uses it to the Runtime Broker's `settings.yaml`. The runtime is never auto-detected:

   ```yaml
   runtimes:
     sandbox:
       type: docker-sandbox
   profiles:
     sandboxed:
       runtime: sandbox
   ```

3. Start agents with that profile, for example `scion start my-agent --profile sandboxed "..."`.

While the experiment is off, the Runtime Broker refuses to start an agent on this runtime with `experiment_disabled`.

## How it works

A start runs five sbx commands:

1. `sbx create` makes a sandbox from the agent image, with the same directory mounts and environment a Docker agent gets (the agent home at `/home/scion`, the workspace, the project's read-only `.scion`, the git metadata, shared directories). Credentials (resolved secrets, auth variables, and names ending in `_TOKEN`, `_KEY`, `_SECRET`, `_PASSWORD` or `_CREDENTIALS`) are passed through the sbx process environment, not on its command line. Other variables, and any name that changes how programs on the host run (`PATH`, `LD_*`, `DOCKER_*`, `*_PROXY` and the like), are passed on the command line, so they never affect sbx itself. sbx always mounts the first path it is given read-write at its own host path, so that path is an empty directory, `.scion/sbx-primary` in the agent home.
2. `sbx policy allow network --sandbox <name> localhost:<port>` lets the sandbox reach a Hub on the host's loopback interface. The port comes from the Hub endpoint the operator configured; an endpoint set in a template's or agent's environment adds no rule.
3. `sbx run -d` starts the sandbox detached, so sbx does not stop it when no session is attached.
4. `sbx exec -u root` prepares the sandbox: it confines it (see [Agent privileges](#agent-privileges)), then mounts the single-file binds and the masks sbx cannot mount itself, and checks that each is in place.
5. `sbx exec -u root` starts `sciontool init` in the background. sbx never runs an image's entrypoint, so the runtime starts it. When `sciontool init` exits, the sandbox stops, as a container stops when its main process exits.

sbx has no labels, so the Runtime Broker keeps each sandbox's Scion labels in `~/.scion/runtime-state/docker-sandbox.json`. Sandboxes that Scion did not create are never listed or touched.

`sciontool init`'s output is written to `~/.scion/sbx-init.log` in the agent home, and `scion logs` reads it from there.

## Agent privileges

sbx enforces a read-only mount on the host only for a whole mount. A read-only directory inside a writable one, such as the project's `.scion` in the workspace or the `.git` files Scion pins read-only, is read-only only inside the VM, and root in the VM holds every capability, so root could unmount it and write through. (In a Docker container root has no `CAP_SYS_ADMIN`, which is what keeps the same layout safe there.) The runtime therefore never lets the agent be root in the sandbox:

- before the agent starts, it removes every setuid and setgid bit and every file capability from the sandbox's root filesystem, and refuses the start if any is left. Agents on this runtime cannot use `sudo`;
- `sciontool init` runs with `no_new_privs` and Docker's default capability bounding set (without `NET_RAW`), so its own root work has the capabilities a Docker agent container's root has, and nothing it starts can mount or unmount;
- what the runtime runs as root gets its own `PATH`, and the preparation step an empty environment besides;
- commands Scion runs in the sandbox as the agent user also run with `no_new_privs`;
- a sandbox that runs a Docker Engine is refused, because its socket would give the agent root. The Scion images have no Docker Engine, so agents cannot run Docker inside the sandbox.

The agent user keeps the uid and gid it has in the image. sbx shows a mounted file as owned by whichever user reads it, so there is nothing to align with the host user.

## Network

Inside a sandbox, `localhost` is the sandbox itself. The Runtime Broker therefore gives agents on this runtime a Hub endpoint at `host.docker.internal`, on the same port, which sbx routes to the host's loopback interface through its proxy. A Hub on a public HTTPS address is reached through the proxy as well and needs to be allowed by your sbx network policy.

The runtime does not install Scion's interception of the cloud metadata address (`169.254.169.254`), which a privileged setup container installs on Docker, so `sciontool` logs that it could not block that address. The sbx proxy refuses it like any other destination your network policy does not allow, so do not allow it.

## Limitations

- Starts that need any of the following are refused with a launch error, rather than run with weaker isolation:
  - project SSH git keys;
  - the in-container init firewall (`SCION_INIT_FIREWALL`): use sbx network policies for egress instead;
  - FUSE (GCS) volumes and named volumes;
  - a network mode or extra `/etc/hosts` entries;
  - an environment variable the dynamic loader or libc loads code from (`LD_*`, `GLIBC_TUNABLES`, `GCONV_PATH`, `LOCPATH`), which sbx would give to the root processes that prepare the sandbox, or one whose name is not a valid identifier.
- sbx mounts directories only. A single-file bind, such as the agent's private `.git/config` or the pinned files of its git worktree, is copied into the sandbox at start and bind-mounted read-only from the copy, so a change to the host file while the agent runs is not seen in the sandbox. A writable single-file bind refuses the start.
- A sandbox cannot mount a tmpfs at creation, so the empty mounts Scion uses to hide `.scion/agents` in a shared workspace are mounted inside the sandbox after it starts and are checked before the agent starts.
- `sbx exec` starts a stopped sandbox, so Scion runs `exec` and attach only after checking that the sandbox is running.
- Each sandbox carries a fixed overhead of roughly 0.3 to 0.5 GB of host memory on top of the agent's own use (one VM per agent). Creating a sandbox takes several seconds longer than starting a container.
- sbx takes whole CPUs, so a fractional CPU limit is rounded up, and its minimum memory is 512 MiB.
- Starts are always synchronous.
