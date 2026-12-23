# Troubleshooting

Common issues and solutions. Click an item to expand it.

??? question "`intuneme init` fails with \"disk quota exceeded\" on Fedora"
    Fedora and many systemd-based distros mount `/tmp` as a tmpfs (RAM-backed) with a size limit. The container image export can exceed this limit.

    Use `--tmp-dir` to write temporary files to a disk-backed directory:

    ```bash
    intuneme init --tmp-dir /var/tmp
    ```

    The same flag is available on `intuneme recreate`. Alternatively, set the `TMPDIR` environment variable:

    ```bash
    TMPDIR=/var/tmp intuneme init
    ```

??? question "`intuneme init` fails with \"SELinux policy setup failed\""
    `init` stops when `semanage` fails for a real reason, such as a missing `semanage` or an unreadable policy store. It does not save `config.toml` and does not report success, so the rootfs can be left half-configured.

    Install `policycoreutils-python-utils`, which provides `semanage`, fix any policy-store error named in the message, then re-run with `--force` (the rootfs already exists, so a plain `init` refuses):

    ```bash
    sudo dnf install policycoreutils-python-utils
    intuneme init --force
    ```

??? question "`intuneme shell` fails on Fedora/Bazzite (SELinux)"
    `intuneme init` handles this automatically: it relabels the rootfs as `container_file_t` and installs a policy module that grants `systemd-machined` the PTY access it needs for `machinectl shell`.

    If you upgraded from an older install and did not re-run `init`, use the provided script:

    ```bash
    bash scripts/fix-selinux.sh
    ```

    Alternatively, re-run initialization:

    ```bash
    intuneme init --force
    ```

??? question "intune-portal crashes with \"No authorization protocol specified\""
    The Xauthority file is not being forwarded into the container. Check that your host has an Xauthority file in `$XAUTHORITY` or `/run/user/$UID/`.

    Common file name patterns to look for:

    ```bash
    ls /run/user/$UID/.mutter-Xwaylandauth.* /run/user/$UID/xauth_* 2>/dev/null
    ```

    If no file is found, your compositor may not be creating one. Try restarting your graphical session.

??? question "intune-portal shows error 1001 or \"UI web navigation failed\""
    The Microsoft Identity broker services are not running inside the container. Open a shell and check their status:

    ```bash
    intuneme shell
    ```

    Inside the container:

    ```bash
    sudo systemctl status microsoft-identity-device-broker
    systemctl --user status microsoft-identity-broker
    ```

    If either service has failed, restart it:

    ```bash
    sudo systemctl restart microsoft-identity-device-broker
    systemctl --user restart microsoft-identity-broker
    ```

??? question "Compliance check fails"
    The intune-agent timer may not be running. Inside the container:

    ```bash
    intuneme shell
    ```

    Then:

    ```bash
    systemctl --user start intune-agent.timer
    /opt/microsoft/intune/bin/intune-agent
    ```

    Running the agent directly will output diagnostic information if it encounters an error.

??? question "Microsoft Edge (Microsoft image only) crashes with \"Trace/breakpoint trap\""
    This is almost always a corrupted browser profile, not a GPU or sandbox issue.

    First, test with a fresh profile:

    ```bash
    microsoft-edge --user-data-dir=/tmp/edge-test
    ```

    If Edge launches successfully with a fresh profile, the issue is the existing profile. Move it aside and restart Edge:

    ```bash
    mv ~/.config/microsoft-edge ~/.config/microsoft-edge.bak
    ```

    Edge will create a new profile on next launch.

??? question "No sound in Edge or other container apps"
    Check that PipeWire is forwarded. The host needs a PipeWire socket at `/run/user/$UID/pipewire-0`:

    ```bash
    ls -la /run/user/$UID/pipewire-0
    ```

    Inside the container, verify the `PIPEWIRE_REMOTE` environment variable is set:

    ```bash
    intuneme shell
    echo $PIPEWIRE_REMOTE
    ```

    If PipeWire is not running on the host, start it:

    ```bash
    systemctl --user start pipewire pipewire-pulse
    ```

??? question "Webcam not available in Teams or Edge"
    Check that udev rules are installed:

    ```bash
    ls /run/udev/rules.d/70-intuneme-video.rules
    ```

    The rules live in `/run/udev/rules.d/`, not `/etc/udev/rules.d/`. They exist only while the container runs: `intuneme start` installs them, and `intuneme stop` and a host reboot remove them. If the container is running and the file is missing, install the rules:

    ```bash
    intuneme udev install
    ```

    Verify the camera is detected on the host:

    ```bash
    ls /dev/video*
    ```

    Check device forwarding logs for errors:

    ```bash
    journalctl -t intuneme-hotplug
    ```

??? question "`intuneme start` fails with \"broker proxy failed to start within 5 seconds\""
    The broker proxy process did not write its PID file in time. This usually means the D-Bus session bus is not available or there is a port/socket conflict.

    Check that the session bus is running:

    ```bash
    echo $DBUS_SESSION_BUS_ADDRESS
    ```

    If the variable is empty, you are likely running outside a desktop session. The broker proxy requires an active D-Bus user session.

    You can also check broker proxy logs:

    ```bash
    journalctl --user -u dbus -n 20
    ```

    If the container started successfully but the proxy did not, you can disable the proxy and restart:

    ```bash
    intuneme config broker-proxy disable
    intuneme stop && intuneme start
    ```

??? question "Broker proxy reports \"bus name com.microsoft.identity.broker1 already owned\""
    Another process already owns the broker name on your host session bus. The error names it, for example `already owned by PID 12345 (microsoft-identity-broker)`. `intuneme status` shows the same owner. It is usually a Microsoft identity broker installed on the host, or another `intuneme broker-proxy` (for example one started for a different `--root`). A proxy for a different root shows as a conflict, `not running (bus name owned by intuneme broker-proxy for root <R>, PID N)`, and not as your running proxy.

    Check the process:

    ```bash
    ps -fp 12345
    ```

    Stop or disable that broker, or run `intuneme config broker-proxy disable` if you do not need the proxy. If the owner is an old `intuneme broker-proxy`, run `intuneme config broker-proxy enable` again so the D-Bus activation file includes `--root`.

??? question "`intuneme` commands fail with a config.toml parse error"
    If `config.toml` contains invalid TOML syntax, intuneme will report the error instead of silently falling back to defaults. This prevents unexpected behavior from a corrupted configuration.

    Check your config file for syntax errors:

    ```bash
    cat ~/.local/share/intuneme/config.toml
    ```

    Common causes include unquoted strings, missing closing quotes, or stray characters from a manual edit. Fix the syntax. Do not delete the file and run plain `intuneme init`: the root filesystem still exists, so `init` stops with `already initialized ... use --force to reinitialize`. To regenerate the file, run `intuneme init --force`. It pulls the image and provisions the container again. `~/Intune` stays, but settings such as `broker_proxy` return to their defaults.

??? question "Himmelblau fails with `Failed to determine local credential key`"
    Himmelblau's HSM PIN is stored as a systemd encrypted credential. `recreate`
    must preserve that encrypted file, `/var/lib/systemd/credential.secret`,
    and `/etc/machine-id` together. If the machine ID changes, systemd can log
    that `credential.secret` "comes from a different machine ID, deleting"
    and replace the key, making the original PIN unusable. Current intuneme
    validates the staged identity before deleting the old rootfs, verifies both
    restored files match, and keeps the sensitive backup at the reported path
    until you have confirmed normal PIN login after boot.

    If recreate reports a state-restore failure, do not delete its retained
    `/tmp/intuneme-himmelblau-backup-*` directory; it may contain the only
    remaining copy of enrollment state. The encrypted PIN cannot be recovered
    without its matching `credential.secret`. Restore that key and its original
    `/etc/machine-id` from a backup of the same container state before starting
    Himmelblau again. A newly generated key cannot decrypt an old PIN.
    `/tmp` backups may disappear on host reboot; move a needed backup to
    private persistent storage. Once login works, remove only the exact
    reported backup directory; it contains sensitive credentials.

    If this happened after an older recreate and Himmelblau enrollment never
    completed, back up any custom `himmelblau.conf` outside the intuneme data
    root, then run `intuneme destroy` and initialize again. Restore the saved
    config before starting the new container. If the device was already
    enrolled, do not delete the encrypted credential; restore its matching
    key and machine ID from a backup or contact your administrator about
    re-enrollment. If no matching key survives, preserve the remaining state
    before resetting local enrollment; deleting only the PIN does not repair
    the existing HSM-protected database.

??? question "Himmelblau reports `Generated new HSM pin` and `Aes256GcmDecrypt` after recreate"
    **Keep the recovery backup and do not clear the cache database.** If
    `himmelblau-hsm-pin-init.service` reports that the encrypted credential
    is valid but the daemon generates a new PIN, check `systemctl cat
    himmelblaud.service` inside the container. Older local terminal-passkey
    builds could omit `LoadCredentialEncrypted=` and
    `Environment=HIMMELBLAU_HSM_PIN_PATH=%d/hsm-pin` when the build host
    lacked systemd tools. The daemon then cannot use the restored PIN.

    If those lines are missing, rebuild the local image with the current
    helper and [recreate using that image](user-guide/upgrading.md).
    Keep the backup until normal Hello PIN sign-in works. If the initializer
    itself cannot decrypt the credential, follow the key and machine ID
    recovery steps above instead.

??? question "Himmelblau fails with `STATE_DIRECTORY` or `File exists` after recreate"
    The daemon uses private DynamicUser state, while its root HSM initializer
    accesses `/var/lib/himmelblaud`. That public path must link to
    `private/himmelblaud` before boot, as must `/var/cache/himmelblaud`. Current
    intuneme restores those links and protects their private parent directories.

    An older recreate can leave both a real public directory containing a
    newly generated PIN and a private directory containing the old PIN.
    Do not merge them or replace one PIN with the other: preserve both first
    and check the matching credential key and machine ID. A new recreate
    rejects this ambiguous layout instead of discarding either copy. If the
    original key was already replaced, repairing links alone is insufficient;
    follow the credential recovery guidance above or arrange fresh enrollment.

??? question "Himmelblau compliance check cannot resolve the mapped user's UID"
    If the daemon logs `compliance check: could not resolve uid ... to an
    account`, the local container user's UID may collide with a local group
    GID. The upstream resolver can treat that numeric ID as a local-only group
    and reject the `user-map` identity even though normal NSS lookups succeed.

    Himmelblau provisioning now renames the local account's primary group to
    match the username while preserving its GID. Run `intuneme recreate` to
    apply this to an existing container; do not use `destroy`, which discards
    enrollment state. If provisioning reports that the username is already a
    group name at a different GID, resolve that group conflict first.

    If `AADSTS530003` continues after the compliance check succeeds, inspect
    the corresponding Entra sign-in event and its Conditional Access result.

??? question "Himmelblau reports encrypted disks or the UEFI CA as missing"
    Himmelblau's encryption check also uses filesystem metadata from udev. On
    Himmelblau starts, intuneme binds the host's `/run/udev/data` read-only
    when available. Both Himmelblau images include `strings` for
    custom-compliance scripts that inspect the Secure Boot database.

    Rebuild and `recreate` an existing Himmelblau container to install the
    updated image package, then run `start` to apply the host udev bind. This
    does not relax the task worker's device isolation. If the UEFI CA rule
    still fails, check whether the tenant script inspects the firmware Secure
    Boot `db` rather than the separate MOK list; the exact check is defined by
    the tenant's policy.

??? question "YubiKey not detected inside the container"
    Check that udev rules are installed:

    ```bash
    ls /run/udev/rules.d/70-intuneme-yubikey.rules
    ```

    The rules live in `/run/udev/rules.d/`, not `/etc/udev/rules.d/`. They exist only while the container runs: `intuneme start` installs them, and `intuneme stop` and a host reboot remove them. If the container is running and the file is missing, install the rules:

    ```bash
    intuneme udev install
    ```

    Verify the key is detected on the host:

    ```bash
    lsusb | grep Yubico
    ```

    Check device forwarding logs:

    ```bash
    journalctl -t intuneme-hotplug
    ```

    If the key was plugged in before the container started, it should have been forwarded automatically at boot. If not, unplug and re-plug the key while the container is running to trigger the hotplug rules.

    If the log says the key was forwarded but tools inside the container still can't see it (pcscd: "No smart card readers found", Edge never prompts for the key), check that the device is allowed by the container's cgroup:

    ```bash
    systemctl show "$(machinectl show intuneme -p Unit --value)" -p DevicePolicy -p DeviceAllow
    ```

    The output should list `/dev/hidraw*` and `/dev/bus/usb/...` entries. If it doesn't, the node exists but every `open()` fails with `Operation not permitted`. Run `intuneme stop && intuneme start` to re-forward the key on the correct scope unit (older intuneme releases guessed the unit name, which changed to `<machine>.scope` on systemd 256+).

??? question "Himmelblau browser SSO fails after reboot instead of showing a PIN dialog"
    Saved enrollment does not mean the PIN-protected credential is unlocked.
    A reboot clears Himmelblau's in-memory PRT cache. The user broker needs a
    graphical display to request your Hello PIN.

    An older `intuneme start` skipped session setup for already-running
    containers, leaving the broker without display variables. The Linux
    Entra SSO extension could then report `Failed to fetch prt sso cookie`
    even though status showed enrolled and the proxy was running.
    Cold startup could also mistake the previous boot's stale bus socket
    for a ready session bus, causing display imports to fail with
    `Connection refused`. Current startup waits for a real D-Bus reply.

    Update the CLI, install it in a root-owned path, and run `intuneme start`
    from your graphical session. Current start initializes enrolled
    Himmelblau sessions on every non-dry-run call and refreshes an active
    user broker to inherit the display. Retry the browser request and enter
    your existing Hello PIN in the dialog. No image recreation or new
    enrollment is required.

??? question "Edge or the Company Portal asks you to sign in again after a reboot"
    Your credentials live in the container's gnome-keyring, and the keyring has to be unlocked once per boot. Older versions could skip that unlock for the whole boot: if the first launch after `intuneme start` came from the GNOME extension, the container user's session was not running yet, the unlock failed, and the keyring stayed locked. The broker then found no saved account.

    Current versions enable the container user's session on every `intuneme start` and retry the unlock on every session entry, up to 3 attempts per boot. Each failed attempt is logged, and when the limit is reached the script stops retrying for that boot and logs that it did (inside the container: `journalctl -t intuneme-session-setup`).

    To recover a container that is already in this state, run `intuneme start` again (it is safe while the container is running), then in `intuneme shell`:

    ```bash
    rm -f /tmp/.intuneme-keyring-init-done /tmp/.intuneme-keyring-unlock-attempts
    /usr/local/bin/intuneme-session-setup
    ```

    Quit Edge and the Company Portal completely before the relaunch. Close every window, then check in `intuneme shell` that `pgrep -a 'msedge|intune-portal'` prints nothing; if it prints processes, run `pkill 'msedge|intune-portal'`. Edge keeps background processes alive after its last window closes, and a running Edge keeps the old sign-in state.

    Then relaunch Edge or the Company Portal.

## Image signature check failed

`intuneme init` and `intuneme recreate` check the image's cosign signature before they extract it. The check reads the signature of the image tag from `ghcr.io` and verifies it against the key in the intuneme release. When it fails, the command stops and changes nothing: no image is pulled, no rootfs is written, and on `recreate` a running container keeps running with its enrollment.

Common causes:

- **No network to `https://ghcr.io`.** A proxy or a registry mirror can answer the manifest request but block the token endpoint. `curl -sS -o /dev/null -w '%{http_code}\n' https://ghcr.io/v2/` must answer `401`, which this check can work with; a timeout or a `403` means the network or proxy refuses the check.
- **A new image that is not signed yet.** The build publishes the tag and signs it a few moments later. Wait a few minutes and run the command again.
- **A real problem with the image.** An image that does not verify with the key from the release, or that names another repository, is not the image intuneme publishes. Do not extract it.

To check the image by hand:

```bash
cosign verify --key https://raw.githubusercontent.com/frostyard/intuneme/main/ubuntu-intune/cosign.pub \
  ghcr.io/frostyard/ubuntu-intune:<tag>
```

When the image is valid, the command lists the checks it performed and prints the signature payload, so the problem is local (a proxy, a firewall, or a clock that is far off). An error that no signature matches means the tag is not the image intuneme publishes.

!!! warning
    `--insecure-skip-signature-check` skips the check and pulls the tag. The image is then extracted as root with nothing verifying it. Use it only for an image you built and trust yourself, and never on an image from a mirror you do not control:

    ```bash
    intuneme recreate --insecure-skip-signature-check
    ```

    The command warns that the image is not verified. Run `intuneme recreate` again without the flag once the check can pass, so the rootfs is replaced with a verified image.
