# Container Lifecycle

Detailed flows for each lifecycle command. All commands share the `--root` flag (default: `~/.local/share/intuneme`) and use the `runner.Runner` interface for command execution.

## `intuneme init`

One-time provisioning that creates the container from scratch.

**Flags:** `--force` (reinit), `--password-file` (read password from file), `--insiders` (use insiders channel), `--tmp-dir` (temp directory for image extraction), `--insecure-skip-signature-check` (skip the cosign signature check, not recommended)

**Steps:**

1. **Check prerequisites** — Verify `systemd-nspawn` and `machinectl` are available (`prereq.Check()`)
2. **Guard the installation and check the image signature** — On a real run, `init` locks the data directory and refuses if a recreate record exists, even with `--force`. The signature check is the first step of `prepareInitRootfs` (below), taken before the rootfs directory is inspected or created: `cmd.resolvePullRef` calls `imagesig.Verify`, which checks the cosign signature of `ghcr.io/frostyard/ubuntu-intune:<tag>` against the key embedded from `ubuntu-intune/cosign.pub` and returns `ghcr.io/frostyard/ubuntu-intune@sha256:<hex>`. A failed check stops `init` with an error that says nothing was pulled, extracted or changed, and no directory is created. `--insecure-skip-signature-check` returns the tag unchanged and warns that the image is not verified. The dry run prints the step and does no network work. See [ADR-0005](../adr/0005-verify-the-container-image-signature-before-extraction.md).
3. **Prepare and extract rootfs** — `prepareInitRootfs` creates `~/.local/share/intuneme/rootfs/` and explicitly sets its mode to `0755`, independent of the caller's umask. It pulls the verified digest from step 2, never the tag, through the auto-detected puller (podman → skopeo+umoci → docker). Initial `Lstat` metadata determines ownership of preparation: an absent target or an empty directory owned by the running UID gets the initial user `chmod` and counts as new for failure cleanup. An empty directory of another owner is accepted but gets no initial user `chmod` and is never removed; post-extraction reconciliation fixes its metadata. A non-empty directory or a symlink still requires `--force`, which extracts over it. A directory that cannot be read because of permissions counts as an existing installation, so `--force` can proceed. When `config.toml` is missing, the error calls the installation incomplete. After extraction, assert with `puller.VerifyRootOwned()` that `rootfs/etc/passwd` is owned by `0:0`, then call `puller.ReconcileRootfs()` to set the directory itself to owner `0:0` and mode `0755`. Reconciliation resolves a symlinked path, `Lstat`s the resolved directory, and runs `sudo chown` or `sudo chmod` only when needed. If directory setup, extraction, verification or reconciliation fails, remove only a directory absent before this run or an accepted empty leftover owned by the running UID, never a symlink or a pre-existing directory of another owner. Try `os.Remove` first; only `ENOTEMPTY` or `EEXIST` permits the `sudo rm -rf` fallback for a partial extraction, through `cmd.removeRootfs`, which checks `config.ValidateRootfsPath` again before it runs the delete. Any other removal error only warns. Never remove a pre-existing non-empty `--force` or custom rootfs target. A cleanup failure warns without replacing the original error.
4. **Create home bind mount** — `mkdir ~/Intune`, only after the signature check and the extraction succeeded, so a rejected image leaves a fresh host without a new directory
5. **Configure GPU access** — Detect host render group GID, create matching group in container via `EnsureRenderGroup()` (resolves GID conflicts by reassigning the conflicting group to a free system GID 999–100), add user to it
6. **Create container user** — Match host UID/GID. Handles three cases: (a) rename existing user with same UID (e.g., `ubuntu` from OCI base) via `usermod --login --move-home`, (b) create new user with `useradd`, (c) update existing user's groups with `usermod --append`
7. **Set password** — Validate locally (12+ chars, at least one digit/uppercase/lowercase/special char, no username substring), then pass via bind-mounted read-only temp file to `chpasswd` inside the container (avoids shell injection)
8. **Write fixups** — the container host name to `/etc/hostname` and `/etc/hosts` (default `<hostname>LXC`, or the `hostname` key value, checked by `config.ValidateHostname` before any container work), session scripts (`/usr/local/bin/intuneme-session-setup` + `profile.d/intuneme.sh` that sources it, via `provision.InstallSessionScripts`), `fix-home-ownership.service` (oneshot unit to chown home dir), container-side sudoers at `/etc/sudoers.d/intuneme` (a comment-only file with no grants; interactive sudo still requires the container password)
9. **Install polkit rule** — `50-intuneme.rules` grants only the configured account (`subject.user`) a shell as that same non-root user in the configured machine.
10. **Install sudoers rule + helper**: root-owned helper binary at `/usr/local/libexec/intuneme/nsenter-exec` (`0755`), its root-owned config at `nsenter-exec.toml` (`0644`), and `/etc/sudoers.d/intuneme-exec` granting passwordless sudo for that single wildcard-free path (validated with `visudo -c`). The config bakes the machine name, user, numeric UID/GID, home, and rootfs. The helper resolves and validates the container leader itself and drops to the numeric UID before executing the script, so the caller cannot supply a PID or influence the target UID. The helper indirection is required by sudo-rs, which rejects wildcards in command arguments (issue #168).
11. **SELinux** (if enabled — enforcing or permissive) — Label rootfs as `container_file_t` via `semanage fcontext` + `restorecon`, install `intuneme-machined` policy module granting `systemd_machined_t` PTY access (`user_devpts_t`) and `/tmp` symlink traversal (`user_tmp_t`). A real `semanage` failure aborts `init` before the config save with the `semanage` output; the error names `policycoreutils-python-utils` and `intuneme init --force`, because the rootfs now exists. Only a single legacy "already defined"/"already exists" line is ignored (`cmd.finishInit`, `provision.InstallSELinuxPolicy`)
12. **Save config and report success** — Write `config.toml`, then print "Initialized intuneme at <root>"; neither happens when the SELinux step fails

### Provisioning execs must set `PATH`

Every provisioning step that runs a container tool (`groupmod`, `groupadd`,
`useradd`, `usermod`, `chpasswd`) goes through `provision.containerExec`, which
passes `--setenv=PATH=<nspawn.StandardPATH>` to `systemd-nspawn -D`. Without it
nspawn hands the command the host systemd's default `PATH`, which on NixOS has
no `/usr/sbin` and no `/usr/bin`; `init` then dies with
`execv(groupmod) failed: No such file or directory`. A new provisioning exec
must use `containerExec` rather than calling `systemd-nspawn` directly —
`TestProvisioningNspawnCommandsSetPATH` fails otherwise.

### Extraction must produce a root-owned rootfs

Extraction (`sudo tar -xf`, `sudo umoci raw unpack`) preserves whatever UIDs
the archive carries. If the pull runs inside a nested user namespace — a
rootless container, `podman unshare`, distrobox/toolbox, a sandboxed agent
shell — then "root" in that namespace is the invoking host user, so every
container-root file is extracted owned by that user instead of `0`.

Nothing downstream notices on its own. The container still boots, but `sudo`
inside it is dead (`/usr/bin/sudo must be owned by uid 0 and have the setuid
bit set`), `/etc/sudoers*` is rejected, and because the container runs without
`--private-users` (see `nspawn.buildBootArgs`) container root **is** host
root — so the host user owns ~23k files that later execute as real root.

`puller.VerifyRootOwned()` therefore hard-fails `init` and `recreate` right
after extraction rather than handing back a silently poisoned rootfs. The
diagnostic is the invoking shell's own `cat /proc/self/uid_map`, which must
read `0 0 4294967295` (the initial user namespace). Do **not** check this
through `podman unshare`: that subcommand exists to enter a user namespace,
so under rootless podman it always reports `0 <your-uid> 1` regardless of
where it is run.

## `intuneme start`

Boots the container and sets up runtime environment.

**Flow:**

1. **Lock and load config** — Take the lifecycle lock except in dry run, read `config.toml`, verify rootfs exists, then validate the optional `product_name` with `cfg.ContainerProductName()` and, when it is set, check the host DMI file with `nspawn.CheckHostProductName()`, before sudo, including in dry run. User config errors produce no problem record.
2. **Validate sudo and reconcile security** — On every start except dry run, prompt for password if needed (`nspawn.ValidateSudo()`), then run `refreshStartSecurity`. It runs before boot and before the already-running return, in this order:
    - Install the host polkit rule (`provision.InstallPolkitRule`) first, to revoke the old broad shell grant before changing helpers.
    - Unconditionally reinstall both root-owned helpers (`nsenter-exec` and `machine-exec`), their baked TOML config, and `/etc/sudoers.d/intuneme-exec` (`installLaunchHelpers` → `sudoers.Install`). On failure, call `sudoers.Remove` and return an error that says to install intuneme in a root-owned path.
    - Reinstall the container broker restart policy (`49-intuneme-broker.rules`), Edge command-line flag managed policy, `/usr/local/bin/intuneme-session-setup`, and `/etc/profile.d/intuneme.sh` (`provision.InstallSessionScripts`). CLI upgrades reach existing containers without a `recreate`.
    - Rewrite the comment-only `/etc/sudoers.d/intuneme` (`provision.EnsureContainerSudoers`), removing legacy passwordless sudo grants.
    - Any reconciliation error stops `start` with "security migration failed".

    After the security refresh, call `puller.ReconcileRootfs()` before checking whether the machine is running. This repairs the rootfs directory owner to `0:0` and mode to `0755` for older containers, including already-running containers. A reconciliation failure is fatal and produces no problem record, because user setup or sudo authentication can cause it. Dry run does not reconcile.

    Then, if the machine is already running, enable linger (not in dry run) and return; a set `product_name` prints a next-boot message.
3. **Detect host sockets and display** — Auto-detect the Wayland socket, PipeWire, PulseAudio, the X11 socket directory if present, and X11 auth (`nspawn.DetectHostSockets()`). Resolve the explicit X11 `DISPLAY` (`nspawn.HostDisplay()`); a local value needs its matching socket. If neither is available, warn that graphical apps need a display and tell the user to stop and start from their desktop session. The warning doesn't block boot.
4. **Prepare runtime bind mount** (if the broker, notify or screencast proxy is enabled) — Create runtime directory, add bind mount
5. **Detect Nvidia GPU** — If `/dev/nvidiactl` exists, detect device nodes, parse `ldconfig -p` for host libraries, prepare bind mounts for lib dirs and ICD files
6. **Prepare product name** (if set) — After the dry-run return, write `<root>/dmi/product_name` using `nspawn.WriteProductNameFile` and append its read-only bind at `/sys/class/dmi/id/product_name`. Preparation failures stop before boot without a problem record. Dry run only prints the model; an empty key writes no file and adds no mount.
7. **Write display marker** — Write the resolved X11 `DISPLAY` (or `DISPLAY=` when absent or unusable, never a guessed `:0`) to `rootfs/etc/intuneme-host-display`. Always replace the previous boot's value. The launch prologue reads it for the app, and `intuneme-session-setup` reads it on login and on every launch for the D-Bus activation environment.
8. **Override X11 tmpfiles rule** — `provision.OverrideX11Tmpfiles()` writes `/etc/tmpfiles.d/x11.conf` into the rootfs: the vendor `x11.conf` minus its `/tmp/.X11-unix` directive. When that directory is bind-mounted from the host, the vendor `D!` type would empty it on every container boot, costing the host its Xwayland socket. Fails the start if it cannot be written. See [overview.md](overview.md) → "The X11 Socket Directory Is the Host's"
9. **Boot container** — `systemd-nspawn` with all bind mounts, DRI device binds plus explicit `DeviceAllow=<dev> rwm` rules, Nvidia device binds with explicit `DeviceAllow`, `--boot` flag
10. **Wait for registration** — Poll `machinectl` up to 30 seconds until container is listed
11. **Enable linger** — `enableUserLinger()` runs `sudo systemd-run --machine=<machine> --wait --pipe --quiet --collect /bin/loginctl enable-linger <user>`, retried with a 30-second total budget for starting attempts, including command time and 1-second retry delays. No retry starts at or after the deadline. An attempt that starts before the deadline can finish after it; a D-Bus call can block for about 25 seconds. The degraded worst case is about 55 seconds (the 30-second budget plus 1 blocked attempt). The launch prologue's separate 30-second user-bus wait can end first in that case, failing an app launch even if linger later succeeds. It runs directly after registration, before any other boot step: the GNOME extension launches apps as soon as the machine appears, and the nsenter launch path needs the container user's systemd manager, `/run/user/<uid>` and session bus. `systemd-run --wait` returns the inner `loginctl` exit status (`machinectl shell` does not), so a failure is fatal and carries the command output. The already-running return re-enables linger the same way.
12. **Clean stale Nvidia symlinks** — Always runs (even on non-Nvidia boots) to remove symlinks from previous sessions
13. **Setup Nvidia libraries** (if detected) — Create symlinks in container's `/usr/lib/x86_64-linux-gnu/` → `/run/host-nvidia/<index>/`, then run `ldconfig`
14. **Install udev rules** — YubiKey (`70-intuneme-yubikey.rules`) and video (`70-intuneme-video.rules`) hotplug rules + helper script (`/usr/local/lib/intuneme/usb-hotplug`)
15. **Reconcile user groups** — `provision.EnsureUserGroups()` reads the container user's groups via `id -nG` (run as root inside the container's mount namespace via nsenter) and runs `usermod -aG <group> <user>` for any missing group in `requiredRuntimeGroups()` (currently just `plugdev`, required for pcscd access per issue #146). Idempotent; warns and continues on failure.
16. **Forward existing YubiKeys** — Scan sysfs for Yubico vendor ID `1050`, forward USB device nodes + associated hidraw devices
17. **Forward existing video devices** — Glob `/dev/video*` and `/dev/media*`, forward each with `0660 root:video` permissions
18. **Prepare the compliance timer without a login** (if all proxies are off) — `PrepareComplianceSession` waits for the container user bus and runs the shared setup script through the existing user helper. If the desktop endpoints, D-Bus activation environment, or timer are not ready, `start` reports check-in as pending but leaves the container running. This step is only for cold boots, not an already-running container.
19. **Open the container login session** (if the broker, notify or screencast proxy is enabled) — The proxies already have the runtime bind from boot and linger from step 11. Their login profile runs the shared setup script instead of step 18:
    - Create login session via `machinectl`
    - Wait for session bus socket to appear
20. **Start proxies** (each if enabled) — `startProxy()` launches `intuneme broker-proxy`, `intuneme notify-proxy` and `intuneme screencast-proxy` as background processes with `setsid`, then polls each PID file (up to 5 seconds). The notify and screencast proxies must own their names before Edge starts, because Chromium looks for a notification server and checks the portal only at browser startup

## `intuneme stop`

Graceful shutdown via `runStop()` (shared between `stop` command and internal use).

**Flow:**

1. **Stop broker, notify and screencast proxies** (each if enabled) — Kill process by PID file, remove PID file
2. **Remove udev rules** — Delete rules files, helper script, and state dir (`/run/intuneme/devices`), reload udev (idempotent)
3. **Power off container and wait** — `nspawn.StopAndWait()`: `machinectl poweroff <machine>`, then poll `machinectl show` every 500ms for up to 60 attempts (30 seconds max) until the machine deregisters from `systemd-machined`

## `intuneme destroy`

Removes container and host modifications. By default preserves user files in `~/Intune`; `--all` additionally removes `~/Intune`, the data directory, and other host artifacts.

**Flags:** `--all` (also remove the GNOME extension, D-Bus service, data root, and `~/Intune`; remove only the link if `~/Intune` is a symlink)

**Flow (default):**

1. **Stop broker, notify and screencast proxies** (each if enabled) — Kill process by PID file
2. **Stop container and remove the retained recreate sibling** — Call `nspawn.StopAndWait()` if running, then validate the recreate record and remove its sibling before removing the active tree.
3. **Remove udev rules** — Delete hotplug rules, helper script and device state via `udev.Remove()` (handles missing files; reports removal failures)
4. **Remove polkit rule** — Delete `/etc/polkit-1/rules.d/50-intuneme.rules`
5. **Remove sudoers rule + helpers**: Delete `/etc/sudoers.d/intuneme-exec`, `/usr/local/libexec/intuneme/nsenter-exec`, `machine-exec`, and `nsenter-exec.toml` (`sudoers.Remove`)
6. **Delete the active rootfs** — `sudo rm -rf` the rootfs directory, through `cmd.removeRootfs`, which checks `config.ValidateRootfsPath` again before the delete and runs no command when it refuses
7. **Remove config** — Delete `config.toml`
8. **Clean enrollment state** from `~/Intune`:
   - `.config/intune/` (enrollment database)
   - `.local/share/intune/`, `.local/share/intune-portal/` (app state)
   - `.local/share/keyrings/` (gnome-keyring)
   - `.local/state/microsoft-identity-broker/` (broker state)
   - `.cache/intune-portal/` (cache)
9. **Preserve user files** — Downloads, documents, etc. remain in `~/Intune`. Enrollment cleanup opens each parent with `O_NOFOLLOW` below `HOME`, including `~/Intune`, and deletes relative to the open parent rather than resolving the path again. It warns with the path of each skipped entry or failed removal, and reports incomplete cleanup even though the rootfs is gone. Missing entries are silent. Dry-run uses the same parent walk and inspects the entry without following a symlink or trying to remove it.

**Additional steps with `--all`** (replaces steps 8–9):

8. **Disable and remove GNOME extension** — Try `gnome-extensions disable` (best-effort, GNOME may not be running), then remove `~/.local/share/gnome-shell/extensions/intuneme@frostyard.org/`
9. **Remove old extension polkit action** — Delete `/etc/polkit-1/actions/org.frostyard.intuneme.policy` if an older `extension install` left it behind
10. **Remove D-Bus broker service file** — Delete the user-level D-Bus activation file for `com.microsoft.identity.broker1`
11. **Remove `~/Intune`** — Remove its contents if it is a directory; if it is a symlink, read the stored target without resolving it, unlink only `~/Intune`, and warn with the target path left behind. Dry-run names that same target without unlinking.
12. **Remove data root entirely** — Delete `~/.local/share/intuneme/` (rootfs already removed above)

A skipped symlink target or a failed artifact removal produces a warning and an incomplete-cleanup summary rather than `Destroyed.`.

## `intuneme recreate`

Updates the container image while preserving enrollment. Can switch channels.

**Flags:** `--insiders` (switch to insiders channel), `--tmp-dir` (temp directory for image extraction), `--insecure-skip-signature-check` (skip the cosign signature check, not recommended)

**Flow:**

1. Lock the data directory against other `init`, `recreate`, `start` and `destroy` calls for that root, without writing a lockfile. Validate the configured hostname, warn if it differs from the old one, and verify the image signature before sudo or changing any files. Resolve the selected channel to the verified image digest (unless the user explicitly skips verification).
2. Resolve a rootfs symlink to its target, revalidate it, and create an `intuneme-recreate-*` sibling on the same filesystem. Report that both trees must fit; never delete the old one to make room.
3. Pull, extract, verify root ownership and reconcile mode/ownership, then provision the sibling. All provisioning here is rootfs-local; `start` already refreshes the host polkit and sudoers rules before boot. Unit links must use paths relative to the rootfs, not its staging name.
4. Confirm machine state via `machinectl list` (a query failure is not a stopped machine). If running, power it off and wait for it to deregister, then confirm it is absent. Read the existing user's shadow entry, restore it in the sibling and copy system enrollment state from the stopped rootfs. An absent optional store is skipped; unreadable paths, unexpected types and copy failures are fatal. The copy preserves ownership, modes and extended attributes, and merges a state directory at its real path, never one level deeper.
5. Sync the replacement filesystem, then exchange the two directory names with Linux `renameat2(RENAME_EXCHANGE)`. The active name is never absent, even if interrupted. An explicit channel change is written with atomic config replacement, after the exchange; a failed config write rolls the exchange back. Sync the parent after exchange.
6. The old tree is now the sibling. Only a successful cold `start` (not merely seeing the machine registered) or explicit `destroy` removes it. If boot fails, leave it intact. `recreate-transaction.json` is synced before extraction and records both paths and inodes so an interrupted extraction can be discarded on retry without mistaking the only working tree for staging. A retry after publication asks the user to stop the replacement if it is running and then start it successfully. If recreate fails after confirming the stop and the old rootfs remains active, run `intuneme start` to boot it. All deletion goes through `removeRootfs`; a path or inode mismatch is not permission to remove a tree.

### System state in the published image

Audit basis: `ghcr.io/frostyard/ubuntu-intune:v0.26.0` (manifest `sha256:a14ff19b314c74ffb4a98653ef8626e5a9712569a3b4eb64512e222e1b6c9d15`). Inspect the image's installed dpkg lists, maintainer scripts, systemd units and paths referenced from its installed binaries:

| Package / evidence | State handled by `recreate` |
|---|---|
| `microsoft-identity-broker` 3.0.2-noble: `postinst` creates `/etc/microsoft/identity-broker/{certs,private}` at `0700`; the installed broker and `dsreg` refer to them. `dsreg` also references the older `/var/lib/microsoft-identity-device-broker`, absent in the fresh image. | Copy both locations when present. |
| `intune-portal` 1.2610.8-noble: `intune-daemon.service` declares `StateDirectory=intune` (`0700`); `intune.conf` creates runtime-only `/run/intune`. | Copy `/var/lib/intune`, not `/run/intune`. |
| Systemd/D-Bus: the image has matching `/etc/machine-id` and `/var/lib/dbus/machine-id` files, and installed Intune binaries reference those paths. Some hosts instead have the standard D-Bus symlink. | Keep both, copying the standard symlink as a symlink if present. |
| User broker and GNOME Keyring: user certs and keys in `.local/share/microsoft/identity`, credentials in `.local/share/keyrings`, and user Intune state under the container user's home. | Already on the bind-mounted `~/Intune`; no rootfs copy. |
| No `/etc/intune` or `/var/opt/microsoft` enrollment store found in the published image's package lists, scripts, units or inspected Intune binaries. | Do not migrate unrelated system configuration or installed software. |

This audit checks the shipped paths, not sign-in or live tenant re-enrollment.
See [ADR-0007](../adr/0007-stage-and-exchange-the-recreate-rootfs.md).

## `intuneme status`

Reports container state without modifying anything.

**Output fields (JSON keys):** `initialized` (bool), `root` (string), `rootfs` (string), `machine` (string), `container` ("running"/"stopped"), `channel` ("stable"/"insiders"), `broker_proxy`, `notify_proxy` and `screencast_proxy` ("running (PID X)"/"not running", empty if disabled)

Supports `--json` for machine-readable output via `clix.OutputJSON()`.

## `intuneme shell`

Opens an interactive bash login shell inside the container.

Uses `machinectl shell <user>@<machine> /bin/bash --login`. The login shell sources `/etc/profile.d/intuneme.sh`, which in turn sources the shared `/usr/local/bin/intuneme-session-setup` to set up DISPLAY, audio, the D-Bus activation environment, and the keyring.

## `intuneme open edge` / `intuneme open portal`

Launches GUI apps via `nspawn.Exec()`. Uses the nsenter pattern described in [overview.md](overview.md#command-execution-inside-the-container). Both are built from a shared `makeOpenAppCmd()` factory. Arguments after `--` are passed to the app: `runOpen()` quotes each one with `nspawn.ShellQuote()` and appends it to the command, so `intuneme open edge -- --app=<url>` opens a site as a standalone Edge window. The quoting matters because `nspawn.Exec()` runs the command through `bash -c`. Because the nsenter path is a *non-login* shell, `nspawn.Exec()` runs `/usr/local/bin/intuneme-session-setup` before launching the app — this is what gives the D-Bus-activated identity broker a DISPLAY and an unlocked keyring, without which authentication fails.

## `intuneme open app`

Lists and launches the Edge web apps (PWAs) installed in the container. `intuneme open app --list` prints a table of ID and name, and the global `--json` flag turns it into 1 JSON array (the GNOME extension reads it). Listing needs the config but not a running container: the desktop files are read on the host from `~/Intune/.local/share/applications/`, the bind source of the container home. `intuneme open app <ID>` checks the ID and the file with `internal/webapps` before any runner call, then launches `microsoft-edge --profile-directory=<dir> --app-id=<app id>` through `runOpen()` — the same command and PATH lookup as `open edge`, so the container's `microsoft-edge` wrapper and its flags always apply. It never runs `gtk-launch` or the desktop file's `Exec` line: that path runs an absolute Edge binary and skips the wrapper. See [overview.md](overview.md#edge-web-apps-open-app) for the ID pattern, `SplitID` and the checks.

## `intuneme udev install` / `intuneme udev remove`

Manually install or remove udev rules for device hotplug forwarding. Normally called automatically by `start`/`stop`, but can be run independently.

**`install`:**
1. Load config to get machine name
2. Validate sudo access
3. Install YubiKey rules (`70-intuneme-yubikey.rules`), video rules (`70-intuneme-video.rules`), and helper script (`/usr/local/lib/intuneme/usb-hotplug`) via `udev.Install()`
4. Reload udev

**`remove`:**
1. Check if rules are installed (`udev.IsInstalled()`)
2. Validate sudo access
3. Remove rules files and helper script via `udev.Remove()`
4. Reload udev

## `intuneme config broker-proxy enable` / `disable`

Toggle the D-Bus broker proxy for host-side SSO. See [Broker Proxy](broker-proxy.md) for details.

**`enable`:** Sets `broker_proxy = true` in config, installs D-Bus service file for auto-activation.

**`disable`:** Clears the flag, removes D-Bus service file, stops the proxy if running.

## `intuneme config notify-proxy enable` / `disable`

Toggle forwarding of container desktop notifications to the host. See [Notify Proxy](notify-proxy.md) for details.

**`enable`:** Sets `notify_proxy = true` in config. The proxy starts on the next `start`. For a running container, the output tells the user to run `stop` and then `start`, because the runtime bind mount is set up at boot. There is no D-Bus activation file: the proxy owns its name on the container bus, which a host service file cannot activate. `containerBusProxyConfigCmd()` in `cmd/config.go` builds both subcommands.

**`disable`:** Clears the flag, stops the proxy if running.

## `intuneme config screencast-proxy enable` / `disable`

Toggle forwarding of the ScreenCast portal to the host. See [Screencast Proxy](screencast-proxy.md) for details.

**`enable`:** Sets `screencast_proxy = true` in config. The proxy starts on the next `start`. For a running container, the output tells the user to run `stop` and then `start`. Built by `containerBusProxyConfigCmd()`, like the notify proxy commands.

**`disable`:** Clears the flag, stops the proxy if running. The container's own portal starts again on the next portal call.

## `intuneme extension install`

Installs the GNOME Shell Quick Settings extension for managing the container from the desktop. Installation does not require sudo. The toggle starts the container in a terminal for the `intuneme start` sudo prompt.

**Steps:**
1. Copy embedded extension files to `~/.local/share/gnome-shell/extensions/intuneme@frostyard.org/` with `os.WriteFile`, overwriting files from an earlier install in place (it never asks for sudo and leaves unrelated files alone)
2. Enable extension via `gnome-extensions enable`

It then prints that the user must log out and back in. GNOME Shell loads extension code and metadata at login and caches it for the session, so an updated install takes effect only after a new session; the user updates an existing install by upgrading intuneme, running `intuneme extension install` again, and logging out and back in.

The extension provides a Quick Settings toggle (start/stop), status display, and shortcuts for shell, Edge, and Intune Portal. It monitors container state via systemd-machined D-Bus signals with a 5-second polling fallback.

## `intuneme broker-proxy`

Runs the D-Bus broker proxy in the foreground. This is the daemon process that forwards `com.microsoft.identity.broker1` method calls from the host session bus to the container session bus.

Normally launched automatically by `start` (as a background process) or by D-Bus service activation. Can be run manually for debugging, with the same PID file rules as `intuneme notify-proxy`.

See [Broker Proxy](broker-proxy.md) for the full proxy architecture.

## `intuneme notify-proxy`

Runs the notification proxy in the foreground. It owns `org.freedesktop.Notifications` on the container session bus and forwards calls to the host notification server.

Normally launched automatically by `start` as a background process. Can be run manually for debugging, after `intuneme config notify-proxy disable` or `stop` of the background one: a second instance refuses to start while the PID file names a live proxy. `runBusProxy()` in `cmd/proxy_run.go` writes the PID file only after the proxy owns its bus name.

See [Notify Proxy](notify-proxy.md) for the full proxy architecture.

## `intuneme screencast-proxy`

Runs the screencast proxy in the foreground. It takes over `org.freedesktop.portal.Desktop` on the container session bus and forwards the ScreenCast portal to the host portal.

Normally launched automatically by `start` as a background process. Can be run manually for debugging, with the same PID file rules as `intuneme notify-proxy`.

See [Screencast Proxy](screencast-proxy.md) for the full proxy architecture.

## `intuneme gendocs` (hidden)

Generates markdown CLI reference pages for the MkDocs documentation site.

**Usage:** `intuneme gendocs <output-dir>`

### Security migration before lifecycle operations

On every start except dry run, `start` authenticates and runs
`refreshStartSecurity` before either booting or returning "already running".
It reconciles host shell authorization first, then both helper binaries, their
baked config and host sudoers rule, then container broker authorization, the
Edge managed policy and session scripts, then the comment-only container
sudoers file. An error stops the command.
A user-owned executable is not an acceptable helper refresh source.

`StopAndWait`, used by stop/destroy/recreate, authenticates and falls back to
`sudo machinectl poweroff <machine>` only if the machine helper is absent.
This permits upgrading a running installation without needing to start it
first. Helper rejections are never bypassed. Deregistration is still awaited
before deleting or replacing the rootfs. See [ADR-0002](../adr/0002-pin-machine-operations-and-scope-shell-authorization.md).
