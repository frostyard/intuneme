# Spec: `intuneme doctor`

The read-only host readiness contract of `intuneme doctor`
([ADR-0006](../adr/0006-diagnose-with-a-read-only-doctor.md)); phase 1 only.

## Interface

| Field | Type | Required | Constraints |
| --- | --- | --- | --- |
| `checks` | array of check | yes | Stable order |
| `checks[].id` | string | yes | Stable `host.*` or `container.*` identifier |
| `checks[].status` | string | yes | `pass`, `warn`, `fail` or `skip` |
| `checks[].message` | string | yes | Non-empty observed state |
| `checks[].fix` | string | no | Present only when non-empty |
| `summary` | object | yes | Counts of the four statuses |

Text prints `<status> <id>: <message>` and an indented `fix:` under every
non-pass check. `--output json` or `--json` prints through `clix.OutputJSON`.
Exit 1 means a check failed; warnings and skips alone exit 0.

## Host checks

In order: `host.nspawn` (both binaries), `host.image-tool` (a puller; fail
before `init`, warn after), `host.display` (a real Wayland or local X11 socket,
never `:0`), `host.audio` (a socket in the real `$XDG_RUNTIME_DIR`; unset is a
warn), `host.config` (stat the file before `config.Load`; absent or absent
rootfs warn, unreadable or invalid fail), `host.rootfs` (`0:0`, mode `0755`),
`host.helpers` (regular root-owned helper files, a matching config and the
sudoers rule; unreadable rule warns), `host.polkit` (regular rule file; absent
fails, unreadable skips), `host.container` (machine running), `host.proxies`
(enabled proxies running; none or stopped container skips), and `host.udev`
(regular rule files while the container runs). `host.config` gates every later
check: until it passes they are `skip`.

## Rules

- No write, install, start/stop, session setup, `sudo`, network or problem
  record. The command is read-only from process startup, so it does not start
  the problem recorder, which would create a crash file.
- State comes through the stat seam; absent, unreadable and present differ, and
  a denied read or failed query is never a pass.
- No loader default is state: no `nspawn.HostDisplay` fallback.
- Read commands only: `LookPath`, `machinectl show`, session-bus name lookup.
- `--root` selects `<root>/config.toml` and `<root>/rootfs`.

## References

- [ADR-0006](../adr/0006-diagnose-with-a-read-only-doctor.md),
  [container-lifecycle](../design/container-lifecycle.md)
