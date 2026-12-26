# 0007 — Stage and exchange the recreate rootfs

- **Status:** Proposed
- **Date:** 2026-12-26

## Context

Deleting a container rootfs before obtaining its replacement makes a network,
disk or restore failure destructive. A legacy broker database alone is not a
complete backup: newer broker packages also store device keys and certificates
under `/etc`. The host's temporary directory may not survive a reboot.

## Decision

Stage a signed and provisioned replacement alongside the current rootfs. Stop
the container only for copying consistent identity state and publishing the
replacement. Treat copy or sync errors as fatal before publication. Exchange the
two directory names atomically and retain the old tree until a successful cold
start. Record the directories' identities on disk so retrying can distinguish
an unfinished stage from a retained old tree.

## Consequences

Both filesystems must fit on the same disk; the parent needs to support Linux
rename exchange. If there is not enough space, fail without evicting the old
rootfs. A restore failure can leave the old container stopped but still usable.
The backup from an older failed recreate may be incomplete; do not guess which
legacy backup to restore or claim to reconstruct lost enrollment material.

## Alternatives considered

- **Back up more files and reinstall in place:** still loses the bootable
  container on an installation failure and needs a separate recovery workflow.
- **Rename the old rootfs away, then rename the new one into place:** leaves
  the configured path missing if interrupted between renames.

## References

- Shapes: [Container Lifecycle](../design/container-lifecycle.md#intuneme-recreate)
- Builds on: [ADR-0005](0005-verify-the-container-image-signature-before-extraction.md)
