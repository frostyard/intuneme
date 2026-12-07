# Plan: `intuneme doctor`

This plan delivers `intuneme doctor`, a command that reports whether the host
and the running container are ready, and changes nothing
([ADR-0006](../adr/0006-diagnose-with-a-read-only-doctor.md)). It turns the
manual checks of the [prerequisites](../../site/getting-started/prerequisites.md)
and [troubleshooting](../../site/troubleshooting.md) pages into one command,
with text and JSON output. It serves frostyard's priority of corpus
consistency and conformance: NSL already has a read-only doctor.

Phase 1 adds the command, its report and the host checks. Phase 2 adds the
checks inside the container.

## Phase 1 — The command and the host checks (medium)

- The command, the report format and the host checks, with the spec
  `specs/doctor.md` written alongside the code, and the
  [container lifecycle design](../design/container-lifecycle.md).
- **Done when:** a build of `main` on a host where intuneme was never
  initialized prints every host check, with a fix under each check that did
  not pass and `skip` for the checks that need `init`. `--output json` parses.
  Its exit status is 1 exactly when a check failed. No file under `$HOME` or
  the data directory is created or changed.

| Step | Repo | Work | Stop condition | Size | Depends on |
| --- | --- | --- | --- | --- | --- |
| P1-S1 | frostyard/intuneme | **`intuneme doctor` and its host checks** ([ADR-0006](../adr/0006-diagnose-with-a-read-only-doctor.md) decisions 1 to 3).<br>**Package `internal/doctor`:** `type Status string` (`pass`, `warn`, `fail`, `skip`); `type Check struct{ ID, Status, Message, Fix }`, with the JSON keys `id`, `status`, `message` and `fix` (`fix` omitted when empty); `type Report struct{ Checks []Check; Summary }`, with the JSON keys `checks` and `summary` (`pass`, `warn`, `fail`, `skip` counts). The text form prints 1 line per check (status, ID, message) and an indented `fix:` line under each check that did not pass. `cmd/doctor.go` prints the report through the reporter, or through `clix.OutputJSON` for `--output json`, and exits 1 when any check failed.<br>**Host checks, in this order:**<br>- `host.nspawn`: `prereq.Check` finds both binaries; else fail, with the package to install;<br>- `host.image-tool`: `puller.Detect` finds a tool; else fail before `init` and warn after it (`recreate` needs one);<br>- `host.display`: a Wayland socket or an X display (`nspawn.HostDisplay`, `nspawn.HostWaylandSocket`); else fail;<br>- `host.audio`: a PipeWire or PulseAudio socket in the host's `$XDG_RUNTIME_DIR`; else warn;<br>- `host.config`: `config.Load` succeeds and the rootfs exists; no config or no rootfs is warn with the fix `intuneme init`, and a config that fails validation is fail with its error. Every check below is skip until this one passes;<br>- `host.rootfs`: the resolved rootfs is owned by `0:0` with mode `0755`; else warn (`intuneme start` reconciles it);<br>- `host.helpers`: `sudoers.IsInstalled(r)`, and both helpers and their config are root-owned and not group- or world-writable (stat only); else fail, with the fix `intuneme start`;<br>- `host.polkit`: `/etc/polkit-1/rules.d/50-intuneme.rules` exists; else fail, with the fix `intuneme start`; a permission error on the stat is skip;<br>- `host.container`: the machine is running; else warn, with the fix `intuneme start`;<br>- `host.proxies`: with the container running, each enabled proxy is running (the `status` helpers); else warn; skip when none is enabled;<br>- `host.udev`: with the container running, both rule files exist (`udev.RulesPath()`, `udev.VideoRulesPath()`); else warn, with the fix `intuneme udev install`.<br>**Read-only:** doctor calls no `sudo` in this step, runs only read commands (`LookPath`, the machine state query, the session bus name lookup), writes no file, and records no problem.<br>**Docs:** `docs/specs/doctor.md` from its template (IDs, statuses, JSON, exit status and ADR-0006's rules), indexed in `docs/README.md` and linked both ways with ADR-0006; a `intuneme doctor` section in `docs/design/container-lifecycle.md`; `site/troubleshooting.md` opens with "run `intuneme doctor` first"; the README's What it does list names it. | `make ci BASE=origin/main` green, with `-race`:<br>- `TestDoctorHostChecks`: a table with a passing and a non-passing case for each host check, through a fake runner and temporary paths;<br>- `TestDoctorBeforeInit`: with no config, the first 4 checks run, `host.config` warns, and the rest are skip;<br>- `TestDoctorJSONShape`: the exact keys, the order of the checks, and the summary counts;<br>- `TestDoctorExitStatus`: a fail gives exit 1; warns and skips alone give 0;<br>- `TestDoctorWritesNoFile`: the temporary home, data and runtime directories are the same, file by file, before and after a run;<br>- `TestDoctorRunsOnlyReadCommands`: the fake runner records no command outside the read list and no `sudo`;<br>- `TestDoctorRecordsNoProblem`: `problemrectest.Use`, then `ExpectNone`.<br>The README check (`check-readme.mjs`) passes. | M | – |

## Phase 2 — Checks inside the container (medium)

- The container probe through the existing helper
  ([ADR-0006](../adr/0006-diagnose-with-a-read-only-doctor.md) decisions 4
  and 5), the spec's container checks, and the probe in the
  [overview](../design/overview.md#command-execution-inside-the-container).
- **Done when:** after Brian tags the release that carries P2-S1, `intuneme
  doctor` on his workstation, with the container running and enrolled,
  shows every container check as pass, or as warn with a reason, and exits
  0. With the container stopped, every container check is skip, and no
  password prompt appears in either run.

| Step | Repo | Work | Stop condition | Size | Depends on |
| --- | --- | --- | --- | --- | --- |
| P2-S1 | frostyard/intuneme | **The container probe** (ADR-0006 decisions 4 and 5).<br>**`runner.Runner`** gains `RunContext(ctx, name, args...) ([]byte, error)`, combined output as `Run`; `SystemRunner` and the test fakes implement it.<br>**`nspawn.Probe(ctx, r, script) ([]byte, error)`** runs `sudo -n` plus the argument vector of `buildNsenterArgs(script)`, with no session prologue and no bus wait. Doctor bounds it at 10 seconds.<br>**The probe script** is a constant in `internal/doctor`, with no interpolation. It takes the user's runtime directory from `id -u`, and prints 1 line per check, `intuneme-doctor <id> <status> <detail>`. The parser ignores other lines, and a check with no line is fail ("the probe gave no result").<br>**Container checks**, after the host checks, all skip when `host.container` did not pass:<br>- `container.exec`: the probe ran. A refused `sudo -n`, a missing helper or the timeout is fail, with the fix `intuneme start`, and the checks below are skip;<br>- `container.user-bus`: `$XDG_RUNTIME_DIR/bus` is a socket; else fail (`intuneme stop`, then `intuneme start`); the 2 user unit checks are skip without it;<br>- `container.display`: `/run/host-wayland` is a socket or `/run/host-xauthority` is readable; else fail;<br>- `container.audio`: `/run/host-pipewire` or `/run/host-pulse` is a socket; else warn;<br>- `container.session-setup`: `$XDG_RUNTIME_DIR/intuneme-session-env` exists; else warn ("open an app once, such as `intuneme open portal`");<br>- `container.keyring`: `/tmp/.intuneme-keyring-init-done` exists: pass; 3 or more recorded unlock attempts: fail, linking the troubleshooting entry; else warn;<br>- `container.device-broker`: `systemctl is-active microsoft-identity-device-broker` is `active`; else fail;<br>- `container.user-broker`: `systemctl --user is-failed microsoft-identity-broker` is `failed`: fail; else pass (D-Bus starts it on demand);<br>- `container.intune-agent`: `systemctl --user is-active intune-agent.timer` is `active`; else warn;<br>- `container.enrolled`: `~/.config/intune` holds at least 1 file; else warn, with the fix `intuneme open portal`.<br>**Risk paths:** `internal/doctor/**` runs `sudo`, so it gets an L2 entry (`auth:`) in `.github/risk-paths.json`, as `risk_paths_test.go` requires. No helper, helper subcommand, sudoers or polkit rule changes.<br>**Docs:** the spec gains the container checks; the overview's "Command Execution Inside the Container" describes the probe beside `Exec` and `ExecForeground`; each troubleshooting entry that a check covers names its ID. | `make ci BASE=origin/main` green, with `-race`:<br>- `TestProbeArgv`: the fake runner sees exactly `sudo -n /usr/local/libexec/intuneme/nsenter-exec exec <script>`;<br>- `TestProbeScriptIsReadOnly`: every command word of the script is on an allow-list (`test`, `[`, `id`, `printf`, `systemctl`, `ls`), `systemctl`'s verbs are only `is-active` and `is-failed`, and the script holds no output redirection except to `/dev/null`, and neither `intuneme-session-setup` nor a D-Bus call tool;<br>- `TestProbeScriptRunsInAShell`: the script, run by `/bin/sh` in a temporary root with fake `systemctl` and `id` on `PATH`, prints 1 line for each container check, for both a healthy and a broken fixture;<br>- `TestContainerChecksFromProbeOutput`: a table of probe outputs gives each check's pass and non-pass status, and a missing line gives fail;<br>- `TestProbeRefusedSkipsContainerChecks`: sudo's "a password is required" fails `container.exec` with the fix `intuneme start`, and the rest are skip;<br>- `TestProbeTimeoutFailsExec`: a runner that waits past the bound fails `container.exec` within it;<br>- `TestStoppedContainerSkipsTheProbe`: no runner call, and every container check is skip;<br>- `TestDoctorRunsOnlyReadCommands` from P1-S1 allows only the probe's `sudo -n`. | M | P1-S1 |

## Later / ideas

- `intuneme doctor --fix`, which would run the fixes it names. It needs its
  own decision: ADR-0006 keeps doctor read-only.
- The GNOME extension's menu could show doctor's summary.

## Open questions

None.

## References

- Implements: [ADR-0006](../adr/0006-diagnose-with-a-read-only-doctor.md),
  [design/container-lifecycle.md](../design/container-lifecycle.md),
  [design/overview.md](../design/overview.md#command-execution-inside-the-container),
  and `specs/doctor.md` (written in P1-S1)
- Prior art: [NSL's CLI spec](https://github.com/frostyard/nsl/blob/main/docs/specs/cli.md)
