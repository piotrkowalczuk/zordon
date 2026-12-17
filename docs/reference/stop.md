---
description: "Reference for `zordon stop`: manifest-free leaf resolution, deleted-Alphasfile boundary rules, exit codes, `--clean` phases, and symlink canonicalization."
---

<div class="gh-canonical">Canonical version of this page: <a href="https://zordon.io/reference/stop/">https://zordon.io/reference/stop/</a></div>

# `zordon stop`

`zordon stop` sends `Shutdown` to the running [`alpha`](binaries.md) of the invocation level.

| Flag | Default | Meaning |
| --- | --- | --- |
| `--clean` | `false` | After the leaf stack is down, run each provision's `clean` teardown snippet. |
| `--alpha` | `alpha` | Alpha binary used for the `--clean` phase (name on `PATH` or absolute path). |
| `--alpha-log` | `<tmpdir>/alpha-<workspace-hash>.log` | Log file for the transient `alpha` during `--clean`. |
| `--timeout` | `30s` | Maximum wait for the running stack to exit and the transient `alpha` to become ready during `--clean`. |

## Scope

Plain `zordon stop` is leaf-only and manifest-free.
It never reads or parses `Alphasfile`, `Alphasfile.*` parts, `zordon.lock`, `zordon.work`, `zordon.mod`, or imports, and it never walks [federation](../federation.md) parents.
It does not require `HOME`, `ZORDON_HOME`, or keychain initialization; only the current working directory and control sockets under `$TMPDIR` are consulted.
Because no manifest is loaded, plain `zordon stop` stops a running leaf `alpha` even when `Alphasfile` has syntax, import, lockfile, or evaluation errors, or has been deleted.

## Resolution order and boundary rules

`zordon stop` resolves the target invocation directly from the current working directory (`cwd`).

### Named workspace

When `cwd` resolves to a named workspace (`<root>/workspaces/<name>/...` or a `.workspace` marker under an enclosing `Alphasfile`), `stop` probes only that workspace's canonical and legacy sockets.
Inner checkout directories are not walked, because a named workspace shadows manifests and markers inside its service checkouts (see [Workspaces](../workspaces.md#where-you-can-run-zordon)).
Running from `<root>/workspaces/main` (or any subdirectory under it) fails with `ErrMainWorkspace`; run `zordon stop` from `<root>` instead.

### Anchored `main` invocation

When an `Alphasfile` exists at or above `cwd` (valid or broken) and no named workspace encloses `cwd`, that `Alphasfile` anchors the project root (`main`).
Before probing the anchored root's sockets, `stop` walks strict subdirectories between `cwd` and the anchored root along both physical and lexical paths to locate a deleted-`Alphasfile` leaf instance (such as a deleted federated child project or workspace).
At each subdirectory, `stop` probes canonical and legacy sockets; if an `alpha` answers, `stop` requests shutdown and exits `0`.
If no `alpha` answers at a subdirectory, the walk halts with `alpha is not running` (exit `0`) only when an explicit Zordon instance marker exists at that directory: a `workspaces/main` directory, a `.workspace` marker, or a `.../workspaces/<name>` directory that carries a sibling `workspaces/main` directory, `alpha.log`, or `alpha.lock`.
Requiring explicit markers beneath an anchored `Alphasfile` ensures ordinary application subdirectories such as `src/workspaces/foo` do not stop the walk from reaching and shutting down the anchored `main` root.
If no strict subdirectory matches a running `alpha` or explicit boundary, `stop` probes the anchored root's canonical and legacy sockets.

### No `Alphasfile` above `cwd` (fail-closed)

When no `Alphasfile` exists at or above `cwd` (for both lexical and physical paths), `stop` walks physical and lexical ancestors upward from `cwd`.
At each directory, `stop` probes canonical and legacy sockets; if an `alpha` answers, `stop` requests shutdown and exits `0`.
This walk is fail-closed: after probing a directory's sockets, the walk halts with `alpha is not running` (exit `0`) at any `workspaces/main` directory, any `.workspace` marker, or any `.../workspaces/<name>` directory (where `<name>` is a valid non-`main` workspace name), without requiring sibling `workspaces/main`, `alpha.log`, or `alpha.lock`.
Halting unconditionally at `.../workspaces/<name>` without an anchoring `Alphasfile` prevents `stop` from climbing past a workspace into an enclosing or global stack.
If the walk reaches the filesystem root without finding a running `alpha` or an instance boundary, `stop` fails with `ErrNoAlphasfile` (exit `1`).

### Deleted-`Alphasfile` boundary summary

| Directory condition | Under anchoring `Alphasfile` (strict subdir) | No `Alphasfile` above `cwd` (fail-closed) |
| --- | --- | --- |
| Contains `workspaces/main/` directory | Halts walk (exit `0`) | Halts walk (exit `0`) |
| Contains `.workspace` marker (non-`main` valid name) | Halts walk (exit `0`) | Halts walk (exit `0`) |
| `.../workspaces/<name>` with sibling `workspaces/main/`, `alpha.log`, or `alpha.lock` | Halts walk (exit `0`) | Halts walk (exit `0`) |
| Bare `.../workspaces/<name>` with no Zordon markers | Continues to anchored root | Halts walk (exit `0`) |
| Plain directory with no running `alpha` | Continues to anchored root | Continues upward; `ErrNoAlphasfile` at root |

## Outcome and exit-code matrix

| `Alphasfile` state | `alpha` state | Exit code | Behavior and output |
| --- | --- | --- | --- |
| Valid | Running (canonical or legacy socket) | `0` | Requests shutdown; logs `shutdown requested (workspace=<ws>)`. |
| Valid | Not running | `0` | Logs `alpha is not running`. |
| Broken (syntax, import, lockfile, or eval error) | Running (canonical or legacy socket) | `0` | Requests shutdown without loading manifest; logs `shutdown requested (workspace=<ws>)`. |
| Broken | Not running | `0` | Logs `alpha is not running`. |
| Deleted (with or without boundary) | Running (canonical or legacy socket) | `0` | Requests shutdown on first matching ancestor; logs `shutdown requested (workspace=<ws>)`. |
| Deleted + instance boundary | Not running | `0` | Halts ancestor walk at boundary; logs `alpha is not running`. |
| None (and no instance boundary) | Not running | `1` | Returns `ErrNoAlphasfile` (`no Alphasfile`). |
| Any (`workspaces/main` path) | Any | `1` | Returns `ErrMainWorkspace` (run from project root instead). |
| Any | Protocol, transport, or socket security error | `1` | Returns the control-socket or `alpha` response error. |

## Two-phase `zordon stop --clean`

`zordon stop --clean` runs in two phases.

1. **Manifest-free `stop` phase**: runs the plain `zordon stop` flow above first, shutting down a running leaf `alpha` even when `Alphasfile` is broken or deleted (or running on a legacy symlink socket).
2. **Manifest-backed `clean` phase**: runs only after Phase 1 succeeds, resolves `ZORDON_HOME` and the keychain, loads and validates the federation chain and `Alphasfile`, waits for both legacy and canonical sockets to exit, and runs each leaf provision's `clean` teardown snippet in reverse declaration order.

If `Alphasfile` is broken or deleted while `alpha` is running, Phase 1 stops the running `alpha` before Phase 2 exits `1` on the invalid or missing manifest.

## Symlink canonicalization and legacy-socket migration

Invocation identity hashes the physical invocation directory: `FsHash = sha(realpath(invocation_dir))` (first 16 hex characters of SHA-256).
Runs through a symlink and runs through its physical target share the same `FsHash`, control socket (`$TMPDIR/zordon-<FsHash>/alpha.sock`), `fs::tmp()`, `workspace.hash`, `workspace.port`, `ZORDON_FS_HASH`, and registry key.

When the lexical invocation directory differs from its `realpath`, zordon also computes `LegacyFsHash = sha(filepath.Clean(invocation_dir))` and its corresponding `LegacySocketPath()` as a temporary upgrade compatibility shim for stacks started before `realpath` canonicalization.

| Command / surface | Migration behavior |
| --- | --- |
| `zordon stop` | Probes canonical `SocketPath()` first, then falls back to `LegacySocketPath()`. |
| `zordon status`, `get`, `sudo` | Probes canonical `SocketPath()` first, then falls back to `LegacySocketPath()`. |
| `zordon start` | Probes canonical then legacy socket; stops any legacy `alpha`, waits for both legacy and canonical sockets and `<StateDir>/alpha.lock` to clear (failing with an actionable cross-path error naming the PID if the lock wait times out while a live PID holds `<StateDir>/alpha.lock` with no listening socket), reaps legacy registry orphans by `LegacyFsHash` (2s grace), and spawns the replacement `alpha` on canonical `SocketPath()`. |
| `zordon clean` / `stop --clean` | Detects a running `alpha` on canonical or legacy socket, waits for both sockets and `<StateDir>/alpha.lock` to clear (failing with an actionable cross-path error naming the PID if the lock wait times out on an unreachable live `<StateDir>/alpha.lock` holder when `stop` did not shut one down), and spawns the transient `alpha` on canonical `SocketPath()`. |
| `zordon workspace rm` | Enforces exact workspace directory casing on case-insensitive filesystems, unlinks broken internal symlinks while refusing to delete regular files or non-directories under `workspaces/<name>`, and refuses removal (unless `--force`) if a workspace `alpha` is active on canonical or legacy sockets or holds `alpha.lock`, failing closed on symlinked or non-regular `alpha.lock` or `alpha.sock`. |
| `zordon mcp` | Probes canonical then legacy socket for running stack state and provision invocations, and inherits manifest-free `stop` via the `stop` command tool. |

Legacy fallback derives `LegacySocketPath()` from the lexical invocation path, so a pre-upgrade `alpha` started through a symlink must be stopped through that symlink path if invoked before restarting on the canonical socket.
When no `alpha` answers on canonical or legacy sockets and a live PID still holds `<StateDir>/alpha.lock` until the lock wait times out (for example, invoking `zordon start`, `zordon clean`, or `zordon stop --clean` when Phase 1 stopped nothing from the physical path while a pre-upgrade `alpha` is running under a symlink), zordon fails with `alpha lock is held by pid=<PID>, but no alpha is listening on <sock> (if it was started via a different symlink path before upgrading, stop it from its original path or stop pid=<PID>)`.
This legacy-socket fallback is a temporary migration shim for pre-canonicalization symlinked stacks and is slated for removal once the backwards-compatibility window passes.

## Related

- [Lifecycle — `zordon stop`](../lifecycle.md#zordon-stop) — lifecycle overview and `zordon clean`.
- [Workspaces](../workspaces.md) — workspace boundaries, `.workspace` markers, `fs::hash()`, and `workspace.port`.
- [Federation](../federation.md) — why `stop` targets only the leaf level.
- [`zordon mcp`](mcp.md) — running `stop` via the MCP server.
- [Clean up a provision's side effects](../how-to/clean-up-provision-side-effects.md) — recipe for `clean` teardown snippets and `zordon stop --clean`.
