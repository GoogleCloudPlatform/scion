---
title: Docker Sandboxes Runtime (Experimental)
description: Run each agent in a Docker Sandboxes microVM through the local sbx CLI.
---

The `docker-sandbox` runtime runs each agent in a [Docker Sandboxes](https://docs.docker.com/ai/sandboxes/) microVM instead of a container. Each sandbox has its own kernel and its own Docker Engine, so an agent can build images and run `docker compose` without the host's Docker socket. All of a sandbox's network traffic goes through a host proxy that denies by default.

The runtime is experimental. It is gated by the `broker.docker_sandbox_runtime` [experiment](/scion/reference/experiments/), which is off by default.

## Requirements

- The `sbx` CLI on the Runtime Broker host's `PATH`, signed in (`sbx login`, or a personal access token for headless use). sbx runs on macOS 14 or later on Apple silicon, Windows 11 and Ubuntu 24.04 or later with KVM. Docker Desktop is not required.
- A global sbx network policy (`sbx policy init balanced`, for example). Scion adds one rule per sandbox for the Hub's port (see [Network](#network)); every other destination follows your policy.
- An agent image that sbx can pull from a registry. sbx keeps its own image store and does not use the host's Docker images: an image that exists only in the local Docker Engine has to be pushed to a registry, or saved and loaded with `sbx template load`.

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

A start runs four sbx commands:

1. `sbx create` makes a sandbox from the agent image, with the same mounts and environment a Docker agent gets (the agent home at `/home/scion`, the workspace, the project's read-only `.scion`, shared directories). Environment values, secrets included, are passed through the sbx process environment, never on its command line.
2. `sbx policy allow network --sandbox <name> localhost:<port>` lets the sandbox reach a Hub on the host's loopback interface.
3. `sbx run -d` starts the sandbox detached, so sbx does not stop it when no session is attached.
4. `sbx exec -u root` starts `sciontool init` in the background. sbx never runs an image's entrypoint, so the runtime starts it. When `sciontool init` exits, the sandbox stops, as a container stops when its main process exits.

sbx has no labels, so the Runtime Broker keeps each sandbox's Scion labels in `~/.scion/runtime-state/docker-sandbox.json`. Sandboxes that Scion did not create are never listed or touched.

`sciontool init`'s output is written to `~/.scion/sbx-init.log` in the agent home, and `scion logs` reads it from there.

## Network

Inside a sandbox, `localhost` is the sandbox itself. The Runtime Broker therefore gives agents on this runtime a Hub endpoint at `host.docker.internal`, on the same port, which sbx routes to the host's loopback interface through its proxy. A Hub on a public HTTPS address is reached through the proxy as well and needs to be allowed by your sbx network policy.

## Limitations

- Starts that need any of the following are refused with a launch error, rather than run with weaker isolation:
  - project SSH git keys;
  - the in-container init firewall (`SCION_INIT_FIREWALL`): use sbx network policies for egress instead;
  - FUSE (GCS) volumes and named volumes;
  - a network mode or extra `/etc/hosts` entries.
- A sandbox cannot mount a tmpfs at creation, so the empty mounts Scion uses to hide `.scion/agents` in a shared workspace are mounted as root inside the sandbox after it starts and are checked before the agent starts. If either step fails, the start fails.
- `sbx exec` starts a stopped sandbox, so Scion runs `exec` and attach only after checking that the sandbox is running.
- Each sandbox carries a fixed overhead of roughly 0.3 to 0.5 GB of host memory on top of the agent's own use (one VM per agent). Creating a sandbox takes several seconds longer than starting a container.
- sbx takes whole CPUs, so a fractional CPU limit is rounded up, and its minimum memory is 512 MiB.
- Starts are always synchronous.
