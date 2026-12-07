# Spec: `intuneme doctor`

This spec is the contract of `intuneme doctor`, the read-only readiness report
of the host ([ADR-0006](../adr/0006-diagnose-with-a-read-only-doctor.md)). It
governs the text and JSON output, every check's status, and the exit status.
Phase 1 covers the host checks; container checks come with phase 2.

## Interface

| Field | Type | Required | Constraints |
| --- | --- | --- | --- |
| `checks` | array of check | yes | Stable order; see the check table |
| `checks[].id` | string | yes | Stable `host.*` or `container.*` identifier |
| `checks[].status` | string | yes | One of `pass`, `warn`, `fail`, `skip` |
| `checks[].message` | string | yes | Non-empty description of the observed state |
| `checks[].fix` | string | no | Present only when non-empty; names a command or a page |
| `summary` | object | yes | Counts of `pass`, `warn`, `fail` and `skip` |

`--output text` (the default) prints `<status> <id>: <message>` for each check,
then an indented `    fix: <fix>` line under each check that did not pass and
has a fix. `--output json` prints the report through `clix.OutputJSON`; the
global `--json` flag selects it too. Every host check is always present, even
when `host.config` skips the later checks.

## Host checks

The checks run in this order. `host.config` gates every later check: until it
passes, those checks are `skip` with that reason.

| ID | Passes when | Otherwise |
| --- | --- | --- |
| `host.nspawn` | `prereq.Check` finds `systemd-nspawn` and `machinectl` | `fail`, naming the package |
| `host.image-tool` | `puller.Detect` finds podman, skopeo+umoci or docker | `fail` before `init`; `warn` after it, because `recreate` needs one |
| `host.display` | `WAYLAND_DISPLAY` names a socket, or `DISPLAY` is a local `:N`/`:N.S` with `/tmp/.X11-unix/X<n>` | `fail`; the `:0` fallback is never state |
| `host.audio` | a PipeWire or PulseAudio socket is in `$XDG_RUNTIME_DIR` | `warn` |
| `host.config` | `<root>/config.toml` exists, decodes, validates, and its rootfs exists | missing: `warn`, naming a leftover rootfs; stat/read error or invalid file: `fail`; absent rootfs: `warn` |
| `host.rootfs` | the resolved rootfs is owned by `0:0` with mode `0755` | `warn`; `intuneme start` reconciles it |
| `host.helpers` | both helpers and the config are root-owned and not group/world-writable, the config loads and matches this root, and the sudoers rule exists | missing or unsafe: `fail`; another root: `warn`; an unreadable rule: `warn`, not a failure |
| `host.polkit` | `/etc/polkit-1/rules.d/50-intuneme.rules` exists | absent: `fail`; unreadable: `skip` |
| `host.container` | the selected machine is running | `warn` |
| `host.proxies` | every enabled proxy is running | none enabled or container stopped: `skip`; otherwise `warn` |
| `host.udev` | the container runs and both udev rule files exist | container stopped: `skip`; otherwise `warn` |

## Rules

- Doctor writes no file, installs nothing, starts or stops no machine, unit
  or proxy, runs no session setup or `sudo`, uses no network and records no
  problem.
- File state comes through a stat seam. An absent path, one the caller may not
  read and a present one are three results; a denied read is never a pass.
- No loader default is state: `config.Load` runs only after `config.toml` is
  statted, and `nspawn.HostDisplay`'s `:0` fallback is never accepted.
- Read commands only: `LookPath`, `machinectl show`, and the session-bus name
  lookup used by the status helpers.
- The exit status is 1 exactly when a check has status `fail`; warnings and
  skips alone exit 0.
- `--root` selects the data root: `<root>/config.toml` and `<root>/rootfs`.

## References

- Rationale: [ADR-0006](../adr/0006-diagnose-with-a-read-only-doctor.md)
- Context: [design/container-lifecycle.md](../design/container-lifecycle.md), [design/overview.md](../design/overview.md)
