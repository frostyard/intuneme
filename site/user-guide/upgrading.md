# Upgrading

## Upgrading the container image

When a new container image is released, use `recreate` to upgrade without losing your Intune enrollment:

```bash
intuneme recreate
intuneme start
```

`recreate` performs the following steps:

1. Checks the image signature (see below).
2. Pulls and provisions the new rootfs beside the current one, without stopping the container yet.
3. Stops the container and copies the password hash and system enrollment state into the new rootfs.
4. Exchanges the two directories in one operation, then keeps the previous rootfs until the replacement starts successfully.

Your enrollment, browser profiles, downloads, and other files in `~/Intune/` are preserved. You should not need to re-enroll.

The disk holding the rootfs must have room for **both** filesystems, and its parent directory must be writable by your user and support atomic directory exchange. A rootfs symlink is fine if it points to a directory on the disk, not to the mount point itself. If space runs out or another preparation step fails, `recreate` returns an error without replacing the old rootfs. Free space and retry; if the failure happened after the old container stopped, `intuneme start` can boot it again. `--tmp-dir` moves image-extraction scratch space, not the replacement rootfs.

If `recreate` says it still has the previous rootfs from an earlier upgrade, run `intuneme stop` if the container is running, then run `intuneme start` successfully before trying again.

### Checks the image signature

Before it stops anything, `recreate` checks the cosign signature of the new image against the key in your intuneme release, and then pulls the image by the digest it verified, never by the tag. If the check fails, `recreate` stops with `image signature check failed` and leaves the old rootfs alone: the container keeps running and the enrollment stays where it is. The message names the reason and what to try. See [Troubleshooting → Image signature check failed](../troubleshooting.md#image-signature-check-failed).

`--insecure-skip-signature-check` skips the check and pulls the tag. It warns that the image is not verified; use it only for an image you built and trust yourself.

### What is preserved

| Data | Preserved by `recreate`? |
|---|---|
| Intune enrollment state | Yes |
| Edge browser profile | Yes |
| Files in `~/Intune/Downloads/` | Yes |
| gnome-keyring / stored credentials | Yes |
| Container rootfs (system packages, config) | No — rebuilt from image |

!!! tip
    `recreate` keeps the channel saved in `config.toml`. Use `intuneme recreate --insiders` to switch to the insiders channel image, and `intuneme recreate --insiders=false` to switch back to stable.

!!! tip "Fedora / tmpfs systems"
    If `recreate` fails with "disk quota exceeded", use `--tmp-dir` to write temporary files to a disk-backed directory:
    ```bash
    intuneme recreate --tmp-dir /var/tmp
    ```

### If an older `recreate` already left an empty rootfs

If you see an empty-rootfs error, **do not reboot or clear `/tmp`** before checking for `intuneme-broker-backup-*` in `/tmp` (or the old process's `TMPDIR`). Securely save any matching backup to a private location on persistent storage, preserving directory ownership and permissions. Don't share its contents; it can contain credentials. Also keep `~/Intune/` intact and check for a host backup or snapshot of the old rootfs.

This version doesn't automatically import those backups. Older versions backed up only the legacy broker directory, not the password hash on disk or the device certificates and keys used by broker 3.0.2. If there is no complete rootfs backup, contact your IT administrator; you may still need to re-enroll.

## Signature check (migration note)

From the next release, `intuneme init` and `intuneme recreate` check the container image's cosign signature before they extract it. Existing containers keep running unchanged: no command you do not run starts a check.

A rootfs that an older intuneme pulled was never verified. To replace it with a verified image, run `intuneme recreate`. The check runs before the old rootfs is touched, so a failed check costs you nothing but the wait.

An offline machine could never pull the image, and the check needs the same access to `https://ghcr.io` as the pull does. A proxy or a registry mirror that blocks the signature lookup makes the check fail; the error names the troubleshooting page.

## Re-enrollment

If you need to start completely fresh with Intune, destroy and re-initialize the container:

```bash
intuneme destroy
intuneme init
intuneme start
intuneme shell
# Inside the container:
intune-portal
```

`destroy` removes the rootfs, udev rules, polkit rule, and sudoers rule. It also cleans Intune enrollment state, keyrings, and broker state from `~/Intune/`, while preserving other files such as Downloads and the Edge profile. It skips any enrollment path with a symlinked parent, including when `~/Intune/` points to another disk. If `destroy` warns that cleanup was skipped or failed, check the reported paths for old enrollment state before running `init` again.

To also remove the GNOME extension, D-Bus service file, data root, and `~/Intune/`, use `--all`. If `~/Intune/` is a symlink, this removes only the link, warns with the path it left behind, and leaves the target and its files untouched:

```bash
intuneme destroy --all
```

If `--all` reports incomplete cleanup, check the paths and artifacts in its warnings before re-enrolling.

### When to re-enroll vs. upgrade

| Scenario | Recommended action |
|---|---|
| New container image released | `intuneme recreate` |
| Enrollment is broken or expired | `intuneme destroy` + `intuneme init` |
| Container rootfs is corrupted | `intuneme recreate` (or `destroy` + `init`) |
| Switching to a different Intune tenant | `intuneme destroy` + `intuneme init` |
| Full uninstall (removing all artifacts) | `intuneme destroy --all` |

!!! warning
    Re-enrollment (`destroy` + `init`) will require you to go through the full Intune enrollment process again. Your IT administrator may need to approve the device before you regain access to corporate resources.

