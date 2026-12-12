# User-Level Background Service (`scion server service`)

Run `scion server` (Hub, Runtime Broker, and Web UI) as a managed user-level
background service so operators do not need to keep an interactive terminal
open.

## Supported Platforms

| Platform | Service Manager | Default Service File (`0600`) |
| :--- | :--- | :--- |
| Linux | `systemd --user` | `~/.config/systemd/user/scion-server.service` (or `$XDG_CONFIG_HOME/systemd/user/scion-server.service`) |
| macOS | `launchd` LaunchAgent | `~/Library/LaunchAgents/io.scion.server.plist` |
| Windows | Not supported natively | Run `scion server` inside WSL2 (the native Windows `scion` binary is client-only) |

## Quick Start

Install the service file and immediately enable and start (or restart) it:

```bash
scion server service install --enable --start
```

Check installation and runtime state (supports global `--format json` / `--json`):

```bash
scion server service status
scion server service status --format json
```

Stop, disable, and remove the service cleanly (safe to run more than once):

```bash
scion server service uninstall
```

## Previewing and Cross-Platform Generation

On Linux and macOS, use `print` (or `install --print` / `install --dry-run`) to
inspect the rendered service definition without writing any files or calling
`systemctl` or `launchctl`:

```bash
# Preview for the current host
scion server service print

# Render a macOS plist on Linux, or a systemd unit on macOS
scion server service print --type launchd
scion server service print --type systemd
```

`scion server install` remains supported and prints the generated service file
to stdout for scripts and shell redirects.

## Server Flags and Secret Handling

Forward server configuration flags into the generated `ExecStart` /
`ProgramArguments`:

```bash
scion server service install \
  --hosted \
  --config ~/.scion/server.yaml \
  --enable-hub \
  --enable-runtime-broker \
  --enable-web \
  --env-file ~/.config/scion/server.env \
  --enable --start
```

- Service files are written atomically with owner-only permissions (`0600`), and
  existing symlinks at the target path are refused.
- Do not place database passwords or API secrets directly in CLI flags. On
  Linux, store secrets in an owner-only file (`chmod 600`) and reference it with
  `--env-file <path>` (`EnvironmentFile=`).
- Explicit boolean overrides (such as `--enable-web=false`) are preserved in the
  rendered service arguments so workstation defaults do not re-enable them.
- On Linux, `systemd` sends `SIGTERM` directly to the foreground server process
  (`Type=simple`, `Restart=on-failure`, `RestartSec=5`, `TimeoutStopSec=30`) and
  captures logs in `journald` (`journalctl --user -u scion-server.service -f`).
  Re-running `install --start` runs `systemctl --user restart` so updated unit
  flags take effect immediately.
- On macOS, `launchd` runs the server with `RunAtLoad`, restarts on non-zero
  exit (`KeepAlive.SuccessfulExit = false`, `ThrottleInterval = 5`), and writes
  logs to `~/.scion/server.log` by default (override with `--log-file`).
- On Linux, `--output <path>` outside `~/.config/systemd/user/` writes the file
  only and refuses `--enable`/`--start` (since `systemd --user` only loads units
  from its unit directory).

## Manual Activation (`--no-enable`)

Running `scion server service install` without `--enable` or `--start` (or with
`--no-enable`) writes the file only and prints the exact `systemctl --user` or
`launchctl` commands to run manually.

On Linux servers where the service should keep running after SSH logout, enable
systemd user lingering once:

```bash
loginctl enable-linger "$USER"
```
