# ubuntu-himmelblau-terminal-passkey

This is an opt-in experimental Himmelblau image variant. It builds the
`himmelblau` daemon, `himmelblau-broker`, and `pam-himmelblau` from the pinned
`mPyKen/himmelblau` terminal-passkey commit in
[`internal/version/himmelblau_terminal_passkey_source.txt`](../internal/version/himmelblau_terminal_passkey_source.txt). The regular
`ubuntu-himmelblau` image continues to use signed upstream packages.
Both images are based on Ubuntu 26.04; the fork packages use Himmelblau's
matching Ubuntu 26.04 packaging target. The build compiles both the daemon and
PAM module and session broker from the pinned fork.
Like the standard Himmelblau image, this variant does not install Microsoft
Edge or Intune Portal.
The source pin from
`fix/workiq-broker-account`, based on `feat/terminal-passkey-auth-test`,
is rebased onto official upstream and includes
the cached-PRT client fallback and durable decoupled-Hello PRT renewal.
Intuneme builds that source directly and applies no local patches.
Himmelblau's upstream broker resolves missing account usernames by the caller's
UID for all clients and rejects explicit usernames that do not match. If WorkIQ
sends a non-empty username hint without an explicit account, the fork passes that
hint to upstream for the same check; it cannot select a different account.
For WorkIQ only, the broker maps its default
`https://login.microsoftonline.com/common/oauth2/nativeclient`
redirect to the registered
`ms-appx-web://microsoft.aad.brokerplugin/ba081686-5d24-4bc6-a0d6-d034ecffed87`
redirect for PRT exchange, avoiding `AADSTS50011`; custom redirects are preserved.
During MCP startup, repeated silent WorkIQ requests can trigger Entra's
request-loop protection (`AADSTS50196`). The session broker reuses one
successful bearer response in memory for matching requests to
`api://workiq.svc.cloud.microsoft/.default`. It checks the daemon's UID-scoped
account on every lookup and stops reuse after five minutes or one minute
before expiry, whichever comes first. Interactive requests, forced refreshes,
claims challenges and proof-of-possession requests bypass reuse.
Legacy token errors supply missing numeric `tag` and `errorCode` fields so
WorkIQ can report the failure without changing its status or context.
PIN authentication and Entra consent and policy checks still apply.

After PIN creation, a decoupled local Hello key validates the cached PRT
online. If that exchange fails with an Edge-client token-acquisition error
(including `AADSTS530003`), the daemon retries with the default client, just
as initial enrollment does, before entering its existing error handling.
This avoids a redundant second QR/Bluetooth authentication when the retry
succeeds. Consent errors retain their existing scope fallback; network errors
and failures of the default-client retry are not treated as successful
authentication. The same retry helper serves the registered Hello-key path.
Online PIN authentication, including broker PIN unlock, renews PRTs at the
four-hour threshold or when their renewal age is unknown after a cold start.
The daemon persists the replacement under the unlocked Hello key before use;
storage failures fail the operation. A PIN unlock also saves newer in-memory
PRTs without resetting their renewal age. Background-only renewals remain in
memory until a PIN unlock: no PIN or unlocked key is retained. Entra revocation
and reauthentication policies can still require interactive sign-in.
Intuneme defaults `apply_policy = true` for both variants to enable Intune
enrollment and policy application; set it to `false` in `[global]` to opt out.
Intuneme also defaults `enable_passwordless_qr_bluetooth = true`; set it to
`false` in `[global]` to disable the QR/Bluetooth passkey flow.

The fork allows Himmelblau PAM to render its QR code in a local terminal. It
starts USB security-key authentication while probing Bluetooth; when Bluetooth
is powered, it can offer QR/Bluetooth authentication alongside USB. If
Bluetooth is unavailable or powered off, the existing USB fallback remains.
The QR still only appears when authentication reaches the FIDO/passkey step
and does not skip an Entra password prompt. The image itself does not run
BlueZ or receive the host system bus. During `intuneme enroll`, when
`enable_passwordless_qr_bluetooth = true`, the CLI starts `xdg-dbus-proxy` on
the host and filters access to `org.bluez`. `start` prepares and binds the
private proxy directory read-only during container boot, without starting
the proxy. Enrollment checks this mount; after a CLI upgrade, stop and start
an already-running container to establish it. The bind lasts until container shutdown;
the proxy socket itself exists only for the duration of PAM authentication.

If terminal QR/Bluetooth is enabled, the host must have `xdg-dbus-proxy`, an
active `bluetooth.service`, and a Bluetooth adapter visible to BlueZ. Run
enrollment from an interactive terminal. The adapter should be powered on; if
it is off, Himmelblau may ask you to enable Bluetooth before continuing.

Build the pinned fork image from the repository root. Local builds support
Podman, Buildah, or Docker Buildx. Docker Buildx loads the unchunked `builder`
target into the local Docker image store; Podman/Buildah use the same target.
The local helper uses this target directly; intuneme does not pull or publish
a hosted terminal-passkey image.
It generates service files for Ubuntu 26.04's systemd 259 even on a host
without systemd. The build rejects a daemon unit missing encrypted HSM PIN
delivery or socket activation.

```bash
./ubuntu-himmelblau-terminal-passkey/build_files/build-local-image \
  localhost/ubuntu-himmelblau-terminal-passkey:dev
```

For an existing container, rebuild the local image and install it with
`intuneme recreate --insecure-skip-signature-check --himmelblau-local-image localhost/ubuntu-himmelblau-terminal-passkey:dev`.
Recreate preserves Himmelblau enrollment state; a CLI rebuild or container
restart alone does not install rebuilt daemon/PAM packages. The source marker
records the exact fork commit.

To build from another repository/ref, pass the source when creating the image.
The builder resolves the ref to a commit and records it in the image marker:

```bash
./ubuntu-himmelblau-terminal-passkey/build_files/build-local-image \
  --source-repo https://github.com/mPyKen/himmelblau.git \
  --source-ref feat/terminal-passkey-auth-test \
  localhost/ubuntu-himmelblau-terminal-passkey:dev
```

Load either local image using intuneme's existing local-image override:

```bash
make build
sudo install -m 0755 ./intuneme /usr/local/bin/intuneme
intuneme init --himmelblau \
  --insecure-skip-signature-check \
  --himmelblau-local-image localhost/ubuntu-himmelblau-terminal-passkey:dev
intuneme edit --himmelblau
intuneme enroll --user user@example.com
```

Local images have no registry signature. Pass
`--insecure-skip-signature-check` explicitly on every `init` or `recreate`
to trust a build you reviewed; the bypass is not persisted. It warns that the
image is unverified. Hosted images keep their normal signature checks.

The root-owned CLI path is required for trusted helper refreshes at start and
enrollment; running either from `go run` or a user-owned build fails closed.

The QR/Bluetooth setting defaults to true; set
`enable_passwordless_qr_bluetooth = false` in the Himmelblau `[global]` config
to opt out. Init detects the image marker, stores the selected source commit,
and makes `recreate` require a matching local image.

This is an unmerged, experimental fork with terminal PAM QR support, WorkIQ
broker compatibility, and the cached-PRT fallback and durable PIN-time PRT
renewal. It has not been validated upstream on Ubuntu or with
physical FIDO devices. The default local build uses the commit in
`internal/version/himmelblau_terminal_passkey_source.txt`; custom local builds
resolve the requested Git ref to a commit and embed that commit in the image.
Review the source before selecting a different branch or updating the pin.

The pinned fork includes Rust regression tests. In a checkout of that commit, run
`cargo test -p broker` for WorkIQ hint validation, redirect mapping,
silent token reuse and native token error compatibility, and
`cargo test -p himmelblau_unix_common retry_edge_prt_exchange`.
The durable-renewal regressions are
`cargo test -p himmelblau_unix_common pin_renewal_`.
They cover `530003` and structured token errors, successful retries,
non-Edge clients, consent/network handling, and default-client rejection.
