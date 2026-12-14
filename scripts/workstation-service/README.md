# Workstation Background Service Scripts

Manage `scion server` (Hub, Runtime Broker, and Web UI) as a user-level background service on a workstation without needing an interactive terminal:

- **Linux**: `systemd --user` unit (`~/.config/systemd/user/<name>.service`, or `$XDG_CONFIG_HOME/systemd/user/<name>.service`)
- **macOS**: `launchd` LaunchAgent (`~/Library/LaunchAgents/<label>.plist`)
- **Windows**: Run inside WSL2 using Linux `systemd --user` (the native Windows `scion` binary is client-only)

## Quick Start

```bash
# Install, enable at login, and start immediately (auto-detects Linux/macOS)
./scripts/workstation-service/scion-service.sh install

# Check service file permissions and service manager state
./scripts/workstation-service/scion-service.sh status

# Preview the rendered unit/plist without touching disk or calling systemctl/launchctl
./scripts/workstation-service/scion-service.sh print

# Stop, disable/unload, and remove the service file
./scripts/workstation-service/scion-service.sh uninstall
```

## Subcommands

| Subcommand | Behavior |
| :--- | :--- |
| `install` | Renders and atomically writes the service file (`0600`), then enables and starts (or restarts on re-install) the service unless `--no-start` or `--dry-run` is passed. |
| `uninstall` | Stops, disables/unloads, and removes the service file. Idempotent if the file is already absent. |
| `status` | Reports the service file path, presence, file mode, and enabled/active status from `systemctl --user` or `launchctl`. |
| `print` | Writes the rendered unit or plist to stdout without creating files or invoking the service manager. |

## Options

| Flag | Default | Description |
| :--- | :--- | :--- |
| `--platform <auto\|systemd\|launchd>` | `auto` | Target service manager (`auto` detects `Linux` -> `systemd`, `Darwin` -> `launchd`). Use with `print` or `--dry-run` for cross-platform generation. |
| `--name <service-name>` | `scion-server` | Service name matching `^[a-zA-Z0-9][a-zA-Z0-9._-]*$` (no `..`). On `launchd`, `scion-server` maps to `io.scion.server`; dotted names are used verbatim and other names become `io.scion.<name>`. |
| `--bin <path-to-scion>` | `command -v scion` | Path to the `scion` binary. Must exist and be executable on `install` (relaxed for `print` and `--dry-run`). |
| `--mode <full\|hub\|broker>` | `full` | Server components to run: `full` (workstation defaults: Hub + Broker + Web UI), `hub` (Hub + Web UI only), or `broker` (Runtime Broker only). |
| `--port <port>` | _(server default)_ | Listener port (`1`–`65535`). Passes `--web-port` in `full`/`hub` mode or `--runtime-broker-port` in `broker` mode. |
| `--env-file <path>` | _(none)_ | Absolute path to an `EnvironmentFile` (`systemd` only). |
| `--log-dir <path>` | `~/.scion/logs` on `launchd`; `journald` on `systemd` | Absolute directory for `<name>.out.log` and `<name>.err.log`. |
| `--arg <value>` | _(none)_ | Repeatable pass-through argument appended to `scion server start` (for example `--arg --hosted --arg --host --arg 0.0.0.0`). |
| `--dry-run` | off | Show planned actions and rendered output without modifying disk or calling `systemctl`/`launchctl`. |
| `--no-start` | off | Write the service file on `install` without activating it, and print manual activation commands. |
| `-h`, `--help` | _(none)_ | Print usage information and exit. |

## Linux (`systemd --user`)

The unit runs `scion server start --foreground` with `Type=simple`, `Restart=on-failure`, `RestartSec=5`, `KillSignal=SIGTERM`, and `TimeoutStopSec=30`.

```bash
# View live logs (default journald logging)
journalctl --user -u scion-server.service -f

# Keep the user service running after SSH or desktop logout
loginctl enable-linger "$USER"
```

Pass an owner-only environment file for secrets or extra environment variables:

```bash
chmod 600 ~/.config/scion/server.env
./scripts/workstation-service/scion-service.sh install \
  --env-file "$HOME/.config/scion/server.env"
```

## macOS (`launchd` LaunchAgent)

The LaunchAgent sets `RunAtLoad`, restarts on non-zero exit (`KeepAlive.SuccessfulExit = false`, `ThrottleInterval = 5`), and writes stdout/stderr logs under `~/.scion/logs/` (override with `--log-dir`).

```bash
# Inspect the loaded agent
launchctl print "gui/$(id -u)/io.scion.server"

# Follow server logs
tail -f ~/.scion/logs/io.scion.server.out.log ~/.scion/logs/io.scion.server.err.log
```

## Security & Permissions

- **Owner-only atomic writes (`0600`)**: Service files are written to a `0600` temporary file in the target directory and atomically moved into place, tightening permissions if an existing file was looser.
- **Symlink protection**: `install`, `status`, and `uninstall` refuse to operate if the target path is a symlink or directory.
- **Input validation and escaping**: Service names, ports, paths, and pass-through arguments reject control characters and newlines; `systemd` arguments and specifiers (`%`, `$`, quotes, backslashes) and `launchd` XML values (`&`, `<`, `>`, `"`, `'`) are escaped before rendering.
- **Secrets**: Avoid passing credentials in `--arg` flags (which appear in process listings and service files). On Linux, store secrets in a `0600` file and reference it via `--env-file`.

## Running Tests

```bash
bash scripts/workstation-service/tests/scion-service_test.sh
```
