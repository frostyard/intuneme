# Helper security

intuneme launches apps and MCP servers in the container through root-owned
helpers that `intuneme init` installs. This page says what those helpers allow.

App and MCP launches permanently disable setuid/file-capability elevation and
run as your configured numeric user. Container administration requiring sudo
must use an interactive `intuneme shell` session. The session restarts only the
Microsoft device broker through a scoped container D-Bus policy.

After upgrading, run a regular `intuneme start` even if the container is
already running. It refreshes the security policy without rebooting a running
container. A missing rootfs, dry run, or failed sudo authentication stops the
refresh before any policy is written. Rerun without dry run or fix the reported
error and retry. If you suspect an older broad rule is still on disk, see
[troubleshooting](../troubleshooting.md).

The host polkit rule compares your account name to `host_user` and allows a
passwordless shell only as that same non-root user in the configured container.
It works with older polkit versions that expose the caller's name but not UID.
If `host_uid` is set in your [configuration](configuration.md), set `host_user`
to the matching account name; `start` won't install a rule with just the UID.
MCP mounts require Linux 5.12+, accept a user-owned directory, and remain
read-only. Install the CLI in a root-owned path before upgrading
with `intuneme start`; a user-owned development build cannot refresh privileged
helpers. Older running installations can still be stopped or recreated through
an authenticated fallback when the machine helper has not yet been installed.

See [Installation](../getting-started/installation.md) for the root-owned
install path and [Upgrading](../user-guide/upgrading.md) for `recreate`.
