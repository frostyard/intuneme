# Storage Layout

intuneme uses two directories on the host: a data directory for container state, and a shared home directory for persistent enrollment data.

## Data directory

```
~/.local/share/intuneme/
├── config.toml      # Machine name, rootfs path, host UID, flags
├── rootfs/          # Ubuntu 24.04 rootfs with Intune and Edge
└── runtime/         # Bind-mounted as /run/user/<uid> in the container
                     # when broker_proxy is enabled; exposes session bus socket
```

| Path | Description |
|------|-------------|
| `config.toml` | Configuration file. See [Configuration Reference](configuration.md). |
| `rootfs/` | The container root filesystem. Extracted from the OCI image by `intuneme init`. This directory is the nspawn container root. Atomically replaced by `intuneme recreate`, removed by `intuneme destroy`. |
| `runtime/` | Bind-mounted into the container as `/run/user/<uid>` when the broker, notify or screencast proxy is enabled. This makes the container's session D-Bus socket visible on the host at `runtime/bus`. Not used when `broker_proxy`, `notify_proxy` and `screencast_proxy` are all `false`. |

The data root can be overridden with `--root <path>` on any command.

## Runtime paths (while container is running)

| Path | Description |
|------|-------------|
| `/run/intuneme/devices/` | Udev forwarded device state (tmpfs, only while running) |
| `/opt/intuneme-mcp/` | Host directory of an MCP server binary, bind-mounted read-only by `intuneme mcp` (runtime-only; re-established on demand, never enters the rootfs) |
| `/run/host-nvidia/0/`, `/run/host-nvidia/1/`, ... | Nvidia host library directories bind-mounted read-only into the container (only on Nvidia systems) |
| `$XDG_RUNTIME_DIR/intuneme-notify/` (host) | Private copies of notification images, made by the notify proxy. Emptied when the proxy starts and removed when it exits. |

## Container home directory

```
~/Intune/
├── .config/
│   ├── intune/      # Intune enrollment state and certificates
│   └── microsoft-edge/  # Edge browser profile
├── .local/
│   ├── share/
│   │   └── keyrings/    # gnome-keyring data (broker credentials)
│   └── ...
├── Downloads/       # File exchange between container and host
└── ...
```

`~/Intune/` on the host is bind-mounted as `/home/<user>/` inside the container — the container user's home directory. This means enrollment state, browser profiles, keyring data, and downloads all live on the host filesystem and survive container rebuilds.

!!! note
    `intuneme destroy` removes the rootfs, udev rules, polkit rule, and sudoers rule. It also cleans Intune enrollment state from `~/Intune/`, including `.config/intune/`, `.local/share/intune/`, `.local/share/intune-portal/`, `.local/share/keyrings/`, `.local/state/microsoft-identity-broker/`, and `.cache/intune-portal/`. Other files in `~/Intune/` (Downloads, Edge profile, etc.) are preserved. Enrollment cleanup does not follow symlinks below your home directory. If a parent is a symlink (including `~/Intune/`), `destroy` skips the affected entries and warns with their paths. It also warns when an entry cannot be removed. Symlinks at the enrollment entries themselves or within them are removed without touching their targets.

    `intuneme destroy --all` additionally removes the GNOME extension, any old extension polkit action, the D-Bus broker service file, the `~/Intune/` directory, and the entire data root directory (default `~/.local/share/intuneme/`). If `~/Intune/` is a symlink, `--all` removes only the link, warns with the target path, and leaves its contents untouched. It reports incomplete cleanup if it skips the target or cannot remove an artifact.

## What persists across `recreate`

`intuneme recreate` replaces the rootfs with a new image while preserving the most important state:

- System enrollment data under `/etc/microsoft/identity-broker`, `/var/lib/microsoft-identity-device-broker` and `/var/lib/intune`
- Container machine IDs in `/etc/machine-id` and `/var/lib/dbus/machine-id`
- Container user password hash
- `~/Intune/` contents (untouched — it lives on the host)

The previous container rootfs stays in an `intuneme-recreate-*` sibling until a successful cold start. A failed preparation or copy leaves the active rootfs intact. No re-enrollment should be needed after a successful `recreate`.
