# 0006 — Diagnose with a read-only doctor

- **Status:** Proposed
- **Date:** 2026-12-07

## Context

- **What intuneme checks today.** `init` checks for 2 binaries
  (`internal/prereq`: `systemd-nspawn` and `machinectl`). `status` reports
  whether the container and the 3 proxies are running, and nothing about why
  something does not work.
- **What users check by hand.** The
  [prerequisites page](../../site/getting-started/prerequisites.md) also asks
  for an image tool (podman, skopeo with umoci, or docker), a graphical
  session and an audio server. The
  [troubleshooting page](../../site/troubleshooting.md) lists about 20 manual
  checks. About half run inside the container, through `intuneme shell`: the
  device broker unit, the user broker, the Intune agent timer, the session
  bus, the session setup marker and the keyring unlock.
- **The container's state is runtime state.** Units, the user's session bus
  and the files in `$XDG_RUNTIME_DIR` exist only in the running container's
  namespaces. The host cannot read them from the rootfs.
- **The existing way in.** `nspawn.Exec()` and `nspawn.ExecForeground()` run
  a script as the container user through the root-owned `nsenter-exec`
  helper and its passwordless sudoers rule
  ([ADR-0001](0001-make-helper-privilege-drop-irreversible.md),
  [ADR-0002](0002-pin-machine-operations-and-scope-shell-authorization.md)).
  Both run the session prologue first. It waits up to 30 seconds for the
  user bus, pushes the display into the D-Bus activation environment, and
  unlocks the keyring. Those are changes, not observations.
- **Prior art.** NSL's `nsl doctor` checks the host only. It fails with
  instructions for each problem and changes nothing.

## Decision

`intuneme doctor` reports whether the host and the container are ready, and
changes nothing.

1. **Read-only.** Doctor writes no file and installs, refreshes or removes
   nothing. It starts or stops no machine, unit or proxy, and never runs the
   session setup script. It never prompts for a password, records no
   problem record, and uses no network. It runs with or without a config: before
   `init` it runs the host checks only.
2. **Checks.** Each check has a stable ID (`host.*` or `container.*`), a
   status (`pass`, `warn`, `fail` or `skip`), a message and, unless it
   passed, a fix that names a command or a page. A check whose precondition
   is missing is `skip` with its reason, such as a stopped container.
   A check reads real state, never a default: it tells an absent file from
   one the user may not read and from a present one, does not take
   `config.Load`'s defaults or a fallback display for a real one, and never
   reports a failed query as a pass.
3. **Output and exit.** Text by default. `--output json` (clix) prints the
   checks and a count for each status. The exit status is 1 when any check
   failed, else 0.
4. **The container probe.** The container checks run as 1 fixed script,
   embedded in the binary, through the existing `nsenter-exec` helper and its
   sudoers rule, as the configured container user, with `sudo -n`.
   - **The right container.** The helper serves the 1 installation baked into
     its root-owned config. Doctor runs the probe only when that config's
     machine, rootfs and UID match the root it was asked about; otherwise it
     reports the mismatch and does not probe. Doctor reads that config from a
     descriptor it keeps open, and checks after the call that the path still
     names the same file, unchanged. If `start` for another root replaced the
     config during the call, doctor discards the probe's result and says
     so.
   - **No session prologue.** The probe does not wait for the bus. It sets
     its own runtime directory and session bus address, for its own shell
     only, since the helper's environment holds neither.
   - **Queries only.** It tests files and sockets and lists unit states and
     unit files (`systemctl list-units`, `list-unit-files`), naming each
     unit exactly, with its suffix. It starts, restarts or activates
     nothing, and takes no argument from the caller. A failed query is
     reported as failed, apart from an inactive, masked or missing unit.
   - **Bounded.** The call returns within its bound even when a process that
     the user cannot signal still holds its output: the runner closes its
     side of the pipes after a short delay.
   - A refused `sudo -n`, a missing helper, a mismatched helper or a timeout
     is a failed `container.exec` check, and the other container checks are
     `skip`.
5. **No new privilege.** The probe adds no helper, sudoers rule, polkit
   rule or helper subcommand.

## Consequences

- One command replaces most of the troubleshooting page's manual steps, and
  its JSON output can go into a bug report.
- Doctor sees the container only through the same helper that `open` uses.
  When that helper is missing, not authorized, or baked for another root,
  doctor reports it and proposes `intuneme start`, which reinstalls it for
  the selected root. It cannot see further.
- On a host where a normal user may not read `/etc/sudoers.d` or the polkit
  rules directory, doctor says it could not read the rule, rather than that
  the rule is missing. The probe then shows whether the rule works.
- The probe is a second script that the helper runs, beside the launch
  prologue. A change to the session setup's markers or unit names has to
  update the probe too.
- Doctor reports the keyring through the marker files of the session
  setup. It does not ask the Secret Service, since a D-Bus call could
  activate it.
- `sudo` logs each probe like any other helper call.
- Doctor repairs nothing. A `--fix` would need its own decision.

## Alternatives considered

- **`machinectl shell`:** a polkit prompt, and a session scope that systemd
  cleans up. It cannot run without the user.
- **`systemd-run --machine`:** needs root and bypasses polkit.
- **Reading the rootfs from the host:** sees installed files, not units, the
  bus or `$XDG_RUNTIME_DIR`.
- **Reusing `nspawn.Exec()` with its session prologue:** the prologue
  unlocks the keyring and changes the D-Bus activation environment, so the
  check would change what it reports. It can also wait 30 seconds for the
  bus.
- **Host checks only, as NSL does:** leaves out the checks users run most
  often, which are inside the container.

## References

- Plan: [plans/0001-doctor.md](../plans/0001-doctor.md)
- Spec: [specs/doctor.md](../specs/doctor.md) — the report contract written
  with step P1-S1's code
- Shapes: [design/container-lifecycle.md](../design/container-lifecycle.md)
  and [design/overview.md](../design/overview.md#command-execution-inside-the-container)
  (each gains doctor in the plan's steps)
- Builds on: [ADR-0001](0001-make-helper-privilege-drop-irreversible.md),
  [ADR-0002](0002-pin-machine-operations-and-scope-shell-authorization.md),
  [ADR-0003](0003-record-problems-with-std-problems.md)
