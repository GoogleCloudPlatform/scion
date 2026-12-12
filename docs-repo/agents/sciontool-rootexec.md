# sciontool rootexec guard

When adding or changing process execution (`exec.Command`, `exec.CommandContext`, or package-level aliases of them) under `cmd/sciontool/` or `pkg/sciontool/`, run the rootexec guard tests:

```bash
go test -buildvcs=false ./pkg/sciontool/rootexec
```

This suite runs in under a second inside a container and needs no special build tags. It is included in `make test-fast-ci` and upstream CI, so it is easy to miss when running scoped package tests (for example `go test -buildvcs=false ./pkg/sciontool/<pkg>/...`).

## What it protects

On substrate, `sciontool` runs root-context operations with an inherited `PATH` that includes workload-owned directories (such as `/usr/local/share/npm-global/bin`) ahead of `/usr/bin`. Resolving a bare command name against `PATH`—or a relative path against cwd—can execute a workload-planted binary as root.

`TestNoRootContextExecUsesABareUnresolvedCommandName` and `TestNoRootContextExecInheritsUnscrubbedEnv` (`pkg/sciontool/rootexec/guard_test.go`) statically sweep `guardedDirs` (`cmd/sciontool`, `cmd/sciontool/commands`, and `pkg/sciontool/{substrate,hooks,hooks/dialects,hooks/handlers,metadata,supervisor,services,telemetry,trajectory}`) and enforce:

- Every `exec.Command` / `exec.CommandContext` call (direct or via a package-level alias) uses an argument that is provably safe—an inline `rootexec.Resolve(...)` call, an absolute string literal starting with `/`, or a local identifier whose nearest preceding assignment in the smallest enclosing function/closure is one of those—or matches an entry in `execSiteAllowlist`.
- Every `exec.Command` / `exec.CommandContext` call unconditionally sets `cmd.Env = rootexec.Env(...)` in its enclosing statement list (without overwriting it with an unscrubbed value or starting the command first), or matches an entry in `execEnvAllowlist`.
- Guarded files import `os/exec` plainly (no renamed or dot imports) and do not pass exec constructors as values the static check cannot trace.
- `execSiteAllowlist` and `execEnvAllowlist` contain no stale entries.

## What a failure means

- **Unresolved command argument:** resolve bare command names with `rootexec.Resolve("<cmd>")` in the same function before calling `exec.Command`/`exec.CommandContext` (pair with `rootexec.Env(...)` so ambient `PATH`/`LD_*` variables are not inherited; use `rootexec.SelfExe()` for `/proc/self/exe` self-re-exec), or pass an absolute string literal.
- **Unscrubbed environment:** assign `cmd.Env = rootexec.Env(...)` unconditionally in the same statement list as the exec call before starting/returning the command. If the site drops privileges via `Credential`, uses another dedicated from-scratch environment builder, or delegates `cmd.Env` setup to a helper, add an `execSite` entry with a one-line reason to `execEnvAllowlist` in `pkg/sciontool/rootexec/guard_test.go`.
- **Legitimate site the static check cannot prove** (for example, a privilege-dropped workload command or a helper-resolved path across an intervening call): add an `execSite` entry with a one-line reason to `execSiteAllowlist` (and/or `execEnvAllowlist`) in `pkg/sciontool/rootexec/guard_test.go`.
- **Stale allowlist entry:** a listed call was removed, moved to another function, or rewritten—update or delete its entry in `execSiteAllowlist` or `execEnvAllowlist`.
- **Renamed/dot `os/exec` import or escaping constructor value:** switch to plain `import "os/exec"` and call `exec.Command`/`exec.CommandContext` (or a package-level alias var) directly.
- **New root-context package under `pkg/sciontool/`:** add the directory to `guardedDirs` in `pkg/sciontool/rootexec/guard_test.go`.

## Running root-gated tests safely

Never run the full `cmd/sciontool/commands` test binary under `sudo`: unrelated init/substrate tests strip `/usr/bin/sudo`'s setuid bit and `chown` `/home/scion`, breaking `sudo` in the container, and can hang without a timeout. Compile with `go test -buildvcs=false -c` and run only targeted tests (`-test.run <regex> -test.timeout=60s </dev/null`) on safe packages (`./pkg/sciontool/rootexec`, `./pkg/sciontool/trajectory`, `./pkg/trajectory/shipper`). When a change touches privilege-drop behavior, execute the root-gated tests via targeted `sudo -n` rather than relying on non-root skipped runs. When a root-gated test binary invokes nested `go build` under `sudo -n`, preserve the Go caches (`sudo -n env "GOCACHE=$(go env GOCACHE)" "GOMODCACHE=$(go env GOMODCACHE)" ...`) to avoid cold-cache module re-downloads and timeouts.
