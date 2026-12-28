# Installation

Choose the method that fits your workflow.

## Package manager (deb / rpm)

Pre-built packages are available on the [GitHub releases page](https://github.com/frostyard/intuneme/releases).

=== "Debian/Ubuntu"

    Download the `.deb` package from the latest release and install it:

    ```bash
    # Replace X.Y.Z with the version you want
    curl -LO https://github.com/frostyard/intuneme/releases/latest/download/frostyard-intuneme_X.Y.Z_amd64.deb
    sudo dpkg -i frostyard-intuneme_X.Y.Z_amd64.deb
    ```

=== "Fedora/RHEL"

    Download the `.rpm` package from the latest release and install it:

    ```bash
    # Replace X.Y.Z with the version you want
    curl -LO https://github.com/frostyard/intuneme/releases/latest/download/frostyard-intuneme-X.Y.Z-1.x86_64.rpm
    sudo rpm -i frostyard-intuneme-X.Y.Z-1.x86_64.rpm
    ```

## Arch Linux

Install the binary from our release archive. The release has no Arch package, so `pacman` does not update it: repeat these steps for a new version.

```bash
# Replace X.Y.Z with the latest release; a failed step stops the rest
curl -fLO https://github.com/frostyard/intuneme/releases/download/vX.Y.Z/intuneme_X.Y.Z_linux_amd64.tar.gz &&
curl -fLO https://github.com/frostyard/intuneme/releases/download/vX.Y.Z/checksums.txt &&
sha256sum -c --ignore-missing checksums.txt &&
tar -xzf intuneme_X.Y.Z_linux_amd64.tar.gz intuneme &&
sudo install -m 0755 intuneme /usr/local/bin/intuneme
```

!!! warning "Do not use the AUR packages"
    The packages `intuneme` and `intuneme-bin` in the Arch User Repository are not ours. In December 2026 both are still version 0.19.0 and flagged out of date. They miss the security fixes in 0.20.4 and later releases.

    If you installed one of them, remove it with `sudo pacman -R intuneme` or `sudo pacman -R intuneme-bin`, install the release as above, then run `intuneme start` to refresh the security policy on the host.

## go install

If you have Go 1.27 or later installed, you can install directly from source:

```bash
go install github.com/frostyard/intuneme@latest
```

This places the `intuneme` binary in `$GOPATH/bin` (typically `~/go/bin`). Make sure that directory is on your `$PATH`.

`intuneme init` is the explicit, sudo-authenticated install and will copy the running binary to the root-owned helper path even when the source is under your home directory. Later `intuneme start` runs will not silently replace that root-owned helper from a user-owned binary. To let automatic helper updates work after a CLI upgrade, install intuneme to a root-owned path:

```bash
sudo install -m 0755 "$(go env GOPATH)/bin/intuneme" /usr/local/bin/intuneme
```

## Build from source

Clone the repository and build with `make`:

```bash
git clone https://github.com/frostyard/intuneme.git
cd intuneme
make install
```

`make install` builds the binary and installs it to `/usr/local/bin/intuneme`.

To build without installing:

```bash
make build
# binary at ./intuneme
```

## Verify

After installation, confirm the binary is accessible:

```bash
intuneme --version
```

## Next step

Once intuneme is installed, follow the [Quick Start](quick-start.md) guide to provision and boot the container.

## Applying the security upgrade

Install the updated CLI in a root-owned path, then run `intuneme start`. It asks
for sudo authorization and refreshes security policy even when the container is
already running. If migration fails, resolve the reported error and rerun it.
Development binaries in user-owned paths cannot refresh privileged helpers.
For an older running installation without the new machine helper, `intuneme stop`
and `intuneme recreate` use an authenticated stop fallback.
