# Spec: `intuneme doctor`

The read-only host readiness contract of `intuneme doctor`
([ADR-0006](../adr/0006-diagnose-with-a-read-only-doctor.md)): the check IDs,
their statuses and fixes, the report shape, and the exit status. Users and bug
reports consume the text and JSON forms; the proxy adapter is the only part
that talks to anything outside the file system.

## Interface

| Field | Type | Required | Constraints |
| --- | --- | --- | --- |
| `checks` | array of check | yes | The 11 host checks in the order below |
| `checks[].id` | string | yes | Stable `host.*` identifier |
| `checks[].status` | string | yes | `pass`, `warn`, `fail` or `skip` |
| `checks[].message` | string | yes | Non-empty: the state that was observed |
| `checks[].fix` | string | no | Present only on a check that did not pass, and never empty |
| `summary` | object | yes | `pass`, `warn`, `fail` and `skip` counts |

```json
{
  "checks": [
    {"id": "host.nspawn", "status": "pass", "message": "systemd-nspawn and machinectl are installed"},
    {"id": "host.display", "status": "fail", "message": "no real graphical session", "fix": "log in to a graphical session and run `intuneme doctor` there"}
  ],
  "summary": {"pass": 1, "warn": 0, "fail": 1, "skip": 0}
}
```

Text prints one line per check, `<status> <id>: <message>`, and under every
check that did not pass one line of two spaces, `fix: ` and the fix. `--output
json` or the global `--json` prints the JSON document through
`clix.OutputJSON`; `--output text` is the default. `--root` selects the
intuneme data root, whose `config.toml` and rootfs are the ones read. The exit
status is 1 exactly when a check failed; warnings and skips alone exit 0.

## Host checks

`host.config` gates every check after it: until it passes, `host.rootfs` to
`host.udev` are `skip`, with a message naming `host.config` as the reason.

| ID | `pass` when | otherwise |
| --- | --- | --- |
| `host.nspawn` | `systemd-nspawn` and `machinectl` are found on `PATH` | `fail`, naming the missing binary and its package |
| `host.image-tool` | `puller.Detect` finds podman, skopeo with umoci, or docker | `fail` before `init`; `warn` after it, because `recreate` needs one |
| `host.display` | `WAYLAND_DISPLAY` names a socket `nspawn.HostWaylandSocket` finds, or `DISPLAY` is a local display with its `/tmp/.X11-unix/X<n>` socket | `fail`; never `nspawn.HostDisplay`'s `:0` fallback |
| `host.audio` | a PipeWire or PulseAudio socket in the real `$XDG_RUNTIME_DIR` | `warn` |
| `host.config` | `<root>/config.toml` opens, decodes and validates, and its rootfs exists | absent: `warn` "not initialized", naming a leftover default rootfs; any other open or read error, or invalid bytes: `fail` with that error; valid config with a missing rootfs: `warn` |
| `host.rootfs` | the resolved rootfs is a directory owned by `0:0`, mode `0755`, with setuid, setgid and sticky bits clear | `warn`; `intuneme start` reconciles it |
| `host.helpers` | both helpers and `nsenter-exec.toml` are regular, root-owned and not group- or world-writable; the config loads and its machine, rootfs and UID match this root; `/etc/sudoers.d/intuneme-exec` is present | missing or unsafe helper or config, or an absent rule: `fail`; a config for another machine, rootfs or UID: `warn`, naming it; a rule this user may not stat: `skip` when it is the only condition |
| `host.polkit` | `/etc/polkit-1/rules.d/50-intuneme.rules` is a regular file | absent: `fail`; unreadable: `skip` |
| `host.container` | `machinectl show <machine>` succeeds | an unknown machine: `warn`; any other query failure: `warn` with its error, never "not running" |
| `host.proxies` | every enabled proxy is running; a disabled proxy is never asked, and the broker only when its proxy is enabled | a proxy that is not running, or whose state is unknown: `warn`; none enabled: `skip` |
| `host.udev` | both udev rule files exist while the container runs | `warn`; `intuneme udev install` |

## Rules

- Read-only from process startup. Doctor writes and removes no file, installs
  and refreshes nothing, starts or stops no machine, unit, proxy or bus, runs
  no `sudo` and no session setup, and starts no problem recorder. A release
  build therefore writes no crash file and no journal record.
- Real state only: an absent path, a path this user may not read and a present
  one are different results; no loader default (`config.Load`, `nspawn.HostDisplay`)
  stands in for state; a failed query is never a `pass`.
- A check whose precondition is missing is `skip` with its reason, and every
  check that did not pass carries a non-empty fix. A fix is an action that can
  change the condition, except the 2 unreadable-rule skips: their fix is the
  manual check `verify by hand: sudo test -f <rule path> (shows the file
  exists; not that sudo or polkit loads it)`, labeled as one. Doctor never runs
  it and never runs itself as another user.
- Only doctor skips the problem recorder. `main` identifies the command by
  Cobra's resolution of the arguments on the tree and flags that execution
  uses, clix's common flags included, never by scanning them; the privileged
  helper dispatch and every other startup step stay as they are.
- The proxy status adapter starts nothing. A proxy's PID file proves it
  running only when the process belongs to this user, its executable is the
  same file as the running intuneme (`/proc/<pid>/exe`, which `intuneme start`
  sets from `os.Executable`), and `/proc/<pid>/cmdline` names that proxy's
  subcommand and this root (its `--root`, or the proxy's own default root from
  its `HOME` without one); a live process that is anything else, including a
  different file with an intuneme-like name, is not running.
- The broker's bus lookup uses one existing local socket: a single
  `unix:path=` entry of `DBUS_SESSION_BUS_ADDRESS` with no other key, decoded
  by godbus's own decoder and dialed directly, else `$XDG_RUNTIME_DIR/bus`
  when it is a socket. An invalid nonempty address is rejected without echoing
  it and that runtime socket is still used; with no such socket the broker's
  state is `unknown` with that reason. godbus never reads the environment,
  tries another entry or starts a bus. A bus name owner counts only when its
  process passes the PID check above for this root.

## References

- Rationale: [ADR-0006](../adr/0006-diagnose-with-a-read-only-doctor.md)
- Context: [design/container-lifecycle.md](../design/container-lifecycle.md),
  [plan](../plans/0001-doctor.md)
